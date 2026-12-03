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

package secret

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sirupsen/logrus"

	"sigs.k8s.io/prow/pkg/logrusutil"
	"sigs.k8s.io/prow/pkg/secretutil"
	"sigs.k8s.io/prow/pkg/version"
)

func TestComponentInitPreservesLogCensoring(t *testing.T) {
	logger := logrus.StandardLogger()
	formatter, reportCaller := logger.Formatter, logger.ReportCaller
	t.Cleanup(func() {
		logrus.SetFormatter(formatter)
		logrus.SetReportCaller(reportCaller)
	})

	// Use a token that JSON would escape if censored only after formatting.
	const token = "component-init-\"token\"\nwith-a-newline"
	const plainToken = "component-init-plain-token"
	register := func(secret string) {
		AddExpiringToken(secret, time.Now().Add(time.Hour))
		t.Cleanup(func() { secretAgent.addExpiringToken(secret, time.Now()) })
	}
	register(token)
	register(plainToken)
	logrusutil.ComponentInit()

	previousOutput := logger.Out
	logFields := func(fields logrus.Fields, message string) logrus.Fields {
		t.Helper()
		var output bytes.Buffer
		logrus.SetOutput(&output)
		logrus.WithFields(fields).WithField("test_entry", true).Info(message)
		logrus.SetOutput(previousOutput)
		for _, line := range bytes.Split(output.Bytes(), []byte("\n")) {
			if !bytes.Contains(line, []byte(`"test_entry":true`)) {
				continue
			}
			var record logrus.Fields
			if err := json.Unmarshal(line, &record); err != nil {
				t.Fatalf("expected a JSON log entry: %v", err)
			}
			return record
		}
		t.Fatal("missing test log entry")
		return nil
	}

	censoredToken := strings.Repeat("X", len(token))
	escaped := logFields(logrus.Fields{
		"error": fmt.Errorf("error includes %s", token),
		"data":  map[string]string{"detail": token},
	}, "component started")
	if got := escaped["error"]; got != "error includes "+censoredToken {
		t.Errorf("escaped error = %q, want token censored", got)
	}
	if got := escaped["data"]; !reflect.DeepEqual(got, map[string]any{"detail": censoredToken}) {
		t.Errorf("escaped nested value = %v, want token censored", got)
	}

	// Short secrets can also match a JSON field name or delimiter.
	register("id")
	register(`"`)
	fields := logFields(logrus.Fields{
		"error": fmt.Errorf("error includes %s", plainToken),
		"id":    42,
		"token": token,
		"data":  map[string]string{"detail": plainToken},
	}, "component started with "+token)
	for key, want := range map[string]string{
		"msg":       "component started with " + censoredToken,
		"token":     censoredToken,
		"error":     "error includes " + strings.Repeat("X", len(plainToken)),
		"component": version.Name,
		"level":     "info",
		"severity":  "info",
	} {
		if got := fields[key]; got != want {
			t.Errorf("log field %q = %q, want %q", key, got, want)
		}
	}
	if got := fields["id"]; got != float64(42) {
		t.Errorf("log field %q = %v, want 42", "id", got)
	}
	wantData := map[string]any{"detail": strings.Repeat("X", len(plainToken))}
	if got := fields["data"]; !reflect.DeepEqual(got, wantData) {
		t.Errorf("log field %q = %v, want %v", "data", got, wantData)
	}
	for _, key := range []string{"file", "func", "time"} {
		if value, ok := fields[key].(string); !ok || value == "" {
			t.Errorf("expected populated log field %q, got %v", key, fields[key])
		}
	}
}

func TestAddExpiringToken(t *testing.T) {
	testCases := []struct {
		name           string
		initialSecrets map[string]time.Time
		value          string
		expiresAt      time.Time
		want           map[string]time.Time
	}{
		{
			name:           "records non-empty token with non-zero expiry",
			initialSecrets: map[string]time.Time{},
			value:          "ghs_abc",
			expiresAt:      time.Date(2099, 1, 2, 3, 4, 5, 0, time.UTC),
			want:           map[string]time.Time{"ghs_abc": time.Date(2099, 1, 2, 3, 4, 5, 0, time.UTC)},
		},
		{
			name:           "empty value is a no-op",
			initialSecrets: map[string]time.Time{},
			value:          "",
			expiresAt:      time.Date(2099, 1, 2, 3, 4, 5, 0, time.UTC),
			want:           map[string]time.Time{},
		},
		{
			name:           "zero expiresAt is a no-op",
			initialSecrets: map[string]time.Time{},
			value:          "skip-me",
			expiresAt:      time.Time{},
			want:           map[string]time.Time{},
		},
		{
			name:           "past expiry is not kept on map after add",
			initialSecrets: map[string]time.Time{},
			value:          "dead-token",
			expiresAt:      time.Date(1980, 6, 15, 12, 0, 0, 0, time.UTC),
			want:           map[string]time.Time{},
		},
		{
			name: "add drops expired keys already in map; keeps non-expired and new entry",
			initialSecrets: map[string]time.Time{
				"keep": time.Date(2099, 5, 1, 0, 0, 0, 0, time.UTC),
				"gone": time.Date(1980, 6, 15, 12, 0, 0, 0, time.UTC),
			},
			value:     "newtok",
			expiresAt: time.Date(2099, 6, 1, 0, 0, 0, 0, time.UTC),
			want: map[string]time.Time{
				"keep":   time.Date(2099, 5, 1, 0, 0, 0, 0, time.UTC),
				"newtok": time.Date(2099, 6, 1, 0, 0, 0, 0, time.UTC),
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			a := &agent{
				secretsMap:        make(map[string]secretReloader),
				expiringTokens:    tc.initialSecrets,
				ReloadingCensorer: secretutil.NewCensorer(),
			}
			a.addExpiringToken(tc.value, tc.expiresAt)
			if !reflect.DeepEqual(a.expiringTokens, tc.want) {
				t.Fatalf("expiringTokens = %#v, want %#v", a.expiringTokens, tc.want)
			}
		})
	}
}

func TestStartResetsExpiringTokens(t *testing.T) {
	a := &agent{
		secretsMap: make(map[string]secretReloader),
		expiringTokens: map[string]time.Time{
			"stale-token": time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC),
		},
		ReloadingCensorer: secretutil.NewCensorer(),
	}

	if err := a.Start(nil); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	if len(a.expiringTokens) != 0 {
		t.Fatalf("expiringTokens after Start = %v, want empty map", a.expiringTokens)
	}
}

func TestExpiringTokenCensoring(t *testing.T) {
	token := "ghs_secret123"
	input := []byte("https://x-access-token:" + token + "@github.com/org/repo")
	censored := "https://x-access-token:" + "XXXXXXXXXXXXX" + "@github.com/org/repo"

	t.Run("active token is censored", func(t *testing.T) {
		a := &agent{
			secretsMap:        make(map[string]secretReloader),
			expiringTokens:    make(map[string]time.Time),
			ReloadingCensorer: secretutil.NewCensorer(),
		}
		a.addExpiringToken(token, time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC))

		got := a.Censor(input)
		if string(got) != censored {
			t.Fatalf("Censor() = %q, want %q", string(got), censored)
		}
	})

	t.Run("expired token is not censored", func(t *testing.T) {
		a := &agent{
			secretsMap:        make(map[string]secretReloader),
			expiringTokens:    make(map[string]time.Time),
			ReloadingCensorer: secretutil.NewCensorer(),
		}
		a.addExpiringToken(token, time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC))

		got := a.Censor(input)
		if string(got) != string(input) {
			t.Fatalf("Censor() = %q, want %q (unchanged)", string(got), string(input))
		}
	})
}

func TestGetSecretsIncludesExpiringTokens(t *testing.T) {
	dir := t.TempDir()
	secretPath := filepath.Join(dir, "secret")
	if err := os.WriteFile(secretPath, []byte("file-secret"), 0644); err != nil {
		t.Fatalf("failed to write secret file: %v", err)
	}

	a := &agent{
		secretsMap:        make(map[string]secretReloader),
		expiringTokens:    make(map[string]time.Time),
		ReloadingCensorer: secretutil.NewCensorer(),
	}
	if err := a.Add(secretPath); err != nil {
		t.Fatalf("Add failed: %v", err)
	}
	a.addExpiringToken("expiring-token", time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC))

	secrets := a.getSecrets()
	if !secrets.Has("file-secret") {
		t.Errorf("getSecrets() missing file-based secret")
	}
	if !secrets.Has("expiring-token") {
		t.Errorf("getSecrets() missing expiring token")
	}
}

func TestCensoringFormatter(t *testing.T) {
	var err error
	secret1, err := os.CreateTemp("", "")
	if err != nil {
		t.Fatalf("failed to set up a temporary file: %v", err)
	}
	if _, err := secret1.WriteString("SECRET"); err != nil {
		t.Fatalf("failed to write a fake secret to a file: %v", err)
	}
	defer secret1.Close()
	defer os.Remove(secret1.Name())
	secret2, err := os.CreateTemp("", "")
	if err != nil {
		t.Fatalf("failed to set up a temporary file: %v", err)
	}
	if _, err := secret2.WriteString("MYSTERY"); err != nil {
		t.Fatalf("failed to write a fake secret to a file: %v", err)
	}
	defer secret2.Close()
	defer os.Remove(secret2.Name())

	agent := agent{}
	if err = agent.Start([]string{secret1.Name(), secret2.Name()}); err != nil {
		t.Fatalf("failed to start a secret agent: %v", err)
	}

	testCases := []struct {
		description string
		entry       *logrus.Entry
		expected    string
	}{
		{
			description: "all occurrences of a single secret in a message are censored",
			entry:       &logrus.Entry{Message: "A SECRET is a SECRET if it is secret"},
			expected:    "level=panic msg=\"A XXXXXX is a XXXXXX if it is secret\"\n",
		},
		{
			description: "occurrences of a multiple secrets in a message are censored",
			entry:       &logrus.Entry{Message: "A SECRET is a MYSTERY"},
			expected:    "level=panic msg=\"A XXXXXX is a XXXXXXX\"\n",
		},
		{
			description: "occurrences of multiple secrets in a field",
			entry:       &logrus.Entry{Message: "message", Data: logrus.Fields{"key": "A SECRET is a MYSTERY"}},
			expected:    "level=panic msg=message key=\"A XXXXXX is a XXXXXXX\"\n",
		},
		{
			description: "occurrences of a secret in a non-string field",
			entry:       &logrus.Entry{Message: "message", Data: logrus.Fields{"key": fmt.Errorf("A SECRET is a MYSTERY")}},
			expected:    "level=panic msg=message key=\"A XXXXXX is a XXXXXXX\"\n",
		},
	}

	baseFormatter := &logrus.TextFormatter{
		DisableColors:    true,
		DisableTimestamp: true,
	}
	formatter := logrusutil.NewCensoringFormatter(baseFormatter, agent.getSecrets)

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			censored, err := formatter.Format(tc.entry)
			if err != nil {
				t.Errorf("Unexpected error: %v", err)
			}
			if string(censored) != tc.expected {
				t.Errorf("Expected '%s', got '%s'", tc.expected, string(censored))
			}
		})
	}
}

func TestAddWithParser(t *testing.T) {
	t.Parallel()
	// Go never runs a test in parallel with itself, so run
	// the test twice to make sure the race detector checks
	// the thread safety.
	for idx := range []int{0, 1} {
		t.Run(strconv.Itoa(idx), testAddWithParser)
	}
}

func testAddWithParser(t *testing.T) {
	t.Parallel()

	secretPath := filepath.Join(t.TempDir(), "secret")
	writeSecret(t, secretPath, "1", 1)

	errs := make(chan error, 8)
	loader := &parsingSecretReloader[int]{
		path: secretPath,
		parsingFN: func(raw []byte) (int, error) {
			val, err := strconv.Atoi(string(raw))
			if err != nil {
				errs <- err
			}
			return val, err
		},
	}

	// reloadCensor is invoked after the parsed value is stored (reloader.go:44 and :82), so
	// receiving from this channel guarantees loader.get() observes the published value. The
	// parsingFN itself must NOT be used as the signal: it runs at reloader.go:72, before the
	// store, which is what made this test flaky under -race.
	published := make(chan int, 8)
	if err := loader.start(func() { published <- loader.get() }); err != nil {
		t.Fatalf("start failed: %v", err)
	}

	last := 0
	awaitPublish := func(want int) {
		t.Helper()
		for {
			select {
			case got := <-published:
				// The reload loop starts with a zero lastModTime, so its first tick always
				// re-reads and republishes the current value. Repeats are meaningless; any
				// other unexpected value is a real regression.
				if got == last && got != want {
					continue
				}
				if got != want {
					t.Fatalf("expected published value %d, got %d", want, got)
				}
				last = got
				if actual := loader.get(); actual != want {
					t.Fatalf("expected value %d from getter after publish, got %d", want, actual)
				}
				return
			case <-time.After(30 * time.Second):
				t.Fatalf("timed out waiting for value %d to be published", want)
			}
		}
	}

	awaitPublish(1) // initial load, performed synchronously by start()

	writeSecret(t, secretPath, "2", 2)
	awaitPublish(2)

	// A failed parse must leave the stored value untouched.
	writeSecret(t, secretPath, "not-a-number", 3)
	select {
	case err := <-errs:
		if want := `strconv.Atoi: parsing "not-a-number": invalid syntax`; err.Error() != want {
			t.Fatalf("expected error %q, got %q", want, err.Error())
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("timed out waiting for the parse error")
	}

	// Bracket the negative assertion with a positive one: the reload loop is serialized, so a
	// publish for the failed parse would necessarily be signalled before this one. Observing 3
	// as the next published value proves nothing was published for "not-a-number".
	writeSecret(t, secretPath, "3", 4)
	awaitPublish(3)
}

// writeSecret writes content to path and advances its mtime by generation seconds.
func writeSecret(t *testing.T, path, content string, generation int) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write secret: %v", err)
	}
	// Guarantee the mtime strictly advances regardless of filesystem timestamp granularity, so
	// the reloader always detects the change.
	mtime := time.Now().Add(time.Duration(generation) * time.Second)
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatalf("failed to set secret mtime: %v", err)
	}
}

func TestAddWithParserRegistersSecret(t *testing.T) {
	secretPath := filepath.Join(t.TempDir(), "secret")
	writeSecret(t, secretPath, "1", 1)

	generator, err := AddWithParser(secretPath, func(raw []byte) (int, error) {
		return strconv.Atoi(string(raw))
	})
	if err != nil {
		t.Fatalf("AddWithParser failed: %v", err)
	}
	if got := generator(); got != 1 {
		t.Errorf("expected 1 from generator, got %d", got)
	}
	if got := string(GetSecret(secretPath)); got != "1" {
		t.Errorf("expected raw secret %q to be registered with the agent, got %q", "1", got)
	}
}
