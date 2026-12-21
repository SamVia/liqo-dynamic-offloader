# Installation

`liqo-dynamic-offloader` is distributed as a Helm chart ([`charts/liqo-dynamic-offloader`](../../charts/liqo-dynamic-offloader)) and pre-built container images hosted on GitHub Container Registry (GHCR).

## Prerequisites

* A Kubernetes cluster with [Liqo](https://liqo.io/) installed (`liqoctl` v1.3.0 or newer) and at least one peered remote cluster
* `kubectl` and Helm 3

For local playground testing, you will also need Docker, [`kind`](https://kind.sigs.k8s.io/), and Bash (Linux, WSL, or Git Bash).

## Helm Deployment

The Helm chart deploys the controller `Deployment`, `ServiceAccount`, RBAC manifests, and optional `kube-rbac-proxy` metrics `Service` + `ServiceMonitor`.

### Install from the Helm Repository

Add the chart repository and install or upgrade the operator:

```bash
helm repo add liqo-dynamic-offloader https://samvia.github.io/liqo-dynamic-offloader
helm repo update

helm upgrade --install liqo-dynamic-offloader \
  liqo-dynamic-offloader/liqo-dynamic-offloader \
  --namespace liqo-system \
  --create-namespace \
  --set config.targetClusterIDs=cluster-remote
```

For label-based policy filters, pass `--set-string`:

```bash
helm upgrade --install liqo-dynamic-offloader \
  liqo-dynamic-offloader/liqo-dynamic-offloader \
  --namespace liqo-system \
  --create-namespace \
  --set-string config.trapBlacklistLabels=dynamic-offloader.liqo.io/ignore-trap=true \
  --set-string config.cleanupBlacklistLabels=dynamic-offloader.liqo.io/ignore-cleanup=true
```

### Install from a Local Clone

When testing unreleased chart changes from a cloned repository, validate and install from `charts/liqo-dynamic-offloader`:

```bash
helm lint charts/liqo-dynamic-offloader
helm template liqo-dynamic-offloader charts/liqo-dynamic-offloader --namespace liqo-system

helm upgrade --install liqo-dynamic-offloader \
  charts/liqo-dynamic-offloader \
  --namespace liqo-system \
  --create-namespace \
  --set config.targetClusterIDs=cluster-remote
```

> **Note:** Webhook values in `values.yaml` are reserved for a future release; the current controller does not expose a webhook server, so keep `webhook.enabled=false`.

## Pre-built Container Image (GHCR)

If you deploy via custom manifests instead of Helm, reference the published GHCR image:

```yaml
spec:
  containers:
  - name: manager
    image: ghcr.io/samvia/liqo-dynamic-offloader:0.2.0
```

Prefer a pinned version tag (e.g. `0.2.0`) over `latest` for reproducible deployments.

## Uninstall

Remove the Helm release:

```bash
helm uninstall liqo-dynamic-offloader --namespace liqo-system
```

Uninstalling the operator does not delete existing `NamespaceOffloading` resources; any active offloaded namespaces remain offloaded until removed manually via `liqoctl unoffload namespace <name>`.
