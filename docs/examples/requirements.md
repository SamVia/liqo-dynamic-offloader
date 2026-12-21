# Playground Requirements & Namespace Isolation Baseline

Peering two clusters with [Liqo](https://liqo.io/) exposes a remote virtual node in the local cluster, but keeps every namespace isolated by default until a `NamespaceOffloading` resource authorizes cross-cluster execution.

This guide provisions the two-cluster `kind` playground used across all examples and demonstrates how Liqo's Virtual Kubelet blocks workloads (`OffloadingBackOff`) when no offloading policy exists.

## Provision the playground

Ensure Docker, [`kind`](https://kind.sigs.k8s.io/), `kubectl`, Helm 3, and `liqoctl` (`v1.3.0` or newer) are installed on your workstation.

> **Tip:** To run all playground provisioning commands automatically in a single step, execute `./scripts/1-setup.sh` from the repository root.

1. **Create the local and remote `kind` clusters:**

   ```bash
   kind create cluster --name cluster-local
   kind create cluster --name cluster-remote
   ```

2. **Install Prometheus Operator CRDs and Liqo on both clusters:**

   ```bash
   PROM_CRDS="https://github.com/prometheus-operator/prometheus-operator/releases/download/v0.72.0/stripped-down-crds.yaml"
   kubectl --context kind-cluster-local apply --server-side -f "$PROM_CRDS"
   kubectl --context kind-cluster-remote apply --server-side -f "$PROM_CRDS"

   liqoctl install kind --cluster-id cluster-local --context kind-cluster-local --enable-metrics
   liqoctl install kind --cluster-id cluster-remote --context kind-cluster-remote --enable-metrics
   ```

3. **Peer `cluster-local` with `cluster-remote` over a NodePort gateway:**

   ```bash
   liqoctl peer \
     --context kind-cluster-local \
     --remote-context kind-cluster-remote \
     --gw-server-service-type NodePort
   ```

4. **Verify the virtual node and namespace state:**

   ```bash
   kubectl --context kind-cluster-local get nodes
   ```

   Once peering completes, `cluster-remote` appears as a `Ready` virtual node alongside the local control-plane node:

   ```text
   NAME                          STATUS   ROLES           AGE   VERSION
   cluster-local-control-plane   Ready    control-plane   2m    v1.35.0
   cluster-remote                Ready    agent           25s   v1.35.0
   ```

   Confirm that no `NamespaceOffloading` policies exist yet:

   ```bash
   kubectl --context kind-cluster-local get namespaceoffloadings -A
   ```

   ```text
   No resources found
   ```

## Observe the baseline isolation (`OffloadingBackOff`)

If you are reusing an existing playground, ensure no local or Helm instance of `liqo-dynamic-offloader` is running (`./scripts/0-reset.sh`).

Deploy a 1-replica `nginx` workload in `default` that explicitly targets the `cluster-remote` virtual node and tolerates Liqo's `virtual-node.liqo.io/not-allowed` taint:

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

> **Tip:** [`scripts/2-demo-isolation.sh`](../../scripts/2-demo-isolation.sh) applies this same manifest while streaming live pod status and formatted `ReflectionDisabled` alerts in your terminal.

Because the workload satisfies both the node selector and the virtual-node taint toleration, the standard Kubernetes scheduler assigns the pod to `cluster-remote`. However, Liqo's Virtual Kubelet acts as a second enforcement boundary and refuses to reflect the pod because `default` has no `NamespaceOffloading` policy.

Check the pod status in the local cluster:

```bash
kubectl --context kind-cluster-local get pods -n default -o wide
```

```text
NAME                                    READY   STATUS              RESTARTS   AGE   IP       NODE             NOMINATED NODE   READINESS GATES
liqo-trap-deployment-6b7c8d9f54-x9k2p   0/1     OffloadingBackOff   0          10s   <none>   cluster-remote   <none>           <none>
```

Inspect the warning events emitted by the Virtual Kubelet:

```bash
kubectl --context kind-cluster-local get events -n default --field-selector reason=ReflectionDisabled
```

```text
LAST SEEN   TYPE      REASON               OBJECT                                      MESSAGE
10s         Warning   ReflectionDisabled   pod/liqo-trap-deployment-6b7c8d9f54-x9k2p   Reflection disabled for namespace "default"
```

Confirm on the remote cluster that no shadow pod was created:

```bash
kubectl --context kind-cluster-remote get pods -n default
```

```text
No resources found in default namespace.
```

Without manual intervention (`liqoctl offload namespace default`) or `liqo-dynamic-offloader`, the pod remains stalled in `OffloadingBackOff` indefinitely.

## Clean up or continue

To remove only the trapped deployment and keep the two peered clusters running for the [Quick Start](quick-start.md):

```bash
kubectl --context kind-cluster-local delete deployment liqo-trap-deployment -n default
```

To destroy both `kind` clusters completely when you are done exploring all examples:

```bash
kind delete cluster --name cluster-local
kind delete cluster --name cluster-remote
```
