/*
Copyright 2019 The Kubernetes Authors.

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

package git

import (
	"net/url"
	"os/exec"
	"regexp"
	"strings"

	"github.com/sirupsen/logrus"
)

// executor knows how to execute Git commands
type executor interface {
	Run(args ...string) ([]byte, error)
}

// Censor censors content to remove secrets
type Censor func(content []byte) []byte

// Match URLs within command arguments and Git diagnostics. Allow a single quote
// in userinfo, but stop at a single quote following the URL.
var embeddedHTTPURL = regexp.MustCompile(`(?i)https?://(?:[^/[:space:]<>"@]+@)?[^[:space:]<>"']+`)

// Fallback for malformed HTTP URLs where net/url cannot parse userinfo.
var credentialURLRegex = regexp.MustCompile(`(?i)(https?://[^:/@\s]+:)[^@\s]+(@[^/\s:]+(?::[0-9]+)?)`)

// censorURLCredentials replaces passwords and HTTP tokens in URLs with "xxxxx".
func censorURLCredentials(s string) string {
	if !strings.ContainsAny(s, " \t\r\n") {
		if u, err := url.Parse(s); err == nil && u.Host != "" {
			return redactURL(s, u)
		}
	}

	return embeddedHTTPURL.ReplaceAllStringFunc(s, func(raw string) string {
		if u, err := url.Parse(raw); err == nil {
			return redactURL(raw, u)
		}
		return credentialURLRegex.ReplaceAllString(raw, "${1}xxxxx${2}")
	})
}

func redactURL(raw string, u *url.URL) string {
	changed := false
	if u.Scheme == "http" || u.Scheme == "https" {
		if u.User != nil {
			// Some Git servers accept a token in place of a username.
			password, hasPassword := u.User.Password()
			username := u.User.Username()
			if !hasPassword {
				u.User = url.User("xxxxx")
				changed = true
			} else if password == "" || strings.HasPrefix(username, "ghp_") || strings.HasPrefix(username, "github_pat_") {
				u.User = url.UserPassword("xxxxx", password)
				changed = true
			}
		}
		if u.RawQuery != "" {
			query := strings.Split(u.RawQuery, "&")
			for i, field := range query {
				key, value, _ := strings.Cut(field, "=")
				decodedKey, err := url.QueryUnescape(key)
				if err == nil && value != "" && (strings.EqualFold(decodedKey, "token") || strings.EqualFold(decodedKey, "access_token")) {
					query[i] = key + "=xxxxx"
					changed = true
				}
			}
			u.RawQuery = strings.Join(query, "&")
		}
	}
	if _, hasPassword := u.User.Password(); hasPassword || changed {
		return u.Redacted()
	}
	return raw
}

func NewCensoringExecutor(dir string, censor Censor, logger *logrus.Entry) (executor, error) {
	g, err := exec.LookPath("git")
	if err != nil {
		return nil, err
	}
	return &censoringExecutor{
		logger: logger.WithField("client", "git"),
		dir:    dir,
		git:    g,
		censor: censor,
		execute: func(dir, command string, args ...string) ([]byte, error) {
			// gc.autoDetach=false prevents git gc --auto from forking a detached
			// background process, which would become a zombie when running as PID 1.
			c := exec.Command(command, append([]string{"-c", "gc.autoDetach=false"}, args...)...)
			c.Dir = dir
			return c.CombinedOutput()
		},
	}, nil
}

type censoringExecutor struct {
	// logger will be used to log git operations
	logger *logrus.Entry
	// dir is the location of this repo.
	dir string
	// git is the path to the git binary.
	git string
	// censor removes sensitive data from output
	censor Censor
	// execute executes a command
	execute func(dir, command string, args ...string) ([]byte, error)
}

func (e *censoringExecutor) Run(args ...string) ([]byte, error) {
	censoredArgs := make([]string, len(args))
	for i, arg := range args {
		censoredArgs[i] = censorURLCredentials(arg)
	}

	logger := e.logger.WithField("args", strings.Join(censoredArgs, " "))

	// Execute with the original arguments
	b, err := e.execute(e.dir, e.git, args...)
	b = e.censor(b)
	if err != nil {
		// Git diagnostics can repeat URLs whose credentials were never registered.
		b = []byte(censorURLCredentials(string(b)))
		logger.WithError(err).WithField("output", string(b)).Debug("Running command failed.")
	} else {
		logger.Debug("Running command succeeded.")
	}
	return b, err
}
