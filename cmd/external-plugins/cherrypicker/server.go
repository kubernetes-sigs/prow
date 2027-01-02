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

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"

	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	cherrypicker "sigs.k8s.io/prow/cmd/external-plugins/cherrypicker/lib"
	"sigs.k8s.io/prow/pkg/config"
	"sigs.k8s.io/prow/pkg/git/v2"
	"sigs.k8s.io/prow/pkg/github"
	"sigs.k8s.io/prow/pkg/pluginhelp"
	"sigs.k8s.io/prow/pkg/plugins"
)

const pluginName = "cherrypick"
const defaultLabelPrefix = "cherrypick/"

var cherryPickRe = regexp.MustCompile(`(?m)^(?:/cherrypick|/cherry-pick)\s+(.+)$`)
var releaseNoteRe = regexp.MustCompile(`(?s)(?:Release note\*\*:\s*(?:<!--[^<>]*-->\s*)?` + "```(?:release-note)?|```release-note)(.+?)```")
var titleTargetBranchIndicatorTemplate = `[%s] `

var notOrgMemberMessageTemplate = "only [%s](https://github.com/orgs/%s/people) org members may request cherry picks. If you are already part of the org, make sure to [change](https://github.com/orgs/%s/people?query=%s) your membership to public. Otherwise you can still do the cherry-pick manually. "

type githubClient interface {
	AddLabel(org, repo string, number int, label string) error
	AssignIssue(org, repo string, number int, logins []string) error
	CreateComment(org, repo string, number int, comment string) error
	CreateFork(org, repo string) (string, error)
	CreatePullRequest(org, repo, title, body, head, base string, canModify bool) (int, error)
	CreateIssue(org, repo, title, body string, milestone int, labels, assignees []string) (int, error)
	EnsureFork(forkingUser, org, repo string) (string, error)
	GetPullRequest(org, repo string, number int) (*github.PullRequest, error)
	GetPullRequestPatch(org, repo string, number int) ([]byte, error)
	ListPullRequestCommits(org, repo string, number int) ([]github.RepositoryCommit, error)
	GetPullRequests(org, repo string) ([]github.PullRequest, error)
	GetRepo(owner, name string) (github.FullRepo, error)
	IsMember(org, user string) (bool, error)
	ListIssueComments(org, repo string, number int) ([]github.IssueComment, error)
	ListIssueEvents(org, repo string, number int) ([]github.ListedIssueEvent, error)
	ListReviews(org, repo string, number int) ([]github.Review, error)
	GetIssueLabels(org, repo string, number int) ([]github.Label, error)
	ListOrgMembers(org, role string) ([]github.TeamMember, error)
}

// HelpProvider construct the pluginhelp.PluginHelp for this plugin.
func HelpProvider(_ []config.OrgRepo) (*pluginhelp.PluginHelp, error) {
	pluginHelp := &pluginhelp.PluginHelp{
		Description: `The cherrypick plugin is used for cherrypicking PRs across branches. For every successful cherrypick invocation a new PR is opened against the target branch and assigned to the requester. If the parent PR contains a release note, it is copied to the cherrypick PR. Kind labels (e.g. kind/bug, kind/cleanup) from the original PR are copied into the cherry-pick PR description as /kind commands so the bot can re-apply them.`,
	}
	pluginHelp.AddCommand(pluginhelp.Command{
		Usage:       "/cherrypick [branch]",
		Description: "Cherrypick a PR to a different branch from its body, an issue comment, or a submitted review body. This command works both in merged PRs (the cherrypick PR is opened immediately) and open PRs (the cherrypick PR opens as soon as the original PR merges). If multiple branches are specified, separated by a space, a cherrypick for the first branch will be created with a comment to cherrypick the remaining branches after the first merges.",
		Featured:    true,
		// depends on how the cherrypick server runs; needs auth by default (--allow-all=false)
		WhoCanUse: "Members of the trusted organization for the repo.",
		Examples:  []string{"/cherrypick release-3.9", "/cherry-pick release-1.15", "/cherrypick release-1.6 release-1.5 release-1.4"},
	})
	return pluginHelp, nil
}

// Server implements http.Handler. It validates incoming GitHub webhooks and
// then dispatches them to the appropriate plugins.
type Server struct {
	tokenGenerator func() []byte
	botUser        *github.UserData
	email          string

	gc git.ClientFactory
	// Used for unit testing
	pusher pusher
	ghc    githubClient
	log    logrus.FieldLogger

	// Labels to apply to the cherrypicked PR.
	labels []string
	// Use prow to assign users to cherrypicked PRs.
	prowAssignments bool
	// Allow anybody to do cherrypicks.
	allowAll bool
	// Create an issue on cherrypick conflict.
	issueOnConflict bool
	// Apply the PR as a single squashed commit instead of replaying every
	// commit with `git am`.
	squashCommits bool
	// Set a custom label prefix.
	labelPrefix string

	bare     *http.Client
	patchURL string

	mapLock sync.Mutex
	lockMap map[cherryPickRequest]*sync.Mutex
}

type pusher interface {
	Push(r git.RepoClient, newBranch string, force bool) error
}

type forkPusher struct {
	forkName string
}

func (p *forkPusher) Push(r git.RepoClient, newBranch string, force bool) error {
	return r.PushToNamedFork(p.forkName, newBranch, force)
}

type centralPusher struct{}

func (p *centralPusher) Push(r git.RepoClient, newBranch string, force bool) error {
	return r.PushToCentral(newBranch, force)
}

type cherryPickRequest struct {
	org          string
	repo         string
	pr           int
	targetBranch string
}

// ServeHTTP validates an incoming webhook and puts it into the event channel.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	eventType, eventGUID, payload, ok, _ := github.ValidateWebhook(w, r, s.tokenGenerator)
	if !ok {
		return
	}
	fmt.Fprint(w, "Event received. Have a nice day.")

	if err := s.handleEvent(eventType, eventGUID, payload); err != nil {
		s.log.WithError(err).Error("Error parsing event.")
	}
}

func (s *Server) handleEvent(eventType, eventGUID string, payload []byte) error {
	l := s.log.WithFields(logrus.Fields{
		"event-type":     eventType,
		github.EventGUID: eventGUID,
	})
	switch eventType {
	case "issue_comment":
		var ic github.IssueCommentEvent
		if err := json.Unmarshal(payload, &ic); err != nil {
			return err
		}
		go func() {
			if log, err := s.handleIssueComment(l, ic); err != nil {
				log.WithError(err).Info("Cherry-pick failed.")
			}
		}()
	case "pull_request_review":
		var review github.ReviewEvent
		if err := json.Unmarshal(payload, &review); err != nil {
			return err
		}
		go func() {
			if log, err := s.handleReview(l, review); err != nil {
				log.WithError(err).Info("Cherry-pick failed.")
			}
		}()
	case "pull_request":
		var pr github.PullRequestEvent
		if err := json.Unmarshal(payload, &pr); err != nil {
			return err
		}
		go func() {
			if log, err := s.handlePullRequest(l, pr); err != nil {
				log.WithError(err).Info("Cherry-pick failed.")
			}
		}()
	default:
		l.Debugf("skipping event of type %q", eventType)
	}
	return nil
}

func submittedReview(review github.Review) bool {
	switch github.ReviewState(strings.ToUpper(string(review.State))) {
	case github.ReviewStateApproved, github.ReviewStateChangesRequested, github.ReviewStateCommented, github.ReviewStateDismissed:
		return true
	default:
		return false
	}
}

func reviewComment(review github.Review) github.IssueComment {
	return github.IssueComment{Body: review.Body, User: review.User, HTMLURL: review.HTMLURL, CreatedAt: review.SubmittedAt}
}

func (s *Server) handleReview(log logrus.FieldLogger, event github.ReviewEvent) (logrus.FieldLogger, error) {
	if event.Action != github.ReviewActionSubmitted {
		return log, nil
	}
	return s.handleIssueComment(log, github.IssueCommentEvent{
		Action:  github.IssueCommentActionCreated,
		Repo:    event.Repo,
		Issue:   github.Issue{Number: event.PullRequest.Number, State: event.PullRequest.State, PullRequest: &struct{}{}},
		Comment: reviewComment(event.Review),
	})
}

func (s *Server) handleIssueComment(log logrus.FieldLogger, ic github.IssueCommentEvent) (logrus.FieldLogger, error) {
	// Only consider new comments in PRs.
	if !ic.Issue.IsPullRequest() || ic.Action != github.IssueCommentActionCreated {
		return log, nil
	}

	org := ic.Repo.Owner.Login
	repo := ic.Repo.Name
	num := ic.Issue.Number
	commentAuthor := ic.Comment.User.Login

	log = log.WithFields(logrus.Fields{
		github.OrgLogField:  org,
		github.RepoLogField: repo,
		github.PrLogField:   num,
	})

	// fetch pull request
	pr, err := s.ghc.GetPullRequest(org, repo, num)
	if err != nil {
		return log, fmt.Errorf("failed to get pull request %s/%s#%d: %w", org, repo, num, err)
	}
	baseBranch := pr.Base.Ref
	title := pr.Title
	body := pr.Body

	// Collect all branches for which a PR should be created as an immediate response
	// to it. This excludes all subsequent branches in chained cherrypicks.
	commands := parseComment(ic.Comment)

	// Due to the regular expression, this should never happen.
	if len(commands) == 0 {
		return log, nil
	}

	_, hasInvalidBranch := commands[baseBranch]
	delete(commands, baseBranch)

	// If the user requested multiple cherry-picks, we inform them later if they also included
	// the base branch by mistake.
	if len(commands) == 0 {
		resp := fmt.Sprintf("I cannot cherry-pick the present PR on top of its base branch (`%s`).", baseBranch)
		log.Info(resp)
		return log, s.ghc.CreateComment(org, repo, num, plugins.FormatICResponse(ic.Comment, resp))
	}

	// PR is not yet done, inform the user we will remember their instructions and create PRs later.
	if ic.Issue.State != "closed" {
		if !s.allowAll {
			// Only members should be able to do cherry-picks.
			ok, err := s.ghc.IsMember(org, commentAuthor)
			if err != nil {
				return log, err
			}
			if !ok {
				resp := fmt.Sprintf(notOrgMemberMessageTemplate, org, org, org, commentAuthor)
				log.Info(resp)
				return log, s.ghc.CreateComment(org, repo, num, plugins.FormatICResponse(ic.Comment, resp))
			}
		}

		var branchNames []string
		for _, branch := range sets.List(sets.KeySet(commands)) {
			branchNames = append(branchNames, fmt.Sprintf("`%s`", branch))
		}

		var resp string
		if len(branchNames) == 1 {
			resp = fmt.Sprintf("once the present PR merges, I will cherry-pick it on top of %s in a new PR and assign it to you.", branchNames[0])
		} else {
			resp = fmt.Sprintf("once the present PR merges, I will cherry-pick it on top of %s in new PRs and assign them to you.", strings.Join(branchNames, ", "))
		}
		if hasInvalidBranch {
			resp += fmt.Sprintf(" I cannot cherry-pick it on top of `%s` because that is already its base branch.", baseBranch)
		}

		log.Info(resp)
		return log, s.ghc.CreateComment(org, repo, num, plugins.FormatICResponse(ic.Comment, resp))
	}

	// Cherry-pick only merged PRs.
	if !pr.Merged {
		resp := "cannot cherry-pick an unmerged PR"
		log.Info(resp)
		return log, s.ghc.CreateComment(org, repo, num, plugins.FormatICResponse(ic.Comment, resp))
	}

	if !s.allowAll {
		// Only org members should be able to do cherry-picks.
		ok, err := s.ghc.IsMember(org, commentAuthor)
		if err != nil {
			return log, err
		}
		if !ok {
			resp := fmt.Sprintf(notOrgMemberMessageTemplate, org, org, org, commentAuthor)
			log.Info(resp)
			return log, s.ghc.CreateComment(org, repo, num, plugins.FormatICResponse(ic.Comment, resp))
		}
	}

	// If the user requested multiple cherry-picks and one of them was invalid, warn them about it.
	if hasInvalidBranch {
		resp := fmt.Sprintf("I cannot cherry-pick the present PR on top of its base branch (`%s`).", baseBranch)
		log.Info(resp)

		if err := s.ghc.CreateComment(org, repo, num, plugins.FormatICResponse(ic.Comment, resp)); err != nil {
			log.WithError(err).WithField("response", resp).Error("Failed to create comment.")
		}
	}

	// A failure in one cherry-pick must NOT prevent processing of the remaining
	// targets, so we collect errors and continue the loop.
	var errs []error

	for _, targetBranch := range sets.List(sets.KeySet(commands)) {
		branchLog := log.WithFields(logrus.Fields{
			"requester":     ic.Comment.User.Login,
			"target_branch": targetBranch,
		})
		branchLog.Debug("Cherrypick request.")

		if err := s.handle(branchLog, ic.Comment.User.Login, &ic.Comment, org, repo, targetBranch, baseBranch, commands[targetBranch], title, body, num); err != nil {
			errs = append(errs, fmt.Errorf("failed to handle cherrypick for %s: %w", targetBranch, err))
			continue
		}
	}

	return log, utilerrors.NewAggregate(errs)
}

type cherrypickCommands map[string][]string

func parseComment(comment github.IssueComment) cherrypickCommands {
	cmds := cherrypickCommands{}

	for _, match := range cherryPickRe.FindAllStringSubmatch(comment.Body, -1) {
		targetBranches := strings.Fields(match[1])
		targetBranch := targetBranches[0]

		cmds[targetBranch] = targetBranches[1:]
	}

	return cmds
}

func (s *Server) handlePullRequest(log logrus.FieldLogger, pre github.PullRequestEvent) (logrus.FieldLogger, error) {
	switch pre.Action {
	case github.PullRequestActionLabeled:
		return s.handlePullRequestLabelAdded(log, pre)
	case github.PullRequestActionClosed:
		return s.handlePullRequestClosed(log, pre)
	default:
		return log, nil
	}
}

func (s *Server) handlePullRequestLabelAdded(log logrus.FieldLogger, pre github.PullRequestEvent) (logrus.FieldLogger, error) {
	pr := pre.PullRequest
	// Ignore non cherrypick labels
	if pre.Label.Name == "" || !strings.HasPrefix(pre.Label.Name, s.labelPrefix) {
		return log, nil
	}
	org := pr.Base.Repo.Owner.Login
	repo := pr.Base.Repo.Name
	num := pr.Number
	baseBranch := pr.Base.Ref
	targetBranch := strings.TrimPrefix(pre.Label.Name, s.labelPrefix)
	log = log.WithFields(logrus.Fields{
		github.OrgLogField:  org,
		github.RepoLogField: repo,
		github.PrLogField:   num,
	})
	prAuthor := pr.User.Login
	labeler := pre.Sender

	membership := map[string]bool{}
	if !s.allowAll {
		for _, user := range []string{prAuthor, labeler.Login} {
			if _, done := membership[user]; done || user == "" {
				continue
			}
			ok, err := s.ghc.IsMember(org, user)
			if err != nil {
				return log, err
			}
			membership[user] = ok
		}
	}
	requester, allowed := s.labelRequester(prAuthor, labeler, func(user string) bool {
		return s.allowAll || membership[user]
	})
	if !allowed {
		// Only org members should be able to do cherry-picks.
		rejected := prAuthor
		if labeler.Login != "" {
			rejected = labeler.Login
		}
		resp := fmt.Sprintf(notOrgMemberMessageTemplate, org, org, org, rejected)
		if err := s.createComment(log, org, repo, num, nil, resp); err != nil {
			log.WithError(err).WithField("response", resp).Error("Failed to create comment.")
		}
		return log, nil
	}
	if targetBranch == baseBranch {
		resp := fmt.Sprintf("base branch (%s) needs to differ from target branch (%s)", baseBranch, targetBranch)
		return log, s.createComment(log, org, repo, num, nil, resp)
	}

	// Cherry-pick only merged PRs.
	if !pr.Merged {
		resp := fmt.Sprintf(
			"@%s once the present PR merges, I will cherry-pick it on top of `%s` in a new PR and assign it to you.",
			requester,
			targetBranch,
		)
		return log, s.createComment(log, org, repo, num, nil, resp)
	}

	return log, s.handle(
		log.WithFields(logrus.Fields{
			"requester":     requester,
			"target_branch": targetBranch,
		}),
		requester,
		nil,
		org,
		repo,
		targetBranch,
		baseBranch,
		nil,
		pr.Title,
		pr.Body,
		num,
	)
}

func (s *Server) handlePullRequestClosed(log logrus.FieldLogger, pre github.PullRequestEvent) (logrus.FieldLogger, error) {
	pr := pre.PullRequest
	if !pr.Merged || pr.MergeSHA == nil {
		return log, nil
	}

	org := pr.Base.Repo.Owner.Login
	repo := pr.Base.Repo.Name
	baseBranch := pr.Base.Ref
	num := pr.Number
	title := pr.Title
	body := pr.Body

	log = log.WithFields(logrus.Fields{
		github.OrgLogField:  org,
		github.RepoLogField: repo,
		github.PrLogField:   num,
	})

	comments, err := s.ghc.ListIssueComments(org, repo, num)
	if err != nil {
		return log, fmt.Errorf("failed to list comments: %w", err)
	}

	reviews, err := s.ghc.ListReviews(org, repo, num)
	if err != nil {
		return log, fmt.Errorf("failed to list reviews: %w", err)
	}
	for _, review := range reviews {
		if submittedReview(review) {
			comments = append(comments, reviewComment(review))
		}
	}

	slices.SortStableFunc(comments, func(a, b github.IssueComment) int { return a.CreatedAt.Compare(b.CreatedAt) })

	// requester -> target branch -> issue comment
	requesterToComments := make(map[string]map[string]*github.IssueComment)
	// target branch -> chain branches (eg. "release-1.6" -> []string{"release-1.5", "release-1.4"})
	targetBranchToChainBranches := make(map[string][]string)

	// treat PR body/description as a comment
	comments = append([]github.IssueComment{{
		Body: body,
		User: pr.User,
	}}, comments...)

	// first look for our special comments
	for _, comment := range comments {
		commands := parseComment(comment)

		for targetBranch := range commands {
			if requesterToComments[comment.User.Login] == nil {
				requesterToComments[comment.User.Login] = make(map[string]*github.IssueComment)
			}
			requesterToComments[comment.User.Login][targetBranch] = &comment
		}
	}
	labels, err := s.ghc.GetIssueLabels(org, repo, num)
	if err != nil {
		return log, fmt.Errorf("failed to get issue labels: %w", err)
	}
	var cherrypickLabels []string
	for _, label := range labels {
		if strings.HasPrefix(label.Name, s.labelPrefix) {
			cherrypickLabels = append(cherrypickLabels, label.Name)
		}
	}
	if len(requesterToComments) == 0 && len(cherrypickLabels) == 0 {
		return log, nil
	}
	// Figure out membership.
	isMember := func(string) bool { return true }
	if !s.allowAll {
		// TODO: Possibly cache this.
		members, err := s.ghc.ListOrgMembers(org, "all")
		if err != nil {
			return log, err
		}
		isMember = func(user string) bool {
			return slices.ContainsFunc(members, func(member github.TeamMember) bool {
				return user == member.Login
			})
		}
		for requester := range requesterToComments {
			if !isMember(requester) {
				delete(requesterToComments, requester)
			}
		}
	}
	for _, comment := range comments {
		if _, allowed := requesterToComments[comment.User.Login]; !allowed {
			continue
		}
		for target, chain := range parseComment(comment) {
			if len(chain) > 0 {
				targetBranchToChainBranches[target] = chain
			}
		}
	}
	// Labels are attributed to whoever added them, falling back to the PR author.
	labelers := map[string]github.User{}
	if len(cherrypickLabels) > 0 {
		events, err := s.ghc.ListIssueEvents(org, repo, num)
		if err != nil {
			log.WithError(err).Warn("Failed to list issue events, attributing cherrypick labels to the PR author.")
		}
		for _, event := range events {
			if event.Event == github.IssueActionLabeled && strings.HasPrefix(event.Label.Name, s.labelPrefix) {
				labelers[event.Label.Name] = event.Actor
			}
		}
	}
	for _, label := range cherrypickLabels {
		requester, allowed := s.labelRequester(pr.User.Login, labelers[label], isMember)
		if !allowed {
			continue
		}
		if requesterToComments[requester] == nil {
			requesterToComments[requester] = make(map[string]*github.IssueComment)
		}
		requesterToComments[requester][label[len(s.labelPrefix):]] = nil // leave this nil which indicates a label-initiated cherry-pick
	}
	if len(requesterToComments) == 0 {
		return log, nil
	}

	// Handle multiple comments serially. Make sure to filter out
	// comments targeting the same branch.
	handledBranches := make(map[string]bool)
	var errs []error
	for requester, branches := range requesterToComments {
		for targetBranch, ic := range branches {
			if handledBranches[targetBranch] {
				// Branch already handled. Skip.
				continue
			}
			if targetBranch == baseBranch {
				resp := fmt.Sprintf("base branch (%s) needs to differ from target branch (%s)", baseBranch, targetBranch)
				log.Info(resp)
				if err := s.createComment(log, org, repo, num, ic, resp); err != nil {
					log.WithError(err).WithField("response", resp).Error("Failed to create comment.")
				}
				continue
			}
			handledBranches[targetBranch] = true
			branchLog := log.WithFields(logrus.Fields{
				"requester":     requester,
				"target_branch": targetBranch,
			})
			branchLog.Debug("Cherrypick request.")
			err := s.handle(branchLog, requester, ic, org, repo, targetBranch, baseBranch, targetBranchToChainBranches[targetBranch], title, body, num)
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to create cherrypick: %w", err))
			}
		}
	}
	return log, utilerrors.NewAggregate(errs)
}

// labelRequester returns the user a label-initiated cherry-pick is attributed to
// (and assigned to) and whether the request is allowed. The user who added the
// label is preferred when they are an org member and not a bot; otherwise the PR
// author is used. The request is allowed if either of them is an org member, as
// adding a label already requires write access to the repo.
func (s *Server) labelRequester(prAuthor string, labeler github.User, isMember func(string) bool) (string, bool) {
	labelerOK := labeler.Login != "" && isMember(labeler.Login)
	if labelerOK && !s.isBot(labeler) {
		return labeler.Login, true
	}
	return prAuthor, labelerOK || isMember(prAuthor)
}

func (s *Server) isBot(u github.User) bool {
	if u.Type == github.UserTypeBot {
		return true
	}
	return s.botUser != nil && github.NormLogin(u.Login) == github.NormLogin(s.botUser.Login)
}

var cherryPickBranchFmt = "cherry-pick-%d-to-%s"

func (s *Server) handle(logger logrus.FieldLogger, requester string, comment *github.IssueComment, org, repo, targetBranch, baseBranch string, chainBranches []string, title, body string, num int) error {
	var lock *sync.Mutex
	func() {
		s.mapLock.Lock()
		defer s.mapLock.Unlock()
		if _, ok := s.lockMap[cherryPickRequest{org, repo, num, targetBranch}]; !ok {
			if s.lockMap == nil {
				s.lockMap = map[cherryPickRequest]*sync.Mutex{}
			}
			s.lockMap[cherryPickRequest{org, repo, num, targetBranch}] = &sync.Mutex{}
		}
		lock = s.lockMap[cherryPickRequest{org, repo, num, targetBranch}]
	}()
	lock.Lock()
	defer lock.Unlock()

	p, pushOrg, err := s.getPusherAndOrg(logger, org, repo)
	if err != nil {
		logger.WithError(err).Warn("failed get pusher")
		resp := fmt.Sprintf("cannot decide how to push into %s/%s: %v", org, repo, err)
		return s.createComment(logger, org, repo, num, comment, resp)
	}

	if s.pusher != nil {
		p = s.pusher
	}

	// Clone the repo, checkout the target branch.
	startClone := time.Now()
	r, err := s.gc.ClientFor(org, repo)
	if err != nil {
		return fmt.Errorf("failed to get git client for %s/%s: %w", org, repo, err)
	}
	defer func() {
		if err := r.Clean(); err != nil {
			logger.WithError(err).Error("Error cleaning up repo.")
		}
	}()
	if err := r.Checkout(targetBranch); err != nil {
		logger.WithError(err).Warn("failed to checkout target branch")
		resp := fmt.Sprintf("cannot checkout `%s`: %v", targetBranch, err)
		return s.createComment(logger, org, repo, num, comment, resp)
	}
	logger.WithField("duration", time.Since(startClone)).Info("Cloned and checked out target branch.")

	// The normal path replays the PR's commits with `git am`, so fetch the
	// per-commit mbox patch. The squash path instead applies the PR's net diff
	// and fetches what it needs itself.
	var localPath string
	if !s.squashCommits {
		localPath, err = s.getPatch(org, repo, targetBranch, num)
		if err != nil {
			logger.WithError(err).Errorf("Failed to get patch for %s/%s#%d", org, repo, num)
			return s.createComment(logger, org, repo, num, comment, fmt.Sprintf("Failed to get PR patch from GitHub. This PR will need to be manually cherrypicked.\n<details><summary>Error message</summary>%v</details>", err))
		}
	}

	if err := r.Config("user.name", s.botUser.Login); err != nil {
		return fmt.Errorf("failed to configure git user: %w", err)
	}
	email := s.email
	if email == "" {
		email = s.botUser.Email
	}
	if err := r.Config("user.email", email); err != nil {
		return fmt.Errorf("failed to configure git email: %w", err)
	}

	// New branch for the cherry-pick.
	newBranch := fmt.Sprintf(cherryPickBranchFmt, num, targetBranch)

	// Check if that branch already exists, which means there is already a PR for that cherry-pick.
	if r.BranchExists(newBranch) {
		// Find the PR and link to it.
		prs, err := s.ghc.GetPullRequests(org, repo)
		if err != nil {
			return fmt.Errorf("failed to get pullrequests for %s/%s: %w", org, repo, err)
		}
		for _, pr := range prs {
			if pr.Head.Ref == fmt.Sprintf("%s:%s", s.botUser.Login, newBranch) {
				logger.WithField("preexisting_cherrypick", pr.HTMLURL).Info("PR already has cherrypick")
				resp := fmt.Sprintf("Looks like #%d has already been cherry picked in %s", num, pr.HTMLURL)
				return s.createComment(logger, org, repo, num, comment, resp)
			}
		}
	}

	// Create the branch for the cherry-pick.
	if err := r.CheckoutNewBranch(newBranch); err != nil {
		return fmt.Errorf("failed to checkout %s: %w", newBranch, err)
	}

	// Title for GitHub issue/PR.
	titleTargetBranchIndicator := fmt.Sprintf(titleTargetBranchIndicatorTemplate, targetBranch)
	title = fmt.Sprintf("%s%s", titleTargetBranchIndicator, omitBaseBranchFromTitle(title, baseBranch))

	// Apply the patch: either replay every commit with `git am`, or apply the
	// PR's net diff as a single squashed commit when squashCommits is enabled.
	var applyErr error
	if s.squashCommits {
		applyErr = s.applySquashed(logger, r, org, repo, num, baseBranch, title)
	} else {
		applyErr = r.Am(localPath)
	}
	if errors.Is(applyErr, errSquashMetadata) {
		logger.WithError(applyErr).Warn("failed to fetch PR metadata for squash")
		resp := fmt.Sprintf("Failed to cherry-pick #%d: could not fetch PR metadata from GitHub. This PR will need to be manually cherrypicked.\n<details><summary>Error message</summary>%v</details>", num, applyErr)
		return s.createComment(logger, org, repo, num, comment, resp)
	}
	if err := applyErr; err != nil {
		errs := []error{fmt.Errorf("failed to `git am`: %w", err)}
		logger.WithError(err).Warn("failed to apply PR on top of target branch")
		resp := fmt.Sprintf("#%d failed to apply on top of branch %q:\n```\n%v\n```", num, targetBranch, err)
		if err := s.createComment(logger, org, repo, num, comment, resp); err != nil {
			errs = append(errs, fmt.Errorf("failed to create comment: %w", err))
		}

		if s.issueOnConflict {
			resp = fmt.Sprintf("Manual cherrypick required.\n\n%v", resp)
			if err := s.createIssue(logger, org, repo, title, resp, num, comment, nil, []string{requester}); err != nil {
				errs = append(errs, fmt.Errorf("failed to create issue: %w", err))
			}
		}

		return utilerrors.NewAggregate(errs)
	}

	// Push the new branch
	if err := p.Push(r, newBranch, true); err != nil {
		logger.WithError(err).Warn("failed to push chery-picked changes to GitHub")
		resp := fmt.Sprintf("failed to push cherry-picked changes in GitHub: %v", err)
		return utilerrors.NewAggregate([]error{err, s.createComment(logger, org, repo, num, comment, resp)})
	}

	// Open a PR in GitHub.
	var kindLabels []string
	if labels, err := s.ghc.GetIssueLabels(org, repo, num); err != nil {
		logger.WithError(err).Debug("Failed to get issue labels, omitting kind commands from cherry-pick PR body.")
	} else {
		kindLabels = kindLabelsFromIssueLabels(labels)
	}
	var cherryPickBody string
	if s.prowAssignments {
		cherryPickBody = cherrypicker.CreateCherrypickBody(num, requester, releaseNoteFromParentPR(body), chainBranches, kindLabels)
	} else {
		cherryPickBody = cherrypicker.CreateCherrypickBody(num, "", releaseNoteFromParentPR(body), chainBranches, kindLabels)
	}

	head := fmt.Sprintf("%s:%s", pushOrg, newBranch)
	if pushOrg == org {
		head = newBranch
	}

	createdNum, err := s.ghc.CreatePullRequest(org, repo, title, cherryPickBody, head, targetBranch, true)
	if err != nil {
		logger.WithError(err).Warn("failed to create new pull request")
		resp := fmt.Sprintf("new pull request could not be created: %v", err)
		return utilerrors.NewAggregate([]error{err, s.createComment(logger, org, repo, num, comment, resp)})
	}
	logger = logger.WithField("new_pull_request_number", createdNum)
	resp := fmt.Sprintf("new pull request created: #%d", createdNum)
	logger.Info("new pull request created")
	if err := s.createComment(logger, org, repo, num, comment, resp); err != nil {
		return fmt.Errorf("failed to create comment: %w", err)
	}
	for _, label := range s.labels {
		if err := s.ghc.AddLabel(org, repo, createdNum, label); err != nil {
			return fmt.Errorf("failed to add label %s: %w", label, err)
		}
	}
	if s.prowAssignments {
		if err := s.ghc.AssignIssue(org, repo, createdNum, []string{requester}); err != nil {
			logger.WithError(err).Warn("failed to assign to new PR")
			// Ignore returning errors on failure to assign as this is most likely
			// due to users not being members of the org so that they can't be assigned
			// in PRs.
			return nil
		}
	}
	return nil
}

// omitBaseBranchFromTitle returns the title without the base branch's
// indicator, if there is one. We do this to avoid long cherry-pick titles when
// doing a backport of a backport.
//
// Example of long cherry-pick titles:
// Original PR title: "Hello world"
// Backport to release-9.9 title: "[release-9.9] Hello world"
// Backport to release-9.8 title: "[release-9.8] [release-9.9] Hello world"
//
// This function helps by making the second backport title
// be "[release-9.8] Hello world" instead, by deleting the first occurrence
// of "[release-9.9]" from the first backport's title.
//
// When baseBranch is empty, this function simply returns the title as-is for convenience.
func omitBaseBranchFromTitle(title, baseBranch string) string {
	if baseBranch == "" {
		return title
	}

	return strings.Replace(title, fmt.Sprintf(titleTargetBranchIndicatorTemplate, baseBranch), "", 1)
}

func (s *Server) createComment(l logrus.FieldLogger, org, repo string, num int, comment *github.IssueComment, resp string) error {
	if err := func() error {
		if comment != nil {
			return s.ghc.CreateComment(org, repo, num, plugins.FormatICResponse(*comment, resp))
		}
		return s.ghc.CreateComment(org, repo, num, fmt.Sprintf("In response to a cherrypick label: %s", resp))
	}(); err != nil {
		l.WithError(err).Warn("failed to create comment")
		return err
	}
	l.Debug("Created comment")
	return nil
}

// createIssue creates an issue on GitHub.
func (s *Server) createIssue(l logrus.FieldLogger, org, repo, title, body string, num int, comment *github.IssueComment, labels, assignees []string) error {
	issueNum, err := s.ghc.CreateIssue(org, repo, title, body, 0, labels, assignees)
	if err != nil {
		return s.createComment(l, org, repo, num, comment, fmt.Sprintf("new issue could not be created for failed cherrypick: %v", err))
	}

	return s.createComment(l, org, repo, num, comment, fmt.Sprintf("new issue created for failed cherrypick: #%d", issueNum))
}

func (s *Server) getPusherAndOrg(l logrus.FieldLogger, org, repo string) (pusher, string, error) {
	// fork repo if it doesn't exist
	forkName, err := s.ghc.EnsureFork(s.botUser.Login, org, repo)
	if err != nil && !github.IsForbidden(err) {
		return nil, "", fmt.Errorf("failed to ensure fork exists: %w", err)
	}

	// private repos cannot be forked because by default it's denied on org level.
	// Push into the same org/repo as used for the cherry pick if it's forbidden
	if github.IsForbidden(err) {
		l.Warnf("forking repo %s/%s is forbidden, pushing cherrypick branch into the same repo", org, repo)
		return &centralPusher{}, org, nil
	}
	return &forkPusher{
		forkName: forkName,
	}, s.botUser.Login, nil
}

// getPatch gets the patch for the provided PR and creates a local
// copy of it. It returns its location in the filesystem and any
// encountered error.
func (s *Server) getPatch(org, repo, targetBranch string, num int) (string, error) {
	patch, err := s.ghc.GetPullRequestPatch(org, repo, num)
	if err != nil {
		return "", err
	}

	localPath := fmt.Sprintf("/tmp/%s_%s_%d_%s.patch", org, repo, num, normalize(targetBranch))
	if err := os.WriteFile(localPath, patch, 0644); err != nil {
		return "", err
	}

	return localPath, nil
}

// errSquashMetadata marks a failure to fetch PR authorship metadata, as opposed
// to a diff that does not apply. The caller reports it plainly instead of as a
// cherry-pick conflict.
var errSquashMetadata = errors.New("failed to fetch PR metadata for squash")

// applySquashed applies the PR's net change as a single commit, mirroring
// GitHub's squash-merge. It diffs GitHub's three-dot PR diff, the merge-base of
// the PR's base commit (`pr.Base.SHA`) and the head to the head, and applies it
// with `git apply --3way`. So a multi-commit PR whose commits rewrite the same
// lines is resolved once against the target branch instead of per commit (the
// point of #1011). The merge-base excludes base-branch commits the PR does not
// contain (so they are not reverted) and is correct for PRs merged with a merge
// commit. `--binary` carries binary file contents. The commit is attributed to
// the PR author with other authors kept as Co-authored-by trailers.
func (s *Server) applySquashed(logger logrus.FieldLogger, r git.RepoClient, org, repo string, num int, baseBranch, title string) error {
	// Fetch authorship metadata before touching the tree so a GitHub error
	// aborts the cherry-pick instead of committing with the bot as author and
	// only the title as the message.
	commits, err := s.ghc.ListPullRequestCommits(org, repo, num)
	if err != nil {
		return fmt.Errorf("%w: list commits for #%d: %v", errSquashMetadata, num, err)
	}
	pr, err := s.ghc.GetPullRequest(org, repo, num)
	if err != nil {
		return fmt.Errorf("%w: get PR #%d: %v", errSquashMetadata, num, err)
	}
	// ListPullRequestCommits caps at 250 and returns the newest ones without an
	// error. On a larger PR the oldest commits are missing, so authorship and
	// the bullet list would be wrong; bail out rather than mis-attribute.
	if pr == nil || pr.Base.SHA == "" {
		return fmt.Errorf("%w: PR #%d missing base SHA", errSquashMetadata, num)
	}
	if len(commits) < pr.Commits {
		return fmt.Errorf("%w: #%d has %d commits but only %d returned (GitHub caps at 250)", errSquashMetadata, num, pr.Commits, len(commits))
	}

	// Fetch the base branch (so pr.Base.SHA and its history are present) and the
	// PR head, then diff from their merge-base to the head: GitHub's three-dot PR
	// diff. This excludes base commits the PR does not contain and works when the
	// PR was merged with a merge commit.
	if err := r.FetchRef(baseBranch); err != nil {
		return fmt.Errorf("failed to fetch base branch %q: %w", baseBranch, err)
	}
	if err := r.FetchRef(fmt.Sprintf("pull/%d/head", num)); err != nil {
		return fmt.Errorf("failed to fetch PR #%d head: %w", num, err)
	}
	head, err := r.RevParse("FETCH_HEAD")
	if err != nil {
		return fmt.Errorf("failed to resolve PR #%d head: %w", num, err)
	}
	base, err := r.MergeBase(pr.Base.SHA, strings.TrimSpace(head))
	if err != nil {
		return fmt.Errorf("failed to find merge-base of PR #%d: %w", num, err)
	}
	diff, err := r.BinaryDiff(base, strings.TrimSpace(head))
	if err != nil {
		return fmt.Errorf("failed to diff PR #%d net change: %w", num, err)
	}
	diffPath := fmt.Sprintf("/tmp/%s_%s_%d.squash.diff", org, repo, num)
	if err := os.WriteFile(diffPath, diff, 0644); err != nil {
		return fmt.Errorf("failed to write diff for PR #%d: %w", num, err)
	}
	defer os.Remove(diffPath)

	// Apply the net change as one staged tree. On conflict Apply resets the
	// tree and returns an error, so the caller reports a normal failed apply.
	if err := r.Apply(diffPath); err != nil {
		return err
	}

	// Attribute the commit to the PR author, mirroring GitHub's squash-merge on
	// the main branch (not the bot that runs the cherry-pick).
	author := primaryAuthor(commits, pr.User.Login)

	message := squashCommitMessage(title, commits, author)
	// `-s` adds the bot's Signed-off-by for DCO; the per-commit sign-offs are
	// lost on squash.
	return r.CommitWithAuthor(message, author, true)
}

// primaryAuthor returns the "Name <email>" to attribute the squashed commit to:
// the commit whose GitHub login matches the PR author, else the oldest commit's
// author (commits are returned oldest first).
func primaryAuthor(commits []github.RepositoryCommit, prAuthorLogin string) string {
	if prAuthorLogin != "" {
		for _, c := range commits {
			if strings.EqualFold(c.Author.Login, prAuthorLogin) && c.Commit.Author.Name != "" {
				return authorOf(c)
			}
		}
	}
	for _, c := range commits {
		if c.Commit.Author.Name != "" {
			return authorOf(c)
		}
	}
	return ""
}

func authorOf(c github.RepositoryCommit) string {
	return fmt.Sprintf("%s <%s>", c.Commit.Author.Name, c.Commit.Author.Email)
}

// squashCommitMessage builds the message for the squashed commit. A
// single-commit PR keeps its original message verbatim; a multi-commit PR uses
// the PR title as the subject plus a bullet per original commit. Every author
// other than the primary (commit) author, plus any existing Co-authored-by
// trailers, is merged into a single trailer block so GitHub still credits them.
func squashCommitMessage(title string, commits []github.RepositoryCommit, primary string) string {
	var base string
	if len(commits) == 1 {
		base = strings.TrimRight(commits[0].Commit.Message, "\n")
	} else {
		base = title
		if bodies := commitBullets(commits); bodies != "" {
			base += "\n\n" + bodies
		}
	}
	return appendCoAuthors(base, coAuthoredByTrailers(commits, primary))
}

// commitBullets renders each original commit as a bullet (subject plus its body
// indented two spaces), oldest first (the order GitHub returns them). It matches
// the kueue cherry-pick script's `git log --reverse --format='* %s%n%w(0,2,2)%b'`
// byte for byte: blank runs inside a body collapse to a single indented blank
// line, and commits are separated by one bare blank line.
func commitBullets(commits []github.RepositoryCommit) string {
	var blocks []string
	for _, c := range commits {
		msg := strings.TrimRight(c.Commit.Message, "\n")
		if strings.TrimSpace(msg) == "" {
			continue
		}
		subject, body, _ := strings.Cut(msg, "\n")
		block := append([]string{"* " + subject}, indentBody(body)...)
		blocks = append(blocks, strings.Join(block, "\n"))
	}
	return strings.Join(blocks, "\n\n")
}

// indentBody renders a commit body the way git's `%w(0,2,2)%b` does: the single
// blank line separating subject from body is dropped, every content line is
// indented two spaces, and each run of blank lines becomes one indented blank
// line. Leading and trailing blank runs are dropped.
func indentBody(body string) []string {
	body = strings.Trim(strings.TrimPrefix(body, "\n"), "\n")
	if body == "" {
		return nil
	}
	var out []string
	prevBlank := false
	for line := range strings.SplitSeq(body, "\n") {
		if strings.TrimSpace(line) == "" {
			if !prevBlank {
				out = append(out, "  ")
			}
			prevBlank = true
			continue
		}
		out = append(out, "  "+line)
		prevBlank = false
	}
	return out
}

// coAuthoredByTrailers returns the deduplicated, sorted Co-authored-by trailers
// for every commit author and every existing Co-authored-by trailer, excluding
// the primary author (who is the commit author, not a co-author).
func coAuthoredByTrailers(commits []github.RepositoryCommit, primary string) []string {
	primaryTrailer := "co-authored-by: " + strings.ToLower(primary)
	set := sets.New[string]()
	for _, c := range commits {
		if name := c.Commit.Author.Name; name != "" {
			set.Insert(fmt.Sprintf("Co-authored-by: %s <%s>", name, c.Commit.Author.Email))
		}
		for line := range strings.SplitSeq(c.Commit.Message, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(strings.ToLower(trimmed), "co-authored-by:") {
				set.Insert(trimmed)
			}
		}
	}
	var out []string
	for _, t := range sets.List(set) {
		if strings.ToLower(t) == primaryTrailer {
			continue
		}
		out = append(out, t)
	}
	return out
}

// appendCoAuthors merges the trailers into the message, skipping any already
// present. If the message's last paragraph is already a trailer block they join
// it, otherwise they start a new block, so a verbatim single-commit message's
// existing trailers are not split into two blocks.
func appendCoAuthors(base string, trailers []string) string {
	if len(trailers) == 0 {
		return base
	}
	base = strings.TrimRight(base, "\n")
	// Dedup only against the message's final trailer block. Scanning the whole
	// message would match a `Co-authored-by:` line that is now an indented
	// bullet body, and wrongly drop a still-needed trailer.
	existing := sets.New[string]()
	for _, line := range lastTrailerBlock(base) {
		existing.Insert(strings.ToLower(line))
	}
	var add []string
	for _, t := range trailers {
		if !existing.Has(strings.ToLower(t)) {
			add = append(add, t)
		}
	}
	if len(add) == 0 {
		return base
	}
	sep := "\n\n"
	if len(existing) > 0 {
		sep = "\n"
	}
	return base + sep + strings.Join(add, "\n")
}

// lastTrailerBlock returns the lines of the message's final paragraph when every
// one looks like a git trailer ("Key: value"), else nil. Indented lines (e.g.
// bullet bodies) are not trailers, so a bullet block returns nil.
func lastTrailerBlock(message string) []string {
	para := message
	if idx := strings.LastIndex(message, "\n\n"); idx >= 0 {
		para = message[idx+2:]
	}
	lines := strings.Split(strings.TrimSpace(para), "\n")
	if len(lines) == 0 || lines[0] == "" {
		return nil
	}
	for _, line := range lines {
		key, _, ok := strings.Cut(line, ": ")
		if !ok || key == "" || strings.ContainsAny(key, " \t") {
			return nil
		}
	}
	return lines
}

func normalize(input string) string {
	return strings.ReplaceAll(input, "/", "-")
}

// releaseNoteNoteFromParentPR gets the release note from the
// parent PR and formats it as per the PR template so that
// it can be copied to the cherry-pick PR.
func releaseNoteFromParentPR(body string) string {
	potentialMatch := releaseNoteRe.FindStringSubmatch(body)
	if potentialMatch == nil {
		return ""
	}
	return fmt.Sprintf("```release-note\n%s\n```", strings.TrimSpace(potentialMatch[1]))
}

const kindLabelPrefix = "kind/"

// kindLabelsFromIssueLabels returns the kind names (without "kind/" prefix) from
// the given labels, deduplicated and sorted. Labels that are not kind/* or have
// an empty name after stripping the prefix are skipped.
func kindLabelsFromIssueLabels(labels []github.Label) []string {
	kindSet := sets.New[string]()
	for _, label := range labels {
		if !strings.HasPrefix(label.Name, kindLabelPrefix) {
			continue
		}
		name := strings.TrimPrefix(label.Name, kindLabelPrefix)
		if name != "" {
			kindSet.Insert(name)
		}
	}
	return sets.List(kindSet)
}
