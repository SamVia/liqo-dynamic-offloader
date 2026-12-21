# Liqo Dynamic Offloader Documentation
## Features

Conceptual guides explaining how the operator works under the hood and its measured performance impact.

* [Architecture & Design](./features/architecture.md): The `OffloadingBackOff` lifecycle, Trap and Cleanup reconcilers, leader election, and security/RBAC model.
* [Performance & Benchmarks](./features/performance.md): Cold-start vs. warm-start pod readiness latency benchmark across 30 runs and reproduction steps.

## Usage

Operational guides for deploying, configuring, and monitoring the operator in a Liqo-enabled cluster.

* [Installation](./usage/installation.md): Prerequisites, Helm chart deployment, GHCR image tags, and uninstall instructions.
* [Configuration](./usage/configuration.md): Complete CLI flags reference, namespace glob and label filters, dry-run mode, and high availability.
* [Prometheus Metrics](./usage/prometheus-metrics.md): Custom operator metrics, `controller-runtime` workqueue metrics, Liqo peer metrics, and sample PromQL queries.

## Examples

Hands-on walkthroughs you can run step by step or execute automatically via companion scripts in [`scripts/`](../scripts).

* [Playground Requirements & Isolation Baseline](./examples/requirements.md): Provisioning a two-cluster `kind` + Liqo playground and observing `OffloadingBackOff` / `ReflectionDisabled` without the operator (`1-setup.sh`, `2-demo-isolation.sh`).
* [Quick Start (Helm & Filtering Policies)](./examples/quick-start.md): Deploying via Helm with glob/label namespace filters, verifying automatic policy revocation, and querying Prometheus metrics (`3-demo-helm.sh`).
* [Resilience & Multi-Cluster Scenarios](./examples/resilience-and-multi-cluster.md): Downtime recovery, mid-reconcile pod deletion, multi-cluster concurrency, and `topologySpreadConstraints` (`5-test-resilience.sh` – `8-test-multi-cluster-spread.sh`).

## Contributing

Guides for running the operator from source, building images, and running automated test suites.

* [Local Development, Testing & CI](./contributing/local-development.md): Running locally with `go run` / `make run` (`4-demo-local.sh`), unit and Ginkgo E2E tests, container builds, repository structure, and CI/CD pipelines.
