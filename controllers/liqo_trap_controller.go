package controllers

import (
	"context"
	"strconv"
	"time"

	offloadingv1beta1 "github.com/liqotech/liqo/apis/offloading/v1beta1"
	"github.com/liqotech/liqo/pkg/consts"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// Metrics for Prometheus.
var (
	liqoTrapOffloadingsCreatedTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "liqo_trap_offloadings_created_total",
			Help: "Total number of NamespaceOffloading policies successfully created by the trap controller",
		},
	)
)

func init() {
	metrics.Registry.MustRegister(liqoTrapOffloadingsCreatedTotal)
}

// LiqoTrapReconciler watches for Pods stuck in OffloadingBackOff and
// provisions the NamespaceOffloading policy required to rescue them.
type LiqoTrapReconciler struct {
	client.Client
	TargetClusters     []string
	AllowedNamespaces  []string
	ExcludedNamespaces []string
	WhitelistLabels    map[string]string
	BlacklistLabels    map[string]string
	// NamespaceMappingStrategy and PodOffloadingStrategy configure the spec of
	// newly created NamespaceOffloading policies (defaulting to DefaultName and
	// LocalAndRemote when unset).
	NamespaceMappingStrategy offloadingv1beta1.NamespaceMappingStrategyType
	PodOffloadingStrategy    offloadingv1beta1.PodOffloadingStrategyType
	BackoffDuration          time.Duration
	// MaxForceSyncAttempts bounds the force-sync patches applied to one pod;
	// 0 means unlimited.
	MaxForceSyncAttempts int
	// RequireExplicitLiqoToleration skips trapped pods that do not explicitly
	// tolerate virtual-node.liqo.io/not-allowed (e.g. pods scheduled onto a
	// virtual node only via a wildcard operator: Exists toleration).
	RequireExplicitLiqoToleration bool
	Recorder                      events.EventRecorder
	DryRun                        bool
}

// Annotations used to coordinate remediation attempts with Liqo's asynchronous
// offloading behavior.
const lastRemediationAnnotation = "dynamic-offloader.liqo.io/last-remediation"
const forceSyncAnnotation = "dynamic-offloader.liqo.io/force-sync"
const forceSyncAttemptsAnnotation = "dynamic-offloader.liqo.io/force-sync-attempts"

// autoCreatedLabel marks the NamespaceOffloading policies created by the Trap
// controller, so the Cleanup controller can tell them apart from policies
// created by hand (e.g. with liqoctl offload namespace).
// managedByLabel is the standard Kubernetes label naming the tool that manages
// the object: it is informational only, the Cleanup controller relies on
// autoCreatedLabel.
const (
	autoCreatedLabel      = "dynamic-offloader.liqo.io/auto-created"
	autoCreatedLabelValue = "true"
	managedByLabel        = "app.kubernetes.io/managed-by"
	managedByLabelValue   = "liqo-dynamic-offloader"
)

// maxForceSyncDelay caps the exponential spacing between force-sync attempts.
const maxForceSyncDelay = 5 * time.Minute

// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=offloading.liqo.io,resources=namespaceoffloadings,verbs=get;list;watch;create;patch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile handles pods trapped in Liqo's OffloadingBackOff state. It first
// ensures that the namespace has an offloading policy, then waits for Liqo's
// asynchronous admission and scheduling logic to process that policy.
//
// The pod is re-read after a requeue because Liqo may recover it without
// further intervention. If it remains trapped, the force-sync annotation
// requests a fresh synchronization attempt. A namespace-level remediation
// timestamp recorded on policy creation ensures all trapped pods wait out the
// initial webhook registration window (even across restarts), while per-pod
// exponential backoff paces subsequent force-sync retries independently.
func (r *LiqoTrapReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	namespaceName := req.Namespace
	podName := req.Name

	// Fail fast: validate namespace name patterns BEFORE any API server Get
	if !isNamespaceNameAllowed(namespaceName, r.AllowedNamespaces, r.ExcludedNamespaces) {
		return ctrl.Result{}, nil
	}

	var ns corev1.Namespace
	if err := r.Get(ctx, client.ObjectKey{Name: namespaceName}, &ns); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !isNamespaceLabelsAllowed(&ns, r.WhitelistLabels, r.BlacklistLabels) {
		// Protected namespaces must never be changed by automatic remediation.
		return ctrl.Result{}, nil
	}

	var stuckPod corev1.Pod
	if err := r.Get(ctx, req.NamespacedName, &stuckPod); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !stuckPod.DeletionTimestamp.IsZero() {
		// A terminating pod is already being removed; do not restart remediation
		// work or create a hot-loop while Kubernetes completes deletion.
		return ctrl.Result{}, nil
	}

	if !isPodTrapped(&stuckPod) {
		// Requeues bypass the predicate, so the pod may have recovered since it
		// was queued. Stop here: a recovered pod needs no policy and no sync.
		logger.Info("Pod is no longer in OffloadingBackOff. Nothing to do.", "pod", podName)
		return ctrl.Result{}, nil
	}

	if isDaemonSetPod(&stuckPod) {
		// A DaemonSet places a pod on every node it tolerates, virtual nodes
		// included: nobody asked to offload it, so it must not enable
		// offloading for its whole namespace.
		logger.V(1).Info("Pod belongs to a DaemonSet. Skipping remediation.", "namespace", namespaceName, "pod", podName)
		return ctrl.Result{}, nil
	}

	if r.RequireExplicitLiqoToleration && !hasExplicitLiqoToleration(&stuckPod) {
		// Without an explicit virtual-node.liqo.io/not-allowed toleration,
		// the pod only landed on the virtual node via a wildcard toleration
		// (e.g. operator: Exists with empty key) and must not trigger offloading.
		logger.V(1).Info("Pod has no explicit Liqo virtual-node toleration. Skipping remediation.", "namespace", namespaceName, "pod", podName)
		return ctrl.Result{}, nil
	}

	logger.V(1).Info("TRIGGER FAIL-FAST: Pod in OffloadingBackOff intercepted!", "namespace", namespaceName, "pod", podName)

	// Enforce the persisted namespace-level cooldown recorded on policy creation.
	// Persisting this timestamp makes the initial settle window survive restarts
	// and keeps concurrent trapped pods in the same namespace from force-syncing
	// before Liqo's webhooks finish registering.
	if lastRemediation := ns.GetAnnotations()[lastRemediationAnnotation]; lastRemediation != "" {
		remediationTime, parseErr := time.Parse(time.RFC3339Nano, lastRemediation)
		if parseErr == nil {
			remaining := r.BackoffDuration - time.Since(remediationTime)
			if remaining > 0 {
				logger.V(1).Info("Remediation backoff is active for namespace", "namespace", namespaceName, "remaining", remaining.Round(time.Millisecond))
				return ctrl.Result{RequeueAfter: remaining}, nil
			}
		}
	}

	offloadCR := &offloadingv1beta1.NamespaceOffloading{}
	err := r.Get(ctx, client.ObjectKey{Name: consts.DefaultNamespaceOffloadingName, Namespace: namespaceName}, offloadCR)

	if apierrors.IsNotFound(err) {
		// Create the minimum policy required to let Liqo establish remote
		// placement before the trapped pod is checked again.
		clusterSelector := corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{}}
		if len(r.TargetClusters) > 0 {
			clusterSelector.NodeSelectorTerms = []corev1.NodeSelectorTerm{{
				MatchExpressions: []corev1.NodeSelectorRequirement{{
					Key:      consts.RemoteClusterID,
					Operator: corev1.NodeSelectorOpIn,
					Values:   append([]string(nil), r.TargetClusters...),
				}},
			}}
		}

		mappingStrategy := r.NamespaceMappingStrategy
		if mappingStrategy == "" {
			mappingStrategy = offloadingv1beta1.DefaultNameMappingStrategyType
		}
		podStrategy := r.PodOffloadingStrategy
		if podStrategy == "" {
			podStrategy = offloadingv1beta1.LocalAndRemotePodOffloadingStrategyType
		}

		offloadCR = &offloadingv1beta1.NamespaceOffloading{
			ObjectMeta: metav1.ObjectMeta{
				Name:      consts.DefaultNamespaceOffloadingName,
				Namespace: namespaceName,
				Labels: map[string]string{
					autoCreatedLabel: autoCreatedLabelValue,
					managedByLabel:   managedByLabelValue,
				},
			},
			Spec: offloadingv1beta1.NamespaceOffloadingSpec{
				NamespaceMappingStrategy: mappingStrategy,
				PodOffloadingStrategy:    podStrategy,
				ClusterSelector:          clusterSelector,
			},
		}

		if r.DryRun {
			// The policy is never created in dry-run, so a requeue would only
			// repeat this branch forever. Report the whole remediation plan once.
			logger.Info("[DRY RUN] Would create NamespaceOffloading", "namespace", namespaceName)
			logger.Info("[DRY RUN] Would patch the stuck pod with force-sync annotation if still trapped after the backoff",
				"pod", podName, "backoff", r.BackoffDuration)
			return ctrl.Result{}, nil
		}

		if err := r.Create(ctx, offloadCR); err != nil {
			if !apierrors.IsAlreadyExists(err) {
				logger.Error(err, "Failed to create NamespaceOffloading policy")
				return ctrl.Result{}, err
			}
			// Another worker or replica created it in the meantime. The policy
			// exists, which is all this pass needed: check the pod again later.
			logger.V(1).Info("NamespaceOffloading was created concurrently.", "namespace", namespaceName)
			return ctrl.Result{RequeueAfter: r.BackoffDuration}, nil
		}
		logger.Info("Policy created. Requeueing to allow Liqo webhooks to register.", "namespace", namespaceName)
		liqoTrapOffloadingsCreatedTotal.Inc()

		if err := r.persistRemediationBackoff(ctx, namespaceName); err != nil {
			logger.Error(err, "Failed to persist namespace remediation backoff", "namespace", namespaceName)
		}

		// Requeue without blocking the worker while Liqo's webhooks and
		// asynchronous scheduling logic process the new policy.
		return ctrl.Result{RequeueAfter: r.BackoffDuration}, nil
	} else if err != nil {
		logger.Error(err, "Failed to fetch NamespaceOffloading policy")
		return ctrl.Result{}, err
	}

	if offloadCR.GetDeletionTimestamp() != nil {
		// The policy is being removed, usually by the Cleanup controller after
		// the namespace went idle. Syncing the pod against it would fail once
		// the deletion completes, so wait and recreate the policy afterwards.
		logger.Info("NamespaceOffloading is being deleted. Waiting to recreate it.", "namespace", namespaceName)
		return ctrl.Result{RequeueAfter: r.BackoffDuration}, nil
	}

	if r.DryRun {
		// Dry-run evaluates the same recovery path but does not create,
		// update, or annotate any cluster resource.
		logger.Info("[DRY RUN] Would patch the stuck pod with force-sync annotation", "pod", podName)
		return ctrl.Result{}, nil
	}

	attempts := forceSyncAttempts(&stuckPod)
	if r.MaxForceSyncAttempts > 0 && attempts >= r.MaxForceSyncAttempts {
		// Stop retrying a pod that never recovers, for example because the
		// policy excludes its cluster or the remote cluster is down.
		logger.Info("Force-sync limit reached. Giving up on the pod.", "pod", podName, "attempts", attempts)
		r.recordEvent(&stuckPod, corev1.EventTypeWarning, "ForceSyncLimitReached", "ForceSync",
			"Still in OffloadingBackOff after %d force-sync attempts. Check the NamespaceOffloading policy and the remote cluster, then delete the pod to retry.", attempts)
		return ctrl.Result{}, nil
	}
	if attempts > 0 {
		// Space retries out exponentially, measured from the last sync.
		if remaining := forceSyncDelay(r.BackoffDuration, attempts) - time.Since(lastForceSync(&stuckPod)); remaining > 0 {
			return ctrl.Result{RequeueAfter: remaining}, nil
		}
	}

	originalPod := stuckPod.DeepCopy()

	annotations := stuckPod.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}
	// The timestamp changes the pod object and asks downstream Liqo
	// components to process a new synchronization attempt.
	annotations[forceSyncAnnotation] = time.Now().UTC().Format(time.RFC3339Nano)
	annotations[forceSyncAttemptsAnnotation] = strconv.Itoa(attempts + 1)
	stuckPod.SetAnnotations(annotations)

	if err := r.Patch(ctx, &stuckPod, client.MergeFrom(originalPod)); err != nil {
		logger.Error(err, "Failed to patch the stuck pod for forced sync", "pod", podName)
		return ctrl.Result{}, err
	}

	logger.Info("Successfully patched the stuck pod to trigger kubelet sync.", "pod", podName, "attempt", attempts+1)

	// Check again later even without new events, so a pod that stays
	// trapped gets its next attempt or reaches the limit.
	return ctrl.Result{RequeueAfter: forceSyncDelay(r.BackoffDuration, attempts+1)}, nil
}

// persistRemediationBackoff records the remediation time on the namespace.
// The merge patch only sends this annotation, so concurrent changes to other
// namespace metadata are preserved without conflict retries. Concurrent
// writers of the same annotation are harmless: the value is the current time.
func (r *LiqoTrapReconciler) persistRemediationBackoff(ctx context.Context, namespace string) error {
	var ns corev1.Namespace
	if err := r.Get(ctx, client.ObjectKey{Name: namespace}, &ns); err != nil {
		return err
	}

	originalNS := ns.DeepCopy()
	annotations := ns.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}
	annotations[lastRemediationAnnotation] = time.Now().UTC().Format(time.RFC3339Nano)
	ns.SetAnnotations(annotations)

	return r.Patch(ctx, &ns, client.MergeFrom(originalNS))
}

// forceSyncAttempts returns how many force-sync patches the pod has received.
func forceSyncAttempts(pod *corev1.Pod) int {
	n, err := strconv.Atoi(pod.GetAnnotations()[forceSyncAttemptsAnnotation])
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// lastForceSync returns when the pod was last force-synced, or the zero time
// when the annotation is missing or malformed.
func lastForceSync(pod *corev1.Pod) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, pod.GetAnnotations()[forceSyncAnnotation])
	return t
}

// forceSyncDelay is the wait after the given number of attempts: the base
// backoff, doubled after each attempt and capped at maxForceSyncDelay.
func forceSyncDelay(base time.Duration, attempts int) time.Duration {
	delay := base
	for i := 1; i < attempts && delay < maxForceSyncDelay; i++ {
		delay *= 2
	}
	if delay > maxForceSyncDelay {
		return maxForceSyncDelay
	}
	return delay
}

// recordEvent emits a Kubernetes event when a recorder is configured.
func (r *LiqoTrapReconciler) recordEvent(obj runtime.Object, eventType, reason, action, note string, args ...any) {
	if r.Recorder != nil {
		r.Recorder.Eventf(obj, nil, eventType, reason, action, note, args...)
	}
}

// isPodTrapped checks the pod reason and both application and init-container
// waiting states because Liqo may report OffloadingBackOff at any of them.
func isPodTrapped(pod *corev1.Pod) bool {
	if pod.Status.Reason == "OffloadingBackOff" {
		return true
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.State.Waiting != nil && cs.State.Waiting.Reason == "OffloadingBackOff" {
			return true
		}
	}
	for _, cs := range pod.Status.InitContainerStatuses {
		if cs.State.Waiting != nil && cs.State.Waiting.Reason == "OffloadingBackOff" {
			return true
		}
	}
	return false
}

// isDaemonSetPod reports whether the pod is controlled by a DaemonSet.
func isDaemonSetPod(pod *corev1.Pod) bool {
	owner := metav1.GetControllerOf(pod)
	return owner != nil && owner.Kind == "DaemonSet"
}

// hasExplicitLiqoToleration reports whether the pod explicitly tolerates
// Liqo's virtual-node taint (virtual-node.liqo.io/not-allowed), as opposed to
// matching it incidentally through a wildcard (key: "", operator: Exists)
// toleration.
func hasExplicitLiqoToleration(pod *corev1.Pod) bool {
	for _, t := range pod.Spec.Tolerations {
		if t.Key == consts.VirtualNodeTolerationKey {
			return true
		}
	}
	return false
}

// LiqoTrapPredicate filters pod events to current OffloadingBackOff states on
// non-DaemonSet pods. Delete events are ignored because a deleted pod no longer
// needs remediation.
func LiqoTrapPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			pod, ok := e.Object.(*corev1.Pod)
			return ok && isPodTrapped(pod) && !isDaemonSetPod(pod)
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			newPod, ok := e.ObjectNew.(*corev1.Pod)
			return ok && isPodTrapped(newPod) && !isDaemonSetPod(newPod)
		},
		DeleteFunc: func(e event.DeleteEvent) bool { return false },
	}
}

// SetupWithManager registers the reconciler for pod events and applies the
// predicate before requests enter the controller work queue.
func (r *LiqoTrapReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("liqo-trap").
		For(&corev1.Pod{}).
		WithEventFilter(LiqoTrapPredicate()).
		Complete(r)
}
