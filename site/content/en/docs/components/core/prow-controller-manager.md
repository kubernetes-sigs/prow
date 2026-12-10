---
title: "Prow-Controller-Manager"
weight: 50
description: >
  
---

`prow-controller-manager` manages the job execution and lifecycle for jobs running in k8s.

It currently acts as a replacement for [Plank].

It is intended to eventually replace other components, such as [Sinker] and [Crier].
See the tracking issue [#17024](https://github.com/kubernetes/test-infra/issues/17024) for details.

### Advantages

- Eventbased rather than cronbased, hence reacting much faster to changes in prowjobs or pods
- Per-Prowjob retrying, meaning genuinely broken prowjobs will not be retried forever and transient errors will be retried much quicker
- Uses a cache for the build cluster rather than doing a LIST every 30 seconds, reducing the load on the build clusters api server

### Exclusion with other components

This is mutually exclusive with only [Plank].
Only one of them may have more than zero replicas at the same time.

### Usage
```bash
$ go run ./cmd/prow-controller-manager --help
```

### Configuration

* [Deployment and RBAC manifest](https://github.com/kubernetes/k8s.io/blob/main/kubernetes/gke-prow/prow/prow-controller-manager.yaml)

#### External scheduler fallback

Set `scheduler.external.fallback_config_map` in the Prow configuration to enable a shared fallback pool for the external scheduler. Create the named ConfigMap in `prowjob_namespace` and grant the controller manager service account `get` on that ConfigMap.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: scheduler-fallback
  namespace: prow
data:
  clusters.yaml: |
    - build-a
    - build-b
```

When the external scheduler returns no usable assignment, the controller reads the ConfigMap and chooses uniformly among the distinct aliases. This choice takes precedence over the job's configured cluster. If the ConfigMap cannot be read or has an empty or invalid list, Prow uses the job's configured cluster.

Include only configured cluster aliases that are acceptable best-effort destinations for jobs handled by the external scheduler.

[Plank]: /docs/components/deprecated/plank/
[Sinker]: /docs/components/core/sinker/
[Crier]: /docs/components/core/crier/
