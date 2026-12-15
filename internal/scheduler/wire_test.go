package scheduler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/liqcui/universal-gpu-operator/pkg/resource"
	// The extender resolves "which names mean a card" and the alias table from the
	// compile-time registry, so the test binary must link the adapters.
	_ "github.com/liqcui/universal-gpu-operator/pkg/vendors/all"
)

// realPrioritizeBody is the shape kube-scheduler actually posts: `nodes` is a
// NodeList object, not an array. The previous local struct declared it as
// []corev1.Node, so every decode failed with 400 and the scheduler — which ignores
// extender errors by design — behaved as if the extender had no opinion.
const realPrioritizeBody = `{
  "Pod": {"metadata":{"name":"trainer","namespace":"default"},
          "spec":{"containers":[{"name":"c","resources":{"limits":{"accelerator.com/gpu":"2"}}}]}},
  "Nodes": {"metadata":{},"items":[
    {"metadata":{"name":"ppu-1","labels":{"accelerator.com/vendor":"theader","accelerator.com/count":"8"}},
     "status":{"allocatable":{"accelerator.com/gpu":"8"}}},
    {"metadata":{"name":"nvidia-1","labels":{"accelerator.com/vendor":"nvidia"}},
     "status":{"allocatable":{"accelerator.com/gpu":"2"}}}
  ]}
}`

func postJSON(t *testing.T, h http.HandlerFunc, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", rec.Code, rec.Body.String())
	}
	return rec
}

func TestPrioritizeAcceptsTheRealWireFormat(t *testing.T) {
	e := New(nil, Options{PreferSameVendor: true})
	rec := postJSON(t, e.handlePrioritize, realPrioritizeBody)

	var out extenderv1.HostPriorityList
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("response is not a HostPriorityList: %v", err)
	}
	if len(out) != 2 {
		t.Fatalf("want 2 scores, got %d: %s", len(out), rec.Body.String())
	}
	// The scheduler unmarshals into HostPriority{Host,Score}; both are int64/string
	// there, so a wrong local type would surface here rather than in a cluster.
	if out[0].Host != "ppu-1" {
		t.Errorf("want ppu-1 first, got %q", out[0].Host)
	}
	if out[0].Score != 4 {
		t.Errorf("want the baseline cap of 4 for an 8-card node, got %d", out[0].Score)
	}
}

func TestFilterMirrorsTheRequestShape(t *testing.T) {
	e := New(nil, Options{})

	// Full-node form: the answer must be a NodeList.
	rec := postJSON(t, e.handleFilter, realPrioritizeBody)
	var res extenderv1.ExtenderFilterResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("response is not an ExtenderFilterResult: %v", err)
	}
	if res.Nodes == nil || len(res.Nodes.Items) != 2 {
		t.Fatalf("want 2 nodes echoed back, got %+v", res)
	}
	if res.NodeNames != nil {
		t.Error("a node-cache-capable answer was sent to a scheduler that sent full nodes")
	}

	// Node-name form: the answer must be names, because a cache-capable scheduler
	// rejects a NodeList.
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   "ppu-1",
		Labels: map[string]string{resource.LabelCount: "4"},
	}}
	withClient := New(fake.NewClientBuilder().WithObjects(node).Build(), Options{})
	body := `{"Pod":{"spec":{"containers":[{"name":"c","resources":{"limits":{"accelerator.com/gpu":"1"}}}]}},
	          "NodeNames":["ppu-1"]}`
	rec = postJSON(t, withClient.handleFilter, body)
	res = extenderv1.ExtenderFilterResult{}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if res.NodeNames == nil || len(*res.NodeNames) != 1 || (*res.NodeNames)[0] != "ppu-1" {
		t.Fatalf("want the node name echoed back, got %+v", res)
	}
	if res.Nodes != nil {
		t.Error("a NodeList was sent to a node-cache-capable scheduler")
	}
}

func TestFilterRejectsInsufficientCapacity(t *testing.T) {
	e := New(nil, Options{})
	body := `{"Pod":{"spec":{"containers":[{"name":"c","resources":{"limits":{"accelerator.com/gpu":"4"}}}]}},
	          "Nodes":{"items":[
	            {"metadata":{"name":"small"},"status":{"allocatable":{"accelerator.com/gpu":"2"}}},
	            {"metadata":{"name":"big"},"status":{"allocatable":{"accelerator.com/gpu":"8"}}}
	          ]}}`
	rec := postJSON(t, e.handleFilter, body)

	var res extenderv1.ExtenderFilterResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if res.Nodes == nil || len(res.Nodes.Items) != 1 || res.Nodes.Items[0].Name != "big" {
		t.Fatalf("want only the big node kept, got %+v", res.Nodes)
	}
	if res.FailedNodes["small"] == "" {
		t.Error("a filtered node must carry a reason, otherwise the pod event says nothing")
	}
}

// A CPU-only pod must not be filtered out by the extender: it is not the
// extender's business.
func TestFilterKeepsPodsThatDoNotRequestAccelerators(t *testing.T) {
	e := New(nil, Options{})
	body := `{"Pod":{"spec":{"containers":[{"name":"c","resources":{"limits":{"cpu":"1"}}}]}},
	          "Nodes":{"items":[{"metadata":{"name":"cpu-only"}}]}}`
	rec := postJSON(t, e.handleFilter, body)

	var res extenderv1.ExtenderFilterResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if res.Nodes == nil || len(res.Nodes.Items) != 1 {
		t.Fatalf("want the CPU node kept, got %+v", res)
	}
}

func TestRequestedAcceleratorSumsContainers(t *testing.T) {
	pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{
		{Name: "a", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
			corev1.ResourceName("nvidia.com/gpu"): apiresource.MustParse("2")}}},
		{Name: "b", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
			corev1.ResourceName("nvidia.com/gpu"): apiresource.MustParse("3")}}},
	}}}
	name, got := requestedAccelerator(pod)
	if name != "nvidia.com/gpu" {
		t.Fatalf("want the native resource name, got %q", name)
	}
	if got != 5 {
		t.Fatalf("want 5 (sum over containers), got %d", got)
	}
}

// A pod that names a vendor or a model must not be scheduled onto a node that does
// not match: for a heterogeneous fleet this is the difference between "the job ran
// slower" and "the job cannot see the device at all".
func TestFilterEnforcesModelAndVendorConstraints(t *testing.T) {
	e := New(nil, Options{})
	body := `{
	  "Pod": {"metadata":{"name":"infer","annotations":{
	     "accelerator.com/vendor":"nvidia",
	     "accelerator.com/model":"A100*"}},
	          "spec":{"containers":[{"name":"c","resources":{"limits":{"nvidia.com/gpu":"1"}}}]}},
	  "Nodes": {"items":[
	    {"metadata":{"name":"nvidia-a100","labels":{"accelerator.com/vendor":"nvidia","accelerator.com/model":"A100-SXM4-80GB"}},
	     "status":{"allocatable":{"nvidia.com/gpu":"8"}}},
	    {"metadata":{"name":"nvidia-h100","labels":{"accelerator.com/vendor":"nvidia","accelerator.com/model":"H100"}},
	     "status":{"allocatable":{"nvidia.com/gpu":"8"}}},
	    {"metadata":{"name":"ppu-1","labels":{"accelerator.com/vendor":"theader","accelerator.com/model":"M890P"}},
	     "status":{"allocatable":{"alibabacloud.com/ppu":"8"}}}
	  ]}}`

	rec := postJSON(t, e.handleFilter, body)
	var res extenderv1.ExtenderFilterResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if res.Nodes == nil || len(res.Nodes.Items) != 1 || res.Nodes.Items[0].Name != "nvidia-a100" {
		t.Fatalf("want only the A100 node kept, got %+v", res.Nodes)
	}
	if res.FailedNodes["nvidia-h100"] == "" || res.FailedNodes["ppu-1"] == "" {
		t.Fatalf("a filtered node must carry a reason, got %+v", res.FailedNodes)
	}
}

// "unknown" is not "compatible": if the node does not report a model and the pod
// demands one, the node must be rejected rather than guessed to be fine.
func TestFilterRejectsNodeWithUnknownModel(t *testing.T) {
	e := New(nil, Options{})
	body := `{"Pod":{"metadata":{"annotations":{"accelerator.com/model":"H100"}},
	          "spec":{"containers":[{"name":"c","resources":{"limits":{"nvidia.com/gpu":"1"}}}]}},
	          "Nodes":{"items":[{"metadata":{"name":"mystery","labels":{"accelerator.com/vendor":"nvidia"}},
	          "status":{"allocatable":{"nvidia.com/gpu":"8"}}}]}}`
	rec := postJSON(t, e.handleFilter, body)

	var res extenderv1.ExtenderFilterResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if res.Nodes == nil || len(res.Nodes.Items) != 0 {
		t.Fatalf("a node without a model label must not satisfy a model constraint, got %+v", res.Nodes)
	}
}

func TestModelMatching(t *testing.T) {
	cases := []struct {
		want     []string
		model    string
		product  string
		expected bool
	}{
		{[]string{"A100"}, "A100", "", true},
		{[]string{"a100"}, "A100", "", true},
		{[]string{"A100*"}, "A100-SXM4-80GB", "", true},
		{[]string{"A100*"}, "H100", "", false},
		{[]string{"H100,A100"}, "A100", "", true},
		{[]string{"MI300X"}, "", "MI300X", true}, // product label is a fallback
		{[]string{"MI300X"}, "", "", false},
		{nil, "A100", "", false},
	}
	for _, tc := range cases {
		if got := matchesAnyModel(tc.want, tc.model, tc.product); got != tc.expected {
			t.Errorf("matchesAnyModel(%v, %q, %q)=%v want %v", tc.want, tc.model, tc.product, got, tc.expected)
		}
	}
}
