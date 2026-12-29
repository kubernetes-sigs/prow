---
title: "Peribolos"
weight: 10
description: >
  
---

Peribolos allows the org settings, teams and memberships to be declared in a yaml file. GitHub is then updated to match the declared configuration.

See the [kubernetes/org] repo, in particular the [merge] and [`update.sh`] parts of that repo for this tool in action.

Peribolos was the subject of a KubeCon talk: [How Kubernetes Uses GitOps to Manage GitHub Communities at Scale][kubecon talk]

### Etymology

A [peribolos] is a wall that encloses a court in Greek/Roman architecture.

## Org configuration

Extend the primary prow [`config.yaml`] document to include a top-level `orgs` key that looks like the following:

```yaml
orgs:
  this-org:
    # org settings
    company: foo
    email: foo
    name: foo
    description: foo
    has_organization_projects: true
    has_repository_projects: true
    default_repository_permission: read
    members_can_create_repositories: false
    pull_request_creation_cap:
      enabled: true
      max_open_pull_requests: 20

    # org member settings
    members:
    - anne
    - bob
    admins:
    - carl

    # team settings
    teams:
      node:
        # team config
        description: people working on node backend
        privacy: closed
        previously:
        - backend  # If a backend team exists, rename it to node

        # team members
        members:
        - anne
        maintainers:
        - jane
        repos: # Ensure the team has the following permissions levels on repos in the org
          some-repo: admin
          other-repo: read
      another-team:
        ...
      ...

    # organization role assignments (the custom org role must already exist in GitHub)
    roles:
      security_manager:
        teams:
        - node
        users:
        - anne

    # repo settings
    repos:
      some-repo:
        pull_request_creation_cap:
          enabled: true
          max_open_pull_requests: 5
          include_drafts: true
  that-org:
    ...
```

This config will:

* Ensure the org settings match the following:
  * Set the company, email, name and descriptions fields for the org to foo
  * Allow projects to be created at the org and repo levels
  * Give everyone read access to repos by default
  * Disallow members from creating repositories
  * Limit users without write access to 20 open pull requests across the org's public repos
* Ensure the following memberships exist:
  * anne and bob are members, carl is an admin
* Configure the node and another-team in the following manner:
  * Set node's description and privacy setting.
  * Rename the backend team to node
  * Add anne as a member and jane as a maintainer to node
  * Similar things for another-team (details elided)
* Ensure that the team has admin rights to `some-repo`, read access to `other-repo` and no other privileges
* Assign the `security_manager` organization role to the `node` team and directly to `anne`
* Limit users without write access to 5 open pull requests, including drafts, in `some-repo`

Note that any fields missing from the config will not be managed by peribolos. So if description is missing from the org setting, the current value will remain.

For more details please see GitHub documentation around [edit org], [update org membership], [edit team], [update team membership].

### Organization roles

The `roles` key assigns [custom organization roles] to teams and users. Role management is opt-in and deliberately conservative:

* The role must already exist in GitHub. Peribolos assigns existing roles but never creates or deletes one; referencing a role that does not exist is a fatal error.
* Only roles declared in the config are managed. Roles absent from the config, including GitHub's built-in predefined roles and any managed out-of-band, are left untouched.
* To clear a role, declare it with no `teams`/`users`: an empty role removes all of its direct assignments.
* Indirect assignments are preserved. A team that only inherits a role from a parent team (or a user who holds it only through a team) is never removed.
* `--fix-org-roles` requires `--fix-teams`, because assignments are reconciled against the resolved team slugs.
* Teams excluded via `--ignore-secret-teams`/`--ignore-enterprise-teams` are left alone: an ignored team that holds a role keeps it.
* Roles are included in `--dump`. A dumped `roles` stanza is informational until you apply it with `--fix-org-roles`, at which point those roles become managed (and, per the rules above, a direct assignment that is not in the applied config would be removed).

### Repository rulesets

Peribolos reconciles repository rulesets when you enable `--fix-rulesets`. This works independently of `--fix-repos` and `--fix-teams`. Put `rulesets` in the Peribolos repository entry. Prow's `branch-protection` configuration continues to be managed separately by `branchprotector`.

```yaml
orgs:
  example:
    repos:
      widget:
        rulesets:
          - name: peribolos/main-checks
            target: branch
            enforcement: active
            conditions:
              ref_name:
                include: ["refs/heads/main"]
                exclude: []
            rules:
              - type: required_status_checks
                parameters:
                  strict_required_status_checks_policy: false
                  required_status_checks:
                    - context: ci/prow/unit
```

The configuration follows the [GitHub repository ruleset request](https://docs.github.com/en/rest/repos/rules#create-a-repository-ruleset). Supply explicit contexts, including checks from external CI. A generator can derive these from jobs and emit a separate checks policy per branch. Peribolos does not load the Prow job graph.

You can supply numeric bypass actor IDs or use `team_slug` for a team, `user_login` for a user and `app_slug` for a GitHub App. For example, `{actor_type: Team, team_slug: maintainers, bypass_mode: pull_request}` permits that team to bypass the ruleset when merging a PR. A bypass covers the entire ruleset. Separate update permissions from review or check requirements if the actors differ. Pull request dismissal restrictions also accept team slugs and user logins. Failed lookups stop reconciliation for the repository.

#### Ownership and cleanup

* Omit `rulesets` to leave a repository alone. When the field is present, Peribolos manages repository-owned rulesets named `peribolos/<name>`, including ones created in the UI. Unprefixed and inherited rulesets stay outside its scope. Duplicate managed names are an error.
* Preview with `--fix-rulesets --report-path=plan.json`. Check the live policy and the desired configuration, including bypass actors. Omitting bypass actors on a managed policy clears its bypass list. Use `--confirm` to apply the reviewed changes.
* Stale rulesets are retained by default. Review a separate dry run with `--allow-ruleset-deletion` before confirming cleanup. Only enable it with a complete inventory of desired policies. An explicit `rulesets: []` then removes all owned rulesets for that repository.
* New protections are created before updates. Cleanup waits until a run finds no pending creates or updates for that repository. A failed operation can leave earlier writes in place. Inspect the report and run again.

#### Adopting existing protections

Inventory existing policies, exclusions, bypasses and the effective rules for each branch. Preserve a rollback copy. You can [convert classic protection in GitHub](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/managing-rulesets/converting-branch-protections-to-rulesets) while retaining the original. To prepare an existing repository ruleset for review, fetch the full object using an identity that can read all bypass actors. This read-only example extracts the fields for one entry.

```bash
gh api repos/OWNER/REPO/rulesets/RULESET_ID |
  jq -e 'select(.source_type == "Repository" and (.bypass_actors | type == "array")) |
         {name, target, enforcement, conditions, rules, bypass_actors}'
```

Review the entry and coordinate a matching `peribolos/` name in GitHub and the config before enabling reconciliation. A different name creates another policy. Verify an empty plan and check [effective branch rules](https://docs.github.com/en/rest/repos/rules#get-rules-for-a-branch). The reconciler does not convert or delete classic protections.

For a repository using Tide, test `tide.github_merge_blocks_policy` with `example/widget: block` in the Prow configuration. The default `permit` lets GitHub's `BLOCKED` result pass this Tide check. Audit requirements that Tide imports from branch protection, including manual jobs. Check that the merge app lacks unintended repository administration and bypass privileges. Verify blocked and successful merges with that app. Once the new policy is proven, stop classic reconciliation for the migrated scope and separately remove the superseded classic protections. Recheck after a scheduled run.

### Pull request creation caps

`pull_request_creation_cap` limits how many open pull requests a user without write access may have at once. The org-level cap is applied by `--fix-org` and the repo-level cap by `--fix-repos`. In GitHub, a repo's cap overrides the org's.

* `enabled` is required. To turn a cap off, set `enabled: false`; removing the block leaves the current cap in place.
* `max_open_pull_requests` (1-1000) and `include_drafts` keep their current value in GitHub when omitted.
* `--dump` includes only caps that are enabled, and skips archived repos.

### Initial seed

Peribolos can dump the current configuration to an org. For example you could dump the kubernetes org do the following:

```console
$ go run ./cmd/peribolos --dump kubernetes-sigs --github-token-path ~/github-token | tee ~/current.yaml
...
INFO: Build completed successfully, 1 total action
...
{"client":"github","component":"peribolos","level":"info","msg":"GetOrg(kubernetes-sigs)","time":"2018-09-28T13:17:42-07:00"}
{"client":"github","component":"peribolos","level":"info","msg":"ListOrgMembers(kubernetes-sigs, admin)","time":"2018-09-28T13:17:42-07:00"}
{"client":"github","component":"peribolos","level":"info","msg":"ListOrgMembers(kubernetes-sigs, member)","time":"2018-09-28T13:17:43-07:00"}
{"client":"github","component":"peribolos","level":"info","msg":"ListTeams(kubernetes-sigs)","time":"2018-09-28T13:17:45-07:00"}
{"client":"github","component":"peribolos","level":"info","msg":"ListTeamMembers(2671356, maintainer)","time":"2018-09-28T13:17:46-07:00"}
{"client":"github","component":"peribolos","level":"info","msg":"ListTeamMembers(2671356, member)","time":"2018-09-28T13:17:46-07:00"}
...
admins:
- calebamiles
- cblecker
- etc
billing_email: secret@example.com
company: ""
default_repository_permission: read
description: Org for Kubernetes SIG-related work
email: ""
has_organization_projects: true
has_repository_projects: true
location: ""
members:
- ameukam
- amwat
- ant31
- etc
teams:
  application-admins:
    description: admin access to application
    maintainers:
    - kow3ns
    members:
    - mattfarina
    - prydonius
    privacy: closed
  architecture-tracking-admins:
    description: admin permission for architecture-tracking
    maintainers:
    - jdumars
    - bgrant0607
    privacy: closed
  # etc
```

Open `~/current.yaml` and then delete any metadata you don't want peribolos to manage (such as billing_email, or all the teams, etc).

Apply this config in dry-run mode to see what would happen (hopefully nothing since you just created it):

```console
$ go run ./cmd/peribolos --config-path ~/current.yaml --github-token-path ~/github-token # --confirm

{"client":"github","component":"peribolos","level":"info","msg":"GetOrg(kubernetes-sigs)","time":"2018-09-27T23:07:13Z"}
{"client":"github","component":"peribolos","level":"info","msg":"ListOrgInvitations(kubernetes-sigs)","time":"2018-09-27T23:07:13Z"}
{"client":"github","component":"peribolos","level":"info","msg":"ListOrgMembers(kubernetes-sigs, admin)","time":"2018-09-27T23:07:13Z"}
{"client":"github","component":"peribolos","level":"info","msg":"ListOrgMembers(kubernetes-sigs, member)","time":"2018-09-27T23:07:14Z"}
...
```

## Settings

In order to mitigate the chance of applying erroneous configs, the peribolos binary includes a few safety checks:

* `--required-admins=` - a list of people who must be configured as admins in order to accept the config (defaults to empty list)
* `--min-admins=5` - the config must specify at least this many admins
* `--require-self=true` - require the bot applying the config to be an admin.

These flags are designed to ensure that any problems can be corrected by rerunning the tool with a fixed config and/or binary.

* `--maximum-removal-delta=0.25` - reject a config that deletes more than 25% of the current memberships.

This flag is designed to protect against typos in the configuration which might cause massive, unwanted deletions. Raising this value to 1.0 will allow deleting everyone, and reducing it to 0.0 will prevent any deletions.

* `--confirm=false` - no github mutations will be made until this flag is true. It is safe to run the binary without this flag. It will print what it would do, without actually making any changes.

See `go run ./cmd/peribolos --help` for the full and current list of settings that can be configured with flags.

## Change report

* `--report-path=` - if set, peribolos writes a machine-readable JSON report of every change it decided on during the run to this file. The flag is opt-in: when it is unset no report is produced, and nothing is ever written to stdout or the log stream for the report, so the existing per-change log lines are unchanged. The file is created before reconciliation begins, so a bad path fails the run immediately rather than after changes have been applied. `--report-path` cannot be combined with `--dump`.

A change is recorded only after its mutating call succeeds, and `--confirm` only gates that mutating call, not the decision to make it. Under `--confirm` the report therefore lists exactly the changes that were applied: a call that fails records nothing.

In dry-run every mutating call is a no-op that succeeds, so the report is a best-effort *plan* rather than a guaranteed account of what `--confirm` would do. Dry-run still reads live state from GitHub while the skipped mutations return synthesized results, so the plan can diverge wherever a later step reads state that an earlier skipped mutation would have changed:

* A new team's members and child teams are omitted, because listing the members of a team that does not exist yet fails and that team is skipped.
* A run that also reconciles a new team's repos (`--fix-team-repos`), a new repo's collaborators (`--fix-collaborators`), or a repo renamed via `previously` under `--fix-collaborators`, aborts the whole run at that object, because the collaborator or team-repo listing fails against a name GitHub does not have yet.
* A new repo with a `default_branch` set is reported with an extra `update` that `--confirm` applies only if the branch differs from the one GitHub assigns on creation.
* A newly invited user who is also given an org role is reported with an `org_role_user` add that `--confirm` skips while the invitation is pending.
* A cascading delete is reported twice: removing an org member also reports the `team_member` removal from each of their teams, and deleting a team also reports its `org_role_team` removal, both of which `--confirm` performs implicitly as a cascade of the parent delete.

When the run did not reconcile everything it set out to (one of the skipped cases above, or an org that aborted), the top-level `complete` field is `false` so a consumer can tell the report may be missing changes; otherwise it is `true`.

Example:

```json
{
  "schema_version": "v1",
  "dry_run": true,
  "complete": true,
  "summary": { "add": 2, "update": 1, "remove": 0 },
  "changes": [
    { "kind": "org_member", "org": "my-org", "target": "alice", "action": "add", "after": "admin" },
    { "kind": "team", "org": "my-org", "target": "sig-foo", "action": "update", "changed_fields": ["privacy"] },
    { "kind": "collaborator", "org": "my-org", "scope": "my-repo", "target": "bob", "action": "add", "after": "write" }
  ]
}
```

Each entry in `changes` has:

* `kind` - the type of object changed: `org_meta`, `org_member`, `team`, `team_member`, `team_repo`, `repo`, `ruleset`, `collaborator`, `org_role_team` or `org_role_user`.
* `action` - `add`, `update` or `remove`.
* `org` - the organization the change belongs to.
* `scope` - the containing object, for nested kinds. It is empty for org-level kinds (`org_meta`, `org_member`, `team`, `repo`), the team name for `team_member` and `team_repo`, the repo name for `collaborator` and `ruleset`, and the role name for `org_role_team` and `org_role_user`.
* `target` - the object acted on. Its form depends on `kind`: the org name for `org_meta`; the login (normalized to lower case, so entries for one user join across kinds) for `org_member`, `team_member`, `collaborator` and `org_role_user`; the config team name for `team` add/update and the GitHub display name for `team` remove; the repo name for `team_repo` and `repo`; the full ruleset name for `ruleset`; and the GitHub team slug for `org_role_team`.
* `before` / `after` - for membership, collaborator and `team_repo` changes, the prior and new role or permission level (strings). Absent for the other kinds.
* `changed_fields` - for `org_meta`, `team` and `repo` updates, the list of field names that changed. Absent for the other kinds.

`before`/`after` are always scalar strings and never hold credential values; the whole report is additionally run through secret censoring before it is written.

### Report versioning

The report carries a top-level `schema_version` (currently `v1`) so tooling can consume it safely across peribolos versions:

* Backward-compatible changes (a new field, or a new `kind`/`action` value) do **not** bump the version. Consumers **must** ignore properties with names they do not recognize, and **must** tolerate unrecognized `kind` and `action` values (including new keys in `summary`), so they keep working against newer peribolos versions.
* Breaking changes (renaming or removing a field, or changing the meaning of an existing one) bump the major version. Consumers **must** reject a `schema_version` whose major they do not recognize.

[`config.yaml`]: https://github.com/kubernetes/test-infra/blob/master/config/prow/config.yaml
[edit team]: https://developer.github.com/v3/teams/#edit-team
[edit org]: https://developer.github.com/v3/orgs/#edit-an-organization
[peribolos]: https://en.wikipedia.org/wiki/Peribolos
[update org membership]: https://developer.github.com/v3/orgs/members/#add-or-update-organization-membership
[update team membership]: https://developer.github.com/v3/teams/members/#add-or-update-team-membership
[merge]: https://github.com/kubernetes/org/tree/master/cmd/merge
[kubernetes/org]: https://github.com/kubernetes/org
[`update.sh`]: https://github.com/kubernetes/org/blob/master/admin/update.sh
[kubecon talk]: https://www.youtube.com/watch?v=te3Xj2zr1Co
[custom organization roles]: https://docs.github.com/en/organizations/managing-peoples-access-to-your-organization-with-roles/about-custom-organization-roles
