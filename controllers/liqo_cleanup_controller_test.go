package controllers

import (
	"context"
	"strings"
	"testing"
	"time"

	offloadingv1beta1 "github.com/liqotech/liqo/apis/offloading/v1beta1"
	"github.com/liqotech/liqo/pkg/consts"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newCleanupTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("failed to add corev1 to scheme: %v", err)
	}
	if err := offloadingv1beta1.AddToScheme(s); err != nil {
		t.Fatalf("failed to add offloadingv1beta1 to scheme: %v", err)
	}
	return s
}

// Helper function to mock a Namespace used by the cleanup reconciler.
func createCleanupNamespace(name string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
}

// Helper function to mock the NamespaceOffloading CR with an optional timestamp.
func createCleanupOffloadingCR(namespace string, emptySince string) *offloadingv1beta1.NamespaceOffloading {
	cr := &offloadingv1beta1.NamespaceOffloading{
		ObjectMeta: metav1.ObjectMeta{
			Name:      consts.DefaultNamespaceOffloadingName,
			Namespace: namespace,
		},
	}
	if emptySince != "" {
		cr.Annotations = map[string]string{emptySinceAnnotation: emptySince}
	}
	return cr
}

// TestLiqoCleanupReconciler_Reconcile verifies the cleanup state machine:
// starting and canceling the durable empty-namespace countdown, deleting an
// expired policy, and retaining policies while remote work is still active.
func TestLiqoCleanupReconciler_Reconcile(t *testing.T) {
	ctx := context.TODO()
	s := newCleanupTestScheme(t)

	tests := []struct {
		name            string
		namespace       string
		existingObjects []client.Object
		expectState     string // "annotated" starts the countdown; "deleted" completes cleanup;
		// "cleared" cancels the countdown; "unchanged" preserves state.
	}{
		{
			name:      "Step 1: Zero active pods triggers empty-since annotation",
			namespace: "default",
			existingObjects: []client.Object{
				createCleanupNamespace("default"),
				createCleanupOffloadingCR("default", ""),
			},
			expectState: "annotated",
		},
		{
			name:      "Step 2: Timeout elapsed, policy is deleted",
			namespace: "default",
			existingObjects: []client.Object{
				createCleanupNamespace("default"),
				createCleanupOffloadingCR("default", time.Now().Add(-2*time.Hour).UTC().Format(time.RFC3339)),
			},
			expectState: "deleted",
		},
		{
			name:      "Abort: Pod created during timeout clears annotation",
			namespace: "demo-ns",
			existingObjects: []client.Object{
				createCleanupNamespace("demo-ns"),
				createCleanupOffloadingCR("demo-ns", time.Now().UTC().Format(time.RFC3339)),
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: "new-pod", Namespace: "demo-ns"},
					Spec:       corev1.PodSpec{NodeName: "cluster-remote"},
					Status:     corev1.PodStatus{Phase: corev1.PodRunning},
				},
			},
			expectState: "cleared",
		},
		{
			name:      "Blocking: Pending pod targeting remote cluster prevents cleanup and clears annotation",
			namespace: "demo-ns",
			existingObjects: []client.Object{
				createCleanupNamespace("demo-ns"),
				createCleanupOffloadingCR("demo-ns", time.Now().UTC().Format(time.RFC3339)),
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: "pending-remote-pod", Namespace: "demo-ns"},
					Spec:       corev1.PodSpec{NodeSelector: map[string]string{corev1.LabelHostname: "cluster-remote"}},
					Status:     corev1.PodStatus{Phase: corev1.PodPending},
				},
			},
			expectState: "cleared",
		},
		{
			name:      "Graceful Shutdown: Terminating pod blocks cleanup",
			namespace: "demo-ns",
			existingObjects: []client.Object{
				createCleanupNamespace("demo-ns"),
				createCleanupOffloadingCR("demo-ns", ""),
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "terminating-pod",
						Namespace:         "demo-ns",
						DeletionTimestamp: &metav1.Time{Time: time.Now()},
						Finalizers:        []string{"dummy"},
					},
					Spec:   corev1.PodSpec{NodeName: "cluster-remote"},
					Status: corev1.PodStatus{Phase: corev1.PodRunning},
				},
			},
			expectState: "unchanged",
		},
		{
			name:      "Local Pods: Running local pod does NOT block cleanup",
			namespace: "demo-ns",
			existingObjects: []client.Object{
				createCleanupNamespace("demo-ns"),
				createCleanupOffloadingCR("demo-ns", ""),
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: "local-pod", Namespace: "demo-ns"},
					Spec:       corev1.PodSpec{NodeName: "cluster-local-worker"},
					Status:     corev1.PodStatus{Phase: corev1.PodRunning},
				},
			},
			expectState: "annotated", // It behaves as if there are zero remote pods
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Initialize an isolated in-memory API so each scenario validates
			// only its own resource state and reconciliation transition.
			fakeClient := fake.NewClientBuilder().
				WithScheme(s).
				WithObjects(tt.existingObjects...).
				Build()

			recorder := events.NewFakeRecorder(100)
			reconciler := &LiqoCleanupReconciler{
				Client:             fakeClient,
				TargetClusters:     []string{"cluster-remote"},
				ExcludedNamespaces: []string{"*-system"},
				Recorder:           recorder,
				CleanupDelay:       10 * time.Minute,
				DryRun:             false,
			}

			req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: tt.namespace}}
			_, err := reconciler.Reconcile(ctx, req)
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}

			checkCR := &offloadingv1beta1.NamespaceOffloading{}
			err = fakeClient.Get(ctx, types.NamespacedName{Name: consts.DefaultNamespaceOffloadingName, Namespace: tt.namespace}, checkCR)

			switch tt.expectState {
			case "deleted":
				// Expired empty namespaces must lose their offloading policy.
				if err == nil {
					t.Errorf("Expected NamespaceOffloading to be deleted")
				}
				select {
				case event := <-recorder.Events:
					if !strings.Contains(event, "Normal SuccessfulCleanup") {
						t.Errorf("Unexpected cleanup event %q; want Normal SuccessfulCleanup", event)
					}
				default:
					t.Errorf("Expected SuccessfulCleanup event, got none")
				}
			case "annotated":
				// The first empty observation starts the durable countdown.
				if err != nil {
					t.Fatalf("Expected NamespaceOffloading to exist, got error: %v", err)
				}
				if checkCR.GetAnnotations()[emptySinceAnnotation] == "" {
					t.Errorf("Expected empty-since annotation to be set")
				}
			case "cleared":
				// New remote work cancels a previously started countdown.
				if err != nil {
					t.Fatalf("Expected NamespaceOffloading to exist")
				}
				if checkCR.GetAnnotations()[emptySinceAnnotation] != "" {
					t.Errorf("Expected empty-since annotation to be cleared")
				}
			case "unchanged":
				// Terminating remote work must prevent cleanup from progressing.
				if err != nil {
					t.Fatalf("Expected NamespaceOffloading to exist")
				}
				if checkCR.GetAnnotations()[emptySinceAnnotation] != "" {
					t.Errorf("Expected annotation NOT to be set")
				}
			}
		})
	}
}
func TestLiqoCleanupReconciler_EdgeCases(t *testing.T) {
	ctx := context.TODO()
	s := newCleanupTestScheme(t)

	namespace := "default"
	ns := createCleanupNamespace(namespace)
	offloadCR := createCleanupOffloadingCR(namespace, "")
	fakeClient := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(ns, offloadCR).
		Build()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: namespace}}

	// Cover Zero Delay Path
	reconcilerZero := &LiqoCleanupReconciler{
		Client:       fakeClient,
		CleanupDelay: 0,
		DryRun:       false,
	}
	if _, err := reconcilerZero.Reconcile(ctx, req); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	checkCR := &offloadingv1beta1.NamespaceOffloading{}
	_ = fakeClient.Get(ctx, types.NamespacedName{Name: consts.DefaultNamespaceOffloadingName, Namespace: namespace}, checkCR)
	if checkCR.GetAnnotations()[emptySinceAnnotation] != "" {
		t.Errorf("Expected annotation NOT to be set because CleanupDelay is 0")
	}

	// Cover Dry Run Path
	reconcilerDryRun := &LiqoCleanupReconciler{
		Client:       fakeClient,
		CleanupDelay: 10 * time.Minute,
		DryRun:       true,
	}
	result, err := reconcilerDryRun.Reconcile(ctx, req)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if result.RequeueAfter > 0 {
		// The annotation is never written in dry-run, so a requeue would loop forever.
		t.Errorf("Dry-run must not requeue, got RequeueAfter=%v", result.RequeueAfter)
	}
	_ = fakeClient.Get(ctx, types.NamespacedName{Name: consts.DefaultNamespaceOffloadingName, Namespace: namespace}, checkCR)
	if checkCR.GetAnnotations()[emptySinceAnnotation] != "" {
		t.Errorf("Expected annotation NOT to be set because DryRun is true")
	}
}

// TestLiqoCleanupReconciler_InvalidEmptySince verifies that an unreadable
// empty-since annotation restarts the countdown instead of deleting the
// policy at once.
func TestLiqoCleanupReconciler_InvalidEmptySince(t *testing.T) {
	ctx := context.TODO()
	s := newCleanupTestScheme(t)

	namespace := "default"
	fakeClient := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(createCleanupNamespace(namespace), createCleanupOffloadingCR(namespace, "2026-11-03 10:01")).
		Build()
	recorder := events.NewFakeRecorder(10)
	reconciler := &LiqoCleanupReconciler{
		Client:       fakeClient,
		CleanupDelay: 10 * time.Minute,
		Recorder:     recorder,
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: namespace}}
	result, err := reconciler.Reconcile(ctx, req)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if result.RequeueAfter != reconciler.CleanupDelay {
		t.Errorf("RequeueAfter = %v; want the full cleanup delay %v", result.RequeueAfter, reconciler.CleanupDelay)
	}

	// The policy must survive, with a readable and recent countdown start.
	checkCR := &offloadingv1beta1.NamespaceOffloading{}
	if err := fakeClient.Get(ctx, types.NamespacedName{Name: consts.DefaultNamespaceOffloadingName, Namespace: namespace}, checkCR); err != nil {
		t.Fatalf("Policy was deleted, want it kept: %v", err)
	}
	restartedAt, err := time.Parse(time.RFC3339, checkCR.GetAnnotations()[emptySinceAnnotation])
	if err != nil || time.Since(restartedAt) > time.Minute {
		t.Errorf("empty-since = %q; want a valid timestamp of about now", checkCR.GetAnnotations()[emptySinceAnnotation])
	}

	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "Warning InvalidEmptySince") {
			t.Errorf("Unexpected event %q", event)
		}
	default:
		t.Error("Expected an InvalidEmptySince warning event, got none")
	}
}

// createAutoCreatedCleanupOffloadingCR mocks a policy created by the Trap controller.
func createAutoCreatedCleanupOffloadingCR(namespace string, emptySince string) *offloadingv1beta1.NamespaceOffloading {
	cr := createCleanupOffloadingCR(namespace, emptySince)
	cr.Labels = map[string]string{autoCreatedLabel: autoCreatedLabelValue}
	return cr
}

// newCleanupTestClient builds a fake client with the pod namespace index used
// by the cleanup reconciler.
func newCleanupTestClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().
		WithScheme(newCleanupTestScheme(t)).
		WithObjects(objs...).
		Build()
}

// TestLiqoCleanupReconciler_AutoCreatedOnly verifies that, with AutoCreatedOnly, only
// the policies created by the Trap controller are cleaned up, while policies
// created by hand are left untouched.
func TestLiqoCleanupReconciler_AutoCreatedOnly(t *testing.T) {
	ctx := context.TODO()
	expired := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)

	tests := []struct {
		name            string
		policy          *offloadingv1beta1.NamespaceOffloading
		autoCreatedOnly bool
		wantDeleted     bool
	}{
		{name: "Auto-created policy is deleted", policy: createAutoCreatedCleanupOffloadingCR("demo", expired), autoCreatedOnly: true, wantDeleted: true},
		{name: "Manual policy is kept", policy: createCleanupOffloadingCR("demo", expired), autoCreatedOnly: true, wantDeleted: false},
		{name: "Manual policy is deleted when AutoCreatedOnly is false", policy: createCleanupOffloadingCR("demo", expired), autoCreatedOnly: false, wantDeleted: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := newCleanupTestClient(t, createCleanupNamespace("demo"), tt.policy)
			reconciler := &LiqoCleanupReconciler{
				Client:          fakeClient,
				CleanupDelay:    10 * time.Minute,
				AutoCreatedOnly: tt.autoCreatedOnly,
			}

			req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "demo"}}
			if _, err := reconciler.Reconcile(ctx, req); err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}

			checkCR := &offloadingv1beta1.NamespaceOffloading{}
			err := fakeClient.Get(ctx, types.NamespacedName{Name: consts.DefaultNamespaceOffloadingName, Namespace: "demo"}, checkCR)
			if tt.wantDeleted && err == nil {
				t.Errorf("Expected the policy to be deleted")
			}
			if !tt.wantDeleted {
				if err != nil {
					t.Fatalf("Expected the policy to be kept, got: %v", err)
				}
				if checkCR.GetAnnotations()[emptySinceAnnotation] != expired {
					t.Errorf("A skipped policy must not be modified, empty-since = %q", checkCR.GetAnnotations()[emptySinceAnnotation])
				}
			}
		})
	}
}

// TestLiqoCleanupReconciler_DaemonSetPods verifies that remote pods controlled
// by a DaemonSet do not keep a policy alive, while any other remote pod does.
func TestLiqoCleanupReconciler_DaemonSetPods(t *testing.T) {
	ctx := context.TODO()
	isController := true
	expired := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)

	remotePod := func(name, ownerKind string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "demo", OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: ownerKind, Name: "owner", UID: "owner-uid", Controller: &isController,
			}}},
			Spec:   corev1.PodSpec{NodeName: "cluster-remote"},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
	}

	tests := []struct {
		name        string
		pods        []client.Object
		wantDeleted bool
	}{
		{name: "Only a DaemonSet pod is left", pods: []client.Object{remotePod("ds", "DaemonSet")}, wantDeleted: true},
		{name: "A Deployment pod is still running", pods: []client.Object{remotePod("ds", "DaemonSet"), remotePod("app", "ReplicaSet")}, wantDeleted: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objs := append([]client.Object{createCleanupNamespace("demo"), createAutoCreatedCleanupOffloadingCR("demo", expired)}, tt.pods...)
			fakeClient := newCleanupTestClient(t, objs...)
			reconciler := &LiqoCleanupReconciler{
				Client:          fakeClient,
				TargetClusters:  []string{"cluster-remote"},
				CleanupDelay:    10 * time.Minute,
				AutoCreatedOnly: true,
			}

			req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "demo"}}
			if _, err := reconciler.Reconcile(ctx, req); err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}

			err := fakeClient.Get(ctx, types.NamespacedName{Name: consts.DefaultNamespaceOffloadingName, Namespace: "demo"}, &offloadingv1beta1.NamespaceOffloading{})
			if client.IgnoreNotFound(err) != nil {
				t.Fatalf("Failed to read the policy: %v", err)
			}
			if gotDeleted := err != nil; gotDeleted != tt.wantDeleted {
				t.Errorf("Policy deleted = %v; want %v", gotDeleted, tt.wantDeleted)
			}
		})
	}
}

// requiredAffinity builds a required node affinity from the given terms.
func requiredAffinity(terms ...corev1.NodeSelectorTerm) *corev1.Affinity {
	return &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: terms},
	}}
}

// inTerm builds a node selector term with a single "key In values" requirement.
func inTerm(key string, values ...string) corev1.NodeSelectorTerm {
	return corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{{
		Key: key, Operator: corev1.NodeSelectorOpIn, Values: values,
	}}}
}

// TestPodTargetsAllowedCluster verifies how a pod that is not scheduled yet is
// recognized as bound to an eligible remote cluster, through its node selector
// or its required node affinity.
func TestPodTargetsAllowedCluster(t *testing.T) {
	ctx := context.TODO()
	localOrVirtual := corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{{
		Key: consts.TypeLabel, Operator: corev1.NodeSelectorOpNotIn, Values: []string{consts.TypeNode},
	}}}
	virtualNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "remote-vk", Labels: map[string]string{consts.TypeLabel: consts.TypeNode}}}
	localNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "local-worker"}}

	tests := []struct {
		name           string
		targetClusters []string
		spec           corev1.PodSpec
		want           bool
	}{
		{name: "No constraints", spec: corev1.PodSpec{}, want: false},
		{name: "nodeSelector virtual node", spec: corev1.PodSpec{NodeSelector: map[string]string{consts.TypeLabel: consts.TypeNode}}, want: true},
		{name: "nodeSelector remote cluster ID", spec: corev1.PodSpec{NodeSelector: map[string]string{consts.RemoteClusterID: "cluster-remote"}}, want: true},
		{name: "nodeSelector cluster not in target list", targetClusters: []string{"cluster-remote"},
			spec: corev1.PodSpec{NodeSelector: map[string]string{consts.RemoteClusterID: "cluster-other"}}, want: false},
		{name: "Affinity virtual node", spec: corev1.PodSpec{Affinity: requiredAffinity(inTerm(consts.TypeLabel, consts.TypeNode))}, want: true},
		{name: "Affinity allowed remote cluster", targetClusters: []string{"cluster-remote"},
			spec: corev1.PodSpec{Affinity: requiredAffinity(inTerm(consts.RemoteClusterID, "cluster-remote"))}, want: true},
		{name: "Affinity cluster not in target list", targetClusters: []string{"cluster-remote"},
			spec: corev1.PodSpec{Affinity: requiredAffinity(inTerm(consts.RemoteClusterID, "cluster-remote", "cluster-other"))}, want: false},
		{name: "Affinity hostname of a virtual node", spec: corev1.PodSpec{Affinity: requiredAffinity(inTerm(corev1.LabelHostname, "remote-vk"))}, want: true},
		{name: "Affinity hostname of a local node", spec: corev1.PodSpec{Affinity: requiredAffinity(inTerm(corev1.LabelHostname, "local-worker"))}, want: false},
		{name: "Affinity added by Liqo: remote cluster OR local node", targetClusters: []string{"cluster-remote"},
			spec: corev1.PodSpec{Affinity: requiredAffinity(inTerm(consts.RemoteClusterID, "cluster-remote"), localOrVirtual)}, want: false},
		{name: "Pod affinity merged with Liqo's: every alternative is remote", targetClusters: []string{"cluster-remote"},
			spec: corev1.PodSpec{Affinity: requiredAffinity(
				corev1.NodeSelectorTerm{MatchExpressions: append(inTerm(consts.TypeLabel, consts.TypeNode).MatchExpressions, inTerm(consts.RemoteClusterID, "cluster-remote").MatchExpressions...)},
				corev1.NodeSelectorTerm{MatchExpressions: append(inTerm(consts.TypeLabel, consts.TypeNode).MatchExpressions, localOrVirtual.MatchExpressions...)},
			)}, want: true},
		{name: "Preferred affinity only is ignored", spec: corev1.PodSpec{Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{{Weight: 1, Preference: inTerm(consts.TypeLabel, consts.TypeNode)}},
		}}}, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &LiqoCleanupReconciler{Client: newCleanupTestClient(t, virtualNode, localNode), TargetClusters: tt.targetClusters}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "demo"}, Spec: tt.spec}
			if got := r.podTargetsAllowedCluster(ctx, pod); got != tt.want {
				t.Errorf("podTargetsAllowedCluster() = %v; want %v", got, tt.want)
			}
		})
	}
}

// TestLiqoCleanupReconciler_PendingRemotePods verifies that an unscheduled pod
// bound to the virtual node keeps the policy alive, whether it asks for it
// through a node selector or through a node affinity.
func TestLiqoCleanupReconciler_PendingRemotePods(t *testing.T) {
	ctx := context.TODO()
	expired := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)

	tests := []struct {
		name string
		spec corev1.PodSpec
	}{
		{name: "nodeSelector liqo.io/type=virtual-node", spec: corev1.PodSpec{NodeSelector: map[string]string{consts.TypeLabel: consts.TypeNode}}},
		{name: "nodeSelector liqo.io/remote-cluster-id", spec: corev1.PodSpec{NodeSelector: map[string]string{consts.RemoteClusterID: "cluster-remote"}}},
		{name: "Node affinity on the virtual node", spec: corev1.PodSpec{Affinity: requiredAffinity(inTerm(consts.TypeLabel, consts.TypeNode))}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pending := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pending", Namespace: "demo"},
				Spec:       tt.spec,
				Status:     corev1.PodStatus{Phase: corev1.PodPending},
			}
			fakeClient := newCleanupTestClient(t, createCleanupNamespace("demo"), createAutoCreatedCleanupOffloadingCR("demo", expired), pending)
			reconciler := &LiqoCleanupReconciler{Client: fakeClient, CleanupDelay: 10 * time.Minute, AutoCreatedOnly: true}

			req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "demo"}}
			if _, err := reconciler.Reconcile(ctx, req); err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			checkCR := &offloadingv1beta1.NamespaceOffloading{}
			if err := fakeClient.Get(ctx, types.NamespacedName{Name: consts.DefaultNamespaceOffloadingName, Namespace: "demo"}, checkCR); err != nil {
				t.Fatalf("The policy was deleted while a pending remote pod still needs it: %v", err)
			}
			if checkCR.GetAnnotations()[emptySinceAnnotation] != "" {
				t.Errorf("Expected the countdown to be canceled")
			}
		})
	}
}

// TestLiqoCleanupReconciler_OtherNamespacePods verifies that only the pods of
// the reconciled namespace are counted: a remote pod in another namespace must
// not keep the policy alive.
func TestLiqoCleanupReconciler_OtherNamespacePods(t *testing.T) {
	ctx := context.TODO()
	expired := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	otherPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "remote", Namespace: "other"},
		Spec:       corev1.PodSpec{NodeName: "cluster-remote"},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	fakeClient := newCleanupTestClient(t, createCleanupNamespace("demo"), createAutoCreatedCleanupOffloadingCR("demo", expired), otherPod)
	reconciler := &LiqoCleanupReconciler{
		Client:          fakeClient,
		TargetClusters:  []string{"cluster-remote"},
		CleanupDelay:    10 * time.Minute,
		AutoCreatedOnly: true,
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "demo"}}
	if _, err := reconciler.Reconcile(ctx, req); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	err := fakeClient.Get(ctx, types.NamespacedName{Name: consts.DefaultNamespaceOffloadingName, Namespace: "demo"}, &offloadingv1beta1.NamespaceOffloading{})
	if err == nil {
		t.Errorf("Expected the policy to be deleted: the only remote pod belongs to another namespace")
	}
}

// TestLiqoCleanupReconciler_PolicyEventWithoutPods covers the restart cases:
// a request coming from a NamespaceOffloading event in a namespace with no
// pods at all, which no pod event would ever trigger.
func TestLiqoCleanupReconciler_PolicyEventWithoutPods(t *testing.T) {
	ctx := context.TODO()
	const delay = 10 * time.Minute
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "demo", Name: consts.DefaultNamespaceOffloadingName}}

	t.Run("No empty-since starts the countdown", func(t *testing.T) {
		fakeClient := newCleanupTestClient(t, createCleanupNamespace("demo"), createAutoCreatedCleanupOffloadingCR("demo", ""))
		reconciler := &LiqoCleanupReconciler{Client: fakeClient, CleanupDelay: delay, AutoCreatedOnly: true}

		result, err := reconciler.Reconcile(ctx, req)
		if err != nil {
			t.Fatalf("Unexpected error: %v", err)
		}
		if result.RequeueAfter != delay {
			t.Errorf("RequeueAfter = %v; want %v", result.RequeueAfter, delay)
		}
		checkCR := &offloadingv1beta1.NamespaceOffloading{}
		if err := fakeClient.Get(ctx, types.NamespacedName{Name: consts.DefaultNamespaceOffloadingName, Namespace: "demo"}, checkCR); err != nil {
			t.Fatalf("Expected the policy to exist: %v", err)
		}
		if checkCR.GetAnnotations()[emptySinceAnnotation] == "" {
			t.Errorf("Expected empty-since annotation to be set")
		}
	})

	t.Run("Countdown expired during downtime deletes the policy", func(t *testing.T) {
		expired := time.Now().Add(-2 * delay).UTC().Format(time.RFC3339)
		fakeClient := newCleanupTestClient(t, createCleanupNamespace("demo"), createAutoCreatedCleanupOffloadingCR("demo", expired))
		reconciler := &LiqoCleanupReconciler{Client: fakeClient, CleanupDelay: delay, AutoCreatedOnly: true}

		if _, err := reconciler.Reconcile(ctx, req); err != nil {
			t.Fatalf("Unexpected error: %v", err)
		}
		checkCR := &offloadingv1beta1.NamespaceOffloading{}
		if err := fakeClient.Get(ctx, types.NamespacedName{Name: consts.DefaultNamespaceOffloadingName, Namespace: "demo"}, checkCR); err == nil {
			t.Errorf("Expected the policy to be deleted")
		}
	})

	t.Run("Countdown still running resumes with the remaining time", func(t *testing.T) {
		started := time.Now().Add(-4 * time.Minute).UTC().Format(time.RFC3339)
		fakeClient := newCleanupTestClient(t, createCleanupNamespace("demo"), createAutoCreatedCleanupOffloadingCR("demo", started))
		reconciler := &LiqoCleanupReconciler{Client: fakeClient, CleanupDelay: delay, AutoCreatedOnly: true}

		result, err := reconciler.Reconcile(ctx, req)
		if err != nil {
			t.Fatalf("Unexpected error: %v", err)
		}
		// About 6 minutes are left: the countdown must not restart from zero.
		if result.RequeueAfter <= 5*time.Minute || result.RequeueAfter > 6*time.Minute {
			t.Errorf("RequeueAfter = %v; want the remaining ~6m", result.RequeueAfter)
		}
	})
}
