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

package clone

import (
	"bytes"
	"fmt"
	"net/url"
	"os/exec"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/sirupsen/logrus"

	"k8s.io/apimachinery/pkg/util/sets"
	prowapi "sigs.k8s.io/prow/pkg/apis/prowjobs/v1"
	"sigs.k8s.io/prow/pkg/config/secret"
	"sigs.k8s.io/prow/pkg/github"
	"sigs.k8s.io/prow/pkg/logrusutil"
)

type runnable interface {
	run() (string, string, error)
}

// Run clones the refs under the prescribed directory and optionally
// configures the git username and email in the repository as well.
func Run(refs prowapi.Refs, dir, gitUserName, gitUserEmail, cookiePath string, env []string, userGenerator github.UserGenerator, tokenGenerator github.TokenGenerator) Record {
	startTime := time.Now()
	record := Record{Refs: refs}

	var (
		user  string
		token string
		err   error
	)
	if userGenerator != nil {
		user, err = userGenerator()
		if err != nil {
			logrus.WithError(err).Warn("Cannot generate user")
			return record
		}
	}
	if tokenGenerator != nil {
		token, err = tokenGenerator(refs.Org)
		if err != nil {
			logrus.WithError(err).Warnf("Cannot generate token for %s", refs.Org)
			return record
		}
	}

	if token != "" {
		logrus.SetFormatter(logrusutil.NewCensoringFormatter(logrus.StandardLogger().Formatter, func() sets.Set[string] {
			return sets.New[string](token)
		}))
	}
	logrus.WithFields(logrus.Fields{"refs": refs}).Info("Cloning refs")

	// This function runs the provided commands in order, logging them as they run,
	// aborting early and returning if any command fails.
	runCommands := func(commands []runnable) error {
		for _, command := range commands {
			startTime := time.Now()
			formattedCommand, output, err := command.run()
			log := logrus.WithFields(logrus.Fields{"command": formattedCommand, "output": output})
			if err != nil {
				log = log.WithField("error", err)
			}
			log.Info("Ran command")
			message := ""
			if err != nil {
				message = err.Error()
				record.Failed = true
			}
			record.Commands = append(record.Commands, Command{
				Command:  censorToken(string(secret.Censor([]byte(formattedCommand))), token),
				Output:   censorToken(string(secret.Censor([]byte(output))), token),
				Error:    censorToken(string(secret.Censor([]byte(message))), token),
				Duration: time.Since(startTime),
			})
			if err != nil {
				return err
			}
		}
		return nil
	}

	g := gitCtxForRefs(refs, dir, env, user, token)
	if err := runCommands(g.commandsForBaseRef(refs, gitUserName, gitUserEmail, cookiePath)); err != nil {
		return record
	}

	timestamp, err := g.gitHeadTimestamp()
	if err != nil {
		timestamp = int(time.Now().Unix())
	}
	if err := runCommands(g.commandsForPullRefs(refs, timestamp)); err != nil {
		return record
	}

	finalSHA, err := g.gitRevParse()
	if err != nil {
		logrus.WithError(err).Warnf("Cannot resolve finalSHA for ref %#v", refs)
	} else {
		record.FinalSHA = finalSHA
	}

	record.Duration = time.Since(startTime)

	return record
}

func censorToken(msg, token string) string {
	if token == "" {
		return msg
	}
	censored := bytes.ReplaceAll([]byte(msg), []byte(token), []byte("CENSORED"))
	return string(censored)
}

// PathForRefs determines the full path to where
// refs should be cloned
func PathForRefs(baseDir string, refs prowapi.Refs) string {
	var clonePath string
	if refs.PathAlias != "" {
		clonePath = refs.PathAlias
	} else if refs.RepoLink != "" {
		// Drop the protocol from the RepoLink
		parts := strings.Split(refs.RepoLink, "://")
		clonePath = parts[len(parts)-1]
	} else {
		clonePath = fmt.Sprintf("%s/%s/%s", github.DefaultHost, refs.Org, refs.Repo)
	}
	return path.Join(baseDir, "src", clonePath)
}

// gitCtx collects a few common values needed for all git commands.
type gitCtx struct {
	cloneDir      string
	env           []string
	repositoryURI string
}

// gitCtxForRefs creates a gitCtx based on the provide refs and baseDir.
func gitCtxForRefs(refs prowapi.Refs, baseDir string, env []string, user, token string) gitCtx {
	var repoURI string
	if refs.RepoLink != "" {
		repoURI = fmt.Sprintf("%s.git", refs.RepoLink)
	} else {
		repoURI = fmt.Sprintf("https://%s/%s/%s.git", github.DefaultHost, refs.Org, refs.Repo)
	}

	g := gitCtx{
		cloneDir:      PathForRefs(baseDir, refs),
		env:           env,
		repositoryURI: repoURI,
	}
	if refs.CloneURI != "" {
		g.repositoryURI = refs.CloneURI
	}

	if token != "" {
		u, err := url.Parse(g.repositoryURI)
		// Ignore invalid URL from a CloneURI override (e.g. git@github.com:owner/repo)
		if err == nil {
			if user != "" {
				u.User = url.UserPassword(user, token)
			} else {
				// GitHub requires that the personal access token is set as a username.
				// e.g., https://<token>:x-oauth-basic@github.com/owner/repo.git
				u.User = url.UserPassword(token, "x-oauth-basic")
			}
			g.repositoryURI = u.String()
		}
	}

	return g
}

func (g *gitCtx) gitCommand(args ...string) cloneCommand {
	return cloneCommand{dir: g.cloneDir, env: g.env, command: "git", args: args}
}

var (
	fetchRetries = []time.Duration{
		100 * time.Millisecond,
		200 * time.Millisecond,
		400 * time.Millisecond,
		800 * time.Millisecond,
		2 * time.Second,
		5 * time.Second,
		10 * time.Second,
		15 * time.Second,
		30 * time.Second,
	}

	// promisorFetchRetries uses a small retry budget because each lazy promisor
	// fetch connect timeout can take ~5 minutes on a hard outage.
	promisorFetchRetries = []time.Duration{
		2 * time.Second,
		5 * time.Second,
	}
)

func (g *gitCtx) gitFetch(fetchArgs ...string) retryCommand {
	args := []string{"fetch"}
	args = append(args, fetchArgs...)

	return retryCommand{
		runnable: g.gitCommand(args...),
		retries:  fetchRetries,
	}
}

func (g *gitCtx) gitPromisorRetry(cmd cloneCommand, recovery retryRecoveryMode) promisorRetryCommand {
	return promisorRetryCommand{
		runnable: cmd,
		retries:  promisorFetchRetries,
		dir:      g.cloneDir,
		env:      g.env,
		recovery: recovery,
	}
}

// commandsForBaseRef returns the list of commands needed to initialize and
// configure a local git directory, as well as fetch and check out the provided
// base ref.
func (g *gitCtx) commandsForBaseRef(refs prowapi.Refs, gitUserName, gitUserEmail, cookiePath string) []runnable {
	var commands []runnable
	commands = append(commands, cloneCommand{dir: "/", env: g.env, command: "mkdir", args: []string{"-p", g.cloneDir}})

	commands = append(commands, g.gitCommand("init"))
	if gitUserName != "" {
		commands = append(commands, g.gitCommand("config", "user.name", gitUserName))
	}
	if gitUserEmail != "" {
		commands = append(commands, g.gitCommand("config", "user.email", gitUserEmail))
	}
	if cookiePath != "" && refs.SkipSubmodules {
		commands = append(commands, g.gitCommand("config", "http.cookiefile", cookiePath))
	}

	sparseCheckoutSet := isSparseCheckoutSet(refs)
	if sparseCheckoutSet {
		commands = append(commands, g.gitCommand("sparse-checkout", "init"))
	}

	cloneDepth := refs.CloneDepth
	var depthArgs []string
	if cloneDepth > 0 {
		depthArgs = append(depthArgs, "--depth", strconv.Itoa(cloneDepth))
	}
	partialClone := isPartialClone(refs)
	var filterArgs []string
	if partialClone {
		filterArgs = append(filterArgs, "--filter=blob:none")
	}

	skipTagFetch := refs.SkipFetchHead || sparseCheckoutSet
	if !skipTagFetch {
		var fetchArgs []string
		fetchArgs = append(fetchArgs, depthArgs...)
		fetchArgs = append(fetchArgs, filterArgs...)
		fetchArgs = append(fetchArgs, g.repositoryURI, "--tags", "--prune")
		commands = append(commands, g.gitFetch(fetchArgs...))
	}

	var fetchRef string
	var target string
	if refs.BaseSHA != "" {
		fetchRef = refs.BaseSHA
		target = refs.BaseSHA
	} else {
		fetchRef = refs.BaseRef
		target = "FETCH_HEAD"
	}

	{
		var fetchArgs []string
		fetchArgs = append(fetchArgs, depthArgs...)
		fetchArgs = append(fetchArgs, filterArgs...)
		if sparseCheckoutSet {
			fetchArgs = append(fetchArgs, "--no-tags")
		}
		fetchArgs = append(fetchArgs, g.repositoryURI, fetchRef)
		commands = append(commands, g.gitFetch(fetchArgs...))
	}

	if sparseCheckoutSet {
		sparseArgs := append([]string{"sparse-checkout", "set"}, refs.SparseCheckoutFiles...)
		commands = append(commands, g.gitCommand(sparseArgs...))
	}

	// we need to be "on" the target branch after the sync
	// so we need to set the branch to point to the base ref,
	// but we cannot update a branch we are on, so in case we
	// are on the branch we are syncing, we check out the SHA
	// first and reset the branch second, then check out the
	// branch we just reset to be in the correct final state
	checkoutCmd := g.gitCommand("checkout", target)
	if partialClone {
		commands = append(commands, g.gitPromisorRetry(checkoutCmd, retryRecoveryCheckout))
	} else {
		commands = append(commands, checkoutCmd)
	}
	commands = append(commands, g.gitCommand("branch", "--force", refs.BaseRef, target))
	commands = append(commands, g.gitCommand("checkout", refs.BaseRef))

	return commands
}

func isSparseCheckoutSet(refs prowapi.Refs) bool {
	return len(refs.SparseCheckoutFiles) > 0
}

func isPartialClone(refs prowapi.Refs) bool {
	return (refs.BloblessFetch != nil && *refs.BloblessFetch) || isSparseCheckoutSet(refs)
}

// gitHeadTimestamp returns the timestamp of the HEAD commit as seconds from the
// UNIX epoch. If unable to read the timestamp for any reason (such as missing
// the git, or not using a git repo), it returns 0 and an error.
func (g *gitCtx) gitHeadTimestamp() (int, error) {
	gitShowCommand := g.gitCommand("show", "-s", "--format=format:%ct", "HEAD")
	_, gitOutput, err := gitShowCommand.run()
	if err != nil {
		logrus.WithError(err).Debug("Could not obtain timestamp of git HEAD")
		return 0, err
	}
	timestamp, convErr := strconv.Atoi(strings.TrimSpace(string(gitOutput)))
	if convErr != nil {
		logrus.WithError(convErr).Errorf("Failed to parse timestamp %q", gitOutput)
		return 0, convErr
	}
	return timestamp, nil
}

// gitTimestampEnvs returns the list of environment variables needed to override
// git's author and commit timestamps when creating new commits.
func gitTimestampEnvs(timestamp int) []string {
	return []string{
		fmt.Sprintf("GIT_AUTHOR_DATE=%d", timestamp),
		fmt.Sprintf("GIT_COMMITTER_DATE=%d", timestamp),
	}
}

// gitRevParse returns current commit from HEAD in a git tree
func (g *gitCtx) gitRevParse() (string, error) {
	gitRevParseCommand := g.gitCommand("rev-parse", "HEAD")
	_, commit, err := gitRevParseCommand.run()
	if err != nil {
		logrus.WithError(err).Error("git rev-parse HEAD failed!")
		return "", err
	}
	return strings.TrimSpace(commit), nil
}

// commandsForPullRefs returns the list of commands needed to fetch and
// merge any pull refs as well as submodules. These commands should be run only
// after the commands provided by commandsForBaseRef have been run
// successfully.
// Each merge commit will be created at sequential seconds after fakeTimestamp.
// It's recommended that fakeTimestamp be set to the timestamp of the base ref.
// This enables reproducible timestamps and git tree digests every time the same
// set of base and pull refs are used.
func (g *gitCtx) commandsForPullRefs(refs prowapi.Refs, fakeTimestamp int) []runnable {
	var commands []runnable
	partialClone := isPartialClone(refs)
	for _, prRef := range refs.Pulls {
		var fetchArgs []string
		if partialClone {
			fetchArgs = append(fetchArgs, "--filter=blob:none")
		}
		ref := fmt.Sprintf("pull/%d/head", prRef.Number)
		if prRef.SHA != "" {
			ref = prRef.SHA
		}
		if prRef.Ref != "" {
			ref = prRef.Ref
		}
		fetchArgs = append(fetchArgs, g.repositoryURI, ref)
		commands = append(commands, g.gitFetch(fetchArgs...))
		var prCheckout string
		if prRef.SHA != "" {
			prCheckout = prRef.SHA
		} else {
			prCheckout = "FETCH_HEAD"
		}
		if partialClone {
			// Works around a regression in git 2.54 and later: git merge can ask
			// the server for a blob it just wrote, which fails the merge. Writing
			// those blobs first in a separate process avoids that. git merge
			// reports any real problem, so this step's result is ignored. Remove
			// this once clonerefs ships a fixed git.
			// https://lore.kernel.org/git/yrjh1p92qc7w.fsf@pohly-mobl1.fritz.box/
			commands = append(commands, bestEffortCommand{g.gitCommand("merge-tree", "--write-tree", "HEAD", prCheckout)})
		}
		fakeTimestamp++
		mergeArgs := []string{"merge", "--no-ff"}
		if partialClone {
			// Avoid a post-commit promisor fetch for out-of-cone diffstat blobs
			// in sparse/partial clones, which can fail after HEAD has advanced
			// while MERGE_HEAD is still on disk.
			mergeArgs = append(mergeArgs, "--no-stat")
		}
		mergeArgs = append(mergeArgs, prCheckout)
		gitMergeCommand := g.gitCommand(mergeArgs...)
		gitMergeCommand.env = append(gitMergeCommand.env, gitTimestampEnvs(fakeTimestamp)...)
		if partialClone {
			commands = append(commands, g.gitPromisorRetry(gitMergeCommand, retryRecoveryMerge))
		} else {
			commands = append(commands, gitMergeCommand)
		}
	}

	if !refs.SkipSubmodules {
		commands = append(commands, g.gitCommand("submodule", "update", "--init", "--recursive"))
	}

	return commands
}

type retryCommand struct {
	runnable
	retries []time.Duration
}

func (rc retryCommand) run() (string, string, error) {
	cmd, out, err := rc.runnable.run()
	if err == nil {
		return cmd, out, err
	}
	for _, dur := range rc.retries {
		logrus.WithError(err).WithFields(logrus.Fields{
			"sleep":   dur,
			"command": cmd,
		}).Info("Retrying after sleep")
		time.Sleep(dur)
		cmd, out, err = rc.runnable.run()
		if err == nil {
			break
		}
	}
	return cmd, out, err
}

type retryRecoveryMode int

const (
	retryRecoveryCheckout retryRecoveryMode = iota
	retryRecoveryMerge
)

var promisorFetchErrorPattern = regexp.MustCompile(`(?i)fatal: could not fetch [0-9a-f]+ from promisor remote`)

// promisorRetryCommand retries partial-clone commands that fail during a lazy
// promisor remote fetch, restoring git repository state before each retry.
type promisorRetryCommand struct {
	runnable
	retries  []time.Duration
	dir      string
	env      []string
	recovery retryRecoveryMode
}

func (c promisorRetryCommand) git(args ...string) cloneCommand {
	return cloneCommand{
		dir:     c.dir,
		env:     c.env,
		command: "git",
		args:    args,
	}
}

func (c promisorRetryCommand) run() (string, string, error) {
	var (
		preHEAD    string
		hasPreHEAD bool
		preSymRef  string
	)
	if _, headOut, headErr := c.git("rev-parse", "--verify", "HEAD").run(); headErr == nil {
		preHEAD = strings.TrimSpace(headOut)
		hasPreHEAD = preHEAD != ""
	} else if c.recovery == retryRecoveryCheckout {
		// Initial checkout runs on an unborn HEAD; record its symbolic ref so
		// we can restore unborn state if checkout partially mutated HEAD.
		if _, symOut, symErr := c.git("symbolic-ref", "HEAD").run(); symErr == nil {
			preSymRef = strings.TrimSpace(symOut)
		}
	}

	cmd, out, err := c.runnable.run()
	if err == nil || !isRetryablePromisorFetchError(out) {
		return cmd, out, err
	}

	for _, dur := range c.retries {
		if recErr := c.recoverState(preHEAD, hasPreHEAD, preSymRef); recErr != nil {
			logrus.WithError(recErr).WithField("command", cmd).Warn("Failed to recover git state before retry; aborting retries")
			return cmd, out, err
		}
		logrus.WithError(err).WithFields(logrus.Fields{
			"sleep":   dur,
			"command": cmd,
		}).Info("Retrying after promisor fetch failure")
		time.Sleep(dur)

		cmd, out, err = c.runnable.run()
		if err == nil || !isRetryablePromisorFetchError(out) {
			return cmd, out, err
		}
	}
	return cmd, out, err
}

func (c promisorRetryCommand) recoverState(preHEAD string, hasPreHEAD bool, preSymRef string) error {
	switch c.recovery {
	case retryRecoveryMerge:
		if !hasPreHEAD {
			return fmt.Errorf("cannot recover merge state: pre-merge HEAD is unknown")
		}
		// Reset to the SHA recorded before the merge rather than HEAD:
		// - restores files already unlinked by an early failed merge
		// - clears MERGE_HEAD/MERGE_MSG from a partially completed merge
		// - rewinds HEAD if the merge commit was already written
		if _, out, err := c.git("reset", "--hard", preHEAD).run(); err != nil {
			return fmt.Errorf("git reset --hard %s: %w (output: %s)", preHEAD, err, out)
		}
		if _, out, err := c.git("clean", "-ffdx").run(); err != nil {
			return fmt.Errorf("git clean -ffdx: %w (output: %s)", err, out)
		}
		return nil

	case retryRecoveryCheckout:
		if hasPreHEAD {
			if _, out, err := c.git("reset", "--hard", preHEAD).run(); err != nil {
				return fmt.Errorf("git reset --hard %s: %w (output: %s)", preHEAD, err, out)
			}
			if _, out, err := c.git("clean", "-ffdx").run(); err != nil {
				return fmt.Errorf("git clean -ffdx: %w (output: %s)", err, out)
			}
			return nil
		}
		// Unborn HEAD recovery for the initial base checkout after git init/fetch.
		if _, _, postHeadErr := c.git("rev-parse", "--verify", "HEAD").run(); postHeadErr == nil {
			if preSymRef == "" {
				return fmt.Errorf("cannot restore unborn HEAD after partial checkout")
			}
			if _, out, err := c.git("symbolic-ref", "HEAD", preSymRef).run(); err != nil {
				return fmt.Errorf("git symbolic-ref HEAD %s: %w (output: %s)", preSymRef, err, out)
			}
		}
		if _, out, err := c.git("read-tree", "--empty").run(); err != nil {
			return fmt.Errorf("git read-tree --empty: %w (output: %s)", err, out)
		}
		if _, out, err := c.git("clean", "-ffdx").run(); err != nil {
			return fmt.Errorf("git clean -ffdx: %w (output: %s)", err, out)
		}
		return nil

	default:
		return fmt.Errorf("unknown retry recovery mode: %d", c.recovery)
	}
}

func isRetryablePromisorFetchError(output string) bool {
	if !promisorFetchErrorPattern.MatchString(output) {
		return false
	}

	// Do not retry deterministic remote rejections (such as git 2.54 "not our
	// ref" or auth/404 failures) even though git also logs the promisor line.
	lower := strings.ToLower(output)
	nonTransientMarkers := []string{
		"not our ref",
		"authentication failed",
		"could not read username",
		"repository not found",
		"permission denied",
		"returned error: 401",
		"returned error: 403",
		"returned error: 404",
	}
	for _, marker := range nonTransientMarkers {
		if strings.Contains(lower, marker) {
			return false
		}
	}
	return true
}

// bestEffortCommand runs a command whose failure must not fail the clone. Its
// output stays out of the clone record, and is only logged if it fails.
type bestEffortCommand struct {
	runnable
}

func (c bestEffortCommand) run() (string, string, error) {
	cmd, out, err := c.runnable.run()
	if err != nil {
		logrus.WithError(err).WithFields(logrus.Fields{
			"command": cmd,
			"output":  out,
		}).Info("Ignoring failure of best-effort command")
	}
	return cmd, "", nil
}

type cloneCommand struct {
	dir     string
	env     []string
	command string
	args    []string
}

func (c cloneCommand) run() (string, string, error) {
	var output bytes.Buffer
	cmd := exec.Command(c.command, c.args...)
	cmd.Dir = c.dir
	cmd.Env = append(cmd.Env, c.env...)
	cmd.Stdout = &output
	cmd.Stderr = &output
	err := cmd.Run()
	return c.String(), output.String(), err
}

func (c cloneCommand) String() string {
	return fmt.Sprintf("PWD=%s %s %s %s", c.dir, strings.Join(c.env, " "), c.command, strings.Join(c.args, " "))
}
