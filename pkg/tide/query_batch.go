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
	"context"
	"fmt"
	"time"

	githubql "github.com/shurcooL/githubv4"
	"github.com/sirupsen/logrus"

	"sigs.k8s.io/prow/pkg/github"
)

// Each alias is an independent search with its own query and cursor. Combining
// complete rules with Boolean OR can silently omit PRs that the rules find
// separately. GraphQL aliases batch the transport without changing that search
// boundary. Inactive aliases are skipped, including ones that finished paging.
type batchSearchQuery struct {
	Search0   *searchResult `graphql:"search0: search(type: ISSUE, first: $searchPageSize, after: $cursor0, query: $query0) @include(if: $active0)"`
	Search1   *searchResult `graphql:"search1: search(type: ISSUE, first: $searchPageSize, after: $cursor1, query: $query1) @include(if: $active1)"`
	Search2   *searchResult `graphql:"search2: search(type: ISSUE, first: $searchPageSize, after: $cursor2, query: $query2) @include(if: $active2)"`
	Search3   *searchResult `graphql:"search3: search(type: ISSUE, first: $searchPageSize, after: $cursor3, query: $query3) @include(if: $active3)"`
	Search4   *searchResult `graphql:"search4: search(type: ISSUE, first: $searchPageSize, after: $cursor4, query: $query4) @include(if: $active4)"`
	RateLimit struct {
		Cost      githubql.Int
		Remaining githubql.Int
	}
}

func (q *batchSearchQuery) results() []*searchResult {
	return []*searchResult{q.Search0, q.Search1, q.Search2, q.Search3, q.Search4}
}

type batchSearchState struct {
	cursor *githubql.String
	done   bool
	prs    []PullRequest
}

func (gi *GitHubProvider) searchBatch(query querier, group searchQueryGroup, end time.Time) ([]PullRequest, error) {
	if len(group.queries) < 2 || len(group.queries) > maxBatchedQueries {
		return nil, fmt.Errorf("invalid search batch size %d", len(group.queries))
	}
	states := make([]batchSearchState, len(group.queries))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	log := gi.logger.WithFields(logrus.Fields{"query_ids": group.id(), "org": group.org})
	started := time.Now()
	pageBudget := maxSearchPageSize
	var totalCost, remaining int
	for {
		var active int
		for _, state := range states {
			if !state.done {
				active++
			}
		}
		if active == 0 {
			break
		}
		// Keep the total number of PRs resolved in one request at or below a
		// single ordinary search page, even when all five aliases are active.
		pageSize := pageBudget / active
		vars := map[string]any{
			"searchPageSize": githubql.Int(pageSize),
		}
		for i := range maxBatchedQueries {
			var cursor *githubql.String
			var text string
			var enabled bool
			if i < len(states) && !states[i].done {
				enabled = true
				cursor = states[i].cursor
				text = datedQuery(group.queries[i].text, floor(time.Time{}), floor(end))
			}
			vars[fmt.Sprintf("active%d", i)] = githubql.Boolean(enabled)
			vars[fmt.Sprintf("cursor%d", i)] = cursor
			vars[fmt.Sprintf("query%d", i)] = githubql.String(text)
		}
		var response batchSearchQuery
		reqCtx := ctx
		if pageSize > minSearchPageSize {
			reqCtx = github.WithCallerHandledGatewayTimeouts(ctx)
		}
		if err := query(reqCtx, &response, vars, group.org); err != nil {
			if (isGatewayTimeout(err) || isSearchResourceLimit(err)) && pageSize > minSearchPageSize && ctx.Err() == nil {
				pageBudget = max(pageBudget/2, minSearchPageSize*active)
				log.WithError(err).WithField("search_page_budget", pageBudget).Warn("Search batch exceeded time or resource limits, retrying with smaller pages.")
				continue
			}
			return nil, err
		}
		totalCost += int(response.RateLimit.Cost)
		remaining = int(response.RateLimit.Remaining)
		for i, result := range response.results() {
			if i >= len(states) || states[i].done {
				continue
			}
			if result == nil {
				return nil, fmt.Errorf("missing search response for query %d", group.queries[i].index)
			}
			if result.IssueCount > 1000 {
				return nil, fmt.Errorf("query %d matches %d PRs, exceeding GitHub's 1000-result limit", group.queries[i].index, result.IssueCount)
			}
			state := &states[i]
			if result.PageInfo.HasNextPage && (len(result.Nodes) == 0 || result.PageInfo.EndCursor == "" || (state.cursor != nil && *state.cursor == result.PageInfo.EndCursor)) {
				return nil, fmt.Errorf("query %d returned a non-advancing search page", group.queries[i].index)
			}
			for _, node := range result.Nodes {
				state.prs = append(state.prs, node.PullRequest)
			}
			state.done = !bool(result.PageInfo.HasNextPage)
			cursor := result.PageInfo.EndCursor
			state.cursor = &cursor
		}
	}
	var prs []PullRequest
	for _, state := range states {
		prs = append(prs, state.prs...)
	}
	log.WithFields(logrus.Fields{
		"duration":       time.Since(started).String(),
		"pr_found_count": len(prs),
		"cost":           totalCost,
		"remaining":      remaining,
	}).Debug("Finished search batch")
	return prs, nil
}
