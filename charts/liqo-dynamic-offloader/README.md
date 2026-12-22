# Liqo Dynamic Offloader Helm Chart

Deploys the `liqo-dynamic-offloader` controller manager with cluster-scoped RBAC and configurable reconciliation flags.

## Metrics

Metrics are disabled by default. Set `metrics.enabled=true` to deploy the `kube-rbac-proxy` sidecar, its HTTPS `Service` (`:8443`), the `metrics-reader` `ClusterRole` and `system:auth-delegator` RBAC binding, and a Prometheus Operator `ServiceMonitor` (requires Prometheus Operator CRDs in the cluster).

## Webhook Support

Webhook values in `values.yaml` are reserved for a future release and disabled by default. The current controller does not expose a webhook server, `Service`, or certificate integration; keep `webhook.enabled` set to `false`.
