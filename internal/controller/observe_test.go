package controller

import (
	"context"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/liqcui/universal-gpu-operator/api/v1alpha1"
)

func observeClient(t *testing.T, objs ...runtime.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()
}

func testDaemonSet(desired, ready int32) *appsv1.DaemonSet {
	return &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: "accelerator-node-labeler", Namespace: "accelerator-system", Generation: 1},
		Status: appsv1.DaemonSetStatus{
			ObservedGeneration:     1,
			DesiredNumberScheduled: desired,
			NumberReady:            ready,
		},
	}
}

func testNode(name string, ready bool) *corev1.Node {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{
			Type: corev1.NodeReady, Status: status,
		}}},
	}
}

// A NotReady node cannot run the labeler. Counting it in Desired kept the whole
// policy in NotReady and blocked the validator; it is a node failure, not a
// labeler failure. The dev cluster's dead worker01 exposed this.
func TestObserveEveryNodeDaemonSetIgnoresNotReadyNodes(t *testing.T) {
	c := observeClient(t,
		testDaemonSet(2, 1),
		testNode("master", true),
		testNode("worker", false),
	)
	st, err := ObserveEveryNodeDaemonSet(context.Background(), c, "accelerator-node-labeler", "accelerator-system")
	if err != nil {
		t.Fatal(err)
	}
	if st.State != v1alpha1.StateReady {
		t.Fatalf("want Ready with one NotReady node ignored, got %+v", st)
	}
	if st.Ready != 1 || st.Desired != 1 {
		t.Errorf("counts = %d/%d, want 1/1 on Ready nodes", st.Ready, st.Desired)
	}
	if !strings.Contains(st.Message, "worker") {
		t.Errorf("message must name the ignored node for diagnosis, got %q", st.Message)
	}
}

func TestObserveEveryNodeDaemonSetStillFailsOnReadyNode(t *testing.T) {
	c := observeClient(t,
		testDaemonSet(2, 1),
		testNode("master", true),
		testNode("worker", true),
	)
	st, err := ObserveEveryNodeDaemonSet(context.Background(), c, "accelerator-node-labeler", "accelerator-system")
	if err != nil {
		t.Fatal(err)
	}
	if st.State != v1alpha1.StateNotReady || st.Reason != "PodsNotReady" {
		t.Fatalf("a missing pod on a Ready node must stay NotReady, got %+v", st)
	}
	if st.Message != "1/2 ready" {
		t.Errorf("message = %q, want 1/2 ready", st.Message)
	}
}
