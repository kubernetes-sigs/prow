/*
Copyright 2018 The Kubernetes Authors.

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

package org

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"sigs.k8s.io/prow/pkg/github"
	"sigs.k8s.io/prow/pkg/logrusutil"
)

// FullConfig stores the full configuration to be used by the tool, mapping
// orgs to their configuration at the top level under an `orgs` key.
type FullConfig struct {
	Orgs map[string]Config `json:"orgs,omitempty"`
}

// Metadata declares metadata about the GitHub org.
//
// See https://developer.github.com/v3/orgs/#edit-an-organization
type Metadata struct {
	BillingEmail                 *string                     `json:"billing_email,omitempty"`
	Company                      *string                     `json:"company,omitempty"`
	Email                        *string                     `json:"email,omitempty"`
	Name                         *string                     `json:"name,omitempty"`
	Description                  *string                     `json:"description,omitempty"`
	Location                     *string                     `json:"location,omitempty"`
	HasOrganizationProjects      *bool                       `json:"has_organization_projects,omitempty"`
	HasRepositoryProjects        *bool                       `json:"has_repository_projects,omitempty"`
	DefaultRepositoryPermission  *github.RepoPermissionLevel `json:"default_repository_permission,omitempty"`
	MembersCanCreateRepositories *bool                       `json:"members_can_create_repositories,omitempty"`
	PullRequestCreationCap       *PullRequestCreationCap     `json:"pull_request_creation_cap,omitempty"`
}

// PullRequestCreationCap limits how many open pull requests a user without write
// access may have at once. Enabled is required; other omitted fields keep their
// current value in GitHub.
type PullRequestCreationCap struct {
	Enabled             *bool `json:"enabled,omitempty"`
	MaxOpenPullRequests *int  `json:"max_open_pull_requests,omitempty"`
	IncludeDrafts       *bool `json:"include_drafts,omitempty"`
}

// Validate checks that the cap is one GitHub would accept. A nil cap is valid.
func (c *PullRequestCreationCap) Validate() error {
	if c == nil {
		return nil
	}
	if c.Enabled == nil {
		return errors.New("pull_request_creation_cap: enabled is required")
	}
	if m := c.MaxOpenPullRequests; m != nil && (*m < 1 || *m > 1000) {
		return fmt.Errorf("pull_request_creation_cap: max_open_pull_requests must be between 1 and 1000, got %d", *m)
	}
	return nil
}

// RepoCreateOptions declares options for creating new repos
// See https://developer.github.com/v3/repos/#create
type RepoCreateOptions struct {
	AutoInit          *bool   `json:"auto_init,omitempty"`
	GitignoreTemplate *string `json:"gitignore_template,omitempty"`
	LicenseTemplate   *string `json:"license_template,omitempty"`
}

// Repo declares metadata about the GitHub repository
//
// See https://developer.github.com/v3/repos/#edit
type Repo struct {
	RepoSettings
	Description *string                `json:"description,omitempty"`
	HomePage    *string                `json:"homepage,omitempty"`
	Visibility  *github.RepoVisibility `json:"visibility,omitempty"`

	DefaultBranch *string `json:"default_branch,omitempty"`
	Archived      *bool   `json:"archived,omitempty"`

	Previously []string `json:"previously,omitempty"`

	// Collaborators is a map of username to their permission level for this repository
	Collaborators map[string]github.RepoPermissionLevel `json:"collaborators,omitempty"`

	PullRequestCreationCap *PullRequestCreationCap `json:"pull_request_creation_cap,omitempty"`

	OnCreate *RepoCreateOptions `json:"on_create,omitempty"`
}

var privateFieldDeprecationWarningLast time.Time

// UnmarshalJSON supports both the old "private" bool field and the new
// "visibility" string field. If "private" is present and "visibility" is not,
// it is translated to the equivalent visibility value with a deprecation
// warning. Specifying both is an error.
func (r *Repo) UnmarshalJSON(data []byte) error {
	type RepoAlias Repo
	var alias struct {
		RepoAlias
		Private *bool `json:"private"`
	}
	if err := json.Unmarshal(data, &alias); err != nil {
		return err
	}

	if alias.Private != nil {
		if alias.Visibility != nil {
			return fmt.Errorf("repo config may not specify both 'private' and 'visibility'")
		}
		logrusutil.ThrottledWarnf(&privateFieldDeprecationWarningLast, 5*time.Minute,
			"the 'private' field in repo config is deprecated; use 'visibility: public/private/internal' instead")
		v := github.RepoVisibilityPublic
		if *alias.Private {
			v = github.RepoVisibilityPrivate
		}
		alias.Visibility = &v
	}

	*r = Repo(alias.RepoAlias)
	return nil
}

// RepoSettings declares settings shared by repository configs and org-level defaults.
// Repository-specific metadata, permissions, visibility and archival are not defaultable.
type RepoSettings struct {
	AllowSquashMerge         *bool   `json:"allow_squash_merge,omitempty"`
	AllowMergeCommit         *bool   `json:"allow_merge_commit,omitempty"`
	AllowRebaseMerge         *bool   `json:"allow_rebase_merge,omitempty"`
	SquashMergeCommitTitle   *string `json:"squash_merge_commit_title,omitempty"`
	SquashMergeCommitMessage *string `json:"squash_merge_commit_message,omitempty"`
	// DeleteBranchOnMerge enables GitHub's "Automatically delete head branches" setting.
	DeleteBranchOnMerge *bool `json:"delete_branch_on_merge,omitempty"`
	HasIssues           *bool `json:"has_issues,omitempty"`
	HasProjects         *bool `json:"has_projects,omitempty"`
	HasWiki             *bool `json:"has_wiki,omitempty"`
}

// RepoDefaults declares the settings supported by org-level repository defaults.
// It is separate from RepoSettings so strict decoding does not affect Repo parsing.
type RepoDefaults RepoSettings

// UnmarshalJSON rejects unsupported settings rather than silently ignoring them.
func (r *RepoDefaults) UnmarshalJSON(data []byte) error {
	var settings RepoSettings
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&settings); err != nil {
		return fmt.Errorf("repo_defaults: %w", err)
	}
	*r = RepoDefaults(settings)
	return nil
}

// WithDefaults returns a copy of the repo with unset settings filled from defaults.
// Explicit repository values, including false, take precedence. Neither input is modified.
func (r Repo) WithDefaults(defaults *RepoDefaults) Repo {
	if defaults == nil {
		return r
	}
	if r.AllowSquashMerge == nil {
		r.AllowSquashMerge = defaults.AllowSquashMerge
	}
	if r.AllowMergeCommit == nil {
		r.AllowMergeCommit = defaults.AllowMergeCommit
	}
	if r.AllowRebaseMerge == nil {
		r.AllowRebaseMerge = defaults.AllowRebaseMerge
	}
	if r.SquashMergeCommitTitle == nil {
		r.SquashMergeCommitTitle = defaults.SquashMergeCommitTitle
	}
	if r.SquashMergeCommitMessage == nil {
		r.SquashMergeCommitMessage = defaults.SquashMergeCommitMessage
	}
	if r.DeleteBranchOnMerge == nil {
		r.DeleteBranchOnMerge = defaults.DeleteBranchOnMerge
	}
	if r.HasIssues == nil {
		r.HasIssues = defaults.HasIssues
	}
	if r.HasProjects == nil {
		r.HasProjects = defaults.HasProjects
	}
	if r.HasWiki == nil {
		r.HasWiki = defaults.HasWiki
	}
	return r
}

// Config declares org metadata as well as its people and teams.
type Config struct {
	Metadata
	RepoDefaults *RepoDefaults   `json:"repo_defaults,omitempty"`
	Teams        map[string]Team `json:"teams,omitempty"`
	Members      []string        `json:"members,omitempty"`
	Admins       []string        `json:"admins,omitempty"`
	Repos        map[string]Repo `json:"repos,omitempty"`
	Roles        map[string]Role `json:"roles,omitempty"`
}

// Role declares the desired team and user assignments for a single organization
// role. The role must already exist in GitHub; declaring it here does not create
// it. Only roles listed in config are managed - roles omitted from config,
// including GitHub's predefined roles, are left untouched. Emptying teams/users
// removes all direct assignments for the role; indirect (inherited) assignments,
// such as a role a team holds via its parent, are never removed.
//
// See https://docs.github.com/en/rest/orgs/organization-roles#assign-an-organization-role-to-a-team
// See https://docs.github.com/en/rest/orgs/organization-roles#assign-an-organization-role-to-a-user
type Role struct {
	// Teams is a list of team names (from config keys) that have this role assigned
	Teams []string `json:"teams,omitempty"`
	// Users is a list of usernames that have this role assigned
	Users []string `json:"users,omitempty"`
}

// ValidateRoles checks that the organization roles configuration is internally consistent:
//   - role names must not collide case-insensitively (GitHub role names are case-insensitive).
//   - every team referenced by a role must be declared in the config (including nested teams).
//   - every user referenced by a role must be a declared org member. This check runs only
//     when the config declares membership (Members/Admins); when it does not, membership may
//     be managed elsewhere and the full member set is unknown, so the user check is skipped
//     rather than rejecting valid configs.
func (c *Config) ValidateRoles() error {
	if len(c.Roles) == 0 {
		return nil
	}

	// Build a set of all config team names, lowercased (including nested teams). Role team
	// references are matched against these names, not GitHub team slugs.
	availableTeams := make(map[string]bool)
	var collectTeams func(teams map[string]Team)
	collectTeams = func(teams map[string]Team) {
		for name, team := range teams {
			availableTeams[strings.ToLower(name)] = true
			if len(team.Children) > 0 {
				collectTeams(team.Children)
			}
		}
	}
	collectTeams(c.Teams)

	// Build a set of all org members (normalized)
	availableUsers := make(map[string]bool)
	for _, user := range c.Admins {
		availableUsers[github.NormLogin(user)] = true
	}
	for _, user := range c.Members {
		availableUsers[github.NormLogin(user)] = true
	}

	// Detect case-insensitive role name collisions
	seenRoles := make(map[string]string) // lowercase -> original
	for roleName := range c.Roles {
		lower := strings.ToLower(roleName)
		if existing, ok := seenRoles[lower]; ok {
			return fmt.Errorf("role name collision: %q and %q differ only in case", existing, roleName)
		}
		seenRoles[lower] = roleName
	}

	// Validate each role's team and user references. User references are only checked
	// when the config declares membership; see the ValidateRoles doc comment for why.
	validateUsers := len(c.Members) > 0 || len(c.Admins) > 0
	var errors []string
	for roleName, role := range c.Roles {
		for _, teamName := range role.Teams {
			if !availableTeams[strings.ToLower(teamName)] {
				errors = append(errors, fmt.Sprintf("role %q references undefined team %q", roleName, teamName))
			}
		}
		if !validateUsers {
			continue
		}
		for _, user := range role.Users {
			if !availableUsers[github.NormLogin(user)] {
				errors = append(errors, fmt.Sprintf("role %q references user %q who is not an org member", roleName, user))
			}
		}
	}

	if len(errors) > 0 {
		return fmt.Errorf("role validation failed:\n  - %s", strings.Join(errors, "\n  - "))
	}

	return nil
}

// TeamMetadata declares metadata about the github team.
//
// See https://developer.github.com/v3/teams/#edit-team
type TeamMetadata struct {
	Description *string  `json:"description,omitempty"`
	Privacy     *Privacy `json:"privacy,omitempty"`
}

// Team declares metadata as well as its people.
type Team struct {
	TeamMetadata
	Members     []string        `json:"members,omitempty"`
	Maintainers []string        `json:"maintainers,omitempty"`
	Children    map[string]Team `json:"teams,omitempty"`

	Previously []string `json:"previously,omitempty"`

	// This is injected to the Team structure by listing privilege
	// levels on dump and if set by users will cause privileges to
	// be added on sync.
	// https://developer.github.com/v3/teams/#list-team-repos
	// https://developer.github.com/v3/teams/#add-or-update-team-repository
	Repos map[string]github.RepoPermissionLevel `json:"repos,omitempty"`
}

// Privacy is secret or closed.
//
// See https://developer.github.com/v3/teams/#edit-team
type Privacy string

const (
	// Closed means it is only visible to org members
	Closed Privacy = "closed"
	// Secret means it is only visible to team members.
	Secret Privacy = "secret"
)

var privacySettings = map[Privacy]bool{
	Closed: true,
	Secret: true,
}

// MarshalText returns bytes that equal secret or closed
func (p Privacy) MarshalText() ([]byte, error) {
	return []byte(p), nil
}

// UnmarshalText returns an error if text != secret or closed
func (p *Privacy) UnmarshalText(text []byte) error {
	v := Privacy(text)
	if _, ok := privacySettings[v]; !ok {
		return fmt.Errorf("bad privacy setting: %s", v)
	}
	*p = v
	return nil
}

// pruneDefault sets *p to nil when it points at the default value.
func pruneDefault[T comparable](p **T, def T) {
	if *p != nil && **p == def {
		*p = nil
	}
}

// PruneRepoDefaults finds values in org.Repo config that matches the default
// values replaces them with nil pointer. This reduces the size of an org dump
// by omitting the fields that would be set to the same value when not set at all.
// See https://developer.github.com/v3/repos/#edit
func PruneRepoDefaults(repo Repo) Repo {
	pruneDefault(&repo.Description, "")
	pruneDefault(&repo.HomePage, "")

	pruneDefault(&repo.Visibility, github.RepoVisibilityPublic)
	pruneDefault(&repo.HasIssues, true)
	// Projects' defaults depend on org setting, do not prune
	pruneDefault(&repo.HasWiki, true)
	pruneDefault(&repo.AllowRebaseMerge, true)
	pruneDefault(&repo.AllowSquashMerge, true)
	pruneDefault(&repo.AllowMergeCommit, true)
	pruneDefault(&repo.DeleteBranchOnMerge, false)

	pruneDefault(&repo.Archived, false)
	pruneDefault(&repo.DefaultBranch, "master")

	return repo
}
