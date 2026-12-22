# Local Development, Testing & CI

This guide covers running `liqo-dynamic-offloader` directly from Go source against two peered `kind` clusters, executing unit and end-to-end tests, building container images, and understanding the CI/CD pipeline.

## Prerequisites

* Docker and [`kind`](https://kind.sigs.k8s.io/)
* `kubectl` and Helm 3
* `liqoctl` v1.3.0 or newer
* Go 1.27+
* Bash (Linux, WSL, or Git Bash on Windows)

Ensure the two-cluster playground (`cluster-local` peered with `cluster-remote`) from [Playground Requirements](../examples/requirements.md#provision-the-playground) is running:

```bash
chmod +x scripts/*.sh
./scripts/1-setup.sh
./scripts/0-reset.sh
```

## Running the operator from source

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

### Trigger dynamic offloading and verify recovery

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

> **Tip:** Alternatively, run `./scripts/2-demo-isolation.sh` in Terminal 2 to deploy this manifest alongside live pod and `ReflectionDisabled` event watchers.

As soon as the pod enters `OffloadingBackOff`, [`LiqoTrapReconciler`](../../controllers/liqo_trap_controller.go) creates `NamespaceOffloading/offloading` in `default` and requeues a check after `--trap-backoff` (`2s`). If the pod is still waiting after the backoff, the controller patches `dynamic-offloader.liqo.io/force-sync` to trigger reflection in place without deleting the pod.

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

### Verify grace-period cleanup

Delete the workload to make `default` idle of remote pods:

```bash
kubectl --context kind-cluster-local delete deployment liqo-trap-deployment -n default
```

While the pod is terminating, [`LiqoCleanupReconciler`](../../controllers/liqo_cleanup_controller.go) keeps the policy active. Once the pod exits completely and active remote pods reach `0`, the controller stamps `dynamic-offloader.liqo.io/empty-since` on the policy and waits `--cleanup-delay` (`10s` in this demo, `30s` by default):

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
kubectl --context kind-cluster-local get events -n default --field-selector reason=SuccessfulCleanup
```

```text
LAST SEEN   TYPE     REASON              OBJECT                            MESSAGE
4s          Normal   SuccessfulCleanup   namespaceoffloading/offloading    Namespace isolation restored: offloading policy revoked.
```

Stop the local operator in **Terminal 1** with `Ctrl+C`, and run `./scripts/0-reset.sh` to clean up temporary demo resources.

> **Tip:** To run an automated single-terminal local validation covering allowed, system-excluded, and label-blacklisted namespaces (including `--dry-run` mode), execute `./scripts/4-demo-local.sh` or `./scripts/4-demo-local.sh --dry-run`.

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

## CI/CD Pipelines

GitHub Actions ([`.github/workflows/ci.yml`](../../.github/workflows/ci.yml)) runs on pull requests and pushes affecting the operator, chart, scripts, or Dockerfile:

* `go mod verify`, `go vet`, `golangci-lint` (including `--build-tags e2e`), unit tests with `-race`, and binary build.
* `helm lint` and template rendering.
* `bash -n` syntax checks across `scripts/*.sh`.
* Full Ginkgo E2E suite (`make e2e`) on two `kind` clusters peered with Liqo.
* Container image build and **Trivy** `CRITICAL`/`HIGH` vulnerability scan (non-publishing on pull requests, and gating GHCR publication on `main` and `v*` tags).

Pushes to `main` publish `ghcr.io/samvia/liqo-dynamic-offloader:latest` and commit-SHA tags; version tags (`v0.3.0`) publish `0.3.0` and `0.3` tags. Changes under `charts/` publish chart releases to `gh-pages` via Helm Chart Releaser (bump `version` and `appVersion` in `charts/liqo-dynamic-offloader/Chart.yaml` beforehand).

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
│   ├── filters.go
│   ├── filters_test.go
│   ├── liqo_cleanup_controller.go
│   ├── liqo_cleanup_controller_test.go
│   ├── liqo_trap_controller.go
│   ├── liqo_trap_controller_test.go
│   └── predicates_test.go
├── docs/
│   ├── README.md
│   ├── features/
│   │   ├── architecture.md
│   │   └── performance.md
│   ├── usage/
│   │   ├── configuration.md
│   │   ├── installation.md
│   │   └── prometheus-metrics.md
│   ├── examples/
│   │   ├── quick-start.md
│   │   ├── requirements.md
│   │   └── resilience-and-multi-cluster.md
│   └── contributing/
│       └── local-development.md
├── scripts/
│   ├── 0-reset.sh
│   ├── 1-setup.sh
│   ├── 2-demo-isolation.sh
│   ├── 3-demo-helm.sh
│   ├── 4-demo-local.sh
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
