# On-Demand Offloading & Automatic Cleanup (Local Operator)

This example runs `liqo-dynamic-offloader` directly from Go source against two peered `kind` clusters. You will deploy a remote-targeted workload into an isolated namespace, observe the Trap Controller provision `NamespaceOffloading` on demand and recover the stalled pod in place, and verify that the Cleanup Controller revokes the policy after the workload terminates.

## Provision the playground

This walkthrough expects the two-cluster playground (`cluster-local` peered with `cluster-remote`) from [Namespace Isolation Baseline (`demo_base.md`)](demo_base.md#provision-the-playground) and Go `1.27+` installed locally.

If the clusters are not running yet, provision them and clear any leftover demo resources:

```bash
chmod +x scripts/*.sh
./scripts/1-setup.sh
./scripts/0-reset.sh
```

## Start the operator locally

Open **Terminal 1**, point `kubectl` at `kind-cluster-local`, and run the operator from the repository root:

```bash
kubectl config use-context kind-cluster-local

go run ./main.go \
  --target-cluster-ids="cluster-remote" \
  --excluded-namespaces="kube-system,liqo-system,local-path-storage" \
  --trap-blacklist-labels="dynamic-offloader.liqo.io/ignore-trap=true" \
  --cleanup-blacklist-labels="dynamic-offloader.liqo.io/ignore-cleanup=true" \
  --trap-backoff="2s" \
  --cleanup-delay="10s"
```

> **Note:** If `./bin/controller-gen` is installed locally, `make run` regenerates RBAC manifests and launches `main.go` with these exact flags.

Wait until the manager acquires the leader-election lease and starts workers for both controllers:

```text
INFO    setup   starting manager
INFO    Starting EventSource    {"controller": "liqo-trap", ...}
INFO    Starting EventSource    {"controller": "liqo-cleanup", ...}
INFO    successfully acquired lease default/liqo-auto-healing-lock
INFO    Starting workers        {"controller": "liqo-trap", "worker count": 1}
INFO    Starting workers        {"controller": "liqo-cleanup", "worker count": 1}
```

## Deploy a workload to an isolated namespace

Open **Terminal 2** and confirm `default` currently has no offloading policy:

```bash
kubectl --context kind-cluster-local get namespaceoffloadings -n default
```

```text
No resources found in default namespace.
```

Apply a remote-targeted `Deployment` into `default`:

```bash
cat <<'EOF' | kubectl --context kind-cluster-local apply -f -
apiVersion: apps/v1
kind: Deployment
metadata:
  name: liqo-trap-deployment
  namespace: default
spec:
  replicas: 1
  selector:
    matchLabels:
      app: liqo-trap
  template:
    metadata:
      labels:
        app: liqo-trap
    spec:
      containers:
      - name: nginx
        image: nginx:alpine
      nodeSelector:
        kubernetes.io/hostname: cluster-remote
      tolerations:
      - key: "virtual-node.liqo.io/not-allowed"
        operator: "Exists"
EOF
```

> **Tip:** Alternatively, run `./scripts/2-demo.sh` in Terminal 2 to deploy this manifest alongside live pod and `ReflectionDisabled` event watchers.

## Verify dynamic offloading and in-place recovery

As soon as the pod enters `OffloadingBackOff`, [`LiqoTrapReconciler`](../controllers/liqo_trap_controller.go) creates `NamespaceOffloading/offloading` in `default` and requeues a check after `--trap-backoff` (`2s`). If the pod is still waiting after the backoff, the controller patches `dynamic-offloader.liqo.io/force-sync` to trigger reflection in place without deleting the pod.

1. **Inspect the generated `NamespaceOffloading` resource:**

   ```bash
   kubectl --context kind-cluster-local get namespaceoffloadings -n default
   ```

   ```text
   NAME         NAMESPACE MAPPING STRATEGY   POD OFFLOADING STRATEGY   OFFLOADING PHASE   AGE
   offloading   DefaultName                  LocalAndRemote            Ready              8s
   ```

2. **Confirm the pod transitioned to `Running` without being deleted or restarted:**

   ```bash
   kubectl --context kind-cluster-local get pods -n default -o wide
   ```

   ```text
   NAME                                    READY   STATUS    RESTARTS   AGE   IP           NODE             NOMINATED NODE   READINESS GATES
   liqo-trap-deployment-6b7c8d9f54-x9k2p   1/1     Running   0          10s   10.71.0.14   cluster-remote   <none>           <none>
   ```

3. **Verify the reflected pod on the remote cluster:**

   ```bash
   kubectl --context kind-cluster-remote get pods -n default
   ```

   ```text
   NAME                                    READY   STATUS    RESTARTS   AGE
   liqo-trap-deployment-6b7c8d9f54-x9k2p   1/1     Running   0          8s
   ```

## Verify grace-period cleanup

Delete the workload to make `default` idle of remote pods:

```bash
kubectl --context kind-cluster-local delete deployment liqo-trap-deployment -n default
```

While the pod is terminating, [`LiqoCleanupReconciler`](../controllers/liqo_cleanup_controller.go) keeps the policy active. Once the pod exits completely and active remote pods reach `0`, the controller stamps `dynamic-offloader.liqo.io/empty-since` on the policy and waits `--cleanup-delay` (`10s` in this demo, `30s` by default):

```bash
kubectl --context kind-cluster-local get namespaceoffloading offloading -n default \
  -o jsonpath='{.metadata.annotations}'
```

```text
{"dynamic-offloader.liqo.io/empty-since":"2026-12-08T14:30:12Z"}
```

After the 10-second grace period elapses with zero remote pods, the policy is revoked and a `SuccessfulCleanup` event is recorded:

```bash
kubectl --context kind-cluster-local get namespaceoffloadings -n default
```

```text
No resources found in default namespace.
```

```bash
kubectl --context kind-cluster-local get events -n default --field-selector reason=SuccessfulCleanup
```

```text
LAST SEEN   TYPE     REASON              OBJECT                            MESSAGE
4s          Normal   SuccessfulCleanup   namespaceoffloading/offloading    Namespace isolation restored: offloading policy revoked.
```

## Tear down the playground

Stop the local operator in **Terminal 1** with `Ctrl+C`, and run `./scripts/0-reset.sh` to ensure all temporary demo resources are removed:

```bash
./scripts/0-reset.sh
```

> **Tip:** To run an automated single-terminal local validation covering allowed, system-excluded, and label-blacklisted namespaces (including `--dry-run` mode), execute `./scripts/4-locale.sh` or `./scripts/4-locale.sh --dry-run`. For the packaged in-cluster chart deployment, continue to [In-Cluster Helm Deployment & Filtering Policies (`demo_complete.md`)](demo_complete.md).
