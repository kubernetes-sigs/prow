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
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/yaml"
)

const fallbackConfigMapDataKey = "clusters.yaml"

func (e *External) fallbackCluster(ctx context.Context) (string, error) {
	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	var cm corev1.ConfigMap
	if err := e.fallbackReader.Get(readCtx, e.fallbackKey, &cm); err != nil {
		return "", fmt.Errorf("read fallback ConfigMap %s: %w", e.fallbackKey, err)
	}
	var entries []any
	if err := yaml.UnmarshalStrict([]byte(cm.Data[fallbackConfigMapDataKey]), &entries); err != nil {
		return "", fmt.Errorf("parse fallback ConfigMap %s: %w", e.fallbackKey, err)
	}
	aliases := sets.New[string]()
	for _, entry := range entries {
		alias, ok := entry.(string)
		if !ok || alias == "" || strings.TrimSpace(alias) != alias {
			return "", fmt.Errorf("fallback ConfigMap %s contains an invalid cluster alias", e.fallbackKey)
		}
		aliases.Insert(alias)
	}
	if len(aliases) == 0 {
		return "", errors.New("fallback ConfigMap has no cluster aliases")
	}
	clusters := aliases.UnsortedList()
	return clusters[rand.IntN(len(clusters))], nil
}
