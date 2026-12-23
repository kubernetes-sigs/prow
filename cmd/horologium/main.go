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
	"fmt"
	"hash/fnv"
	"maps"
	"os"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/sirupsen/logrus"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"

	prowapi "sigs.k8s.io/prow/pkg/apis/prowjobs/v1"
	v1 "sigs.k8s.io/prow/pkg/apis/prowjobs/v1"
	"sigs.k8s.io/prow/pkg/config"
	"sigs.k8s.io/prow/pkg/cron"
	pkgflagutil "sigs.k8s.io/prow/pkg/flagutil"
	prowflagutil "sigs.k8s.io/prow/pkg/flagutil"
	configflagutil "sigs.k8s.io/prow/pkg/flagutil/config"
	"sigs.k8s.io/prow/pkg/interrupts"
	"sigs.k8s.io/prow/pkg/kube"
	"sigs.k8s.io/prow/pkg/logrusutil"
	"sigs.k8s.io/prow/pkg/metrics"
	"sigs.k8s.io/prow/pkg/pjutil"
	"sigs.k8s.io/prow/pkg/pjutil/pprof"
)

const (
	defaultTickInterval = time.Minute
	maxRetries          = 10
)

type options struct {
	config configflagutil.ConfigOptions

	kubernetes             prowflagutil.KubernetesOptions
	instrumentationOptions prowflagutil.InstrumentationOptions
	controllerManager      prowflagutil.ControllerManagerOptions
	dryRun                 bool
}

func gatherOptions(fs *flag.FlagSet, args ...string) options {
	var o options

	fs.BoolVar(&o.dryRun, "dry-run", true, "Whether or not to make mutating API calls to Kubernetes.")
	o.config.AddFlags(fs)
	o.kubernetes.AddFlags(fs)
	o.instrumentationOptions.AddFlags(fs)
	o.controllerManager.TimeoutListingProwJobsDefault = 60 * time.Second
	o.controllerManager.AddFlags(fs)

	fs.Parse(args)
	return o
}

func (o *options) Validate() error {
	for _, group := range []pkgflagutil.OptionGroup{&o.kubernetes, &o.config, &o.controllerManager} {
		if err := group.Validate(o.dryRun); err != nil {
			return err
		}
	}

	return nil
}

func main() {
	logrusutil.ComponentInit()

	o := gatherOptions(flag.NewFlagSet(os.Args[0], flag.ExitOnError), os.Args[1:]...)
	if err := o.Validate(); err != nil {
		logrus.WithError(err).Fatal("Invalid options")
	}

	defer interrupts.WaitForGracefulShutdown()

	pprof.Instrument(o.instrumentationOptions)

	configAgent, err := o.config.ConfigAgent()
	if err != nil {
		logrus.WithError(err).Fatal("Error starting config agent.")
	}

	cfg, err := o.kubernetes.InfrastructureClusterConfig(o.dryRun)
	if err != nil {
		logrus.WithError(err).Fatal("Failed to get prowjob kubeconfig")
	}
	cluster, err := cluster.New(cfg, func(o *cluster.Options) {
		o.Cache.DefaultNamespaces = map[string]cache.Config{
			configAgent.Config().ProwJobNamespace: {},
		}
		o.Cache.DefaultTransform = pjutil.TrimCachedProwJob
	})
	if err != nil {
		logrus.WithError(err).Fatal("Failed to construct prowjob client")
	}
	// Trigger cache creation for ProwJobs so the following cacheSync actually does something. If we don't
	// do this here, the first List request for ProwJobs will transiently trigger cache creation and sync,
	// which doesn't allow us to fail the binary if it doesn't work.
	if _, err := cluster.GetCache().GetInformer(interrupts.Context(), &prowapi.ProwJob{}); err != nil {
		logrus.WithError(err).Fatal("Failed to get a prowjob informer")
	}
	interrupts.Run(func(ctx context.Context) {
		if err := cluster.Start(ctx); err != nil {
			logrus.WithError(err).Fatal("Controller failed to start")
		}
		logrus.Info("Controller finished gracefully.")
	})
	mgrSyncCtx, mgrSyncCtxCancel := context.WithTimeout(context.Background(), o.controllerManager.TimeoutListingProwJobs)
	defer mgrSyncCtxCancel()
	if synced := cluster.GetCache().WaitForCacheSync(mgrSyncCtx); !synced {
		logrus.Fatal("Timed out waiting for cache sync")
	}

	// start a cron
	cr := cron.New()
	cr.Start()

	prometheus.MustRegister(configAgent)
	metrics.ExposeMetrics("horologium", configAgent.Config().PushGateway, o.instrumentationOptions.MetricsPort)

	tickInterval := defaultTickInterval
	if configAgent.Config().Horologium.TickInterval != nil {
		tickInterval = configAgent.Config().Horologium.TickInterval.Duration
	}
	interrupts.TickLiteral(func() {
		start := time.Now()
		stats, err := sync(cluster.GetClient(), configAgent.Config(), cr, start)
		if err != nil {
			logrus.WithError(err).Error("Error syncing periodic jobs.")
		}
		logrus.WithFields(stats.fields()).WithField("duration", time.Since(start)).Info("Synced periodic jobs")
	}, tickInterval)
}

type cronClient interface {
	SyncConfig(cfg *config.Config) error
	QueuedJobs() []string
}

// syncStats summarises one sync. Per-job decisions are logged at trace level
// only, since there is one log line per periodic per tick.
type syncStats struct {
	// triggered is the number of ProwJobs created.
	triggered int
	// cronNotQueued is the number of cron periodics whose schedule has not fired.
	cronNotQueued int
	// notDue is the number of periodics evaluated but not yet due.
	notDue int
}

func (s syncStats) fields() logrus.Fields {
	return logrus.Fields{
		"periodics-triggered":       s.triggered,
		"cron-periodics-not-queued": s.cronNotQueued,
		"periodics-not-due":         s.notDue,
	}
}

// intervalPhase returns a stable offset in [0, interval) for a job, derived
// only from its name. Two jobs with different names get independent phases;
// the same job gets the same phase on every horologium in every process.
func intervalPhase(name string, interval time.Duration) time.Duration {
	if interval <= 0 {
		return 0
	}
	h := fnv.New64a()
	// Hash.Write never returns an error.
	_, _ = h.Write([]byte(name))
	return time.Duration(h.Sum64() % uint64(interval))
}

// lastAnchoredTick returns the most recent scheduled time at or before now,
// where the scheduled times are k*interval + phase counted from the Unix epoch.
func lastAnchoredTick(now time.Time, interval, phase time.Duration) time.Time {
	offset := now.UnixNano() - int64(phase)
	// Go's % keeps the sign of the dividend; floor the result so that instants
	// before the Unix epoch land on the grid point at or before them too.
	rem := offset % int64(interval)
	if rem < 0 {
		rem += int64(interval)
	}
	return time.Unix(0, offset-rem+int64(phase))
}

func sync(prowJobClient ctrlruntimeclient.Client, cfg *config.Config, cr cronClient, now time.Time) (syncStats, error) {
	var stats syncStats
	jobs := &prowapi.ProwJobList{}
	if err := prowJobClient.List(context.TODO(), jobs, ctrlruntimeclient.InNamespace(cfg.ProwJobNamespace)); err != nil {
		return stats, fmt.Errorf("error listing prow jobs: %w", err)
	}
	latestJobs := pjutil.GetLatestProwJobs(jobs.Items, prowapi.PeriodicJob)

	if err := cr.SyncConfig(cfg); err != nil {
		logrus.WithError(err).Error("Error syncing cron jobs.")
	}

	cronTriggers := sets.New[string]()
	for _, job := range cr.QueuedJobs() {
		cronTriggers.Insert(job)
	}

	var errs []error
	for _, p := range cfg.Periodics {
		j, previousFound := latestJobs[p.Name]
		logger := logrus.WithFields(logrus.Fields{
			"job":            p.Name,
			"previous-found": previousFound,
		})

		var shouldTrigger = false
		switch {
		case p.Cron == "": // no cron expression is set, we use interval to trigger
			if j.Complete() {
				switch {
				case p.MinimumInterval != "":
					// minimum_interval is defined relative to the previous run's
					// completion, so it is deliberately not anchored.
					shouldTrigger = now.Sub(j.Status.CompletionTime.Time) > p.GetMinimumInterval()
				case cfg.Horologium.SpreadIntervalPeriodics && p.GetInterval() > 0:
					tick := lastAnchoredTick(now, p.GetInterval(), intervalPhase(p.Name, p.GetInterval()))
					shouldTrigger = j.Status.StartTime.Time.Before(tick)
				default:
					shouldTrigger = now.Sub(j.Status.StartTime.Time) > p.GetInterval()
				}
			}
		case cronTriggers.Has(p.Name):
			shouldTrigger = j.Complete()
		default:
			// A cron periodic whose schedule has not fired yet.
			stats.cronNotQueued++
			logger.Trace("Skipping cron periodic")
			continue
		}
		if !shouldTrigger {
			logger.Trace("Trigger time has not yet been reached.")
		}

		var labels map[string]string
		if p.Labels != nil {
			labels = make(map[string]string)
			maps.Copy(labels, p.Labels)
		}

		if !previousFound || shouldTrigger || shouldTriggerFailedRun(j, p, now, logger, &labels) {
			prowJob := pjutil.NewProwJob(pjutil.PeriodicSpec(p), labels, p.Annotations,
				pjutil.RequireScheduling(cfg.Scheduler.Enabled))
			prowJob.Namespace = cfg.ProwJobNamespace
			logger.WithFields(logrus.Fields{
				"should-trigger": shouldTrigger,
				"previous-found": previousFound,
			}).WithFields(
				pjutil.ProwJobFields(&prowJob),
			).Info("Triggering new run.")
			if err := prowJobClient.Create(context.TODO(), &prowJob); err != nil {
				errs = append(errs, err)
			} else {
				stats.triggered++
			}
		} else {
			stats.notDue++
		}
	}

	if len(errs) > 0 {
		return stats, fmt.Errorf("failed to create %d prowjobs: %v", len(errs), errs)
	}
	return stats, nil
}

func shouldTriggerFailedRun(j v1.ProwJob, p config.Periodic, now time.Time, logger *logrus.Entry, labels *map[string]string) bool {
	if p.Retry == nil {
		return false
	}
	if !j.Complete() && !p.Retry.RunAll {
		return false
	}
	runCount := 1

	countLabel, exists := j.Labels[kube.ReRunLabel]
	if exists {
		count, err := strconv.Atoi(countLabel)
		if err != nil {
			logger.WithFields(logrus.Fields{}).WithFields(
				pjutil.ProwJobFields(&j),
			).Warn("Failed to convert label value.")
			return false
		}
		runCount = count + 1
	}

	maxForJob := min(p.Retry.Attempts, maxRetries)
	if runCount > maxForJob {
		return false
	}

	lastRunTime := j.Status.StartTime.Time
	if now.Sub(lastRunTime) <= p.Retry.GetInterval() {
		return false
	}

	if !p.Retry.RunAll && j.Status.State == v1.SuccessState {
		return false
	}

	if *labels == nil {
		*labels = make(map[string]string)
	}
	(*labels)[kube.ReRunLabel] = strconv.Itoa(runCount)

	logger.WithFields(logrus.Fields{
		"attempt": strconv.Itoa(runCount),
		"run_all": p.Retry.RunAll,
	}).Debug("Job marked to be retried")

	return true
}
