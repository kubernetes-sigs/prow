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
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/util/sets"

	"sigs.k8s.io/prow/pkg/git/localgit"
	"sigs.k8s.io/prow/pkg/git/v2"
	v2 "sigs.k8s.io/prow/pkg/git/v2"
	"sigs.k8s.io/prow/pkg/github"
)

var (
	commentFormat = "%s/%s#%d %s"
	fakePR        prNumberGenerator
)

type fghc struct {
	sync.Mutex
	pr       *github.PullRequest
	isMember bool
	// per-user override of isMember
	members        map[string]bool
	isCollaborator bool
	// per-user override of isCollaborator
	collaborators map[string]bool
	// per-user error injection for IsMember / IsCollaborator
	memberErr       map[string]error
	collaboratorErr map[string]error
	// per-user call counters; nil unless a test opts in
	memberCalls       map[string]int
	collaboratorCalls map[string]int

	diff       []byte
	patch      []byte
	comments   []string
	prs        []github.PullRequest
	prComments []github.IssueComment
	prReviews  []github.Review
	reviewsErr error
	prLabels   []github.Label
	prEvents   []github.ListedIssueEvent
	orgMembers []github.TeamMember
	issues     []github.Issue
}

func (f *fghc) AddLabel(org, repo string, number int, label string) error {
	f.Lock()
	defer f.Unlock()
	for i := range f.prs {
		if number == f.prs[i].Number {
			f.prs[i].Labels = append(f.prs[i].Labels, github.Label{Name: label})
		}
	}
	return nil
}

func (f *fghc) AssignIssue(org, repo string, number int, logins []string) error {
	var users []github.User
	for _, login := range logins {
		users = append(users, github.User{Login: login})
	}

	f.Lock()
	for i := range f.prs {
		if number == f.prs[i].Number {
			f.prs[i].Assignees = append(f.prs[i].Assignees, users...)
		}
	}
	defer f.Unlock()
	return nil
}

func (f *fghc) GetPullRequest(org, repo string, number int) (*github.PullRequest, error) {
	f.Lock()
	defer f.Unlock()
	return f.pr, nil
}

func (f *fghc) GetPullRequestDiff(org, repo string, number int) ([]byte, error) {
	f.Lock()
	defer f.Unlock()
	return f.diff, nil
}

func (f *fghc) GetPullRequestPatch(org, repo string, number int) ([]byte, error) {
	f.Lock()
	defer f.Unlock()
	return f.patch, nil
}

func (f *fghc) GetPullRequests(org, repo string) ([]github.PullRequest, error) {
	f.Lock()
	defer f.Unlock()
	return f.prs, nil
}

func (f *fghc) CreateComment(org, repo string, number int, comment string) error {
	f.Lock()
	defer f.Unlock()
	f.comments = append(f.comments, fmt.Sprintf(commentFormat, org, repo, number, comment))
	return nil
}

func (f *fghc) IsMember(org, user string) (bool, error) {
	f.Lock()
	defer f.Unlock()
	if f.memberCalls != nil {
		f.memberCalls[user]++
	}
	if err := f.memberErr[user]; err != nil {
		return false, err
	}
	if ok, found := f.members[user]; found {
		return ok, nil
	}
	return f.isMember, nil
}

func (f *fghc) IsCollaborator(org, repo, user string) (bool, error) {
	f.Lock()
	defer f.Unlock()
	if f.collaboratorCalls != nil {
		f.collaboratorCalls[user]++
	}
	if err := f.collaboratorErr[user]; err != nil {
		return false, err
	}
	if ok, found := f.collaborators[user]; found {
		return ok, nil
	}
	return f.isCollaborator, nil
}

func (f *fghc) GetRepo(owner, name string) (github.FullRepo, error) {
	f.Lock()
	defer f.Unlock()
	return github.FullRepo{}, nil
}

func (f *fghc) EnsureFork(forkingUser, org, repo string) (string, error) {
	if repo == "changeme" {
		return "changed", nil
	}
	if repo == "error" {
		return repo, errors.New("errors")
	}
	if repo == "forbidden" {
		return repo, github.NewForbidden()
	}
	return repo, nil
}

var expectedFmt = `title=%q body=%q head=%s base=%s labels=%v`

func prToString(pr github.PullRequest) string {
	var labels []string
	for _, label := range pr.Labels {
		labels = append(labels, label.Name)
	}
	return fmt.Sprintf(expectedFmt, pr.Title, pr.Body, pr.Head.Ref, pr.Base.Ref, labels)
}

func (f *fghc) CreateIssue(org, repo, title, body string, milestone int, labels, assignees []string) (int, error) {
	f.Lock()
	defer f.Unlock()

	var ghLabels []github.Label
	var ghAssignees []github.User

	var num int
	for _, issue := range f.issues {
		if issue.Number > num {
			num = issue.Number
		}
	}
	num++

	for _, label := range labels {
		ghLabels = append(ghLabels, github.Label{Name: label})
	}

	for _, assignee := range assignees {
		ghAssignees = append(ghAssignees, github.User{Login: assignee})
	}

	f.issues = append(f.issues, github.Issue{
		Title:     title,
		Body:      body,
		Number:    num,
		Labels:    ghLabels,
		Assignees: ghAssignees,
	})

	return num, nil
}

func (f *fghc) CreatePullRequest(org, repo, title, body, head, base string, canModify bool) (int, error) {
	f.Lock()
	defer f.Unlock()
	var num int
	for _, pr := range f.prs {
		if pr.Number > num {
			num = pr.Number
		}
	}
	num++
	f.prs = append(f.prs, github.PullRequest{
		Title:  title,
		Body:   body,
		Number: num,
		Head:   github.PullRequestBranch{Ref: head},
		Base:   github.PullRequestBranch{Ref: base},
	})
	return num, nil
}

func (f *fghc) ListIssueComments(org, repo string, number int) ([]github.IssueComment, error) {
	f.Lock()
	defer f.Unlock()
	return f.prComments, nil
}

func (f *fghc) ListReviews(org, repo string, number int) ([]github.Review, error) {
	f.Lock()
	defer f.Unlock()
	return f.prReviews, f.reviewsErr
}

func (f *fghc) GetIssueLabels(org, repo string, number int) ([]github.Label, error) {
	f.Lock()
	defer f.Unlock()
	return f.prLabels, nil
}

func (f *fghc) ListIssueEvents(org, repo string, number int) ([]github.ListedIssueEvent, error) {
	f.Lock()
	defer f.Unlock()
	return f.prEvents, nil
}

func (f *fghc) ListOrgMembers(org, role string) ([]github.TeamMember, error) {
	f.Lock()
	defer f.Unlock()
	if role != "all" {
		return nil, fmt.Errorf("all is only supported role, not: %s", role)
	}
	return f.orgMembers, nil
}

func (f *fghc) CreateFork(org, repo string) (string, error) {
	return repo, nil
}

type fakePusher struct{}

func (f fakePusher) Push(r git.RepoClient, newBranch string, force bool) error {
	return nil
}

var initialFiles = map[string][]byte{
	"bar.go": []byte(`// Package bar does an interesting thing.
package bar

// Foo does a thing.
func Foo(wow int) int {
	return 42 + wow
}
`),
}

var patch = []byte(`From af468c9e69dfdf39db591f1e3e8de5b64b0e62a2 Mon Sep 17 00:00:00 2001
From: Wise Guy <wise@guy.com>
Date: Thu, 19 Oct 2017 15:14:36 +0200
Subject: [PATCH] Update magic number

---
 bar.go | 3 ++-
 1 file changed, 2 insertions(+), 1 deletion(-)

diff --git a/bar.go b/bar.go
index 1ea52dc..5bd70a9 100644
--- a/bar.go
+++ b/bar.go
@@ -3,5 +3,6 @@ package bar

 // Foo does a thing.
 func Foo(wow int) int {
-	return 42 + wow
+	// Needs to be 49 because of a reason.
+	return 49 + wow
 }
`)

var body = "This PR updates the magic number.\n\n```release-note\nUpdate the magic number from 42 to 49\n```"

func makeFakeRepoWithCommit(clients localgit.Clients, t *testing.T) (*localgit.LocalGit, v2.ClientFactory) {
	lg, c, err := clients()
	if err != nil {
		t.Fatalf("Making localgit: %v", err)
	}
	t.Cleanup(func() {
		if err := lg.Clean(); err != nil {
			t.Errorf("Cleaning up localgit: %v", err)
		}
		if err := c.Clean(); err != nil {
			t.Errorf("Cleaning up client: %v", err)
		}
	})
	if err := lg.MakeFakeRepo("foo", "bar"); err != nil {
		t.Fatalf("Making fake repo: %v", err)
	}
	if err := lg.AddCommit("foo", "bar", initialFiles); err != nil {
		t.Fatalf("Adding initial commit: %v", err)
	}
	return lg, c
}

func TestCherryPickICV2(t *testing.T) {
	t.Parallel()
	testCherryPickIC(localgit.NewV2, t)
}

func TestReviewRequests(t *testing.T) {
	log := logrus.NewEntry(logrus.StandardLogger())
	ghc := &fghc{pr: &github.PullRequest{Base: github.PullRequestBranch{Ref: "main"}}, members: map[string]bool{"reviewer": true, "author": true}}
	s := &Server{ghc: ghc, log: log}
	event := github.ReviewEvent{
		Action:      github.ReviewActionSubmitted,
		Repo:        github.Repo{Owner: github.User{Login: "foo"}, Name: "bar"},
		PullRequest: github.PullRequest{Number: 1, State: "open", User: github.User{Login: "author"}},
		Review:      github.Review{User: github.User{Login: "reviewer"}, State: github.ReviewStateApproved, HTMLURL: "https://example.com/review/1", Body: "/cherry-pick release-1 release-2\n/cherrypick main"},
	}
	for _, state := range []github.ReviewState{"approved", "changes_requested", "commented"} {
		count := len(ghc.comments)
		event.Review.State = state
		if _, err := s.handleReview(log, event); err != nil {
			t.Fatal(err)
		}
		if len(ghc.comments) != count+1 {
			t.Fatalf("state %s: expected one additional response, got %d", state, len(ghc.comments)-count)
		}
		response := ghc.comments[len(ghc.comments)-1]
		for _, want := range []string{"@reviewer", event.Review.HTMLURL, "release-1", "main"} {
			if !strings.Contains(response, want) {
				t.Errorf("response %q missing %q", response, want)
			}
		}
	}
	event.Review.User.Login = "outsider"
	if _, err := s.handleReview(log, event); err != nil || !strings.Contains(ghc.comments[len(ghc.comments)-1], "only [foo]") {
		t.Fatalf("non-member review: comments %v, error %v", ghc.comments, err)
	}
	event.Review.User.Login = "reviewer"
	event.PullRequest.State = "closed"
	if _, err := s.handleReview(log, event); err != nil || !strings.Contains(ghc.comments[len(ghc.comments)-1], "cannot cherry-pick an unmerged PR") {
		t.Fatalf("closed unmerged review: comments %v, error %v", ghc.comments, err)
	}
	event.PullRequest.State = "open"
	event.Review.Body = "/cherrypick main"
	if _, err := s.handleReview(log, event); err != nil || !strings.Contains(ghc.comments[len(ghc.comments)-1], "base branch") {
		t.Fatalf("base branch review: comments %v, error %v", ghc.comments, err)
	}
	count := len(ghc.comments)
	for _, action := range []github.ReviewEventAction{github.ReviewActionEdited, github.ReviewActionDismissed} {
		event.Action = action
		if _, err := s.handleReview(log, event); err != nil {
			t.Fatal(err)
		}
	}
	if len(ghc.comments) != count {
		t.Fatal("ignored review generated a response")
	}
	if err := s.handleEvent("pull_request_review", "guid", []byte("invalid")); err == nil {
		t.Fatal("review event was not decoded")
	}
}

func TestReviewOnMergedPR(t *testing.T) {
	lg, clients := makeFakeRepoWithCommit(localgit.NewV2, t)
	for _, branch := range []string{"release-1", "release-2"} {
		if err := lg.CheckoutNewBranch("foo", "bar", branch); err != nil {
			t.Fatal(err)
		}
	}
	ghc := &fghc{pr: &github.PullRequest{Base: github.PullRequestBranch{Ref: "main"}, Merged: true, Title: "Fix"}, patch: patch, members: map[string]bool{"reviewer": true}}
	s := &Server{ghc: ghc, gc: clients, pusher: fakePusher{}, botUser: &github.UserData{Login: "bot", Email: "bot@example.com"}, prowAssignments: true}
	event := github.ReviewEvent{Action: github.ReviewActionSubmitted, Repo: github.Repo{Owner: github.User{Login: "foo"}, Name: "bar"}, PullRequest: github.PullRequest{Number: fakePR.GetPRNumber(), State: "closed"}, Review: github.Review{User: github.User{Login: "reviewer"}, State: github.ReviewStateCommented, HTMLURL: "https://example.com/review/2", Body: "/cherry-pick release-1 next\n/cherrypick release-2"}}
	if _, err := s.handleReview(logrus.NewEntry(logrus.StandardLogger()), event); err != nil {
		t.Fatal(err)
	}
	if len(ghc.prs) != 2 {
		t.Fatalf("got %d PRs", len(ghc.prs))
	}
	for _, pr := range ghc.prs {
		if !strings.Contains(pr.Body, "/assign reviewer") || (pr.Base.Ref == "release-1" && !strings.Contains(pr.Body, "/cherrypick next")) {
			t.Errorf("unexpected PR: %+v", pr)
		}
	}
	for _, comment := range ghc.comments {
		if !strings.Contains(comment, event.Review.HTMLURL) {
			t.Errorf("missing review permalink: %s", comment)
		}
	}
}

func TestMergeReviewCommentChronology(t *testing.T) {
	lg, clients := makeFakeRepoWithCommit(localgit.NewV2, t)
	if err := lg.CheckoutNewBranch("foo", "bar", "release-1"); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	newer := old.Add(time.Hour)
	for _, tc := range []struct {
		name                                        string
		commentTime, reviewTime                     time.Time
		commentBody, reviewBody, wantChain, wantURL string
	}{
		{"newer comment", newer, old, "/cherrypick release-1 comment-next", "/cherrypick release-1 review-next", "comment-next", "https://example.com/comment"},
		{"newer review", old, newer, "/cherrypick release-1 comment-next", "/cherrypick release-1 review-next", "review-next", "https://example.com/review"},
		{"later empty chain", old, newer, "/cherrypick release-1 comment-next", "/cherrypick release-1", "comment-next", "https://example.com/review"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			num := fakePR.GetPRNumber()
			ghc := &fghc{
				orgMembers: []github.TeamMember{{Login: "reviewer"}}, patch: patch,
				prComments: []github.IssueComment{{User: github.User{Login: "reviewer"}, Body: tc.commentBody, HTMLURL: "https://example.com/comment", CreatedAt: tc.commentTime}},
				prReviews:  []github.Review{{User: github.User{Login: "reviewer"}, State: github.ReviewStateApproved, Body: tc.reviewBody, HTMLURL: "https://example.com/review", SubmittedAt: tc.reviewTime}},
			}
			s := &Server{ghc: ghc, gc: clients, pusher: fakePusher{}, botUser: &github.UserData{Login: "bot", Email: "bot@example.com"}}
			event := github.PullRequestEvent{Action: github.PullRequestActionClosed, PullRequest: github.PullRequest{Number: num, Merged: true, MergeSHA: new(string), Title: "Fix", Base: github.PullRequestBranch{Ref: "main", Repo: github.Repo{Owner: github.User{Login: "foo"}, Name: "bar"}}}}
			if _, err := s.handlePullRequest(logrus.NewEntry(logrus.StandardLogger()), event); err != nil {
				t.Fatal(err)
			}
			if len(ghc.prs) != 1 {
				t.Fatalf("got %d PRs, want 1", len(ghc.prs))
			}
			wantBody := fmt.Sprintf("This is an automated cherry-pick of #%d\n\n/cherrypick %s", num, tc.wantChain)
			if ghc.prs[0].Body != wantBody {
				t.Errorf("PR body = %q, want %q", ghc.prs[0].Body, wantBody)
			}
			if len(ghc.comments) != 1 || !strings.Contains(ghc.comments[0], "In response to [this]("+tc.wantURL+"):") {
				t.Errorf("response = %v, want permalink %s", ghc.comments, tc.wantURL)
			}
		})
	}
}

func TestReviewListingError(t *testing.T) {
	want := errors.New("reviews unavailable")
	s := &Server{ghc: &fghc{reviewsErr: want}}
	_, err := s.handlePullRequestClosed(logrus.NewEntry(logrus.StandardLogger()), github.PullRequestEvent{PullRequest: github.PullRequest{Merged: true, MergeSHA: new(string)}})
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want review listing error", err)
	}
}

func testCherryPickIC(clients localgit.Clients, t *testing.T) {

	botUser := &github.UserData{Login: "ci-robot", Email: "ci-robot@users.noreply.github.com"}
	getSecret := func() []byte {
		return []byte("sha=abcdefg")
	}

	t.Run("single branch success", func(t *testing.T) {
		iNumber := fakePR.GetPRNumber()
		lg, c := makeFakeRepoWithCommit(clients, t)
		if err := lg.CheckoutNewBranch("foo", "bar", "stage"); err != nil {
			t.Fatalf("Checking out pull branch: %v", err)
		}

		ghc := &fghc{
			pr: &github.PullRequest{
				Base: github.PullRequestBranch{
					Ref: "master",
				},
				Merged: true,
				Title:  "This is a fix for X",
				Body:   body,
			},
			prLabels: []github.Label{
				{Name: "kind/cleanup"},
				{Name: "kind/bug"},
			},
			isMember: true,
			patch:    patch,
		}

		ic := github.IssueCommentEvent{
			Action: github.IssueCommentActionCreated,
			Repo: github.Repo{
				Owner: github.User{
					Login: "foo",
				},
				Name:     "bar",
				FullName: "foo/bar",
			},
			Issue: github.Issue{
				Number:      iNumber,
				State:       "closed",
				PullRequest: &struct{}{},
			},
			Comment: github.IssueComment{
				User: github.User{
					Login: "wiseguy",
				},
				Body: "/cherrypick stage",
			},
		}
		expectedTitle := "[stage] This is a fix for X"
		expectedBody := fmt.Sprintf("This is an automated cherry-pick of #%d\n\n/assign wiseguy\n\n```release-note\nUpdate the magic number from 42 to 49\n```\n\n/kind bug\n/kind cleanup", iNumber)
		expectedBase := "stage"
		expectedHead := fmt.Sprintf(botUser.Login+":"+cherryPickBranchFmt, iNumber, expectedBase)
		expectedLabels := []string{}
		expected := fmt.Sprintf(expectedFmt, expectedTitle, expectedBody, expectedHead, expectedBase, expectedLabels)

		s := &Server{
			botUser:        botUser,
			gc:             c,
			pusher:         fakePusher{},
			ghc:            ghc,
			tokenGenerator: getSecret,
			log:            logrus.StandardLogger().WithField("client", "cherrypicker"),

			prowAssignments: true,
		}

		if _, err := s.handleIssueComment(logrus.NewEntry(logrus.StandardLogger()), ic); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		got := prToString(ghc.prs[0])
		if got != expected {
			t.Errorf("Expected (%d):\n%s\nGot (%d):\n%+v\n", len(expected), expected, len(got), got)
		}

	})

	t.Run("one branch fails, others proceed", func(t *testing.T) {
		iNumber := fakePR.GetPRNumber()
		lg, c := makeFakeRepoWithCommit(clients, t)

		for _, br := range []string{"good-1", "bad", "good-2"} {
			if err := lg.CheckoutNewBranch("foo", "bar", br); err != nil {
				t.Fatalf("Checkout %s: %v", br, err)
			}
		}

		if err := lg.Checkout("foo", "bar", "bad"); err != nil {
			t.Fatalf("Checkout bad: %v", err)
		}

		if err := lg.AddCommit("foo", "bar", map[string][]byte{
			"bar.go": []byte("this will conflict\n"),
		}); err != nil {
			t.Fatalf("Add conflicting commit: %v", err)
		}

		ghc := &fghc{
			pr: &github.PullRequest{
				Base: github.PullRequestBranch{
					Ref: "master",
				},
				Merged: true,
				Title:  "This is a fix for X",
				Body:   body,
			},
			isMember: true,
			patch:    patch,
		}

		ic := github.IssueCommentEvent{
			Action: github.IssueCommentActionCreated,
			Repo: github.Repo{
				Owner: github.User{
					Login: "foo",
				},
				Name:     "bar",
				FullName: "foo/bar",
			},
			Issue: github.Issue{
				Number:      iNumber,
				State:       "closed",
				PullRequest: &struct{}{},
			},
			Comment: github.IssueComment{
				User: github.User{
					Login: "wiseguy",
				},
				Body: "/cherrypick good-1\n/cherrypick bad\n/cherrypick good-2",
			},
		}

		s := &Server{
			botUser:        botUser,
			gc:             c,
			pusher:         fakePusher{},
			ghc:            ghc,
			tokenGenerator: getSecret,
			log:            logrus.StandardLogger().WithField("client", "cherrypicker"),
		}

		_, _ = s.handleIssueComment(logrus.NewEntry(logrus.StandardLogger()), ic)

		if len(ghc.prs) != 2 {
			t.Fatalf("expected 2 successful cherry-picks, got %d", len(ghc.prs))
		}

		found := sets.New[string]()
		for _, pr := range ghc.prs {
			found.Insert(pr.Base.Ref)
		}

		if !found.Has("good-1") || !found.Has("good-2") {
			t.Fatalf("expected PRs for good-1 and good-2, got %v", found.UnsortedList())
		}

		foundFailure := false
		for _, c := range ghc.comments {
			if strings.Contains(c, "failed") {
				foundFailure = true
				break
			}
		}

		if !foundFailure {
			t.Fatalf("expected failure comment for bad branch, got none")
		}
	})
}

func TestCherryPickPRV2(t *testing.T) {
	t.Parallel()
	testCherryPickPR(localgit.NewV2, t)
}

func testCherryPickPR(clients localgit.Clients, t *testing.T) {
	prNumber := fakePR.GetPRNumber()
	lg, c := makeFakeRepoWithCommit(clients, t)
	expectedBranches := []string{"release-1.5", "release-1.6", "release-1.8", "release-1.3", "release-1.12", "release-1.13", "release-1.14", "release-1.16", "dismissed"}
	for _, branch := range append(expectedBranches, "pending") {
		if err := lg.CheckoutNewBranch("foo", "bar", branch); err != nil {
			t.Fatalf("Checking out pull branch: %v", err)
		}
	}
	if err := lg.CheckoutNewBranch("foo", "bar", fmt.Sprintf("cherry-pick-%d-to-release-1.5", prNumber)); err != nil {
		t.Fatalf("Checking out existing PR branch: %v", err)
	}

	ghc := &fghc{
		orgMembers: []github.TeamMember{
			{
				Login: "approver",
			},
			{
				Login: "merge-bot",
			},
		},
		prReviews: []github.Review{
			{User: github.User{Login: "approver"}, State: github.ReviewStateApproved, HTMLURL: "https://example.com/review/1", Body: "/cherry-pick release-1.14 release-1.15\n/cherrypick release-1.8\n/cherrypick release-1.13\n/cherrypick release-1.16"},
			{User: github.User{Login: "fan"}, State: github.ReviewStateCommented, Body: "/cherrypick unauthorized\n/cherrypick release-1.14 unwanted"},
			{User: github.User{Login: "approver"}, State: github.ReviewStatePending, Body: "/cherrypick pending"},
			{User: github.User{Login: "approver"}, State: github.ReviewStateDismissed, Body: "/cherrypick dismissed"},
			{User: github.User{Login: "approver"}, State: github.ReviewStateCommented, Body: "Command removed"},
			{User: github.User{Login: "approver"}, State: github.ReviewStateCommented, Body: ""},
		},
		prLabels: []github.Label{{Name: "cherrypick/release-1.14"}},
		prComments: []github.IssueComment{
			{
				User: github.User{
					Login: "developer",
				},
				Body: "a review comment",
			},
			{
				User: github.User{
					Login: "approver",
				},
				Body: "/cherrypick release-1.5\r\n/cherrypick release-1.8",
			},
			{
				User: github.User{
					Login: "approver",
				},
				Body: "/cherrypick release-1.6",
			},
			{
				User: github.User{
					Login: "approver",
				},
				Body: "/cherrypick release-1.3 release-1.2",
			},
			{
				User: github.User{
					Login: "approver",
				},
				Body: "/cherrypick release-1.12 release-1.11 release-1.10 release-1.9",
			},
			{
				User: github.User{
					Login: "fan",
				},
				Body: "/cherrypick release-1.7",
			},
			{
				User: github.User{
					Login: "approver",
				},
				Body: "/approve",
			},
			{
				User: github.User{
					Login: "merge-bot",
				},
				Body: "Automatic merge from submit-queue.",
			},
		},
		prs: []github.PullRequest{
			{
				Title: "[release-1.5] This is a fix for Y",
				Body:  fmt.Sprintf("This is an automated cherry-pick of #%d", prNumber),
				Base: github.PullRequestBranch{
					Ref: "release-1.5",
				},
				Head: github.PullRequestBranch{
					Ref: fmt.Sprintf("ci-robot:cherry-pick-%d-to-release-1.5", prNumber),
				},
			},
		},
		isMember: true,
		patch:    patch,
	}
	pr := github.PullRequestEvent{
		Action: github.PullRequestActionClosed,
		PullRequest: github.PullRequest{
			Base: github.PullRequestBranch{
				Ref: "master",
				Repo: github.Repo{
					Owner: github.User{
						Login: "foo",
					},
					Name: "bar",
				},
			},
			Number:   prNumber,
			Merged:   true,
			MergeSHA: new(string),
			Title:    "This is a fix for Y",
			Body:     "This is a cherrypick.\n/cherrypick release-1.13",
			User: github.User{
				Login: "merge-bot",
			},
		},
	}

	botUser := &github.UserData{Login: "ci-robot", Email: "ci-robot@users.noreply.github.com"}

	getSecret := func() []byte {
		return []byte("sha=abcdefg")
	}

	s := &Server{
		botUser:        botUser,
		gc:             c,
		pusher:         fakePusher{},
		ghc:            ghc,
		tokenGenerator: getSecret,
		log:            logrus.StandardLogger().WithField("client", "cherrypicker"),

		prowAssignments: false,
		labelPrefix:     defaultLabelPrefix,
	}

	if _, err := s.handlePullRequest(logrus.NewEntry(logrus.StandardLogger()), pr); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expectedFn := func(branch string) string {
		expectedTitle := fmt.Sprintf("[%s] This is a fix for Y", branch)
		expectedBody := fmt.Sprintf("This is an automated cherry-pick of #%d", prNumber)
		if branch == "release-1.3" {
			expectedBody = fmt.Sprintf("%s\n\n/cherrypick release-1.2", expectedBody)
		}
		if branch == "release-1.12" {
			expectedBody = fmt.Sprintf("%s\n\n/cherrypick release-1.11 release-1.10 release-1.9", expectedBody)
		}
		if branch == "release-1.14" {
			expectedBody = fmt.Sprintf("%s\n\n/cherrypick release-1.15", expectedBody)
		}
		expectedHead := fmt.Sprintf(botUser.Login+":"+cherryPickBranchFmt, prNumber, branch)
		expectedLabels := s.labels
		return fmt.Sprintf(expectedFmt, expectedTitle, expectedBody, expectedHead, branch, expectedLabels)
	}

	if len(ghc.prs) != len(expectedBranches) {
		t.Fatalf("Expected %d PRs, got %d", len(expectedBranches), len(ghc.prs))
	}

	expectedPrs := make(map[string]string)
	for _, branch := range expectedBranches {
		expectedPrs[expectedFn(branch)] = branch
	}
	seenBranches := make(map[string]struct{})
	for _, p := range ghc.prs {
		pr := prToString(p)
		branch, present := expectedPrs[pr]
		if !present {
			t.Errorf("Unexpected PR:\n%s\nExpected to target one of the following branches: %v\n", pr, expectedBranches)
		}
		seenBranches[branch] = struct{}{}
	}
	if len(seenBranches) != len(expectedBranches) {
		t.Fatalf("Expected to see PRs for %d branches, got %d (%v)", len(expectedBranches), len(seenBranches), seenBranches)
	}
	if !strings.Contains(strings.Join(ghc.comments, "\n"), "https://example.com/review/1") {
		t.Error("merge replay response missing review permalink")
	}
}

func TestCherryPickPRAfterMergeV2(t *testing.T) {
	t.Parallel()
	testCherryPickPRAfterMerge(localgit.NewV2, t)
}

func testCherryPickPRAfterMerge(clients localgit.Clients, t *testing.T) {
	const (
		githubOrg     = "foo"
		githubRepo    = "bar"
		primaryBranch = "main"
	)

	prNumber := fakePR.GetPRNumber()
	lg, c := makeFakeRepoWithCommit(clients, t)

	expectedBranches := []string{"release-1.1", "release-1.2"}
	for _, branch := range expectedBranches {
		if err := lg.CheckoutNewBranch(githubOrg, githubRepo, branch); err != nil {
			t.Fatalf("Creating release branch failed: %v", err)
		}
	}

	pr := github.PullRequest{
		Number: prNumber,
		State:  "closed",
		Merged: true,
		Title:  "This is a fix for Y",
		Body:   "This PR fixes Y, which was X before, but was recently redeclared in Brussels.",
		Base: github.PullRequestBranch{
			Ref: primaryBranch,
			Repo: github.Repo{
				Owner: github.User{
					Login: githubOrg,
				},
				Name: githubRepo,
			},
		},
		Head: github.PullRequestBranch{
			Ref: fmt.Sprintf("ci-robot:%s", primaryBranch),
		},
	}

	ghc := &fghc{
		orgMembers: []github.TeamMember{
			{
				Login: "approver",
			},
			{
				Login: "merge-bot",
			},
		},
		prComments: []github.IssueComment{
			{
				User: github.User{
					Login: "developer",
				},
				Body: "a review comment",
			},
		},
		pr:       &pr,
		isMember: true,
		patch:    patch,
	}

	ic := github.IssueCommentEvent{
		Action: github.IssueCommentActionCreated,
		Repo:   pr.Base.Repo,
		Issue: github.Issue{
			Number:      prNumber,
			State:       "closed",
			PullRequest: &struct{}{},
		},
		Comment: github.IssueComment{
			// Here we try to create 2 cherrypicks in one comment, the primary branch should be ignored.
			Body: fmt.Sprintf("This is a dual cherrypick.\n/cherrypick release-1.1\n/cherrypick release-1.2\n/cherrypick %s", primaryBranch),
			User: github.User{
				Login: "approver",
			},
		},
	}

	logger := logrus.StandardLogger()

	s := &Server{
		gc:             c,
		ghc:            ghc,
		botUser:        &github.UserData{Login: "ci-robot", Email: "ci-robot@users.noreply.github.com"},
		pusher:         fakePusher{},
		tokenGenerator: func() []byte { return []byte("sha=abcdefg") },
		log:            logger.WithField("client", "cherrypicker"),

		prowAssignments: false,
	}

	if _, err := s.handleIssueComment(logger, ic); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(ghc.prs) != len(expectedBranches) {
		t.Fatalf("Expected %d PRs, got %d", len(expectedBranches), len(ghc.prs))
	}

	branchesRemaining := sets.New(expectedBranches...)
	for _, p := range ghc.prs {
		branchesRemaining.Delete(p.Base.Ref)
	}

	if branchesRemaining.Len() > 0 {
		t.Fatalf("Found no PR for the following branches: %v", sets.List(branchesRemaining))
	}
}

func TestCherryPickOfCherryPickPRV2(t *testing.T) {
	t.Parallel()
	testCherryPickOfCherryPickPR(localgit.NewV2, t)
}

// testCherryPickOfCherryPickPR checks that the omitBaseBranchFromTitle
// function works as intended when the user performs a cherry-pick from
// a branch that's already a cherry-pick branch
func testCherryPickOfCherryPickPR(clients localgit.Clients, t *testing.T) {
	prNumber := fakePR.GetPRNumber()
	lg, c := makeFakeRepoWithCommit(clients, t)
	expectedBranches := []string{"release-1.5", "release-1.6", "release-1.8"}
	for _, branch := range expectedBranches {
		if err := lg.CheckoutNewBranch("foo", "bar", branch); err != nil {
			t.Fatalf("Checking out pull branch: %v", err)
		}
	}

	ghc := &fghc{
		orgMembers: []github.TeamMember{
			{
				Login: "approver",
			},
		},
		prComments: []github.IssueComment{
			{
				User: github.User{
					Login: "approver",
				},
				Body: "/cherrypick release-1.8",
			},
		},
		prs:      []github.PullRequest{},
		isMember: true,
		patch:    patch,
	}

	pr := github.PullRequestEvent{
		Action: github.PullRequestActionClosed,
		PullRequest: github.PullRequest{
			Base: github.PullRequestBranch{
				Ref: "master",
				Repo: github.Repo{
					Owner: github.User{
						Login: "foo",
					},
					Name: "bar",
				},
			},
			Number:   prNumber,
			Merged:   true,
			MergeSHA: new(string),
			Title:    "This is a fix for Y",
		},
	}

	botUser := &github.UserData{Login: "ci-robot", Email: "ci-robot@users.noreply.github.com"}

	getSecret := func() []byte {
		return []byte("sha=abcdefg")
	}

	s := &Server{
		botUser:        botUser,
		gc:             c,
		pusher:         fakePusher{},
		ghc:            ghc,
		tokenGenerator: getSecret,
		log:            logrus.StandardLogger().WithField("client", "cherrypicker"),

		prowAssignments: false,
	}

	// Cherry pick master -> release-1.8
	if _, err := s.handlePullRequest(logrus.NewEntry(logrus.StandardLogger()), pr); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Cherry pick release-1.8 -> release-1.6
	pr.PullRequest.Base.Ref = "release-1.8"
	pr.PullRequest.Title = "[release-1.8] This is a fix for Y"
	ghc.prComments[0].Body = "/cherrypick release-1.6"
	if _, err := s.handlePullRequest(logrus.NewEntry(logrus.StandardLogger()), pr); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Cherry pick release-1.6 -> release-1.5
	pr.PullRequest.Base.Ref = "release-1.6"
	pr.PullRequest.Title = "[release-1.6] This is a fix for Y"
	ghc.prComments[0].Body = "/cherrypick release-1.5"
	if _, err := s.handlePullRequest(logrus.NewEntry(logrus.StandardLogger()), pr); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expectedFn := func(branch string) string {
		expectedTitle := fmt.Sprintf("[%s] This is a fix for Y", branch)
		expectedBody := fmt.Sprintf("This is an automated cherry-pick of #%d", prNumber)
		expectedHead := fmt.Sprintf(botUser.Login+":"+cherryPickBranchFmt, prNumber, branch)
		expectedLabels := s.labels
		return fmt.Sprintf(expectedFmt, expectedTitle, expectedBody, expectedHead, branch, expectedLabels)
	}

	if len(ghc.prs) != len(expectedBranches) {
		t.Fatalf("Expected %d PRs, got %d", len(expectedBranches), len(ghc.prs))
	}

	expectedPrs := make(map[string]string)
	for _, branch := range expectedBranches {
		expectedPrs[expectedFn(branch)] = branch
	}
	seenBranches := make(map[string]struct{})
	for _, p := range ghc.prs {
		pr := prToString(p)
		branch, present := expectedPrs[pr]
		if !present {
			t.Errorf("Unexpected PR:\n%s\nExpected to target one of the following branches: %v\n", pr, expectedBranches)
		}
		seenBranches[branch] = struct{}{}
	}
	if len(seenBranches) != len(expectedBranches) {
		t.Fatalf("Expected to see PRs for %d branches, got %d (%v)", len(expectedBranches), len(seenBranches), seenBranches)
	}
}

func TestCherryPickPRWithLabelsV2(t *testing.T) {
	t.Parallel()
	testCherryPickPRWithLabels(localgit.NewV2, t)
}

func testCherryPickPRWithLabels(clients localgit.Clients, t *testing.T) {
	prNumber := fakePR.GetPRNumber()
	lg, c := makeFakeRepoWithCommit(clients, t)
	if err := lg.CheckoutNewBranch("foo", "bar", "release-1.5"); err != nil {
		t.Fatalf("Checking out pull branch: %v", err)
	}
	if err := lg.CheckoutNewBranch("foo", "bar", "release-1.6"); err != nil {
		t.Fatalf("Checking out pull branch: %v", err)
	}

	pr := func(evt github.PullRequestEventAction) github.PullRequestEvent {
		return github.PullRequestEvent{
			Action: evt,
			PullRequest: github.PullRequest{
				User: github.User{
					Login: "developer",
				},
				Base: github.PullRequestBranch{
					Ref: "master",
					Repo: github.Repo{
						Owner: github.User{
							Login: "foo",
						},
						Name: "bar",
					},
				},
				Number:   prNumber,
				Merged:   true,
				MergeSHA: new(string),
				Title:    "This is a fix for Y",
			},
		}
	}

	events := []github.PullRequestEventAction{github.PullRequestActionClosed, github.PullRequestActionLabeled}

	botUser := &github.UserData{Login: "ci-robot", Email: "ci-robot@users.noreply.github.com"}

	getSecret := func() []byte {
		return []byte("sha=abcdefg")
	}

	testCases := []struct {
		name        string
		labelPrefix string
		prLabels    []github.Label
		prComments  []github.IssueComment
	}{
		{
			name:        "Default label prefix",
			labelPrefix: defaultLabelPrefix,
			prLabels: []github.Label{
				{
					Name: "cherrypick/release-1.5",
				},
				{
					Name: "cherrypick/release-1.6",
				},
				{
					Name: "cherrypick/release-1.7",
				},
			},
		},
		{
			name:        "Custom label prefix",
			labelPrefix: "needs-cherry-pick-",
			prLabels: []github.Label{
				{
					Name: "needs-cherry-pick-release-1.5",
				},
				{
					Name: "needs-cherry-pick-release-1.6",
				},
				{
					Name: "needs-cherry-pick-release-1.7",
				},
			},
		},
		{
			name:        "No labels, label gets ignored",
			labelPrefix: "needs-cherry-pick-",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			for _, evt := range events {
				t.Run(string(evt), func(t *testing.T) {
					ghc := &fghc{
						orgMembers: []github.TeamMember{
							{
								Login: "approver",
							},
							{
								Login: "merge-bot",
							},
							{
								Login: "developer",
							},
						},
						prComments: []github.IssueComment{
							{
								User: github.User{
									Login: "developer",
								},
								Body: "a review comment",
							},
							{
								User: github.User{
									Login: "approver",
								},
								Body: "/cherrypick release-1.5\r",
							},
						},
						prLabels: tc.prLabels,
						isMember: true,
						patch:    patch,
					}

					s := &Server{
						botUser:        botUser,
						gc:             c,
						pusher:         fakePusher{},
						ghc:            ghc,
						tokenGenerator: getSecret,
						log:            logrus.StandardLogger().WithField("client", "cherrypicker"),

						labels:          []string{"cla: yes"},
						prowAssignments: false,
						labelPrefix:     tc.labelPrefix,
					}

					event := pr(evt)

					if evt == github.PullRequestActionLabeled && len(tc.prLabels) > 0 {
						event.Label = tc.prLabels[0]
					}

					if _, err := s.handlePullRequest(logrus.NewEntry(logrus.StandardLogger()), event); err != nil {
						t.Fatalf("unexpected error: %v", err)
					}

					expectedFn := func(branch string) string {
						expectedTitle := fmt.Sprintf("[%s] This is a fix for Y", branch)
						expectedBody := fmt.Sprintf("This is an automated cherry-pick of #%d", prNumber)
						expectedHead := fmt.Sprintf(botUser.Login+":"+cherryPickBranchFmt, prNumber, branch)
						expectedLabels := s.labels
						return fmt.Sprintf(expectedFmt, expectedTitle, expectedBody, expectedHead, branch, expectedLabels)
					}

					var expectedPRs int

					if evt == github.PullRequestActionLabeled {
						if len(tc.prLabels) == 0 {
							expectedPRs = 0
						} else {
							expectedPRs = 1
						}
					} else {
						if len(tc.prLabels) == 0 {
							expectedPRs = 1
						} else {
							expectedPRs = 2
						}
					}
					if len(ghc.prs) != expectedPRs {
						t.Errorf("Expected %d PRs, got %d", expectedPRs, len(ghc.prs))
					}

					expectedBranches := []string{"release-1.5", "release-1.6"}
					seenBranches := make(map[string]struct{})
					for _, p := range ghc.prs {
						pr := prToString(p)
						if pr != expectedFn("release-1.5") && pr != expectedFn("release-1.6") {
							t.Errorf("Unexpected PR:\n%s\nExpected to target one of the following branches: %v", pr, expectedBranches)
						}
						if pr == expectedFn("release-1.5") {
							seenBranches["release-1.5"] = struct{}{}
						}
						if pr == expectedFn("release-1.6") {
							seenBranches["release-1.6"] = struct{}{}
						}
					}
					if len(seenBranches) != expectedPRs {
						t.Fatalf("Expected to see PRs for %d branches, got %d (%v)", expectedPRs, len(seenBranches), seenBranches)
					}
				})
			}
		})
	}
}

func TestCherryPickCreateIssue(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		org       string
		repo      string
		title     string
		body      string
		prNum     int
		labels    []string
		assignees []string
	}{
		{
			org:       "istio",
			repo:      "istio",
			title:     "brand new feature",
			body:      "automated cherry-pick",
			prNum:     2190,
			labels:    nil,
			assignees: []string{"clarketm"},
		},
		{
			org:       "kubernetes",
			repo:      "kubernetes",
			title:     "alpha feature",
			body:      "automated cherry-pick",
			prNum:     3444,
			labels:    []string{"new", "1.18"},
			assignees: nil,
		},
	}

	errMsg := func(field string) string {
		return fmt.Sprintf("GH issue %q does not match: \nexpected: \"%%v\" \nactual: \"%%v\"", field)
	}

	for _, tc := range testCases {

		ghc := &fghc{}

		s := &Server{
			ghc: ghc,
		}

		if err := s.createIssue(logrus.WithField("test", t.Name()), tc.org, tc.repo, tc.title, tc.body, tc.prNum, nil, tc.labels, tc.assignees); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if len(ghc.issues) < 1 {
			t.Fatalf("Expected 1 GH issue to be created but got: %d", len(ghc.issues))
		}

		ghIssue := ghc.issues[len(ghc.issues)-1]

		if tc.title != ghIssue.Title {
			t.Fatalf(errMsg("title"), tc.title, ghIssue.Title)
		}

		if tc.body != ghIssue.Body {
			t.Fatalf(errMsg("body"), tc.title, ghIssue.Title)
		}

		if len(ghc.issues) != ghIssue.Number {
			t.Fatalf(errMsg("number"), len(ghc.issues), ghIssue.Number)
		}

		var actualAssignees []string
		for _, assignee := range ghIssue.Assignees {
			actualAssignees = append(actualAssignees, assignee.Login)
		}

		if !reflect.DeepEqual(tc.assignees, actualAssignees) {
			t.Fatalf(errMsg("assignees"), tc.assignees, actualAssignees)
		}

		var actualLabels []string
		for _, label := range ghIssue.Labels {
			actualLabels = append(actualLabels, label.Name)
		}

		if !reflect.DeepEqual(tc.labels, actualLabels) {
			t.Fatalf(errMsg("labels"), tc.labels, actualLabels)
		}

		cpFormat := fmt.Sprintf(commentFormat, tc.org, tc.repo, tc.prNum, "In response to a cherrypick label: %s")
		expectedComment := fmt.Sprintf(cpFormat, fmt.Sprintf("new issue created for failed cherrypick: #%d", ghIssue.Number))
		actualComment := ghc.comments[len(ghc.comments)-1]

		if expectedComment != actualComment {
			t.Fatalf(errMsg("comment"), expectedComment, actualComment)
		}

	}
}

func TestCherryPickPRAssignmentsV2(t *testing.T) {
	t.Parallel()
	testCherryPickPRAssignments(localgit.NewV2, t)
}

func testCherryPickPRAssignments(clients localgit.Clients, t *testing.T) {
	iNumber := fakePR.GetPRNumber()
	for _, prowAssignments := range []bool{true, false} {
		lg, c := makeFakeRepoWithCommit(clients, t)
		if err := lg.CheckoutNewBranch("foo", "bar", "stage"); err != nil {
			t.Fatalf("Checking out pull branch: %v", err)
		}

		user := github.User{
			Login: "wiseguy",
		}
		ghc := &fghc{
			pr: &github.PullRequest{
				Base: github.PullRequestBranch{
					Ref: "master",
				},
				Merged: true,
				Title:  "This is a fix for X",
				Body:   body,
			},
			isMember: true,
			patch:    patch,
		}
		ic := github.IssueCommentEvent{
			Action: github.IssueCommentActionCreated,
			Repo: github.Repo{
				Owner: github.User{
					Login: "foo",
				},
				Name:     "bar",
				FullName: "foo/bar",
			},
			Issue: github.Issue{
				Number:      iNumber,
				State:       "closed",
				PullRequest: &struct{}{},
			},
			Comment: github.IssueComment{
				User: user,
				Body: "/cherrypick stage",
			},
		}

		botUser := &github.UserData{Login: "ci-robot", Email: "ci-robot@users.noreply.github.com"}
		getSecret := func() []byte {
			return []byte("sha=abcdefg")
		}

		s := &Server{
			botUser:        botUser,
			gc:             c,
			pusher:         fakePusher{},
			ghc:            ghc,
			tokenGenerator: getSecret,
			log:            logrus.StandardLogger().WithField("client", "cherrypicker"),

			prowAssignments: prowAssignments,
		}

		if _, err := s.handleIssueComment(logrus.NewEntry(logrus.StandardLogger()), ic); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		var expected []github.User
		if prowAssignments {
			expected = append(expected, user)
		}

		got := ghc.prs[0].Assignees
		if !cmp.Equal(got, expected) {
			t.Errorf("Expected (%d):\n+%v\nGot (%d):\n%+v\n", len(expected), expected, len(got), got)
		}
	}
}

func TestHandleLocks(t *testing.T) {
	t.Parallel()
	s := &Server{
		ghc:     &threadUnsafeFGHC{fghc: &fghc{}},
		botUser: &github.UserData{},
	}

	routine1Done := make(chan struct{})
	routine2Done := make(chan struct{})

	l := logrus.WithField("test", t.Name())

	go func() {
		defer close(routine1Done)
		if err := s.handle(l, "", &github.IssueComment{}, "org", "repo", "targetBranch", "baseBranch", []string{}, "title", "body", 0); err != nil {
			t.Errorf("routine failed: %v", err)
		}
	}()
	go func() {
		defer close(routine2Done)
		if err := s.handle(l, "", &github.IssueComment{}, "org", "repo", "targetBranch", "baseBranch", []string{}, "title", "body", 0); err != nil {
			t.Errorf("routine failed: %v", err)
		}
	}()

	<-routine1Done
	<-routine2Done

	if actual := s.ghc.(*threadUnsafeFGHC).orgRepoCountCalled; actual != 2 {
		t.Errorf("expected two EnsureFork calls, got %d", actual)
	}
}

func TestGetPusherAndOrg(t *testing.T) {
	botUser := &github.UserData{Login: "ci-robot", Email: "ci-robot@users.noreply.github.com"}

	l := logrus.WithField("test", t.Name())
	ghc := &fghc{}

	s := &Server{
		botUser: botUser,
		ghc:     ghc,
	}

	testCases := []struct {
		name        string
		org         string
		repo        string
		expected    pusher
		expectedOrg string
		errors      bool
	}{
		{
			name: "Repo name does not change after ensured",
			org:  "whatever",
			repo: "repo",
			expected: &forkPusher{
				forkName: "repo",
			},
			expectedOrg: "ci-robot",
			errors:      false,
		},
		{
			name: "EnsureFork changes repo name",
			org:  "whatever",
			repo: "changeme",
			expected: &forkPusher{
				forkName: "changed",
			},
			expectedOrg: "ci-robot",
			errors:      false,
		},
		{
			name:   "EnsureFork errors",
			org:    "whatever",
			repo:   "error",
			errors: true,
		},
		{
			name:        "forking is forbidden",
			org:         "whatever",
			repo:        "forbidden",
			expected:    &centralPusher{},
			expectedOrg: "whatever",
			errors:      false,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			res, pushOrg, err := s.getPusherAndOrg(l, tc.org, tc.repo)
			if tc.errors && err == nil {
				t.Errorf("expected error, but did not get one")
			}
			if !tc.errors && err != nil {
				t.Errorf("expected no error, but got one")
			}
			assert.Equal(t, tc.expected, res)
			assert.Equal(t, tc.expectedOrg, pushOrg)
		})
	}
}

func TestHandlePullRequestLabelAdded_BaseEqualsTarget(t *testing.T) {
	t.Parallel()

	prNumber := fakePR.GetPRNumber()

	ghc := &fghc{
		isMember: true,
	}

	botUser := &github.UserData{Login: "ci-robot"}

	s := &Server{
		botUser:     botUser,
		ghc:         ghc,
		labelPrefix: defaultLabelPrefix,
	}

	event := github.PullRequestEvent{
		Action: github.PullRequestActionLabeled,
		Label:  github.Label{Name: "cherrypick/master"},
		PullRequest: github.PullRequest{
			Number: prNumber,
			Merged: true,
			User:   github.User{Login: "dev"},
			Base: github.PullRequestBranch{
				Ref: "master",
				Repo: github.Repo{
					Owner: github.User{Login: "foo"},
					Name:  "bar",
				},
			},
		},
	}

	_, err := s.handlePullRequest(logrus.NewEntry(logrus.StandardLogger()), event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(ghc.comments) == 0 {
		t.Fatalf("expected comment to be created")
	}

	if !strings.Contains(ghc.comments[0], "needs to differ") {
		t.Fatalf("expected base/target conflict message, got %v", ghc.comments[0])
	}
}

func TestHandlePullRequestLabelAdded_NonMemberRejected(t *testing.T) {
	t.Parallel()

	prNumber := fakePR.GetPRNumber()

	ghc := &fghc{
		isMember: false,
	}

	s := &Server{
		ghc:         ghc,
		labelPrefix: defaultLabelPrefix,
	}

	event := github.PullRequestEvent{
		Action: github.PullRequestActionLabeled,
		Label:  github.Label{Name: "cherrypick/release-1.9"},
		PullRequest: github.PullRequest{
			Number: prNumber,
			Merged: true,
			User:   github.User{Login: "outsider"},
			Base: github.PullRequestBranch{
				Ref: "master",
				Repo: github.Repo{
					Owner: github.User{Login: "foo"},
					Name:  "bar"},
			},
		},
	}

	_, err := s.handlePullRequest(logrus.NewEntry(logrus.StandardLogger()), event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(ghc.comments) == 0 {
		t.Fatalf("expected rejection comment")
	}

	if !strings.Contains(ghc.comments[0], "only [foo]") {
		t.Fatalf("expected org membership rejection, got %v", ghc.comments[0])
	}
}

func TestIsAuthorized(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name               string
		allowAll           bool
		allowCollaborators bool
		members            map[string]bool
		collaborators      map[string]bool
		user               string
		want               bool
		// expected per-user API call counts, asserting short-circuit behavior
		wantMemberCalls int
		wantCollabCalls int
	}{
		{
			name:            "allow-all authorizes anyone without any lookup",
			allowAll:        true,
			user:            "outsider",
			want:            true,
			wantMemberCalls: 0,
			wantCollabCalls: 0,
		},
		{
			name:            "org member authorized without collaborator lookup",
			members:         map[string]bool{"member": true},
			user:            "member",
			want:            true,
			wantMemberCalls: 1,
			wantCollabCalls: 0,
		},
		{
			name:            "collaborator not looked up without --allow-collaborators",
			members:         map[string]bool{"collab": false},
			collaborators:   map[string]bool{"collab": true},
			user:            "collab",
			want:            false,
			wantMemberCalls: 1,
			wantCollabCalls: 0,
		},
		{
			name:               "collaborator authorized with --allow-collaborators",
			allowCollaborators: true,
			members:            map[string]bool{"collab": false},
			collaborators:      map[string]bool{"collab": true},
			user:               "collab",
			want:               true,
			wantMemberCalls:    1,
			wantCollabCalls:    1,
		},
		{
			name:               "non-member non-collaborator rejected with --allow-collaborators",
			allowCollaborators: true,
			members:            map[string]bool{"outsider": false},
			collaborators:      map[string]bool{"outsider": false},
			user:               "outsider",
			want:               false,
			wantMemberCalls:    1,
			wantCollabCalls:    1,
		},
		{
			name:               "member authorized without consulting collaborator status",
			allowCollaborators: true,
			members:            map[string]bool{"member": true},
			collaborators:      map[string]bool{},
			user:               "member",
			want:               true,
			wantMemberCalls:    1,
			wantCollabCalls:    0,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ghc := &fghc{
				members:           tc.members,
				collaborators:     tc.collaborators,
				memberCalls:       map[string]int{},
				collaboratorCalls: map[string]int{},
			}
			s := &Server{
				ghc:                ghc,
				allowAll:           tc.allowAll,
				allowCollaborators: tc.allowCollaborators,
			}
			got, err := s.isAuthorized("foo", "bar", tc.user)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("isAuthorized(%q) = %v, want %v", tc.user, got, tc.want)
			}
			if ghc.memberCalls[tc.user] != tc.wantMemberCalls {
				t.Errorf("IsMember(%q) called %d times, want %d", tc.user, ghc.memberCalls[tc.user], tc.wantMemberCalls)
			}
			if ghc.collaboratorCalls[tc.user] != tc.wantCollabCalls {
				t.Errorf("IsCollaborator(%q) called %d times, want %d", tc.user, ghc.collaboratorCalls[tc.user], tc.wantCollabCalls)
			}
		})
	}
}

func TestHandleIssueCommentAuthorization(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name               string
		allowAll           bool
		allowCollaborators bool
		members            map[string]bool
		collaborators      map[string]bool
		memberErr          map[string]error
		collaboratorErr    map[string]error
		commenter          string
		wantAck            bool   // expect the "once the present PR merges" acknowledgement
		wantRejectContains string // expect a rejection comment containing this substring
		wantErr            bool   // expect an error and no comment
	}{
		{
			name:      "org member authorized",
			members:   map[string]bool{"member": true},
			commenter: "member",
			wantAck:   true,
		},
		{
			name:               "non-member rejected (members only)",
			members:            map[string]bool{"outsider": false},
			commenter:          "outsider",
			wantRejectContains: "only [foo]",
		},
		{
			name:               "collaborator authorized with --allow-collaborators",
			allowCollaborators: true,
			members:            map[string]bool{"collab": false},
			collaborators:      map[string]bool{"collab": true},
			commenter:          "collab",
			wantAck:            true,
		},
		{
			name:               "non-member non-collaborator rejected with collaborator-aware message",
			allowCollaborators: true,
			members:            map[string]bool{"outsider": false},
			collaborators:      map[string]bool{"outsider": false},
			commenter:          "outsider",
			wantRejectContains: "org members or repo collaborators",
		},
		{
			name:      "allow-all authorizes anyone",
			allowAll:  true,
			commenter: "outsider",
			wantAck:   true,
		},
		{
			name:      "membership check error propagates without a comment",
			memberErr: map[string]error{"flaky": errors.New("github is down")},
			commenter: "flaky",
			wantErr:   true,
		},
		{
			name:               "collaborator check error propagates without a comment",
			allowCollaborators: true,
			members:            map[string]bool{"flaky": false},
			collaboratorErr:    map[string]error{"flaky": errors.New("github is down")},
			commenter:          "flaky",
			wantErr:            true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			iNumber := fakePR.GetPRNumber()
			ghc := &fghc{
				pr: &github.PullRequest{
					Base:   github.PullRequestBranch{Ref: "master"},
					Merged: false,
				},
				members:         tc.members,
				collaborators:   tc.collaborators,
				memberErr:       tc.memberErr,
				collaboratorErr: tc.collaboratorErr,
			}
			s := &Server{
				botUser:            &github.UserData{Login: "ci-robot"},
				ghc:                ghc,
				log:                logrus.StandardLogger().WithField("client", "cherrypicker"),
				allowAll:           tc.allowAll,
				allowCollaborators: tc.allowCollaborators,
			}

			ic := github.IssueCommentEvent{
				Action: github.IssueCommentActionCreated,
				Repo: github.Repo{
					Owner:    github.User{Login: "foo"},
					Name:     "bar",
					FullName: "foo/bar",
				},
				Issue: github.Issue{
					Number:      iNumber,
					State:       "open",
					PullRequest: &struct{}{},
				},
				Comment: github.IssueComment{
					User: github.User{Login: tc.commenter},
					Body: "/cherrypick release-1.9",
				},
			}

			_, err := s.handleIssueComment(logrus.NewEntry(logrus.StandardLogger()), ic)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got nil")
				}
				if len(ghc.comments) != 0 {
					t.Fatalf("expected no comment on error, got %v", ghc.comments)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(ghc.comments) != 1 {
				t.Fatalf("expected exactly one comment, got %v", ghc.comments)
			}
			if tc.wantRejectContains != "" {
				if !strings.Contains(ghc.comments[0], tc.wantRejectContains) {
					t.Fatalf("expected rejection containing %q, got %v", tc.wantRejectContains, ghc.comments[0])
				}
				return
			}
			if tc.wantAck && !strings.Contains(ghc.comments[0], "once the present PR merges") {
				t.Fatalf("expected cherry-pick acknowledgement, got %v", ghc.comments[0])
			}
		})
	}
}

func TestHandlePullRequestLabelAdded_Collaborator(t *testing.T) {
	t.Parallel()

	botUser := &github.UserData{Login: "ci-robot"}

	testCases := []struct {
		name               string
		allowCollaborators bool
		members            map[string]bool
		collaborators      map[string]bool
		labeler            github.User
		prAuthor           string
		wantRequester      string // non-empty => expect the "once the present PR merges" ack to this user
		wantRejectContains string // non-empty => expect a rejection comment containing this substring
	}{
		{
			name:               "collaborator labeler allowed when --allow-collaborators is set",
			allowCollaborators: true,
			members:            map[string]bool{"dev": false, "collab": false},
			collaborators:      map[string]bool{"collab": true},
			labeler:            github.User{Login: "collab"},
			prAuthor:           "dev",
			wantRequester:      "collab",
		},
		{
			name:               "collaborator labeler rejected without --allow-collaborators",
			allowCollaborators: false,
			members:            map[string]bool{"dev": false, "collab": false},
			collaborators:      map[string]bool{"collab": true},
			labeler:            github.User{Login: "collab"},
			prAuthor:           "dev",
			wantRejectContains: "only [foo]",
		},
		{
			name:               "non-member non-collaborator rejected with collaborator-aware message",
			allowCollaborators: true,
			members:            map[string]bool{"dev": false, "outsider": false},
			collaborators:      map[string]bool{},
			labeler:            github.User{Login: "outsider"},
			prAuthor:           "dev",
			wantRejectContains: "org members or repo collaborators",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			prNumber := fakePR.GetPRNumber()
			ghc := &fghc{
				members:       tc.members,
				collaborators: tc.collaborators,
			}
			s := &Server{
				botUser:            botUser,
				ghc:                ghc,
				labelPrefix:        defaultLabelPrefix,
				allowCollaborators: tc.allowCollaborators,
			}

			event := github.PullRequestEvent{
				Action: github.PullRequestActionLabeled,
				Label:  github.Label{Name: "cherrypick/release-1.9"},
				Sender: tc.labeler,
				PullRequest: github.PullRequest{
					Number: prNumber,
					Merged: false,
					User:   github.User{Login: tc.prAuthor},
					Base: github.PullRequestBranch{
						Ref: "master",
						Repo: github.Repo{
							Owner: github.User{Login: "foo"},
							Name:  "bar",
						},
					},
				},
			}

			if _, err := s.handlePullRequest(logrus.NewEntry(logrus.StandardLogger()), event); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(ghc.comments) != 1 {
				t.Fatalf("expected exactly one comment, got %v", ghc.comments)
			}
			if tc.wantRejectContains != "" {
				if !strings.Contains(ghc.comments[0], tc.wantRejectContains) {
					t.Fatalf("expected rejection containing %q, got %v", tc.wantRejectContains, ghc.comments[0])
				}
				return
			}
			want := fmt.Sprintf("@%s once the present PR merges", tc.wantRequester)
			if !strings.Contains(ghc.comments[0], want) {
				t.Fatalf("expected %q in comment, got %v", want, ghc.comments[0])
			}
		})
	}
}

type threadUnsafeFGHC struct {
	*fghc
	orgRepoCountCalled int
}

func (tuf *threadUnsafeFGHC) EnsureFork(login, org, repo string) (string, error) {
	tuf.orgRepoCountCalled++
	return "", errors.New("that is enough")
}

type prNumberGenerator struct {
	sync.Mutex
	prNumber int
}

func (p *prNumberGenerator) GetPRNumber() int {
	p.Lock()
	defer p.Unlock()
	p.prNumber = p.prNumber + 10
	return p.prNumber
}

func TestHandlePullRequestLabelAdded_Requester(t *testing.T) {
	t.Parallel()

	botUser := &github.UserData{Login: "ci-robot"}

	testCases := []struct {
		name     string
		members  map[string]bool
		sender   github.User
		allowAll bool
		// expected requester in the "once the present PR merges" comment,
		// empty means the request is rejected
		requester string
	}{
		{
			name:      "member author, member labeler: labeler is requester",
			members:   map[string]bool{"dev": true, "approver": true},
			sender:    github.User{Login: "approver"},
			requester: "approver",
		},
		{
			name:      "non-member author, member labeler: labeler is requester",
			members:   map[string]bool{"dev": false, "approver": true},
			sender:    github.User{Login: "approver"},
			requester: "approver",
		},
		{
			name:      "member author, non-member labeler: author is requester",
			members:   map[string]bool{"dev": true, "outsider": false},
			sender:    github.User{Login: "outsider"},
			requester: "dev",
		},
		{
			name:    "non-member author, non-member labeler: rejected",
			members: map[string]bool{"dev": false, "outsider": false},
			sender:  github.User{Login: "outsider"},
		},
		{
			name:      "member author labels own PR: author is requester",
			members:   map[string]bool{"dev": true},
			sender:    github.User{Login: "dev"},
			requester: "dev",
		},
		{
			name:      "no sender: author is requester",
			members:   map[string]bool{"dev": true},
			requester: "dev",
		},
		{
			name:    "no sender, non-member author: rejected",
			members: map[string]bool{"dev": false},
		},
		{
			name:      "member author, github app labeler: author is requester",
			members:   map[string]bool{"dev": true, "some-app[bot]": true},
			sender:    github.User{Login: "some-app[bot]", Type: github.UserTypeBot},
			requester: "dev",
		},
		{
			name:      "non-member author, github app labeler: author is requester",
			members:   map[string]bool{"dev": false, "some-app[bot]": true},
			sender:    github.User{Login: "some-app[bot]", Type: github.UserTypeBot},
			requester: "dev",
		},
		{
			name:      "member author, prow bot labeler: author is requester",
			members:   map[string]bool{"dev": true, "ci-robot": true},
			sender:    github.User{Login: "ci-robot"},
			requester: "dev",
		},
		{
			name:      "allow all, non-member labeler: labeler is requester",
			members:   map[string]bool{"dev": false, "outsider": false},
			sender:    github.User{Login: "outsider"},
			allowAll:  true,
			requester: "outsider",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			prNumber := fakePR.GetPRNumber()
			ghc := &fghc{members: tc.members}
			s := &Server{
				botUser:     botUser,
				ghc:         ghc,
				labelPrefix: defaultLabelPrefix,
				allowAll:    tc.allowAll,
			}

			event := github.PullRequestEvent{
				Action: github.PullRequestActionLabeled,
				Label:  github.Label{Name: "cherrypick/release-1.9"},
				Sender: tc.sender,
				PullRequest: github.PullRequest{
					Number: prNumber,
					Merged: false,
					User:   github.User{Login: "dev"},
					Base: github.PullRequestBranch{
						Ref: "master",
						Repo: github.Repo{
							Owner: github.User{Login: "foo"},
							Name:  "bar",
						},
					},
				},
			}

			if _, err := s.handlePullRequest(logrus.NewEntry(logrus.StandardLogger()), event); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(ghc.comments) != 1 {
				t.Fatalf("expected exactly one comment, got %v", ghc.comments)
			}
			if tc.requester == "" {
				if !strings.Contains(ghc.comments[0], "only [foo]") {
					t.Fatalf("expected org membership rejection, got %v", ghc.comments[0])
				}
				return
			}
			want := fmt.Sprintf("@%s once the present PR merges", tc.requester)
			if !strings.Contains(ghc.comments[0], want) {
				t.Fatalf("expected %q in comment, got %v", want, ghc.comments[0])
			}
		})
	}
}

func TestCherryPickPRClosedCollaboratorErrorV2(t *testing.T) {
	t.Parallel()
	testCherryPickPRClosedCollaboratorError(localgit.NewV2, t)
}

// testCherryPickPRClosedCollaboratorError verifies that a transient
// IsCollaborator error for one requester does not abort the whole batch: the
// other (authorized) requester's cherry-pick is still created.
func testCherryPickPRClosedCollaboratorError(clients localgit.Clients, t *testing.T) {
	prNumber := fakePR.GetPRNumber()
	lg, c := makeFakeRepoWithCommit(clients, t)
	for _, branch := range []string{"release-1.5", "release-1.6"} {
		if err := lg.CheckoutNewBranch("foo", "bar", branch); err != nil {
			t.Fatalf("Checking out pull branch: %v", err)
		}
	}

	botUser := &github.UserData{Login: "ci-robot", Email: "ci-robot@users.noreply.github.com"}
	ghc := &fghc{
		// No org members; both requesters are non-member collaborators.
		prComments: []github.IssueComment{
			{User: github.User{Login: "collab-ok"}, Body: "/cherrypick release-1.5"},
			{User: github.User{Login: "collab-err"}, Body: "/cherrypick release-1.6"},
		},
		collaborators: map[string]bool{"collab-ok": true},
		// collab-err's collaborator lookup fails transiently.
		collaboratorErr: map[string]error{"collab-err": errors.New("github is down")},
		patch:           patch,
	}
	s := &Server{
		botUser:            botUser,
		gc:                 c,
		pusher:             fakePusher{},
		ghc:                ghc,
		tokenGenerator:     func() []byte { return []byte("sha=abcdefg") },
		log:                logrus.StandardLogger().WithField("client", "cherrypicker"),
		prowAssignments:    true,
		allowCollaborators: true,
	}

	event := github.PullRequestEvent{
		Action: github.PullRequestActionClosed,
		PullRequest: github.PullRequest{
			Base: github.PullRequestBranch{
				Ref:  "master",
				Repo: github.Repo{Owner: github.User{Login: "foo"}, Name: "bar"},
			},
			Number:   prNumber,
			Merged:   true,
			MergeSHA: new(string),
			Title:    "This is a fix for Y",
			User:     github.User{Login: "author"},
		},
	}

	if _, err := s.handlePullRequest(logrus.NewEntry(logrus.StandardLogger()), event); err != nil {
		t.Fatalf("a transient collaborator-check error must not abort the batch, got: %v", err)
	}
	if len(ghc.prs) != 1 {
		t.Fatalf("expected exactly 1 cherry-pick PR (collab-ok's), got %d: %+v", len(ghc.prs), ghc.prs)
	}
	if got := ghc.prs[0].Base.Ref; got != "release-1.5" {
		t.Fatalf("expected the cherry-pick PR to target release-1.5, got %q", got)
	}
	for _, comment := range ghc.comments {
		if strings.Contains(comment, "@collab-err") && strings.Contains(comment, "retry `/cherrypick`") {
			return
		}
	}
	t.Fatalf("expected retry instructions for collab-err, got %v", ghc.comments)
}

// TestCherryPickPRClosedMemoizesCollaboratorLookups verifies that, within one
// closed-PR event, a user's collaborator status is fetched at most once even
// when consulted via both the comment-requester filter and the label requester.
func TestCherryPickPRClosedMemoizesCollaboratorLookups(t *testing.T) {
	t.Parallel()

	prNumber := fakePR.GetPRNumber()
	botUser := &github.UserData{Login: "ci-robot"}
	ghc := &fghc{
		// "outsider" is the PR author, a comment requester, and the label
		// fallback requester, so it is consulted on multiple paths.
		prComments: []github.IssueComment{
			{User: github.User{Login: "outsider"}, Body: "/cherrypick release-1.5"},
		},
		prLabels: []github.Label{{Name: "cherrypick/release-1.6"}},
		prEvents: []github.ListedIssueEvent{{
			Event: github.IssueActionLabeled,
			Actor: github.User{Login: "triager"},
			Label: github.Label{Name: "cherrypick/release-1.6"},
		}},
		// Nobody is a collaborator, so every request is rejected and no git
		// work happens; we only care about the lookup call counts.
		collaborators:     map[string]bool{},
		collaboratorCalls: map[string]int{},
	}
	s := &Server{
		botUser:            botUser,
		ghc:                ghc,
		log:                logrus.StandardLogger().WithField("client", "cherrypicker"),
		labelPrefix:        defaultLabelPrefix,
		allowCollaborators: true,
	}

	event := github.PullRequestEvent{
		Action: github.PullRequestActionClosed,
		PullRequest: github.PullRequest{
			Base: github.PullRequestBranch{
				Ref:  "master",
				Repo: github.Repo{Owner: github.User{Login: "foo"}, Name: "bar"},
			},
			Number:   prNumber,
			Merged:   true,
			MergeSHA: new(string),
			User:     github.User{Login: "outsider"},
		},
	}

	if _, err := s.handlePullRequest(logrus.NewEntry(logrus.StandardLogger()), event); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(ghc.prs) != 0 {
		t.Fatalf("expected no cherry-pick PRs, got %d", len(ghc.prs))
	}
	if got := ghc.collaboratorCalls["outsider"]; got != 1 {
		t.Errorf("IsCollaborator(outsider) called %d times, want 1 (memoized across requester filter and label fallback)", got)
	}
}

func TestCherryPickPRClosedLabelRequesterV2(t *testing.T) {
	t.Parallel()
	testCherryPickPRClosedLabelRequester(localgit.NewV2, t)
}

func testCherryPickPRClosedLabelRequester(clients localgit.Clients, t *testing.T) {
	lg, c := makeFakeRepoWithCommit(clients, t)
	if err := lg.CheckoutNewBranch("foo", "bar", "release-1.5"); err != nil {
		t.Fatalf("Checking out pull branch: %v", err)
	}

	botUser := &github.UserData{Login: "ci-robot", Email: "ci-robot@users.noreply.github.com"}
	labeled := func(actor github.User) github.ListedIssueEvent {
		return github.ListedIssueEvent{
			Event: github.IssueActionLabeled,
			Actor: actor,
			Label: github.Label{Name: "cherrypick/release-1.5"},
		}
	}

	testCases := []struct {
		name               string
		author             string
		orgMembers         []string
		collaborators      []string
		allowCollaborators bool
		events             []github.ListedIssueEvent
		assignee           string // empty means no cherry-pick PR is expected
	}{
		{
			name:       "member labeler is assigned",
			author:     "dev",
			orgMembers: []string{"dev", "approver"},
			events:     []github.ListedIssueEvent{labeled(github.User{Login: "approver"})},
			assignee:   "approver",
		},
		{
			name:       "member labeler on non-member author PR",
			author:     "outsider",
			orgMembers: []string{"approver"},
			events:     []github.ListedIssueEvent{labeled(github.User{Login: "approver"})},
			assignee:   "approver",
		},
		{
			name:       "non-member labeler falls back to member author",
			author:     "dev",
			orgMembers: []string{"dev"},
			events:     []github.ListedIssueEvent{labeled(github.User{Login: "triager"})},
			assignee:   "dev",
		},
		{
			name:       "neither member is rejected",
			author:     "outsider",
			orgMembers: []string{"dev"},
			events:     []github.ListedIssueEvent{labeled(github.User{Login: "triager"})},
		},
		{
			name:       "last labeled event wins",
			author:     "dev",
			orgMembers: []string{"dev", "approver", "releaser"},
			events: []github.ListedIssueEvent{
				labeled(github.User{Login: "approver"}),
				{Event: github.IssueActionUnlabeled, Actor: github.User{Login: "approver"}, Label: github.Label{Name: "cherrypick/release-1.5"}},
				labeled(github.User{Login: "releaser"}),
			},
			assignee: "releaser",
		},
		{
			name:       "bot labeler falls back to author",
			author:     "dev",
			orgMembers: []string{"dev", "ci-robot"},
			events:     []github.ListedIssueEvent{labeled(github.User{Login: "ci-robot"})},
			assignee:   "dev",
		},
		{
			name:       "no events falls back to author",
			author:     "dev",
			orgMembers: []string{"dev"},
			assignee:   "dev",
		},
		{
			name:               "collaborator labeler assigned with --allow-collaborators",
			author:             "outsider",
			orgMembers:         []string{"dev"},
			collaborators:      []string{"collab"},
			allowCollaborators: true,
			events:             []github.ListedIssueEvent{labeled(github.User{Login: "collab"})},
			assignee:           "collab",
		},
		{
			name:          "collaborator labeler rejected without --allow-collaborators",
			author:        "outsider",
			orgMembers:    []string{"dev"},
			collaborators: []string{"collab"},
			events:        []github.ListedIssueEvent{labeled(github.User{Login: "collab"})},
		},
		{
			name:               "collaborator author fallback with --allow-collaborators",
			author:             "collab",
			orgMembers:         []string{"dev"},
			collaborators:      []string{"collab"},
			allowCollaborators: true,
			events:             []github.ListedIssueEvent{labeled(github.User{Login: "triager"})},
			assignee:           "collab",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			prNumber := fakePR.GetPRNumber()
			var members []github.TeamMember
			for _, m := range tc.orgMembers {
				members = append(members, github.TeamMember{Login: m})
			}
			collaborators := map[string]bool{}
			for _, co := range tc.collaborators {
				collaborators[co] = true
			}
			ghc := &fghc{
				orgMembers:    members,
				collaborators: collaborators,
				prLabels:      []github.Label{{Name: "cherrypick/release-1.5"}},
				prEvents:      tc.events,
				patch:         patch,
			}
			s := &Server{
				botUser:        botUser,
				gc:             c,
				pusher:         fakePusher{},
				ghc:            ghc,
				tokenGenerator: func() []byte { return []byte("sha=abcdefg") },
				log:            logrus.StandardLogger().WithField("client", "cherrypicker"),

				prowAssignments:    true,
				allowCollaborators: tc.allowCollaborators,
				labelPrefix:        defaultLabelPrefix,
			}

			event := github.PullRequestEvent{
				Action: github.PullRequestActionClosed,
				PullRequest: github.PullRequest{
					User: github.User{Login: tc.author},
					Base: github.PullRequestBranch{
						Ref: "master",
						Repo: github.Repo{
							Owner: github.User{Login: "foo"},
							Name:  "bar",
						},
					},
					Number:   prNumber,
					Merged:   true,
					MergeSHA: new(string),
					Title:    "This is a fix for Y",
				},
			}

			if _, err := s.handlePullRequest(logrus.NewEntry(logrus.StandardLogger()), event); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if tc.assignee == "" {
				if len(ghc.prs) != 0 {
					t.Fatalf("expected no cherry-pick PR, got %d", len(ghc.prs))
				}
				return
			}
			if len(ghc.prs) != 1 {
				t.Fatalf("expected 1 cherry-pick PR, got %d", len(ghc.prs))
			}
			want := []github.User{{Login: tc.assignee}}
			if got := ghc.prs[0].Assignees; !cmp.Equal(got, want) {
				t.Errorf("expected assignees %v, got %v", want, got)
			}
		})
	}
}
