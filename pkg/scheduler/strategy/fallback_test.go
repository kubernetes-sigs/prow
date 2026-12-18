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

package strategy

import (
	"context"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/prow/pkg/config"
	"sigs.k8s.io/yaml"
)

type countingFallbackReader struct {
	client.Reader
	reads int
}

func (r *countingFallbackReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	r.reads++
	return r.Reader.Get(ctx, key, obj, opts...)
}

func fallbackTestConfig() *config.Config {
	return &config.Config{ProwConfig: config.ProwConfig{
		ProwJobNamespace: "prow",
		Scheduler: config.Scheduler{External: &config.ExternalScheduling{
			FallbackConfigMap: "fallback",
			Cache: config.ExternalSchedulingCache{
				EntryTimeoutInterval: &metav1.Duration{Duration: time.Minute},
				CleanupInterval:      &metav1.Duration{Duration: time.Hour},
			},
		}},
	}}
}

func fallbackTestClient(t *testing.T, cfg *config.Config, aliases []string) client.Client {
	t.Helper()
	data, err := yaml.Marshal(aliases)
	if err != nil {
		t.Fatal(err)
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: cfg.ProwJobNamespace,
			Name:      cfg.Scheduler.External.FallbackConfigMap,
		},
		Data: map[string]string{fallbackConfigMapDataKey: string(data)},
	}
	return fake.NewClientBuilder().WithObjects(cm).Build()
}

func TestFallbackReadsUpdatedConfigMap(t *testing.T) {
	cfg := fallbackTestConfig()
	reader := fallbackTestClient(t, cfg, []string{"build-a"})
	factory := Factory{FallbackReader: reader}
	external := factory.Get(cfg, logrus.NewEntry(logrus.New())).(*External)

	ctx := t.Context()
	cluster, err := external.fallbackCluster(ctx)
	if err != nil || cluster != "build-a" {
		t.Fatalf("initial cluster = %q, err = %v, want build-a", cluster, err)
	}
	var cm corev1.ConfigMap
	if err := reader.Get(ctx, external.fallbackKey, &cm); err != nil {
		t.Fatal(err)
	}
	cm.Data[fallbackConfigMapDataKey] = "[build-b]"
	if err := reader.Update(ctx, &cm); err != nil {
		t.Fatal(err)
	}
	cluster, err = external.fallbackCluster(ctx)
	if err != nil || cluster != "build-b" {
		t.Fatalf("updated cluster = %q, err = %v, want build-b", cluster, err)
	}

	cm.Data[fallbackConfigMapDataKey] = "[build-b, false]"
	if err := reader.Update(ctx, &cm); err != nil {
		t.Fatal(err)
	}
	if _, err := external.fallbackCluster(ctx); err == nil {
		t.Fatal("expected malformed ConfigMap to fail")
	}
	if err := reader.Delete(ctx, &cm); err != nil {
		t.Fatal(err)
	}
	if _, err := external.fallbackCluster(ctx); err == nil {
		t.Fatal("expected missing ConfigMap to fail")
	}
}
