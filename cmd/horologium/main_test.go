/*
Copyright 2017 The Kubernetes Authors.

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
	"context"
	"flag"
	"maps"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	logrustest "github.com/sirupsen/logrus/hooks/test"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"
	fakectrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"

	prowapi "sigs.k8s.io/prow/pkg/apis/prowjobs/v1"
	v1 "sigs.k8s.io/prow/pkg/apis/prowjobs/v1"
	"sigs.k8s.io/prow/pkg/config"
	"sigs.k8s.io/prow/pkg/flagutil"
	configflagutil "sigs.k8s.io/prow/pkg/flagutil/config"
	"sigs.k8s.io/prow/pkg/kube"
)

type fakeCron struct {
	jobs []string
}

func (fc *fakeCron) SyncConfig(cfg *config.Config) error {
	for _, p := range cfg.Periodics {
		if p.Cron != "" {
			fc.jobs = append(fc.jobs, p.Name)
		}
	}

	return nil
}

func (fc *fakeCron) QueuedJobs() []string {
	res := fc.jobs
	fc.jobs = nil
	return res
}

// Assumes there is one periodic job called "p" with an interval of one minute.
func TestSync(t *testing.T) {
	testcases := []struct {
		testName string

		jobName                  string
		jobComplete              bool
		jobStartTimeAgo          time.Duration
		retry                    *config.Retry
		state                    prowapi.ProwJobState
		interval                 time.Duration
		retryLabelNumber         int
		expectedRetryLabelNumber int

		shouldStart bool
	}{
		{
			testName:    "no job",
			shouldStart: true,
		},
		{
			testName:        "job with other name",
			jobName:         "not-j",
			jobComplete:     true,
			jobStartTimeAgo: time.Hour,
			shouldStart:     true,
		},
		{
			testName:        "old, complete job",
			jobName:         "j",
			jobComplete:     true,
			jobStartTimeAgo: time.Hour,
			shouldStart:     true,
		},
		{
			testName:        "old, incomplete job",
			jobName:         "j",
			jobComplete:     false,
			jobStartTimeAgo: time.Hour,
			shouldStart:     false,
		},
		{
			testName:        "new, complete job",
			jobName:         "j",
			jobComplete:     true,
			jobStartTimeAgo: time.Second,
			shouldStart:     false,
		},
		{
			testName:        "new, incomplete job",
			jobName:         "j",
			jobComplete:     false,
			jobStartTimeAgo: time.Second,
			shouldStart:     false,
		},
		{
			testName:        "old, complete job",
			jobName:         "j",
			jobComplete:     true,
			jobStartTimeAgo: time.Hour,
			shouldStart:     true,
		},
		{
			testName:                 "complete job meant to be re-run",
			jobName:                  "j",
			jobComplete:              true,
			jobStartTimeAgo:          time.Minute,
			shouldStart:              true,
			state:                    v1.FailureState,
			retry:                    &config.Retry{Attempts: 3},
			interval:                 time.Minute,
			retryLabelNumber:         1,
			expectedRetryLabelNumber: 2,
		},
		{
			testName:         "failed job but horologium limit is reached",
			jobName:          "j",
			jobComplete:      true,
			jobStartTimeAgo:  time.Minute,
			shouldStart:      false,
			state:            v1.FailureState,
			retry:            &config.Retry{Attempts: 13},
			interval:         time.Minute,
			retryLabelNumber: 10,
		},
		{
			testName:         "running job not meant to be re-run",
			jobName:          "j",
			jobComplete:      false,
			jobStartTimeAgo:  time.Minute,
			shouldStart:      false,
			state:            v1.PendingState,
			retry:            &config.Retry{Attempts: 3},
			interval:         time.Minute,
			retryLabelNumber: 1,
		},
		{
			testName:                 "running job meant to be re-run when RunAll",
			jobName:                  "j",
			jobComplete:              false,
			jobStartTimeAgo:          time.Minute,
			shouldStart:              true,
			state:                    v1.PendingState,
			retry:                    &config.Retry{RunAll: true, Attempts: 3},
			interval:                 time.Minute,
			retryLabelNumber:         1,
			expectedRetryLabelNumber: 2,
		},
		{
			testName:                 "complete job meant to be re-run even if success state",
			jobName:                  "j",
			jobComplete:              true,
			jobStartTimeAgo:          time.Minute,
			shouldStart:              true,
			state:                    v1.SuccessState,
			retry:                    &config.Retry{RunAll: true, Attempts: 3},
			interval:                 time.Minute,
			retryLabelNumber:         1,
			expectedRetryLabelNumber: 2,
		},
		{
			testName:                 "complete job meant to be re-run after 2 attempts",
			jobName:                  "j",
			jobComplete:              true,
			jobStartTimeAgo:          time.Minute,
			shouldStart:              true,
			state:                    v1.SuccessState,
			retry:                    &config.Retry{RunAll: true, Attempts: 3},
			interval:                 time.Minute,
			retryLabelNumber:         1,
			expectedRetryLabelNumber: 2,
		},
		{
			testName:         "complete job not meant to be re-run after 3 attempts",
			jobName:          "j",
			jobComplete:      true,
			jobStartTimeAgo:  time.Minute,
			shouldStart:      false,
			state:            v1.SuccessState,
			retry:            &config.Retry{RunAll: true, Attempts: 3},
			interval:         time.Minute,
			retryLabelNumber: 3,
		},
		{
			testName:         "complete job not meant to be re-run with until_success after success state",
			jobName:          "j",
			jobComplete:      true,
			jobStartTimeAgo:  time.Minute,
			shouldStart:      false,
			state:            v1.SuccessState,
			retry:            &config.Retry{Attempts: 3},
			interval:         time.Minute,
			retryLabelNumber: 2,
		},
	}
	for _, tc := range testcases {
		t.Run(tc.testName, func(t *testing.T) {
			cfg := config.Config{
				ProwConfig: config.ProwConfig{
					ProwJobNamespace: "prowjobs",
				},
				JobConfig: config.JobConfig{
					Periodics: []config.Periodic{{JobBase: config.JobBase{Name: "j"}, Retry: tc.retry}},
				},
			}
			cfg.Periodics[0].SetInterval(time.Minute * 30)
			if cfg.JobConfig.Periodics[0].Retry != nil {
				tc.retry.SetInterval(tc.interval)
			}

			var jobs []client.Object
			now := time.Now()
			if tc.jobName != "" {
				job := &prowapi.ProwJob{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "with-interval",
						Namespace: "prowjobs",
					},
					Spec: prowapi.ProwJobSpec{
						Type: prowapi.PeriodicJob,
						Job:  tc.jobName,
					},
					Status: prowapi.ProwJobStatus{
						StartTime: metav1.NewTime(now.Add(-tc.jobStartTimeAgo)),
						State:     tc.state,
					},
				}
				complete := metav1.NewTime(now.Add(-time.Millisecond))
				if tc.jobComplete {
					job.Status.CompletionTime = &complete
				}
				jobs = append(jobs, job)
				if tc.retryLabelNumber != 0 {
					if job.Labels == nil {
						job.Labels = make(map[string]string)
					}
					job.Labels[kube.ReRunLabel] = strconv.Itoa(tc.retryLabelNumber)
				}
			}

			fakeProwJobClient := newCreateTrackingClient(jobs)
			fc := &fakeCron{}
			if _, err := sync(fakeProwJobClient, &cfg, fc, now); err != nil {
				t.Fatalf("Didn't expect error: %v", err)
			}

			sawCreation := fakeProwJobClient.sawCreate
			if tc.shouldStart != sawCreation {
				t.Errorf("Did the wrong thing. Expected sawCreation: %v, got: %v", tc.shouldStart, sawCreation)
			}
			if sawCreation {
				pj, ok := fakeProwJobClient.created[0].(*v1.ProwJob)
				if !ok {
					t.Error("Failed to convert created object to *v1.ProwJob")
					return
				}

				if tc.retryLabelNumber > 0 {
					countLabel, exists := pj.Labels[kube.ReRunLabel]
					if !exists {
						t.Errorf("Expected label %s to exist", kube.ReRunLabel)
					} else {
						count, err := strconv.Atoi(countLabel)
						if err != nil {
							t.Errorf("Failed to convert label value: %v", err)
						} else if count != tc.expectedRetryLabelNumber {
							t.Errorf("Expected retry label value %d, but got %d", tc.expectedRetryLabelNumber, count)
						}
					}
				}
			}
		})
	}
}

// Assumes there is one periodic job called "p" with a minimum_interval of one minute.
func TestSyncMinimumInterval(t *testing.T) {
	testcases := []struct {
		testName string

		jobName         string
		jobComplete     bool
		jobStartTimeAgo time.Duration
		// defaults to 1 ms
		jobCompleteTimeAgo time.Duration

		shouldStart bool
	}{
		{
			testName:    "no job",
			shouldStart: true,
		},
		{
			testName:        "job with other name",
			jobName:         "not-j",
			jobComplete:     true,
			jobStartTimeAgo: time.Hour,
			shouldStart:     true,
		},
		{
			testName:           "old, complete job",
			jobName:            "j",
			jobComplete:        true,
			jobStartTimeAgo:    time.Hour,
			jobCompleteTimeAgo: 30 * time.Minute,
			shouldStart:        true,
		},
		{
			testName:        "old, recently complete job",
			jobName:         "j",
			jobComplete:     true,
			jobStartTimeAgo: time.Hour,
			shouldStart:     false,
		},
		{
			testName:        "old, incomplete job",
			jobName:         "j",
			jobComplete:     false,
			jobStartTimeAgo: time.Hour,
			shouldStart:     false,
		},
		{
			testName:        "new, complete job",
			jobName:         "j",
			jobComplete:     true,
			jobStartTimeAgo: time.Second,
			shouldStart:     false,
		},
		{
			testName:        "new, incomplete job",
			jobName:         "j",
			jobComplete:     false,
			jobStartTimeAgo: time.Second,
			shouldStart:     false,
		},
	}
	for _, tc := range testcases {
		cfg := config.Config{
			ProwConfig: config.ProwConfig{
				ProwJobNamespace: "prowjobs",
			},
			JobConfig: config.JobConfig{
				Periodics: []config.Periodic{{JobBase: config.JobBase{Name: "j"}}},
			},
		}
		cfg.Periodics[0].MinimumInterval = "1m"
		cfg.Periodics[0].SetMinimumInterval(time.Minute)

		var jobs []client.Object
		now := time.Now()
		if tc.jobName != "" {
			job := &prowapi.ProwJob{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "with-minimum_interval",
					Namespace: "prowjobs",
				},
				Spec: prowapi.ProwJobSpec{
					Type: prowapi.PeriodicJob,
					Job:  tc.jobName,
				},
				Status: prowapi.ProwJobStatus{
					StartTime: metav1.NewTime(now.Add(-tc.jobStartTimeAgo)),
				},
			}
			jobCompleteTimeAgo := time.Millisecond
			if tc.jobCompleteTimeAgo != 0 {
				jobCompleteTimeAgo = tc.jobCompleteTimeAgo
			}
			complete := metav1.NewTime(now.Add(-jobCompleteTimeAgo))
			if tc.jobComplete {
				job.Status.CompletionTime = &complete
			}
			jobs = append(jobs, job)
		}
		fakeProwJobClient := newCreateTrackingClient(jobs)
		fc := &fakeCron{}
		if _, err := sync(fakeProwJobClient, &cfg, fc, now); err != nil {
			t.Fatalf("For case %s, didn't expect error: %v", tc.testName, err)
		}

		sawCreation := fakeProwJobClient.sawCreate
		if tc.shouldStart != sawCreation {
			t.Errorf("For case %s, did the wrong thing.", tc.testName)
		}
	}
}

// Test sync periodic job scheduled by cron.
func TestSyncCron(t *testing.T) {
	testcases := []struct {
		testName         string
		jobName          string
		jobComplete      bool
		shouldStart      bool
		enableScheduling bool
	}{
		{
			testName:    "no job",
			shouldStart: true,
		},
		{
			testName:    "job with other name",
			jobName:     "not-j",
			jobComplete: true,
			shouldStart: true,
		},
		{
			testName:    "job still running",
			jobName:     "j",
			jobComplete: false,
			shouldStart: false,
		},
		{
			testName:    "job finished",
			jobName:     "j",
			jobComplete: true,
			shouldStart: true,
		},
		{
			testName:         "no job",
			shouldStart:      true,
			enableScheduling: true,
		},
	}
	for _, tc := range testcases {
		cfg := config.Config{
			ProwConfig: config.ProwConfig{
				ProwJobNamespace: "prowjobs",
				Scheduler:        config.Scheduler{Enabled: tc.enableScheduling},
			},
			JobConfig: config.JobConfig{
				Periodics: []config.Periodic{{JobBase: config.JobBase{Name: "j"}, Cron: "@every 1m"}},
			},
		}

		var jobs []client.Object
		now := time.Now()
		if tc.jobName != "" {
			job := &prowapi.ProwJob{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "with-cron",
					Namespace: "prowjobs",
				},
				Spec: prowapi.ProwJobSpec{
					Type: prowapi.PeriodicJob,
					Job:  tc.jobName,
				},
				Status: prowapi.ProwJobStatus{
					StartTime: metav1.NewTime(now.Add(-time.Hour)),
				},
			}
			complete := metav1.NewTime(now.Add(-time.Millisecond))
			if tc.jobComplete {
				job.Status.CompletionTime = &complete
			}
			jobs = append(jobs, job)
		}
		fakeProwJobClient := newCreateTrackingClient(jobs)
		fc := &fakeCron{}
		if _, err := sync(fakeProwJobClient, &cfg, fc, now); err != nil {
			t.Fatalf("For case %s, didn't expect error: %v", tc.testName, err)
		}

		sawCreation := fakeProwJobClient.sawCreate
		if tc.shouldStart {
			if tc.shouldStart != sawCreation {
				t.Errorf("For case %s, did the wrong thing.", tc.testName)
			}
			if tc.enableScheduling {
				for _, obj := range fakeProwJobClient.created {
					if pj, isPJ := obj.(*prowapi.ProwJob); isPJ && pj.Status.State != prowapi.SchedulingState {
						t.Errorf("expected state %s but got %s", prowapi.SchedulingState, pj.Status.State)
					}
				}
			}
		}
	}
}

func TestFlags(t *testing.T) {
	cases := []struct {
		name     string
		args     map[string]string
		del      sets.Set[string]
		expected func(*options)
		err      bool
	}{
		{
			name: "minimal flags work",
			expected: func(o *options) {
				o.controllerManager.TimeoutListingProwJobs = 60 * time.Second
				o.controllerManager.TimeoutListingProwJobsDefault = 60 * time.Second
			},
		},
		{
			name: "explicitly set --config-path",
			args: map[string]string{
				"--config-path": "/random/value",
			},
			expected: func(o *options) {
				o.config.ConfigPath = "/random/value"
				o.controllerManager.TimeoutListingProwJobs = 60 * time.Second
				o.controllerManager.TimeoutListingProwJobsDefault = 60 * time.Second
			},
		},
		{
			name: "explicitly set --dry-run=false",
			args: map[string]string{
				"--dry-run": "false",
			},
			expected: func(o *options) {
				o.dryRun = false
				o.controllerManager.TimeoutListingProwJobs = 60 * time.Second
				o.controllerManager.TimeoutListingProwJobsDefault = 60 * time.Second
			},
		},
		{
			name: "explicitly set --dry-run=true",
			args: map[string]string{
				"--dry-run": "true",
			},
			expected: func(o *options) {
				o.dryRun = true
				o.controllerManager.TimeoutListingProwJobs = 60 * time.Second
				o.controllerManager.TimeoutListingProwJobsDefault = 60 * time.Second
			},
		},
		{
			name: "dry run defaults to true",
			expected: func(o *options) {
				o.dryRun = true
				o.controllerManager.TimeoutListingProwJobs = 60 * time.Second
				o.controllerManager.TimeoutListingProwJobsDefault = 60 * time.Second
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expected := &options{
				config: configflagutil.ConfigOptions{
					ConfigPathFlagName:                    "config-path",
					JobConfigPathFlagName:                 "job-config-path",
					ConfigPath:                            "yo",
					SupplementalProwConfigsFileNameSuffix: "_prowconfig.yaml",
					InRepoConfigCacheSize:                 200,
				},
				dryRun:                 true,
				instrumentationOptions: flagutil.DefaultInstrumentationOptions(),
			}
			if tc.expected != nil {
				tc.expected(expected)
			}

			argMap := map[string]string{
				"--config-path": "yo",
			}
			maps.Copy(argMap, tc.args)
			for k := range tc.del {
				delete(argMap, k)
			}

			var args []string
			for k, v := range argMap {
				args = append(args, k+"="+v)
			}
			fs := flag.NewFlagSet("fake-flags", flag.PanicOnError)
			actual := gatherOptions(fs, args...)
			switch err := actual.Validate(); {
			case err != nil:
				if !tc.err {
					t.Errorf("unexpected error: %v", err)
				}
			case tc.err:
				t.Errorf("failed to receive expected error")
			case !reflect.DeepEqual(*expected, actual):
				t.Errorf("%#v != expected %#v", actual, *expected)
			}
		})
	}
}

type createTrackingClient struct {
	ctrlruntimeclient.Client
	sawCreate bool
	created   []ctrlruntimeclient.Object
}

func (ct *createTrackingClient) Create(ctx context.Context, obj ctrlruntimeclient.Object, opts ...ctrlruntimeclient.CreateOption) error {
	ct.sawCreate = true
	ct.created = append(ct.created, obj)
	return ct.Client.Create(ctx, obj, opts...)
}

func newCreateTrackingClient(objs []client.Object) *createTrackingClient {
	return &createTrackingClient{
		Client:  fakectrlruntimeclient.NewClientBuilder().WithObjects(objs...).Build(),
		created: make([]ctrlruntimeclient.Object, 0),
	}
}

// staticCron reports a fixed set of cron periodics as queued.
type staticCron struct{ queued []string }

func (staticCron) SyncConfig(*config.Config) error { return nil }
func (c staticCron) QueuedJobs() []string          { return c.queued }

func TestSyncStatsAndPerJobLogLevel(t *testing.T) {
	now := time.Now()
	finished := func(name string, started time.Time) client.Object {
		completed := metav1.NewTime(started.Add(time.Minute))
		return &prowapi.ProwJob{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-run", Namespace: "prowjobs"},
			Spec:       prowapi.ProwJobSpec{Type: prowapi.PeriodicJob, Job: name},
			Status:     prowapi.ProwJobStatus{StartTime: metav1.NewTime(started), CompletionTime: &completed},
		}
	}
	cfg := config.Config{
		ProwConfig: config.ProwConfig{ProwJobNamespace: "prowjobs"},
		JobConfig: config.JobConfig{Periodics: []config.Periodic{
			{JobBase: config.JobBase{Name: "interval-never-run"}},
			{JobBase: config.JobBase{Name: "interval-ran-recently"}},
			{JobBase: config.JobBase{Name: "cron-queued"}, Cron: "@every 1m"},
			{JobBase: config.JobBase{Name: "cron-not-queued-1"}, Cron: "0 0 * * *"},
			{JobBase: config.JobBase{Name: "cron-not-queued-2"}, Cron: "0 0 * * *"},
		}},
	}
	cfg.Periodics[0].SetInterval(time.Hour)
	cfg.Periodics[1].SetInterval(time.Hour)
	pjClient := newCreateTrackingClient([]client.Object{
		finished("interval-ran-recently", now.Add(-10*time.Minute)),
		finished("cron-queued", now.Add(-time.Hour)),
		finished("cron-not-queued-1", now.Add(-time.Hour)),
		finished("cron-not-queued-2", now.Add(-time.Hour)),
	})

	hook := logrustest.NewGlobal()
	defer hook.Reset()
	oldLevel := logrus.GetLevel()
	logrus.SetLevel(logrus.DebugLevel)
	defer logrus.SetLevel(oldLevel)

	stats, err := sync(pjClient, &cfg, staticCron{queued: []string{"cron-queued"}}, now)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := syncStats{triggered: 2, cronNotQueued: 2, notDue: 1}
	if stats != want {
		t.Errorf("expected stats %+v, got %+v", want, stats)
	}

	// Per-job decisions must not be logged at debug or above: there is one
	// line per periodic per tick.
	for _, e := range hook.AllEntries() {
		if e.Message == "Skipping cron periodic" || e.Message == "Trigger time has not yet been reached." {
			t.Errorf("%q was logged at %s, expected trace", e.Message, e.Level)
		}
	}
}

func TestIntervalPhase(t *testing.T) {
	t.Parallel()
	const week = 168 * time.Hour
	// Phases must be stable, in range, and independent between jobs.
	if got, want := intervalPhase("some-job", week), intervalPhase("some-job", week); got != want {
		t.Errorf("phase is not stable: %v != %v", got, want)
	}
	if p := intervalPhase("some-job", 0); p != 0 {
		t.Errorf("expected zero phase for a zero interval, got %v", p)
	}
	seen := map[time.Duration]int{}
	for _, name := range []string{"a", "b", "c", "periodic-ci-e2e-gcp-ovn", "periodic-ci-e2e-gcp-ovn-upgrade"} {
		p := intervalPhase(name, week)
		if p < 0 || p >= week {
			t.Errorf("phase for %q = %v, want [0, %v)", name, p, week)
		}
		seen[p]++
	}
	if len(seen) != 5 {
		t.Errorf("expected 5 distinct phases, got %d: %v", len(seen), seen)
	}
}

func TestLastAnchoredTick(t *testing.T) {
	t.Parallel()
	const day = 24 * time.Hour
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		now   time.Time
		phase time.Duration
		want  time.Time
	}{
		{"exactly on a tick", base.Add(6 * time.Hour), 6 * time.Hour, base.Add(6 * time.Hour)},
		{"just after a tick", base.Add(6*time.Hour + time.Minute), 6 * time.Hour, base.Add(6 * time.Hour)},
		{"just before a tick", base.Add(6*time.Hour - time.Minute), 6 * time.Hour, base.Add(-18 * time.Hour)},
		{"zero phase", base.Add(13 * time.Hour), 0, base},
	} {
		if got := lastAnchoredTick(tc.now, day, tc.phase); !got.Equal(tc.want) {
			t.Errorf("%s: lastAnchoredTick = %v, want %v", tc.name, got, tc.want)
		}
	}
	// The grid must be exactly one interval apart and never ahead of now.
	now := base.Add(37 * time.Hour)
	tick := lastAnchoredTick(now, day, 5*time.Hour)
	if tick.After(now) {
		t.Errorf("tick %v is after now %v", tick, now)
	}
	if d := now.Sub(tick); d >= day {
		t.Errorf("tick is %v before now, want less than one interval", d)
	}
}

func TestSyncSpreadIntervalPeriodics(t *testing.T) {
	const week = 168 * time.Hour
	// Two jobs that have always run together, as an `interval` herd does.
	names := []string{"herd-job-a", "herd-job-b"}
	newCfg := func(spread bool) config.Config {
		cfg := config.Config{
			ProwConfig: config.ProwConfig{
				ProwJobNamespace: "prowjobs",
				Horologium:       config.Horologium{SpreadIntervalPeriodics: spread},
			},
			JobConfig: config.JobConfig{Periodics: []config.Periodic{
				{JobBase: config.JobBase{Name: names[0]}, Interval: "168h"},
				{JobBase: config.JobBase{Name: names[1]}, Interval: "168h"},
			}},
		}
		cfg.Periodics[0].SetInterval(week)
		cfg.Periodics[1].SetInterval(week)
		return cfg
	}
	finished := func(name string, started time.Time) client.Object {
		completed := metav1.NewTime(started.Add(time.Hour))
		return &prowapi.ProwJob{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-run", Namespace: "prowjobs"},
			Spec:       prowapi.ProwJobSpec{Type: prowapi.PeriodicJob, Job: name},
			Status:     prowapi.ProwJobStatus{StartTime: metav1.NewTime(started), CompletionTime: &completed},
		}
	}

	// Both jobs last started at the same instant: the phase-locked state.
	lockedStart := time.Date(2026, 12, 1, 17, 0, 0, 0, time.UTC)

	// Without spreading, both become due at the same moment and stay locked.
	var lockedTriggers [2]int
	for i, name := range names {
		cfg := newCfg(false)
		c := newCreateTrackingClient([]client.Object{finished(name, lockedStart)})
		cfg.Periodics = cfg.Periodics[i : i+1]
		if _, err := sync(c, &cfg, &fakeCron{}, lockedStart.Add(week+time.Minute)); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		lockedTriggers[i] = len(c.created)
	}
	if lockedTriggers[0] != 1 || lockedTriggers[1] != 1 {
		t.Errorf("without spreading both jobs should fire together, got %v", lockedTriggers)
	}

	// With spreading, each job fires at its own phase. Walk a full week and
	// record when each one becomes due; the two must differ.
	fired := map[string]time.Time{}
	for i, name := range names {
		cfg := newCfg(true)
		cfg.Periodics = cfg.Periodics[i : i+1]
		for min := 0; min <= int(week/time.Minute); min++ {
			now := lockedStart.Add(time.Duration(min) * time.Minute)
			c := newCreateTrackingClient([]client.Object{finished(name, lockedStart)})
			if _, err := sync(c, &cfg, &fakeCron{}, now); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(c.created) > 0 {
				fired[name] = now
				break
			}
		}
	}
	if len(fired) != 2 {
		t.Fatalf("expected both jobs to become due within a week, got %v", fired)
	}
	if fired[names[0]].Equal(fired[names[1]]) {
		t.Errorf("spreading did not de-phase the herd: both fired at %v", fired[names[0]])
	}
	for name, at := range fired {
		if d := at.Sub(lockedStart); d <= 0 || d > week {
			t.Errorf("%s fired %v after the previous run, want within (0, %v]", name, d, week)
		}
	}
	t.Logf("de-phased: %s at %v, %s at %v (delta %v)",
		names[0], fired[names[0]], names[1], fired[names[1]],
		fired[names[1]].Sub(fired[names[0]]).Abs())
}
