/*
Copyright 2024 The Kubernetes Authors.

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

package strategy

import (
	"context"

	"github.com/sirupsen/logrus"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	prowv1 "sigs.k8s.io/prow/pkg/apis/prowjobs/v1"
	"sigs.k8s.io/prow/pkg/config"
)

// Result is an answer that came out of a scheduling strategy
type Result struct {
	// A candidate cluster, the chosen one
	Cluster string
}

// Interface is an interface over scheduling strategies
type Interface interface {
	Schedule(context.Context, *prowv1.ProwJob) (Result, error)
}

// Get gets a scheduling strategy in accordance to configuration. It defaults
// to Passthrough strategy if none has been configured.
func Get(cfg *config.Config, log *logrus.Entry) Interface {
	return Factory{}.Get(cfg, log)
}

// Factory supplies dependencies to the selected scheduling strategy.
type Factory struct {
	FallbackReader client.Reader
}

// Get selects the scheduling strategy and configures it for the current Prow configuration.
func (f Factory) Get(cfg *config.Config, log *logrus.Entry) Interface {
	if cfg.Scheduler.Failover != nil {
		return NewFailover(*cfg.Scheduler.Failover)
	}
	if external := cfg.Scheduler.External; external != nil {
		selected := NewExternal(*external, log)
		if external.FallbackConfigMap != "" {
			selected.fallbackReader = f.FallbackReader
			selected.fallbackKey = types.NamespacedName{
				Namespace: cfg.ProwJobNamespace,
				Name:      external.FallbackConfigMap,
			}
		}
		return selected
	}
	return &Passthrough{}
}

// Passthrough is the backward compatible, transparent scheduling strategy, and in fact
// it pretends a scheduler didn't exist at all. This strategy assumes a cluster has
// been assigned to a ProwJob at the time it was defined.
type Passthrough struct {
}

var _ Interface = &Passthrough{}

func (p *Passthrough) Schedule(_ context.Context, pj *prowv1.ProwJob) (Result, error) {
	return Result{Cluster: pj.Spec.Cluster}, nil
}
