package controllers

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	offloadingv1beta1 "github.com/liqotech/liqo/apis/offloading/v1beta1"
	"github.com/liqotech/liqo/pkg/consts"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// Metrics for Prometheus.
var (
	liqoCleanupNamespacesTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "liqo_cleanup_namespaces_total",
			Help: "Total number of namespace offloading policies successfully cleaned up",
		},
	)

	liqoCleanupActiveRemotePods = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "liqo_cleanup_active_remote_pods",
			Help: "Number of active or terminating pods relying on the remote cluster",
		},
		[]string{"namespace"},
	)
)

func init() {
	metrics.Registry.MustRegister(liqoCleanupNamespacesTotal, liqoCleanupActiveRemotePods)
}

// LiqoCleanupReconciler manages NamespaceOffloading resources based on active remote workloads.
type LiqoCleanupReconciler struct {
	client.Client
	TargetClusters     []string
	AllowedNamespaces  []string
	ExcludedNamespaces []string
	WhitelistLabels    map[string]string
	BlacklistLabels    map[string]string
	Recorder           events.EventRecorder
	CleanupDelay       time.Duration
	// AutoCreatedOnly restricts cleanup to the policies created by the Trap
	// controller (labeled with autoCreatedLabel). When false, any policy in an
	// allowed namespace is cleaned up, including the ones created by hand.
	AutoCreatedOnly bool
	DryRun          bool
}

const emptySinceAnnotation = "dynamic-offloader.liqo.io/empty-since"

// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch
// +kubebuilder:rbac:groups=offloading.liqo.io,resources=namespaceoffloadings,verbs=get;list;watch;patch;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile removes a NamespaceOffloading policy after the namespace has
// remained free of active remote workloads for the configured cleanup delay.
//
// The empty-since annotation persists the countdown in the API so the cleanup
// decision survives controller restarts and is based on observed cluster state
// rather than an in-memory timer.
func (r *LiqoCleanupReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	// Requests come from pod events or from NamespaceOffloading events: both
	// carry the namespace, which is the only part of the request used here.
	namespace := req.Namespace

	// Fail fast: validate namespace name patterns BEFORE any API server Get
	if !r.isNamespaceNameAllowed(namespace) {
		return ctrl.Result{}, nil
	}

	var ns corev1.Namespace
	if err := r.Get(ctx, client.ObjectKey{Name: namespace}, &ns); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !r.isNamespaceLabelsAllowed(&ns) {
		// Protected namespaces must not have their offloading policy changed.
		return ctrl.Result{}, nil
	}

	offloadCR := &offloadingv1beta1.NamespaceOffloading{}
	if err := r.Get(ctx, client.ObjectKey{Name: consts.DefaultNamespaceOffloadingName, Namespace: namespace}, offloadCR); err != nil {
		// Cleanup is already complete when the policy no longer exists.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if r.AutoCreatedOnly && offloadCR.GetLabels()[autoCreatedLabel] != autoCreatedLabelValue {
		// Policies created by hand belong to the user: leave them alone.
		logger.V(1).Info("NamespaceOffloading not created by the Trap controller. Skipping cleanup.", "namespace", namespace)
		return ctrl.Result{}, nil
	}

	var podList corev1.PodList
	// Use the namespace field index registered in SetupWithManager so the
	// cache can select only pods belonging to this reconciliation request.
	if err := r.List(ctx, &podList, client.MatchingFields{"metadata.namespace": namespace}); err != nil {
		logger.Error(err, "Failed to list pods in namespace")
		return ctrl.Result{}, err
	}

	// Count active pods relying on the remote cluster. Pending pods with an
	// explicit remote target are included because they still depend on the
	// NamespaceOffloading policy to complete scheduling.
	activeOffloadedPods := 0
	for _, pod := range podList.Items {
		if isDaemonSetPod(&pod) {
			// The Trap controller never enables offloading for DaemonSet pods,
			// so they must not keep a policy alive either: they stay on the
			// virtual node and the count would never reach zero.
			continue
		}

		explicitTarget := r.podTargetsAllowedCluster(ctx, &pod)
		scheduledRemote := r.isLiqoRemotePod(ctx, &pod)

		if explicitTarget || scheduledRemote {
			isTerminating := !pod.DeletionTimestamp.IsZero()
			isTerminalPhase := pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed

			// Terminating pods remain active until deletion completes, while
			// succeeded and failed pods no longer require remote placement.
			if isTerminating || !isTerminalPhase {
				activeOffloadedPods++
			}
		}
	}

	liqoCleanupActiveRemotePods.WithLabelValues(namespace).Set(float64(activeOffloadedPods))

	annotations := offloadCR.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}

	if activeOffloadedPods == 0 {
		if r.CleanupDelay == 0 {
			// A zero delay is an explicit operator choice to disable automatic
			// deletion while retaining metrics and reconciliation behavior.
			logger.Info("Cleanup delay is 0, offloading policy will never be deleted automatically.", "namespace", namespace)
			return ctrl.Result{}, nil
		}

		emptySinceStr, hasAnnotation := annotations[emptySinceAnnotation]
		if !hasAnnotation {
			if r.DryRun {
				// The annotation is never written in dry-run, so a requeue would
				// only repeat this branch forever. Report the whole plan once.
				logger.Info("[DRY RUN] Would set empty-since annotation", "namespace", namespace)
				logger.Info("[DRY RUN] Would delete NamespaceOffloading if the namespace stays empty for the cleanup delay",
					"namespace", namespace, "delay", r.CleanupDelay)
				return ctrl.Result{}, nil
			}

			originalCR := offloadCR.DeepCopy()

			// Start a durable countdown instead of deleting immediately. This
			// protects against short gaps between remote workload transitions.
			annotations[emptySinceAnnotation] = time.Now().UTC().Format(time.RFC3339)
			offloadCR.SetAnnotations(annotations)

			if err := r.Patch(ctx, offloadCR, client.MergeFrom(originalCR)); err != nil {
				return ctrl.Result{}, err
			}
			logger.Info("Namespace is empty. Starting cleanup countdown.", "namespace", namespace, "delay", r.CleanupDelay)
			return ctrl.Result{RequeueAfter: r.CleanupDelay}, nil
		}

		emptySince, err := time.Parse(time.RFC3339, emptySinceStr)
		if err != nil {
			// An unreadable value would parse as the zero time and delete the
			// policy at once, skipping the grace period. Restart the countdown
			// from now instead, and say so on the policy.
			if r.DryRun {
				logger.Info("[DRY RUN] Would restart cleanup countdown: invalid empty-since annotation", "namespace", namespace, "value", emptySinceStr)
				return ctrl.Result{}, nil
			}

			restartedAt := time.Now().UTC().Format(time.RFC3339)
			originalCR := offloadCR.DeepCopy()
			annotations[emptySinceAnnotation] = restartedAt
			offloadCR.SetAnnotations(annotations)

			if err := r.Patch(ctx, offloadCR, client.MergeFrom(originalCR)); err != nil {
				return ctrl.Result{}, err
			}
			logger.Info("Invalid empty-since annotation. Restarted cleanup countdown.",
				"namespace", namespace, "invalidValue", emptySinceStr, "emptySince", restartedAt)
			r.recordEvent(offloadCR, corev1.EventTypeWarning, "InvalidEmptySince", "RestartCleanupCountdown",
				"Ignored invalid %s value %q; cleanup countdown restarted at %s.", emptySinceAnnotation, emptySinceStr, restartedAt)
			return ctrl.Result{RequeueAfter: r.CleanupDelay}, nil
		}
		if time.Since(emptySince) >= r.CleanupDelay {
			if !r.DryRun {
				// Delete only after the namespace has stayed empty for the full
				// delay, then emit a custom Kubernetes event.
				if err := r.Delete(ctx, offloadCR); client.IgnoreNotFound(err) != nil {
					logger.Error(err, "Failed to delete NamespaceOffloading")
					return ctrl.Result{}, err
				}
				logger.Info("Successfully deleted NamespaceOffloading. Namespace isolation restored.", "namespace", namespace)
				liqoCleanupNamespacesTotal.Inc()
				r.recordEvent(offloadCR, corev1.EventTypeNormal, "SuccessfulCleanup", "RevokeOffloading",
					"Namespace isolation restored: offloading policy revoked.")
			} else {
				// Dry-run preserves the countdown and reports the deletion that
				// would have occurred without changing cluster state.
				logger.Info("[DRY RUN] Would delete NamespaceOffloading", "namespace", namespace)
			}
		} else {
			return ctrl.Result{RequeueAfter: r.CleanupDelay - time.Since(emptySince)}, nil
		}

	} else {
		if _, hasAnnotation := annotations[emptySinceAnnotation]; hasAnnotation {
			originalCR := offloadCR.DeepCopy()

			// New remote work invalidates the countdown and keeps the policy in
			// place for subsequent scheduling and reconciliation.
			delete(annotations, emptySinceAnnotation)
			offloadCR.SetAnnotations(annotations)

			if !r.DryRun {
				if err := r.Patch(ctx, offloadCR, client.MergeFrom(originalCR)); err != nil {
					return ctrl.Result{}, err
				}
				logger.Info("New remote pods detected. Canceled cleanup countdown.", "namespace", namespace)
			} else {
				logger.Info("[DRY RUN] Would remove empty-since annotation", "namespace", namespace)
			}
		}
	}

	return ctrl.Result{}, nil
}

// isNamespaceNameAllowed evaluates globbing patterns on the namespace name
// BEFORE issuing any API server calls. If an exclusion pattern matches or if
// an inclusion pattern is defined and not matched, it returns false.
func (r *LiqoCleanupReconciler) isNamespaceNameAllowed(namespaceName string) bool {
	for _, pattern := range r.ExcludedNamespaces {
		if matched, _ := filepath.Match(pattern, namespaceName); matched {
			return false
		}
	}
	if len(r.AllowedNamespaces) > 0 {
		matchedAny := false
		for _, pattern := range r.AllowedNamespaces {
			if matched, _ := filepath.Match(pattern, namespaceName); matched {
				matchedAny = true
				break
			}
		}
		if !matchedAny {
			return false
		}
	}
	return true
}

// isNamespaceLabelsAllowed applies label-based whitelist and blacklist policies.
func (r *LiqoCleanupReconciler) isNamespaceLabelsAllowed(ns *corev1.Namespace) bool {
	for k, v := range r.BlacklistLabels {
		if val, exists := ns.Labels[k]; exists && (v == "" || val == v) {
			return false
		}
	}
	if len(r.WhitelistLabels) > 0 {
		for k, v := range r.WhitelistLabels {
			if val, exists := ns.Labels[k]; !exists || (v != "" && val != v) {
				return false
			}
		}
	}
	return true
}

// checkRemoteNode verifies whether a scheduled node is a Liqo remote endpoint
// when no explicit target-cluster allowlist is configured.
func (r *LiqoCleanupReconciler) checkRemoteNode(ctx context.Context, nodeName string) bool {
	if nodeName == "" {
		return false
	}
	var node corev1.Node
	if err := r.Get(ctx, client.ObjectKey{Name: nodeName}, &node); err == nil {
		return isLiqoRemoteNode(node)
	}
	return false
}

// podTargetsAllowedCluster checks whether a pod, possibly not scheduled yet,
// can only run on an eligible remote cluster, as requested by its node
// selector or by its required node affinity.
func (r *LiqoCleanupReconciler) podTargetsAllowedCluster(ctx context.Context, pod *corev1.Pod) bool {
	return r.nodeSelectorTargetsAllowedCluster(ctx, pod.Spec.NodeSelector) ||
		r.nodeAffinityTargetsAllowedCluster(ctx, pod.Spec.Affinity)
}

// nodeSelectorTargetsAllowedCluster checks whether a node selector only
// matches eligible remote nodes.
func (r *LiqoCleanupReconciler) nodeSelectorTargetsAllowedCluster(ctx context.Context, selector map[string]string) bool {
	if selector[consts.TypeLabel] == consts.TypeNode {
		return true
	}
	if remoteID, ok := selector[consts.RemoteClusterID]; ok {
		return r.clusterIDAllowed(remoteID)
	}
	return r.remoteNodeAllowed(ctx, selector[corev1.LabelHostname])
}

// nodeAffinityTargetsAllowedCluster checks whether the required node affinity
// only matches eligible remote nodes. Its terms are alternatives (OR), so every
// term must lead to a remote node: Liqo itself adds a "remote cluster OR local
// node" affinity to the pods of offloaded namespaces when the policy selects
// clusters, and those pods may well run locally. Preferred affinity is ignored
// because it does not bind the scheduler.
func (r *LiqoCleanupReconciler) nodeAffinityTargetsAllowedCluster(ctx context.Context, affinity *corev1.Affinity) bool {
	if affinity == nil || affinity.NodeAffinity == nil || affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return false
	}
	terms := affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	if len(terms) == 0 {
		return false
	}
	for _, term := range terms {
		if !r.termTargetsAllowedCluster(ctx, term) {
			return false
		}
	}
	return true
}

// termTargetsAllowedCluster checks whether a node selector term only matches
// eligible remote nodes. Its requirements must all hold (AND), so a single
// requirement that only matches eligible remote nodes is enough.
func (r *LiqoCleanupReconciler) termTargetsAllowedCluster(ctx context.Context, term corev1.NodeSelectorTerm) bool {
	isRemoteNode := func(name string) bool { return r.remoteNodeAllowed(ctx, name) }
	for _, req := range term.MatchExpressions {
		if req.Operator != corev1.NodeSelectorOpIn || len(req.Values) == 0 {
			continue
		}
		switch req.Key {
		case consts.TypeLabel:
			if allMatch(req.Values, func(v string) bool { return v == consts.TypeNode }) {
				return true
			}
		case consts.RemoteClusterID:
			if allMatch(req.Values, r.clusterIDAllowed) {
				return true
			}
		case corev1.LabelHostname:
			if allMatch(req.Values, isRemoteNode) {
				return true
			}
		}
	}
	for _, req := range term.MatchFields {
		if req.Key == metav1.ObjectNameField && req.Operator == corev1.NodeSelectorOpIn &&
			len(req.Values) > 0 && allMatch(req.Values, isRemoteNode) {
			return true
		}
	}
	return false
}

// clusterIDAllowed checks a remote cluster ID against --target-cluster-ids;
// any remote cluster is allowed when the list is empty.
func (r *LiqoCleanupReconciler) clusterIDAllowed(clusterID string) bool {
	if len(r.TargetClusters) > 0 {
		return r.clusterAllowed(clusterID)
	}
	return true
}

// remoteNodeAllowed checks whether the named node is an eligible remote node.
func (r *LiqoCleanupReconciler) remoteNodeAllowed(ctx context.Context, nodeName string) bool {
	if nodeName == "" {
		return false
	}
	if len(r.TargetClusters) > 0 {
		return r.clusterAllowed(nodeName)
	}
	return r.checkRemoteNode(ctx, nodeName) || strings.HasPrefix(nodeName, "virtual-node-")
}

// allMatch reports whether every value satisfies match.
func allMatch(values []string, match func(string) bool) bool {
	for _, v := range values {
		if !match(v) {
			return false
		}
	}
	return true
}

// clusterAllowed verifies that a cluster ID is in the configured allowlist.
func (r *LiqoCleanupReconciler) clusterAllowed(clusterID string) bool {
	for _, allowed := range r.TargetClusters {
		if allowed == clusterID {
			return true
		}
	}
	return false
}

// isLiqoRemotePod identifies pods associated with a Liqo remote cluster through
// Liqo metadata or remote scheduling information.
func (r *LiqoCleanupReconciler) isLiqoRemotePod(ctx context.Context, pod *corev1.Pod) bool {
	remoteClusterID := pod.Labels[consts.RemoteClusterID]
	if remoteClusterID == "" {
		remoteClusterID = pod.Annotations[consts.RemoteClusterID]
	}
	if len(r.TargetClusters) == 0 {
		return remoteClusterID != "" || r.checkRemoteNode(ctx, pod.Spec.NodeName) || strings.HasPrefix(pod.Spec.NodeName, "virtual-node-")
	}
	return r.clusterAllowed(remoteClusterID) || r.clusterAllowed(pod.Spec.NodeName) || r.clusterAllowed(pod.Spec.NodeSelector[corev1.LabelHostname]) || r.clusterAllowed(pod.Spec.NodeSelector[consts.RemoteClusterID])
}

// recordEvent emits a Kubernetes event when a recorder is configured.
func (r *LiqoCleanupReconciler) recordEvent(obj runtime.Object, eventType, reason, action, note string, args ...any) {
	if r.Recorder != nil {
		r.Recorder.Eventf(obj, nil, eventType, reason, action, note, args...)
	}
}

// isLiqoRemoteNode identifies Liqo virtual nodes by metadata or name prefix.
func isLiqoRemoteNode(node corev1.Node) bool {
	return node.Labels[consts.RemoteClusterID] != "" || strings.HasPrefix(node.Name, "virtual-node-") || node.Labels[consts.TypeLabel] == consts.TypeNode
}

// LiqoCleanupPredicate filters events to pod lifecycle changes that can alter
// remote workload accounting and cleanup eligibility.
func LiqoCleanupPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return true },
		DeleteFunc: func(e event.DeleteEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldPod, okOld := e.ObjectOld.(*corev1.Pod)
			newPod, okNew := e.ObjectNew.(*corev1.Pod)
			if !okOld || !okNew {
				return false
			}
			return oldPod.Status.Phase != newPod.Status.Phase ||
				oldPod.Spec.NodeName != newPod.Spec.NodeName ||
				oldPod.DeletionTimestamp.IsZero() != newPod.DeletionTimestamp.IsZero()
		},
	}
}

// LiqoCleanupPolicyPredicate lets through only the creation of
// NamespaceOffloading policies. At startup the cache emits a Create event for
// every existing policy, so namespaces without pods are evaluated too: without
// it, a policy left with no pods while the operator was down, or whose
// empty-since countdown was interrupted by a restart, would never be deleted.
// Updates are ignored because the controller itself patches the empty-since
// annotation, and deletions need no cleanup.
func LiqoCleanupPolicyPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return true },
		UpdateFunc:  func(e event.UpdateEvent) bool { return false },
		DeleteFunc:  func(e event.DeleteEvent) bool { return false },
		GenericFunc: func(e event.GenericEvent) bool { return false },
	}
}

// SetupWithManager registers the cleanup reconciler for pod events and for the
// creation of NamespaceOffloading policies, each with its own predicate.
func (r *LiqoCleanupReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &corev1.Pod{}, "metadata.namespace", func(rawObj client.Object) []string {
		pod, ok := rawObj.(*corev1.Pod)
		if !ok {
			return nil
		}
		return []string{pod.Namespace}
	}); err != nil {
		return err
	}

	return ctrl.NewControllerManagedBy(mgr).
		Named("liqo-cleanup").
		For(&corev1.Pod{}, builder.WithPredicates(LiqoCleanupPredicate())).
		Watches(&offloadingv1beta1.NamespaceOffloading{}, &handler.EnqueueRequestForObject{},
			builder.WithPredicates(LiqoCleanupPolicyPredicate())).
		Complete(r)
}
