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

package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"reflect"
	"strings"

	"github.com/sirupsen/logrus"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/yaml"

	utilerrors "k8s.io/apimachinery/pkg/util/errors"

	"sigs.k8s.io/prow/pkg/config/org"
	"sigs.k8s.io/prow/pkg/flagutil"
	"sigs.k8s.io/prow/pkg/github"
	"sigs.k8s.io/prow/pkg/logrusutil"
)

const (
	defaultMinAdmins = 5
	defaultDelta     = 0.25
	defaultTokens    = 300
	defaultBurst     = 100
)

type options struct {
	config                string
	confirm               bool
	dump                  string
	dumpFull              bool
	maximumDelta          float64
	minAdmins             int
	requireSelf           bool
	requiredAdmins        flagutil.Strings
	fixOrg                bool
	fixOrgMembers         bool
	fixTeamMembers        bool
	fixTeams              bool
	fixTeamRepos          bool
	fixRepos              bool
	fixCollaborators      bool
	fixRulesets           bool
	fixOrgRoles           bool
	ignoreInvitees        bool
	ignoreSecretTeams     bool
	ignoreEnterpriseTeams bool
	allowRepoArchival     bool
	allowRepoPublish      bool
	reportPath            string
	github                flagutil.GitHubOptions

	logLevel string
}

func parseOptions() options {
	var o options
	if err := o.parseArgs(flag.CommandLine, os.Args[1:]); err != nil {
		logrus.Fatalf("Invalid flags: %v", err)
	}
	return o
}

func (o *options) parseArgs(flags *flag.FlagSet, args []string) error {
	o.requiredAdmins = flagutil.NewStrings()
	flags.Var(&o.requiredAdmins, "required-admins", "Ensure config specifies these users as admins")
	flags.IntVar(&o.minAdmins, "min-admins", defaultMinAdmins, "Ensure config specifies at least this many admins")
	flags.BoolVar(&o.requireSelf, "require-self", true, "Ensure --github-token-path user is an admin")
	flags.Float64Var(&o.maximumDelta, "maximum-removal-delta", defaultDelta, "Fail if config removes more than this fraction of current members")
	flags.StringVar(&o.config, "config-path", "", "Path to org config.yaml")
	flags.BoolVar(&o.confirm, "confirm", false, "Mutate github if set")
	flags.StringVar(&o.dump, "dump", "", "Output current config of this org if set")
	flags.BoolVar(&o.dumpFull, "dump-full", false, "Output current config of the org as a valid input config file instead of a snippet")
	flags.BoolVar(&o.ignoreInvitees, "ignore-invitees", false, "Do not compare missing members with active invitations (compatibility for GitHub Enterprise)")
	flags.BoolVar(&o.ignoreSecretTeams, "ignore-secret-teams", false, "Do not dump or update secret teams if set")
	flags.BoolVar(&o.ignoreEnterpriseTeams, "ignore-enterprise-teams", false, "Skip enterprise teams: they are not dumped or reconciled, and their members are never removed from the org. In --dump, members whose org membership comes only from an enterprise team (no direct membership, not on a regular team) are omitted from members/admins")
	flags.BoolVar(&o.fixOrg, "fix-org", false, "Change org metadata if set")
	flags.BoolVar(&o.fixOrgMembers, "fix-org-members", false, "Add/remove org members if set")
	flags.BoolVar(&o.fixTeams, "fix-teams", false, "Create/delete/update teams if set")
	flags.BoolVar(&o.fixTeamMembers, "fix-team-members", false, "Add/remove team members if set")
	flags.BoolVar(&o.fixTeamRepos, "fix-team-repos", false, "Add/remove team permissions on repos if set")
	flags.BoolVar(&o.fixRepos, "fix-repos", false, "Create/update repositories if set")
	flags.BoolVar(&o.fixCollaborators, "fix-collaborators", false, "Add/remove/update repository collaborators if set")
	flags.BoolVar(&o.fixRulesets, "fix-rulesets", false, "Create/update/delete repository rulesets if set")
	flags.BoolVar(&o.fixOrgRoles, "fix-org-roles", false, "Assign/remove organization roles to teams and users if set")
	flags.BoolVar(&o.allowRepoArchival, "allow-repo-archival", false, "If set, archiving repos is allowed while updating repos")
	flags.BoolVar(&o.allowRepoPublish, "allow-repo-publish", false, "If set, changing repository visibility to public is allowed while updating repos")
	flags.StringVar(&o.reportPath, "report-path", "", "If set, write a machine-readable JSON report (versioned via schema_version) of planned (dry-run, best-effort) or applied (--confirm) changes to this file. The dry-run plan can diverge for objects the run would create or rename. Nothing is written to stdout or the log stream; if unset, no report is produced.")
	flags.StringVar(&o.logLevel, "log-level", logrus.InfoLevel.String(), fmt.Sprintf("Logging level, one of %v", logrus.AllLevels))
	o.github.AddCustomizedFlags(flags, flagutil.ThrottlerDefaults(defaultTokens, defaultBurst))
	if err := flags.Parse(args); err != nil {
		return err
	}

	level, err := logrus.ParseLevel(o.logLevel)
	if err != nil {
		return fmt.Errorf("--log-level invalid: %w", err)
	}
	logrus.SetLevel(level)
	logrus.SetReportCaller(level >= logrus.DebugLevel)

	if err := o.github.Validate(!o.confirm); err != nil {
		return err
	}

	if o.minAdmins < 2 {
		return fmt.Errorf("--min-admins=%d must be at least 2", o.minAdmins)
	}
	if o.maximumDelta > 1 || o.maximumDelta < 0 {
		return fmt.Errorf("--maximum-removal-delta=%f must be a non-negative number less than 1.0", o.maximumDelta)
	}

	if o.confirm && o.dump != "" && o.github.AppID == "" {
		return fmt.Errorf("--confirm cannot be used with --dump=%s", o.dump)
	}

	if o.dump != "" && !o.confirm && o.github.AppID != "" {
		return fmt.Errorf("--confirm has to be used with --dump=%s and --github-app-id", o.dump)
	}

	if o.config == "" && o.dump == "" {
		return errors.New("--config-path or --dump required")
	}
	if o.config != "" && o.dump != "" {
		return fmt.Errorf("--config-path=%s and --dump=%s cannot both be set", o.config, o.dump)
	}

	if o.reportPath != "" && o.dump != "" {
		return fmt.Errorf("--report-path=%s cannot be used with --dump=%s: --dump makes no changes to report", o.reportPath, o.dump)
	}

	if o.dumpFull && o.dump == "" {
		return errors.New("--dump-full can't be used without --dump")
	}

	if o.fixTeamMembers && !o.fixTeams {
		return fmt.Errorf("--fix-team-members requires --fix-teams")
	}

	if o.fixTeamRepos && !o.fixTeams {
		return fmt.Errorf("--fix-team-repos requires --fix-teams")
	}

	if o.fixOrgRoles && !o.fixTeams {
		return fmt.Errorf("--fix-org-roles requires --fix-teams")
	}

	return nil
}

func main() {
	logrusutil.ComponentInit()

	o := parseOptions()

	githubClient, err := o.github.GitHubClient(!o.confirm)
	if err != nil {
		logrus.WithError(err).Fatal("Error getting GitHub client.")
	}

	if o.dump != "" {
		// A dump only reads existing state, so a 404 is not worth retrying.
		githubClient.SetMax404Retries(0)
		ret, err := dumpOrgConfig(githubClient, o.dump, o.ignoreSecretTeams, o.ignoreEnterpriseTeams, o.github.AppID)
		if err != nil {
			logrus.WithError(err).Fatalf("Dump %s failed to collect current data.", o.dump)
		}
		var output any
		if o.dumpFull {
			output = org.FullConfig{
				Orgs: map[string]org.Config{o.dump: *ret},
			}
		} else {
			output = ret
		}
		out, err := yaml.Marshal(output)
		if err != nil {
			logrus.WithError(err).Fatalf("Dump %s failed to marshal output.", o.dump)
		}
		logrus.Infof("Dumping orgs[\"%s\"]:", o.dump)
		fmt.Println(string(out))
		return
	}

	raw, err := os.ReadFile(o.config)
	if err != nil {
		logrus.WithError(err).Fatal("Could not read --config-path file")
	}

	var cfg org.FullConfig
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		logrus.WithError(err).Fatal("Failed to load configuration")
	}

	// Create the report file before reconciling so a bad path, missing directory
	// or permissions problem fails fast, rather than after a --confirm run has
	// already applied changes it cannot reproduce on a re-run.
	var (
		reportFile *os.File
		report     *changeReport
	)
	if o.reportPath != "" {
		reportFile, err = os.Create(o.reportPath)
		if err != nil {
			logrus.WithError(err).Fatalf("Failed to create change report file %s", o.reportPath)
		}
		report = newChangeReport(!o.confirm)
	}
	// When --report-path is unset report stays nil, which every record path treats
	// as a no-op, so nothing is accumulated for runs that did not opt in.

	var configErr error
	for name, orgcfg := range cfg.Orgs {
		if err := configureOrg(o, githubClient, name, orgcfg, report); err != nil {
			configErr = err
			break
		}
	}

	// Write the report before exiting, even when an org failed: a --confirm run may
	// have already applied changes to earlier orgs, and the report is the record of
	// what it did. os.Exit (via Fatalf) skips deferred calls, so this must run
	// explicitly before the fatal below. An aborted run left later orgs
	// unreconciled, so flag the report as incomplete.
	if configErr != nil {
		report.markIncomplete()
	}
	emitReport(reportFile, report)

	if configErr != nil {
		logrus.Fatalf("Configuration failed: %v", configErr)
	}
	logrus.Info("Finished syncing configuration.")
}

// emitReport writes the end-of-run change report, as machine-readable JSON, to
// the file opened for --report-path. It is a no-op when f is nil (the flag was
// unset): peribolos writes nothing to stdout or the log stream for the report, so
// runs that do not opt in keep their pre-existing output untouched (tooling
// parsing those streams is unaffected). The file is opened before reconciliation
// (see main), so by the time this runs only a write/flush error remains, which it
// logs without failing the already-completed run.
func emitReport(f *os.File, report *changeReport) {
	if f == nil {
		return
	}
	out := report.output()
	// Check the Close error too: buffered data may only be flushed (and fail, e.g.
	// ENOSPC) at Close, which would otherwise leave a truncated report unnoticed.
	writeErr := writeJSONReport(f, out)
	closeErr := f.Close()
	switch {
	case writeErr != nil:
		logrus.WithError(writeErr).Errorf("Failed to write change report to %s", f.Name())
	case closeErr != nil:
		logrus.WithError(closeErr).Errorf("Failed to close change report file %s", f.Name())
	}
}

type dumpClient interface {
	GetOrg(name string) (*github.Organization, error)
	GetOrgPullRequestCreationCap(org string) (*github.PullRequestCreationCap, error)
	GetRepoPullRequestCreationCap(org, repo string) (*github.PullRequestCreationCap, error)
	ListOrgMembers(org, role string) ([]github.TeamMember, error)
	GetOrgMembership(org, user string) (*github.OrgMembership, error)
	ListTeams(org string) ([]github.Team, error)
	ListTeamMembersBySlug(org, teamSlug, role string) ([]github.TeamMember, error)
	ListTeamReposBySlug(org, teamSlug string) ([]github.Repo, error)
	GetRepo(owner, name string) (github.FullRepo, error)
	GetRepos(org string, isUser bool) ([]github.Repo, error)
	ListDirectCollaboratorsWithPermissions(org, repo string) (map[string]github.RepoPermissionLevel, error)
	ListOrganizationRoles(org string) ([]github.OrganizationRole, error)
	ListTeamsWithRole(org string, roleID int) ([]github.OrganizationRoleAssignment, error)
	ListUsersWithRole(org string, roleID int) ([]github.OrganizationRoleAssignment, error)
	BotUser() (*github.UserData, error)
}

func dumpOrgConfig(client dumpClient, orgName string, ignoreSecretTeams bool, ignoreEnterpriseTeams bool, appID string) (*org.Config, error) {
	out := org.Config{}
	meta, err := client.GetOrg(orgName)
	if err != nil {
		return nil, fmt.Errorf("failed to get org: %w", err)
	}
	out.Metadata.BillingEmail = &meta.BillingEmail
	out.Metadata.Company = &meta.Company
	out.Metadata.Email = &meta.Email
	out.Metadata.Name = &meta.Name
	out.Metadata.Description = &meta.Description
	out.Metadata.Location = &meta.Location
	out.Metadata.HasOrganizationProjects = &meta.HasOrganizationProjects
	out.Metadata.HasRepositoryProjects = &meta.HasRepositoryProjects
	drp := github.RepoPermissionLevel(meta.DefaultRepositoryPermission)
	out.Metadata.DefaultRepositoryPermission = &drp
	out.Metadata.MembersCanCreateRepositories = &meta.MembersCanCreateRepositories

	var runningAsAdmin bool
	runningAs, err := client.BotUser()
	if err != nil {
		return nil, fmt.Errorf("failed to obtain username for this token")
	}
	admins, err := client.ListOrgMembers(orgName, github.RoleAdmin)
	if err != nil {
		return nil, fmt.Errorf("failed to list org admins: %w", err)
	}
	logrus.Debugf("Found %d admins", len(admins))
	// Determine admin status over the full admin list, before the filtering below, so that
	// excluding an enterprise-team admin cannot flip the admin:org guard.
	for _, m := range admins {
		if runningAs.Login == m.Login || appID != "" {
			runningAsAdmin = true
		}
	}

	if !runningAsAdmin {
		return nil, fmt.Errorf("--dump must be run with admin:org scope token")
	}

	if current, err := client.GetOrgPullRequestCreationCap(orgName); err != nil {
		logrus.WithError(err).Warnf("Failed to get pull request creation cap for %s; omitting it from dump", orgName)
	} else {
		out.Metadata.PullRequestCreationCap = dumpPullRequestCreationCap(current)
	}

	orgMembers, err := client.ListOrgMembers(orgName, github.RoleMember)
	if err != nil {
		return nil, fmt.Errorf("failed to list org members: %w", err)
	}
	logrus.Debugf("Found %d members", len(orgMembers))

	teams, err := client.ListTeams(orgName)
	if err != nil {
		return nil, fmt.Errorf("failed to list teams: %w", err)
	}
	logrus.Debugf("Found %d teams", len(teams))

	// When ignoring enterprise teams, omit enterprise-managed members from the dumped org
	// members/admins. GitHub confers org membership through an enterprise team, but that
	// membership is managed at the enterprise level: peribolos cannot remove it (a delete
	// only strips the direct membership - the user remains via the enterprise team), so
	// dumping it would produce unmanageable drift.
	//
	// A member is kept when peribolos can manage them: either they are on a regular
	// (non-ignored) team - which requires, and joining grants, a direct org membership
	// (verified live against github.com) - or GET /orgs/{org}/memberships reports a direct
	// membership. The regular-team check is a structural guard: a login the dump emits into a
	// team is never omitted, so the result always satisfies configureOrgMembers' invariant
	// that team members are org members, regardless of what direct_membership reports (e.g. on
	// GHES). The per-user membership lookup is therefore needed only for enterprise-team
	// members who are on no regular team. regularTeamMembers is populated by the team loop
	// below; the filtering happens afterwards.
	var enterpriseMembers sets.Set[string]
	if ignoreEnterpriseTeams {
		enterpriseMembers, err = enterpriseTeamMembers(client, orgName, teams)
		if err != nil {
			return nil, fmt.Errorf("listing enterprise team members for dump (does the token have org admin/read access to enterprise team membership?): %w", err)
		}
	}
	regularTeamMembers := sets.New[string]()

	names := map[int]string{}   // what's the name of a team?
	idMap := map[int]org.Team{} // metadata for a team
	children := map[int][]int{} // what children does it have
	var tops []int              // what are the top-level teams
	slugToName := map[string]string{}
	// Slugs of teams intentionally excluded from the dump (secret/enterprise per
	// ignore flags). Used to keep such teams out of dumped role assignments so we
	// do not leak ignored teams as raw slugs.
	ignoredTeamSlugs := sets.New[string]()

	for _, t := range teams {
		logger := logrus.WithFields(logrus.Fields{"id": t.ID, "name": t.Name})
		if ignoreEnterpriseTeams && t.Type == github.TeamTypeEnterprise {
			logger.Debug("Skipping enterprise team.")
			ignoredTeamSlugs.Insert(t.Slug)
			continue
		}
		p := org.Privacy(t.Privacy)
		if ignoreSecretTeams && p == org.Secret {
			logger.Debug("Ignoring secret team.")
			ignoredTeamSlugs.Insert(t.Slug)
			continue
		}
		slugToName[t.Slug] = t.Name
		d := t.Description
		nt := org.Team{
			TeamMetadata: org.TeamMetadata{
				Description: &d,
				Privacy:     &p,
			},
			Maintainers: []string{},
			Members:     []string{},
			Children:    map[string]org.Team{},
			Repos:       map[string]github.RepoPermissionLevel{},
		}
		maintainers, err := client.ListTeamMembersBySlug(orgName, t.Slug, github.RoleMaintainer)
		if err != nil {
			return nil, fmt.Errorf("failed to list team %d(%s) maintainers: %w", t.ID, t.Name, err)
		}
		logger.Debugf("Found %d maintainers.", len(maintainers))
		for _, m := range maintainers {
			logger.WithField("login", m.Login).Debug("Recording maintainer.")
			nt.Maintainers = append(nt.Maintainers, m.Login)
			regularTeamMembers.Insert(github.NormLogin(m.Login))
		}
		teamMembers, err := client.ListTeamMembersBySlug(orgName, t.Slug, github.RoleMember)
		if err != nil {
			return nil, fmt.Errorf("failed to list team %d(%s) members: %w", t.ID, t.Name, err)
		}
		logger.Debugf("Found %d members.", len(teamMembers))
		for _, m := range teamMembers {
			logger.WithField("login", m.Login).Debug("Recording member.")
			nt.Members = append(nt.Members, m.Login)
			regularTeamMembers.Insert(github.NormLogin(m.Login))
		}

		names[t.ID] = t.Name
		idMap[t.ID] = nt

		if t.Parent == nil { // top level team
			logger.Debug("Marking as top-level team.")
			tops = append(tops, t.ID)
		} else { // add this id to the list of the parent's children
			logger.Debugf("Marking as child team of %d.", t.Parent.ID)
			children[t.Parent.ID] = append(children[t.Parent.ID], t.ID)
		}

		repos, err := client.ListTeamReposBySlug(orgName, t.Slug)
		if err != nil {
			return nil, fmt.Errorf("failed to list team %d(%s) repos: %w", t.ID, t.Name, err)
		}
		logger.Debugf("Found %d repo permissions.", len(repos))
		for _, repo := range repos {
			level := github.LevelFromPermissions(repo.Permissions)
			logger.WithFields(logrus.Fields{"repo": repo, "permission": level}).Debug("Recording repo permission.")
			nt.Repos[repo.Name] = level
		}
	}

	// Record org members/admins now that regular-team membership is known. Omit a login only
	// when it is an enterprise-team member, is on no regular team (structural guard: team
	// members are always kept so the dump round-trips), and has no direct org membership.
	omitFromMembership := func(login string) (bool, error) {
		norm := github.NormLogin(login)
		if !ignoreEnterpriseTeams || !enterpriseMembers.Has(norm) || regularTeamMembers.Has(norm) {
			return false, nil
		}
		membership, err := client.GetOrgMembership(orgName, login)
		if err != nil {
			return false, fmt.Errorf("failed to get org membership for %s: %w", login, err)
		}
		// Fail loud rather than guess when direct_membership is not reported (e.g. on some GitHub
		// Enterprise Server versions): defaulting to false would silently drop a real direct member,
		// and defaulting to true would keep an unmanageable indirect-only one. Both are wrong.
		if membership.DirectMembership == nil {
			return false, fmt.Errorf("org membership for %s did not report direct_membership; cannot decide whether to omit them from the dump", login)
		}
		// Keep users with a direct membership; omit only indirect-only (enterprise-conferred) ones.
		return !*membership.DirectMembership, nil
	}

	var omittedAdmins, omittedMembers []string
	for _, m := range admins {
		if omit, err := omitFromMembership(m.Login); err != nil {
			return nil, err
		} else if omit {
			omittedAdmins = append(omittedAdmins, m.Login)
			continue
		}
		logrus.WithField("login", m.Login).Debug("Recording admin.")
		out.Admins = append(out.Admins, m.Login)
	}
	for _, m := range orgMembers {
		if omit, err := omitFromMembership(m.Login); err != nil {
			return nil, err
		} else if omit {
			omittedMembers = append(omittedMembers, m.Login)
			continue
		}
		logrus.WithField("login", m.Login).Debug("Recording member.")
		out.Members = append(out.Members, m.Login)
	}
	if len(omittedAdmins) > 0 || len(omittedMembers) > 0 {
		logrus.WithFields(logrus.Fields{
			"admins":  omittedAdmins,
			"members": omittedMembers,
		}).Infof("Omitted %d admin(s) and %d member(s) from dump: org membership conferred only by an enterprise team (no direct membership).", len(omittedAdmins), len(omittedMembers))
	}

	var makeChild func(id int) org.Team
	makeChild = func(id int) org.Team {
		t := idMap[id]
		for _, cid := range children[id] {
			child := makeChild(cid)
			t.Children[names[cid]] = child
		}
		return t
	}

	out.Teams = make(map[string]org.Team, len(tops))
	for _, id := range tops {
		out.Teams[names[id]] = makeChild(id)
	}

	repos, err := client.GetRepos(orgName, false)
	if err != nil {
		return nil, fmt.Errorf("failed to list org repos: %w", err)
	}
	logrus.Debugf("Found %d repos", len(repos))
	out.Repos = make(map[string]org.Repo, len(repos))
	for _, repo := range repos {
		full, err := client.GetRepo(orgName, repo.Name)
		if err != nil {
			return nil, fmt.Errorf("failed to get repo: %w", err)
		}
		logrus.WithField("repo", full.FullName).Debug("Recording repo.")

		var visibility *github.RepoVisibility
		if full.Visibility != "" {
			visibility = &full.Visibility
		}
		repoConfig := org.PruneRepoDefaults(org.Repo{
			Description:         &full.Description,
			HomePage:            &full.Homepage,
			Visibility:          visibility,
			HasIssues:           &full.HasIssues,
			HasProjects:         &full.HasProjects,
			HasWiki:             &full.HasWiki,
			AllowMergeCommit:    &full.AllowMergeCommit,
			AllowSquashMerge:    &full.AllowSquashMerge,
			AllowRebaseMerge:    &full.AllowRebaseMerge,
			DeleteBranchOnMerge: &full.DeleteBranchOnMerge,
			Archived:            &full.Archived,
			DefaultBranch:       &full.DefaultBranch,
			// Collaborators will be set conditionally below
		})

		// Get direct collaborators (explicitly added)
		if directCollabs, err := client.ListDirectCollaboratorsWithPermissions(orgName, repo.Name); err != nil {
			logrus.WithError(err).Warnf("Failed to list direct collaborators for %s/%s", orgName, repo.Name)
		} else if len(directCollabs) > 0 {
			repoConfig.Collaborators = directCollabs
		}

		if !full.Archived {
			if current, err := client.GetRepoPullRequestCreationCap(orgName, repo.Name); err != nil {
				logrus.WithError(err).Warnf("Failed to get pull request creation cap for %s/%s; omitting it from dump", orgName, repo.Name)
			} else {
				repoConfig.PullRequestCreationCap = dumpPullRequestCreationCap(current)
			}
		}
		out.Repos[full.Name] = repoConfig
	}

	// Dump organization roles. Listing roles and their assignees requires an org
	// admin token (classic tokens: admin:org scope). A token without it (403) or an
	// org/GitHub deployment where the API is unavailable (404) should still be able to
	// dump everything else, so those are logged and skipped. Any other error (5xx
	// after retries, exhausted rate limits, timeout, decode failure) is returned
	// rather than silently dropping roles from the dump.
	roles, err := client.ListOrganizationRoles(orgName)
	if err != nil {
		if !github.IsNotFound(err) && !github.IsForbidden(err) {
			return nil, fmt.Errorf("failed to list organization roles for %s: %w", orgName, err)
		}
		logrus.WithError(err).Warnf("Failed to list organization roles for %s; omitting roles from dump", orgName)
		roles = nil
	}
	logrus.Debugf("Found %d organization roles", len(roles))
	for _, role := range roles {
		logrus.WithField("role", role.Name).Debug("Recording organization role.")

		// Get teams with this role. As above, 403/404 is best-effort (skip the role);
		// any other error is returned rather than dropping the role silently.
		teamsWithRole, err := client.ListTeamsWithRole(orgName, role.ID)
		if err != nil {
			if !github.IsNotFound(err) && !github.IsForbidden(err) {
				return nil, fmt.Errorf("failed to list teams with role %s for %s: %w", role.Name, orgName, err)
			}
			logrus.WithError(err).Warnf("Failed to list teams with role %s for %s; skipping role in dump", role.Name, orgName)
			continue
		}

		// Get users with this role (same best-effort-only-on-403/404 handling).
		usersWithRole, err := client.ListUsersWithRole(orgName, role.ID)
		if err != nil {
			if !github.IsNotFound(err) && !github.IsForbidden(err) {
				return nil, fmt.Errorf("failed to list users with role %s for %s: %w", role.Name, orgName, err)
			}
			logrus.WithError(err).Warnf("Failed to list users with role %s for %s; skipping role in dump", role.Name, orgName)
			continue
		}

		// Build team list. Teams that were intentionally excluded from the dump
		// (secret/enterprise per ignore flags) are skipped so we do not leak them
		// as raw slugs and produce a config that fails ValidateRoles on re-apply.
		// Indirect assignments are also skipped: a child team that only inherits the
		// role from its parent should not be dumped as a direct grant, otherwise a
		// re-apply would promote the inherited role into a direct one that survives
		// revoking the parent's role. "mixed" (direct + inherited) is kept as direct.
		var teamNames []string
		for _, team := range teamsWithRole {
			if !team.IsDirect() {
				logrus.WithField("team", team.Slug).Debug("Skipping indirect role team assignment (inherited from a parent team).")
				continue
			}
			if name, ok := slugToName[team.Slug]; ok {
				teamNames = append(teamNames, name)
			} else if ignoredTeamSlugs.Has(team.Slug) {
				logrus.WithField("team", team.Slug).Debug("Skipping role team assignment for intentionally ignored team.")
			} else {
				// The team holds the role but is not in the org's team list (a rename/delete
				// race, or a team this token cannot see). Emitting its raw slug would produce
				// a role assignment that does not resolve to a config team and would fail
				// ValidateRoles on re-apply, so skip it and surface the omission at Warn.
				logrus.Warnf("Skipping role %s assignment for team %s in dump: team not found in the org's team list (renamed, deleted, or not visible to this token)", role.Name, team.Slug)
			}
		}

		// Build user list, filtering out indirect assignments (users who have the role via team membership)
		var userLogins []string
		for _, user := range usersWithRole {
			if !user.IsDirect() {
				continue
			}
			userLogins = append(userLogins, user.Login)
		}

		if len(teamNames) > 0 || len(userLogins) > 0 {
			if out.Roles == nil {
				out.Roles = make(map[string]org.Role)
			}
			out.Roles[role.Name] = org.Role{
				Teams: teamNames,
				Users: userLogins,
			}
		}
	}

	return &out, nil
}

type orgClient interface {
	BotUser() (*github.UserData, error)
	DeleteOrgInvitation(org string, invitationID int) error
	ListOrgMembers(org, role string) ([]github.TeamMember, error)
	ListTeams(org string) ([]github.Team, error)
	ListTeamMembersBySlug(org, teamSlug, role string) ([]github.TeamMember, error)
	RemoveOrgMembership(org, user string) error
	UpdateOrgMembership(org, user string, admin bool) (*github.OrgMembership, error)
}

// enterpriseTeamMemberClient lists the members of a team by slug.
type enterpriseTeamMemberClient interface {
	ListTeamMembersBySlug(org, teamSlug, role string) ([]github.TeamMember, error)
}

// enterpriseTeamMembers returns the normalized logins of every member of an enterprise
// team among the provided teams. Enterprise team membership is managed at the enterprise
// level, so callers use this set to treat those members specially when
// --ignore-enterprise-teams is set. The two callers then diverge in what they do with it:
// configureOrgMembers never removes them during org-member reconciliation (it cannot remove
// enterprise-conferred membership; adds and role changes for listed members still apply),
// while dumpOrgConfig omits only those who are on no regular team and also lack a direct
// membership (see its call site). Teams whose members cannot be listed are collected
// into the returned aggregated error; the successfully listed members are still returned.
// Both callers treat that error as fatal, because acting on a partial set is unsafe:
// dumpOrgConfig would silently emit enterprise-managed members into the dumped config, and
// configureOrgMembers could remove them from the org. Neither proceeds on an incomplete set.
func enterpriseTeamMembers(client enterpriseTeamMemberClient, orgName string, teams []github.Team) (sets.Set[string], error) {
	enterpriseMembers := sets.New[string]()
	var errs []error
	for _, t := range teams {
		if t.Type != github.TeamTypeEnterprise {
			continue
		}
		members, err := client.ListTeamMembersBySlug(orgName, t.Slug, github.RoleAll)
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to list enterprise team %s members: %w", t.Slug, err))
			continue
		}
		for _, m := range members {
			enterpriseMembers.Insert(github.NormLogin(m.Login))
		}
	}
	return enterpriseMembers, utilerrors.NewAggregate(errs)
}

func configureOrgMembers(opt options, client orgClient, orgName string, orgConfig org.Config, invitees sets.Set[string], failedInvites map[string][]int, report *changeReport) error {
	// Get desired state
	wantAdmins := sets.New[string](orgConfig.Admins...)
	wantMembers := sets.New[string](orgConfig.Members...)

	// Sanity desired state
	if n := len(wantAdmins); n < opt.minAdmins {
		return fmt.Errorf("%s must specify at least %d admins, only found %d", orgName, opt.minAdmins, n)
	}
	var missing []string
	for _, r := range opt.requiredAdmins.Strings() {
		if !wantAdmins.Has(r) {
			missing = append(missing, r)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%s must specify %v as admins, missing %v", orgName, opt.requiredAdmins, missing)
	}
	if opt.requireSelf {
		if me, err := client.BotUser(); err != nil {
			return fmt.Errorf("cannot determine user making requests for %s: %v", opt.github.TokenPath, err)
		} else if !wantAdmins.Has(me.Login) {
			return fmt.Errorf("authenticated user %s is not an admin of %s", me.Login, orgName)
		}
	}

	// Get current state
	haveAdmins := sets.Set[string]{}
	haveMembers := sets.Set[string]{}
	ms, err := client.ListOrgMembers(orgName, github.RoleAdmin)
	if err != nil {
		return fmt.Errorf("failed to list %s admins: %w", orgName, err)
	}
	for _, m := range ms {
		haveAdmins.Insert(m.Login)
	}
	if ms, err = client.ListOrgMembers(orgName, github.RoleMember); err != nil {
		return fmt.Errorf("failed to list %s members: %w", orgName, err)
	}
	for _, m := range ms {
		haveMembers.Insert(m.Login)
	}

	have := memberships{members: haveMembers, super: haveAdmins}
	want := memberships{members: wantMembers, super: wantAdmins}
	have.normalize()
	want.normalize()

	// Snapshot the true current membership before any reconciliation-only filtering
	// below strips it. The report classifies add vs update (and the prior role)
	// against this, so --ignore-enterprise-teams does not misreport an enterprise
	// member's demotion as a plain add, or a no-op PUT as an add.
	reportHave := memberships{members: have.members.Clone(), super: have.super.Clone()}

	if opt.ignoreEnterpriseTeams {
		allTeams, err := client.ListTeams(orgName)
		if err != nil {
			return fmt.Errorf("failed to list %s teams: %w", orgName, err)
		}
		enterpriseMembers, err := enterpriseTeamMembers(client, orgName, allTeams)
		if err != nil {
			// Fail loud rather than reconcile against a partial exclusion set: acting on it could
			// remove members the enterprise team confers. This aborts the whole org run (repos,
			// teams and collaborators included), so a persistent failure needs fixing, likely the
			// token's org admin/read access to enterprise team membership.
			return fmt.Errorf("failed to list %s enterprise team members (does the token have org admin/read access to enterprise team membership?): %w", orgName, err)
		}
		if len(enterpriseMembers) > 0 {
			logrus.Infof("Excluding %d enterprise team members from org member reconciliation: %s",
				len(enterpriseMembers), strings.Join(sets.List(enterpriseMembers), ", "))
			have.super = have.super.Difference(enterpriseMembers)
			have.members = have.members.Difference(enterpriseMembers)
		}
	}

	// Figure out who to remove
	remove := have.all().Difference(want.all())

	// Sanity check changes
	if d := float64(len(remove)) / float64(len(have.all())); d > opt.maximumDelta {
		return fmt.Errorf("cannot delete %d memberships or %.3f of %s (exceeds limit of %.3f)", len(remove), d, orgName, opt.maximumDelta)
	}

	teamMembers := sets.Set[string]{}
	teamNames := sets.Set[string]{}
	duplicateTeamNames := sets.Set[string]{}
	for name, team := range orgConfig.Teams {
		teamMembers.Insert(team.Members...)
		teamMembers.Insert(team.Maintainers...)
		if teamNames.Has(name) {
			duplicateTeamNames.Insert(name)
		}
		teamNames.Insert(name)
		for _, n := range team.Previously {
			if teamNames.Has(n) {
				duplicateTeamNames.Insert(n)
			}
			teamNames.Insert(n)
		}
	}

	teamMembers = normalize(teamMembers)
	if outside := teamMembers.Difference(want.all()); len(outside) > 0 {
		return fmt.Errorf("all team members/maintainers must also be org members: %s", strings.Join(sets.List(outside), ", "))
	}

	if n := len(duplicateTeamNames); n > 0 {
		return fmt.Errorf("team names must be unique (including previous names), %d duplicated names: %s", n, strings.Join(sets.List(duplicateTeamNames), ", "))
	}

	adder := func(user string, super bool) error {
		if invitees.Has(user) { // Do not add them, as this causes another invite.
			logrus.Infof("Waiting for %s to accept invitation to %s", user, orgName)
			return nil
		}
		for _, invID := range failedInvites[user] {
			if err := client.DeleteOrgInvitation(orgName, invID); err != nil {
				logrus.WithError(err).Warnf("DeleteOrgInvitation(%s, %d) failed", orgName, invID)
			} else {
				logrus.Infof("Cleared failed invitation %d for %s in %s", invID, user, orgName)
			}
		}
		role := github.RoleMember
		if super {
			role = github.RoleAdmin
		}
		om, err := client.UpdateOrgMembership(orgName, user, super)
		if err != nil {
			logrus.WithError(err).Warnf("UpdateOrgMembership(%s, %s, %t) failed", orgName, user, super)
			if github.IsNotFound(err) {
				// this could be caused by someone removing their account
				// or a typo in the configuration but should not crash the sync
				err = nil
			}
			// The membership was not changed, so do not record it: a swallowed
			// 404 would otherwise be reported as an applied add.
			return err
		}
		// Record only after the call succeeds (in dry-run the call is a no-op that
		// returns no error), so the report reflects memberships that actually changed.
		report.recordMemberAdd(kindOrgMember, orgName, "", user, reportHave, super)
		if om.State == github.StatePending {
			logrus.Infof("Invited %s to %s as a %s", user, orgName, role)
			// Track the new invitation so role assignment can skip this user
			invitees.Insert(github.NormLogin(user))
		} else {
			logrus.Infof("Set %s as a %s of %s", user, role, orgName)
		}
		return nil
	}

	remover := func(user string) error {
		if err := client.RemoveOrgMembership(orgName, user); err != nil {
			logrus.WithError(err).Warnf("RemoveOrgMembership(%s, %s) failed", orgName, user)
			return err
		}
		report.recordMemberRemove(kindOrgMember, orgName, "", user, reportHave)
		return nil
	}

	return configureMembers(have, want, invitees, adder, remover)
}

type memberships struct {
	members sets.Set[string]
	super   sets.Set[string]
}

func (m memberships) all() sets.Set[string] {
	return m.members.Union(m.super)
}

func normalize(s sets.Set[string]) sets.Set[string] {
	out := sets.Set[string]{}
	for i := range s {
		out.Insert(github.NormLogin(i))
	}
	return out
}

// collaboratorInfo holds permission and original username for a normalized user
type collaboratorInfo struct {
	permission   github.RepoPermissionLevel
	originalName string
}

// collaboratorMap manages collaborator usernames to permissions with normalization support
type collaboratorMap struct {
	collaborators map[string]collaboratorInfo // normalized_username -> collaborator info
}

// newCollaboratorMap creates a collaborator map from a raw username->permission map
func newCollaboratorMap(raw map[string]github.RepoPermissionLevel) collaboratorMap {
	cm := collaboratorMap{
		collaborators: make(map[string]collaboratorInfo, len(raw)),
	}
	for username, permission := range raw {
		normalized := github.NormLogin(username)
		cm.collaborators[normalized] = collaboratorInfo{
			permission:   permission,
			originalName: username,
		}
	}
	return cm
}

// originalName returns the original casing for a normalized username
func (cm collaboratorMap) originalName(normalizedUser string) string {
	return cm.collaborators[normalizedUser].originalName
}

func (m *memberships) normalize() {
	m.members = normalize(m.members)
	m.super = normalize(m.super)
}

// repoInvitationsData returns pending repository invitations with both permissions and IDs
func repoInvitationsData(client collaboratorClient, orgName, repoName string) (map[string]github.RepoPermissionLevel, map[string]int, error) {
	permissions := map[string]github.RepoPermissionLevel{}
	invitationIDs := map[string]int{}

	is, err := client.ListRepoInvitations(orgName, repoName)
	if err != nil {
		return nil, nil, err
	}

	for _, i := range is {
		if i.Invitee == nil || i.Invitee.Login == "" {
			continue
		}
		normalizedLogin := github.NormLogin(i.Invitee.Login)
		permissions[normalizedLogin] = i.Permission
		invitationIDs[normalizedLogin] = i.InvitationID
	}

	return permissions, invitationIDs, nil
}

func configureMembers(have, want memberships, invitees sets.Set[string], adder func(user string, super bool) error, remover func(user string) error) error {
	have.normalize()
	want.normalize()
	if both := want.super.Intersection(want.members); len(both) > 0 {
		return fmt.Errorf("users in both roles: %s", strings.Join(sets.List(both), ", "))
	}
	havePlusInvites := have.all().Union(invitees)
	remove := havePlusInvites.Difference(want.all())
	members := want.members.Difference(have.members)
	supers := want.super.Difference(have.super)

	var errs []error
	for u := range members {
		if err := adder(u, false); err != nil {
			errs = append(errs, err)
		}
	}
	for u := range supers {
		if err := adder(u, true); err != nil {
			errs = append(errs, err)
		}
	}

	for u := range remove {
		if err := remover(u); err != nil {
			errs = append(errs, err)
		}
	}

	return utilerrors.NewAggregate(errs)
}

// findTeam returns teams[n] for the first n in [name, previousNames, ...] that is in teams.
func findTeam(teams map[string]github.Team, name string, previousNames ...string) *github.Team {
	if t, ok := teams[name]; ok {
		return &t
	}
	for _, p := range previousNames {
		if t, ok := teams[p]; ok {
			return &t
		}
	}
	return nil
}

// validateTeamNames returns an error if any current/previous names are used multiple times in the config.
func validateTeamNames(orgConfig org.Config) error {
	// Does the config duplicate any team names?
	used := sets.Set[string]{}
	dups := sets.Set[string]{}
	for name, orgTeam := range orgConfig.Teams {
		if used.Has(name) {
			dups.Insert(name)
		} else {
			used.Insert(name)
		}
		for _, n := range orgTeam.Previously {
			if used.Has(n) {
				dups.Insert(n)
			} else {
				used.Insert(n)
			}
		}
	}
	if n := len(dups); n > 0 {
		return fmt.Errorf("%d duplicated names: %s", n, strings.Join(sets.List(dups), ", "))
	}
	return nil
}

type teamClient interface {
	ListTeams(org string) ([]github.Team, error)
	CreateTeam(org string, team github.Team) (*github.Team, error)
	DeleteTeamBySlug(org, teamSlug string) error
}

// configureTeams returns the ids for all expected team names, creating/deleting teams as necessary.
// It also returns the slugs of teams that were intentionally excluded per the ignore flags
// (secret/enterprise), so callers such as configureOrgRoles can leave those teams' role
// assignments untouched instead of reconciling against a filtered team set.
func configureTeams(client teamClient, orgName string, orgConfig org.Config, maxDelta float64, ignoreSecretTeams bool, ignoreEnterpriseTeams bool, report *changeReport) (map[string]github.Team, sets.Set[string], sets.Set[string], error) {
	if err := validateTeamNames(orgConfig); err != nil {
		return nil, nil, nil, err
	}

	// What teams exist?
	teams := map[string]github.Team{}
	slugs := sets.Set[string]{}
	// Slugs of teams intentionally excluded per the ignore flags. These are kept out of
	// role reconciliation so we do not strip role assignments from teams we do not manage.
	ignoredTeamSlugs := sets.New[string]()
	// Subset of ignoredTeamSlugs whose teams are secret. Role reconciliation reports these
	// by count rather than by slug so that secret team names never reach the logs.
	ignoredSecretTeamSlugs := sets.New[string]()
	teamList, err := client.ListTeams(orgName)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to list teams: %w", err)
	}
	logrus.Debugf("Found %d teams", len(teamList))
	for _, t := range teamList {
		if ignoreEnterpriseTeams && t.Type == github.TeamTypeEnterprise {
			logrus.Infof("Skipping enterprise team %s(%s) — managed at the enterprise level", t.Slug, t.Name)
			ignoredTeamSlugs.Insert(t.Slug)
			continue
		}
		if ignoreSecretTeams && org.Privacy(t.Privacy) == org.Secret {
			ignoredTeamSlugs.Insert(t.Slug)
			ignoredSecretTeamSlugs.Insert(t.Slug)
			continue
		}
		teams[t.Slug] = t
		slugs.Insert(t.Slug)
	}
	if ignoreSecretTeams {
		logrus.Debugf("Found %d non-secret teams", len(teamList))
	}

	// What is the lowest ID for each team?
	older := map[string][]github.Team{}
	names := map[string]github.Team{}
	for _, t := range teams {
		logger := logrus.WithFields(logrus.Fields{"id": t.ID, "name": t.Name})
		n := t.Name
		switch val, ok := names[n]; {
		case !ok: // first occurrence of the name
			logger.Debug("First occurrence of this team name.")
			names[n] = t
		case ok && t.ID < val.ID: // t has the lower ID, replace and send current to older set
			logger.Debugf("Replacing previous recorded team (%d) with this one due to smaller ID.", val.ID)
			names[n] = t
			older[n] = append(older[n], val)
		default: // t does not have smallest id, add it to older set
			logger.Debugf("Adding team (%d) to older set as a smaller ID is already recoded for it.", val.ID)
			older[n] = append(older[n], val)
		}
	}

	// What team are we using for each configured name, and which names are missing?
	matches := map[string]github.Team{}
	missing := map[string]org.Team{}
	used := sets.Set[string]{}
	var match func(teams map[string]org.Team)
	match = func(teams map[string]org.Team) {
		for name, orgTeam := range teams {
			logger := logrus.WithField("name", name)
			match(orgTeam.Children)
			t := findTeam(names, name, orgTeam.Previously...)
			if t == nil {
				missing[name] = orgTeam
				logger.Debug("Could not find team in GitHub for this configuration.")
				continue
			}
			matches[name] = *t // t.Name != name if we matched on orgTeam.Previously
			logger.WithField("id", t.ID).Debug("Found a team in GitHub for this configuration.")
			used.Insert(t.Slug)
		}
	}
	match(orgConfig.Teams)

	// First compute teams we will delete, ensure we are not deleting too many
	unused := slugs.Difference(used)
	if delta := float64(len(unused)) / float64(len(slugs)); delta > maxDelta {
		return nil, nil, nil, fmt.Errorf("cannot delete %d teams or %.3f of %s teams (exceeds limit of %.3f)", len(unused), delta, orgName, maxDelta)
	}

	// Create any missing team names
	var failures []string
	for name, orgTeam := range missing {
		t := &github.Team{Name: name}
		if orgTeam.Description != nil {
			t.Description = *orgTeam.Description
		}
		if orgTeam.Privacy != nil {
			t.Privacy = string(*orgTeam.Privacy)
		}
		t, err := client.CreateTeam(orgName, *t)
		if err != nil {
			logrus.WithError(err).Warnf("Failed to create %s in %s", name, orgName)
			failures = append(failures, name)
			continue
		}
		report.record(change{Kind: kindTeam, Org: orgName, Target: name, Action: actionAdd})
		matches[name] = *t
		// t.Slug may include a slug already present in slugs if other actors are deleting teams.
		used.Insert(t.Slug)
	}
	if n := len(failures); n > 0 {
		return nil, nil, nil, fmt.Errorf("failed to create %d teams: %s", n, strings.Join(failures, ", "))
	}

	// Remove any IDs returned by CreateTeam() that are in the unused set.
	if reused := unused.Intersection(used); len(reused) > 0 {
		// Logically possible for:
		// * another actor to delete team N after the ListTeams() call
		// * github to reuse team N after someone deleted it
		// Therefore used may now include IDs in unused, handle this situation.
		logrus.Warnf("Will not delete %d team IDs reused by github: %v", len(reused), sets.List(reused))
		unused = unused.Difference(reused)
	}
	// Delete undeclared teams.
	for slug := range unused {
		c := change{Kind: kindTeam, Org: orgName, Target: teams[slug].Name, Action: actionRemove}
		if err := report.recordOnSuccess(c, func() error {
			return client.DeleteTeamBySlug(orgName, slug)
		}); err != nil {
			str := fmt.Sprintf("%s(%s)", slug, teams[slug].Name)
			logrus.WithError(err).Warnf("Failed to delete team %s from %s", str, orgName)
			failures = append(failures, str)
		}
	}
	if n := len(failures); n > 0 {
		return nil, nil, nil, fmt.Errorf("failed to delete %d teams: %s", n, strings.Join(failures, ", "))
	}

	// Return matches
	return matches, ignoredTeamSlugs, ignoredSecretTeamSlugs, nil
}

// updateString will return true and set have to want iff they are set and different.
func updateString(have, want *string) bool {
	switch {
	case have == nil:
		panic("have must be non-nil")
	case want == nil:
		return false // do not care what we have
	case *have == *want:
		return false // already have it
	}
	*have = *want // update value
	return true
}

// updateBool will return true and set have to want iff they are set and different.
func updateBool(have, want *bool) bool {
	switch {
	case have == nil:
		panic("have must not be nil")
	case want == nil:
		return false // do not care what we have
	case *have == *want:
		return false // already have it
	}
	*have = *want // update value
	return true
}

// pullRequestCreationCapField names the cap in the change report's changed_fields.
const pullRequestCreationCapField = "pull_request_creation_cap"

// newPullRequestCreationCapRequest returns the request that brings current to the
// wanted state, or nil when nothing needs to change. Only fields set in want are
// compared. A nil current means the state is unknown, so a request is always needed.
// want must have passed Validate.
func newPullRequestCreationCapRequest(current *github.PullRequestCreationCap, want org.PullRequestCreationCap) *github.PullRequestCreationCapRequest {
	if current != nil && *want.Enabled == current.Enabled {
		// The other fields have no effect while the cap is disabled.
		if !current.Enabled {
			return nil
		}
		if setIfChanged(current.MaxOpenPullRequests, want.MaxOpenPullRequests) == nil &&
			setIfChanged(current.IncludeDrafts, want.IncludeDrafts) == nil {
			return nil
		}
	}
	return &github.PullRequestCreationCapRequest{
		Enabled:             *want.Enabled,
		MaxOpenPullRequests: want.MaxOpenPullRequests,
		IncludeDrafts:       want.IncludeDrafts,
	}
}

// dumpPullRequestCreationCap returns the config for an enabled cap, or nil when
// the cap is disabled.
func dumpPullRequestCreationCap(current *github.PullRequestCreationCap) *org.PullRequestCreationCap {
	if !current.Enabled {
		return nil
	}
	return &org.PullRequestCreationCap{
		Enabled:             &current.Enabled,
		MaxOpenPullRequests: &current.MaxOpenPullRequests,
		IncludeDrafts:       &current.IncludeDrafts,
	}
}

type orgMetadataClient interface {
	GetOrg(name string) (*github.Organization, error)
	EditOrg(name string, org github.Organization) (*github.Organization, error)
	GetOrgPullRequestCreationCap(org string) (*github.PullRequestCreationCap, error)
	UpdateOrgPullRequestCreationCap(org string, req github.PullRequestCreationCapRequest) error
}

// configureOrgPullRequestCreationCap reconciles the org's cap and returns whether
// it changed. A nil want is unmanaged and makes no API calls.
func configureOrgPullRequestCreationCap(client orgMetadataClient, orgName string, want *org.PullRequestCreationCap) (bool, error) {
	if want == nil {
		return false, nil
	}
	current, err := client.GetOrgPullRequestCreationCap(orgName)
	if err != nil {
		return false, fmt.Errorf("failed to get %s pull request creation cap: %w", orgName, err)
	}
	req := newPullRequestCreationCapRequest(current, *want)
	if req == nil {
		return false, nil
	}
	if err := client.UpdateOrgPullRequestCreationCap(orgName, *req); err != nil {
		return false, fmt.Errorf("failed to update %s pull request creation cap: %w", orgName, err)
	}
	return true, nil
}

// configureOrgMeta will update github to have the non-nil wanted metadata values.
func configureOrgMeta(client orgMetadataClient, orgName string, want org.Metadata, report *changeReport) error {
	if err := want.PullRequestCreationCap.Validate(); err != nil {
		return fmt.Errorf("invalid %s metadata: %w", orgName, err)
	}
	cur, err := client.GetOrg(orgName)
	if err != nil {
		return fmt.Errorf("failed to get %s metadata: %w", orgName, err)
	}
	// Track the names (not values) of changed fields: org metadata can contain
	// personal data (e.g. billing email), which does not belong in the report.
	var changed []string
	track := func(name string, didChange bool) {
		if didChange {
			changed = append(changed, name)
		}
	}
	track("billing_email", updateString(&cur.BillingEmail, want.BillingEmail))
	track("company", updateString(&cur.Company, want.Company))
	track("email", updateString(&cur.Email, want.Email))
	track("name", updateString(&cur.Name, want.Name))
	track("description", updateString(&cur.Description, want.Description))
	track("location", updateString(&cur.Location, want.Location))
	if want.DefaultRepositoryPermission != nil {
		w := string(*want.DefaultRepositoryPermission)
		track("default_repository_permission", updateString(&cur.DefaultRepositoryPermission, &w))
	}
	track("has_organization_projects", updateBool(&cur.HasOrganizationProjects, want.HasOrganizationProjects))
	track("has_repository_projects", updateBool(&cur.HasRepositoryProjects, want.HasRepositoryProjects))
	track("members_can_create_repositories", updateBool(&cur.MembersCanCreateRepositories, want.MembersCanCreateRepositories))
	if len(changed) > 0 {
		if _, err := client.EditOrg(orgName, *cur); err != nil {
			return fmt.Errorf("failed to edit %s metadata: %w", orgName, err)
		}
	}
	capChanged, capErr := configureOrgPullRequestCreationCap(client, orgName, want.PullRequestCreationCap)
	track(pullRequestCreationCapField, capChanged)
	// Record before returning capErr: the metadata edit above has already applied.
	if len(changed) > 0 {
		report.record(change{Kind: kindOrgMeta, Org: orgName, Target: orgName, Action: actionUpdate, ChangedFields: changed})
	}
	return capErr
}

type inviteClient interface {
	ListOrgInvitations(org string) ([]github.OrgInvitation, error)
}

func orgInvitations(opt options, client inviteClient, orgName string) (sets.Set[string], error) {
	invitees := sets.Set[string]{}
	if (!opt.fixOrgMembers && !opt.fixTeamMembers && !opt.fixOrgRoles) || opt.ignoreInvitees {
		return invitees, nil
	}
	is, err := client.ListOrgInvitations(orgName)
	if err != nil {
		return nil, err
	}
	for _, i := range is {
		if i.Login == "" {
			continue
		}
		invitees.Insert(github.NormLogin(i.Login))
	}
	return invitees, nil
}

type failedInviteClient interface {
	ListFailedOrgInvitations(org string) ([]github.OrgInvitation, error)
}

func orgFailedInvitations(opt options, client failedInviteClient, orgName string) (map[string][]int, error) {
	// Unlike orgInvitations, this only considers fixOrgMembers — failed invitation cleanup
	// is irrelevant to team member sync, which has no equivalent delete-then-reinvite flow.
	if !opt.fixOrgMembers || opt.ignoreInvitees {
		return nil, nil
	}
	is, err := client.ListFailedOrgInvitations(orgName)
	if err != nil {
		return nil, err
	}
	result := make(map[string][]int)
	for _, i := range is {
		if i.Login == "" {
			continue
		}
		login := github.NormLogin(i.Login)
		logrus.Infof("Found failed invitation for %s in %s (reason: %s, at: %s)", login, orgName, i.FailedReason, i.FailedAt)
		result[login] = append(result[login], i.ID)
	}
	return result, nil
}

func configureOrg(opt options, client github.Client, orgName string, orgConfig org.Config, report *changeReport) error {
	// Validate role configuration early (before any API calls), but only when we are
	// actually going to reconcile roles. Like the other subsystems, role config is not
	// validated unless its --fix flag is set, so a run without --fix-org-roles (even a
	// dry run) does not check role references. With --fix-org-roles set, validation runs
	// regardless of --confirm, so a dry run surfaces undefined team/user references before
	// applying. Note this does not check that the referenced roles exist in GitHub; that
	// requires an API call and happens later in configureOrgRoles, before any mutations.
	if opt.fixOrgRoles {
		if err := orgConfig.ValidateRoles(); err != nil {
			return fmt.Errorf("invalid role configuration: %w", err)
		}
	}

	// Ensure that metadata is configured correctly.
	if !opt.fixOrg {
		logrus.Infof("Skipping org metadata configuration")
	} else if err := configureOrgMeta(client, orgName, orgConfig.Metadata, report); err != nil {
		return err
	}

	invitees, err := orgInvitations(opt, client, orgName)
	if err != nil {
		return fmt.Errorf("failed to list %s invitations: %w", orgName, err)
	}

	failedInvites, err := orgFailedInvitations(opt, client, orgName)
	if err != nil {
		return fmt.Errorf("failed to list %s failed invitations: %w", orgName, err)
	}

	// Invite/remove/update members to the org.
	if !opt.fixOrgMembers {
		logrus.Infof("Skipping org member configuration")
	} else if err := configureOrgMembers(opt, client, orgName, orgConfig, invitees, failedInvites, report); err != nil {
		return fmt.Errorf("failed to configure %s members: %w", orgName, err)
	}

	// Note: New invitations sent by configureOrgMembers are tracked in the invitees set,
	// so role assignment can skip users with pending invitations without an extra API call.

	// Create repositories in the org
	if !opt.fixRepos {
		logrus.Info("Skipping org repositories configuration")
	} else if err := configureRepos(opt, client, orgName, orgConfig, report); err != nil {
		return fmt.Errorf("failed to configure %s repos: %w", orgName, err)
	}

	// Configure repository collaborators
	if !opt.fixCollaborators {
		logrus.Info("Skipping repository collaborators configuration")
	} else {
		for repoName, repo := range orgConfig.Repos {
			if err := configureCollaborators(client, orgName, repoName, repo, report); err != nil {
				return fmt.Errorf("failed to configure %s/%s collaborators: %w", orgName, repoName, err)
			}
		}
	}

	if !opt.fixTeams {
		logrus.Infof("Skipping team and team member configuration")
	} else {
		// Find the id and current state of each declared team (create/delete as necessary)
		githubTeams, ignoredTeamSlugs, ignoredSecretTeamSlugs, err := configureTeams(client, orgName, orgConfig, opt.maximumDelta, opt.ignoreSecretTeams, opt.ignoreEnterpriseTeams, report)
		if err != nil {
			return fmt.Errorf("failed to configure %s teams: %w", orgName, err)
		}

		for name, team := range orgConfig.Teams {
			err := configureTeamAndMembers(opt, client, githubTeams, name, orgName, team, nil, report)
			if err != nil {
				return fmt.Errorf("failed to configure %s teams: %w", orgName, err)
			}

			if !opt.fixTeamRepos {
				logrus.Infof("Skipping team repo permissions configuration")
				continue
			}
			if err := configureTeamRepos(client, githubTeams, name, orgName, team, report); err != nil {
				return fmt.Errorf("failed to configure %s team %s repos: %w", orgName, name, err)
			}
		}

		// Configure organization roles
		if !opt.fixOrgRoles {
			logrus.Infof("Skipping organization roles configuration")
		} else if err := configureOrgRoles(client, orgName, orgConfig, githubTeams, ignoredTeamSlugs, ignoredSecretTeamSlugs, invitees, report); err != nil {
			return fmt.Errorf("failed to configure %s organization roles: %w", orgName, err)
		}
	}

	// Configure repository rulesets (after teams so team-repo permissions are in place)
	if !opt.fixRulesets {
		logrus.Info("Skipping repository rulesets configuration")
	} else {
		allTeams, err := client.ListTeams(orgName)
		if err != nil {
			return fmt.Errorf("failed to list %s teams: %w", orgName, err)
		}
		for repoName, repo := range orgConfig.Repos {
			if len(repo.Rulesets) == 0 {
				continue
			}
			if err := configureRepoRulesets(client, orgName, repoName, repo.Rulesets, allTeams); err != nil {
				return fmt.Errorf("failed to configure %s/%s rulesets: %w", orgName, repoName, err)
			}
		}
	}

	return nil
}

type repoClient interface {
	GetRepo(orgName, repo string) (github.FullRepo, error)
	GetRepos(orgName string, isUser bool) ([]github.Repo, error)
	CreateRepo(owner string, isUser bool, repo github.RepoCreateRequest) (*github.FullRepo, error)
	UpdateRepo(owner, name string, repo github.RepoUpdateRequest) (*github.FullRepo, error)
	GetRepoPullRequestCreationCap(org, repo string) (*github.PullRequestCreationCap, error)
	UpdateRepoPullRequestCreationCap(org, repo string, req github.PullRequestCreationCapRequest) error
}

// configureRepoPullRequestCreationCap reconciles the repo's cap and returns
// whether it changed. A nil want is unmanaged and makes no API calls. A repo
// created in this run is not read first, because in dry-run it does not exist.
func configureRepoPullRequestCreationCap(client repoClient, orgName, repoName string, want *org.PullRequestCreationCap, created bool) (bool, error) {
	if want == nil {
		return false, nil
	}
	var current *github.PullRequestCreationCap
	if !created {
		var err error
		if current, err = client.GetRepoPullRequestCreationCap(orgName, repoName); err != nil {
			return false, fmt.Errorf("failed to get %s/%s pull request creation cap: %w", orgName, repoName, err)
		}
	}
	req := newPullRequestCreationCapRequest(current, *want)
	if req == nil {
		return false, nil
	}
	if err := client.UpdateRepoPullRequestCreationCap(orgName, repoName, *req); err != nil {
		return false, fmt.Errorf("failed to update %s/%s pull request creation cap: %w", orgName, repoName, err)
	}
	return true, nil
}

func newRepoCreateRequest(name string, definition org.Repo) github.RepoCreateRequest {
	repoCreate := github.RepoCreateRequest{
		RepoRequest: github.RepoRequest{
			Name:                     &name,
			Description:              definition.Description,
			Homepage:                 definition.HomePage,
			Visibility:               definition.Visibility,
			HasIssues:                definition.HasIssues,
			HasProjects:              definition.HasProjects,
			HasWiki:                  definition.HasWiki,
			AllowSquashMerge:         definition.AllowSquashMerge,
			AllowMergeCommit:         definition.AllowMergeCommit,
			AllowRebaseMerge:         definition.AllowRebaseMerge,
			SquashMergeCommitTitle:   definition.SquashMergeCommitTitle,
			SquashMergeCommitMessage: definition.SquashMergeCommitMessage,
			DeleteBranchOnMerge:      definition.DeleteBranchOnMerge,
		},
	}

	if definition.OnCreate != nil {
		repoCreate.AutoInit = definition.OnCreate.AutoInit
		repoCreate.GitignoreTemplate = definition.OnCreate.GitignoreTemplate
		repoCreate.LicenseTemplate = definition.OnCreate.LicenseTemplate
	}

	return repoCreate
}

func validateRepos(repos map[string]org.Repo) error {
	seen := map[string]string{}
	var dups []string

	for wantName, repo := range repos {
		if err := repo.PullRequestCreationCap.Validate(); err != nil {
			return fmt.Errorf("invalid config for repo %s: %w", wantName, err)
		}
		toCheck := append([]string{wantName}, repo.Previously...)
		for _, name := range toCheck {
			normName := strings.ToLower(name)
			if seenName, have := seen[normName]; have {
				dups = append(dups, fmt.Sprintf("%s/%s", seenName, name))
			}
		}
		for _, name := range toCheck {
			normName := strings.ToLower(name)
			seen[normName] = name
		}

	}

	if len(dups) > 0 {
		return fmt.Errorf("found duplicate repo names (GitHub repo names are case-insensitive): %s", strings.Join(dups, ", "))
	}

	return nil
}

// setIfChanged returns want when it is set and differs from current, else nil.
func setIfChanged[T comparable](current T, want *T) *T {
	if want != nil && *want != current {
		return want
	}
	return nil
}

// newRepoUpdateRequest creates a minimal github.RepoUpdateRequest instance
// needed to update the current repo into the target state.
func newRepoUpdateRequest(current github.FullRepo, name string, repo org.Repo) github.RepoUpdateRequest {
	repoUpdate := github.RepoUpdateRequest{
		RepoRequest: github.RepoRequest{
			Name:                     setIfChanged(current.Name, &name),
			Description:              setIfChanged(current.Description, repo.Description),
			Homepage:                 setIfChanged(current.Homepage, repo.HomePage),
			Visibility:               setIfChanged(current.Visibility, repo.Visibility),
			HasIssues:                setIfChanged(current.HasIssues, repo.HasIssues),
			HasProjects:              setIfChanged(current.HasProjects, repo.HasProjects),
			HasWiki:                  setIfChanged(current.HasWiki, repo.HasWiki),
			AllowSquashMerge:         setIfChanged(current.AllowSquashMerge, repo.AllowSquashMerge),
			AllowMergeCommit:         setIfChanged(current.AllowMergeCommit, repo.AllowMergeCommit),
			AllowRebaseMerge:         setIfChanged(current.AllowRebaseMerge, repo.AllowRebaseMerge),
			SquashMergeCommitTitle:   setIfChanged(current.SquashMergeCommitTitle, repo.SquashMergeCommitTitle),
			SquashMergeCommitMessage: setIfChanged(current.SquashMergeCommitMessage, repo.SquashMergeCommitMessage),
			DeleteBranchOnMerge:      setIfChanged(current.DeleteBranchOnMerge, repo.DeleteBranchOnMerge),
		},
		DefaultBranch: setIfChanged(current.DefaultBranch, repo.DefaultBranch),
		Archived:      setIfChanged(current.Archived, repo.Archived),
	}

	return repoUpdate

}

// changedRepoFields returns the json names of the fields set (non-nil pointers)
// in a repo update delta, for the change report. The names are read from the
// struct's json tags by reflection, so the report cannot drift from the
// RepoUpdateRequest definition: every non-nil pointer field is reported. It
// intentionally reports field names, not values.
//
// This is only reached when RepoUpdateRequest.Defined() is true, which gates
// whether the update is applied at all. Defined() checks a hand-maintained
// subset of fields and does not look at SquashMergeCommitTitle or
// SquashMergeCommitMessage, so a delta whose only changes are those two fields is
// neither applied nor reported. That is a pre-existing gate limitation, not
// specific to the report.
func changedRepoFields(delta github.RepoUpdateRequest) []string {
	return setPointerJSONFields(reflect.ValueOf(delta))
}

// setPointerJSONFields returns the json name of every non-nil pointer field in
// the struct value v, recursing into embedded (anonymous) structs. Fields with
// no json name, or tagged json:"-", are skipped.
func setPointerJSONFields(v reflect.Value) []string {
	var fields []string
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		value := v.Field(i)
		if field.Anonymous && value.Kind() == reflect.Struct {
			fields = append(fields, setPointerJSONFields(value)...)
			continue
		}
		if value.Kind() != reflect.Pointer || value.IsNil() {
			continue
		}
		if name := jsonFieldName(field); name != "" {
			fields = append(fields, name)
		}
	}
	return fields
}

// jsonFieldName returns the field's json name (the part before any comma), or ""
// when the field has no json tag or is explicitly excluded with json:"-".
func jsonFieldName(field reflect.StructField) string {
	name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
	if name == "-" {
		return ""
	}
	return name
}

func sanitizeRepoDelta(opt options, delta *github.RepoUpdateRequest) []error {
	var errs []error
	if delta.Archived != nil && !*delta.Archived {
		delta.Archived = nil
		errs = append(errs, fmt.Errorf("asked to unarchive an archived repo, unsupported by GH API"))
	}
	if delta.Archived != nil && *delta.Archived && !opt.allowRepoArchival {
		delta.Archived = nil
		errs = append(errs, fmt.Errorf("asked to archive a repo but this is not allowed by default (see --allow-repo-archival)"))
	}
	if delta.Visibility != nil && *delta.Visibility == github.RepoVisibilityPublic && !opt.allowRepoPublish {
		delta.Visibility = nil
		errs = append(errs, fmt.Errorf("asked to change repo visibility to public but this is not allowed by default (see --allow-repo-publish)"))
	}

	return errs
}

func configureRepos(opt options, client repoClient, orgName string, orgConfig org.Config, report *changeReport) error {
	if err := validateRepos(orgConfig.Repos); err != nil {
		return err
	}

	repoList, err := client.GetRepos(orgName, false)
	if err != nil {
		return fmt.Errorf("failed to get repos: %w", err)
	}
	logrus.Debugf("Found %d repositories", len(repoList))
	byName := make(map[string]github.Repo, len(repoList))
	for _, repo := range repoList {
		byName[strings.ToLower(repo.Name)] = repo
	}

	var allErrors []error

	for wantName, wantRepo := range orgConfig.Repos {
		repoLogger := logrus.WithField("repo", wantName)
		pastErrors := len(allErrors)
		var existing *github.FullRepo = nil
		for _, possibleName := range append([]string{wantName}, wantRepo.Previously...) {
			if repo, exists := byName[strings.ToLower(possibleName)]; exists {
				switch {
				case existing == nil:
					if full, err := client.GetRepo(orgName, repo.Name); err != nil {
						repoLogger.WithError(err).Error("failed to get repository data")
						allErrors = append(allErrors, err)
					} else {
						existing = &full
					}
				case existing.Name != repo.Name:
					err := fmt.Errorf("different repos already exist for current and previous names: %s and %s", existing.Name, repo.Name)
					allErrors = append(allErrors, err)
				}
			}
		}

		if len(allErrors) > pastErrors {
			continue
		}

		isNew := existing == nil
		if existing == nil {
			if wantRepo.Archived != nil && *wantRepo.Archived {
				repoLogger.Error("repo does not exist but is configured as archived: not creating")
				allErrors = append(allErrors, fmt.Errorf("nonexistent repo configured as archived: %s", wantName))
				continue
			}
			repoLogger.Info("repo does not exist, creating")
			created, err := client.CreateRepo(orgName, false, newRepoCreateRequest(wantName, wantRepo))
			if err != nil {
				repoLogger.WithError(err).Error("failed to create repository")
				allErrors = append(allErrors, err)
			} else {
				report.record(change{Kind: kindRepo, Org: orgName, Target: wantName, Action: actionAdd})
				existing = created
			}
		}

		if existing != nil {
			if existing.Archived {
				if wantRepo.Archived != nil && *wantRepo.Archived {
					repoLogger.Infof("repo %q is archived, skipping changes", wantName)
					continue
				}
			}
			repoLogger.Info("repo exists, considering an update")
			var changed []string
			// Reconcile the cap before UpdateRepo, which may rename or archive the repo.
			if existing.Archived {
				if wantRepo.PullRequestCreationCap != nil {
					repoLogger.Warn("repo is archived, skipping pull request creation cap")
				}
			} else if capChanged, err := configureRepoPullRequestCreationCap(client, orgName, existing.Name, wantRepo.PullRequestCreationCap, isNew); err != nil {
				repoLogger.WithError(err).Error("failed to configure pull request creation cap")
				allErrors = append(allErrors, err)
			} else if capChanged {
				changed = append(changed, pullRequestCreationCapField)
			}
			delta := newRepoUpdateRequest(*existing, wantName, wantRepo)
			if deltaErrors := sanitizeRepoDelta(opt, &delta); len(deltaErrors) > 0 {
				for _, err := range deltaErrors {
					repoLogger.WithError(err).Error("requested repo change is not allowed, removing from delta")
				}
				allErrors = append(allErrors, deltaErrors...)
			}
			if delta.Defined() {
				repoLogger.Info("repo exists and differs from desired state, updating")
				if _, err := client.UpdateRepo(orgName, existing.Name, delta); err != nil {
					repoLogger.WithError(err).Error("failed to update repository")
					allErrors = append(allErrors, err)
				} else {
					changed = append(changed, changedRepoFields(delta)...)
				}
			}
			if len(changed) > 0 {
				report.record(change{Kind: kindRepo, Org: orgName, Target: wantName, Action: actionUpdate, ChangedFields: changed})
			}
		}
	}

	return utilerrors.NewAggregate(allErrors)
}

type collaboratorClient interface {
	ListCollaborators(org, repo string) ([]github.User, error)
	ListDirectCollaboratorsWithPermissions(org, repo string) (map[string]github.RepoPermissionLevel, error)
	AddCollaborator(org, repo, user string, permission github.RepoPermissionLevel) error
	UpdateCollaborator(org, repo, user string, permission github.RepoPermissionLevel) error
	UpdateCollaboratorRepoInvitation(org, repo string, invitationID int, permission github.RepoPermissionLevel) error
	DeleteCollaboratorRepoInvitation(org, repo string, invitationID int) error
	RemoveCollaborator(org, repo, user string) error
	UpdateCollaboratorPermission(org, repo, user string, permission github.RepoPermissionLevel) error
	ListRepoInvitations(org, repo string) ([]github.CollaboratorRepoInvitation, error)
}

// plannedChange pairs a permission to apply with the report entry to record if the
// apply succeeds. Keeping both in one map value (rather than two parallel maps)
// means a reconcile action and its report entry cannot drift apart. github.None
// as perm means "remove". Used by configureCollaborators and configureTeamRepos.
type plannedChange struct {
	perm   github.RepoPermissionLevel
	change change
}

// configureCollaborators updates the list of repository collaborators when necessary
// This function gets only direct collaborators (explicitly added) and manages them
// according to the configuration. Org members with inherited access are not affected.
func configureCollaborators(client collaboratorClient, orgName, repoName string, repo org.Repo, report *changeReport) error {
	want := repo.Collaborators
	if want == nil {
		want = map[string]github.RepoPermissionLevel{}
	}

	// Get current direct collaborators (only explicitly added ones) with their permissions
	currentCollaboratorsRaw, err := client.ListDirectCollaboratorsWithPermissions(orgName, repoName)
	if err != nil {
		return fmt.Errorf("failed to list direct collaborators for %s/%s: %w", orgName, repoName, err)
	}
	logrus.Debugf("Found %d direct collaborators", len(currentCollaboratorsRaw))

	// Get pending repository invitations with their permission levels and IDs
	pendingInvitations, pendingInvitationIDs, err := repoInvitationsData(client, orgName, repoName)
	if err != nil {
		logrus.WithError(err).Warnf("Failed to list repository invitations for %s/%s, may send duplicate invitations", orgName, repoName)
		pendingInvitations = map[string]github.RepoPermissionLevel{} // Continue with empty map
		pendingInvitationIDs = map[string]int{}                      // Continue with empty map
	}

	// Create combined map of current direct collaborators + pending invitations
	// This treats pending invitations as current collaborators for removal purposes
	combinedCollaboratorsRaw := make(map[string]github.RepoPermissionLevel)
	maps.Copy(combinedCollaboratorsRaw, currentCollaboratorsRaw)
	for user, permission := range pendingInvitations {
		// Add pending invitations to our combined view (normalized usernames)
		if _, exists := combinedCollaboratorsRaw[user]; !exists {
			combinedCollaboratorsRaw[user] = permission
		}
	}

	currentCollaborators := newCollaboratorMap(currentCollaboratorsRaw)
	combinedCollaborators := newCollaboratorMap(combinedCollaboratorsRaw)

	// Determine what actions to take. Each entry pairs the permission to apply with
	// the change to record if that apply succeeds, so the two cannot drift apart
	// (see the change type's recording rule).
	actions := map[string]plannedChange{}

	// Process wanted collaborators using normalized approach
	wantedCollaborators := newCollaboratorMap(want)

	// Add or update permissions for users in our config
	for normalizedUser, collaboratorInfo := range wantedCollaborators.collaborators {
		wantPermission := collaboratorInfo.permission
		wantUser := wantedCollaborators.originalName(normalizedUser)

		// A permission of "none" means "no direct access": reconcile it as a
		// removal of any existing direct access or pending invitation, recorded as
		// a remove. When there is nothing to remove there is no change to make or
		// record (otherwise a converged config would re-record an add every run).
		if wantPermission == github.None {
			if currentInfo, exists := currentCollaborators.collaborators[normalizedUser]; exists {
				actions[wantUser] = plannedChange{perm: github.None, change: change{Kind: kindCollaborator, Org: orgName, Scope: repoName, Target: normalizedUser, Action: actionRemove, Before: string(currentInfo.permission)}}
				logrus.Infof("Will remove direct collaborator %s from %s/%s (configured as none)", wantUser, orgName, repoName)
			} else if pendingPermission, hasPendingInvitation := pendingInvitations[normalizedUser]; hasPendingInvitation {
				actions[wantUser] = plannedChange{perm: github.None, change: change{Kind: kindCollaborator, Org: orgName, Scope: repoName, Target: normalizedUser, Action: actionRemove, Before: string(pendingPermission)}}
				logrus.Infof("Will remove pending invitation for %s on %s/%s (configured as none)", wantUser, orgName, repoName)
			}
			continue
		}
		// An empty or otherwise unrecognized permission is not a valid target
		// state (an empty value can slip past RepoPermissionLevel validation as a
		// null YAML value). Skip it rather than issue a no-op call or record a
		// phantom change.
		switch wantPermission {
		case github.Read, github.Triage, github.Write, github.Maintain, github.Admin:
			// valid target permission; handled below
		default:
			logrus.Warnf("Ignoring collaborator %s on %s/%s: unrecognized permission %q", wantUser, orgName, repoName, wantPermission)
			continue
		}

		if currentInfo, exists := currentCollaborators.collaborators[normalizedUser]; exists && currentInfo.permission == wantPermission {
			// Permission is already correct
			continue
		}

		// Check if this user already has a pending invitation with the same permission
		if pendingPermission, hasPendingInvitation := pendingInvitations[normalizedUser]; hasPendingInvitation && pendingPermission == wantPermission {
			logrus.Infof("Waiting for %s to accept invitation to %s/%s with %s permission", wantUser, orgName, repoName, wantPermission)
			continue
		}

		// Determine the appropriate action and log message
		if currentInfo, exists := currentCollaborators.collaborators[normalizedUser]; exists {
			actions[wantUser] = plannedChange{perm: wantPermission, change: change{Kind: kindCollaborator, Org: orgName, Scope: repoName, Target: normalizedUser, Action: actionUpdate, Before: string(currentInfo.permission), After: string(wantPermission)}}
			logrus.Infof("Will update collaborator %s with %s permission", wantUser, wantPermission)
		} else if pendingPermission, hasPendingInvitation := pendingInvitations[normalizedUser]; hasPendingInvitation {
			actions[wantUser] = plannedChange{perm: wantPermission, change: change{Kind: kindCollaborator, Org: orgName, Scope: repoName, Target: normalizedUser, Action: actionUpdate, Before: string(pendingPermission), After: string(wantPermission)}}
			logrus.Infof("Will update pending invitation for %s from %s to %s permission", wantUser, pendingPermission, wantPermission)
		} else {
			actions[wantUser] = plannedChange{perm: wantPermission, change: change{Kind: kindCollaborator, Org: orgName, Scope: repoName, Target: normalizedUser, Action: actionAdd, After: string(wantPermission)}}
			logrus.Infof("Will add collaborator %s with %s permission", wantUser, wantPermission)
		}
	}

	// Remove direct collaborators not in our config (including those with pending invitations)
	// Since we only get direct collaborators, we can safely remove anyone not in config
	for normalizedCurrentUser := range combinedCollaborators.collaborators {
		// Check if this user (normalized) is in our wanted config
		if _, exists := wantedCollaborators.collaborators[normalizedCurrentUser]; !exists {
			originalName := combinedCollaborators.originalName(normalizedCurrentUser)
			actions[originalName] = plannedChange{perm: github.None, change: change{Kind: kindCollaborator, Org: orgName, Scope: repoName, Target: normalizedCurrentUser, Action: actionRemove, Before: string(combinedCollaborators.collaborators[normalizedCurrentUser].permission)}}

			// Check if this is a pending invitation
			if _, isPending := pendingInvitations[normalizedCurrentUser]; isPending {
				logrus.Infof("Will remove pending collaborator invitation for %s (not in config)", originalName)
			} else {
				logrus.Infof("Will remove direct collaborator %s (not in config)", originalName)
			}
		}
	}

	// Execute the actions
	var updateErrors []error
	for user, pa := range actions {
		permission := pa.perm
		var err error
		switch permission {
		case github.None:
			// Determine the appropriate removal method based on whether this is a pending invitation
			normalizedUser := github.NormLogin(user)
			if invitationID, hasPendingInvitation := pendingInvitationIDs[normalizedUser]; hasPendingInvitation {
				// Use DeleteRepoInvitation (DELETE) for pending invitations with invitation ID
				err = client.DeleteCollaboratorRepoInvitation(orgName, repoName, invitationID)
				if err != nil {
					logrus.WithError(err).Warnf("Failed to delete pending invitation for %s", user)
				} else {
					logrus.Infof("Deleted pending invitation for %s from %s/%s", user, orgName, repoName)
				}
			} else {
				// Use RemoveCollaborator (DELETE) for actual collaborators
				err = client.RemoveCollaborator(orgName, repoName, user)
				if err != nil {
					logrus.WithError(err).Warnf("Failed to remove collaborator %s", user)
				} else {
					logrus.Infof("Removed collaborator %s from %s/%s", user, orgName, repoName)
				}
			}
		case github.Admin, github.Maintain, github.Triage, github.Write, github.Read:
			// Determine the appropriate API call based on whether this is updating a pending invitation
			normalizedUser := github.NormLogin(user)
			if invitationID, hasPendingInvitation := pendingInvitationIDs[normalizedUser]; hasPendingInvitation {
				// Use UpdateRepoInvitation (PATCH) for pending invitations with invitation ID
				err = client.UpdateCollaboratorRepoInvitation(orgName, repoName, invitationID, permission)
				if err != nil {
					logrus.WithError(err).Warnf("Failed to update pending invitation for %s to %s permission", user, permission)
				} else {
					logrus.Infof("Updated pending invitation for %s to %s permission on %s/%s", user, permission, orgName, repoName)
				}
			} else {
				// Use AddCollaborator (PUT) for new invitations or existing collaborators
				err = client.AddCollaborator(orgName, repoName, user, permission)
				if err != nil {
					logrus.WithError(err).Warnf("Failed to set %s permission for collaborator %s", permission, user)
				} else {
					logrus.Infof("Set %s as %s collaborator on %s/%s", user, permission, orgName, repoName)
				}
			}
		}

		if err != nil {
			updateErrors = append(updateErrors, fmt.Errorf("failed to update %s/%s collaborator %s to %s: %w", orgName, repoName, user, permission, err))
		} else {
			report.record(pa.change)
		}
	}

	return utilerrors.NewAggregate(updateErrors)
}

func configureTeamAndMembers(opt options, client github.Client, githubTeams map[string]github.Team, name, orgName string, team org.Team, parent *int, report *changeReport) error {
	gt, ok := githubTeams[name]
	if !ok { // configureTeams is buggy if this is the case
		return fmt.Errorf("%s not found in id list", name)
	}

	// Configure team metadata. If the team was patched (e.g. renamed), write the
	// returned team back into githubTeams so later steps (team repos, role
	// reconciliation) resolve against its current slug instead of the stale one
	// captured before the edit. See configureTeam for the dry-run caveat on the
	// returned payload.
	updated, err := configureTeam(client, orgName, name, team, gt, parent, report)
	if err != nil {
		return fmt.Errorf("failed to update %s metadata: %w", name, err)
	}
	if updated != nil {
		gt = *updated
		githubTeams[name] = gt
	}

	// Configure team members
	if !opt.fixTeamMembers {
		logrus.Infof("Skipping %s member configuration", name)
	} else if err = configureTeamMembers(client, orgName, name, gt, team, opt.ignoreInvitees, report); err != nil {
		if opt.confirm {
			return fmt.Errorf("failed to update %s members: %w", name, err)
		}
		// Dry-run: downgrade to a warning and continue so one unreadable team does
		// not fail the whole plan. This team's members and child teams are dropped
		// from the report, so flag it as incomplete (the run still exits 0).
		report.markIncomplete()
		logrus.WithError(err).Warnf("failed to update %s members: %s", name, err)
		return nil
	}

	for childName, childTeam := range team.Children {
		err = configureTeamAndMembers(opt, client, githubTeams, childName, orgName, childTeam, &gt.ID, report)
		if err != nil {
			return fmt.Errorf("failed to update %s child teams: %w", name, err)
		}
	}

	return nil
}

type editTeamClient interface {
	EditTeam(org string, team github.Team) (*github.Team, error)
}

// configureTeam patches the team name/description/privacy when values differ.
// When a patch is applied it returns the EditTeam result: the updated team from
// GitHub (whose Slug reflects any rename), or in dry-run mode the request payload
// (pre-rename slug, and Description may be empty). It returns nil when no change
// was needed. Callers should write the returned team back into their team map so
// later steps (e.g. role reconciliation) resolve against the current slug rather
// than a stale one; the dry-run payload is harmless here because nothing was
// actually renamed and only ID/Slug are read later.
func configureTeam(client editTeamClient, orgName, teamName string, team org.Team, gt github.Team, parent *int, report *changeReport) (*github.Team, error) {
	// Do we need to reconfigure any team settings? Track the names of the fields
	// that differ so the change report can describe the update.
	var changed []string
	if gt.Name != teamName {
		changed = append(changed, "name")
	}
	gt.Name = teamName
	// github.Team.Description is json:"description,omitempty", so EditTeam cannot
	// send an empty description: an empty target leaves the existing value in place.
	// Only treat (and report) description as changed when the target is non-empty,
	// so the report does not claim a change the PATCH cannot make.
	if team.Description != nil && *team.Description != "" && gt.Description != *team.Description {
		changed = append(changed, "description")
		gt.Description = *team.Description
	} else {
		gt.Description = ""
	}
	// doesn't have parent in github, but has parent in config
	if gt.Parent == nil && parent != nil {
		changed = append(changed, "parent")
		gt.ParentTeamID = parent
	}
	if gt.Parent != nil { // has parent in github ...
		if parent == nil { // ... but doesn't need one
			changed = append(changed, "parent")
			gt.Parent = nil
			gt.ParentTeamID = parent
		} else if gt.Parent.ID != *parent { // but it's different than the config
			changed = append(changed, "parent")
			gt.Parent = nil
			gt.ParentTeamID = parent
		}
	}

	if team.Privacy != nil && gt.Privacy != string(*team.Privacy) {
		changed = append(changed, "privacy")
		gt.Privacy = string(*team.Privacy)

	} else if team.Privacy == nil && (parent != nil || len(team.Children) > 0) && gt.Privacy != "closed" {
		changed = append(changed, "privacy")
		gt.Privacy = github.PrivacyClosed // nested teams must be closed
	}

	if len(changed) > 0 { // yes we need to patch
		updated, err := client.EditTeam(orgName, gt)
		if err != nil {
			return nil, fmt.Errorf("failed to edit %s team %s(%s): %w", orgName, gt.Slug, gt.Name, err)
		}
		report.record(change{Kind: kindTeam, Org: orgName, Target: teamName, Action: actionUpdate, ChangedFields: changed})
		return updated, nil
	}
	return nil, nil
}

const rulesetPrefix = "peribolos/"

type rulesetClient interface {
	ListRepoRulesets(org, repo string) ([]github.Ruleset, error)
	GetRepoRuleset(org, repo string, rulesetID int) (*github.Ruleset, error)
	CreateRepoRuleset(org, repo string, ruleset github.RulesetRequest) (*github.Ruleset, error)
	UpdateRepoRuleset(org, repo string, rulesetID int, ruleset github.RulesetRequest) (*github.Ruleset, error)
	DeleteRepoRuleset(org, repo string, rulesetID int) error
	ListCollaborators(org, repo string) ([]github.User, error)
	ListAppInstallationsForOrg(org string) ([]github.AppInstallation, error)
	GetUser(login string) (*github.User, error)
}

func configureRepoRulesets(client rulesetClient, orgName, repoName string, want []org.RepoRuleset, allTeams []github.Team) error {
	teamsBySlug := map[string]github.Team{}
	for _, t := range allTeams {
		teamsBySlug[t.Slug] = t
	}

	usersByLogin, appsBySlug := resolveActorLookups(client, orgName, want)

	current, err := client.ListRepoRulesets(orgName, repoName)
	if err != nil {
		return fmt.Errorf("listing rulesets: %w", err)
	}

	managed := map[string]github.Ruleset{}
	for _, rs := range current {
		if strings.HasPrefix(rs.Name, rulesetPrefix) {
			managed[rs.Name] = rs
		}
	}

	wantMap := map[string]org.RepoRuleset{}
	for _, rs := range want {
		wantMap[rs.Name] = rs
	}

	var errs []error

	for name, w := range wantMap {
		req := toRulesetRequest(w, teamsBySlug, usersByLogin, appsBySlug)
		if existing, ok := managed[name]; ok {
			full, err := client.GetRepoRuleset(orgName, repoName, existing.ID)
			if err != nil {
				errs = append(errs, fmt.Errorf("get ruleset %s: %w", name, err))
				continue
			}
			if !rulesetNeedsUpdate(*full, req) {
				logrus.WithField("ruleset", name).Info("Ruleset already up-to-date, skipping")
				continue
			}
			logrus.WithField("ruleset", name).Info("Updating ruleset")
			if _, err := client.UpdateRepoRuleset(orgName, repoName, existing.ID, req); err != nil {
				errs = append(errs, fmt.Errorf("update ruleset %s: %w", name, err))
			}
		} else {
			logrus.WithField("ruleset", name).Info("Creating ruleset")
			if _, err := client.CreateRepoRuleset(orgName, repoName, req); err != nil {
				errs = append(errs, fmt.Errorf("create ruleset %s: %w", name, err))
			}
		}
	}

	for name, existing := range managed {
		if _, ok := wantMap[name]; !ok {
			logrus.WithField("ruleset", name).Info("Deleting ruleset")
			if err := client.DeleteRepoRuleset(orgName, repoName, existing.ID); err != nil {
				errs = append(errs, fmt.Errorf("delete ruleset %s: %w", name, err))
			}
		}
	}

	return utilerrors.NewAggregate(errs)
}

func toRulesetRequest(rs org.RepoRuleset, teamsBySlug map[string]github.Team, usersByLogin map[string]int, appsBySlug map[string]int) github.RulesetRequest {
	// Non-nil so it marshals as [] (not null) when there are no bypass actors,
	// which is required to clear an existing bypass list on update.
	bypassActors := []github.RulesetBypassActor{}
	for _, ba := range rs.BypassActors {
		actor := github.RulesetBypassActor{
			ActorID:    ba.ActorID,
			ActorType:  ba.ActorType,
			BypassMode: ba.BypassMode,
		}
		if ba.TeamSlug != "" && ba.ActorType == "Team" {
			if team, ok := teamsBySlug[ba.TeamSlug]; ok {
				id := team.ID
				actor.ActorID = &id
			} else {
				logrus.WithField("team_slug", ba.TeamSlug).Warn("Team slug not found, skipping bypass actor")
				continue
			}
		}
		if ba.UserLogin != "" && ba.ActorType == "User" {
			if userID, ok := usersByLogin[ba.UserLogin]; ok {
				actor.ActorID = &userID
			} else {
				logrus.WithField("user_login", ba.UserLogin).Warn("User login not resolved, skipping bypass actor")
				continue
			}
		}
		if ba.AppSlug != "" && ba.ActorType == "Integration" {
			if appID, ok := appsBySlug[ba.AppSlug]; ok {
				actor.ActorID = &appID
			} else {
				logrus.WithField("app_slug", ba.AppSlug).Warn("App slug not resolved, skipping bypass actor")
				continue
			}
		}
		bypassActors = append(bypassActors, actor)
	}

	target := rs.Target
	if target == "" {
		target = "branch"
	}

	rules := resolveRuleActorSlugs(rs.Rules, teamsBySlug, usersByLogin)

	return github.RulesetRequest{
		Name:         rs.Name,
		Target:       target,
		Enforcement:  rs.Enforcement,
		BypassActors: bypassActors,
		Conditions:   rs.Conditions,
		Rules:        rules,
	}
}

func resolveRuleActorSlugs(rules []github.RulesetRule, teamsBySlug map[string]github.Team, usersByLogin map[string]int) []github.RulesetRule {
	resolved := make([]github.RulesetRule, len(rules))
	for i, rule := range rules {
		resolved[i] = rule
		if rule.Type != "pull_request" || len(rule.Parameters) == 0 {
			continue
		}

		var params map[string]interface{}
		if err := json.Unmarshal(rule.Parameters, &params); err != nil {
			continue
		}

		dr, ok := params["dismissal_restriction"]
		if !ok {
			continue
		}
		drMap, ok := dr.(map[string]interface{})
		if !ok {
			continue
		}
		actors, ok := drMap["allowed_actors"]
		if !ok {
			continue
		}
		actorList, ok := actors.([]interface{})
		if !ok {
			continue
		}

		resolvedActors := make([]map[string]interface{}, 0, len(actorList))
		for _, a := range actorList {
			actor, ok := a.(map[string]interface{})
			if !ok {
				continue
			}
			actorType, _ := actor["type"].(string)

			if slug, _ := actor["team_slug"].(string); slug != "" && actorType == "Team" {
				if team, found := teamsBySlug[slug]; found {
					resolvedActors = append(resolvedActors, map[string]interface{}{
						"id":   team.ID,
						"type": "Team",
					})
				} else {
					logrus.WithField("team_slug", slug).Warn("Team slug not found in dismissal restriction, skipping")
				}
			} else if login, _ := actor["user_login"].(string); login != "" && actorType == "User" {
				if userID, found := usersByLogin[login]; found {
					resolvedActors = append(resolvedActors, map[string]interface{}{
						"id":   userID,
						"type": "User",
					})
				} else {
					logrus.WithField("user_login", login).Warn("User login not resolved in dismissal restriction, skipping")
				}
			} else {
				delete(actor, "team_slug")
				delete(actor, "user_login")
				resolvedActors = append(resolvedActors, actor)
			}
		}

		drMap["allowed_actors"] = resolvedActors
		params["dismissal_restriction"] = drMap
		data, err := json.Marshal(params)
		if err != nil {
			continue
		}
		resolved[i].Parameters = data
	}
	return resolved
}

func resolveActorLookups(client rulesetClient, orgName string, rulesets []org.RepoRuleset) (usersByLogin map[string]int, appsBySlug map[string]int) {
	usersByLogin = map[string]int{}
	appsBySlug = map[string]int{}

	neededUsers := sets.New[string]()
	needsApps := false
	for _, rs := range rulesets {
		for _, ba := range rs.BypassActors {
			if ba.UserLogin != "" {
				neededUsers.Insert(ba.UserLogin)
			}
			if ba.AppSlug != "" {
				needsApps = true
			}
		}
	}

	if needsApps {
		installations, err := client.ListAppInstallationsForOrg(orgName)
		if err != nil {
			logrus.WithError(err).Warn("Failed to list app installations, app slug resolution will fail")
		} else {
			for _, inst := range installations {
				if inst.AppSlug != "" {
					appsBySlug[inst.AppSlug] = int(inst.ID)
				}
			}
		}
	}

	for _, login := range sets.List(neededUsers) {
		user, err := client.GetUser(login)
		if err != nil {
			logrus.WithError(err).WithField("user_login", login).Warn("Failed to resolve user login to ID, bypass actor will be skipped")
			continue
		}
		usersByLogin[login] = user.ID
	}

	return usersByLogin, appsBySlug
}

func rulesetNeedsUpdate(have github.Ruleset, want github.RulesetRequest) bool {
	if have.Name != want.Name || have.Enforcement != want.Enforcement {
		return true
	}
	if have.Target != want.Target {
		return true
	}

	if len(have.BypassActors) != len(want.BypassActors) {
		return true
	}
	haveActors := map[string]bool{}
	for _, a := range have.BypassActors {
		key := fmt.Sprintf("%s:%d:%s", a.ActorType, ptrIntVal(a.ActorID), a.BypassMode)
		haveActors[key] = true
	}
	for _, a := range want.BypassActors {
		key := fmt.Sprintf("%s:%d:%s", a.ActorType, ptrIntVal(a.ActorID), a.BypassMode)
		if !haveActors[key] {
			return true
		}
	}

	if !equalRulesetConditions(have.Conditions, want.Conditions) {
		return true
	}

	if len(have.Rules) != len(want.Rules) {
		return true
	}
	haveRules := map[string]json.RawMessage{}
	for _, r := range have.Rules {
		haveRules[r.Type] = r.Parameters
	}
	for _, r := range want.Rules {
		haveParams, ok := haveRules[r.Type]
		if !ok {
			return true
		}
		if !ruleParamsMatch(haveParams, r.Parameters) {
			return true
		}
	}

	return false
}

func ruleParamsMatch(have, want json.RawMessage) bool {
	if len(want) == 0 && len(have) == 0 {
		return true
	}
	if len(want) == 0 || len(have) == 0 {
		return len(want) == 0 && len(have) == 0
	}

	var haveMap, wantMap map[string]interface{}
	if err := json.Unmarshal(have, &haveMap); err != nil {
		return string(have) == string(want)
	}
	if err := json.Unmarshal(want, &wantMap); err != nil {
		return string(have) == string(want)
	}

	for key, wantVal := range wantMap {
		haveVal, ok := haveMap[key]
		if !ok {
			return false
		}
		wantJSON, _ := json.Marshal(wantVal)
		haveJSON, _ := json.Marshal(haveVal)
		if string(wantJSON) != string(haveJSON) {
			return false
		}
	}
	return true
}

func normalizeJSON(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var v interface{}
	if err := json.Unmarshal(raw, &v); err != nil {
		return string(raw)
	}
	normalized, err := json.Marshal(v)
	if err != nil {
		return string(raw)
	}
	return string(normalized)
}

func ptrIntVal(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

func equalRulesetConditions(have *github.RulesetConditions, want *github.RulesetConditions) bool {
	if have == nil && want == nil {
		return true
	}
	if have == nil || want == nil {
		return false
	}
	if have.RefName == nil && want.RefName == nil {
		return true
	}
	if have.RefName == nil || want.RefName == nil {
		return false
	}
	return equalSortedStrings(have.RefName.Include, want.RefName.Include) &&
		equalSortedStrings(have.RefName.Exclude, want.RefName.Exclude)
}

func equalSortedStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	sa := sets.New[string](a...)
	sb := sets.New[string](b...)
	return sa.Equal(sb)
}

// marshalRuleParams marshals rule parameters to json.RawMessage for API requests.
func marshalRuleParams(params interface{}) json.RawMessage {
	if params == nil {
		return nil
	}
	data, err := json.Marshal(params)
	if err != nil {
		logrus.WithError(err).Warn("Failed to marshal rule parameters")
		return nil
	}
	return data
}

type teamRepoClient interface {
	ListTeamReposBySlug(org, teamSlug string) ([]github.Repo, error)
	UpdateTeamRepoBySlug(org, teamSlug, repo string, permission github.TeamPermission) error
	RemoveTeamRepoBySlug(org, teamSlug, repo string) error
}

// configureTeamRepos updates the list of repos that the team has permissions for when necessary
func configureTeamRepos(client teamRepoClient, githubTeams map[string]github.Team, name, orgName string, team org.Team, report *changeReport) error {
	gt, ok := githubTeams[name]
	if !ok { // configureTeams is buggy if this is the case
		return fmt.Errorf("%s not found in id list", name)
	}

	want := team.Repos
	have := map[string]github.RepoPermissionLevel{}
	repos, err := client.ListTeamReposBySlug(orgName, gt.Slug)
	if err != nil {
		return fmt.Errorf("failed to list team %d(%s) repos: %w", gt.ID, name, err)
	}
	for _, repo := range repos {
		have[repo.Name] = github.LevelFromPermissions(repo.Permissions)
	}

	// Each entry pairs the permission to apply with the change to record if that
	// apply succeeds, so the two cannot drift apart (see the change recording rule).
	actions := map[string]plannedChange{}
	for wantRepo, wantPermission := range want {
		// A permission of "none" means "no access": reconcile it as a removal of
		// any existing access, recorded as a remove, and record nothing when there
		// is no access to remove (otherwise a converged config re-records an add
		// every run). An empty or unrecognized permission is not a valid target
		// (an empty value can slip past RepoPermissionLevel validation as a null
		// YAML value); skip it rather than issue a no-op call or record a phantom.
		if wantPermission == github.None {
			if havePermission, haveRepo := have[wantRepo]; haveRepo {
				actions[wantRepo] = plannedChange{perm: github.None, change: change{Kind: kindTeamRepo, Org: orgName, Scope: name, Target: wantRepo, Action: actionRemove, Before: string(havePermission)}}
			}
			continue
		}
		switch wantPermission {
		case github.Read, github.Triage, github.Write, github.Maintain, github.Admin:
			// valid target permission; handled below
		default:
			logrus.Warnf("Ignoring team %s(%s) repo %s: unrecognized permission %q", name, orgName, wantRepo, wantPermission)
			continue
		}
		if havePermission, haveRepo := have[wantRepo]; haveRepo && havePermission == wantPermission {
			// nothing to do
			continue
		}
		// create or update this permission
		if havePermission, haveRepo := have[wantRepo]; haveRepo {
			actions[wantRepo] = plannedChange{perm: wantPermission, change: change{Kind: kindTeamRepo, Org: orgName, Scope: name, Target: wantRepo, Action: actionUpdate, Before: string(havePermission), After: string(wantPermission)}}
		} else {
			actions[wantRepo] = plannedChange{perm: wantPermission, change: change{Kind: kindTeamRepo, Org: orgName, Scope: name, Target: wantRepo, Action: actionAdd, After: string(wantPermission)}}
		}
	}

	for haveRepo, havePermission := range have {
		if _, wantRepo := want[haveRepo]; !wantRepo {
			// should remove these permissions
			actions[haveRepo] = plannedChange{perm: github.None, change: change{Kind: kindTeamRepo, Org: orgName, Scope: name, Target: haveRepo, Action: actionRemove, Before: string(havePermission)}}
		}
	}

	var updateErrors []error
	for repo, pa := range actions {
		permission := pa.perm
		var err error
		switch permission {
		case github.None:
			err = client.RemoveTeamRepoBySlug(orgName, gt.Slug, repo)
		case github.Admin:
			err = client.UpdateTeamRepoBySlug(orgName, gt.Slug, repo, github.RepoAdmin)
		case github.Write:
			err = client.UpdateTeamRepoBySlug(orgName, gt.Slug, repo, github.RepoPush)
		case github.Read:
			err = client.UpdateTeamRepoBySlug(orgName, gt.Slug, repo, github.RepoPull)
		case github.Triage:
			err = client.UpdateTeamRepoBySlug(orgName, gt.Slug, repo, github.RepoTriage)
		case github.Maintain:
			err = client.UpdateTeamRepoBySlug(orgName, gt.Slug, repo, github.RepoMaintain)
		}

		if err != nil {
			updateErrors = append(updateErrors, fmt.Errorf("failed to update team %d(%s) permissions on repo %s to %s: %w", gt.ID, name, repo, permission, err))
		} else {
			report.record(pa.change)
		}
	}

	for childName, childTeam := range team.Children {
		if err := configureTeamRepos(client, githubTeams, childName, orgName, childTeam, report); err != nil {
			updateErrors = append(updateErrors, fmt.Errorf("failed to configure %s child team %s repos: %w", orgName, childName, err))
		}
	}

	return utilerrors.NewAggregate(updateErrors)
}

type orgRolesClient interface {
	ListOrganizationRoles(org string) ([]github.OrganizationRole, error)
	AssignOrganizationRoleToTeam(org, teamSlug string, roleID int) error
	RemoveOrganizationRoleFromTeam(org, teamSlug string, roleID int) error
	AssignOrganizationRoleToUser(org, user string, roleID int) error
	RemoveOrganizationRoleFromUser(org, user string, roleID int) error
	ListTeamsWithRole(org string, roleID int) ([]github.OrganizationRoleAssignment, error)
	ListUsersWithRole(org string, roleID int) ([]github.OrganizationRoleAssignment, error)
}

// configureOrgRoles configures organization roles for teams and users.
// ignoredTeamSlugs holds teams excluded per the ignore flags (secret/enterprise); their
// role assignments are left untouched rather than reconciled against the filtered team set.
// ignoredSecretTeamSlugs is the subset of those that are secret; they are reported by count
// (not by slug) so a secret team's name is never leaked to the logs.
func configureOrgRoles(client orgRolesClient, orgName string, orgConfig org.Config, githubTeams map[string]github.Team, ignoredTeamSlugs sets.Set[string], ignoredSecretTeamSlugs sets.Set[string], invitees sets.Set[string], report *changeReport) error {
	// Get current organization roles from GitHub
	roles, err := client.ListOrganizationRoles(orgName)
	if err != nil {
		return fmt.Errorf("failed to list organization roles: %w", err)
	}

	if len(roles) == 0 && len(orgConfig.Roles) == 0 {
		return nil
	}

	// Build a lookup of GitHub roles by lowercase name
	githubRolesByName := make(map[string]github.OrganizationRole, len(roles))
	for _, role := range roles {
		githubRolesByName[strings.ToLower(role.Name)] = role
	}

	// Validate all configured roles exist in GitHub BEFORE any mutations
	for roleName := range orgConfig.Roles {
		if _, ok := githubRolesByName[strings.ToLower(roleName)]; !ok {
			return fmt.Errorf("role %q does not exist in organization %s - create the role in GitHub before assigning it", roleName, orgName)
		}
	}

	logrus.Debugf("Processing %d configured organization roles (of %d total in org)", len(orgConfig.Roles), len(roles))

	var allErrors []error

	// Only manage roles that are explicitly declared in config. Roles absent
	// from config - including GitHub's built-in predefined roles and any roles
	// managed out-of-band - are left untouched. To empty a role, declare it in
	// config with no teams/users. This is a deliberate difference from
	// configureTeams (which deletes undeclared teams) and configureOrgMembers
	// (which removes undeclared members): role management is opt-in per role,
	// because GitHub ships predefined roles and roles may be managed outside
	// peribolos.
	for roleName, roleConfig := range orgConfig.Roles {
		role := githubRolesByName[strings.ToLower(roleName)]
		if err := configureRoleTeamAssignments(client, orgName, role.Name, role.ID, roleConfig.Teams, githubTeams, ignoredTeamSlugs, ignoredSecretTeamSlugs, report); err != nil {
			allErrors = append(allErrors, fmt.Errorf("failed to configure team assignments for role %s: %w", role.Name, err))
		}
		if err := configureRoleUserAssignments(client, orgName, role.Name, role.ID, roleConfig.Users, invitees, report); err != nil {
			allErrors = append(allErrors, fmt.Errorf("failed to configure user assignments for role %s: %w", role.Name, err))
		}
	}

	return utilerrors.NewAggregate(allErrors)
}

// configureRoleTeamAssignments configures team assignments for a specific role
func configureRoleTeamAssignments(client orgRolesClient, orgName, roleName string, roleID int, wantTeams []string, githubTeams map[string]github.Team, ignoredTeamSlugs sets.Set[string], ignoredSecretTeamSlugs sets.Set[string], report *changeReport) error {
	// Get current team assignments for this role
	currentTeams, err := client.ListTeamsWithRole(orgName, roleID)
	if err != nil {
		return fmt.Errorf("failed to list teams with role %s: %w", roleName, err)
	}

	// If we want no teams and have no teams, we're done
	if len(wantTeams) == 0 && len(currentTeams) == 0 {
		return nil
	}

	// Build a map of normalized team name to team slug for the teams we have in config
	// This allows resolving "MyTeam" (config name) to "my-team" (GitHub slug)
	normalizedTeams := make(map[string]string)
	for name, team := range githubTeams {
		normalizedTeams[strings.ToLower(name)] = team.Slug
	}

	// Create sets for comparison using slugs
	var resolveErrors []error
	wantSet := sets.New[string]()
	for _, teamName := range wantTeams {
		// Resolve config team name to slug
		if slug, ok := normalizedTeams[strings.ToLower(teamName)]; ok {
			wantSet.Insert(slug)
		} else {
			resolveErrors = append(resolveErrors, fmt.Errorf("team %q referenced in role %q could not be resolved to a GitHub team slug", teamName, roleName))
		}
	}
	if len(resolveErrors) > 0 {
		return utilerrors.NewAggregate(resolveErrors)
	}

	// Build the set of teams that currently hold the role, mirroring the user path:
	//   - skip indirect assignments (see OrganizationRoleAssignment.IsDirect): the team
	//     inherits the role from a parent team and does not hold it in its own right, so
	//     removing it here would be wrong (and would churn on every run). "mixed"
	//     (direct + inherited) is treated as direct.
	//   - skip teams excluded per the ignore flags: they cannot appear in wantSet (githubTeams
	//     is already filtered), so leaving them out avoids stripping a role from a team we do
	//     not manage.
	haveSet := sets.New[string]()
	var ignoredSecretCount int
	for _, team := range currentTeams {
		if !team.IsDirect() {
			logrus.Debugf("Skipping indirect role assignment for team %s (inherits role from a parent team)", team.Slug)
			continue
		}
		if ignoredTeamSlugs.Has(team.Slug) {
			// This grant is intentionally not reconciled, so if the role is being emptied
			// to revoke it, the assignment survives on the ignored team. Keep secret teams
			// apart from enterprise ones when reporting it: peribolos often runs as a Prow
			// job with public logs, and a secret team's existence is meant to be hidden, so
			// report secret teams by count at Warn with the slug only at Debug. Enterprise
			// teams are not secret, so naming them at Warn is fine and more actionable.
			if ignoredSecretTeamSlugs.Has(team.Slug) {
				ignoredSecretCount++
				logrus.Debugf("Leaving role %s on ignored secret team %s in place (excluded via --ignore-secret-teams, not reconciled)", roleName, team.Slug)
			} else {
				logrus.Warnf("Leaving role %s assigned to team %s in place: the team is excluded via --ignore-enterprise-teams and is not reconciled", roleName, team.Slug)
			}
			continue
		}
		haveSet.Insert(team.Slug)
	}
	if ignoredSecretCount > 0 {
		logrus.Warnf("Leaving role %s on %d ignored secret team(s) in place (excluded via --ignore-secret-teams, not reconciled)", roleName, ignoredSecretCount)
	}

	// Teams to add
	var errors []error
	toAdd := wantSet.Difference(haveSet)
	for teamSlug := range toAdd {
		c := change{Kind: kindOrgRoleTeam, Org: orgName, Scope: roleName, Target: teamSlug, Action: actionAdd}
		if err := report.recordOnSuccess(c, func() error {
			return client.AssignOrganizationRoleToTeam(orgName, teamSlug, roleID)
		}); err != nil {
			errors = append(errors, fmt.Errorf("failed to assign role %s to team %s: %w", roleName, teamSlug, err))
			logrus.WithError(err).Warnf("Failed to assign role %s to team %s", roleName, teamSlug)
		} else {
			logrus.Infof("Assigned role %s to team %s", roleName, teamSlug)
		}
	}

	// Teams to remove
	toRemove := haveSet.Difference(wantSet)
	for teamSlug := range toRemove {
		c := change{Kind: kindOrgRoleTeam, Org: orgName, Scope: roleName, Target: teamSlug, Action: actionRemove}
		if err := report.recordOnSuccess(c, func() error {
			return client.RemoveOrganizationRoleFromTeam(orgName, teamSlug, roleID)
		}); err != nil {
			errors = append(errors, fmt.Errorf("failed to remove role %s from team %s: %w", roleName, teamSlug, err))
			logrus.WithError(err).Warnf("Failed to remove role %s from team %s", roleName, teamSlug)
		} else {
			logrus.Infof("Removed role %s from team %s", roleName, teamSlug)
		}
	}

	return utilerrors.NewAggregate(errors)
}

// configureRoleUserAssignments configures user assignments for a specific role
func configureRoleUserAssignments(client orgRolesClient, orgName, roleName string, roleID int, wantUsers []string, invitees sets.Set[string], report *changeReport) error {
	// Get current user assignments for this role
	currentUsers, err := client.ListUsersWithRole(orgName, roleID)
	if err != nil {
		return fmt.Errorf("failed to list users with role %s: %w", roleName, err)
	}

	// Create maps to preserve original casing while comparing normalized usernames
	wantMap := make(map[string]string) // normalized -> original
	for _, user := range wantUsers {
		wantMap[github.NormLogin(user)] = user
	}

	// Build haveMap from assignments we manage directly. Only indirect assignments are
	// skipped (see OrganizationRoleAssignment.IsDirect): those users have the role solely
	// via team membership and must not be removed just because they are not in the users
	// list - they keep the role through their team. "mixed" (direct + via team) is kept
	// and reconciled like a direct assignment.
	haveMap := make(map[string]string) // normalized -> original
	for _, user := range currentUsers {
		if !user.IsDirect() {
			logrus.Debugf("Skipping indirect role assignment for user %s (has role via team membership)", user.Login)
			continue
		}
		haveMap[github.NormLogin(user.Login)] = user.Login
	}

	// If we want no direct users and have no direct users, we're done
	if len(wantUsers) == 0 && len(haveMap) == 0 {
		return nil
	}

	// Create sets for comparison with normalized usernames
	wantSet := sets.New[string]()
	for normalized := range wantMap {
		wantSet.Insert(normalized)
	}
	haveSet := sets.New[string]()
	for normalized := range haveMap {
		haveSet.Insert(normalized)
	}

	// Users to add
	var errors []error
	toAdd := wantSet.Difference(haveSet)
	for normalizedUser := range toAdd {
		originalUser := wantMap[normalizedUser]
		// Skip users who have pending org invitations - they must accept before we can assign roles
		if invitees.Has(normalizedUser) {
			logrus.Infof("Waiting for %s to accept org invitation before assigning role %s", originalUser, roleName)
			continue
		}
		c := change{Kind: kindOrgRoleUser, Org: orgName, Scope: roleName, Target: normalizedUser, Action: actionAdd}
		if err := report.recordOnSuccess(c, func() error {
			return client.AssignOrganizationRoleToUser(orgName, originalUser, roleID)
		}); err != nil {
			errors = append(errors, fmt.Errorf("failed to assign role %s to user %s: %w", roleName, originalUser, err))
			logrus.WithError(err).Warnf("Failed to assign role %s to user %s", roleName, originalUser)
		} else {
			logrus.Infof("Assigned role %s to user %s", roleName, originalUser)
		}
	}

	// Users to remove
	toRemove := haveSet.Difference(wantSet)
	for normalizedUser := range toRemove {
		originalUser := haveMap[normalizedUser]
		c := change{Kind: kindOrgRoleUser, Org: orgName, Scope: roleName, Target: normalizedUser, Action: actionRemove}
		if err := report.recordOnSuccess(c, func() error {
			return client.RemoveOrganizationRoleFromUser(orgName, originalUser, roleID)
		}); err != nil {
			errors = append(errors, fmt.Errorf("failed to remove role %s from user %s: %w", roleName, originalUser, err))
			logrus.WithError(err).Warnf("Failed to remove role %s from user %s", roleName, originalUser)
		} else {
			logrus.Infof("Removed role %s from user %s", roleName, originalUser)
		}
	}

	return utilerrors.NewAggregate(errors)
}

// teamMembersClient can list/remove/update people to a team.
type teamMembersClient interface {
	ListTeamMembersBySlug(org, teamSlug, role string) ([]github.TeamMember, error)
	ListTeamInvitationsBySlug(org, teamSlug string) ([]github.OrgInvitation, error)
	RemoveTeamMembershipBySlug(org, teamSlug, user string) error
	UpdateTeamMembershipBySlug(org, teamSlug, user string, maintainer bool) (*github.TeamMembership, error)
}

func teamInvitations(client teamMembersClient, orgName, teamSlug string) (sets.Set[string], error) {
	invitees := sets.Set[string]{}
	is, err := client.ListTeamInvitationsBySlug(orgName, teamSlug)
	if err != nil {
		return nil, err
	}
	for _, i := range is {
		if i.Login == "" {
			continue
		}
		invitees.Insert(github.NormLogin(i.Login))
	}
	return invitees, nil
}

// configureTeamMembers will add/update people to the appropriate role on the team, and remove anyone else.
func configureTeamMembers(client teamMembersClient, orgName, teamName string, gt github.Team, team org.Team, ignoreInvitees bool, report *changeReport) error {
	// Get desired state
	wantMaintainers := sets.New[string](team.Maintainers...)
	wantMembers := sets.New[string](team.Members...)

	// Get current state
	haveMaintainers := sets.Set[string]{}
	haveMembers := sets.Set[string]{}

	members, err := client.ListTeamMembersBySlug(orgName, gt.Slug, github.RoleMember)
	if err != nil {
		return fmt.Errorf("failed to list %s(%s) members: %w", gt.Slug, gt.Name, err)
	}
	for _, m := range members {
		haveMembers.Insert(m.Login)
	}

	maintainers, err := client.ListTeamMembersBySlug(orgName, gt.Slug, github.RoleMaintainer)
	if err != nil {
		return fmt.Errorf("failed to list %s(%s) maintainers: %w", gt.Slug, gt.Name, err)
	}
	for _, m := range maintainers {
		haveMaintainers.Insert(m.Login)
	}

	invitees := sets.Set[string]{}
	if !ignoreInvitees {
		invitees, err = teamInvitations(client, orgName, gt.Slug)
		if err != nil {
			return fmt.Errorf("failed to list %s(%s) invitees: %w", gt.Slug, gt.Name, err)
		}
	}

	// Normalized current membership, for classifying report changes as add vs
	// update: the raw have* sets above are keyed by GitHub's casing, while the
	// user passed to the closures below is normalized by configureMembers.
	haveNorm := memberships{members: normalize(haveMembers), super: normalize(haveMaintainers)}

	adder := func(user string, super bool) error {
		if invitees.Has(user) {
			logrus.Infof("Waiting for %s to accept invitation to %s(%s)", user, gt.Slug, gt.Name)
			return nil
		}
		role := github.RoleMember
		if super {
			role = github.RoleMaintainer
		}
		tm, err := client.UpdateTeamMembershipBySlug(orgName, gt.Slug, user, super)
		if err != nil {
			// Augment the error with the operation we attempted so that the error makes sense after return
			err = fmt.Errorf("UpdateTeamMembership(%s(%s), %s, %t) failed: %w", gt.Slug, gt.Name, user, super, err)
			logrus.Warnf("%s", err.Error())
			return err
		}
		report.recordMemberAdd(kindTeamMember, orgName, teamName, user, haveNorm, super)
		if tm.State == github.StatePending {
			logrus.Infof("Invited %s to %s(%s) as a %s", user, gt.Slug, gt.Name, role)
		} else {
			logrus.Infof("Set %s as a %s of %s(%s)", user, role, gt.Slug, gt.Name)
		}
		return nil
	}

	remover := func(user string) error {
		if err := client.RemoveTeamMembershipBySlug(orgName, gt.Slug, user); err != nil {
			// Augment the error with the operation we attempted so that the error makes sense after return
			err = fmt.Errorf("RemoveTeamMembership(%s(%s), %s) failed: %w", gt.Slug, gt.Name, user, err)
			logrus.Warnf("%s", err.Error())
			return err
		}
		report.recordMemberRemove(kindTeamMember, orgName, teamName, user, haveNorm)
		logrus.Infof("Removed %s from team %s(%s)", user, gt.Slug, gt.Name)
		return nil
	}

	want := memberships{members: wantMembers, super: wantMaintainers}
	have := memberships{members: haveMembers, super: haveMaintainers}
	return configureMembers(have, want, invitees, adder, remover)
}
