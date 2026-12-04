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
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	githubql "github.com/shurcooL/githubv4"
	"github.com/sirupsen/logrus"

	"sigs.k8s.io/prow/pkg/config"
)

type queryGroupTestCase struct {
	name            string
	queries         []config.TideQuery
	appsAuth        bool
	expectedIndices [][]int
	expectedOrgs    []string
}

func TestGroupSearchQueries(t *testing.T) {
	var sixQueries []config.TideQuery
	for _, author := range []string{"a", "b", "c", "d", "e", "f"} {
		sixQueries = append(sixQueries, config.TideQuery{Orgs: []string{"org"}, Author: author})
	}
	longQuery := config.TideQuery{
		Orgs:          []string{"org"},
		MissingLabels: []string{strings.Repeat("x", maxBatchedQueryBytes)},
	}
	testCases := []queryGroupTestCase{
		{
			name: "empty configuration",
		},
		{
			name:            "six queries become groups of five and one",
			queries:         sixQueries,
			appsAuth:        true,
			expectedIndices: [][]int{{0, 1, 2, 3, 4}, {5}},
			expectedOrgs:    []string{"org", "org"},
		},
		{
			name: "app installation scopes remain separate",
			queries: []config.TideQuery{
				{Repos: []string{"b/repo", "a/repo"}},
				{Orgs: []string{"a"}, Author: "bot"},
			},
			appsAuth:        true,
			expectedIndices: [][]int{{0, 1}, {0}},
			expectedOrgs:    []string{"a", "b"},
		},
		{
			name: "original repository branch and exclusion filters remain unchanged",
			queries: []config.TideQuery{
				{
					Repos:            []string{"org/a", "org/b"},
					IncludedBranches: []string{"main", "release"},
					ExcludedRepos:    []string{"org/ignored"},
					Labels:           []string{"approved", "lgtm,fast-track"},
					MissingLabels:    []string{"hold"},
				},
				{Orgs: []string{"org"}, Author: "bot"},
			},
			appsAuth:        true,
			expectedIndices: [][]int{{0, 1}},
			expectedOrgs:    []string{"org"},
		},
		{
			name: "personal token keeps a multi-org query unsplit",
			queries: []config.TideQuery{
				{Orgs: []string{"a", "b"}},
			},
			expectedIndices: [][]int{{0}},
			expectedOrgs:    []string{""},
		},
		{
			name: "personal token combines queries in its authentication scope",
			queries: []config.TideQuery{
				{Orgs: []string{"a"}},
				{Orgs: []string{"b"}},
			},
			expectedIndices: [][]int{{0, 1}},
			expectedOrgs:    []string{""},
		},
		{
			name: "individually valid queries are split at the combined size limit",
			queries: []config.TideQuery{
				{Orgs: []string{"org"}, MissingLabels: []string{strings.Repeat("a", maxBatchedQueryBytes/2)}},
				{Orgs: []string{"org"}, MissingLabels: []string{strings.Repeat("b", maxBatchedQueryBytes/2)}},
			},
			appsAuth:        true,
			expectedIndices: [][]int{{0}, {1}},
			expectedOrgs:    []string{"org", "org"},
		},
		{
			name:            "oversized original stays alone without being truncated",
			queries:         []config.TideQuery{sixQueries[0], longQuery, sixQueries[1]},
			appsAuth:        true,
			expectedIndices: [][]int{{0}, {1}, {2}},
			expectedOrgs:    []string{"org", "org", "org"},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, tc.run)
	}
}

func (tc queryGroupTestCase) run(t *testing.T) {
	var indices [][]int
	var orgs []string
	for _, group := range groupSearchQueries(tc.queries, tc.appsAuth) {
		var groupIndices []int
		for _, query := range group.queries {
			groupIndices = append(groupIndices, query.index)
			original := tc.queries[query.index]
			want := original.Query()
			if tc.appsAuth {
				want = original.OrgQueries()[group.org]
			}
			gotParts, wantParts := strings.Fields(query.text), strings.Fields(want)
			slices.Sort(gotParts)
			slices.Sort(wantParts)
			if diff := cmp.Diff(wantParts, gotParts); diff != "" {
				t.Errorf("query %d changed original filters (-want +got): %s", query.index, diff)
			}
		}
		indices = append(indices, groupIndices)
		orgs = append(orgs, group.org)
		if len(group.queries) > 1 && group.size() > maxBatchedQueryBytes {
			t.Errorf("combined query exceeds size limit: %d", group.size())
		}
	}
	if diff := cmp.Diff(tc.expectedIndices, indices); diff != "" {
		t.Errorf("query groups differ (-want +got): %s", diff)
	}
	if diff := cmp.Diff(tc.expectedOrgs, orgs); diff != "" {
		t.Errorf("authentication scopes differ (-want +got): %s", diff)
	}
}

func TestQueryBatchesSearches(t *testing.T) {
	var queries []config.TideQuery
	for _, author := range []string{"a", "b", "c", "d", "e"} {
		queries = append(queries, config.TideQuery{Repos: []string{"org/repo"}, Author: author})
	}
	cfg := config.Config{ProwConfig: config.ProwConfig{Tide: config.Tide{TideGitHubConfig: config.TideGitHubConfig{Queries: queries}}}}
	agent := &config.Agent{}
	agent.SetWithoutBroadcast(&cfg)
	pr := testPR("org", "repo", "A", 1, githubql.MergeableStateMergeable)
	client := &fgc{prs: map[string][]PullRequest{"org": {*pr}}}
	provider := GitHubProvider{cfg: agent.Config, ghc: client, usesGitHubAppsAuth: true, logger: logrus.WithField("test", t.Name())}
	prs, err := provider.Query()
	if err != nil {
		t.Fatal(err)
	}
	if client.queryCalls != 1 {
		t.Errorf("made %d requests for five configured queries, want 1", client.queryCalls)
	}
	if diff := cmp.Diff(map[string]CodeReviewCommon{"org/repo#1": *CodeReviewCommonFromPullRequest(pr)}, prs); diff != "" {
		t.Errorf("returned PRs differ (-want +got): %s", diff)
	}
}
