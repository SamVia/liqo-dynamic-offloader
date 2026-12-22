package controllers

import (
	"context"
	"strings"
	"testing"
	"time"

	offloadingv1beta1 "github.com/liqotech/liqo/apis/offloading/v1beta1"
	"github.com/liqotech/liqo/pkg/consts"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func newTrapTestScheme(t *testing.T) *runtime.Scheme {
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

// Helper function to mock a Namespace with optional labels.
func createNamespace(name string, labels map[string]string) *corev1.Namespace {
	if labels == nil {
		labels = make(map[string]string)
	}
	return &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
	}
}

// Helper function to mock a Pod stuck in OffloadingBackOff.
func createStuckPod(name, namespace string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: corev1.PodSpec{
			NodeSelector: map[string]string{corev1.LabelHostname: "cluster-remote"},
		},
		Status: corev1.PodStatus{Reason: "OffloadingBackOff"},
	}
}

// Helper function to mock a trapped Pod undergoing graceful shutdown.
func createTerminatingPod(name, namespace string) *corev1.Pod {
	now := metav1.Now()
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         namespace,
			DeletionTimestamp: &now,
			Finalizers:        []string{"dummy-finalizer"},
		},
		Spec:   corev1.PodSpec{NodeSelector: map[string]string{corev1.LabelHostname: "cluster-remote"}},
		Status: corev1.PodStatus{Reason: "OffloadingBackOff"},
	}
}

// Helper function to mock an existing NamespaceOffloading CR.
func createTrapOffloadingCR(namespace string) *offloadingv1beta1.NamespaceOffloading {
	return &offloadingv1beta1.NamespaceOffloading{
		ObjectMeta: metav1.ObjectMeta{
			Name:      consts.DefaultNamespaceOffloadingName,
			Namespace: namespace,
			UID:       types.UID("mock-uid-trap"),
		},
	}
}

// TestLiqoTrapReconciler_Reconcile verifies the complete remediation workflow:
// creating a missing policy, allowing an existing policy to be reused,
// respecting safety gates, preserving dry-run behavior, enforcing cooldowns,
// and detecting OffloadingBackOff in nested container status.
func TestLiqoTrapReconciler_Reconcile(t *testing.T) {
	ctx := context.TODO()
	s := newTrapTestScheme(t)

	tests := []struct {
		name                string
		namespace           string
		podName             string
		dryRun              bool
		existingObjects     []client.Object
		expectPolicyCreated bool
		expectPodPatched    bool
	}{
		{
			// The primary recovery path creates the missing policy and applies
			// force-sync to the still-trapped pod.
			name:      "Happy Path: Creates policy and patches stuck pod",
			namespace: "default",
			podName:   "stuck-pod",
			dryRun:    false,
			existingObjects: []client.Object{
				createNamespace("default", nil),
				createStuckPod("stuck-pod", "default"),
			},
			expectPolicyCreated: true,
			expectPodPatched:    true,
		},
		{
			// An existing policy proves reconciliation is idempotent and avoids
			// recreating or unnecessarily waiting for the same resource.
			name:      "Idempotency: Policy already exists, skips delay and patches pod",
			namespace: "default",
			podName:   "stuck-pod",
			dryRun:    false,
			existingObjects: []client.Object{
				createNamespace("default", nil),
				createStuckPod("stuck-pod", "default"),
				createTrapOffloadingCR("default"),
			},
			expectPolicyCreated: true,
			expectPodPatched:    true,
		},
		{
			// Terminating pods are already leaving the cluster and must not be
			// modified or used to start another remediation cycle.
			name:      "Terminating Pod: Early exit prevents hot-loops on dying pods",
			namespace: "default",
			podName:   "dying-pod",
			dryRun:    false,
			existingObjects: []client.Object{
				createNamespace("default", nil),
				createTerminatingPod("dying-pod", "default"),
			},
			expectPolicyCreated: false,
			expectPodPatched:    false,
		},
		{
			// Dry-run must execute the decision path while leaving both the
			// NamespaceOffloading policy and pod annotations unchanged.
			name:      "Dry Run: Evaluates logic but does not modify state",
			namespace: "default",
			podName:   "stuck-pod",
			dryRun:    true,
			existingObjects: []client.Object{
				createNamespace("default", nil),
				createStuckPod("stuck-pod", "default"),
			},
			expectPolicyCreated: false,
			expectPodPatched:    false,
		},
		{
			// Glob-based exclusions protect system namespaces from automatic
			// policy creation and pod mutation.
			name:      "Glob Exclusion: Matches pattern *-system",
			namespace: "kube-system",
			podName:   "system-pod",
			dryRun:    false,
			existingObjects: []client.Object{
				createNamespace("kube-system", nil),
				createStuckPod("system-pod", "kube-system"),
			},
			expectPolicyCreated: false,
			expectPodPatched:    false,
		},
		{
			// Fail-fast test: the namespace does not even exist in the client,
			// proving r.Get is never called for excluded namespaces.
			name:      "Glob Exclusion: Fail-fast bypasses API server Get",
			namespace: "test-system",
			podName:   "system-pod",
			dryRun:    false,
			existingObjects: []client.Object{
				createStuckPod("system-pod", "test-system"),
			},
			expectPolicyCreated: false,
			expectPodPatched:    false,
		},
		{
			// Namespace blacklist labels provide an operator-controlled safety
			// gate for workloads that must not be remediated.
			name:      "Label Exclusion: Namespace has excluded label",
			namespace: "test-ns",
			podName:   "stuck-pod",
			dryRun:    false,
			existingObjects: []client.Object{
				createNamespace("test-ns", map[string]string{"no-trap": "true"}),
				createStuckPod("stuck-pod", "test-ns"),
			},
			expectPolicyCreated: false,
			expectPodPatched:    false,
		},

		{
			// A recent remediation timestamp must defer the request so repeated
			// trapped pods cannot create a remediation hot-loop.
			name:      "Backoff Active: Requeues if remediation was too recent",
			namespace: "default",
			podName:   "stuck-pod",
			dryRun:    false,
			existingObjects: []client.Object{
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{
						Name: "default",
						Annotations: map[string]string{
							lastRemediationAnnotation: time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano),
						},
					},
				},
				createStuckPod("stuck-pod", "default"),
			},
			expectPolicyCreated: false,
			expectPodPatched:    false,
		},

		{
			// Liqo can report the trapped state on an individual container even
			// when the pod-level reason is empty.
			name:      "Container Trapped: Detects OffloadingBackOff deep in ContainerStatuses",
			namespace: "default",
			podName:   "container-stuck-pod",
			dryRun:    false,
			existingObjects: []client.Object{
				createNamespace("default", nil),
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: "container-stuck-pod", Namespace: "default"},
					Spec:       corev1.PodSpec{NodeSelector: map[string]string{"kubernetes.io/hostname": "cluster-remote"}},
					Status: corev1.PodStatus{
						Reason: "",
						ContainerStatuses: []corev1.ContainerStatus{
							{
								State: corev1.ContainerState{
									Waiting: &corev1.ContainerStateWaiting{Reason: "OffloadingBackOff"},
								},
							},
						},
					},
				},
			},
			expectPolicyCreated: true,
			expectPodPatched:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Initialize an isolated in-memory API so resource mutations from one
			// scenario cannot affect any other remediation case.
			fakeClient := fake.NewClientBuilder().WithScheme(s).WithObjects(tt.existingObjects...).Build()

			reconciler := &LiqoTrapReconciler{
				Client:             fakeClient,
				TargetClusters:     []string{"cluster-remote"},
				ExcludedNamespaces: []string{"*-system", "local-path-storage"},
				BlacklistLabels:    map[string]string{"no-trap": "true"},
				BackoffDuration:    10 * time.Millisecond,
				DryRun:             tt.dryRun,
			}

			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: tt.podName, Namespace: tt.namespace}}
			result, err := reconciler.Reconcile(ctx, req)
			if tt.dryRun && result.RequeueAfter > 0 {
				// The policy never exists in dry-run, so a requeue would loop forever.
				t.Errorf("Dry-run must not requeue, got RequeueAfter=%v", result.RequeueAfter)
			}
			if err == nil && result.RequeueAfter > 0 && result.RequeueAfter <= reconciler.BackoffDuration {
				// Wait out the short test backoff so the namespace cooldown
				// recorded on policy creation expires before the follow-up pass.
				time.Sleep(result.RequeueAfter + time.Millisecond)
				_, err = reconciler.Reconcile(ctx, req)
			}
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}

			// Verify whether remediation created or preserved the policy expected
			// for this scenario.
			checkCR := &offloadingv1beta1.NamespaceOffloading{}
			err = fakeClient.Get(ctx, types.NamespacedName{Name: consts.DefaultNamespaceOffloadingName, Namespace: tt.namespace}, checkCR)

			if tt.expectPolicyCreated && apierrors.IsNotFound(err) {
				t.Errorf("Expected NamespaceOffloading to exist")
			} else if !tt.expectPolicyCreated && err == nil {
				if tt.name != "Idempotency: Policy already exists, skips delay and patches pod" {
					t.Errorf("Expected NO NamespaceOffloading creation")
				}
			}

			var pod corev1.Pod
			_ = fakeClient.Get(ctx, types.NamespacedName{Name: tt.podName, Namespace: tt.namespace}, &pod)

			// The force-sync annotation is the observable pod mutation used to
			// request another Liqo synchronization attempt.
			hasPatch := pod.GetAnnotations()[forceSyncAnnotation] != ""
			if tt.expectPodPatched && !hasPatch {
				t.Errorf("Expected Pod to be patched with force-sync annotation")
			} else if !tt.expectPodPatched && hasPatch {
				t.Errorf("Expected Pod NOT to be patched")
			}
		})
	}
}

// TestLiqoTrapController_Metrics verifies that the Prometheus counter for
// NamespaceOffloading creations increments when a missing policy is created.
func TestLiqoTrapController_Metrics(t *testing.T) {
	ctx := context.TODO()
	s := newTrapTestScheme(t)

	initialCount := testutil.ToFloat64(liqoTrapOffloadingsCreatedTotal)

	fakeClient := fake.NewClientBuilder().WithScheme(s).WithObjects(
		createNamespace("metric-ns", nil),
		createStuckPod("stuck-pod", "metric-ns"),
	).Build()

	reconciler := &LiqoTrapReconciler{
		Client:          fakeClient,
		BackoffDuration: 1 * time.Millisecond,
		DryRun:          false,
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "stuck-pod", Namespace: "metric-ns"}}
	if _, err := reconciler.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}

	newCount := testutil.ToFloat64(liqoTrapOffloadingsCreatedTotal)
	if newCount != initialCount+1 {
		t.Errorf("Expected liqo_trap_offloadings_created_total to increase by 1, got %v (from %v)", newCount, initialCount)
	}
}

// TestLiqoTrapReconciler_AllowedNamespaces verifies inclusion filtering using globbing.
func TestLiqoTrapReconciler_AllowedNamespaces(t *testing.T) {
	ctx := context.TODO()
	s := newTrapTestScheme(t)

	tests := []struct {
		name                string
		namespace           string
		allowedPatterns     []string
		expectPolicyCreated bool
	}{
		{
			name:                "Matches allowed pattern tenant-*",
			namespace:           "tenant-app",
			allowedPatterns:     []string{"tenant-*"},
			expectPolicyCreated: true,
		},
		{
			name:                "Fails to match allowed pattern tenant-* (fail-fast)",
			namespace:           "other-app",
			allowedPatterns:     []string{"tenant-*"},
			expectPolicyCreated: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := fake.NewClientBuilder().WithScheme(s).WithObjects(
				createNamespace(tt.namespace, nil),
				createStuckPod("stuck-pod", tt.namespace),
			).Build()

			reconciler := &LiqoTrapReconciler{
				Client:            fakeClient,
				AllowedNamespaces: tt.allowedPatterns,
				BackoffDuration:   time.Millisecond,
			}

			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "stuck-pod", Namespace: tt.namespace}}
			if _, err := reconciler.Reconcile(ctx, req); err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}

			checkCR := &offloadingv1beta1.NamespaceOffloading{}
			err := fakeClient.Get(ctx, types.NamespacedName{Name: consts.DefaultNamespaceOffloadingName, Namespace: tt.namespace}, checkCR)

			if tt.expectPolicyCreated && apierrors.IsNotFound(err) {
				t.Errorf("Expected NamespaceOffloading to be created for %s", tt.namespace)
			} else if !tt.expectPolicyCreated && err == nil {
				t.Errorf("Expected NO NamespaceOffloading for %s", tt.namespace)
			}
		})
	}
}
func TestLiqoTrapReconciler_InitContainerAndDryRun(t *testing.T) {
	ctx := context.TODO()
	s := newTrapTestScheme(t)

	namespace := "default"
	podName := "init-trapped-pod"

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}

	// Create a Pod that is stuck in the InitContainer phase
	trappedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: namespace},
		Status: corev1.PodStatus{
			InitContainerStatuses: []corev1.ContainerStatus{
				{
					State: corev1.ContainerState{
						Waiting: &corev1.ContainerStateWaiting{Reason: "OffloadingBackOff"},
					},
				},
			},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(s).WithObjects(ns, trappedPod).Build()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: podName, Namespace: namespace}}

	// Reconcile with DryRun enabled
	reconciler := &LiqoTrapReconciler{
		Client:          fakeClient,
		BackoffDuration: 2 * time.Second,
		DryRun:          true, // Coverage for DryRun logging
	}

	if _, err := reconciler.Reconcile(ctx, req); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	// Because it was a DryRun, the pod should NOT have the force-sync annotation applied
	var checkPod corev1.Pod
	_ = fakeClient.Get(ctx, types.NamespacedName{Name: podName, Namespace: namespace}, &checkPod)
	if checkPod.GetAnnotations()[forceSyncAnnotation] != "" {
		t.Errorf("Expected force-sync annotation NOT to be set because DryRun is true")
	}
}

// TestLiqoTrapReconciler_ForceSyncLimits verifies that force-sync attempts on
// a pod are spaced out, counted and bounded, and that a policy being deleted
// is waited for instead of being used.
func TestLiqoTrapReconciler_ForceSyncLimits(t *testing.T) {
	ctx := context.TODO()
	s := newTrapTestScheme(t)

	const backoff = time.Second
	stuckPodWith := func(attempts string, lastSync time.Time) *corev1.Pod {
		pod := createStuckPod("stuck-pod", "default")
		pod.Annotations = map[string]string{
			forceSyncAttemptsAnnotation: attempts,
			forceSyncAnnotation:         lastSync.UTC().Format(time.RFC3339Nano),
		}
		return pod
	}
	deletingPolicy := func() *offloadingv1beta1.NamespaceOffloading {
		policy := createTrapOffloadingCR("default")
		now := metav1.Now()
		policy.SetDeletionTimestamp(&now)
		policy.SetFinalizers([]string{"liqo.io/test-finalizer"})
		return policy
	}

	tests := []struct {
		name            string
		pod             *corev1.Pod
		policy          *offloadingv1beta1.NamespaceOffloading
		expectAttempts  string
		expectRequeue   time.Duration
		expectEventPart string
	}{
		{
			// The first patch counts the attempt and schedules the next check.
			name:           "First attempt: patches the pod and counts it",
			pod:            createStuckPod("stuck-pod", "default"),
			policy:         createTrapOffloadingCR("default"),
			expectAttempts: "1",
			expectRequeue:  backoff,
		},
		{
			// After two attempts the next one waits twice the base backoff.
			name:           "Backoff active: waits before the next attempt",
			pod:            stuckPodWith("2", time.Now()),
			policy:         createTrapOffloadingCR("default"),
			expectAttempts: "2",
			expectRequeue:  2 * backoff,
		},
		{
			// Once the backoff has elapsed the pod is patched again.
			name:           "Backoff elapsed: patches again and doubles the wait",
			pod:            stuckPodWith("1", time.Now().Add(-time.Hour)),
			policy:         createTrapOffloadingCR("default"),
			expectAttempts: "2",
			expectRequeue:  2 * backoff,
		},
		{
			// At the limit the pod is left alone and a Warning event explains why.
			name:            "Limit reached: gives up and records a warning event",
			pod:             stuckPodWith("3", time.Now().Add(-time.Hour)),
			policy:          createTrapOffloadingCR("default"),
			expectAttempts:  "3",
			expectRequeue:   0,
			expectEventPart: "Warning ForceSyncLimitReached",
		},
		{
			// A policy being deleted must not be used to sync the pod.
			name:           "Policy being deleted: waits instead of syncing",
			pod:            createStuckPod("stuck-pod", "default"),
			policy:         deletingPolicy(),
			expectAttempts: "",
			expectRequeue:  backoff,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := fake.NewClientBuilder().WithScheme(s).
				WithObjects(createNamespace("default", nil), tt.pod, tt.policy).Build()
			recorder := events.NewFakeRecorder(10)
			reconciler := &LiqoTrapReconciler{
				Client:               fakeClient,
				BackoffDuration:      backoff,
				MaxForceSyncAttempts: 3,
				Recorder:             recorder,
			}

			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "stuck-pod", Namespace: "default"}}
			result, err := reconciler.Reconcile(ctx, req)
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}

			// Requeues measured from "now" can be a few milliseconds shorter.
			if result.RequeueAfter > tt.expectRequeue || result.RequeueAfter < tt.expectRequeue-100*time.Millisecond {
				t.Errorf("RequeueAfter = %v; want about %v", result.RequeueAfter, tt.expectRequeue)
			}

			var pod corev1.Pod
			_ = fakeClient.Get(ctx, req.NamespacedName, &pod)
			if got := pod.GetAnnotations()[forceSyncAttemptsAnnotation]; got != tt.expectAttempts {
				t.Errorf("force-sync attempts = %q; want %q", got, tt.expectAttempts)
			}

			select {
			case event := <-recorder.Events:
				if tt.expectEventPart == "" || !strings.Contains(event, tt.expectEventPart) {
					t.Errorf("Unexpected event %q; want %q", event, tt.expectEventPart)
				}
			default:
				if tt.expectEventPart != "" {
					t.Errorf("Expected event %q, got none", tt.expectEventPart)
				}
			}
		})
	}
}

// TestForceSyncDelay verifies the exponential spacing and its cap.
func TestForceSyncDelay(t *testing.T) {
	tests := []struct {
		attempts int
		want     time.Duration
	}{
		{1, time.Second},
		{2, 2 * time.Second},
		{3, 4 * time.Second},
		{30, maxForceSyncDelay},
	}
	for _, tt := range tests {
		if got := forceSyncDelay(time.Second, tt.attempts); got != tt.want {
			t.Errorf("forceSyncDelay(1s, %d) = %v; want %v", tt.attempts, got, tt.want)
		}
	}
}

// TestLiqoTrapReconciler_RecoveredPod verifies that a reconcile reaching a pod
// that is no longer trapped, as happens after a requeue, changes nothing: no
// policy is created and the pod is not patched.
func TestLiqoTrapReconciler_RecoveredPod(t *testing.T) {
	ctx := context.TODO()
	s := newTrapTestScheme(t)

	recoveredPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "web-1", Namespace: "default"},
		Spec:       corev1.PodSpec{NodeSelector: map[string]string{"kubernetes.io/hostname": "cluster-remote"}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(s).
		WithObjects(createNamespace("default", nil), recoveredPod).Build()
	reconciler := &LiqoTrapReconciler{
		Client:          fakeClient,
		TargetClusters:  []string{"cluster-remote"},
		BackoffDuration: time.Second,
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "web-1", Namespace: "default"}}
	result, err := reconciler.Reconcile(ctx, req)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if result.RequeueAfter != 0 {
		t.Errorf("RequeueAfter = %v; want no requeue for a recovered pod", result.RequeueAfter)
	}

	policy := &offloadingv1beta1.NamespaceOffloading{}
	if err := fakeClient.Get(ctx, types.NamespacedName{Name: consts.DefaultNamespaceOffloadingName, Namespace: "default"}, policy); !apierrors.IsNotFound(err) {
		t.Errorf("A NamespaceOffloading was created for a pod that is not trapped")
	}

	var pod corev1.Pod
	_ = fakeClient.Get(ctx, req.NamespacedName, &pod)
	if pod.GetAnnotations()[forceSyncAnnotation] != "" {
		t.Errorf("A recovered pod was patched with the force-sync annotation")
	}
}

// TestLiqoTrapReconciler_PolicyCreatedConcurrently verifies that losing the
// race to create the policy is not treated as an error.
func TestLiqoTrapReconciler_PolicyCreatedConcurrently(t *testing.T) {
	ctx := context.TODO()
	s := newTrapTestScheme(t)

	fakeClient := fake.NewClientBuilder().WithScheme(s).
		WithObjects(createNamespace("default", nil), createStuckPod("stuck-pod", "default")).
		WithInterceptorFuncs(interceptor.Funcs{
			// Simulate another worker creating the policy first.
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				return apierrors.NewAlreadyExists(schema.GroupResource{Group: "offloading.liqo.io", Resource: "namespaceoffloadings"}, obj.GetName())
			},
		}).Build()
	reconciler := &LiqoTrapReconciler{
		Client:          fakeClient,
		BackoffDuration: time.Second,
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "stuck-pod", Namespace: "default"}}
	result, err := reconciler.Reconcile(ctx, req)
	if err != nil {
		t.Fatalf("AlreadyExists must not be reported as an error, got: %v", err)
	}
	if result.RequeueAfter != reconciler.BackoffDuration {
		t.Errorf("RequeueAfter = %v; want %v to check the pod again", result.RequeueAfter, reconciler.BackoffDuration)
	}
}

// TestLiqoTrapReconciler_PodOwner verifies that trapped pods controlled by a
// DaemonSet are ignored, while pods with any other owner are remediated.
func TestLiqoTrapReconciler_PodOwner(t *testing.T) {
	ctx := context.TODO()
	isController := true

	tests := []struct {
		name       string
		ownerKind  string
		wantPolicy bool
	}{
		{name: "DaemonSet pod is ignored", ownerKind: "DaemonSet", wantPolicy: false},
		{name: "ReplicaSet pod is remediated", ownerKind: "ReplicaSet", wantPolicy: true},
		{name: "Pod without owner is remediated", ownerKind: "", wantPolicy: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := createStuckPod("stuck-pod", "demo")
			if tt.ownerKind != "" {
				pod.OwnerReferences = []metav1.OwnerReference{{
					APIVersion: "apps/v1", Kind: tt.ownerKind, Name: "owner", UID: "owner-uid", Controller: &isController,
				}}
			}
			fakeClient := fake.NewClientBuilder().WithScheme(newTrapTestScheme(t)).
				WithObjects(createNamespace("demo", nil), pod).Build()
			reconciler := &LiqoTrapReconciler{Client: fakeClient, BackoffDuration: time.Second}

			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "stuck-pod", Namespace: "demo"}}
			result, err := reconciler.Reconcile(ctx, req)
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			if !tt.wantPolicy && result.RequeueAfter != 0 {
				t.Errorf("An ignored pod must not be requeued, got RequeueAfter=%v", result.RequeueAfter)
			}

			policy := &offloadingv1beta1.NamespaceOffloading{}
			err = fakeClient.Get(ctx, types.NamespacedName{Name: consts.DefaultNamespaceOffloadingName, Namespace: "demo"}, policy)
			if client.IgnoreNotFound(err) != nil {
				t.Fatalf("Failed to read the policy: %v", err)
			}
			if gotPolicy := err == nil; gotPolicy != tt.wantPolicy {
				t.Errorf("Policy created = %v; want %v", gotPolicy, tt.wantPolicy)
			}
		})
	}
}

// TestLiqoTrapReconciler_ClusterSelectorSpec verifies that created
// NamespaceOffloading policies populate ClusterSelector with TargetClusters
// when configured, or initialize an empty NodeSelectorTerms slice otherwise.
func TestLiqoTrapReconciler_ClusterSelectorSpec(t *testing.T) {
	ctx := context.TODO()
	s := newTrapTestScheme(t)

	t.Run("With TargetClusters sets RemoteClusterID In expression", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().WithScheme(s).
			WithObjects(createNamespace("targeted", nil), createStuckPod("stuck-pod", "targeted")).Build()
		reconciler := &LiqoTrapReconciler{
			Client:          fakeClient,
			TargetClusters:  []string{"cluster-a", "cluster-b"},
			BackoffDuration: time.Millisecond,
		}

		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "stuck-pod", Namespace: "targeted"}}
		if _, err := reconciler.Reconcile(ctx, req); err != nil {
			t.Fatalf("Unexpected error: %v", err)
		}

		policy := &offloadingv1beta1.NamespaceOffloading{}
		if err := fakeClient.Get(ctx, types.NamespacedName{Name: consts.DefaultNamespaceOffloadingName, Namespace: "targeted"}, policy); err != nil {
			t.Fatalf("Expected NamespaceOffloading to exist: %v", err)
		}
		if policy.GetLabels()[autoCreatedLabel] != autoCreatedLabelValue {
			t.Errorf("Expected label %s=%s on the created policy, got labels %v", autoCreatedLabel, autoCreatedLabelValue, policy.GetLabels())
		}
		if policy.GetLabels()[managedByLabel] != managedByLabelValue {
			t.Errorf("Expected label %s=%s on the created policy, got labels %v", managedByLabel, managedByLabelValue, policy.GetLabels())
		}
		if policy.Spec.NamespaceMappingStrategy != offloadingv1beta1.DefaultNameMappingStrategyType {
			t.Errorf("NamespaceMappingStrategy = %q; want %q", policy.Spec.NamespaceMappingStrategy, offloadingv1beta1.DefaultNameMappingStrategyType)
		}
		if policy.Spec.PodOffloadingStrategy != offloadingv1beta1.LocalAndRemotePodOffloadingStrategyType {
			t.Errorf("PodOffloadingStrategy = %q; want %q", policy.Spec.PodOffloadingStrategy, offloadingv1beta1.LocalAndRemotePodOffloadingStrategyType)
		}
		terms := policy.Spec.ClusterSelector.NodeSelectorTerms
		if len(terms) != 1 || len(terms[0].MatchExpressions) != 1 {
			t.Fatalf("Unexpected ClusterSelector terms: %+v", terms)
		}
		expr := terms[0].MatchExpressions[0]
		if expr.Key != consts.RemoteClusterID || expr.Operator != corev1.NodeSelectorOpIn || len(expr.Values) != 2 || expr.Values[0] != "cluster-a" || expr.Values[1] != "cluster-b" {
			t.Errorf("Unexpected ClusterSelector expression: %+v", expr)
		}
	})

	t.Run("Without TargetClusters initializes empty NodeSelectorTerms", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().WithScheme(s).
			WithObjects(createNamespace("untargeted", nil), createStuckPod("stuck-pod", "untargeted")).Build()
		reconciler := &LiqoTrapReconciler{
			Client:          fakeClient,
			BackoffDuration: time.Millisecond,
		}

		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "stuck-pod", Namespace: "untargeted"}}
		if _, err := reconciler.Reconcile(ctx, req); err != nil {
			t.Fatalf("Unexpected error: %v", err)
		}

		policy := &offloadingv1beta1.NamespaceOffloading{}
		if err := fakeClient.Get(ctx, types.NamespacedName{Name: consts.DefaultNamespaceOffloadingName, Namespace: "untargeted"}, policy); err != nil {
			t.Fatalf("Expected NamespaceOffloading to exist: %v", err)
		}
		if len(policy.Spec.ClusterSelector.NodeSelectorTerms) != 0 {
			t.Errorf("Expected empty NodeSelectorTerms, got: %+v", policy.Spec.ClusterSelector.NodeSelectorTerms)
		}
	})

	t.Run("With custom offloading strategies sets configured spec fields", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().WithScheme(s).
			WithObjects(createNamespace("custom-strat", nil), createStuckPod("stuck-pod", "custom-strat")).Build()
		reconciler := &LiqoTrapReconciler{
			Client:                   fakeClient,
			NamespaceMappingStrategy: offloadingv1beta1.EnforceSameNameMappingStrategyType,
			PodOffloadingStrategy:    offloadingv1beta1.RemotePodOffloadingStrategyType,
			BackoffDuration:          time.Millisecond,
		}

		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "stuck-pod", Namespace: "custom-strat"}}
		if _, err := reconciler.Reconcile(ctx, req); err != nil {
			t.Fatalf("Unexpected error: %v", err)
		}

		policy := &offloadingv1beta1.NamespaceOffloading{}
		if err := fakeClient.Get(ctx, types.NamespacedName{Name: consts.DefaultNamespaceOffloadingName, Namespace: "custom-strat"}, policy); err != nil {
			t.Fatalf("Expected NamespaceOffloading to exist: %v", err)
		}
		if policy.Spec.NamespaceMappingStrategy != offloadingv1beta1.EnforceSameNameMappingStrategyType {
			t.Errorf("NamespaceMappingStrategy = %q; want %q", policy.Spec.NamespaceMappingStrategy, offloadingv1beta1.EnforceSameNameMappingStrategyType)
		}
		if policy.Spec.PodOffloadingStrategy != offloadingv1beta1.RemotePodOffloadingStrategyType {
			t.Errorf("PodOffloadingStrategy = %q; want %q", policy.Spec.PodOffloadingStrategy, offloadingv1beta1.RemotePodOffloadingStrategyType)
		}
	})
}

// TestLiqoTrapReconciler_MultiReplicaCooldown verifies that the namespace-level
// last-remediation cooldown is written on NamespaceOffloading creation (so
// sibling pods wait out the initial settle window) and is NOT refreshed by
// force-sync patches (so multiple replicas are not serialized one per backoff).
func TestLiqoTrapReconciler_MultiReplicaCooldown(t *testing.T) {
	ctx := context.TODO()
	s := newTrapTestScheme(t)

	const backoff = 15 * time.Millisecond
	fakeClient := fake.NewClientBuilder().WithScheme(s).WithObjects(
		createNamespace("multi-ns", nil),
		createStuckPod("web-0", "multi-ns"),
		createStuckPod("web-1", "multi-ns"),
	).Build()

	reconciler := &LiqoTrapReconciler{
		Client:          fakeClient,
		BackoffDuration: backoff,
	}

	req0 := ctrl.Request{NamespacedName: types.NamespacedName{Name: "web-0", Namespace: "multi-ns"}}
	req1 := ctrl.Request{NamespacedName: types.NamespacedName{Name: "web-1", Namespace: "multi-ns"}}

	// 1. First pod creates the policy and records the namespace cooldown.
	res, err := reconciler.Reconcile(ctx, req0)
	if err != nil {
		t.Fatalf("First reconcile failed: %v", err)
	}
	if res.RequeueAfter != backoff {
		t.Fatalf("RequeueAfter = %v; want %v", res.RequeueAfter, backoff)
	}

	var ns corev1.Namespace
	if err := fakeClient.Get(ctx, types.NamespacedName{Name: "multi-ns"}, &ns); err != nil {
		t.Fatalf("Failed to fetch namespace: %v", err)
	}
	createdAt := ns.GetAnnotations()[lastRemediationAnnotation]
	if createdAt == "" {
		t.Fatalf("Expected %s annotation on namespace after policy creation", lastRemediationAnnotation)
	}

	// 2. Immediately reconciling the sibling pod must respect the active cooldown
	// and defer without patching.
	res, err = reconciler.Reconcile(ctx, req1)
	if err != nil {
		t.Fatalf("Sibling reconcile during cooldown failed: %v", err)
	}
	if res.RequeueAfter <= 0 {
		t.Fatalf("Expected sibling pod to be deferred during cooldown, got RequeueAfter=%v", res.RequeueAfter)
	}
	var pod1 corev1.Pod
	_ = fakeClient.Get(ctx, req1.NamespacedName, &pod1)
	if pod1.GetAnnotations()[forceSyncAnnotation] != "" {
		t.Fatalf("Sibling pod must not be force-synced before cooldown expires")
	}

	// 3. Once the creation cooldown expires, both pods can be force-synced
	// back-to-back without refreshing the namespace cooldown.
	time.Sleep(backoff + 2*time.Millisecond)

	if _, err := reconciler.Reconcile(ctx, req0); err != nil {
		t.Fatalf("Follow-up reconcile for web-0 failed: %v", err)
	}
	if _, err := reconciler.Reconcile(ctx, req1); err != nil {
		t.Fatalf("Follow-up reconcile for web-1 failed: %v", err)
	}

	var pod0 corev1.Pod
	_ = fakeClient.Get(ctx, req0.NamespacedName, &pod0)
	_ = fakeClient.Get(ctx, req1.NamespacedName, &pod1)
	if pod0.GetAnnotations()[forceSyncAnnotation] == "" {
		t.Errorf("Expected web-0 to be patched with force-sync after cooldown")
	}
	if pod1.GetAnnotations()[forceSyncAnnotation] == "" {
		t.Errorf("Expected web-1 to be patched with force-sync immediately after web-0 (not serialized by namespace cooldown)")
	}

	if err := fakeClient.Get(ctx, types.NamespacedName{Name: "multi-ns"}, &ns); err != nil {
		t.Fatalf("Failed to re-fetch namespace: %v", err)
	}
	if got := ns.GetAnnotations()[lastRemediationAnnotation]; got != createdAt {
		t.Errorf("%s changed from %q to %q on force-sync; expected it to remain at policy creation time", lastRemediationAnnotation, createdAt, got)
	}
}

// TestLiqoTrapReconciler_RequireExplicitLiqoToleration verifies that the opt-in
// flag ignores pods scheduled via wildcard tolerations while continuing to
// remediate pods with an explicit virtual-node.liqo.io/not-allowed toleration.
func TestLiqoTrapReconciler_RequireExplicitLiqoToleration(t *testing.T) {
	ctx := context.TODO()

	tests := []struct {
		name              string
		requireExplicit   bool
		tolerations       []corev1.Toleration
		expectPolicyFound bool
	}{
		{
			name:              "Flag disabled: wildcard toleration is remediated",
			requireExplicit:   false,
			tolerations:       []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			expectPolicyFound: true,
		},
		{
			name:              "Flag enabled: wildcard toleration (empty key) is ignored",
			requireExplicit:   true,
			tolerations:       []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			expectPolicyFound: false,
		},
		{
			name:              "Flag enabled: no tolerations is ignored",
			requireExplicit:   true,
			tolerations:       nil,
			expectPolicyFound: false,
		},
		{
			name:            "Flag enabled: explicit Liqo Equal toleration is remediated",
			requireExplicit: true,
			tolerations: []corev1.Toleration{{
				Key:      consts.VirtualNodeTolerationKey,
				Operator: corev1.TolerationOpEqual,
				Value:    "true",
				Effect:   corev1.TaintEffectNoExecute,
			}},
			expectPolicyFound: true,
		},
		{
			name:            "Flag enabled: explicit Liqo Exists toleration is remediated",
			requireExplicit: true,
			tolerations: []corev1.Toleration{{
				Key:      consts.VirtualNodeTolerationKey,
				Operator: corev1.TolerationOpExists,
			}},
			expectPolicyFound: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := createStuckPod("stuck-pod", "demo")
			pod.Spec.Tolerations = tt.tolerations

			fakeClient := fake.NewClientBuilder().WithScheme(newTrapTestScheme(t)).
				WithObjects(createNamespace("demo", nil), pod).Build()
			reconciler := &LiqoTrapReconciler{
				Client:                        fakeClient,
				BackoffDuration:               time.Second,
				RequireExplicitLiqoToleration: tt.requireExplicit,
			}

			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "stuck-pod", Namespace: "demo"}}
			result, err := reconciler.Reconcile(ctx, req)
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			if !tt.expectPolicyFound && result.RequeueAfter != 0 {
				t.Errorf("An ignored pod must not be requeued, got RequeueAfter=%v", result.RequeueAfter)
			}

			policy := &offloadingv1beta1.NamespaceOffloading{}
			err = fakeClient.Get(ctx, types.NamespacedName{Name: consts.DefaultNamespaceOffloadingName, Namespace: "demo"}, policy)
			if client.IgnoreNotFound(err) != nil {
				t.Fatalf("Failed to read policy: %v", err)
			}
			if gotPolicy := err == nil; gotPolicy != tt.expectPolicyFound {
				t.Errorf("Policy created = %v; want %v", gotPolicy, tt.expectPolicyFound)
			}
		})
	}
}
