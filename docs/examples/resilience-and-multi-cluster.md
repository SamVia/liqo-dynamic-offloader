# Resilience & Multi-Cluster Scenarios

Four local integration scripts in [`scripts/`](../../scripts) test operator recovery after downtime, pod deletion during reconciliation, multi-namespace offloading across two peered clusters, and multi-cluster replica spread.

Each script targets `kind` clusters, runs [`scripts/1-setup.sh`](../../scripts/1-setup.sh) automatically if the required virtual nodes are not yet `Ready` (`1` remote cluster for scripts 5–6, `2` remote clusters for scripts 7–8), starts the operator on the host (`go build` in scripts 5, 7, and 8; `go run` in script 6), and removes its temporary namespaces and local process on exit.

## Prerequisites

Docker, `kind`, `kubectl`, `liqoctl` v1.3.0 or newer, Go 1.27+, and Bash (Linux, WSL, or Git Bash). Run from the repository root:

```bash
chmod +x scripts/*.sh
./scripts/5-test-resilience.sh
./scripts/6-test-edge-case.sh
./scripts/7-test-concurrency.sh
./scripts/8-test-multi-cluster-spread.sh
```

## 1. Recovery After Operator Downtime (`5-test-resilience.sh`)

**Scenario:** In production, an operator pod can be evicted, crash, or restart during a rolling upgrade while new workloads continue being scheduled and stall in `OffloadingBackOff`. Because Kubernetes controllers reconcile declarative cluster state rather than relying solely on live edge events, the operator must discover already-trapped pods on startup.

**What it runs:**

1. Stops any local operator binary and scales any in-cluster `liqo-dynamic-offloader` deployment in `default` to `0` replicas.
2. Deploys a remote-targeted workload that stalls in `OffloadingBackOff` and verifies that no `NamespaceOffloading` policy exists while the operator is down.
3. Compiles and starts the operator locally against `cluster-remote`.
4. Waits for leader lease acquisition and confirms that the initial informer cache sync picks up the existing pod, creates `NamespaceOffloading/offloading`, and brings the pod to `Running`.

## 2. Pod Deleted Mid-Reconciliation (`6-test-edge-case.sh`)

**Scenario:** A user or CI job aborts a deployment right after submission, after the pod has entered `OffloadingBackOff` and queued a reconciliation, but before `--trap-backoff` fires. Disappearing resources must resolve cleanly as no-ops without nil-pointer panics or crash loops.

**What it runs:**

1. Starts the operator locally with `--trap-backoff=5s`.
2. Applies `trap-deployment` in `test-edge-case` and immediately deletes it in the next command, before the backoff window completes.
3. Waits 10 seconds for queued events to drain and checks `/tmp/liqo-edge-case.log` to ensure no panic occurred (for deterministic `NotFound` path coverage, see [`controllers/liqo_trap_controller_test.go`](../../controllers/liqo_trap_controller_test.go)).

## 3. Multi-Namespace Offloading Across Two Clusters (`7-test-concurrency.sh`)

**Scenario:** In a multi-tenant cluster, independent namespaces deploy remote workloads at the same time targeting different peered clusters. Because the reconciler requeues via the workqueue instead of sleeping inside the worker, one namespace waiting on `--trap-backoff` does not block another namespace from provisioning its policy.

**What it runs:**

1. Ensures two peered remote clusters (`cluster-remote` and `cluster-alpha`) are running via `scripts/1-setup.sh 2`.
2. Compiles and starts the operator with `--target-cluster-ids="cluster-remote,cluster-alpha"` and `--trap-backoff=5s`.
3. Creates `trap-deployment` in `test-cluster-remote` (pinned to `cluster-remote`) and `test-cluster-alpha` (pinned to `cluster-alpha`) back-to-back while their backoff windows overlap.
4. Polls both namespaces until each has its own `NamespaceOffloading` resource and both pods report `Ready`.

## 4. Multi-Cluster Replica Spread (`8-test-multi-cluster-spread.sh`)

**Scenario:** Unlike script 7 (which pins one pod per namespace to a specific virtual node hostname), a single multi-replica service in one namespace (`test-cluster-spread`) wants to spread dynamically across all allowed remote peers (`liqo.io/type: virtual-node`) using native Kubernetes `topologySpreadConstraints`, and still clean up cleanly once scaled down.

**What it runs:**

1. Starts the operator with `--target-cluster-ids="cluster-remote,cluster-alpha"`.
2. Deploys the 4-replica `spread-deployment` in `test-cluster-spread` tolerating `virtual-node.liqo.io/not-allowed` with `topologySpreadConstraints` across `kubernetes.io/hostname`.
3. Verifies that a single `NamespaceOffloading` policy admits both clusters and that all 4 replicas reach `Running` evenly across `cluster-remote` and `cluster-alpha`.
4. Deletes the deployment and waits for the Cleanup Controller to revoke `NamespaceOffloading/offloading` once both remote clusters reach zero active pods.

**Sample output:**

```text
=== Multi-Cluster Distribution Analysis ===
NAME                                READY   STATUS    RESTARTS   AGE   IP           NODE             NOMINATED NODE   READINESS GATES
spread-deployment-599887985-hbqvv   1/1     Running   0          15s   10.71.0.13   cluster-remote   <none>           <none>
spread-deployment-599887985-hv8cs   1/1     Running   0          15s   10.71.0.12   cluster-remote   <none>           <none>
spread-deployment-599887985-qm7j9   1/1     Running   0          15s   10.69.0.12   cluster-alpha    <none>           <none>
spread-deployment-599887985-rwnqp   1/1     Running   0          15s   10.69.0.13   cluster-alpha    <none>           <none>

------------------------------------------------------------
Pods on cluster-remote: 2
Pods on cluster-alpha:  2
------------------------------------------------------------
[SUCCESS] A single NamespaceOffloading policy successfully distributed the workload across BOTH peered clusters!

=== Testing Phase 2: Cleanup Controller Verification ===
Deleting deployment to test automated policy revocation when namespace is idle...
Waiting for cleanup countdown and policy deletion (up to 35s)...
[SUCCESS] NamespaceOffloading policy was successfully cleaned up after workload ended!
```
