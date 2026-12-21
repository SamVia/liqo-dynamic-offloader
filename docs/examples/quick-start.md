# Quick Start: Helm Deployment & Filtering Policies

This walkthrough deploys the packaged `liqo-dynamic-offloader` Helm chart inside `cluster-local` using the published GHCR container image, configures glob and label namespace filters, and verifies on-demand offloading, policy exclusion, idle cleanup, and Prometheus metrics across three test namespaces:

* `demo-allowed`: eligible for automatic offloading and cleanup.
* `demo-system`: excluded by the `*-system` namespace glob pattern (`--excluded-namespaces`).
* `demo-labeled`: excluded by the `dynamic-offloader.liqo.io/ignore-trap=true` namespace label (`--trap-blacklist-labels`).

## Prerequisites

Ensure the two-cluster playground (`cluster-local` peered with `cluster-remote`) from [Playground Requirements](requirements.md#provision-the-playground) is running:

```bash
chmod +x scripts/*.sh
./scripts/1-setup.sh
./scripts/0-reset.sh
```

> **Tip:** [`scripts/3-demo-helm.sh`](../../scripts/3-demo-helm.sh) automates every step in this guide end-to-end. Follow the commands below to run and inspect each phase interactively.

## Deploy the operator with Helm

Install the local Helm chart into `default` (matching `scripts/3-demo-helm.sh`; for production installs from the published Helm repository into `liqo-system`, see [Installation](../usage/installation.md)) with metrics enabled, namespace exclusions configured, `--trap-backoff=5s`, and `--cleanup-delay=15s`:

```bash
kubectl config use-context kind-cluster-local

helm upgrade --install liqo-dynamic-offloader charts/liqo-dynamic-offloader \
  --namespace default \
  --set-string image.repository="ghcr.io/samvia/liqo-dynamic-offloader" \
  --set-string image.tag="latest" \
  --set image.pullPolicy="Always" \
  --set-string config.targetClusterIDs="cluster-remote" \
  --set-string 'config.excludedNamespaces=kube-*\,*-system\,local-path-storage' \
  --set-string config.trapBlacklistLabels="dynamic-offloader.liqo.io/ignore-trap=true" \
  --set config.trapBackoff="5s" \
  --set config.cleanupDelay="15s" \
  --set metrics.enabled=true
```

Wait for the operator `Deployment` (running both `manager` and the `kube-rbac-proxy` metrics sidecar) to report `Available`:

```bash
kubectl wait --for=condition=Available deployment/liqo-dynamic-offloader \
  --namespace default \
  --timeout=60s

kubectl get pods -n default -l app.kubernetes.io/name=liqo-dynamic-offloader
```

```text
NAME                                      READY   STATUS    RESTARTS   AGE
liqo-dynamic-offloader-7d8f9c6b4d-4m2vn   2/2     Running   0          18s
```

## Create the test namespaces

Create `demo-allowed`, `demo-system`, and `demo-labeled` (carrying the trap-blacklist label):

```bash
kubectl create namespace demo-allowed
kubectl create namespace demo-system

cat <<'EOF' | kubectl apply -f -
apiVersion: v1
kind: Namespace
metadata:
  name: demo-labeled
  labels:
    dynamic-offloader.liqo.io/ignore-trap: "true"
EOF
```

## Deploy remote workloads and verify filtering

Submit the same remote-targeted `Deployment` to all three namespaces:

```bash
for ns in demo-allowed demo-system demo-labeled; do
cat <<EOF | kubectl apply -f -
apiVersion: apps/v1
kind: Deployment
metadata:
  name: trap-deployment
  namespace: $ns
spec:
  replicas: 1
  selector:
    matchLabels:
      app: trap
  template:
    metadata:
      labels:
        app: trap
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
done
```

After ~10–15 seconds, inspect `NamespaceOffloading` policies across all namespaces:

```bash
kubectl get namespaceoffloadings -A
```

Only `demo-allowed` receives an offloading policy; `demo-system` and `demo-labeled` remain isolated:

```text
NAMESPACE      NAME         NAMESPACE MAPPING STRATEGY   POD OFFLOADING STRATEGY   OFFLOADING PHASE   AGE
demo-allowed   offloading   DefaultName                  LocalAndRemote            Ready              12s
```

Compare pod states across the three namespaces:

```bash
kubectl get pods -A -l app=trap -o wide
```

```text
NAMESPACE      NAME                               READY   STATUS              RESTARTS   AGE   IP           NODE             NOMINATED NODE   READINESS GATES
demo-allowed   trap-deployment-5d9c7f8b6c-9w4kz   1/1     Running             0          15s   10.71.0.18   cluster-remote   <none>           <none>
demo-labeled   trap-deployment-5d9c7f8b6c-h7p2m   0/1     OffloadingBackOff   0          15s   <none>       cluster-remote   <none>           <none>
demo-system    trap-deployment-5d9c7f8b6c-q3r8t   0/1     OffloadingBackOff   0          15s   <none>       cluster-remote   <none>           <none>
```

## Verify automatic policy revocation and Prometheus metrics

1. **Trigger idle namespace cleanup in `demo-allowed`:**

   ```bash
   kubectl delete deployment trap-deployment -n demo-allowed
   ```

   Wait ~15–20 seconds for graceful termination and the `15s` `--cleanup-delay` timer to finish, then confirm the policy has been deleted:

   ```bash
   kubectl get namespaceoffloadings -n demo-allowed
   ```

   ```text
   No resources found in demo-allowed namespace.
   ```

2. **Query the operator's Prometheus metrics:**

   Forward local port `18080` to the pod's loopback metrics listener (`:8080`) and filter for `liqo_*` series (in-cluster Prometheus instances scrape the `kube-rbac-proxy` HTTPS endpoint on `:8443` via `ServiceMonitor`; see [Prometheus Metrics](../usage/prometheus-metrics.md)):

   ```bash
   kubectl port-forward -n default deployment/liqo-dynamic-offloader 18080:8080 >/dev/null 2>&1 &
   PF_PID=$!
   sleep 2
   curl -s http://localhost:18080/metrics | grep -E '^liqo_'
   kill "$PF_PID"
   ```

   ```text
   liqo_cleanup_active_remote_pods{namespace="demo-allowed"} 0
   liqo_cleanup_namespaces_total 1
   liqo_trap_offloadings_created_total 1
   ```

## Automated script & environment overrides

To execute this entire workflow (including cleanup assertions, metrics output, and live operator log streaming) in one command:

```bash
./scripts/3-demo-helm.sh
```

Pass `--dry-run` (`./scripts/3-demo-helm.sh --dry-run`) to log intended Trap/Cleanup decisions without creating or deleting `NamespaceOffloading` resources, or customize execution with environment variables:

| Variable | Purpose | Default |
| --- | --- | --- |
| `TARGET_CLUSTER_ID` | Comma-separated Liqo target cluster IDs | `cluster-remote` |
| `DEMO_REMOTE_CLUSTER` | Virtual node hostname targeted by test pods | `cluster-remote` |
| `IMAGE_REPOSITORY` | Container image repository | `ghcr.io/samvia/liqo-dynamic-offloader` |
| `IMAGE_TAG` | Container image tag (e.g. `0.3.0`) | `latest` |
| `IMAGE_PULL_POLICY` | Kubernetes image pull policy | `Always` |
| `HELM_RELEASE` | Helm release name | `liqo-dynamic-offloader` |
| `OPERATOR_NAMESPACE` | Namespace for the Helm release | `default` |

> **Local source alternative:** To run these same scenarios directly from Go source without Helm or pulling a container image, see [Local Development](../contributing/local-development.md) or run [`scripts/4-demo-local.sh`](../../scripts/4-demo-local.sh).

## Tear down the playground

Delete the test namespaces and uninstall the Helm release:

```bash
kubectl delete namespace demo-allowed demo-system demo-labeled --ignore-not-found
helm uninstall liqo-dynamic-offloader --namespace default
```

Or reset all demo state across the local cluster with `./scripts/0-reset.sh`. To destroy the `kind` clusters altogether:

```bash
kind delete cluster --name cluster-local
kind delete cluster --name cluster-remote
```
