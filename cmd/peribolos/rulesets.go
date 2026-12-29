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

package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/sirupsen/logrus"

	"sigs.k8s.io/prow/pkg/config/org"
	"sigs.k8s.io/prow/pkg/github"
)

const rulesetPrefix = "peribolos/"

type rulesetClient interface {
	ListTeams(org string) ([]github.Team, error)
	ListRepoRulesets(org, repo string) ([]github.Ruleset, error)
	GetRepoRuleset(org, repo string, rulesetID int) (*github.Ruleset, error)
	CreateRepoRuleset(org, repo string, ruleset github.RulesetRequest) (*github.Ruleset, error)
	UpdateRepoRuleset(org, repo string, rulesetID int, ruleset github.RulesetRequest) (*github.Ruleset, error)
	DeleteRepoRuleset(org, repo string, rulesetID int) error
	ListAppInstallationsForOrg(org string) ([]github.AppInstallation, error)
	GetUser(login string) (*github.User, error)
}

// Cache actor lookups for one organization, after team reconciliation.
type rulesetReconciler struct {
	client rulesetClient
	org    string
	teams  map[string]github.Team
	users  map[string]int
	apps   map[string]int
}

func newRulesetReconciler(client rulesetClient, orgName string) *rulesetReconciler {
	return &rulesetReconciler{client: client, org: orgName, users: map[string]int{}}
}

func (r *rulesetReconciler) configureRepoRulesets(repoName string, want []org.RepoRuleset, allowDeletion bool, report *changeReport) error {
	if want == nil {
		return nil
	}
	client, orgName := r.client, r.org
	log := logrus.WithField("repo", orgName+"/"+repoName)

	// Resolve the entire repository before the first write. A missing actor
	// must never turn into a request to clear an existing exception.
	desired := make(map[string]github.RulesetRequest, len(want))
	for _, rs := range want {
		if !strings.HasPrefix(rs.Name, rulesetPrefix) || strings.TrimSpace(strings.TrimPrefix(rs.Name, rulesetPrefix)) == "" {
			return fmt.Errorf("ruleset %q must have a nonempty name under %q", rs.Name, rulesetPrefix)
		}
		if _, found := desired[rs.Name]; found {
			return fmt.Errorf("duplicate desired ruleset %q", rs.Name)
		}
		req, err := r.toRulesetRequest(rs)
		if err != nil {
			return fmt.Errorf("ruleset %q: %w", rs.Name, err)
		}
		desired[rs.Name] = req
	}

	current, err := client.ListRepoRulesets(orgName, repoName)
	if err != nil {
		return fmt.Errorf("listing rulesets: %w", err)
	}
	managed := map[string]int{}
	for _, rs := range current {
		if (rs.SourceType != "" && rs.SourceType != "Repository") || !strings.HasPrefix(rs.Name, rulesetPrefix) {
			continue
		}
		if _, found := managed[rs.Name]; found {
			return fmt.Errorf("duplicate live ruleset %q", rs.Name)
		}
		managed[rs.Name] = rs.ID
	}

	var creates, updates, deletes []change
	for _, name := range slices.Sorted(maps.Keys(desired)) {
		action := actionAdd
		if id, found := managed[name]; found {
			full, err := client.GetRepoRuleset(orgName, repoName, id)
			if err != nil {
				return fmt.Errorf("get ruleset %s: %w", name, err)
			}
			if full.Name != name {
				return fmt.Errorf("ruleset %d renamed during reconciliation", id)
			}
			if !rulesetNeedsUpdate(*full, desired[name]) {
				continue
			}
			action = actionUpdate
		}
		c := change{Kind: kindRuleset, Org: orgName, Scope: repoName, Target: name, Action: action}
		if action == actionAdd {
			creates = append(creates, c)
		} else {
			updates = append(updates, c)
		}
	}

	// A rename is a create followed by a delete. Wait for a later run to
	// observe the replacement in GitHub before removing the old protection.
	for _, name := range slices.Sorted(maps.Keys(managed)) {
		if _, found := desired[name]; found {
			continue
		}
		if !allowDeletion || len(creates)+len(updates) != 0 {
			log.WithField("ruleset", name).Warn("Keeping stale ruleset until desired rulesets match and --allow-ruleset-deletion is set")
			continue
		}
		id := managed[name]
		full, err := client.GetRepoRuleset(orgName, repoName, id)
		if err != nil {
			return fmt.Errorf("get stale ruleset %s: %w", name, err)
		}
		if full.Name != name {
			return fmt.Errorf("ruleset %d renamed during reconciliation", id)
		}
		deletes = append(deletes, change{Kind: kindRuleset, Org: orgName, Scope: repoName, Target: name, Action: actionRemove})
	}

	// Create new protections before relaxing an existing combined policy.
	for _, c := range slices.Concat(creates, updates, deletes) {
		log.WithField("ruleset", c.Target).Infof("Ruleset change: %s", c.Action)
		switch c.Action {
		case actionAdd:
			_, err = client.CreateRepoRuleset(orgName, repoName, desired[c.Target])
		case actionUpdate:
			_, err = client.UpdateRepoRuleset(orgName, repoName, managed[c.Target], desired[c.Target])
		case actionRemove:
			err = client.DeleteRepoRuleset(orgName, repoName, managed[c.Target])
		}
		if err != nil {
			return fmt.Errorf("%s ruleset %s: %w", c.Action, c.Target, err)
		}
		report.record(c)
	}
	return nil
}

func (r *rulesetReconciler) actorID(actor org.RepoRulesetBypassActor) (*int, error) {
	if actor.TeamSlug == "" && actor.UserLogin == "" && actor.AppSlug == "" {
		if actor.ActorType == "OrganizationAdmin" || actor.ActorType == "DeployKey" || ptrIntVal(actor.ActorID) > 0 {
			return actor.ActorID, nil
		}
		return nil, fmt.Errorf("missing ID for %s", actor.ActorType)
	}
	if actor.ActorID != nil || (actor.TeamSlug != "" && actor.ActorType != "Team") ||
		(actor.UserLogin != "" && actor.ActorType != "User") || (actor.AppSlug != "" && actor.ActorType != "Integration") {
		return nil, fmt.Errorf("ambiguous or incorrect identifier for %s", actor.ActorType)
	}

	var id int
	switch actor.ActorType {
	case "Team":
		if r.teams == nil {
			teams, err := r.client.ListTeams(r.org)
			if err != nil {
				return nil, fmt.Errorf("list teams: %w", err)
			}
			r.teams = map[string]github.Team{}
			for _, team := range teams {
				r.teams[team.Slug] = team
			}
		}
		id = r.teams[actor.TeamSlug].ID
		if id <= 0 {
			return nil, fmt.Errorf("unresolved team %q", actor.TeamSlug)
		}
	case "User":
		login := actor.UserLogin
		if _, ok := r.users[login]; !ok {
			user, err := r.client.GetUser(login)
			if err != nil {
				return nil, fmt.Errorf("get user %q: %w", login, err)
			}
			if user.ID <= 0 {
				return nil, fmt.Errorf("missing ID for user %q", login)
			}
			r.users[login] = user.ID
		}
		id = r.users[login]
	case "Integration":
		if r.apps == nil {
			installations, err := r.client.ListAppInstallationsForOrg(r.org)
			if err != nil {
				return nil, fmt.Errorf("list app installations: %w", err)
			}
			r.apps = map[string]int{}
			for _, inst := range installations {
				r.apps[inst.AppSlug] = int(inst.AppID)
			}
		}
		id = r.apps[actor.AppSlug]
		if id <= 0 {
			return nil, fmt.Errorf("unresolved app %q", actor.AppSlug)
		}
	}
	return &id, nil
}

func (r *rulesetReconciler) toRulesetRequest(rs org.RepoRuleset) (github.RulesetRequest, error) {
	req := github.RulesetRequest{
		Name:         rs.Name,
		Target:       rs.Target,
		Enforcement:  rs.Enforcement,
		Conditions:   rs.Conditions,
		BypassActors: []github.RulesetBypassActor{},
		Rules:        slices.Clone(rs.Rules),
	}
	if req.Target == "" {
		req.Target = "branch"
	}
	for _, ba := range rs.BypassActors {
		id, err := r.actorID(ba)
		if err != nil {
			return req, err
		}
		if ba.BypassMode == "" {
			ba.BypassMode = "always"
		}
		req.BypassActors = append(req.BypassActors, github.RulesetBypassActor{
			ActorID: id, ActorType: ba.ActorType, BypassMode: ba.BypassMode,
		})
	}
	for i, rule := range req.Rules {
		if rule.Type == "pull_request" && len(rule.Parameters) != 0 {
			params, err := r.resolveDismissalActors(rule.Parameters)
			if err != nil {
				return req, fmt.Errorf("dismissal restriction: %w", err)
			}
			req.Rules[i].Parameters = params
		}
	}
	return req, nil
}

// Preserve unrelated GitHub parameters when resolving dismissal-only actors.
func (r *rulesetReconciler) resolveDismissalActors(raw json.RawMessage) (json.RawMessage, error) {
	var params, restrictions map[string]json.RawMessage
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, err
	}
	if params["dismissal_restriction"] == nil {
		return raw, nil
	}
	if err := json.Unmarshal(params["dismissal_restriction"], &restrictions); err != nil {
		return nil, err
	}
	if restrictions["allowed_actors"] == nil {
		return raw, nil
	}
	var actors []struct {
		ID        *int   `json:"id"`
		Type      string `json:"type"`
		TeamSlug  string `json:"team_slug,omitempty"`
		UserLogin string `json:"user_login,omitempty"`
	}
	if err := json.Unmarshal(restrictions["allowed_actors"], &actors); err != nil {
		return nil, err
	}
	for i, a := range actors {
		id, err := r.actorID(org.RepoRulesetBypassActor{ActorType: a.Type, ActorID: a.ID, TeamSlug: a.TeamSlug, UserLogin: a.UserLogin})
		if err != nil {
			return nil, err
		}
		actors[i].ID = id
		actors[i].TeamSlug = ""
		actors[i].UserLogin = ""
	}
	var err error
	if restrictions["allowed_actors"], err = json.Marshal(actors); err != nil {
		return nil, err
	}
	if params["dismissal_restriction"], err = json.Marshal(restrictions); err != nil {
		return nil, err
	}
	return json.Marshal(params)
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
		delete(haveActors, key)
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
		delete(haveRules, r.Type)
	}

	return false
}

func ruleParamsMatch(have, want json.RawMessage) bool {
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

	// GitHub adds defaults to the response. Compare the configured keys,
	// treating status checks as an unordered collection.
	for key, wantVal := range wantMap {
		haveVal, ok := haveMap[key]
		if !ok {
			return false
		}
		if key == "required_status_checks" || key == "allowed_merge_methods" {
			haveItems, haveOK := haveVal.([]any)
			wantItems, wantOK := wantVal.([]any)
			if !haveOK || !wantOK || !equalSortedStrings(jsonItems(haveItems), jsonItems(wantItems)) {
				return false
			}
			continue
		}
		wantJSON, _ := json.Marshal(wantVal)
		haveJSON, _ := json.Marshal(haveVal)
		if string(wantJSON) != string(haveJSON) {
			return false
		}
	}
	return true
}

func jsonItems(items []any) []string {
	result := make([]string, len(items))
	for i, item := range items {
		raw, _ := json.Marshal(item)
		result[i] = string(raw)
	}
	return result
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
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}
