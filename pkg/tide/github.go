/*
Copyright 2017 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package tide

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"

	prowapi "sigs.k8s.io/prow/pkg/apis/prowjobs/v1"
	"sigs.k8s.io/prow/pkg/config"
	"sigs.k8s.io/prow/pkg/git/types"
	"sigs.k8s.io/prow/pkg/git/v2"
	"sigs.k8s.io/prow/pkg/github"
	"sigs.k8s.io/prow/pkg/github/report"
	"sigs.k8s.io/prow/pkg/tide/blockers"

	githubql "github.com/shurcooL/githubv4"
	"github.com/sirupsen/logrus"
)

type querier func(ctx context.Context, q interface{}, vars map[string]interface{}, org string) error

func datedQuery(q string, start, end time.Time) string {
	return fmt.Sprintf("%s %s", q, dateToken(start, end))
}

// Enforcing interface implementation check at compile time
var _ provider = (*GitHubProvider)(nil)

// GitHubProvider implements provider, used by tide Controller for
// interacting directly with GitHub.
//
// Tide Controller should only use GitHubProvider for communicating with GitHub.
type GitHubProvider struct {
	cfg                config.Getter
	ghc                githubClient
	gc                 git.ClientFactory
	usesGitHubAppsAuth bool

	*mergeChecker
	logger *logrus.Entry
}

func newGitHubProvider(
	logger *logrus.Entry,
	ghc githubClient,
	gc git.ClientFactory,
	cfg config.Getter,
	mergeChecker *mergeChecker,
	usesGitHubAppsAuth bool,
) *GitHubProvider {
	return &GitHubProvider{
		logger:             logger,
		ghc:                ghc,
		gc:                 gc,
		cfg:                cfg,
		usesGitHubAppsAuth: usesGitHubAppsAuth,
		mergeChecker:       mergeChecker,
	}
}

func (gi *GitHubProvider) blockers() (blockers.Blockers, error) {
	label := gi.cfg().Tide.BlockerLabel
	if label == "" {
		return blockers.Blockers{}, nil
	}

	gi.logger.WithField("blocker_label", label).Debug("Searching for blocker issues")
	orgExcepts, repos := gi.cfg().Tide.ResolvedQueries().OrgExceptionsAndRepos()
	orgs := make([]string, 0, len(orgExcepts))
	for org := range orgExcepts {
		orgs = append(orgs, org)
	}
	orgRepoQuery := orgRepoQueryStrings(orgs, repos.UnsortedList(), orgExcepts)
	return blockers.FindAll(gi.ghc, gi.logger, label, orgRepoQuery, gi.usesGitHubAppsAuth)
}

// Query gets all open PRs based on tide configuration.
func (gi *GitHubProvider) Query() (map[string]CodeReviewCommon, error) {
	const controller = "sync"
	var lock sync.Mutex
	prs := make(map[string]CodeReviewCommon)
	var errs []error
	var shards queryShardCounts

	// Use the group only to limit concurrency; errors are collected in errs.
	g := new(errgroup.Group)
	if limit := gi.cfg().Tide.MaxQueryConcurrency; limit > 0 {
		g.SetLimit(limit)
	}

	for i, query := range gi.cfg().Tide.ResolvedQueries() {

		// Use org-sharded queries only when GitHub apps auth is in use
		var queries map[string]string
		if gi.usesGitHubAppsAuth {
			queries = query.OrgQueries()
		} else {
			queries = map[string]string{"": query.Query()}
		}

		for org, q := range queries {
			org, q, i := org, q, i
			g.Go(func() error {
				start := time.Now()
				results, err := gi.search(gi.ghc.QueryWithGitHubAppsSupport, gi.logger, q, time.Time{}, time.Now(), org)
				duration := time.Since(start)
				result := queryResult(err, len(results))
				queryID := strconv.Itoa(i)
				// Preserve the existing counter's success/error labels, including
				// counting searches with partial results as errors.
				resultString := "success"
				if err != nil {
					resultString = "error"
				}
				tideMetrics.queryResults.WithLabelValues(queryID, org, resultString).Inc()
				tideMetrics.queryDuration.WithLabelValues(controller, result).Observe(duration.Seconds())
				tideMetrics.queryPRsReturned.WithLabelValues(controller).Observe(float64(len(results)))
				if err != nil {
					tideMetrics.queryErrors.WithLabelValues(controller, queryID, org, classifyQueryError(err)).Inc()
				}
				if result == "partial" {
					tideMetrics.queryPartialResults.WithLabelValues(controller, queryID, org).Inc()
				}

				lock.Lock()
				defer lock.Unlock()
				shards.add(result)
				if err != nil && len(results) == 0 {
					gi.logger.WithField("query", q).WithField("org", org).WithError(err).Warn("Failed to execute query.")
					errs = append(errs, fmt.Errorf("query %d, err: %w", i, err))
					return nil
				}
				if err != nil {
					gi.logger.WithError(err).WithField("query", q).WithField("org", org).Warning("found partial results")
				}

				for _, pr := range results {
					crc := CodeReviewCommonFromPullRequest(&pr)
					// The search index can lag behind a merge and still match "state:open".
					if pr.Merged {
						gi.logger.WithFields(crc.logFields()).Warn("Search returned an already merged PR, ignoring it.")
						tideMetrics.searchMerged.WithLabelValues(crc.Org, crc.Repo).Inc()
						continue
					}
					prs[prKey(crc)] = *crc
				}
				return nil
			})
		}
	}
	_ = g.Wait()
	shards.report(controller)

	return prs, utilerrors.NewAggregate(errs)
}

type queryShardCounts struct {
	success, partial, failed int
}

// add must be called while holding the controller's results lock.
func (s *queryShardCounts) add(result string) {
	switch result {
	case "error":
		s.failed++
	case "partial":
		s.partial++
	default:
		s.success++
	}
}

func (s *queryShardCounts) report(controller string) {
	tideMetrics.queryShards.WithLabelValues(controller, "success").Set(float64(s.success))
	tideMetrics.queryShards.WithLabelValues(controller, "partial").Set(float64(s.partial))
	tideMetrics.queryShards.WithLabelValues(controller, "error").Set(float64(s.failed))
	if total := s.success + s.partial + s.failed; total > 0 {
		tideMetrics.poolCompletenessRatio.WithLabelValues(controller).Set(float64(s.success) / float64(total))
	}
}

func queryResult(err error, resultCount int) string {
	if err == nil {
		return "success"
	}
	if resultCount == 0 {
		return "error"
	}
	return "partial"
}

func classifyQueryError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "context_deadline"
	}
	if errors.Is(err, context.Canceled) {
		return "context_canceled"
	}
	msg := err.Error()
	if strings.Contains(msg, "Client.Timeout") || strings.Contains(msg, "request canceled") {
		return "client_timeout"
	}
	if strings.Contains(msg, "connection refused") || strings.Contains(msg, "connection reset") || strings.Contains(msg, "no such host") || strings.Contains(msg, "EOF") {
		return "connection"
	}
	if strings.Contains(msg, "Resource limits") || strings.Contains(msg, "resource limits") {
		return "resource_limits"
	}
	if strings.Contains(msg, "abuse detection") || strings.Contains(msg, "secondary rate limit") {
		return "secondary_rate_limit"
	}
	if strings.Contains(msg, "API rate limit") {
		return "rate_limit"
	}
	if strings.Contains(msg, "502") || strings.Contains(msg, "503") || strings.Contains(msg, "504") || strings.Contains(msg, "500") {
		return "server_error"
	}
	return "other"
}

func (gi *GitHubProvider) GetRef(org, repo, ref string) (string, error) {
	return gi.ghc.GetRef(org, repo, ref)
}

func (gi *GitHubProvider) GetTideContextPolicy(org, repo, branch string, baseSHAGetter config.RefGetter, pr *CodeReviewCommon) (contextChecker, error) {
	return gi.cfg().GetTideContextPolicy(gi.gc, org, repo, branch, baseSHAGetter, pr.HeadRefOID)
}

func (gi *GitHubProvider) prMergeMethod(crc *CodeReviewCommon) *types.PullRequestMergeType {
	return gi.mergeChecker.prMergeMethod(gi.cfg().Tide, crc)
}

const (
	// maxSearchPageSize is the number of PRs requested per search page. Each PR
	// node is expensive (commits, status contexts, check runs, labels and
	// mergeability), so this is kept well below GitHub's maximum of 100.
	maxSearchPageSize = 37
	// minSearchPageSize is the smallest page size search will shrink to when
	// GitHub keeps timing out or exceeding resource limits while resolving a page.
	minSearchPageSize = 5
)

// isGatewayTimeout reports whether err indicates that GitHub gave up resolving
// the query (502 Bad Gateway / 504 Gateway Timeout). These are typically caused
// by a page of results that is too expensive to compute in time, so retrying
// the same page with fewer results is likely to succeed.
func isGatewayTimeout(err error) bool {
	return github.IsGatewayTimeout(err)
}

// isSearchResourceLimit matches GitHub's per-query resource exhaustion error.
// The GraphQL client exposes only the error message, including for HTTP 200
// responses with partial data. Rate limits require different recovery.
func isSearchResourceLimit(err error) bool {
	return err != nil && strings.Contains(err.Error(), "Resource limits for this query exceeded")
}

func (gi *GitHubProvider) search(query querier, log *logrus.Entry, q string, start, end time.Time, org string) ([]PullRequest, error) {
	start = floor(start)
	end = floor(end)
	log = log.WithFields(logrus.Fields{
		"query": q,
		"start": start.String(),
		"end":   end.String(),
	})
	requestStart := time.Now()
	var cursor *githubql.String
	pageSize := maxSearchPageSize
	vars := map[string]interface{}{
		"query":          githubql.String(datedQuery(q, start, end)),
		"searchCursor":   cursor,
		"searchPageSize": githubql.Int(pageSize),
	}

	var totalCost, remaining int
	var ret []PullRequest
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	for {
		// Use a fresh result for every request so that a failed or retried
		// request can never leak nodes from a previous page.
		var sq searchQuery
		// While the page can still shrink, handle gateway timeouts here instead
		// of letting the client resend the identical (too expensive) request.
		// At the minimum page size fall back to the client's normal retries.
		reqCtx := ctx
		if pageSize > minSearchPageSize {
			reqCtx = github.WithCallerHandledGatewayTimeouts(ctx)
		}
		log.Debug("Sending query")
		if err := query(reqCtx, &sq, vars, org); err != nil {
			if (isGatewayTimeout(err) || isSearchResourceLimit(err)) && pageSize > minSearchPageSize && ctx.Err() == nil {
				// GitHub could not resolve this page within its time or resource
				// limits. Cursors are offset based, so retry the same cursor with
				// a smaller page, discarding any data from the failed response.
				pageSize = max(pageSize/2, minSearchPageSize)
				vars["searchPageSize"] = githubql.Int(pageSize)
				log.WithError(err).WithField("search_page_size", pageSize).Warn("Search page exceeded time or resource limits, retrying with a smaller page size.")
				continue
			}
			if cursor != nil {
				err = fmt.Errorf("cursor: %q, err: %w", *cursor, err)
			}
			return ret, err
		}
		totalCost += int(sq.RateLimit.Cost)
		remaining = int(sq.RateLimit.Remaining)
		for _, n := range sq.Search.Nodes {
			ret = append(ret, n.PullRequest)
		}
		if !sq.Search.PageInfo.HasNextPage {
			break
		}
		cursor = &sq.Search.PageInfo.EndCursor
		vars["searchCursor"] = cursor
		log = log.WithField("searchCursor", *cursor)
	}
	log.WithFields(logrus.Fields{
		"duration":         time.Since(requestStart).String(),
		"pr_found_count":   len(ret),
		"search_page_size": pageSize,
		"cost":             totalCost,
		"remaining":        remaining,
	}).Debug("Finished query")
	return ret, nil
}

func (gi *GitHubProvider) prepareMergeDetails(commitTemplates config.TideMergeCommitTemplate, pr CodeReviewCommon, mergeMethod types.PullRequestMergeType) github.MergeDetails {
	ghMergeDetails := github.MergeDetails{
		SHA:         pr.HeadRefOID,
		MergeMethod: string(mergeMethod),
	}

	if commitTemplates.Title != nil {
		var b bytes.Buffer

		if err := commitTemplates.Title.Execute(&b, pr); err != nil {
			gi.logger.Errorf("error executing commit title template: %v", err)
		} else {
			ghMergeDetails.CommitTitle = b.String()
		}
	}

	if commitTemplates.Body != nil {
		var b bytes.Buffer

		if err := commitTemplates.Body.Execute(&b, pr); err != nil {
			gi.logger.Errorf("error executing commit body template: %v", err)
		} else {
			ghMergeDetails.CommitMessage = b.String()
		}
	}

	return ghMergeDetails
}

func (gi *GitHubProvider) checkMergeQuery(sp subpool, pr CodeReviewCommon, queries config.TideQueries) *mergeErr {
	// A direct pull request read includes the label list and is revalidated by ghProxy.
	current, err := gi.ghc.GetPullRequest(sp.org, sp.repo, pr.Number)
	if err != nil {
		return &mergeErr{err: fmt.Errorf("refreshing pull request for Tide query: %w", err), pr: pr.Number, operatorFacing: true}
	}
	if current == nil || current.Base.Ref == "" || current.Labels == nil {
		return &mergeErr{err: errors.New("incomplete pull request data for Tide query"), pr: pr.Number, operatorFacing: true}
	}
	if current.Base.Ref != sp.branch {
		return &mergeErr{err: errors.New("pull request base branch changed"), pr: pr.Number, userFacing: true}
	}
	labels := make(sets.Set[string], len(current.Labels))
	for _, label := range current.Labels {
		if label.Name == "" {
			return &mergeErr{err: errors.New("incomplete pull request label data for Tide query"), pr: pr.Number, operatorFacing: true}
		}
		labels.Insert(label.Name)
	}
	for _, q := range queries {
		if !queryMatchesBranch(&q, current.Base.Ref) {
			continue
		}
		if q.Author != "" && github.NormLogin(q.Author) != github.NormLogin(current.User.Login) {
			continue
		}
		if q.Milestone != "" && (current.Milestone == nil || current.Milestone.Title != q.Milestone) {
			continue
		}
		// The REST response has no review decision. Keep the search observation
		// for this qualifier when considering alternative queries.
		if q.ReviewApprovedRequired && (pr.GitHub == nil || pr.GitHub.ReviewDecision != githubql.PullRequestReviewDecisionApproved) {
			continue
		}
		if missing, forbidden := queryLabelDiff(&q, labels); len(missing) == 0 && len(forbidden) == 0 {
			return nil
		}
	}
	return &mergeErr{err: errors.New("pull request no longer matches a Tide query"), pr: pr.Number, userFacing: true}
}

func (gi *GitHubProvider) prepareMergeStatuses(sp subpool, pr CodeReviewCommon, dontUpdateStatus *threadSafePRSet, overwritePending bool, jobs prowJobsByContext, log *logrus.Entry) error {
	// Ensure tide context has success state, otherwise PR merge will fail if branch protection
	// in github is enabled and the loop to change tide context hasn't done it already.
	dontUpdateStatus.insert(sp.org, sp.repo, pr.Number)
	if err := setTideStatusSuccess(pr, gi.ghc, gi.cfg(), log); err != nil {
		log.WithError(err).Error("Unable to set tide context to SUCCESS.")
		return err
	}

	if i := len(jobs.pendingPresubmitJobs); i > 0 && overwritePending {
		log.Infof("%d Contexts of pending presubmit jobs will be overwritten", i)
		if err := gi.overwriteProwJobContextsWithStatusSuccess(pr, jobs, log); err != nil {
			log.WithError(err).Error("Unable to set contexts of pending presubmit jobs to SUCCESS.")
			return err
		}
	}
	return nil
}

func (gi *GitHubProvider) mergePRs(sp subpool, prs []CodeReviewCommon, dontUpdateStatus *threadSafePRSet) ([]CodeReviewCommon, error) {
	var merged []CodeReviewCommon
	var errs []mergeErr
	log := sp.log.WithField("merge-targets", prNumbers(prs))
	tideConfig := gi.cfg().Tide
	repo := config.OrgRepo{Org: sp.org, Repo: sp.repo}
	queries := tideConfig.ResolvedQueries().QueryMap().ForRepo(repo)
	commitTemplates := tideConfig.MergeCommitTemplate(repo)
	tideContextPolicy := config.ParseTideContextPolicyOptions(sp.org, sp.repo, sp.branch, tideConfig.ContextOptions)
	prowJobsForPRs := getProwJobsForPRs(prs, sp.pjs)

	for i, pr := range prs {
		log := log.WithFields(pr.logFields())
		mergeMethod := gi.prMergeMethod(&pr)
		if mergeMethod == nil {
			err := fmt.Errorf("multiple merge method labels found for %s/%s#%d", sp.org, sp.repo, pr.Number)
			log.WithError(err).Error("Multiple merge method labels are not supported.")
			errs = append(errs, mergeErr{err: err, pr: pr.Number, userFacing: true, operatorFacing: true})
			continue
		}

		ghMergeDetails := gi.prepareMergeDetails(commitTemplates, pr, *mergeMethod)
		statusesPrepared := false
		keepTrying, err := tryMerge(func() error {
			// Refresh eligibility for each attempt, including after a retry backoff.
			if err := gi.checkMergeQuery(sp, pr, queries); err != nil {
				return err
			}
			if !statusesPrepared {
				if err := gi.prepareMergeStatuses(sp, pr, dontUpdateStatus, ptr.Deref(tideContextPolicy.OverwritePendingContexts, false), prowJobsForPRs[pr.Number], log); err != nil {
					return &mergeErr{err: err, pr: pr.Number, operatorFacing: true}
				}
				statusesPrepared = true
			}
			return gi.ghc.Merge(sp.org, sp.repo, pr.Number, ghMergeDetails)
		})
		if prepErr, ok := err.(*mergeErr); ok {
			log.WithError(prepErr).Debug("Merge preparation failed.")
			errs = append(errs, *prepErr)
		} else if err != nil {
			log.WithError(err).Debug("Merge failed.")
			errs = append(errs, mergeErr{err: err, pr: pr.Number, userFacing: true})
		} else {
			log.Info("Merged.")
			merged = append(merged, pr)
		}
		if !keepTrying {
			break
		}
		// If we successfully merged this PR and have more to merge, sleep to give
		// GitHub time to recalculate mergeability.
		if err == nil && i+1 < len(prs) {
			sleep(time.Second * 5)
		}
	}

	if len(errs) == 0 {
		return merged, nil
	}

	var batch string
	if len(prs) > 1 {
		batch = fmt.Sprintf(" from batch %v", prNumbers(prs))
		if len(merged) > 0 {
			batch = fmt.Sprintf("%s, partial merge %v", batch, prNumbers(merged))
		}
	}
	return merged, &mergeFailure{errs: errs, batch: batch}
}

// headContexts gets the status contexts for the commit with OID == pr.HeadRefOID
//
// First, we try to get this value from the commits we got with the PR query.
// Unfortunately the 'last' commit ordering is determined by author date
// not commit date so if commits are reordered non-chronologically on the PR
// branch the 'last' commit isn't necessarily the logically last commit.
// We list multiple commits with the query to increase our chance of success,
// but if we don't find the head commit we have to ask GitHub for it
// specifically (this costs an API token).
//
// This function is very GitHub centric, make sure this that is only referenced
// by GitHub interactor.
func (gi *GitHubProvider) headContexts(pr *CodeReviewCommon) ([]Context, error) {
	log := gi.logger
	commits := pr.GitHubCommits()
	if commits != nil {
		for _, node := range commits.Nodes {
			if string(node.Commit.OID) == pr.HeadRefOID {
				return append(node.Commit.Status.Contexts, checkRunNodesToContexts(log, node.Commit.StatusCheckRollup.Contexts.Nodes)...), nil
			}
		}
	}
	// We didn't get the head commit from the query (the commits must not be
	// logically ordered) so we need to specifically ask GitHub for the status
	// and coerce it to a graphql type.
	org := pr.Org
	repo := pr.Repo
	// Log this event so we can tune the number of commits we list to minimize this.
	// TODO alvaroaleman: Add checkrun support here. Doesn't seem to happen often though,
	// openshift doesn't have a single occurrence of this in the past seven days.
	log.Warnf("'last' %d commits didn't contain logical last commit. Querying GitHub...", len(commits.Nodes))
	combined, err := gi.ghc.GetCombinedStatus(org, repo, pr.HeadRefOID)
	if err != nil {
		return nil, fmt.Errorf("failed to get the combined status: %w", err)
	}
	checkRunList, err := gi.ghc.ListCheckRuns(org, repo, pr.HeadRefOID)
	if err != nil {
		return nil, fmt.Errorf("Failed to list checkruns: %w", err)
	}
	checkRunNodes := make([]CheckRunNode, 0, len(checkRunList.CheckRuns))
	for _, checkRun := range checkRunList.CheckRuns {
		checkRunNodes = append(checkRunNodes, CheckRunNode{CheckRun: CheckRun{
			Name: githubql.String(checkRun.Name),
			// They are uppercase in the V4 api and lowercase in the V3 api
			Conclusion: githubql.String(strings.ToUpper(checkRun.Conclusion)),
			Status:     githubql.String(strings.ToUpper(checkRun.Status)),
		}})
	}

	contexts := make([]Context, 0, len(combined.Statuses)+len(checkRunNodes))
	for _, status := range combined.Statuses {
		contexts = append(contexts, Context{
			Context:     githubql.String(status.Context),
			Description: githubql.String(status.Description),
			State:       githubql.StatusState(strings.ToUpper(status.State)),
		})
	}
	contexts = append(contexts, checkRunNodesToContexts(log, checkRunNodes)...)

	// Add a commit with these contexts to pr for future look ups.
	if commits := pr.GitHubCommits(); commits != nil {
		commits.Nodes = append(commits.Nodes,
			struct{ Commit Commit }{
				Commit: Commit{
					OID:    githubql.String(pr.HeadRefOID),
					Status: struct{ Contexts []Context }{Contexts: contexts},
				},
			},
		)
	}
	return contexts, nil
}

func (gi *GitHubProvider) GetPresubmits(identifier, baseBranch string, baseSHAGetter config.RefGetter, headSHAGetters ...config.RefGetter) ([]config.Presubmit, error) {
	return gi.cfg().GetPresubmits(gi.gc, identifier, baseBranch, baseSHAGetter, headSHAGetters...)
}

func (gi *GitHubProvider) GetChangedFiles(org, repo string, number int) ([]string, error) {
	changes, err := gi.ghc.GetPullRequestChanges(org, repo, number)
	if err != nil {
		return nil, fmt.Errorf("failed get PR changes: %v", err)
	}
	files := make([]string, 0, len(changes))
	for _, c := range changes {
		files = append(files, c.Filename)
	}
	return files, nil
}

func (gi *GitHubProvider) refsForJob(sp subpool, prs []CodeReviewCommon) (prowapi.Refs, error) {
	// Get the configured GitHub host URL (defaults to https://github.com if not set)
	githubHost := "https://" + github.DefaultHost
	if gi.cfg().GitHubOptions.LinkURL != nil {
		githubHost = gi.cfg().GitHubOptions.LinkURL.String()
	}

	refs := prowapi.Refs{
		Org:      sp.org,
		Repo:     sp.repo,
		BaseRef:  sp.branch,
		BaseSHA:  sp.sha,
		RepoLink: fmt.Sprintf("%s/%s/%s", githubHost, sp.org, sp.repo),
		BaseLink: fmt.Sprintf("%s/%s/%s/tree/%s", githubHost, sp.org, sp.repo, sp.sha),
	}
	for _, pr := range prs {
		refs.Pulls = append(
			refs.Pulls,
			prowapi.Pull{
				Number:     pr.Number,
				Title:      pr.Title,
				Author:     string(pr.AuthorLogin),
				SHA:        pr.HeadRefOID,
				HeadRef:    pr.HeadRefName,
				Link:       fmt.Sprintf("%s/%s/%s/pull/%d", githubHost, sp.org, sp.repo, pr.Number),
				CommitLink: fmt.Sprintf("%s/%s/%s/commit/%s", githubHost, sp.org, sp.repo, pr.HeadRefOID),
				AuthorLink: fmt.Sprintf("%s/%s", githubHost, pr.AuthorLogin),
			},
		)
	}
	return refs, nil
}

func (gi *GitHubProvider) labelsAndAnnotations(instance string, jobLabels, jobAnnotations map[string]string, changes ...CodeReviewCommon) (labels, annotations map[string]string) {
	labels, annotations = jobLabels, jobAnnotations
	return
}

func (gi *GitHubProvider) jobIsRequiredByTide(ps *config.Presubmit, pr *CodeReviewCommon) bool {
	return ps.ContextRequired() || ps.RunBeforeMerge
}

func (gi *GitHubProvider) overwriteProwJobContextsWithStatusSuccess(pr CodeReviewCommon, pjs prowJobsByContext, log *logrus.Entry) error {
	for pjContext, pending := range pjs.pendingPresubmitJobs {
		if !pending {
			continue
		}
		batch, found := pjs.successfulBatchJob[pjContext]
		if !found {
			log.Infof("No successful batch job for context %q found for PR %d - skip overwrite context", pjContext, pr.Number)
			continue
		}

		log.Infof("Overwriting context %q of PR %d to SUCCESS", pjContext, pr.Number)
		if err := gi.ghc.CreateStatus(
			pr.Org,
			pr.Repo,
			pr.HeadRefOID,
			github.Status{
				State:       github.StatusSuccess,
				Description: config.ContextDescriptionWithBaseSha(batch.Status.Description, batch.Spec.Refs.BaseSHA),
				Context:     batch.Spec.Context,
				TargetURL:   batch.Status.URL,
			}); err != nil {
			return err
		}
		if err := gi.deleteReportIssueComment(pr, log); err != nil {
			return err
		}
	}

	return nil
}

func (gi *GitHubProvider) deleteReportIssueComment(pr CodeReviewCommon, log *logrus.Entry) error {
	ics, err := gi.ghc.ListIssueComments(pr.Org, pr.Repo, pr.Number)
	if err != nil {
		return fmt.Errorf("error listing comments: %w", err)
	}
	isBot, err := gi.ghc.BotUserChecker()
	if err != nil {
		return fmt.Errorf("error getting bot name checker: %w", err)
	}

	for _, ic := range ics {
		if !isBot(ic.User.Login) {
			continue
		}
		if !strings.Contains(ic.Body, report.CommentTag) {
			continue
		}
		log.Infof("Deleting test report comment for PR %d", pr.Number)
		if err := gi.ghc.DeleteComment(pr.Org, pr.Repo, ic.ID); err != nil {
			return fmt.Errorf("error deleting comment: %w", err)
		}
	}

	return nil
}

// dateToken generates a GitHub search query token for the specified date range.
// See: https://help.github.com/articles/understanding-the-search-syntax/#query-for-dates
func dateToken(start, end time.Time) string {
	// GitHub's GraphQL API silently fails if you provide it with an invalid time
	// string.
	// Dates before 1970 (unix epoch) are considered invalid.
	startString, endString := "*", "*"
	if start.Year() >= 1970 {
		startString = start.Format(github.SearchTimeFormat)
	}
	if end.Year() >= 1970 {
		endString = end.Format(github.SearchTimeFormat)
	}
	return fmt.Sprintf("updated:%s..%s", startString, endString)
}

func floor(t time.Time) time.Time {
	if t.Before(github.FoundingYear) {
		return github.FoundingYear
	}
	return t
}

// mergeChecker provides a function to check if a PR can be merged with
// the requested method and does not have a merge conflict.
// It caches results and should be cleared periodically with clearCache()
//
// This struct is GitHub specific, and should be used only by GitHubProvider.
type mergeChecker struct {
	config config.Getter
	ghc    githubClient

	sync.Mutex
	cache map[config.OrgRepo]map[types.PullRequestMergeType]bool
}

// newMergeChecker creates a mergeChecker for GitHub, and should be used only by
// GitHubProvider.
func newMergeChecker(cfg config.Getter, ghc githubClient) *mergeChecker {
	m := &mergeChecker{
		config: cfg,
		ghc:    ghc,
		cache:  map[config.OrgRepo]map[types.PullRequestMergeType]bool{},
	}

	go m.clearCache()
	return m
}

// clearCache is an internal function that's only used by newMergeChecker.
func (m *mergeChecker) clearCache() {
	// Only do this once per token reset since it could be a bit expensive for
	// Tide instances that handle hundreds of repos.
	ticker := time.NewTicker(time.Hour)
	for {
		<-ticker.C
		m.Lock()
		m.cache = make(map[config.OrgRepo]map[types.PullRequestMergeType]bool)
		m.Unlock()
	}
}

// repoMethods is used only by isAllowedToMerge.
//
// As a result it is also referenced only from GitHubProvider.
func (m *mergeChecker) repoMethods(orgRepo config.OrgRepo) (map[types.PullRequestMergeType]bool, error) {
	m.Lock()
	defer m.Unlock()

	repoMethods, ok := m.cache[orgRepo]
	if !ok {
		fullRepo, err := m.ghc.GetRepo(orgRepo.Org, orgRepo.Repo)
		if err != nil {
			return nil, err
		}
		logrus.WithFields(logrus.Fields{
			"org":              orgRepo.Org,
			"repo":             orgRepo.Repo,
			"AllowMergeCommit": fullRepo.AllowMergeCommit,
			"AllowSquashMerge": fullRepo.AllowSquashMerge,
			"AllowRebaseMerge": fullRepo.AllowRebaseMerge,
		}).Debug("GetRepo returns these values for repo methods")
		repoMethods = map[types.PullRequestMergeType]bool{
			types.MergeMerge:  fullRepo.AllowMergeCommit,
			types.MergeSquash: fullRepo.AllowSquashMerge,
			types.MergeRebase: fullRepo.AllowRebaseMerge,
		}
		m.cache[orgRepo] = repoMethods
	}
	return repoMethods, nil
}

// isAllowed checks if a PR does not have merge conflicts and requests an
// allowed merge method. If there is no error it returns a string explanation if
// not allowed or "" if allowed.
func (m *mergeChecker) isAllowedToMerge(crc *CodeReviewCommon) (string, error) {
	// Get PullRequest struct for GitHub specific logic
	pr := crc.GitHub
	if pr == nil {
		// This should not happen, as this mergeChecker is meant to be used by
		// GitHub repos only
		return "", errors.New("unexpected error: CodeReviewCommon should carry PullRequest struct")
	}
	if pr.Mergeable == githubql.MergeableStateConflicting {
		return "PR has a merge conflict.", nil
	}
	mergeMethod := m.prMergeMethod(m.config().Tide, crc)
	if mergeMethod == nil {
		// Can happen when tide has conflicting labels: merge, squash, rebase
		return "PR has conflicting merge method override labels", nil
	}
	if *mergeMethod == types.MergeRebase && !pr.CanBeRebased {
		return "PR can't be rebased", nil
	}
	orgRepo := config.OrgRepo{Org: crc.Org, Repo: crc.Repo}
	repoMethods, err := m.repoMethods(orgRepo)
	if err != nil {
		return "", fmt.Errorf("error getting repo data: %w", err)
	}
	if allowed, exists := repoMethods[*mergeMethod]; !exists {
		// Should be impossible as well.
		return "", fmt.Errorf("Programmer error! PR requested the unrecognized merge type %q", *mergeMethod)
	} else if !allowed {
		return fmt.Sprintf("Merge type %q disallowed by repo settings", *mergeMethod), nil
	}
	if pr.MergeStateStatus == MergeStateStatusBlocked {
		switch policy := m.config().Tide.GitHubMergeBlocksPolicy(orgRepo); policy {
		case config.GitHubMergeBlocksBlock:
			return "PR is blocked from merging by GitHub (check branch protection, required reviews, or rulesets)", nil
		case config.GitHubMergeBlocksPermit:
			// Allow merge but the warning will be surfaced in PR status by requirementDiff
		case config.GitHubMergeBlocksIgnore:
			// Ignore BLOCKED status entirely
		default:
			return "", fmt.Errorf("unexpected github_merge_blocks_policy value %q", policy)
		}
	}
	return "", nil
}

// prMergeMethod figures out merge method based on tide config, this could be
// overridden by GitHub labels.
func (mc *mergeChecker) prMergeMethod(c config.Tide, crc *CodeReviewCommon) *types.PullRequestMergeType {
	repo := config.OrgRepo{Org: crc.Org, Repo: crc.Repo}
	method := c.OrgRepoBranchMergeMethod(repo, crc.BaseRefName)
	squashLabel := c.SquashLabel
	rebaseLabel := c.RebaseLabel
	mergeLabel := c.MergeLabel
	if squashLabel != "" || rebaseLabel != "" || mergeLabel != "" {
		labelCount := 0
		if labels := crc.GitHubLabels(); labels != nil {
			for _, prlabel := range labels.Nodes {
				switch string(prlabel.Name) {
				case "":
					continue
				case squashLabel:
					method = types.MergeSquash
					labelCount++
				case rebaseLabel:
					method = types.MergeRebase
					labelCount++
				case mergeLabel:
					method = types.MergeMerge
					labelCount++
				}
				if labelCount > 1 {
					return nil
				}
			}
		}
	}
	return &method
}

type prowJobsByContext struct {
	successfulBatchJob   map[string]prowapi.ProwJob
	pendingPresubmitJobs map[string]bool
}

func getProwJobsForPRs(prs []CodeReviewCommon, pjs []prowapi.ProwJob) map[int]prowJobsByContext {
	prowJobsForPRs := make(map[int]prowJobsByContext)
	prNums := make(map[int]CodeReviewCommon)
	for _, pr := range prs {
		prNums[pr.Number] = pr
	}

	for _, pj := range pjs {
		jobState := toSimpleState(pj.Status.State)

		switch pj.Spec.Type {
		case prowapi.BatchJob:
			if jobState != successState {
				continue
			}
			validPulls := true
			for _, pull := range pj.Spec.Refs.Pulls {
				if pr, found := prNums[pull.Number]; !found || pr.HeadRefOID != pull.SHA {
					validPulls = false
					break
				}
			}
			if !validPulls {
				continue
			}
			for _, pull := range pj.Spec.Refs.Pulls {
				if _, ok := prowJobsForPRs[pull.Number]; !ok {
					prowJobsForPRs[pull.Number] = prowJobsByContext{
						successfulBatchJob:   make(map[string]prowapi.ProwJob),
						pendingPresubmitJobs: make(map[string]bool),
					}
				}
				prowJobsForPRs[pull.Number].successfulBatchJob[pj.Spec.Context] = pj
			}
		case prowapi.PresubmitJob:
			if jobState != pendingState {
				continue
			}
			for _, pull := range pj.Spec.Refs.Pulls {
				if pr, found := prNums[pull.Number]; found && pr.HeadRefOID == pull.SHA {
					if _, ok := prowJobsForPRs[pr.Number]; !ok {
						prowJobsForPRs[pr.Number] = prowJobsByContext{
							successfulBatchJob:   make(map[string]prowapi.ProwJob),
							pendingPresubmitJobs: make(map[string]bool),
						}
					}
					prowJobsForPRs[pull.Number].pendingPresubmitJobs[pj.Spec.Context] = true
				}
			}
		default:
			continue
		}
	}

	return prowJobsForPRs
}
