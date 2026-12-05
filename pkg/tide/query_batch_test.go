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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	githubql "github.com/shurcooL/githubv4"
	"github.com/sirupsen/logrus"
)

type batchPage struct {
	numbers []int
	cursor  string
	more    bool
	count   int
}

type batchResponse struct {
	pages    []*batchPage
	active   []bool
	cursors  []string
	pageSize int
	err      error
	single   string
}

type batchTestCase struct {
	name      string
	responses []batchResponse
	want      []int
	wantError bool
}

func TestSearchBatch(t *testing.T) {
	cases := []batchTestCase{
		{
			name: "independent rules return their own candidates in one request",
			responses: []batchResponse{
				{
					pages:    []*batchPage{{numbers: []int{1}}, {numbers: []int{2}}},
					active:   []bool{true, true},
					cursors:  []string{"", ""},
					pageSize: 18,
				},
			},
			want: []int{1, 2},
		},
		{
			name: "completed alias is skipped while another pages",
			responses: []batchResponse{
				{
					pages: []*batchPage{
						{numbers: []int{1}, more: true, cursor: "first-page"},
						{numbers: []int{2}},
					},
					active:   []bool{true, true},
					cursors:  []string{"", ""},
					pageSize: 18,
				},
				{
					pages:    []*batchPage{{numbers: []int{3}}, nil},
					active:   []bool{true, false},
					cursors:  []string{"first-page", ""},
					pageSize: 37,
				},
			},
			want: []int{1, 3, 2},
		},
		{
			name: "each alias retains its own cursor",
			responses: []batchResponse{
				{
					pages: []*batchPage{
						{numbers: []int{1}, more: true, cursor: "first-page"},
						{numbers: []int{2}, more: true, cursor: "second-page"},
					},
					active:   []bool{true, true},
					cursors:  []string{"", ""},
					pageSize: 18,
				},
				{
					pages:    []*batchPage{{numbers: []int{3}}, {numbers: []int{4}}},
					active:   []bool{true, true},
					cursors:  []string{"first-page", "second-page"},
					pageSize: 18,
				},
			},
			want: []int{1, 3, 2, 4},
		},
		{
			name: "resource limit discards failed page and retries the same cursors",
			responses: []batchResponse{
				{
					pages:    []*batchPage{{numbers: []int{99}}, {numbers: []int{99}}},
					active:   []bool{true, true},
					cursors:  []string{"", ""},
					pageSize: 18,
					err:      errors.New("Resource limits for this query exceeded"),
				},
				{
					pages:    []*batchPage{{numbers: []int{1}}, {numbers: []int{2}}},
					active:   []bool{true, true},
					cursors:  []string{"", ""},
					pageSize: 9,
				},
			},
			want: []int{1, 2},
		},
		{
			name: "unsupported batch falls back to each original query",
			responses: []batchResponse{
				{
					pages:    []*batchPage{{}, {}},
					active:   []bool{true, true},
					cursors:  []string{"", ""},
					pageSize: 18,
					err:      errors.New("batch not supported"),
				},
				{single: "first", pages: []*batchPage{{numbers: []int{1}}}},
				{single: "second", pages: []*batchPage{{numbers: []int{2}}}},
			},
			want: []int{1, 2},
		},
		{
			name: "failure after another alias completes discards partial batch",
			responses: []batchResponse{
				{
					pages: []*batchPage{
						{numbers: []int{99}},
						{numbers: []int{98}, more: true, cursor: "second-page"},
					},
					active:   []bool{true, true},
					cursors:  []string{"", ""},
					pageSize: 18,
				},
				{
					pages:    []*batchPage{nil, {}},
					active:   []bool{false, true},
					cursors:  []string{"", "second-page"},
					pageSize: 37,
					err:      errors.New("page failed"),
				},
				{single: "first", pages: []*batchPage{{numbers: []int{1}}}},
				{single: "second", pages: []*batchPage{{numbers: []int{2}}}},
			},
			want: []int{1, 2},
		},
		{
			name: "per-alias result limit falls back rather than truncating",
			responses: []batchResponse{
				{
					pages:    []*batchPage{{count: 1001}, {}},
					active:   []bool{true, true},
					cursors:  []string{"", ""},
					pageSize: 18,
				},
				{single: "first", pages: []*batchPage{{numbers: []int{1}}}},
				{single: "second", pages: []*batchPage{{numbers: []int{2}}}},
			},
			want: []int{1, 2},
		},
		{
			name: "missing active alias is not an empty successful result",
			responses: []batchResponse{
				{
					pages:    []*batchPage{{}, nil},
					active:   []bool{true, true},
					cursors:  []string{"", ""},
					pageSize: 18,
				},
				{single: "first", pages: []*batchPage{{numbers: []int{1}}}},
				{single: "second", pages: []*batchPage{{numbers: []int{2}}}},
			},
			want: []int{1, 2},
		},
		{
			name: "non-advancing cursor cannot silently lose later pages",
			responses: []batchResponse{
				{
					pages:    []*batchPage{{numbers: []int{99}, more: true}, {}},
					active:   []bool{true, true},
					cursors:  []string{"", ""},
					pageSize: 18,
				},
				{single: "first", pages: []*batchPage{{numbers: []int{1}}}},
				{single: "second", pages: []*batchPage{{numbers: []int{2}}}},
			},
			want: []int{1, 2},
		},
		{
			name: "failed fallback preserves another original's results",
			responses: []batchResponse{
				{
					pages:    []*batchPage{{}, {}},
					active:   []bool{true, true},
					cursors:  []string{"", ""},
					pageSize: 18,
					err:      errors.New("batch failed"),
				},
				{single: "first", pages: []*batchPage{{}}, err: errors.New("first failed")},
				{single: "second", pages: []*batchPage{{numbers: []int{2}}}},
			},
			want:      []int{2},
			wantError: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, tc.run)
	}
}

func (tc batchTestCase) run(t *testing.T) {
	client := batchTestClient{t: t, responses: tc.responses}
	provider := GitHubProvider{logger: logrus.WithField("test", t.Name())}
	group := searchQueryGroup{org: "org", queries: []indexedQuery{
		{index: 0, text: "first"},
		{index: 1, text: "second"},
	}}
	prs, err := provider.searchGroup(client.query, group)
	if (err != nil) != tc.wantError {
		t.Fatalf("error = %v, want error %t", err, tc.wantError)
	}
	var numbers []int
	for _, pr := range prs {
		numbers = append(numbers, int(pr.Number))
	}
	if diff := cmp.Diff(tc.want, numbers); diff != "" {
		t.Errorf("returned PRs differ (-want +got): %s", diff)
	}
	if client.calls != len(tc.responses) {
		t.Errorf("made %d requests, want %d", client.calls, len(tc.responses))
	}
}

type batchTestClient struct {
	t         *testing.T
	responses []batchResponse
	calls     int
}

func (c *batchTestClient) query(_ context.Context, result any, vars map[string]any, org string) error {
	c.t.Helper()
	if c.calls >= len(c.responses) {
		c.t.Fatal("unexpected extra request")
	}
	want := c.responses[c.calls]
	c.calls++
	if org != "org" {
		c.t.Fatalf("authentication scope = %q, want org", org)
	}
	if want.single != "" {
		if !strings.HasPrefix(string(vars["query"].(githubql.String)), want.single+" updated:") {
			c.t.Fatalf("unexpected fallback variables: %v", vars)
		}
		result.(*searchQuery).Search = *testBatchResult(want.pages[0])
		return want.err
	}
	if vars["searchPageSize"] != githubql.Int(want.pageSize) {
		c.t.Fatalf("wrong page size: %v", vars)
	}
	results := make([]*searchResult, maxBatchedQueries)
	for i := range maxBatchedQueries {
		active := i < len(want.active) && want.active[i]
		if vars[fmt.Sprintf("active%d", i)] != githubql.Boolean(active) {
			c.t.Fatalf("alias %d active = %v, want %t", i, vars[fmt.Sprintf("active%d", i)], active)
		}
		if active {
			text := string(vars[fmt.Sprintf("query%d", i)].(githubql.String))
			prefix := []string{"first", "second", "third", "fourth", "fifth"}[i]
			if !strings.HasPrefix(text, prefix+" updated:") {
				c.t.Fatalf("alias %d changed or combined its query: %q", i, text)
			}
			cursor := vars[fmt.Sprintf("cursor%d", i)].(*githubql.String)
			var got string
			if cursor != nil {
				got = string(*cursor)
			}
			if got != want.cursors[i] {
				c.t.Fatalf("alias %d cursor = %q, want %q", i, got, want.cursors[i])
			}
		}
		if i < len(want.pages) && want.pages[i] != nil {
			results[i] = testBatchResult(want.pages[i])
		}
	}
	response := result.(*batchSearchQuery)
	response.Search0, response.Search1, response.Search2, response.Search3, response.Search4 = results[0], results[1], results[2], results[3], results[4]
	return want.err
}

func testBatchResult(page *batchPage) *searchResult {
	result := &searchResult{IssueCount: githubql.Int(page.count)}
	result.PageInfo.HasNextPage = githubql.Boolean(page.more)
	result.PageInfo.EndCursor = githubql.String(page.cursor)
	for _, number := range page.numbers {
		result.Nodes = append(result.Nodes, PRNode{PullRequest: PullRequest{Number: githubql.Int(number)}})
	}
	return result
}

type batchHTTPHandler struct {
	t         *testing.T
	calls     int
	failFirst bool
}

func (h *batchHTTPHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.calls++
	var request struct {
		Query     string
		Variables map[string]json.RawMessage
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		h.t.Error(err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	for _, alias := range []string{"search0: search", "search1: search"} {
		if !strings.Contains(request.Query, alias) {
			h.t.Errorf("generated GraphQL request lacks %q", alias)
		}
	}
	if count := strings.Count(request.Query, "type: ISSUE,"); count != maxBatchedQueries {
		h.t.Errorf("generated GraphQL request has %d ISSUE searches, want %d: %s", count, maxBatchedQueries, request.Query)
	}
	var first, second string
	if err := json.Unmarshal(request.Variables["query0"], &first); err != nil {
		h.t.Error(err)
	}
	if err := json.Unmarshal(request.Variables["query1"], &second); err != nil {
		h.t.Error(err)
	}
	if !strings.HasPrefix(first, "first updated:") || !strings.HasPrefix(second, "second updated:") {
		h.t.Errorf("independent query strings changed: %q, %q", first, second)
	}
	for _, alias := range []string{"active2", "active3", "active4"} {
		if string(request.Variables[alias]) != "false" {
			h.t.Errorf("unused alias %s was not skipped", alias)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	if h.failFirst && h.calls == 1 {
		fmt.Fprint(w, `{"data":{"search0":{"nodes":[{"number":999}]}},"errors":[{"message":"Resource limits for this query exceeded."}]}`)
		return
	}
	fmt.Fprint(w, `{"data":{"search0":{"issueCount":1,"pageInfo":{"hasNextPage":false},"nodes":[{"number":1}]},"search1":{"issueCount":1,"pageInfo":{"hasNextPage":false},"nodes":[{"number":2}]}}}`)
}

type batchHTTPTestCase struct {
	name         string
	failFirst    bool
	wantRequests int
}

func TestSearchBatchGraphQLRoundTrip(t *testing.T) {
	cases := []batchHTTPTestCase{
		{
			name:         "independent aliases survive serialization and decoding",
			wantRequests: 1,
		},
		{
			name:         "partial GraphQL error data is discarded on retry",
			failFirst:    true,
			wantRequests: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, tc.run)
	}
}

func (tc batchHTTPTestCase) run(t *testing.T) {
	handler := &batchHTTPHandler{t: t, failFirst: tc.failFirst}
	server := httptest.NewServer(handler)
	defer server.Close()
	client := newTestGitHubClient(t, server)
	provider := GitHubProvider{logger: logrus.WithField("test", t.Name())}
	group := searchQueryGroup{
		queries: []indexedQuery{
			{text: "first"},
			{text: "second"},
		},
	}
	prs, err := provider.searchGroup(client.QueryWithGitHubAppsSupport, group)
	if err != nil {
		t.Fatal(err)
	}
	if handler.calls != tc.wantRequests || len(prs) != 2 || prs[0].Number != 1 || prs[1].Number != 2 {
		t.Fatalf("requests = %d, PRs = %v; want %d requests and both independent results", handler.calls, prs, tc.wantRequests)
	}
}

func TestSearchBatchFiveFieldsSharePageBudget(t *testing.T) {
	group := searchQueryGroup{org: "org"}
	var pages []*batchPage
	for i, text := range []string{"first", "second", "third", "fourth", "fifth"} {
		group.queries = append(group.queries, indexedQuery{index: i, text: text})
		pages = append(pages, &batchPage{numbers: []int{i + 1}})
	}
	client := batchTestClient{
		t: t,
		responses: []batchResponse{
			{
				pages:    pages,
				active:   []bool{true, true, true, true, true},
				cursors:  []string{"", "", "", "", ""},
				pageSize: 7,
			},
		},
	}
	provider := GitHubProvider{logger: logrus.WithField("test", t.Name())}
	prs, err := provider.searchGroup(client.query, group)
	if err != nil {
		t.Fatal(err)
	}
	if client.calls != 1 || len(prs) != 5 {
		t.Fatalf("requests=%d PRs=%d, want one request and five PRs", client.calls, len(prs))
	}
}
