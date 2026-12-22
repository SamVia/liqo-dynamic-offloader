# Configuration

The operator is configured through command-line flags, which are mapped under `config.*` in the Helm chart (`charts/liqo-dynamic-offloader/values.yaml`).

## Configuration Flags

| Flag | Description | Default |
| --- | --- | --- |
| `--target-cluster-ids` | Comma-separated Liqo cluster IDs. Empty delegates selection to Liqo. | *(empty)* |
| `--allowed-namespaces` | Comma-separated namespace glob patterns to allow (e.g. `tenant-*`). Empty allows all. | *(empty)* |
| `--excluded-namespaces` | Comma-separated namespaces to ignore. Supports glob patterns such as `tenant-*`. Setting it replaces the default list. | `kube-*,*-system,openshift-*` (`kube-*,*-system,openshift-*,local-path-storage` in Helm `values.yaml`) |
| `--trap-whitelist-labels` | Namespace `key=value` labels required to enable Trap remediation. | *(empty)* |
| `--trap-blacklist-labels` | Namespace `key=value` labels that disable Trap remediation. | *(empty)* |
| `--cleanup-whitelist-labels` | Namespace `key=value` labels required to enable Cleanup. | *(empty)* |
| `--cleanup-blacklist-labels` | Namespace `key=value` labels that disable Cleanup. | *(empty)* |
| `--namespace-mapping-strategy` | `NamespaceMappingStrategy` written on auto-created `NamespaceOffloading` policies (`DefaultName` or `EnforceSameName`). | `DefaultName` |
| `--pod-offloading-strategy` | `PodOffloadingStrategy` written on auto-created `NamespaceOffloading` policies (`LocalAndRemote` or `Remote`). | `LocalAndRemote` |
| `--trap-backoff` | Wait duration before rechecking a trapped pod. | `2s` |
| `--trap-max-force-sync` | Force-sync attempts per trapped pod before giving up. `0` means unlimited. | `5` |
| `--require-explicit-liqo-toleration` | Only remediate trapped pods that explicitly tolerate `virtual-node.liqo.io/not-allowed`, ignoring non-`DaemonSet` pods scheduled via wildcard (`operator: Exists`, empty key) tolerations. | `false` |
| `--cleanup-delay` | Countdown before deleting an empty offloading policy. `0` disables automatic cleanup. A short value restores namespace isolation quickly; recreating the policy later costs about 0.5 s (see [Performance & Benchmarks](../features/performance.md)). | `30s` |
| `--cleanup-auto-created-only` | Cleans up only policies created by the Trap Controller (`dynamic-offloader.liqo.io/auto-created=true`). `false` also cleans up manually created policies. | `true` |
| `--enable-trap` | Enables the LiqoTrap controller (auto-offloading of trapped pods). | `true` |
| `--enable-cleanup` | Enables the LiqoCleanup controller (auto-removal of empty offloading policies). | `true` |
| `--metrics-bind-address` | Address the Prometheus metrics endpoint binds to. Use `0` to disable (controlled via `metrics.enabled` in Helm `values.yaml`). | `:8080` |
| `--dry-run` | Logs intended actions without modifying cluster state. | `false` |
| `--leader-election-namespace` | Namespace for the leader-election `Lease` (set to the release namespace by the Helm chart). | `default` |

## Common Patterns

### Scoping by Namespace Glob Patterns

Restrict dynamic offloading to tenant namespaces while excluding system namespaces:

```bash
helm upgrade --install liqo-dynamic-offloader liqo-dynamic-offloader/liqo-dynamic-offloader \
  --namespace liqo-system \
  --create-namespace \
  --set-string 'config.allowedNamespaces=tenant-*' \
  --set-string 'config.excludedNamespaces=kube-*\,*-system\,openshift-*'
```

### Opt-out via Namespace Labels

Allow automatic offloading across namespaces by default, while letting teams opt specific namespaces out of Trap remediation or Cleanup:

```bash
helm upgrade --install liqo-dynamic-offloader liqo-dynamic-offloader/liqo-dynamic-offloader \
  --namespace liqo-system \
  --create-namespace \
  --set-string config.trapBlacklistLabels=dynamic-offloader.liqo.io/ignore-trap=true \
  --set-string config.cleanupBlacklistLabels=dynamic-offloader.liqo.io/ignore-cleanup=true
```

### Dry-Run Mode

Before enabling mutations in a shared cluster, run with `--dry-run=true` (`--set config.dryRun=true`) to observe which `NamespaceOffloading` policies the operator would create or delete in its logs without modifying cluster state.

### Preserving Manual Policies

By default, `--cleanup-auto-created-only=true` ensures that namespaces offloaded manually with `liqoctl offload namespace` are never touched by the Cleanup Controller. Set it to `false` only if you want idle cleanup to apply globally across all offloaded namespaces.
