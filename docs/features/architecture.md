# Architecture & Design

Liqo keeps namespaces isolated until a `NamespaceOffloading` resource exists. If a pod is scheduled to a remote virtual node without this policy, the Liqo Virtual Kubelet rejects reflection, and the pod manifests `OffloadingBackOff` in its pod status or in a container's waiting state.

`liqo-dynamic-offloader` automates the full offloading lifecycle without requiring static per-namespace configuration:

```mermaid
flowchart LR
    A["Pod scheduled to virtual node<br/>(OffloadingBackOff)"] --> B["Trap Controller creates<br/>NamespaceOffloading"]
    B --> C["Pod reflects & runs<br/>on remote cluster"]
    C --> D["Remote pods finish<br/>(graceful shutdown tracked)"]
    D --> E["Cleanup Controller revokes<br/>policy after grace period"]
```

1. Watches for pods entering `OffloadingBackOff` in allowed namespaces.
2. Creates a `NamespaceOffloading` policy targeting the configured remote clusters.
3. Patches `dynamic-offloader.liqo.io/force-sync` on the pod if it remains stuck after `--trap-backoff`, triggering in-place synchronization without deleting the pod.
4. Tracks active and terminating remote pods per offloaded namespace.
5. Starts a durable countdown once no remote pods remain and deletes the `NamespaceOffloading` policy after `--cleanup-delay`.

## Controllers

`main.go` runs a single `controller-runtime` manager with two independent reconcilers.

### Trap Controller

The **Trap Controller** ([`controllers/liqo_trap_controller.go`](../../controllers/liqo_trap_controller.go)) watches `Pod` creations and updates. A pod is considered trapped when `OffloadingBackOff` appears in `status.reason`, a container's waiting state, or an init container's waiting state.

Excluded namespaces, terminating pods, and pods controlled by a `DaemonSet` are skipped immediately: a `DaemonSet` reaches the virtual node only because it runs on every node, so its pods must not enable offloading for the whole namespace. When `--require-explicit-liqo-toleration=true` is set, non-`DaemonSet` pods that landed on a virtual node only via a wildcard `operator: Exists` (empty key) toleration are also skipped. For eligible namespaces, the controller:

* Creates `NamespaceOffloading/offloading` in the pod's namespace using `--namespace-mapping-strategy` (`DefaultName` by default, or `EnforceSameName`) and `--pod-offloading-strategy` (`LocalAndRemote` by default, or `Remote`), labeled `dynamic-offloader.liqo.io/auto-created=true` so the Cleanup Controller can distinguish it from manually created policies, along with the standard `app.kubernetes.io/managed-by=liqo-dynamic-offloader` label.
* Restricts `clusterSelector` via `liqo.io/remote-cluster-id` when `--target-cluster-ids` is set; otherwise delegates cluster selection to Liqo.
* Requeues after `--trap-backoff` so Liqo's admission and namespace mapping controllers can provision the remote namespace.
* Re-reads the pod after the wait and patches `dynamic-offloader.liqo.io/force-sync` only if it is still in `OffloadingBackOff` (if Liqo already reflected the pod during the backoff, nothing is mutated).

Force-sync retries on the same pod back off exponentially (`--trap-backoff`, doubled each attempt up to 5 minutes) and stop after `--trap-max-force-sync` attempts with a `ForceSyncLimitReached` warning event on the pod. If an existing policy is mid-deletion, the controller waits for deletion to finish before recreating it. A namespace-level cooldown (`dynamic-offloader.liqo.io/last-remediation`) is recorded on policy creation so all trapped pods in the namespace wait `--trap-backoff` for Liqo's webhooks to register (even across restarts), after which each pod paces its own force-sync retries independently. `--dry-run` logs intended actions without mutating cluster state.

### Cleanup Controller

The **Cleanup Controller** ([`controllers/liqo_cleanup_controller.go`](../../controllers/liqo_cleanup_controller.go)) watches pod events that affect remote workload counts: creation, deletion, phase transitions, node assignment, and `DeletionTimestamp` updates. It also watches the creation of `NamespaceOffloading` policies: at startup every existing policy is evaluated, so a namespace left without pods while the operator was down, or whose countdown was interrupted by a restart or leader failover, is still cleaned up.

By default (`--cleanup-auto-created-only=true`), only policies created by the Trap Controller (labeled `dynamic-offloader.liqo.io/auto-created=true`) are cleaned up. Policies created manually (for example, with `liqoctl offload namespace`) are left untouched.

In each namespace with `NamespaceOffloading/offloading`, a pod counts as active if it:

* Runs on a remote virtual node,
* Targets a remote cluster via `kubernetes.io/hostname`, `liqo.io/remote-cluster-id`, or `liqo.io/type=virtual-node`, in its `nodeSelector` or in its required `nodeAffinity` (only when every alternative leads to a remote node, so the "remote cluster or local node" affinity that Liqo adds to pods does not count),
* Is `Pending` while destined for a remote virtual node, or
* Is terminating (`DeletionTimestamp` set), keeping offloading active throughout graceful shutdown.

Pods controlled by a `DaemonSet` are not counted, so they never keep a policy alive on their own.

When the active count reaches zero, the controller records `dynamic-offloader.liqo.io/empty-since` on the policy and requeues after `--cleanup-delay`. Any new remote pod clears the timestamp. Once the full delay elapses with zero remote pods, the controller deletes the policy and emits a `SuccessfulCleanup` event.

## High Availability

Leader election is enabled via `controller-runtime` using lock ID `liqo-auto-healing-lock`, stored as a `Lease` in `--leader-election-namespace`. Multiple replicas can run concurrently: only the active leader reconciles resources while standby replicas wait to take over on failure.

## Security and Operational Notes

* System namespaces matching `--excluded-namespaces` (`kube-*,*-system,openshift-*` by default) are skipped before making API mutations.
* The Trap Controller avoids hot-loops by ignoring terminating pods, respecting per-pod exponential backoff up to `--trap-max-force-sync`, and skipping mutation if Liqo already recovered the pod during `--trap-backoff`.
* The Cleanup Controller never deletes an offloading policy while remote pods (other than `DaemonSet` pods) are active or terminating, or before `--cleanup-delay` expires. By default it never deletes policies it did not create (`--cleanup-auto-created-only=true`).
* Transient API errors return to `controller-runtime`'s rate-limited workqueue for retry.
* Required RBAC permissions are limited to reading/watching `Nodes`, `Namespaces`, and `Pods` (patching `Namespace` cooldown annotations and `Pod` `force-sync` annotations), managing `NamespaceOffloading` resources, emitting `Events`, and managing leader-election `Leases`.
