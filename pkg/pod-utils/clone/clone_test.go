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
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	prowapi "sigs.k8s.io/prow/pkg/apis/prowjobs/v1"
	"sigs.k8s.io/prow/pkg/git/localgit"

	"github.com/google/go-cmp/cmp"
)

func TestPathForRefs(t *testing.T) {
	var testCases = []struct {
		name     string
		refs     prowapi.Refs
		expected string
	}{
		{
			name: "literal override",
			refs: prowapi.Refs{
				PathAlias: "alias",
			},
			expected: "base/src/alias",
		},
		{
			name: "default generated",
			refs: prowapi.Refs{
				Org:  "org",
				Repo: "repo",
			},
			expected: "base/src/github.com/org/repo",
		},
	}

	for _, testCase := range testCases {
		if actual, expected := PathForRefs("base", testCase.refs), testCase.expected; actual != expected {
			t.Errorf("%s: expected path %q, got %q", testCase.name, expected, actual)
		}
	}
}

func TestCommandsForRefs(t *testing.T) {
	fakeTimestamp := 100200300
	var testCases = []struct {
		name                                       string
		refs                                       prowapi.Refs
		dir, gitUserName, gitUserEmail, cookiePath string
		env                                        []string
		expectedBase                               []runnable
		expectedPull                               []runnable
		authUser                                   string
		authToken                                  string
	}{
		{
			name: "simplest case, minimal refs",
			refs: prowapi.Refs{
				Org:     "org",
				Repo:    "repo",
				BaseRef: "master",
			},
			dir: "/go",
			expectedBase: []runnable{
				cloneCommand{dir: "/", command: "mkdir", args: []string{"-p", "/go/src/github.com/org/repo"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"init"}},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "--tags", "--prune"}},
					fetchRetries,
				},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "master"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"branch", "--force", "master", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "master"}},
			},
			expectedPull: []runnable{
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"submodule", "update", "--init", "--recursive"}},
			},
		},
		{
			name: "simple case, root dir",
			refs: prowapi.Refs{
				Org:     "org",
				Repo:    "repo",
				BaseRef: "master",
			},
			dir: "/",
			expectedBase: []runnable{
				cloneCommand{dir: "/", command: "mkdir", args: []string{"-p", "/src/github.com/org/repo"}},
				cloneCommand{dir: "/src/github.com/org/repo", command: "git", args: []string{"init"}},
				retryCommand{
					cloneCommand{dir: "/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "--tags", "--prune"}},
					fetchRetries,
				},
				retryCommand{
					cloneCommand{dir: "/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "master"}},
					fetchRetries,
				},
				cloneCommand{dir: "/src/github.com/org/repo", command: "git", args: []string{"checkout", "FETCH_HEAD"}},
				cloneCommand{dir: "/src/github.com/org/repo", command: "git", args: []string{"branch", "--force", "master", "FETCH_HEAD"}},
				cloneCommand{dir: "/src/github.com/org/repo", command: "git", args: []string{"checkout", "master"}},
			},
			expectedPull: []runnable{
				cloneCommand{dir: "/src/github.com/org/repo", command: "git", args: []string{"submodule", "update", "--init", "--recursive"}},
			},
		},
		{
			name: "minimal refs with git user name",
			refs: prowapi.Refs{
				Org:     "org",
				Repo:    "repo",
				BaseRef: "master",
			},
			gitUserName: "user",
			dir:         "/go",
			expectedBase: []runnable{
				cloneCommand{dir: "/", command: "mkdir", args: []string{"-p", "/go/src/github.com/org/repo"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"init"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"config", "user.name", "user"}},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "--tags", "--prune"}},
					fetchRetries,
				},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "master"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"branch", "--force", "master", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "master"}},
			},
			expectedPull: []runnable{
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"submodule", "update", "--init", "--recursive"}},
			},
		},
		{
			name: "minimal refs with git user email",
			refs: prowapi.Refs{
				Org:     "org",
				Repo:    "repo",
				BaseRef: "master",
			},
			gitUserEmail: "user@go.com",
			dir:          "/go",
			expectedBase: []runnable{
				cloneCommand{dir: "/", command: "mkdir", args: []string{"-p", "/go/src/github.com/org/repo"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"init"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"config", "user.email", "user@go.com"}},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "--tags", "--prune"}},
					fetchRetries,
				},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "master"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"branch", "--force", "master", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "master"}},
			},
			expectedPull: []runnable{
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"submodule", "update", "--init", "--recursive"}},
			},
		},
		{
			name: "minimal refs with http cookie file (skip submodules)",
			refs: prowapi.Refs{
				Org:            "org",
				Repo:           "repo",
				BaseRef:        "master",
				SkipSubmodules: true,
			},
			cookiePath: "/cookie.txt",
			dir:        "/go",
			expectedBase: []runnable{
				cloneCommand{dir: "/", command: "mkdir", args: []string{"-p", "/go/src/github.com/org/repo"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"init"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"config", "http.cookiefile", "/cookie.txt"}},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "--tags", "--prune"}},
					fetchRetries,
				},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "master"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"branch", "--force", "master", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "master"}},
			},
		},
		{
			name: "minimal refs with http cookie file",
			refs: prowapi.Refs{
				Org:     "org",
				Repo:    "repo",
				BaseRef: "master",
			},
			cookiePath: "/cookie.txt",
			dir:        "/go",
			expectedBase: []runnable{
				cloneCommand{dir: "/", command: "mkdir", args: []string{"-p", "/go/src/github.com/org/repo"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"init"}},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "--tags", "--prune"}},
					fetchRetries,
				},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "master"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"branch", "--force", "master", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "master"}},
			},
			expectedPull: []runnable{
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"submodule", "update", "--init", "--recursive"}},
			},
		},
		{
			name: "minimal refs with no submodules",
			refs: prowapi.Refs{
				Org:            "org",
				Repo:           "repo",
				BaseRef:        "master",
				SkipSubmodules: true,
			},
			dir: "/go",
			expectedBase: []runnable{
				cloneCommand{dir: "/", command: "mkdir", args: []string{"-p", "/go/src/github.com/org/repo"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"init"}},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "--tags", "--prune"}},
					fetchRetries,
				},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "master"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"branch", "--force", "master", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "master"}},
			},
			expectedPull: nil,
		},
		{
			name:      "minimal refs with oauth token",
			authToken: "12345678",
			refs: prowapi.Refs{
				Org:     "org",
				Repo:    "repo",
				BaseRef: "master",
			},
			dir: "/go",
			expectedBase: []runnable{
				cloneCommand{dir: "/", command: "mkdir", args: []string{"-p", "/go/src/github.com/org/repo"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"init"}},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://12345678:x-oauth-basic@github.com/org/repo.git", "--tags", "--prune"}},
					fetchRetries,
				},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://12345678:x-oauth-basic@github.com/org/repo.git", "master"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"branch", "--force", "master", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "master"}},
			},
			expectedPull: []runnable{
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"submodule", "update", "--init", "--recursive"}},
			},
		},
		{
			name:      "minimal refs with GitHub App user and token",
			authUser:  "x-access-token",
			authToken: "xxxxx",
			refs: prowapi.Refs{
				Org:     "org",
				Repo:    "repo",
				BaseRef: "master",
			},
			dir: "/go",
			expectedBase: []runnable{
				cloneCommand{dir: "/", command: "mkdir", args: []string{"-p", "/go/src/github.com/org/repo"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"init"}},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://x-access-token:xxxxx@github.com/org/repo.git", "--tags", "--prune"}},
					fetchRetries,
				},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://x-access-token:xxxxx@github.com/org/repo.git", "master"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"branch", "--force", "master", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "master"}},
			},
			expectedPull: []runnable{
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"submodule", "update", "--init", "--recursive"}},
			},
		},
		{
			name:      "minimal refs with GitHub App user and token and clone URI override",
			authUser:  "x-access-token",
			authToken: "xxxxx",
			refs: prowapi.Refs{
				Org:      "org",
				Repo:     "repo",
				BaseRef:  "master",
				CloneURI: "git@github.com:owner/repo",
			},
			dir: "/go",
			expectedBase: []runnable{
				cloneCommand{dir: "/", command: "mkdir", args: []string{"-p", "/go/src/github.com/org/repo"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"init"}},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "git@github.com:owner/repo", "--tags", "--prune"}},
					fetchRetries,
				},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "git@github.com:owner/repo", "master"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"branch", "--force", "master", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "master"}},
			},
			expectedPull: []runnable{
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"submodule", "update", "--init", "--recursive"}},
			},
		},
		{
			name: "refs with clone URI override",
			refs: prowapi.Refs{
				Org:      "org",
				Repo:     "repo",
				BaseRef:  "master",
				CloneURI: "internet.com",
			},
			dir: "/go",
			expectedBase: []runnable{
				cloneCommand{dir: "/", command: "mkdir", args: []string{"-p", "/go/src/github.com/org/repo"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"init"}},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "internet.com", "--tags", "--prune"}},
					fetchRetries,
				},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "internet.com", "master"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"branch", "--force", "master", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "master"}},
			},
			expectedPull: []runnable{
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"submodule", "update", "--init", "--recursive"}},
			},
		},
		{
			name:      "refs with clone URI override and oauth token specified",
			authToken: "12345678",
			refs: prowapi.Refs{
				Org:      "org",
				Repo:     "repo",
				BaseRef:  "master",
				CloneURI: "https://internet.com",
			},
			dir: "/go",
			expectedBase: []runnable{
				cloneCommand{dir: "/", command: "mkdir", args: []string{"-p", "/go/src/github.com/org/repo"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"init"}},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://12345678:x-oauth-basic@internet.com", "--tags", "--prune"}},
					fetchRetries,
				},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://12345678:x-oauth-basic@internet.com", "master"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"branch", "--force", "master", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "master"}},
			},
			expectedPull: []runnable{
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"submodule", "update", "--init", "--recursive"}},
			},
		},
		{
			name: "refs with path alias",
			refs: prowapi.Refs{
				Org:       "org",
				Repo:      "repo",
				BaseRef:   "master",
				PathAlias: "my/favorite/dir",
				RepoLink:  "https://github.com/org/repo",
			},
			dir: "/go",
			expectedBase: []runnable{
				cloneCommand{dir: "/", command: "mkdir", args: []string{"-p", "/go/src/my/favorite/dir"}},
				cloneCommand{dir: "/go/src/my/favorite/dir", command: "git", args: []string{"init"}},
				retryCommand{
					cloneCommand{dir: "/go/src/my/favorite/dir", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "--tags", "--prune"}},
					fetchRetries,
				},
				retryCommand{
					cloneCommand{dir: "/go/src/my/favorite/dir", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "master"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/my/favorite/dir", command: "git", args: []string{"checkout", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/my/favorite/dir", command: "git", args: []string{"branch", "--force", "master", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/my/favorite/dir", command: "git", args: []string{"checkout", "master"}},
			},
			expectedPull: []runnable{
				cloneCommand{dir: "/go/src/my/favorite/dir", command: "git", args: []string{"submodule", "update", "--init", "--recursive"}},
			},
		},
		{
			name: "refs with specific base sha",
			refs: prowapi.Refs{
				Org:     "org",
				Repo:    "repo",
				BaseRef: "master",
				BaseSHA: "abcdef",
			},
			dir: "/go",
			expectedBase: []runnable{
				cloneCommand{dir: "/", command: "mkdir", args: []string{"-p", "/go/src/github.com/org/repo"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"init"}},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "--tags", "--prune"}},
					fetchRetries,
				},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "abcdef"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "abcdef"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"branch", "--force", "master", "abcdef"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "master"}},
			},
			expectedPull: []runnable{
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"submodule", "update", "--init", "--recursive"}},
			},
		},
		{
			name: "refs with simple pr ref",
			refs: prowapi.Refs{
				Org:     "org",
				Repo:    "repo",
				BaseRef: "master",
				Pulls: []prowapi.Pull{
					{Number: 1},
				},
			},
			dir: "/go",
			expectedBase: []runnable{
				cloneCommand{dir: "/", command: "mkdir", args: []string{"-p", "/go/src/github.com/org/repo"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"init"}},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "--tags", "--prune"}},
					fetchRetries,
				},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "master"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"branch", "--force", "master", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "master"}},
			},
			expectedPull: []runnable{
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "pull/1/head"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"merge", "--no-ff", "FETCH_HEAD"}, env: gitTimestampEnvs(fakeTimestamp + 1)},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"submodule", "update", "--init", "--recursive"}},
			},
		},
		{
			name: "refs with simple pr ref, sha takes precedence over virtual pull ref",
			refs: prowapi.Refs{
				Org:     "org",
				Repo:    "repo",
				BaseRef: "master",
				Pulls: []prowapi.Pull{
					{Number: 1, SHA: "pull-1-sha"},
				},
			},
			dir: "/go",
			expectedBase: []runnable{
				cloneCommand{dir: "/", command: "mkdir", args: []string{"-p", "/go/src/github.com/org/repo"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"init"}},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "--tags", "--prune"}},
					fetchRetries,
				},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "master"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"branch", "--force", "master", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "master"}},
			},
			expectedPull: []runnable{
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "pull-1-sha"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"merge", "--no-ff", "pull-1-sha"}, env: gitTimestampEnvs(fakeTimestamp + 1)},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"submodule", "update", "--init", "--recursive"}},
			},
		},
		{
			name: "refs with pr ref override",
			refs: prowapi.Refs{
				Org:     "org",
				Repo:    "repo",
				BaseRef: "master",
				Pulls: []prowapi.Pull{
					{Number: 1, Ref: "pull-me"},
				},
			},
			dir: "/go",
			expectedBase: []runnable{
				cloneCommand{dir: "/", command: "mkdir", args: []string{"-p", "/go/src/github.com/org/repo"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"init"}},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "--tags", "--prune"}},
					fetchRetries,
				},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "master"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"branch", "--force", "master", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "master"}},
			},
			expectedPull: []runnable{
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "pull-me"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"merge", "--no-ff", "FETCH_HEAD"}, env: gitTimestampEnvs(fakeTimestamp + 1)},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"submodule", "update", "--init", "--recursive"}},
			},
		},
		{
			name: "blobless refs with pr ref override",
			refs: prowapi.Refs{
				Org:     "org",
				Repo:    "repo",
				BaseRef: "master",
				Pulls: []prowapi.Pull{
					{Number: 1, Ref: "pull-me"},
				},
				BloblessFetch: new(true),
			},
			dir: "/go",
			expectedBase: []runnable{
				cloneCommand{dir: "/", command: "mkdir", args: []string{"-p", "/go/src/github.com/org/repo"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"init"}},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "--filter=blob:none", "https://github.com/org/repo.git", "--tags", "--prune"}},
					fetchRetries,
				},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "--filter=blob:none", "https://github.com/org/repo.git", "master"}},
					fetchRetries,
				},
				promisorRetryCommand{
					runnable: cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "FETCH_HEAD"}},
					retries:  promisorFetchRetries,
					dir:      "/go/src/github.com/org/repo",
					recovery: retryRecoveryCheckout,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"branch", "--force", "master", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "master"}},
			},
			expectedPull: []runnable{
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "--filter=blob:none", "https://github.com/org/repo.git", "pull-me"}},
					fetchRetries,
				},
				bestEffortCommand{cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"merge-tree", "--write-tree", "HEAD", "FETCH_HEAD"}}},
				promisorRetryCommand{
					runnable: cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"merge", "--no-ff", "--no-stat", "FETCH_HEAD"}, env: gitTimestampEnvs(fakeTimestamp + 1)},
					retries:  promisorFetchRetries,
					dir:      "/go/src/github.com/org/repo",
					recovery: retryRecoveryMerge,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"submodule", "update", "--init", "--recursive"}},
			},
		},
		{
			name: "sparse checkout single dir",
			refs: prowapi.Refs{
				Org:                 "org",
				Repo:                "repo",
				BaseRef:             "master",
				SparseCheckoutFiles: []string{"pkg/operator"},
			},
			dir: "/go",
			expectedBase: []runnable{
				cloneCommand{dir: "/", command: "mkdir", args: []string{"-p", "/go/src/github.com/org/repo"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"init"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"sparse-checkout", "init"}},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "--filter=blob:none", "--no-tags", "https://github.com/org/repo.git", "master"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"sparse-checkout", "set", "pkg/operator"}},
				promisorRetryCommand{
					runnable: cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "FETCH_HEAD"}},
					retries:  promisorFetchRetries,
					dir:      "/go/src/github.com/org/repo",
					recovery: retryRecoveryCheckout,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"branch", "--force", "master", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "master"}},
			},
			expectedPull: []runnable{
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"submodule", "update", "--init", "--recursive"}},
			},
		},
		{
			name: "sparse checkout multiple dirs",
			refs: prowapi.Refs{
				Org:                 "org",
				Repo:                "repo",
				BaseRef:             "master",
				SparseCheckoutFiles: []string{"Dockerfile", "Makefile"},
			},
			dir: "/go",
			expectedBase: []runnable{
				cloneCommand{dir: "/", command: "mkdir", args: []string{"-p", "/go/src/github.com/org/repo"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"init"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"sparse-checkout", "init"}},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "--filter=blob:none", "--no-tags", "https://github.com/org/repo.git", "master"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"sparse-checkout", "set", "Dockerfile", "Makefile"}},
				promisorRetryCommand{
					runnable: cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "FETCH_HEAD"}},
					retries:  promisorFetchRetries,
					dir:      "/go/src/github.com/org/repo",
					recovery: retryRecoveryCheckout,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"branch", "--force", "master", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "master"}},
			},
			expectedPull: []runnable{
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"submodule", "update", "--init", "--recursive"}},
			},
		},
		{
			name: "sparse checkout with pr ref",
			refs: prowapi.Refs{
				Org:                 "org",
				Repo:                "repo",
				BaseRef:             "master",
				BaseSHA:             "base-sha",
				SparseCheckoutFiles: []string{"images/ci-operator/Dockerfile"},
				Pulls: []prowapi.Pull{
					{Number: 1, SHA: "pull-sha"},
				},
			},
			dir: "/go",
			expectedBase: []runnable{
				cloneCommand{dir: "/", command: "mkdir", args: []string{"-p", "/go/src/github.com/org/repo"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"init"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"sparse-checkout", "init"}},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "--filter=blob:none", "--no-tags", "https://github.com/org/repo.git", "base-sha"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"sparse-checkout", "set", "images/ci-operator/Dockerfile"}},
				promisorRetryCommand{
					runnable: cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "base-sha"}},
					retries:  promisorFetchRetries,
					dir:      "/go/src/github.com/org/repo",
					recovery: retryRecoveryCheckout,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"branch", "--force", "master", "base-sha"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "master"}},
			},
			expectedPull: []runnable{
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "--filter=blob:none", "https://github.com/org/repo.git", "pull-sha"}},
					fetchRetries,
				},
				bestEffortCommand{cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"merge-tree", "--write-tree", "HEAD", "pull-sha"}}},
				promisorRetryCommand{
					runnable: cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"merge", "--no-ff", "--no-stat", "pull-sha"}, env: gitTimestampEnvs(fakeTimestamp + 1)},
					retries:  promisorFetchRetries,
					dir:      "/go/src/github.com/org/repo",
					recovery: retryRecoveryMerge,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"submodule", "update", "--init", "--recursive"}},
			},
		},
		{
			name: "refs with pr ref with specific sha",
			refs: prowapi.Refs{
				Org:     "org",
				Repo:    "repo",
				BaseRef: "master",
				Pulls: []prowapi.Pull{
					{Number: 1, SHA: "abcdef"},
				},
			},
			dir: "/go",
			expectedBase: []runnable{
				cloneCommand{dir: "/", command: "mkdir", args: []string{"-p", "/go/src/github.com/org/repo"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"init"}},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "--tags", "--prune"}},
					fetchRetries,
				},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "master"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"branch", "--force", "master", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "master"}},
			},
			expectedPull: []runnable{
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "abcdef"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"merge", "--no-ff", "abcdef"}, env: gitTimestampEnvs(fakeTimestamp + 1)},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"submodule", "update", "--init", "--recursive"}},
			},
		},
		{
			name: "refs with multiple simple pr refs",
			refs: prowapi.Refs{
				Org:     "org",
				Repo:    "repo",
				BaseRef: "master",
				Pulls: []prowapi.Pull{
					{Number: 1},
					{Number: 2},
				},
			},
			dir: "/go",
			expectedBase: []runnable{
				cloneCommand{dir: "/", command: "mkdir", args: []string{"-p", "/go/src/github.com/org/repo"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"init"}},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "--tags", "--prune"}},
					fetchRetries,
				},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "master"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"branch", "--force", "master", "FETCH_HEAD"}},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"checkout", "master"}},
			},
			expectedPull: []runnable{
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "pull/1/head"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"merge", "--no-ff", "FETCH_HEAD"}, env: gitTimestampEnvs(fakeTimestamp + 1)},
				retryCommand{
					cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"fetch", "https://github.com/org/repo.git", "pull/2/head"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"merge", "--no-ff", "FETCH_HEAD"}, env: gitTimestampEnvs(fakeTimestamp + 2)},
				cloneCommand{dir: "/go/src/github.com/org/repo", command: "git", args: []string{"submodule", "update", "--init", "--recursive"}},
			},
		},
		{
			name: "refs with repo link",
			refs: prowapi.Refs{
				Org:      "org",
				Repo:     "repo",
				BaseRef:  "master",
				BaseSHA:  "abcdef",
				RepoLink: "https://github.enterprise.com/org/repo",
			},
			dir: "/go",
			expectedBase: []runnable{
				cloneCommand{dir: "/", command: "mkdir", args: []string{"-p", "/go/src/github.enterprise.com/org/repo"}},
				cloneCommand{dir: "/go/src/github.enterprise.com/org/repo", command: "git", args: []string{"init"}},
				retryCommand{
					cloneCommand{dir: "/go/src/github.enterprise.com/org/repo", command: "git", args: []string{"fetch", "https://github.enterprise.com/org/repo.git", "--tags", "--prune"}},
					fetchRetries,
				},
				retryCommand{
					cloneCommand{dir: "/go/src/github.enterprise.com/org/repo", command: "git", args: []string{"fetch", "https://github.enterprise.com/org/repo.git", "abcdef"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/github.enterprise.com/org/repo", command: "git", args: []string{"checkout", "abcdef"}},
				cloneCommand{dir: "/go/src/github.enterprise.com/org/repo", command: "git", args: []string{"branch", "--force", "master", "abcdef"}},
				cloneCommand{dir: "/go/src/github.enterprise.com/org/repo", command: "git", args: []string{"checkout", "master"}},
			},
			expectedPull: []runnable{
				cloneCommand{dir: "/go/src/github.enterprise.com/org/repo", command: "git", args: []string{"submodule", "update", "--init", "--recursive"}},
			},
		},
		{
			name: "support fetching repo with multiple heads",
			refs: prowapi.Refs{
				Org:           "org",
				Repo:          "repo",
				BaseRef:       "master",
				BaseSHA:       "abcdef",
				RepoLink:      "https://github.enterprise.com/org/repo",
				SkipFetchHead: true, // no single HEAD
			},
			dir: "/go",
			expectedBase: []runnable{
				cloneCommand{dir: "/", command: "mkdir", args: []string{"-p", "/go/src/github.enterprise.com/org/repo"}},
				cloneCommand{dir: "/go/src/github.enterprise.com/org/repo", command: "git", args: []string{"init"}},
				retryCommand{
					cloneCommand{dir: "/go/src/github.enterprise.com/org/repo", command: "git", args: []string{"fetch", "https://github.enterprise.com/org/repo.git", "abcdef"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/github.enterprise.com/org/repo", command: "git", args: []string{"checkout", "abcdef"}},
				cloneCommand{dir: "/go/src/github.enterprise.com/org/repo", command: "git", args: []string{"branch", "--force", "master", "abcdef"}},
				cloneCommand{dir: "/go/src/github.enterprise.com/org/repo", command: "git", args: []string{"checkout", "master"}},
			},
			expectedPull: []runnable{
				cloneCommand{dir: "/go/src/github.enterprise.com/org/repo", command: "git", args: []string{"submodule", "update", "--init", "--recursive"}},
			},
		},
		{
			name: "support shallow fetching repo with multiple heads",
			refs: prowapi.Refs{
				Org:           "org",
				Repo:          "repo",
				BaseRef:       "master",
				BaseSHA:       "abcdef",
				RepoLink:      "https://github.enterprise.com/org/repo",
				SkipFetchHead: true, // no single HEAD
				CloneDepth:    2,
			},
			dir: "/go",
			expectedBase: []runnable{
				cloneCommand{dir: "/", command: "mkdir", args: []string{"-p", "/go/src/github.enterprise.com/org/repo"}},
				cloneCommand{dir: "/go/src/github.enterprise.com/org/repo", command: "git", args: []string{"init"}},
				retryCommand{
					cloneCommand{dir: "/go/src/github.enterprise.com/org/repo", command: "git", args: []string{"fetch", "--depth", "2", "https://github.enterprise.com/org/repo.git", "abcdef"}},
					fetchRetries,
				},
				cloneCommand{dir: "/go/src/github.enterprise.com/org/repo", command: "git", args: []string{"checkout", "abcdef"}},
				cloneCommand{dir: "/go/src/github.enterprise.com/org/repo", command: "git", args: []string{"branch", "--force", "master", "abcdef"}},
				cloneCommand{dir: "/go/src/github.enterprise.com/org/repo", command: "git", args: []string{"checkout", "master"}},
			},
			expectedPull: []runnable{
				cloneCommand{dir: "/go/src/github.enterprise.com/org/repo", command: "git", args: []string{"submodule", "update", "--init", "--recursive"}},
			},
		},
	}

	allow := cmp.AllowUnexported(retryCommand{}, promisorRetryCommand{}, bestEffortCommand{}, cloneCommand{})
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			g := gitCtxForRefs(testCase.refs, testCase.dir, testCase.env, testCase.authUser, testCase.authToken)
			actualBase := g.commandsForBaseRef(testCase.refs, testCase.gitUserName, testCase.gitUserEmail, testCase.cookiePath)
			if diff := cmp.Diff(actualBase, testCase.expectedBase, allow); diff != "" {
				t.Errorf("commandsForBaseRef() got unexpected diff (-got, +want):\n%s", diff)
			}

			actualPull := g.commandsForPullRefs(testCase.refs, fakeTimestamp)
			if diff := cmp.Diff(actualPull, testCase.expectedPull, allow); diff != "" {
				t.Errorf("commandsForPullRefs() got unexpected diff (-got, +want):\n%s", diff)
			}
		})
	}
}

// TestRunMergesInPartialClone runs real git against a local server. Git 2.54 and
// later fail the merge by asking the server for the merged blob when two things
// hold: the merged blob shares its first OID byte with a blob the merge looked up
// earlier, which is what seed 9 achieves, and the same lazy fetch needs a blob
// that really is missing, which is what added.txt is for. Older git merges these
// either way, so the merge cases can only catch the bug on git 2.54 or later.
func TestRunMergesInPartialClone(t *testing.T) {
	const (
		org  = "org"
		repo = "repo"
		file = "outdir/file.txt"
	)
	content := func(first, last string) []byte {
		return fmt.Appendf(nil, "%s\nseed 9\nmiddle\nmiddle\n%s\n", first, last)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_DEFAULT_HASH", "sha1")

	testCases := []struct {
		name         string
		refs         prowapi.Refs
		pullByRef    bool
		prFirstLine  string
		wantConflict bool
	}{
		{
			name:        "blobless",
			refs:        prowapi.Refs{BloblessFetch: new(true)},
			prFirstLine: "first",
		},
		{
			name:        "blobless, pull by ref",
			refs:        prowapi.Refs{BloblessFetch: new(true)},
			pullByRef:   true,
			prFirstLine: "first",
		},
		{
			name:        "sparse checkout",
			refs:        prowapi.Refs{SparseCheckoutFiles: []string{"inside"}},
			prFirstLine: "first",
		},
		{
			name:         "conflict is reported by git merge",
			refs:         prowapi.Refs{BloblessFetch: new(true)},
			prFirstLine:  "conflicting",
			wantConflict: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			lg, c, err := localgit.NewV2()
			if err != nil {
				t.Fatalf("Making local git repo: %v", err)
			}
			defer func() {
				if err := lg.Clean(); err != nil {
					t.Errorf("Error cleaning LocalGit: %v", err)
				}
				if err := c.Clean(); err != nil {
					t.Errorf("Error cleaning Client: %v", err)
				}
			}()
			lg.InitialBranch = "main"
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			git := func(dir string, args ...string) string {
				t.Helper()
				cmd := exec.Command("git", args...)
				cmd.Dir = dir
				out, err := cmd.Output()
				check(err)
				return strings.TrimSpace(string(out))
			}

			check(lg.MakeFakeRepo(org, repo))
			server := filepath.Join(lg.Dir, org, repo)
			git(server, "config", "uploadpack.allowFilter", "true")
			git(server, "config", "uploadpack.allowAnySHA1InWant", "true")
			check(lg.AddCommit(org, repo, map[string][]byte{
				"inside/Dockerfile": []byte("FROM scratch\n"),
				file:                content("first", "last"),
			}))
			mergeBase := git(server, "rev-parse", "HEAD")
			check(lg.CheckoutNewBranch(org, repo, "pr"))
			check(lg.AddCommit(org, repo, map[string][]byte{
				"outdir/added.txt": []byte("added\n"),
				file:               content(testCase.prFirstLine, "theirs"),
			}))
			pull := prowapi.Pull{Number: 1, SHA: git(server, "rev-parse", "HEAD")}
			if testCase.pullByRef {
				pull = prowapi.Pull{Number: 1, Ref: "pr"}
			}
			check(lg.Checkout(org, repo, "main"))
			check(lg.AddCommit(org, repo, map[string][]byte{file: content("ours", "last")}))

			refs := testCase.refs
			refs.Org, refs.Repo = org, repo
			refs.BaseRef, refs.BaseSHA = "main", git(server, "rev-parse", "HEAD")
			refs.CloneURI = "file://" + server
			refs.SkipSubmodules = true
			refs.Pulls = []prowapi.Pull{pull}
			srcRoot := t.TempDir()
			record := Run(refs, srcRoot, "test", "test@test.test", "", nil, nil, nil)

			if testCase.wantConflict {
				last := record.Commands[len(record.Commands)-1]
				if !record.Failed || !strings.Contains(last.Command, "merge --no-ff") || !strings.Contains(last.Output, "CONFLICT") {
					t.Fatalf("expected git merge to report the conflict:\n%s", FormatRecord(record))
				}
				return
			}
			if record.Failed {
				t.Fatalf("clone failed:\n%s", FormatRecord(record))
			}
			clone := PathForRefs(srcRoot, refs)
			got := git(clone, "show", "HEAD:"+file) + "\n"
			if diff := cmp.Diff(got, string(content("ours", "theirs"))); diff != "" {
				t.Errorf("unexpected merge result (-got, +want):\n%s", diff)
			}
			merged, baseBlob := git(clone, "rev-parse", "HEAD:"+file), git(server, "rev-parse", mergeBase+":"+file)
			if merged[:2] != baseBlob[:2] {
				t.Errorf("fixture no longer triggers the bug: merged blob %s and merge-base blob %s have different first OID bytes", merged, baseBlob)
			}
		})
	}
}

func TestGitHeadTimestamp(t *testing.T) {
	fakeTimestamp := 987654321
	fakeGitDir, err := makeFakeGitRepo(t, fakeTimestamp)
	if err != nil {
		t.Errorf("error creating fake git dir: %v", err)
	}

	var testCases = []struct {
		name        string
		dir         string
		noPath      bool
		expected    int
		expectError bool
	}{
		{
			name:        "root - no git",
			dir:         "/",
			expected:    0,
			expectError: true,
		},
		{
			name:        "fake git repo",
			dir:         fakeGitDir,
			expected:    fakeTimestamp,
			expectError: false,
		},
		{
			name:        "fake git repo but no git binary",
			dir:         fakeGitDir,
			noPath:      true,
			expected:    0,
			expectError: true,
		},
	}
	origCwd, err := os.Getwd()
	if err != nil {
		t.Errorf("failed getting cwd: %v", err)
	}
	origPath := os.Getenv("PATH")
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			if err := os.Chdir(testCase.dir); err != nil {
				t.Errorf("%s: failed to chdir to %s: %v", testCase.name, testCase.dir, err)
			}
			if testCase.noPath {
				if err := os.Unsetenv("PATH"); err != nil {
					t.Errorf("%s: failed to unset PATH: %v", testCase.name, err)
				}
			}
			g := gitCtx{
				cloneDir: testCase.dir,
			}
			timestamp, err := g.gitHeadTimestamp()
			if timestamp != testCase.expected {
				t.Errorf("%s: timestamp %d does not match expected timestamp %d", testCase.name, timestamp, testCase.expected)
			}
			if (err == nil && testCase.expectError) || (err != nil && !testCase.expectError) {
				t.Errorf("%s: expect error is %v but received error %v", testCase.name, testCase.expectError, err)
			}
			if err := os.Chdir(origCwd); err != nil {
				t.Errorf("%s: failed to chdir to original cwd %s: %v", testCase.name, origCwd, err)
			}
			if testCase.noPath {
				if err := os.Setenv("PATH", origPath); err != nil {
					t.Errorf("%s: failed to set PATH to original: %v", testCase.name, err)
				}
			}
		})
	}
}

// makeFakeGitRepo creates a fake git repo with a constant digest and timestamp.
func makeFakeGitRepo(t *testing.T, fakeTimestamp int) (string, error) {
	fakeGitDir := t.TempDir()
	cmds := [][]string{
		{"git", "init"},
		{"git", "config", "user.email", "test@test.test"},
		{"git", "config", "user.name", "test test"},
		{"touch", "a_file"},
		{"git", "add", "a_file"},
		{"git", "commit", "-m", "adding a_file"},
	}
	for _, cmd := range cmds {
		c := exec.Command(cmd[0], cmd[1:]...)
		c.Dir = fakeGitDir
		c.Env = append(os.Environ(), gitTimestampEnvs(fakeTimestamp)...)
		if err := c.Run(); err != nil {
			return fakeGitDir, err
		}
	}
	return fakeGitDir, nil
}

func TestCensorToken(t *testing.T) {
	testCases := []struct {
		id       string
		token    string
		msg      string
		expected string
	}{
		{
			id:       "no token",
			msg:      "git fetch https://github.com/kubernetes/test-infra.git",
			expected: "git fetch https://github.com/kubernetes/test-infra.git",
		},
		{
			id:       "with token",
			token:    "123456789",
			msg:      "git fetch 123456789:x-oauth-basic@https://github.com/kubernetes/test-infra.git",
			expected: "git fetch CENSORED:x-oauth-basic@https://github.com/kubernetes/test-infra.git",
		},
		{
			id:    "git output with token",
			token: "123456789",
			msg: `
Cloning into 'test-infa'...
remote: Invalid username or password.
fatal: Authentication failed for 'https://123456789@github.com/kubernetes/test-infa/'
`,
			expected: `
Cloning into 'test-infa'...
remote: Invalid username or password.
fatal: Authentication failed for 'https://CENSORED@github.com/kubernetes/test-infa/'
`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.id, func(t *testing.T) {
			censoredMsg := censorToken(tc.msg, tc.token)
			if !reflect.DeepEqual(censoredMsg, tc.expected) {
				t.Fatalf("expected: %s got %s", tc.expected, censoredMsg)
			}
		})
	}
}

// fakeRunner will pass run() if called when calls == 1,
// decrementing calls each time.
type fakeRunner struct {
	calls int
}

func (fr *fakeRunner) run() (string, string, error) {
	fr.calls--
	if fr.calls == 0 {
		return "command", "output", nil
	}
	return "command", "output", fmt.Errorf("calls: %d", fr.calls)
}

func TestGitFetch(t *testing.T) {
	const short = time.Nanosecond
	command := func(calls int, retries ...time.Duration) retryCommand {
		return retryCommand{
			runnable: &fakeRunner{calls},
			retries:  retries,
		}
	}
	cases := []struct {
		name string
		retryCommand
		err bool
	}{
		{
			name:         "works without retires",
			retryCommand: command(1),
		},
		{
			name:         "errors if first call fails without retries",
			retryCommand: command(0),
			err:          true,
		},
		{
			name:         "works with retries (without retrying)",
			retryCommand: command(1, short),
		},
		{
			name:         "works with retries (retrying)",
			retryCommand: command(2, short),
		},
		{
			name:         "errors without retries if first call fails",
			retryCommand: command(2),
			err:          true,
		},
		{
			name:         "errors with retries when all retries are consumed",
			retryCommand: command(3, short),
			err:          true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := tc.run()
			switch {
			case err != nil:
				if !tc.err {
					t.Errorf("unexpected error: %v", err)
				}
			case tc.err:
				t.Error("failed to received expected error")
			}
		})
	}
}

func TestCloneCommandString(t *testing.T) {
	tests := []struct {
		name string
		cc   cloneCommand
		want string
	}{
		{
			name: "empty",
			cc:   cloneCommand{},
			want: "PWD=   ",
		},
		{
			name: "base",
			cc: cloneCommand{
				dir:     "abc",
				env:     []string{"d=e", "f=g"},
				command: "echo",
				args:    []string{"hij klm"},
			},
			want: "PWD=abc d=e f=g echo hij klm",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			want, got := tc.want, tc.cc.String()
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("mismatch. want(-), got(+):\n%s", diff)
			}
		})
	}
}

func TestIsRetryablePromisorFetchError(t *testing.T) {
	testCases := []struct {
		name   string
		output string
		want   bool
	}{
		{
			name: "github connection timeout during promisor fetch",
			output: "fatal: unable to access 'https://github.com/kubernetes-sigs/kueue.git/': Connection timed out after 300096 milliseconds\n" +
				"fatal: could not fetch c3404cdc4ab6ad30291c34409af97909ac8130d7 from promisor remote\n",
			want: true,
		},
		{
			name:   "http 503 during promisor fetch",
			output: "error: RPC failed; HTTP 503 curl 22 The requested URL returned error: 503\nfatal: could not fetch deadbeef from promisor remote\n",
			want:   true,
		},
		{
			name:   "generic upload-pack failure during promisor fetch",
			output: "fatal: the remote end hung up unexpectedly\nfatal: could not fetch c3404cdc4ab6ad30291c34409af97909ac8130d7 from promisor remote\n",
			want:   true,
		},
		{
			name:   "git 2.54 not our ref is not retried",
			output: "fatal: remote error: upload-pack: not our ref c3404cdc4ab6ad30291c34409af97909ac8130d7\nfatal: could not fetch c3404cdc4ab6ad30291c34409af97909ac8130d7 from promisor remote\n",
			want:   false,
		},
		{
			name:   "http 403 auth failure is not retried",
			output: "fatal: unable to access 'https://github.com/org/repo.git/': The requested URL returned error: 403\nfatal: could not fetch deadbeef from promisor remote\n",
			want:   false,
		},
		{
			name:   "merge conflict is not retried",
			output: "Auto-merging file.txt\nCONFLICT (content): Merge conflict in file.txt\nAutomatic merge failed; fix conflicts and then commit the result.\n",
			want:   false,
		},
		{
			name:   "bad ref is not retried",
			output: "merge: does-not-exist - not something we can merge\n",
			want:   false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isRetryablePromisorFetchError(tc.output); got != tc.want {
				t.Errorf("isRetryablePromisorFetchError() = %v, want %v (output: %q)", got, tc.want, tc.output)
			}
		})
	}
}

type scriptedRunnable struct {
	attempts int
	fn       func(attempt int) (string, string, error)
}

func (s *scriptedRunnable) run() (string, string, error) {
	s.attempts++
	return s.fn(s.attempts)
}

func TestPromisorRetryCommandRecovery(t *testing.T) {
	const promisorErrOut = "fatal: unable to access 'https://github.com/org/repo.git/': Connection timed out after 300096 milliseconds\nfatal: could not fetch c3404cdc4ab6ad30291c34409af97909ac8130d7 from promisor remote\n"

	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	mustGit := func(t *testing.T, dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	setupMergeRepo := func(t *testing.T) (dir, baseHEAD, prSHA string) {
		t.Helper()
		dir = t.TempDir()
		mustGit(t, dir, "init", "-b", "main")
		mustGit(t, dir, "config", "user.name", "test")
		mustGit(t, dir, "config", "user.email", "test@test.test")
		if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0644); err != nil {
			t.Fatal(err)
		}
		mustGit(t, dir, "add", ".")
		mustGit(t, dir, "commit", "-m", "base")

		mustGit(t, dir, "checkout", "-b", "pr")
		if err := os.WriteFile(filepath.Join(dir, "pr.txt"), []byte("from pr\n"), 0644); err != nil {
			t.Fatal(err)
		}
		mustGit(t, dir, "add", ".")
		mustGit(t, dir, "commit", "-m", "pr")
		prSHA = mustGit(t, dir, "rev-parse", "HEAD")

		mustGit(t, dir, "checkout", "main")
		if err := os.WriteFile(filepath.Join(dir, "main.txt"), []byte("from main\n"), 0644); err != nil {
			t.Fatal(err)
		}
		mustGit(t, dir, "add", ".")
		mustGit(t, dir, "commit", "-m", "main")
		baseHEAD = mustGit(t, dir, "rev-parse", "HEAD")
		return dir, baseHEAD, prSHA
	}

	t.Run("merge partial failure clears MERGE_HEAD and untracked files before retry", func(t *testing.T) {
		dir, _, prSHA := setupMergeRepo(t)
		realMerge := cloneCommand{dir: dir, command: "git", args: []string{"merge", "--no-ff", "--no-stat", prSHA}}
		runner := &scriptedRunnable{
			fn: func(attempt int) (string, string, error) {
				if attempt == 1 {
					mustGit(t, dir, "merge", "--no-ff", "--no-commit", prSHA)
					if err := os.WriteFile(filepath.Join(dir, "leftover.tmp"), []byte("dirty\n"), 0644); err != nil {
						t.Fatal(err)
					}
					return realMerge.String(), promisorErrOut, fmt.Errorf("exit status 128")
				}
				return realMerge.run()
			},
		}
		rc := promisorRetryCommand{
			runnable: runner,
			retries:  []time.Duration{time.Nanosecond},
			dir:      dir,
			recovery: retryRecoveryMerge,
		}
		_, out, err := rc.run()
		if err != nil {
			t.Fatalf("unexpected error: %v (output: %s)", err, out)
		}
		if runner.attempts != 2 {
			t.Fatalf("expected 2 attempts, got %d", runner.attempts)
		}
		if _, err := os.Stat(filepath.Join(dir, ".git", "MERGE_HEAD")); !os.IsNotExist(err) {
			t.Fatal("expected MERGE_HEAD to be cleared")
		}
		if _, err := os.Stat(filepath.Join(dir, "leftover.tmp")); !os.IsNotExist(err) {
			t.Fatal("expected untracked leftover file to be removed")
		}
		if status := mustGit(t, dir, "status", "--porcelain"); status != "" {
			t.Fatalf("expected clean working tree, got:\n%s", status)
		}
	})

	t.Run("merge already committed rewinds to pre-merge HEAD before retry", func(t *testing.T) {
		dir, _, prSHA := setupMergeRepo(t)
		realMerge := cloneCommand{dir: dir, command: "git", args: []string{"merge", "--no-ff", "--no-stat", prSHA}}
		runner := &scriptedRunnable{
			fn: func(attempt int) (string, string, error) {
				if attempt == 1 {
					if _, out, err := realMerge.run(); err != nil {
						t.Fatalf("simulated initial merge failed: %v\n%s", err, out)
					}
					return realMerge.String(), promisorErrOut, fmt.Errorf("exit status 128")
				}
				return realMerge.run()
			},
		}
		rc := promisorRetryCommand{
			runnable: runner,
			retries:  []time.Duration{time.Nanosecond},
			dir:      dir,
			recovery: retryRecoveryMerge,
		}
		_, out, err := rc.run()
		if err != nil {
			t.Fatalf("unexpected error: %v (output: %s)", err, out)
		}
		if runner.attempts != 2 {
			t.Fatalf("expected 2 attempts, got %d", runner.attempts)
		}
		if strings.Contains(out, "Already up to date") {
			t.Fatalf("retry reported Already up to date instead of re-running merge:\n%s", out)
		}
		if branch := mustGit(t, dir, "rev-parse", "--abbrev-ref", "HEAD"); branch != "main" {
			t.Fatalf("expected HEAD to remain on main branch, got %q", branch)
		}
	})

	t.Run("non-transient merge conflict fails without retrying", func(t *testing.T) {
		dir, _, _ := setupMergeRepo(t)
		runner := &scriptedRunnable{
			fn: func(attempt int) (string, string, error) {
				return "git merge --no-ff --no-stat pr", "CONFLICT (content): Merge conflict in base.txt\n", fmt.Errorf("exit status 1")
			},
		}
		rc := promisorRetryCommand{
			runnable: runner,
			retries:  []time.Duration{time.Nanosecond, time.Nanosecond},
			dir:      dir,
			recovery: retryRecoveryMerge,
		}
		_, out, err := rc.run()
		if err == nil {
			t.Fatal("expected error for merge conflict")
		}
		if runner.attempts != 1 {
			t.Fatalf("expected 1 attempt (no retry), got %d", runner.attempts)
		}
		if !strings.Contains(out, "CONFLICT") {
			t.Fatalf("expected original conflict output, got %q", out)
		}
	})

	t.Run("checkout on unborn HEAD recovers partial index and worktree before retry", func(t *testing.T) {
		upstream := t.TempDir()
		mustGit(t, upstream, "init", "-b", "main")
		mustGit(t, upstream, "config", "user.name", "test")
		mustGit(t, upstream, "config", "user.email", "test@test.test")
		if err := os.WriteFile(filepath.Join(upstream, "file.txt"), []byte("hello\n"), 0644); err != nil {
			t.Fatal(err)
		}
		mustGit(t, upstream, "add", ".")
		mustGit(t, upstream, "commit", "-m", "init")
		sha := mustGit(t, upstream, "rev-parse", "HEAD")

		dir := t.TempDir()
		mustGit(t, dir, "init", "-b", "main")
		mustGit(t, dir, "fetch", upstream, sha)

		realCheckout := cloneCommand{dir: dir, command: "git", args: []string{"checkout", "FETCH_HEAD"}}
		runner := &scriptedRunnable{
			fn: func(attempt int) (string, string, error) {
				if attempt == 1 {
					if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("partial\n"), 0644); err != nil {
						t.Fatal(err)
					}
					mustGit(t, dir, "add", "file.txt")
					mustGit(t, dir, "update-ref", "--no-deref", "HEAD", sha)
					return realCheckout.String(), promisorErrOut, fmt.Errorf("exit status 128")
				}
				return realCheckout.run()
			},
		}
		rc := promisorRetryCommand{
			runnable: runner,
			retries:  []time.Duration{time.Nanosecond},
			dir:      dir,
			recovery: retryRecoveryCheckout,
		}
		_, out, err := rc.run()
		if err != nil {
			t.Fatalf("unexpected error: %v (output: %s)", err, out)
		}
		if runner.attempts != 2 {
			t.Fatalf("expected 2 attempts, got %d", runner.attempts)
		}
		got, err := os.ReadFile(filepath.Join(dir, "file.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "hello\n" {
			t.Fatalf("expected checked-out content %q, got %q", "hello\n", string(got))
		}
	})
}

// TestRunPromisorRetryInPartialClone runs real git through Run() with a flaky
// git-upload-pack wrapper injected via remote.<cloneURI>.uploadpack to verify
// end-to-end recovery from transient lazy promisor fetch failures during
// checkout and merge.
func TestRunPromisorRetryInPartialClone(t *testing.T) {
	const (
		org  = "org"
		repo = "repo"
	)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	origRetries := promisorFetchRetries
	promisorFetchRetries = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() {
		promisorFetchRetries = origRetries
	})

	// Keep wrapper scripts in a directory with no spaces in its path so git's
	// remote.<url>.uploadpack execution does not split on spaces.
	wrapperRoot := t.TempDir()

	testCases := []struct {
		name           string
		refs           prowapi.Refs
		withPR         bool
		failUploadCall int
		wantCalls      int
		wantFiles      map[string]string
		wantAbsent     []string
	}{
		{
			name:           "checkout_lazy_fetch",
			refs:           prowapi.Refs{BloblessFetch: new(true), SkipFetchHead: true},
			withPR:         false,
			failUploadCall: 2,
			wantCalls:      3,
			wantFiles: map[string]string{
				"inside/base.txt":    "base\n",
				"inside/deleted.txt": "to be deleted\n",
			},
		},
		{
			name:           "blobless_merge_lazy_fetch",
			refs:           prowapi.Refs{BloblessFetch: new(true), SkipFetchHead: true},
			withPR:         true,
			failUploadCall: 4,
			wantCalls:      5,
			wantFiles: map[string]string{
				"inside/base.txt": "base\n",
				"inside/main.txt": "main\n",
				"inside/pr.txt":   "pr\n",
				"outside/out.txt": "pr outside\n",
			},
			wantAbsent: []string{"inside/deleted.txt"},
		},
		{
			name:           "sparse_merge_lazy_fetch",
			refs:           prowapi.Refs{SparseCheckoutFiles: []string{"inside"}},
			withPR:         true,
			failUploadCall: 4,
			wantCalls:      5,
			wantFiles: map[string]string{
				"inside/base.txt": "base\n",
				"inside/main.txt": "main\n",
				"inside/pr.txt":   "pr\n",
			},
			wantAbsent: []string{"inside/deleted.txt", "outside/out.txt"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			lg, c, err := localgit.NewV2()
			if err != nil {
				t.Fatalf("Making local git repo: %v", err)
			}
			defer func() {
				if err := lg.Clean(); err != nil {
					t.Errorf("Error cleaning LocalGit: %v", err)
				}
				if err := c.Clean(); err != nil {
					t.Errorf("Error cleaning Client: %v", err)
				}
			}()
			lg.InitialBranch = "main"
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			git := func(dir string, args ...string) string {
				t.Helper()
				cmd := exec.Command("git", args...)
				cmd.Dir = dir
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
				}
				return strings.TrimSpace(string(out))
			}

			check(lg.MakeFakeRepo(org, repo))
			server := filepath.Join(lg.Dir, org, repo)
			git(server, "config", "uploadpack.allowFilter", "true")
			git(server, "config", "uploadpack.allowAnySHA1InWant", "true")
			check(lg.AddCommit(org, repo, map[string][]byte{
				"inside/base.txt":    []byte("base\n"),
				"inside/deleted.txt": []byte("to be deleted\n"),
				"outside/out.txt":    []byte("base outside\n"),
			}))

			var pulls []prowapi.Pull
			if tc.withPR {
				check(lg.CheckoutNewBranch(org, repo, "pr"))
				git(server, "rm", "inside/deleted.txt")
				check(lg.AddCommit(org, repo, map[string][]byte{
					"inside/pr.txt":   []byte("pr\n"),
					"outside/out.txt": []byte("pr outside\n"),
				}))
				pulls = []prowapi.Pull{{Number: 1, SHA: git(server, "rev-parse", "HEAD")}}
				check(lg.Checkout(org, repo, "main"))
				check(lg.AddCommit(org, repo, map[string][]byte{
					"inside/main.txt": []byte("main\n"),
				}))
			}

			cloneURI := "file://" + server
			countFile := filepath.Join(wrapperRoot, tc.name+".count")
			wrapperPath := filepath.Join(wrapperRoot, tc.name+"-upload-pack.sh")
			script := fmt.Sprintf(`#!/bin/sh
count_file=%q
fail_call=%d
count=0
if [ -f "$count_file" ]; then
  read -r count < "$count_file"
fi
count=$((count + 1))
printf '%%s\n' "$count" > "$count_file"
if [ "$count" -eq "$fail_call" ]; then
  echo "fatal: simulated transient upload-pack timeout" >&2
  exit 1
fi
exec git upload-pack "$@"
`, countFile, tc.failUploadCall)
			check(os.WriteFile(wrapperPath, []byte(script), 0755))

			refs := tc.refs
			refs.Org, refs.Repo = org, repo
			refs.BaseRef, refs.BaseSHA = "main", git(server, "rev-parse", "HEAD")
			refs.CloneURI = cloneURI
			refs.SkipSubmodules = true
			refs.Pulls = pulls

			// Pass GIT_CONFIG_* via Run's env slice (along with PATH and config
			// isolation vars) because git merge sets cmd.Env directly and stops
			// inheriting t.Setenv values.
			env := []string{
				"PATH=" + os.Getenv("PATH"),
				"GIT_CONFIG_GLOBAL=" + os.DevNull,
				"GIT_CONFIG_NOSYSTEM=1",
				"GIT_CONFIG_COUNT=1",
				"GIT_CONFIG_KEY_0=remote." + cloneURI + ".uploadpack",
				"GIT_CONFIG_VALUE_0=" + wrapperPath,
			}

			srcRoot := t.TempDir()
			record := Run(refs, srcRoot, "test", "test@test.test", "", env, nil, nil)
			if record.Failed {
				t.Fatalf("clone failed:\n%s", FormatRecord(record))
			}

			countBytes, err := os.ReadFile(countFile)
			check(err)
			if got := strings.TrimSpace(string(countBytes)); got != fmt.Sprintf("%d", tc.wantCalls) {
				t.Errorf("upload-pack call count = %s, want %d\n%s", got, tc.wantCalls, FormatRecord(record))
			}

			cloneDir := PathForRefs(srcRoot, refs)
			for relPath, wantContent := range tc.wantFiles {
				gotBytes, err := os.ReadFile(filepath.Join(cloneDir, relPath))
				if err != nil {
					t.Errorf("reading %s: %v", relPath, err)
					continue
				}
				if string(gotBytes) != wantContent {
					t.Errorf("%s content = %q, want %q", relPath, string(gotBytes), wantContent)
				}
			}
			for _, relPath := range tc.wantAbsent {
				if _, err := os.Stat(filepath.Join(cloneDir, relPath)); !os.IsNotExist(err) {
					t.Errorf("expected %s to be absent, stat err = %v", relPath, err)
				}
			}
			if status := git(cloneDir, "status", "--porcelain"); status != "" {
				t.Errorf("expected clean working tree, got:\n%s", status)
			}
		})
	}
}
