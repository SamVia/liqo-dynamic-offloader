<p align="center">
  <img src="./assets/logo.png" width="150" alt="Liqo Dynamic Offloader Logo">
</p>

# liqo-dynamic-offloader

An event-driven Kubernetes operator that automates the lifecycle of [Liqo](https://liqo.io/) offloaded namespaces. It enables namespace offloading on demand only when remote workloads require it, and automatically removes it once it is no longer needed, eliminating manual per-namespace configuration.

The operator watches pod updates and the state reported by the Liqo Virtual Kubelet: whenever a workload targets a remote cluster in a non-offloaded namespace (`OffloadingBackOff`), it provisions the required `NamespaceOffloading` policy, triggers workload synchronization, and revokes the policy after a configurable grace period once all remote pods complete.

```mermaid
flowchart LR
    A["Pod scheduled to virtual node<br/>(OffloadingBackOff)"] --> B["Trap Controller creates<br/>NamespaceOffloading"]
    B --> C["Pod reflects & runs<br/>on remote cluster"]
    C --> D["Remote pods finish<br/>(graceful shutdown tracked)"]
    D --> E["Cleanup Controller revokes<br/>policy after grace period"]
```

## Quick Install

Install the operator from the published Helm repository (images are hosted on [GHCR](https://github.com/SamVia/liqo-dynamic-offloader/pkgs/container/liqo-dynamic-offloader)):

```bash
helm repo add liqo-dynamic-offloader https://samvia.github.io/liqo-dynamic-offloader
helm repo update

helm upgrade --install liqo-dynamic-offloader \
  liqo-dynamic-offloader/liqo-dynamic-offloader \
  --namespace liqo-system \
  --create-namespace \
  --set config.targetClusterIDs=cluster-remote
```

See [Installation](./docs/usage/installation.md) and [Configuration](./docs/usage/configuration.md) for Helm values, namespace glob/label filters, and HA options.

## Startup Latency Overhead

Compared to pre-offloading a namespace manually, on-demand offloading adds **~0.5 s** to the first remote pod in a namespace and **no measurable overhead** to subsequent pods (`kind` v1.35.0, Liqo v1.3.0, `--trap-backoff=2s`, 30 runs per scenario):

| Scenario | Min | Median | Mean (± stddev) | Max | vs. Baseline |
| --- | --- | --- | --- | --- | --- |
| Manual offload before deploy (baseline) | 1.83 s | 2.09 s | 2.12 s (±0.18 s) | 2.70 s | - |
| Dynamic offloader, first pod (cold) | 2.16 s | 2.60 s | 2.61 s (±0.23 s) | 3.00 s | +0.50 s |
| Dynamic offloader, second pod (warm) | 1.77 s | 1.94 s | 1.97 s (±0.19 s) | 2.89 s | -0.15 s |

Full methodology and reproduction steps are documented in [Performance & Benchmarks](./docs/features/performance.md).

## Documentation

Browse the full documentation in [`docs/`](./docs/README.md):

| Section | Guides |
| --- | --- |
| **Features** | [Architecture & Design](./docs/features/architecture.md) · [Performance & Benchmarks](./docs/features/performance.md) |
| **Usage** | [Installation](./docs/usage/installation.md) · [Configuration](./docs/usage/configuration.md) · [Prometheus Metrics](./docs/usage/prometheus-metrics.md) |
| **Examples** | [Playground Requirements](./docs/examples/requirements.md) · [Quick Start (Helm & Filtering)](./docs/examples/quick-start.md) · [Resilience & Multi-Cluster](./docs/examples/resilience-and-multi-cluster.md) |
| **Contributing** | [Local Development, Testing & CI](./docs/contributing/local-development.md) |

## Quick Playground Tryout

To spin up two local `kind` clusters peered with Liqo and run the full Helm filtering & cleanup demo in two commands:

```bash
chmod +x scripts/*.sh
./scripts/1-setup.sh
./scripts/3-demo-helm.sh
# Reset demo namespaces and releases at any time:
./scripts/0-reset.sh
```

## License

This project is licensed under the [Apache License 2.0](LICENSE), the same license as [Liqo](https://github.com/liqotech/liqo).
