/*
Copyright The Kubernetes Authors.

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

package fakegitserver

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestSetupRepoHandler(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	// Local defaults must not change the repos that the server creates.
	t.Setenv("GIT_DEFAULT_HASH", "sha256")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "init.defaultBranch")
	t.Setenv("GIT_CONFIG_VALUE_0", "main")
	// convertToBareRepo moves the repo through os.TempDir(), which has to be
	// on the same file system as the repo.
	t.Setenv("TMPDIR", t.TempDir())

	testCases := []struct {
		name             string
		body             string
		wantCode         int
		wantBody         string
		wantObjectFormat string
	}{
		{
			name:             "default object format",
			body:             `{"name": "repo", "script": "git commit --allow-empty -m a"}`,
			wantCode:         http.StatusOK,
			wantObjectFormat: "sha1",
		},
		{
			name:             "sha256",
			body:             `{"name": "repo", "script": "git commit --allow-empty -m a", "object_format": "sha256"}`,
			wantCode:         http.StatusOK,
			wantObjectFormat: "sha256",
		},
		{
			name:     "unknown object format",
			body:     `{"name": "repo", "script": "git commit --allow-empty -m a", "object_format": "sha3"}`,
			wantCode: http.StatusInternalServerError,
			wantBody: "sha3",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			parent := t.TempDir()
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/setup-repo", strings.NewReader(testCase.body))
			SetupRepoHandler(parent, &sync.Mutex{}).ServeHTTP(rec, req)
			if rec.Code != testCase.wantCode {
				t.Fatalf("got status %d, want %d: %s", rec.Code, testCase.wantCode, rec.Body)
			}
			if !strings.Contains(rec.Body.String(), testCase.wantBody) {
				t.Errorf("response does not contain %q:\n%s", testCase.wantBody, rec.Body)
			}
			if rec.Code != http.StatusOK {
				return
			}

			git := func(args ...string) string {
				t.Helper()
				cmd := exec.Command("git", args...)
				cmd.Dir = filepath.Join(parent, "repo.git")
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
				return strings.TrimSpace(string(out))
			}
			for args, want := range map[string]string{
				"rev-parse --show-object-format":       testCase.wantObjectFormat,
				"rev-parse --is-bare-repository":       "true",
				"symbolic-ref HEAD":                    "refs/heads/master",
				"config http.receivepack":              "true",
				"config uploadpack.allowAnySHA1InWant": "true",
			} {
				if got := git(strings.Fields(args)...); got != want {
					t.Errorf("git %s: got %q, want %q", args, got, want)
				}
			}
			if head := git("rev-parse", "HEAD"); !strings.Contains(rec.Body.String(), "commit "+head) {
				t.Errorf("response does not show HEAD %s:\n%s", head, rec.Body)
			}
		})
	}

	t.Run("GIT_DIR in the server environment", func(t *testing.T) {
		other := filepath.Join(t.TempDir(), "other.git")
		if out, err := exec.Command("git", "init", "--bare", "--quiet", "--object-format=sha1", other).CombinedOutput(); err != nil {
			t.Fatalf("git init: %v\n%s", err, out)
		}
		t.Setenv("GIT_DIR", other)
		parent := t.TempDir()
		req := httptest.NewRequest(http.MethodPost, "/setup-repo", strings.NewReader(`{"name": "repo", "script": "git commit --allow-empty -m a"}`))
		SetupRepoHandler(parent, &sync.Mutex{}).ServeHTTP(httptest.NewRecorder(), req)
		// Only the requested repo gets the setting. --git-dir beats GIT_DIR.
		for dir, want := range map[string]string{filepath.Join(parent, "repo.git"): "true", other: ""} {
			out, _ := exec.Command("git", "--git-dir", dir, "config", "--get", "http.receivepack").Output()
			if got := strings.TrimSpace(string(out)); got != want {
				t.Errorf("http.receivepack in %s: got %q, want %q", dir, got, want)
			}
		}
	})
}
