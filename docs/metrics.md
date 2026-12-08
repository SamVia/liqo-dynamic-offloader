# Metrics & Observability

This document lists the Prometheus metrics exposed by `liqo-dynamic-offloader` and surrounding `controller-runtime` and Liqo components. When `metrics.enabled=true` is set in the Helm chart, metrics are served over HTTPS (`:8443`) through `kube-rbac-proxy` alongside a Prometheus Operator `ServiceMonitor`.

> **Note:** The metrics and PromQL queries below were tested with [k8s-metrics-explorer](https://github.com/SamVia/k8s-metrics-explorer).

## 1. Custom Operator Metrics

Registered directly by the Trap and Cleanup controllers:

| Metric | Type | What it tracks & what to look for |
| --- | --- | --- |
| `liqo_trap_offloadings_created_total` | Counter | `NamespaceOffloading` policies created by the Trap Controller. Increments each time a non-offloaded namespace receives remote pods in `OffloadingBackOff`. |
| `liqo_cleanup_namespaces_total` | Counter | Idle `NamespaceOffloading` policies deleted by the Cleanup Controller. Rising alongside `liqo_trap_offloadings_created_total` confirms namespaces return to default isolation after workloads finish. |
| `liqo_cleanup_active_remote_pods` | Gauge | Active or terminating remote pods per `namespace`. Remains `> 0` throughout graceful shutdown and drops to `0` right when the `--cleanup-delay` countdown begins. |

## 2. Controller & Workqueue Metrics

Standard `controller-runtime` metrics (labeled by `controller="liqo-trap"` and `controller="liqo-cleanup"`):

| Metric | Type | What it tracks & what to look for |
| --- | --- | --- |
| `controller_runtime_reconcile_errors_total` | Counter | Failed reconciliation attempts per controller. Should stay at `0` under healthy API connectivity and RBAC permissions. |
| `controller_runtime_reconcile_time_seconds` | Histogram | Per-pass reconciliation latency. Stays in the millisecond range because backoff waits requeue items instead of sleeping in the worker. |
| `workqueue_depth` | Gauge | Queued events waiting for a worker. A baseline near `0` indicates the controllers keep up with pod churn. |
| `workqueue_unfinished_work_seconds` | Gauge | Time spent in currently executing reconciliations. Confirms `--trap-backoff` and `--cleanup-delay` timers yield workers cleanly rather than blocking the queue. |

## 3. Liqo Peer & Webhook Metrics

Useful Liqo metrics when correlating offloading behavior with cross-cluster connectivity:

| Metric | Type | What it tracks & what to look for |
| --- | --- | --- |
| `liqo_peer_is_connected` | Gauge | Tunnel health (`1` = connected) between local and remote clusters; check first if offloaded pods stay `Pending`. |
| `liqo_peer_latency_us` | Gauge | Inter-cluster round-trip latency in microseconds, helpful for separating network delay from control-plane reconciliation time. |
| `liqo_peer_transmit_bytes_total` | Counter | Outbound throughput across the Liqo gateway, confirming active cross-cluster traffic once pods start remotely. |
| `controller_runtime_webhook_latency_seconds` | Histogram | Liqo admission webhook latency when `NamespaceOffloading` resources and reflected pods are mutated or validated. |

## 4. Process Runtime Metrics

Go runtime and OS process metrics exported on the same endpoint:

| Metric | Type | What it tracks & what to look for |
| --- | --- | --- |
| `process_resident_memory_bytes` | Gauge | Resident memory (RSS) of the manager process; a flat baseline over repeated offload/cleanup cycles rules out informer or cache leaks. |
| `process_cpu_seconds_total` | Counter | Cumulative CPU time consumed while watching cluster-wide pod events. |
| `go_goroutines` | Gauge | Active goroutines; verifies reconciler workers stay bounded under load. |

## Sample PromQL Queries

**Namespace policy cleanups (rate):**

```promql
sum(rate(liqo_cleanup_namespaces_total[1m]))
```

**Namespaces with active remote pods:**

```promql
liqo_cleanup_active_remote_pods > 0
```

**Reconciliation error rate by controller:**

```promql
sum by (controller) (rate(controller_runtime_reconcile_errors_total[1m]))
```

**Cross-cluster gateway throughput (bytes/s):**

```promql
sum(rate(liqo_peer_transmit_bytes_total[1m]) + rate(liqo_peer_receive_bytes_total[1m]))
```