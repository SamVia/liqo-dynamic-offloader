<p align="center">
  <img src="./assets/logo.png" width="150" alt="Liqo Dynamic Offloader Logo">
</p>

# liqo-dynamic-offloader

An event-driven Kubernetes operator that automates the lifecycle of [Liqo](https://liqo.io/) offloaded namespaces. It makes it possible to enable namespace offloading on demand only when remote workloads require it, and automatically remove it once it is no longer needed, reducing the manual configuration currently required by Liqo.

The operator watches pod updates and the state reported by the Liqo Virtual Kubelet: whenever a workload targets a remote cluster in a non-offloaded namespace (`OffloadingBackOff`), it provisions the required `NamespaceOffloading` policy, triggers workload synchronization, and revokes the policy after a configurable grace period once all remote pods complete.

Compared to pre-offloading a namespace manually, on-demand offloading adds ~0.5 s to the first remote pod in a namespace and no measurable overhead to subsequent pods (see [Startup Latency Benchmark](./docs/startup_latency_benchmark.md)).

## Overview

Liqo keeps namespaces isolated until a `NamespaceOffloading` resource exists. If a pod is scheduled to a remote virtual node without this policy, the Virtual Kubelet rejects the reflection, and the pod may manifest the `OffloadingBackOff` lock in its pod status or in a container's waiting state.

`liqo-dynamic-offloader` solves this issue without requiring static configurations for each namespace:

```mermaid
flowchart LR
    A["Pod scheduled to virtual node<br/>(OffloadingBackOff)"] --> B["Trap Controller creates<br/>NamespaceOffloading"]
    B --> C["Pod reflects & runs<br/>on remote cluster"]
    C --> D["Remote pods finish<br/>(graceful shutdown tracked)"]
    D --> E["Cleanup Controller revokes<br/>policy after grace period"]
```

1. Watches for pods entering `OffloadingBackOff` in allowed namespaces.
2. Creates a `NamespaceOffloading` policy targeting the configured remote clusters.
3. Patches `dynamic-offloader.liqo.io/force-sync` on the pod if it remains stuck after `--trap-backoff`, triggering in-place synchronization without deleting the pod.
4. Tracks active and terminating remote pods per offloaded namespace.
5. Starts a durable countdown once no remote pods remain and deletes the `NamespaceOffloading` policy after `--cleanup-delay`.

## Architecture

`main.go` runs a single `controller-runtime` manager with two reconcilers.

### Trap Controller

The **Trap Controller** watches `Pod` creations and updates. A pod is considered trapped when `OffloadingBackOff` appears in `status.reason`, a container's waiting state, or an init container's waiting state.

Excluded namespaces, terminating pods, and pods controlled by a `DaemonSet` are skipped immediately: a DaemonSet reaches the virtual node only because it runs on every node, so its pods must not enable offloading for the whole namespace. For eligible namespaces, the controller:

* Creates `NamespaceOffloading/offloading` in the pod's namespace with `namespaceMappingStrategy: DefaultName` and `podOffloadingStrategy: LocalAndRemote`, labeled `dynamic-offloader.liqo.io/auto-created=true` so the Cleanup Controller can tell it apart from policies created by hand, and with the standard `app.kubernetes.io/managed-by=liqo-dynamic-offloader` label.
* Restricts `clusterSelector` via `liqo.io/remote-cluster-id` when `--target-cluster-ids` is set; otherwise delegates cluster selection to Liqo.
* Requeues after `--trap-backoff` so Liqo's admission and namespace mapping controllers can provision the remote namespace.
* Re-reads the pod after the wait and patches `dynamic-offloader.liqo.io/force-sync` only if it is still in `OffloadingBackOff` (if Liqo already reflected the pod during the backoff, nothing is mutated).

Force-sync retries on the same pod back off exponentially (`--trap-backoff`, doubled each attempt up to 5 minutes) and stop after `--trap-max-force-sync` attempts with a `ForceSyncLimitReached` warning event on the pod. If an existing policy is mid-deletion, the controller waits for deletion to finish before recreating it. If the policy already exists, it respects a namespace-level remediation cooldown. `--dry-run` logs intended actions without mutating cluster state.

### Cleanup Controller

The **Cleanup Controller** watches pod events that affect remote workload counts: creation, deletion, phase transitions, node assignment, and `DeletionTimestamp` updates. It also watches the creation of `NamespaceOffloading` policies: at startup every existing policy is evaluated, so a namespace left without pods while the operator was down, or whose countdown was interrupted by a restart or a leader failover, is still cleaned up.

By default (`--cleanup-auto-created-only=true`) only the policies created by the Trap Controller, labeled `dynamic-offloader.liqo.io/auto-created=true`, are cleaned up. Policies created by hand, for example with `liqoctl offload namespace`, are left untouched.

In each namespace with `NamespaceOffloading/offloading`, a pod counts as active if it:

* Runs on a remote virtual node,
* Targets a remote cluster via `kubernetes.io/hostname`, `liqo.io/remote-cluster-id`, or `liqo.io/type=virtual-node`, in its `nodeSelector` or in its required `nodeAffinity` (only when every alternative leads to a remote node, so the "remote cluster or local node" affinity that Liqo adds to pods does not count),
* Is `Pending` while destined for a remote virtual node, or
* Is terminating (`DeletionTimestamp` set), keeping offloading active throughout graceful shutdown.

Pods controlled by a `DaemonSet` are not counted, so they never keep a policy alive on their own.

When the active count reaches zero, the controller records `dynamic-offloader.liqo.io/empty-since` on the policy and requeues after `--cleanup-delay`. Any new remote pod clears the timestamp. Once the full delay elapses with zero remote pods, the controller deletes the policy and emits a `SuccessfulCleanup` event.

## Features

### Configuration Flags

The operator is configured through command-line flags (mapped under `config.*` in the Helm chart):

| Flag | Description | Default |
| --- | --- | --- |
| `--target-cluster-ids` | Comma-separated Liqo cluster IDs. Empty delegates selection to Liqo. | *(empty)* |
| `--allowed-namespaces` | Comma-separated namespace glob patterns to allow (e.g. `tenant-*`). Empty allows all. | *(empty)* |
| `--excluded-namespaces` | Comma-separated namespaces to ignore. Supports glob patterns such as `tenant-*`. Setting it replaces the default list. | `kube-*,*-system,openshift-*` |
| `--trap-whitelist-labels` | Namespace `key=value` labels required to enable Trap remediation. | *(empty)* |
| `--trap-blacklist-labels` | Namespace `key=value` labels that disable Trap remediation. | *(empty)* |
| `--cleanup-whitelist-labels` | Namespace `key=value` labels required to enable Cleanup. | *(empty)* |
| `--cleanup-blacklist-labels` | Namespace `key=value` labels that disable Cleanup. | *(empty)* |
| `--trap-backoff` | Wait duration before rechecking a trapped pod. | `2s` |
| `--trap-max-force-sync` | Force-sync attempts per trapped pod before giving up. `0` means unlimited. | `5` |
| `--cleanup-delay` | Countdown before deleting an empty offloading policy. `0` disables automatic cleanup. A short value restores namespace isolation quickly; recreating the policy later costs about 0.5 s (see the startup latency benchmark). | `30s` |
| `--cleanup-auto-created-only` | Cleans up only the policies created by the Trap Controller (`dynamic-offloader.liqo.io/auto-created=true`). `false` also cleans up policies created by hand. | `true` |
| `--enable-trap` | Enables the LiqoTrap controller (auto-offloading of trapped pods). | `true` |
| `--enable-cleanup` | Enables the LiqoCleanup controller (auto-removal of empty offloading policies). | `true` |
| `--metrics-bind-address` | Address the Prometheus metrics endpoint binds to. Use `0` to disable. | `:8080` |
| `--dry-run` | Logs intended actions without modifying cluster state. | `false` |
| `--leader-election-namespace` | Namespace for the leader-election `Lease` (set to the release namespace by the Helm chart). | `default` |

### High Availability

Leader election is enabled via `controller-runtime` using lock ID `liqo-auto-healing-lock`, stored as a `Lease` in `--leader-election-namespace`. Multiple replicas can run concurrently: only the active leader reconciles resources while standby replicas wait to take over on failure.

### Observability

The controllers register custom Prometheus metrics alongside standard `controller-runtime` workqueue metrics (see [docs/metrics.md](./docs/metrics.md)):

* `liqo_trap_offloadings_created_total`: Counter of `NamespaceOffloading` policies created by the Trap Controller.
* `liqo_cleanup_namespaces_total`: Counter of idle offloading policies deleted by the Cleanup Controller.
* `liqo_cleanup_active_remote_pods{namespace="..."}`: Gauge of active or terminating remote pods per namespace.

## Startup Latency Benchmark

End-to-end startup time from `kubectl apply` of a 1-replica `Deployment` (`registry.k8s.io/pause:3.10`, pre-cached on the remote node) until the deployment reports `Available` on the remote cluster (`kind` v1.35.0, Liqo v1.3.0, `--trap-backoff=2s`, 30 runs per scenario):

| Scenario | Min | Median | Mean (± stddev) | Max | vs. Baseline |
| --- | --- | --- | --- | --- | --- |
| Manual offload before deploy (baseline) | 1.83 s | 2.09 s | 2.12 s (±0.18 s) | 2.70 s | - |
| Dynamic offloader, first pod (cold) | 2.16 s | 2.60 s | 2.61 s (±0.23 s) | 3.00 s | +0.50 s |
| Dynamic offloader, second pod (warm) | 1.77 s | 1.94 s | 1.97 s (±0.19 s) | 2.89 s | -0.15 s |

Only the first pod in a non-offloaded namespace pays the ~0.5 s cost of provisioning `NamespaceOffloading` and the remote namespace; subsequent pods start at baseline speed. Methodology and reproduction steps with [`scripts/9-benchmark-startup.sh`](./scripts/9-benchmark-startup.sh) are in [docs/startup_latency_benchmark.md](./docs/startup_latency_benchmark.md).

## Prerequisites

* Docker
* [kind](https://kind.sigs.k8s.io/)
* `kubectl` and Helm 3
* `liqoctl` v1.3.0 or newer
* Go 1.27+ (for local builds and tests)
* Bash, WSL, or Git Bash on Windows

## Helm Deployment

The Helm chart in [`charts/liqo-dynamic-offloader`](./charts/liqo-dynamic-offloader) deploys the controller `Deployment`, `ServiceAccount`, RBAC manifests, and optional `kube-rbac-proxy` metrics `Service` + `ServiceMonitor`.

Validate and render the chart:

```bash
helm lint charts/liqo-dynamic-offloader
helm template liqo-dynamic-offloader charts/liqo-dynamic-offloader --namespace liqo-system
```

Install or upgrade the operator:

```bash
helm upgrade --install liqo-dynamic-offloader \
  charts/liqo-dynamic-offloader \
  --namespace liqo-system \
  --create-namespace \
  --set image.tag=0.2.0 \
  --set config.targetClusterIDs=cluster-remote
```

For label-based policy filters, pass `--set-string`:

```bash
helm upgrade --install liqo-dynamic-offloader \
  charts/liqo-dynamic-offloader \
  --namespace liqo-system \
  --create-namespace \
  --set-string config.trapBlacklistLabels=dynamic-offloader.liqo.io/ignore-trap=true \
  --set-string config.cleanupBlacklistLabels=dynamic-offloader.liqo.io/ignore-cleanup=true
```

Webhook values in `values.yaml` are reserved for a future release; the current controller does not expose a webhook server, so keep `webhook.enabled=false`.

## Examples & Validation Guides

Each guide in [`docs/`](./docs) can be followed step-by-step with copy-pasteable `kubectl`, `liqoctl`, and `helm` commands, or executed automatically with its companion script in [`scripts/`](./scripts):

| Guide | What it demonstrates | Automation script |
| --- | --- | --- |
| [Namespace Isolation Baseline](./docs/demo_base.md) | Provisioning a two-cluster `kind` + Liqo playground and observing `OffloadingBackOff` / `ReflectionDisabled` without a `NamespaceOffloading` policy | [`1-setup.sh`](./scripts/1-setup.sh), [`2-demo.sh`](./scripts/2-demo.sh) |
| [On-Demand Offloading & Cleanup (Local)](./docs/demo_advanced.md) | Running the operator from source (`make run`), in-place `force-sync` pod recovery, and idle policy revocation | [`2-demo.sh`](./scripts/2-demo.sh), [`4-locale.sh`](./scripts/4-locale.sh) |
| [In-Cluster Helm & Filtering Policies](./docs/demo_complete.md) | Deploying via Helm with glob/label namespace filters (`demo-allowed`, `demo-system`, `demo-labeled`), policy revocation, and Prometheus metrics | [`3-demo-complete.sh`](./scripts/3-demo-complete.sh) |
| [Edge Cases & Multi-Cluster Spread](./docs/edge_cases_resilience_testing.md) | Downtime recovery, mid-reconcile pod deletion, multi-cluster concurrency, and `topologySpreadConstraints` across peered clusters | [`5-test-resilience.sh`](./scripts/5-test-resilience.sh) – [`8-test-multi-cluster-spread.sh`](./scripts/8-test-multi-cluster-spread.sh) |
| [Startup Latency Benchmark](./docs/startup_latency_benchmark.md) | Cold-start vs. warm-start pod readiness overhead across 30 runs | [`9-benchmark-startup.sh`](./scripts/9-benchmark-startup.sh) |

To spin up the local `kind` playground and run the full Helm demo in two commands (and reset afterwards):

```bash
chmod +x scripts/*.sh
./scripts/1-setup.sh
./scripts/3-demo-complete.sh
# Reset demo namespaces and releases at any time:
./scripts/0-reset.sh
```

## Automated Tests

Run unit tests for the reconcilers, namespace filters, and predicates:

```bash
go test -race -v ./...
```

The unit suite covers `OffloadingBackOff` detection, pre-existing or deleting policies, force-sync exponential backoff and retry limits, namespace glob/label filters, terminating pods, active/pending remote pod counting, and local pods.

Run the end-to-end Ginkgo suite on two fresh `kind` clusters peered with Liqo:

```bash
make e2e
```

## CI/CD Pipelines

GitHub Actions ([`.github/workflows/ci.yml`](./.github/workflows/ci.yml)) runs on pull requests and pushes affecting the operator, chart, scripts, or Dockerfile:

* `go mod verify`, `go vet`, `golangci-lint` (including `--build-tags e2e`), unit tests with `-race`, and binary build.
* `helm lint` and template rendering.
* `bash -n` syntax checks across `scripts/*.sh`.
* Full Ginkgo E2E suite (`make e2e`) on two `kind` clusters peered with Liqo.
* Container image build and **Trivy** `CRITICAL`/`HIGH` vulnerability scan (non-publishing on pull requests, and gating GHCR publication on `main` and `v*` tags).

Pushes to `main` publish `ghcr.io/samvia/liqo-dynamic-offloader:latest` and commit-SHA tags; version tags (`v0.2.0`) publish `0.2.0` and `0.2` tags. Changes under `charts/` publish chart releases to `gh-pages` via Helm Chart Releaser (bump `version` and `appVersion` in `charts/liqo-dynamic-offloader/Chart.yaml` beforehand).

## Build and Containerization

Regenerate RBAC manifests from Kubebuilder markers:

```bash
make manifests
```

Compile the manager binary to `bin/manager`:

```bash
make build
```

Build a container image locally:

```bash
make docker-build IMG=yourusername/liqo-dynamic-offloader:latest
```

### Pre-built Image (GHCR)

```yaml
    spec:
      containers:
      - name: manager
        image: ghcr.io/samvia/liqo-dynamic-offloader:latest
```

Prefer a pinned version tag (e.g. `ghcr.io/samvia/liqo-dynamic-offloader:0.2.0`) over `latest` for reproducible deployments.

## Repository Structure

```text
.
├── Dockerfile
├── LICENSE
├── Makefile
├── README.md
├── go.mod
├── go.sum
├── main.go
├── main_test.go
├── charts/
│   └── liqo-dynamic-offloader/
├── config/
│   └── rbac/
│       └── role.yaml
├── controllers/
│   ├── filters_test.go
│   ├── liqo_cleanup_controller.go
│   ├── liqo_cleanup_controller_test.go
│   ├── liqo_trap_controller.go
│   ├── liqo_trap_controller_test.go
│   └── predicates_test.go
├── docs/
│   ├── demo_advanced.md
│   ├── demo_base.md
│   ├── demo_complete.md
│   ├── edge_cases_resilience_testing.md
│   ├── metrics.md
│   └── startup_latency_benchmark.md
├── scripts/
│   ├── 0-reset.sh
│   ├── 1-setup.sh
│   ├── 2-demo.sh
│   ├── 3-demo-complete.sh
│   ├── 4-locale.sh
│   ├── 5-test-resilience.sh
│   ├── 6-test-edge-case.sh
│   ├── 7-test-concurrency.sh
│   ├── 8-test-multi-cluster-spread.sh
│   └── 9-benchmark-startup.sh
└── test/
    └── e2e/
        ├── e2e_suite_test.go
        ├── e2e_test.go
        └── helpers_test.go
```

## Security and Operational Notes

* System namespaces matching `--excluded-namespaces` (`kube-*,*-system,openshift-*` by default) are skipped before making API mutations.
* The Trap Controller avoids hot-loops by ignoring terminating pods, respecting per-pod exponential backoff up to `--trap-max-force-sync`, and skipping mutation if Liqo already recovered the pod during `--trap-backoff`.
* The Cleanup Controller never deletes an offloading policy while remote pods (other than `DaemonSet` pods) are active or terminating, or before `--cleanup-delay` expires. By default it never deletes policies it did not create (`--cleanup-auto-created-only`).
* Transient API errors return to `controller-runtime`'s rate-limited workqueue for retry.
* Required RBAC permissions are limited to reading/watching `Nodes`, `Namespaces`, and `Pods` (patching `Namespace` cooldown annotations and `Pod` `force-sync` annotations), managing `NamespaceOffloading` resources, emitting `Events`, and managing leader-election `Leases`.

## License

This project is licensed under the [Apache License 2.0](LICENSE), the same license as [Liqo](https://github.com/liqotech/liqo).
