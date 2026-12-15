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

// Adds the /ai-policy command, which replies with a short summary
// of the Kubernetes AI guidance and a link to the full policy.
package aipolicy

import (
	"fmt"
	"regexp"

	"github.com/sirupsen/logrus"

	"sigs.k8s.io/prow/pkg/config"
	"sigs.k8s.io/prow/pkg/github"
	"sigs.k8s.io/prow/pkg/pluginhelp"
	"sigs.k8s.io/prow/pkg/plugins"
)

const (
	PluginName = "ai-policy"

	// Direct link to the source AI guidance
	PolicyURL = "https://www.kubernetes.dev/docs/guide/pull-requests/#ai-guidance"
)

// Matches "/ai-policy" on its own line, optionally followed by a
// single GitHub login to mention, e.g. "/ai-policy @someone"
var aiPolicyRe = regexp.MustCompile(`(?mi)^/ai-policy(?:[ \t]+@([a-z0-9](?:[a-z0-9-]{0,38})))?[ \t]*$`)

// Short summary of the policy. The linked page is the source of truth.
// Will need to be updated if the source policy changes significantly.
const policySummary = `- **You are ultimately responsible.** AI tools may help you write a PR or issue, but you must understand all of it and be able to explain it.
- **Disclose AI use in the description.** For example, including “This PR was written in part with the assistance of generative AI,” is sufficient.
- **No AI co-authors.** Listing AI tooling as a co-author, co-signing commits using an AI tool, or using the assisted-by, co-developed or similar commit trailer is not allowed.
- **Verify before you submit.** Do not leave the first review of AI generated changes to the reviewers. Verify the changes (code review, testing, etc.) before submitting.
- **Engage with reviewers yourself.** When responding to review or issue comments, you must do so without relying solely on AI tools. Reviewers want to engage directly with you, not with generated responses.

Violation of the AI policy may result in your PR or issue being closed. Repeated violations may result in losing access to the Kubernetes organization.`

func init() {
	plugins.RegisterGenericCommentHandler(PluginName, handleGenericComment, helpProvider)
}

func helpProvider(_ *plugins.Configuration, _ []config.OrgRepo) (*pluginhelp.PluginHelp, error) {
	pluginHelp := &pluginhelp.PluginHelp{
		Description: "The ai-policy plugin comments with a summary of the Kubernetes policy on using AI tools in contributions.",
	}
	pluginHelp.AddCommand(pluginhelp.Command{
		Usage:       "/ai-policy [@userlogin]",
		Description: "Posts a summary of the Kubernetes AI guidance, with a link to the full policy. Optionally tags a user who might be unaware of the policy.",
		Featured:    false,
		WhoCanUse:   "Anyone",
		Examples:    []string{"/ai-policy", "/ai-policy @suspected-ai-bot"},
	})
	return pluginHelp, nil
}

type githubClient interface {
	CreateComment(owner, repo string, number int, comment string) error
}

func handleGenericComment(pc plugins.Agent, e github.GenericCommentEvent) error {
	return handle(pc.GitHubClient, pc.Logger, &e)
}

func handle(gc githubClient, log *logrus.Entry, e *github.GenericCommentEvent) error {
	if e.Action != github.GenericCommentActionCreated {
		return nil
	}
	match := aiPolicyRe.FindStringSubmatch(e.Body)
	if match == nil {
		return nil
	}

	org := e.Repo.Owner.Login
	repo := e.Repo.Name

	log.Info("Commenting with the AI policy summary.")

	resp := plugins.FormatSimpleResponse(message(match[1], e.IsPR))
	if err := gc.CreateComment(org, repo, e.Number, resp); err != nil {
		return fmt.Errorf("failed to comment on %s/%s#%d: %w", org, repo, e.Number, err)
	}
	return nil
}

func message(mention string, isPR bool) string {
	kind := "issue"
	if isPR {
		kind = "pull request"
	}
	opening := fmt.Sprintf("This %s", kind)
	if mention != "" {
		opening = fmt.Sprintf("@%s, this %s", mention, kind)
	}
	return fmt.Sprintf("%s is subject to the [Kubernetes AI guidance](%s). In short:\n\n%s\n\nThis is a summary only; the [full policy](%s) is the source of truth.",
		opening, PolicyURL, policySummary, PolicyURL)
}
