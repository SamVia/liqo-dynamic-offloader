#!/bin/bash
set -euo pipefail
export PATH="$PATH:/usr/local/bin:/snap/bin"

# Measures pod startup time from `kubectl apply` of a 1-replica Deployment
# (pre-cached pause container) until the Deployment is Available and the
# remote pod is Running and Ready.
#
# Scenarios:
#   A. Baseline:      Manual namespace offloading before Deployment
#   B. Dynamic cold:  Operator enabled, first pod in a non-offloaded namespace
#   C. Post-trap:     Pod already in OffloadingBackOff, then manual liqoctl offload
#   D. Dynamic warm:  Second pod in the namespace offloaded by Scenario B
#
# Usage:
#   ./scripts/9-benchmark-startup.sh [RUNS] [TRAP_BACKOFF] [OUT_FILE]
#
# Arguments:
#   RUNS          Iterations per scenario (default: 5)
#   TRAP_BACKOFF  Operator --trap-backoff duration (default: 2s)
#   OUT_FILE      Output file for per-run timings and stats (default: /tmp/liqo-benchmark-results.txt)
#
# Environment:
#   REMOTE_CLUSTER  Target remote cluster ID (default: cluster-remote)

if [[ "${1:-}" == "-h" || "${1:-}" == "--help" ]]; then
  sed -n '5,24p' "$0" | sed 's/^# \{0,1\}//'
  exit 0
fi

RUNS="${1:-5}"
TRAP_BACKOFF="${2:-2s}"
OUT_FILE="${3:-/tmp/liqo-benchmark-results.txt}"
REMOTE_CLUSTER="${REMOTE_CLUSTER:-cluster-remote}"
HELM_RELEASE="liqo-dynamic-offloader"
OPERATOR_NAMESPACE="default"
BENCH_IMAGE_REPO="liqo-dynamic-offloader"
BENCH_IMAGE_TAG="bench"

if ! [[ "$RUNS" =~ ^[1-9][0-9]*$ ]]; then
  echo "ERROR: RUNS must be a positive integer (got: '$RUNS')." >&2
  exit 1
fi

mkdir -p "$(dirname "$OUT_FILE")"
: > "$OUT_FILE"

log_out() {
  echo -e "$1"
  echo -e "$1" | sed 's/\x1b\[[0-9;]*m//g' >> "$OUT_FILE"
}

echo -e "\033[1;36m=================================================================\033[0m"
echo -e "\033[1;36m  Liqo Dynamic Offloader — Startup Latency Benchmark\033[0m"
echo -e "\033[1;36m  Runs per scenario: ${RUNS} | trap-backoff: ${TRAP_BACKOFF}\033[0m"
echo -e "\033[1;36m  Output file:       ${OUT_FILE}\033[0m"
echo -e "\033[1;36m=================================================================\033[0m"

# 1. Ensure local and remote Kind clusters with Liqo peering are ready.
bash ./scripts/1-setup.sh 1
kubectl config use-context kind-cluster-local >/dev/null

# 2. Detect the minimal pause image already cached in the remote Kind node (0 ms pull).
PAUSE_IMAGE=$(docker exec "${REMOTE_CLUSTER}-control-plane" crictl images --output json 2>/dev/null \
  | grep -oE 'registry\.k8s\.io/pause:[0-9]+\.[0-9]+' | head -n 1 || true)
if [ -z "$PAUSE_IMAGE" ]; then
  PAUSE_IMAGE="registry.k8s.io/pause:3.10"
  echo "[Prep] Pulling and loading ${PAUSE_IMAGE} into ${REMOTE_CLUSTER}..."
  docker pull "$PAUSE_IMAGE" >/dev/null
  kind load docker-image "$PAUSE_IMAGE" --name "$REMOTE_CLUSTER" >/dev/null
fi
echo -e "\033[1;32m[Info] Pre-cached minimal container image: ${PAUSE_IMAGE}\033[0m"

# 3. Build and load the local operator image so the benchmark tests current HEAD.
echo -e "\n\033[1;33m[Prep] Building and loading local operator image (${BENCH_IMAGE_REPO}:${BENCH_IMAGE_TAG})...\033[0m"
docker build -q -t "${BENCH_IMAGE_REPO}:${BENCH_IMAGE_TAG}" . >/dev/null
kind load docker-image "${BENCH_IMAGE_REPO}:${BENCH_IMAGE_TAG}" --name cluster-local >/dev/null

# Ensure no in-cluster Helm release or local operator binary is running before baseline Scenarios A and C.
pkill -9 -f "liqo-manager-test" 2>/dev/null || true
pkill -f "go run ./main.go" 2>/dev/null || true
helm uninstall "$HELM_RELEASE" --namespace "$OPERATOR_NAMESPACE" >/dev/null 2>&1 || true

cleanup_bench() {
  echo -e "\n\033[1;33m[Cleanup] Removing temporary benchmark namespaces and Helm release...\033[0m"
  kubectl delete namespace "bench-warmup-baseline" "bench-warmup-dynamic" \
    --ignore-not-found=true --wait=false >/dev/null 2>&1 || true
  for i in $(seq 1 "$RUNS"); do
    kubectl delete namespace "bench-manual-$i" "bench-late-$i" "bench-dynamic-$i" \
      --ignore-not-found=true --wait=false >/dev/null 2>&1 || true
  done
  helm uninstall "$HELM_RELEASE" --namespace "$OPERATOR_NAMESPACE" >/dev/null 2>&1 || true
}
trap cleanup_bench EXIT

# teardown_bench_namespace waits synchronously for workload, ShadowPod, and Liqo
# NamespaceOffloading/NamespaceMap finalizer removal before returning so no
# background teardown work can contend with the next timed iteration.
teardown_bench_namespace() {
  local ns="$1"
  kubectl delete deployment --all -n "$ns" --ignore-not-found=true --wait=true >/dev/null 2>&1 || true
  kubectl delete namespaceoffloading offloading -n "$ns" --ignore-not-found=true --wait=true >/dev/null 2>&1 || true
  kubectl delete namespace "$ns" --ignore-not-found=true --wait=true >/dev/null 2>&1 || true
  sleep 0.3
}

now_ms() {
  # Use monotonic clock to remain immune to wall-clock adjustments (e.g., NTP / WSL2 sync).
  if command -v python3 >/dev/null 2>&1; then
    python3 -c 'import time; print(time.monotonic_ns() // 1000000)'
  elif command -v python >/dev/null 2>&1; then
    python -c 'import time; print(time.monotonic_ns() // 1000000)'
  else
    awk '{printf "%.0f\n", $1 * 1000}' /proc/uptime
  fi
}

apply_minimal_deployment() {
  local ns="$1"
  local name="$2"
  local app_label="$3"
  cat <<EOF | kubectl apply -f - >/dev/null
apiVersion: apps/v1
kind: Deployment
metadata:
  name: ${name}
  namespace: ${ns}
spec:
  replicas: 1
  selector:
    matchLabels:
      app: ${app_label}
  template:
    metadata:
      labels:
        app: ${app_label}
    spec:
      containers:
      - name: pause
        image: ${PAUSE_IMAGE}
        imagePullPolicy: IfNotPresent
      nodeSelector:
        kubernetes.io/hostname: ${REMOTE_CLUSTER}
      tolerations:
      - key: "virtual-node.liqo.io/not-allowed"
        operator: "Exists"
EOF
}

wait_offloading_ready() {
  local ns="$1"
  for _ in $(seq 1 60); do
    local phase
    phase=$(kubectl get namespaceoffloading offloading -n "$ns" -o jsonpath='{.status.offloadingPhase}' 2>/dev/null || true)
    if [ "$phase" = "Ready" ]; then
      return 0
    fi
    sleep 0.5
  done
  echo "ERROR: NamespaceOffloading in namespace '${ns}' did not reach Ready phase in time." >&2
  return 1
}

verify_remote_pod_running() {
  local ns="$1"
  local app_label="$2"
  local remote_ns
  remote_ns=$(kubectl get namespaceoffloading offloading -n "$ns" -o jsonpath='{.status.remoteNamespaceName}' 2>/dev/null || echo "$ns")
  local phase=""
  local ready=""
  for _ in $(seq 1 15); do
    phase=$(kubectl --context "kind-${REMOTE_CLUSTER}" get pods -n "$remote_ns" -l "app=${app_label}" -o jsonpath='{.items[0].status.phase}' 2>/dev/null || true)
    ready=$(kubectl --context "kind-${REMOTE_CLUSTER}" get pods -n "$remote_ns" -l "app=${app_label}" -o jsonpath='{.items[0].status.conditions[?(@.type=="Ready")].status}' 2>/dev/null || true)
    if [ "$phase" = "Running" ] && [ "$ready" = "True" ]; then
      return 0
    fi
    sleep 0.2
  done
  echo "ERROR: Remote pod in '${remote_ns}' (app=${app_label}) did not reach Running/Ready (phase='${phase:-none}', ready='${ready:-none}')." >&2
  return 1
}

wait_pod_trapped() {
  local ns="$1"
  local app_label="$2"
  for _ in $(seq 1 75); do
    local reasons
    reasons=$(kubectl get pods -n "$ns" -l "app=${app_label}" \
      -o jsonpath='{.items[0].status.reason} {.items[0].status.containerStatuses[*].state.waiting.reason} {.items[0].status.initContainerStatuses[*].state.waiting.reason}' 2>/dev/null || true)
    if [[ "$reasons" == *"OffloadingBackOff"* ]]; then
      return 0
    fi
    sleep 0.2
  done
  echo "ERROR: Pod in namespace '${ns}' (app=${app_label}) did not enter OffloadingBackOff within 15s." >&2
  return 1
}

wait_operator_leader() {
  for _ in $(seq 1 60); do
    if kubectl logs "deployment/${HELM_RELEASE}" -n "$OPERATOR_NAMESPACE" 2>/dev/null | grep -qi "successfully acquired lease"; then
      return 0
    fi
    sleep 1
  done
  echo "ERROR: Operator deployment '${HELM_RELEASE}' did not acquire leader lease within 60s." >&2
  return 1
}

declare -a TIMES_A=()
declare -a TIMES_B=()
declare -a TIMES_C=()
declare -a TIMES_D=()

# Untimed baseline warmup so API server, scheduler, webhook TLS pools, and Liqo
# Virtual Kubelet caches are at steady state before Run 1 of Scenario A.
echo -e "\n\033[1;33m[Warmup] Executing untimed control-plane warmup round...\033[0m"
teardown_bench_namespace "bench-warmup-baseline"
kubectl create namespace "bench-warmup-baseline" >/dev/null
liqoctl offload namespace "bench-warmup-baseline" \
  --namespace-mapping-strategy DefaultName \
  --pod-offloading-strategy LocalAndRemote >/dev/null
wait_offloading_ready "bench-warmup-baseline"
apply_minimal_deployment "bench-warmup-baseline" "bench-deploy" "bench-warmup"
kubectl wait --for=condition=Available deployment/bench-deploy -n "bench-warmup-baseline" --timeout=120s >/dev/null
verify_remote_pod_running "bench-warmup-baseline" "bench-warmup"
teardown_bench_namespace "bench-warmup-baseline"

# ------------------------------------------------------------------------------
# SCENARIO A: Baseline — Manual Offloading BEFORE Deployment
# ------------------------------------------------------------------------------
log_out "\n>>> SCENARIO A: Baseline (Manual Offloading BEFORE Deployment) <<<"
for i in $(seq 1 "$RUNS"); do
  ns="bench-manual-$i"
  teardown_bench_namespace "$ns"
  kubectl create namespace "$ns" >/dev/null

  liqoctl offload namespace "$ns" \
    --namespace-mapping-strategy DefaultName \
    --pod-offloading-strategy LocalAndRemote >/dev/null
  wait_offloading_ready "$ns"

  t0=$(now_ms)
  apply_minimal_deployment "$ns" "bench-deploy" "bench-a"
  kubectl wait --for=condition=Available deployment/bench-deploy -n "$ns" --timeout=120s >/dev/null
  t1=$(now_ms)

  verify_remote_pod_running "$ns" "bench-a"
  delta_ms=$((t1 - t0))
  TIMES_A+=("$delta_ms")
  printf "  Run %2d/%d: %.3f s (%d ms)\n" "$i" "$RUNS" "$(awk "BEGIN {printf \"%.3f\", $delta_ms/1000}")" "$delta_ms" | tee -a "$OUT_FILE"

  teardown_bench_namespace "$ns"
done

# ------------------------------------------------------------------------------
# SCENARIO C: Post-Trap Manual Recovery (liqoctl offload AFTER OffloadingBackOff)
# ------------------------------------------------------------------------------
log_out "\n>>> SCENARIO C: Post-Trap Manual Recovery (from OffloadingBackOff, Operator OFF) <<<"
for i in $(seq 1 "$RUNS"); do
  ns="bench-late-$i"
  teardown_bench_namespace "$ns"
  kubectl create namespace "$ns" >/dev/null

  apply_minimal_deployment "$ns" "bench-deploy" "bench-c"
  wait_pod_trapped "$ns" "bench-c"

  t0=$(now_ms)
  liqoctl offload namespace "$ns" \
    --namespace-mapping-strategy DefaultName \
    --pod-offloading-strategy LocalAndRemote >/dev/null
  kubectl wait --for=condition=Available deployment/bench-deploy -n "$ns" --timeout=180s >/dev/null
  t1=$(now_ms)

  verify_remote_pod_running "$ns" "bench-c"
  delta_ms=$((t1 - t0))
  TIMES_C+=("$delta_ms")
  printf "  Run %2d/%d: %.3f s (%d ms)\n" "$i" "$RUNS" "$(awk "BEGIN {printf \"%.3f\", $delta_ms/1000}")" "$delta_ms" | tee -a "$OUT_FILE"

  teardown_bench_namespace "$ns"
done

# ------------------------------------------------------------------------------
# Deploy liqo-dynamic-offloader for Scenarios B and D
# ------------------------------------------------------------------------------
echo -e "\n\033[1;33m[Prep] Deploying liqo-dynamic-offloader via Helm (trapBackoff=${TRAP_BACKOFF})...\033[0m"
helm upgrade --install "$HELM_RELEASE" charts/liqo-dynamic-offloader \
  --namespace "$OPERATOR_NAMESPACE" \
  --create-namespace \
  --set-string image.repository="$BENCH_IMAGE_REPO" \
  --set-string image.tag="$BENCH_IMAGE_TAG" \
  --set image.pullPolicy=IfNotPresent \
  --set-string config.targetClusterIDs="$REMOTE_CLUSTER" \
  --set-string config.trapBackoff="$TRAP_BACKOFF" \
  --set-string config.cleanupDelay="60s" >/dev/null

kubectl wait --for=condition=Available "deployment/${HELM_RELEASE}" \
  --namespace "$OPERATOR_NAMESPACE" --timeout=60s >/dev/null
wait_operator_leader

# Untimed dynamic warmup so controller-runtime's lazy NamespaceOffloading
# informer cache is started and synced before steady-state Runs 1..N.
echo -e "\033[1;33m[Warmup] Executing untimed operator informer-cache warmup round...\033[0m"
teardown_bench_namespace "bench-warmup-dynamic"
kubectl create namespace "bench-warmup-dynamic" >/dev/null
apply_minimal_deployment "bench-warmup-dynamic" "bench-deploy" "bench-warmup-dyn"
kubectl wait --for=condition=Available deployment/bench-deploy -n "bench-warmup-dynamic" --timeout=120s >/dev/null
verify_remote_pod_running "bench-warmup-dynamic" "bench-warmup-dyn"
teardown_bench_namespace "bench-warmup-dynamic"

# ------------------------------------------------------------------------------
# SCENARIO B (Cold Start) & SCENARIO D (Warm Start — 2nd Pod)
# ------------------------------------------------------------------------------
log_out "\n>>> SCENARIO B (Dynamic Cold Start) & SCENARIO D (Dynamic Warm Start) <<<"
for i in $(seq 1 "$RUNS"); do
  ns="bench-dynamic-$i"
  teardown_bench_namespace "$ns"
  kubectl create namespace "$ns" >/dev/null

  # Scenario B: First pod in a non-offloaded namespace.
  t0=$(now_ms)
  apply_minimal_deployment "$ns" "bench-deploy-1" "bench-b"
  kubectl wait --for=condition=Available deployment/bench-deploy-1 -n "$ns" --timeout=120s >/dev/null
  t1=$(now_ms)

  verify_remote_pod_running "$ns" "bench-b"
  delta_b=$((t1 - t0))
  TIMES_B+=("$delta_b")

  # Scenario D: Second pod in the same (now dynamically offloaded) namespace.
  t2=$(now_ms)
  apply_minimal_deployment "$ns" "bench-deploy-2" "bench-d"
  kubectl wait --for=condition=Available deployment/bench-deploy-2 -n "$ns" --timeout=120s >/dev/null
  t3=$(now_ms)

  verify_remote_pod_running "$ns" "bench-d"
  delta_d=$((t3 - t2))
  TIMES_D+=("$delta_d")

  printf "  Run %2d/%d: Cold (B)=%.3f s (%d ms) | Warm (D)=%.3f s (%d ms)\n" \
    "$i" "$RUNS" \
    "$(awk "BEGIN {printf \"%.3f\", $delta_b/1000}")" "$delta_b" \
    "$(awk "BEGIN {printf \"%.3f\", $delta_d/1000}")" "$delta_d" | tee -a "$OUT_FILE"

  teardown_bench_namespace "$ns"
done

# ------------------------------------------------------------------------------
# Summary Statistics
# ------------------------------------------------------------------------------
calc_stats() {
  local label="$1"
  shift
  local vals=("$@")
  printf "%s\n" "${vals[@]}" | sort -n | awk -v lbl="$label" '
    { a[NR]=$1; sum+=$1 }
    END {
      mean_ms = sum / NR;
      for (i=1; i<=NR; i++) sq += (a[i] - mean_ms)^2;
      sd_ms = (NR > 1) ? sqrt(sq / (NR - 1)) : 0;
      mean = mean_ms / 1000.0;
      sd   = sd_ms / 1000.0;
      min  = a[1] / 1000.0;
      max  = a[NR] / 1000.0;
      if (NR % 2 == 1) med = a[(NR+1)/2] / 1000.0;
      else med = (a[NR/2] + a[NR/2+1]) / 2.0 / 1000.0;
      printf "%-44s | min=%6.3fs | med=%6.3fs | mean=%6.3fs (±%.3fs) | max=%6.3fs\n", lbl, min, med, mean, sd, max;
    }
  '
}

mean_sec() {
  printf "%s\n" "$@" | awk '{sum+=$1} END {printf "%.6f", (sum/NR)/1000.0}'
}

median_sec() {
  printf "%s\n" "$@" | sort -n | awk '{a[NR]=$1} END {if (NR%2==1) printf "%.6f", a[(NR+1)/2]/1000.0; else printf "%.6f", ((a[NR/2]+a[NR/2+1])/2.0)/1000.0}'
}

{
  echo ""
  echo "================================================================================================================"
  echo "  BENCHMARK SUMMARY (N=${RUNS}, image=${PAUSE_IMAGE}, trap-backoff=${TRAP_BACKOFF}, date=$(date -Iseconds))"
  echo "================================================================================================================"
  calc_stats "Scenario A: Manual Offload BEFORE (Baseline)" "${TIMES_A[@]}"
  calc_stats "Scenario B: Dynamic Offloader (1st / Cold)" "${TIMES_B[@]}"
  calc_stats "Scenario C: Post-Trap Manual Recovery" "${TIMES_C[@]}"
  calc_stats "Scenario D: Dynamic Offloader (2nd / Warm)" "${TIMES_D[@]}"
  echo "----------------------------------------------------------------------------------------------------------------"

  MEAN_A=$(mean_sec "${TIMES_A[@]}")
  MEAN_B=$(mean_sec "${TIMES_B[@]}")
  MEAN_D=$(mean_sec "${TIMES_D[@]}")
  MED_A=$(median_sec "${TIMES_A[@]}")
  MED_B=$(median_sec "${TIMES_B[@]}")
  MED_D=$(median_sec "${TIMES_D[@]}")

  awk -v ma="$MEAN_A" -v mb="$MEAN_B" -v md="$MEAN_D" -v meda="$MED_A" -v medb="$MED_B" -v medd="$MED_D" '
    BEGIN {
      printf "  First-pod overhead  (B - A): mean=%+.3fs (%.3fs -> %.3fs) | median=%+.3fs (%.3fs -> %.3fs)\n", mb-ma, ma, mb, medb-meda, meda, medb;
      printf "  Second-pod overhead (D - A): mean=%+.3fs (%.3fs -> %.3fs) | median=%+.3fs (%.3fs -> %.3fs)\n", md-ma, ma, md, medd-meda, meda, medd;
    }
  '
  echo "================================================================================================================"
} | tee -a "$OUT_FILE"

echo -e "\n\033[1;32m[Done] Benchmark results saved to: ${OUT_FILE}\033[0m"
