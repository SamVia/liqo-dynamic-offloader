# Metrics & Observability

This document lists the Prometheus metrics exposed by `liqo-dynamic-offloader` and surrounding `controller-runtime` and Liqo components. When `metrics.enabled=true` is set in the Helm chart, the manager binds its metrics listener to `127.0.0.1:8080` and exposes it to the cluster over HTTPS (`:8443`) through `kube-rbac-proxy`, alongside a `metrics-reader` `ClusterRole` and a Prometheus Operator `ServiceMonitor`.

> **Note:** The metrics and PromQL queries below were tested with [k8s-metrics-explorer](https://github.com/SamVia/k8s-metrics-explorer).

## Scraping & Manual Verification (`:8443`)

`kube-rbac-proxy` authenticates incoming Bearer tokens via Kubernetes `TokenReview` and checks via `SubjectAccessReview` that the caller has `get` permission on the `/metrics` non-resource URL (granted by the chart's `<fullname>-metrics-reader` `ClusterRole`).

To verify the `:8443` HTTPS endpoint manually (assuming the chart is installed as `liqo-dynamic-offloader` in `liqo-system` with `--set metrics.enabled=true`):

```bash
NS=liqo-system

# 1. Bind a test ServiceAccount to the chart's metrics-reader ClusterRole
kubectl create serviceaccount metrics-client -n "$NS"
kubectl create clusterrolebinding metrics-client-reader \
  --clusterrole=liqo-dynamic-offloader-liqo-dynamic-offloader-metrics-reader \
  --serviceaccount="${NS}:metrics-client"

# 2. Mint a short-lived Bearer token and query :8443 via kube-rbac-proxy
TOKEN=$(kubectl create token metrics-client -n "$NS")
kubectl port-forward -n "$NS" deployment/liqo-dynamic-offloader 8443:8443 >/dev/null 2>&1 &
PF_PID=$!
sleep 2

curl -sk -H "Authorization: Bearer $TOKEN" https://localhost:8443/metrics | grep -E '^liqo_'

# 3. Clean up the port-forward and temporary RBAC resources
kill "$PF_PID"
kubectl delete clusterrolebinding metrics-client-reader
kubectl delete serviceaccount metrics-client -n "$NS"
```

*(For Prometheus Operator deployments, bind your Prometheus `ServiceAccount` to `<fullname>-metrics-reader` if its existing `ClusterRole` does not already include `nonResourceURLs: ["/metrics"]`.)*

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
