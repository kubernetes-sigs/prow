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

package aipolicy

import (
	"regexp"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"

	"sigs.k8s.io/prow/pkg/github"
	"sigs.k8s.io/prow/pkg/github/fakegithub"
	"sigs.k8s.io/prow/pkg/plugins"
)

func TestAIPolicyComment(t *testing.T) {
	testcases := []struct {
		name          string
		body          string
		action        github.GenericCommentEventAction
		isPR          bool
		shouldComment bool
		wantMention   string // login expected to be tagged; empty means no one
		wantKind      string
	}{
		{
			name:   "unrelated comment",
			body:   "looks good to me",
			action: github.GenericCommentActionCreated,
		},
		{
			name:          "bare command on a PR tags no one",
			body:          "/ai-policy",
			action:        github.GenericCommentActionCreated,
			isPR:          true,
			shouldComment: true,
			wantKind:      "This pull request",
		},
		{
			name:          "bare command on an issue tags no one",
			body:          "/ai-policy",
			action:        github.GenericCommentActionCreated,
			shouldComment: true,
			wantKind:      "This issue",
		},
		{
			name:          "command with a user tags that user",
			body:          "/ai-policy @some-contributor",
			action:        github.GenericCommentActionCreated,
			isPR:          true,
			shouldComment: true,
			wantMention:   "some-contributor",
			wantKind:      "this pull request",
		},
		{
			name:          "mixed case, extra spaces, among other lines",
			body:          "Thanks for the PR!\n/AI-Policy   @Someone  \n/hold",
			action:        github.GenericCommentActionCreated,
			isPR:          true,
			shouldComment: true,
			wantMention:   "Someone",
			wantKind:      "this pull request",
		},
		{
			name:          "other mentions in the comment are not tagged",
			body:          "cc @reviewer\n/ai-policy",
			action:        github.GenericCommentActionCreated,
			isPR:          true,
			shouldComment: true,
			wantKind:      "This pull request",
		},
		{
			name:   "user without @ is ignored",
			body:   "/ai-policy someone",
			action: github.GenericCommentActionCreated,
		},
		{
			name:   "more than one user is ignored",
			body:   "/ai-policy @one @two",
			action: github.GenericCommentActionCreated,
		},
		{
			name:   "command inside a sentence is ignored",
			body:   "please read /ai-policy before pushing",
			action: github.GenericCommentActionCreated,
		},
		{
			name:   "quoted command is ignored",
			body:   "> /ai-policy @someone",
			action: github.GenericCommentActionCreated,
		},
		{
			name:   "edited comment does not repost",
			body:   "/ai-policy",
			action: github.GenericCommentActionEdited,
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			fc := fakegithub.NewFakeClient()
			e := &github.GenericCommentEvent{
				Action:      tc.action,
				Body:        tc.body,
				Number:      5,
				IsPR:        tc.isPR,
				Repo:        github.Repo{Owner: github.User{Login: "org"}, Name: "repo"},
				User:        github.User{Login: "commenter"},
				IssueAuthor: github.User{Login: "author"},
				HTMLURL:     "https://github.com/org/repo/pull/5#issuecomment-1",
			}
			if err := handle(fc, logrus.WithField("plugin", PluginName), e); err != nil {
				t.Fatalf("handle: %v", err)
			}

			if !tc.shouldComment {
				if len(fc.IssueComments[5]) != 0 {
					t.Fatalf("expected no comment, got %q", fc.IssueComments[5][0].Body)
				}
				return
			}

			if len(fc.IssueComments[5]) != 1 {
				t.Fatalf("expected exactly one comment, got %d", len(fc.IssueComments[5]))
			}
			got := fc.IssueComments[5][0].Body

			for _, want := range []string{PolicyURL, tc.wantKind, "Disclose AI use in the description", "Repeated violations may result in losing access"} {
				if !strings.Contains(got, want) {
					t.Errorf("comment is missing %q:\n%s", want, got)
				}
			}

			mentions := mentionRe.FindAllStringSubmatch(got, -1)
			if tc.wantMention == "" {
				if len(mentions) != 0 {
					t.Errorf("expected no mentions, got %v:\n%s", mentions, got)
				}
				return
			}
			if len(mentions) != 1 || mentions[0][1] != tc.wantMention {
				t.Errorf("expected only @%s to be mentioned, got %v:\n%s", tc.wantMention, mentions, got)
			}
		})
	}
}

// mentionRe finds GitHub @-mentions in a reply.
var mentionRe = regexp.MustCompile(`(?:^|[^\w/])@([A-Za-z0-9][A-Za-z0-9-]*)`)

func TestReplyDoesNotRetrigger(t *testing.T) {
	for _, mention := range []string{"", "someone"} {
		reply := plugins.FormatSimpleResponse(message(mention, true))
		if aiPolicyRe.MatchString(reply) {
			t.Fatalf("reply would retrigger the plugin:\n%s", reply)
		}
	}
}

func TestHelpProvider(t *testing.T) {
	help, err := helpProvider(&plugins.Configuration{}, nil)
	if err != nil {
		t.Fatalf("helpProvider: %v", err)
	}
	if len(help.Commands) != 1 || help.Commands[0].Usage != "/ai-policy [@userlogin]" {
		t.Fatalf("unexpected commands: %+v", help.Commands)
	}
}
