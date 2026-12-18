package controllers

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

// TestLiqoTrapPredicate verifies that only non-DaemonSet trapped pod events
// enqueue remediation work and that delete events are ignored.
func TestLiqoTrapPredicate(t *testing.T) {
	pred := LiqoTrapPredicate()
	isController := true

	// Healthy pods should be ignored.
	healthyPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "healthy-pod"},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}

	// Trapped pods should trigger reconciliation.
	trappedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "trapped-pod"},
		Status:     corev1.PodStatus{Reason: "OffloadingBackOff"},
	}

	// Trapped DaemonSet pods should be filtered out before entering the queue.
	trappedDaemonSetPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "trapped-ds-pod",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "DaemonSet", Name: "node-agent", UID: "ds-uid", Controller: &isController,
			}},
		},
		Status: corev1.PodStatus{Reason: "OffloadingBackOff"},
	}

	// Create events only trigger for non-DaemonSet trapped pods.
	if pred.Create(event.CreateEvent{Object: healthyPod}) {
		t.Errorf("Expected healthy pod creation to be ignored")
	}
	if !pred.Create(event.CreateEvent{Object: trappedPod}) {
		t.Errorf("Expected trapped pod creation to trigger Reconcile")
	}
	if pred.Create(event.CreateEvent{Object: trappedDaemonSetPod}) {
		t.Errorf("Expected trapped DaemonSet pod creation to be ignored")
	}

	// Update events evaluate the new object for the trapped condition and owner.
	if pred.Update(event.UpdateEvent{ObjectOld: healthyPod, ObjectNew: healthyPod}) {
		t.Errorf("Expected healthy pod update to be ignored")
	}
	if !pred.Update(event.UpdateEvent{ObjectOld: healthyPod, ObjectNew: trappedPod}) {
		t.Errorf("Expected trapped pod update to trigger Reconcile")
	}
	if pred.Update(event.UpdateEvent{ObjectOld: healthyPod, ObjectNew: trappedDaemonSetPod}) {
		t.Errorf("Expected trapped DaemonSet pod update to be ignored")
	}

	// Delete events require no remediation.
	if pred.Delete(event.DeleteEvent{Object: trappedPod}) {
		t.Errorf("Expected Delete events to be ignored by Trap predicate")
	}
}

// TestLiqoCleanupPolicyPredicate verifies that only the creation of a
// NamespaceOffloading policy (including the synthetic Create events emitted
// for existing policies at startup) triggers cleanup evaluation.
func TestLiqoCleanupPolicyPredicate(t *testing.T) {
	pred := LiqoCleanupPolicyPredicate()

	if !pred.Create(event.CreateEvent{}) {
		t.Errorf("Expected Create events to be processed")
	}
	// The controller patches empty-since itself: an update must not loop.
	if pred.Update(event.UpdateEvent{}) {
		t.Errorf("Expected Update events to be ignored")
	}
	if pred.Delete(event.DeleteEvent{}) {
		t.Errorf("Expected Delete events to be ignored")
	}
	if pred.Generic(event.GenericEvent{}) {
		t.Errorf("Expected Generic events to be ignored")
	}
}

// TestLiqoCleanupPredicate verifies that cleanup reacts to pod lifecycle
// changes affecting remote workload accounting, but ignores metadata noise.
func TestLiqoCleanupPredicate(t *testing.T) {
	pred := LiqoCleanupPredicate()

	// Create and Delete events always trigger cleanup evaluation.
	if !pred.Create(event.CreateEvent{}) {
		t.Errorf("Expected Cleanup predicate to process Create events")
	}
	if !pred.Delete(event.DeleteEvent{}) {
		t.Errorf("Expected Cleanup predicate to process Delete events")
	}

	oldPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "demo-pod"},
		Spec:       corev1.PodSpec{NodeName: ""},
		Status:     corev1.PodStatus{Phase: corev1.PodPending},
	}

	// Node assignment changes can affect remote workload accounting.
	newPodScheduled := oldPod.DeepCopy()
	newPodScheduled.Spec.NodeName = "cluster-remote"
	if !pred.Update(event.UpdateEvent{ObjectOld: oldPod, ObjectNew: newPodScheduled}) {
		t.Errorf("Expected Update event to trigger on NodeName change")
	}

	// Phase changes can make a workload active or terminal.
	newPodRunning := oldPod.DeepCopy()
	newPodRunning.Status.Phase = corev1.PodRunning
	if !pred.Update(event.UpdateEvent{ObjectOld: oldPod, ObjectNew: newPodRunning}) {
		t.Errorf("Expected Update event to trigger on Phase change")
	}

	// Deletion transitions must keep terminating remote pods in the count.
	newPodTerminating := oldPod.DeepCopy()
	now := metav1.NewTime(time.Now())
	newPodTerminating.DeletionTimestamp = &now
	if !pred.Update(event.UpdateEvent{ObjectOld: oldPod, ObjectNew: newPodTerminating}) {
		t.Errorf("Expected Update event to trigger on DeletionTimestamp change")
	}

	// Metadata-only changes should be ignored.
	newPodLabelled := oldPod.DeepCopy()
	newPodLabelled.Labels = map[string]string{"foo": "bar"}
	if pred.Update(event.UpdateEvent{ObjectOld: oldPod, ObjectNew: newPodLabelled}) {
		t.Errorf("Expected Update event to be ignored if Phase/NodeName/DeletionTimestamp did not change")
	}
}
