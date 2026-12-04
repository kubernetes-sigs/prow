/*
Copyright 2026 The Kubernetes Authors.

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
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"

	"sigs.k8s.io/prow/pkg/config"
)

const (
	// Keep the field limit in sync with batchSearchQuery's search aliases.
	maxBatchedQueries    = 5
	maxBatchedQueryBytes = 4096
)

type indexedQuery struct {
	index int
	text  string
}

type searchQueryGroup struct {
	org     string
	queries []indexedQuery
}

func (g searchQueryGroup) size() int {
	var size int
	for _, query := range g.queries {
		size += len(query.text)
	}
	return size
}

func (g searchQueryGroup) id() string {
	var indices []string
	for _, query := range g.queries {
		indices = append(indices, strconv.Itoa(query.index))
	}
	return strings.Join(indices, ",")
}

// groupSearchQueries preserves authentication boundaries and input order.
// GitHub Apps must never combine searches from different installations.
func groupSearchQueries(queries []config.TideQuery, usesAppsAuth bool) []searchQueryGroup {
	byOrg := map[string][]indexedQuery{}
	for i, query := range queries {
		scoped := map[string]string{"": query.Query()}
		if usesAppsAuth {
			scoped = query.OrgQueries()
		}
		for org, text := range scoped {
			byOrg[org] = append(byOrg[org], indexedQuery{index: i, text: text})
		}
	}
	var result []searchQueryGroup
	for _, org := range sets.List(sets.KeySet(byOrg)) {
		group := searchQueryGroup{org: org}
		for _, query := range byOrg[org] {
			if len(group.queries) > 0 &&
				(len(group.queries) >= maxBatchedQueries || group.size()+len(query.text) > maxBatchedQueryBytes) {
				result = append(result, group)
				group = searchQueryGroup{org: org}
			}
			group.queries = append(group.queries, query)
		}
		if len(group.queries) > 0 {
			result = append(result, group)
		}
	}
	return result
}

func (gi *GitHubProvider) searchGroup(query querier, group searchQueryGroup) ([]PullRequest, error) {
	end := time.Now()
	if len(group.queries) == 1 {
		return gi.search(query, gi.logger, group.queries[0].text, time.Time{}, end, group.org)
	}
	prs, err := gi.searchBatch(query, group, end)
	if err == nil {
		return prs, nil
	}
	gi.logger.WithError(err).WithField("query_ids", group.id()).WithField("org", group.org).Warn("Batched search failed, retrying the original queries.")
	// Discard partial batch results before retrying the original searches.
	prs = nil
	var errs []error
	for _, original := range group.queries {
		results, err := gi.search(query, gi.logger, original.text, time.Time{}, end, group.org)
		prs = append(prs, results...)
		if err != nil {
			errs = append(errs, fmt.Errorf("query %d: %w", original.index, err))
		}
	}
	return prs, utilerrors.NewAggregate(errs)
}

type queryRun struct {
	provider *GitHubProvider
	mut      sync.Mutex
	prs      map[string]CodeReviewCommon
	errs     []error
	shards   queryShardCounts
}

type queryWorker struct {
	run   *queryRun
	group searchQueryGroup
}

func (w queryWorker) execute() error {
	const controller = "sync"
	gi := w.run.provider
	start := time.Now()
	prs, err := gi.searchGroup(gi.ghc.QueryWithGitHubAppsSupport, w.group)
	result := queryResult(err, len(prs))
	id := w.group.id()
	resultString := "success"
	if err != nil {
		resultString = "error"
	}
	tideMetrics.queryResults.WithLabelValues(id, w.group.org, resultString).Inc()
	tideMetrics.queryDuration.WithLabelValues(controller, result).Observe(time.Since(start).Seconds())
	tideMetrics.queryPRsReturned.WithLabelValues(controller).Observe(float64(len(prs)))
	if err != nil {
		tideMetrics.queryErrors.WithLabelValues(controller, id, w.group.org, classifyQueryError(err)).Inc()
	}
	if result == "partial" {
		tideMetrics.queryPartialResults.WithLabelValues(controller, id, w.group.org).Inc()
	}
	w.run.mut.Lock()
	defer w.run.mut.Unlock()
	w.run.shards.add(result)
	if err != nil {
		gi.logger.WithError(err).WithField("query_ids", id).WithField("org", w.group.org).Warn("Search did not return complete results.")
		w.run.errs = append(w.run.errs, fmt.Errorf("queries %s: %w", id, err))
	}
	for _, pr := range prs {
		crc := CodeReviewCommonFromPullRequest(&pr)
		if pr.Merged {
			gi.logger.WithFields(crc.logFields()).Warn("Search returned an already merged PR, ignoring it.")
			tideMetrics.searchMerged.WithLabelValues(crc.Org, crc.Repo).Inc()
			continue
		}
		w.run.prs[prKey(crc)] = *crc
	}
	return nil
}
