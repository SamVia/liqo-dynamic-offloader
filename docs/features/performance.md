# Startup Latency Benchmark

[`scripts/9-benchmark-startup.sh`](../../scripts/9-benchmark-startup.sh) measures how much time `liqo-dynamic-offloader` adds to pod startup compared to offloading a namespace manually before deploying workloads.

The script sets up two `kind` clusters peered with Liqo if they are not already running, builds and loads the operator image from the local working tree, runs each scenario in fresh namespaces, and removes its temporary namespaces and Helm release on exit.

## Running the benchmark

Prerequisites: Docker, `kind`, `kubectl`, `helm`, `liqoctl` 1.3+, and Bash (Linux, WSL, or Git Bash).

```bash
chmod +x scripts/9-benchmark-startup.sh
./scripts/9-benchmark-startup.sh [RUNS] [TRAP_BACKOFF] [OUT_FILE]
```

| Argument / Variable | Default | Purpose |
| --- | --- | --- |
| `RUNS` | `5` | Iterations per scenario |
| `TRAP_BACKOFF` | `2s` | Value passed to `--trap-backoff` |
| `OUT_FILE` | `/tmp/liqo-benchmark-results.txt` | File receiving per-run timings and summary stats |
| `REMOTE_CLUSTER` | `cluster-remote` | Environment variable overriding the target cluster ID |

To reproduce the 30-run dataset below:

```bash
./scripts/9-benchmark-startup.sh 30 2s /tmp/liqo-benchmark-results.txt
```

## What is measured

The benchmark compares four cases:

| Scenario | Starting state | Operator | Timed interval |
| --- | --- | --- | --- |
| A. Baseline | Namespace already offloaded (`NamespaceOffloading` `Ready`) | Off | `kubectl apply` Deployment to Deployment `Available` |
| B. Dynamic cold start | Fresh non-offloaded namespace | On (`--trap-backoff=2s`) | `kubectl apply` Deployment to Deployment `Available` |
| C. Post-trap manual recovery | Pod already scheduled and stuck in `OffloadingBackOff` | Off | `liqoctl offload namespace` to Deployment `Available` |
| D. Dynamic warm start | Namespace already offloaded by Scenario B | On | `kubectl apply` second Deployment to Deployment `Available` |

Scenarios A, B, and D time the full path from `kubectl apply` to `Available=True`. Scenario C starts the clock only after the pod is already created, scheduled, and rejected with `OffloadingBackOff`, so it isolates post-trap recovery alone.

To keep measurements focused on control-plane work rather than image downloads or leftovers from earlier iterations:

* Workloads use the `registry.k8s.io/pause` image already cached in the remote `kind` node (`pause:3.10`, `imagePullPolicy: IfNotPresent`), so image pull time is zero and container startup is immediate.
* Elapsed time is read from a monotonic clock (`time.monotonic_ns()`, falling back to `/proc/uptime`) around `kubectl wait --for=condition=Available`, which uses the Kubernetes watch API rather than polling.
* After every run, the script checks `kind-cluster-remote` directly and fails if the reflected pod is not `Running` and `Ready=True`.
* An untimed warmup run is executed before Scenario A and again after deploying the operator (once its logs confirm leader lease acquisition, so the `NamespaceOffloading` informer cache is already synced).
* Between runs, the script waits synchronously (`--wait=true`) for the `Deployment`, `NamespaceOffloading` finalizers, and `Namespace` to be deleted so background teardown on Liqo's `NamespaceMap` controller does not overlap with the next measurement.

## Results (30 runs per scenario)

Measured with `kindest/node:v1.35.0`, Liqo `v1.3.0`, `registry.k8s.io/pause:3.10`, and `--trap-backoff=2s` (120/120 remote pods verified `Running` and `Ready`).

Both `kind` clusters and Liqo control planes ran on the same host (Intel Core i5-8400H, 4 cores / 8 threads @ 2.50 GHz, 16 GB RAM, Docker on WSL2). Running two Kubernetes and Liqo control planes on four mobile cores makes the absolute ~2.1 s baseline higher than on dedicated server nodes, while inter-cluster traffic stays on local loopback; taking the difference `B - A` cancels host baseline latency and isolates the cost of on-demand offloading.

| Scenario | Min | Median | Mean (± stddev) | Max |
| --- | --- | --- | --- | --- |
| A. Manual offload before deploy (baseline) | 1.829 s | 2.094 s | 2.115 s (±0.177 s) | 2.703 s |
| B. Dynamic offloader, first pod (cold) | 2.156 s | 2.602 s | 2.610 s (±0.231 s) | 3.000 s |
| C. Post-trap manual recovery | 1.953 s | 2.281 s | 2.321 s (±0.247 s) | 2.906 s |
| D. Dynamic offloader, second pod (warm) | 1.766 s | 1.938 s | 1.968 s (±0.191 s) | 2.891 s |

First-pod overhead (`B - A`) is `+0.495 s` on the mean (`2.115 s` to `2.610 s`) and `+0.508 s` on the median (`2.094 s` to `2.602 s`).

Notice that `+0.50 s` is much shorter than `--trap-backoff=2s`. When the first pod hits `OffloadingBackOff`, the Trap controller creates `NamespaceOffloading` right away (~50 ms) and requeues the pod check for `2s` later. Liqo `v1.3.0` usually finishes creating the remote namespace and updating `NamespaceMap` in ~0.4–0.5 s, which lets the Virtual Kubelet's own workqueue retry reflect the pod before the `2s` timer even fires. When the requeue runs, `isPodTrapped` sees the pod is already running and does nothing; `force-sync` is only needed when the Virtual Kubelet's exponential backoff has already grown past that window.

For the second pod (`D - A`), the difference is `-0.147 s` on the mean and `-0.156 s` on the median, well within the standard deviation of both series (`0.18–0.19 s`). Once the namespace is offloaded, new pods do not enter `OffloadingBackOff` and are ignored in memory by `LiqoTrapPredicate`.
