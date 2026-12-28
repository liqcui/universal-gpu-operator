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

	accelv1 "github.com/liqcui/universal-gpu-operator/api/v1alpha1"
)

// The NFD worker config is a file an administrator owns. Editing it is acceptable
// only if everything not related to our PCI requirement survives untouched.
func TestMergeNFDWorkerConfigPreservesEverythingElse(t *testing.T) {
	existing := `# managed by the platform team
core:
  sleepInterval: 10s
sources:
  cpu:
    cpuid:
      attributeBlacklist: ["AVX10"]
  pci:
    deviceClassWhitelist: ["0b40"]
    deviceLabelFields: ["class", "vendor"]
`

	out, changed, err := mergeNFDWorkerConfig(existing)
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if !changed {
		t.Fatal("a narrowed whitelist must be changed")
	}
	for _, want := range []string{
		"# managed by the platform team", // comments survive
		"sleepInterval: 10s",             // unrelated keys survive
		"attributeBlacklist",
		"0b40",              // the admin's own classes stay
		"deviceLabelFields", // untouched
		`"03"`,              // ours is added
	} {
		if !strings.Contains(out, want) {
			t.Errorf("merged config lost %q:\n%s", want, out)
		}
	}
	if strings.Count(out, `"03"`) != 1 {
		t.Errorf("class must appear exactly once:\n%s", out)
	}
	if strings.Index(out, "core:") > strings.Index(out, "sources:") {
		t.Errorf("key order must be preserved:\n%s", out)
	}
	// Two-space indent, matching NFD's own manifests: a re-indented file buries the
	// one line that actually changed.
	if !strings.Contains(out, "\n  pci:") || strings.Contains(out, "\n    pci:") {
		t.Errorf("indentation must stay at two spaces:\n%s", out)
	}
}

func TestMergeNFDWorkerConfigIsIdempotent(t *testing.T) {
	once, changed, err := mergeNFDWorkerConfig("sources:\n  pci:\n    deviceClassWhitelist: [\"00\"]\n")
	if err != nil || !changed {
		t.Fatalf("first merge: changed=%v err=%v", changed, err)
	}
	twice, changed, err := mergeNFDWorkerConfig(once)
	if err != nil {
		t.Fatalf("second merge: %v", err)
	}
	if changed {
		t.Errorf("second merge must be a no-op, got:\n%s", twice)
	}
	if twice != once {
		t.Errorf("idempotent merge must return the input unchanged")
	}
}

func TestMergeNFDWorkerConfigBuildsMissingStructure(t *testing.T) {
	for name, in := range map[string]string{
		"empty":            "",
		"unrelated only":   "core:\n  sleepInterval: 60s\n",
		"no pci section":   "sources:\n  cpu: {}\n",
		"whitelist absent": "sources:\n  pci:\n    deviceLabelFields: [class]\n",
	} {
		out, changed, err := mergeNFDWorkerConfig(in)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if !changed || !strings.Contains(out, "03") {
			t.Errorf("%s: want the class added, got changed=%v:\n%s", name, changed, out)
		}
	}
}

func TestMergeNFDWorkerConfigRejectsBrokenYAML(t *testing.T) {
	if _, _, err := mergeNFDWorkerConfig("core: [unclosed\n  - x\n"); err == nil {
		t.Fatal("invalid YAML must be reported, not silently rewritten")
	}
}

func nfdTestReconciler(t *testing.T, objs ...runtime.Object) *PolicyReconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := accelv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return &PolicyReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build(), Scheme: scheme}
}

func nfdWorkerCM(ns, conf string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: nfdWorkerConfigMap},
		Data:       map[string]string{nfdWorkerConfigKey: conf},
	}
}

// nfdWorkerDS mimics the upstream manifest: the worker mounts its config
// directory from a ConfigMap volume. The name is what we are testing, so it is a
// parameter (kustomize appends a hash to it).
func nfdWorkerDS(ns, cmName, key string) *appsv1.DaemonSet {
	vol := corev1.Volume{Name: "nfd-worker-conf", VolumeSource: corev1.VolumeSource{
		ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: cmName}},
	}}
	if key != "" {
		vol.ConfigMap.Items = []corev1.KeyToPath{{Key: key, Path: "nfd-worker.conf"}}
	}
	return &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: nfdWorkerDaemonSet},
		Spec: appsv1.DaemonSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:         "nfd-worker",
				VolumeMounts: []corev1.VolumeMount{{Name: "nfd-worker-conf", MountPath: nfdWorkerConfigDir}},
			}},
			Volumes: []corev1.Volume{vol},
		}}},
	}
}

func nfdWorkerDSNamed(ns, name, cmName, key string) *appsv1.DaemonSet {
	ds := nfdWorkerDS(ns, cmName, key)
	ds.Name = name
	return ds
}

// The GPU Operator's NFD worker is named
// gpu-operator-node-feature-discovery-worker and its ConfigMap has the
// gpu-operator- prefix. The operator must find it from the worker's own volume
// mount instead of assuming upstream names.
func TestSyncNFDWorkerConfigFindsGPUOperatorWorker(t *testing.T) {
	ctx := context.Background()
	const ns = "gpu-operator"
	const cmName = "gpu-operator-node-feature-discovery-worker-conf"
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: cmName},
		Data:       map[string]string{"nfd-worker.conf": "sources:\n  pci:\n    deviceClassWhitelist: [\"0b40\"]\n"},
	}
	ds := nfdWorkerDSNamed(ns, "gpu-operator-node-feature-discovery-worker", cmName, "nfd-worker.conf")
	p := policyWithSync(ns, true)
	r := nfdTestReconciler(t, cm, ds)
	if err := r.syncNFDWorkerConfig(ctx, p); err != nil {
		t.Fatalf("syncNFDWorkerConfig: %v", err)
	}
	got := &corev1.ConfigMap{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: cmName}, got); err != nil {
		t.Fatalf("get merged config: %v", err)
	}
	if conf := got.Data["nfd-worker.conf"]; !strings.Contains(conf, `"03"`) {
		t.Fatalf("class 03 not merged into GPU Operator NFD config:\n%s", conf)
	}
}

func policyWithSync(ns string, on bool) *accelv1.AcceleratorClusterPolicy {
	p := policyWith(nil)
	p.Spec.NodeFeature = accelv1.NodeFeatureSpec{NFDNamespace: ns, SyncWorkerConfig: on}
	return p
}

func TestSyncNFDWorkerConfigWritesOnlyWhenEnabled(t *testing.T) {
	ctx := context.Background()
	const conf = "sources:\n  pci:\n    deviceClassWhitelist: [\"0b40\"]\n"

	// Off: NFD's ConfigMap must not be touched.
	off := nfdWorkerCM("nfd", conf)
	r := nfdTestReconciler(t, off, nfdWorkerDS("nfd", nfdWorkerConfigMap, ""))
	if err := r.syncNFDWorkerConfig(ctx, policyWithSync("nfd", false)); err != nil {
		t.Fatalf("disabled sync returned error: %v", err)
	}
	got := &corev1.ConfigMap{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: "nfd", Name: nfdWorkerConfigMap}, got); err != nil {
		t.Fatal(err)
	}
	if got.Data[nfdWorkerConfigKey] != conf {
		t.Error("syncWorkerConfig=false must leave NFD's config untouched")
	}

	// On: the class is merged in and the rest survives.
	on := nfdWorkerCM("nfd", conf)
	r2 := nfdTestReconciler(t, on, nfdWorkerDS("nfd", nfdWorkerConfigMap, ""))
	if err := r2.syncNFDWorkerConfig(ctx, policyWithSync("nfd", true)); err != nil {
		t.Fatalf("enabled sync: %v", err)
	}
	if err := r2.Get(ctx, client.ObjectKey{Namespace: "nfd", Name: nfdWorkerConfigMap}, got); err != nil {
		t.Fatal(err)
	}
	merged := got.Data[nfdWorkerConfigKey]
	if !strings.Contains(merged, "03") || !strings.Contains(merged, "0b40") {
		t.Errorf("merged config must keep admin classes and add 03:\n%s", merged)
	}
}

func TestSyncNFDWorkerConfigDefaultsNamespace(t *testing.T) {
	// The default namespace is where the upstream manifests install NFD.
	cm := nfdWorkerCM(defaultNFDNamespace, "sources:\n  pci:\n    deviceClassWhitelist: [\"03\"]\n")
	r := nfdTestReconciler(t, cm, nfdWorkerDS(defaultNFDNamespace, nfdWorkerConfigMap, ""))
	p := policyWith(nil)
	p.Spec.NodeFeature.SyncWorkerConfig = true // no namespace given
	if err := r.syncNFDWorkerConfig(context.Background(), p); err != nil {
		t.Fatalf("default namespace must be used: %v", err)
	}
}

func TestSyncNFDWorkerConfigExplainsMissingConfigMap(t *testing.T) {
	r := nfdTestReconciler(t)
	err := r.syncNFDWorkerConfig(context.Background(), policyWithSync("nfd", true))
	if err == nil {
		t.Fatal("a missing NFD worker must be reported")
	}
	for _, want := range []string{"nfd-worker", "nfd", "nfdNamespace"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should mention %q: %v", want, err)
		}
	}
}

// The kustomize install names the ConfigMap nfd-worker-conf-<hash>; the Helm chart
// does not. Both must work, and at no point may the operator guess the name.
func TestSyncNFDWorkerConfigFindsHashedConfigMap(t *testing.T) {
	const hashed = "nfd-worker-conf-c2mbm9t788"
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "nfd", Name: hashed},
		Data: map[string]string{
			"worker.conf": "sources:\n  pci:\n    deviceClassWhitelist: [\"0b40\"]\n",
		},
	}
	// items[0].key renames the data key inside the volume: that key is the one to edit.
	r := nfdTestReconciler(t, cm, nfdWorkerDS("nfd", hashed, "worker.conf"))
	if err := r.syncNFDWorkerConfig(context.Background(), policyWithSync("nfd", true)); err != nil {
		t.Fatalf("sync with a hashed ConfigMap: %v", err)
	}
	got := &corev1.ConfigMap{}
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: "nfd", Name: hashed}, got); err != nil {
		t.Fatal(err)
	}
	merged := got.Data["worker.conf"]
	if !strings.Contains(merged, "03") || !strings.Contains(merged, "0b40") {
		t.Errorf("the key named by the volume items must be merged:\n%s", merged)
	}
	if _, ok := got.Data[nfdWorkerConfigKey]; ok {
		t.Error("must not invent a second key in NFD's ConfigMap")
	}
}
