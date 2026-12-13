package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/liqcui/universal-gpu-operator/pkg/discovery"
	"github.com/liqcui/universal-gpu-operator/pkg/vendor"
)

// profileGVK identifies the AcceleratorNodeProfile CRD.
var profileGVK = schema.GroupVersionResource{
	Group:    "accelerator.example.com",
	Version:  "v1alpha1",
	Resource: "acceleratornodeprofiles",
}

// writeProfile upserts the per-node profile using an unstructured client.
//
// Deliberately unstructured: the node agent should not need the controller's typed
// scheme, and this keeps pkg/agent free of api/ imports (layering rule in 0003).
func writeProfile(ctx context.Context, k8s kubernetes.Interface, nodeName string,
	snap *discovery.Snapshot, states []VendorState, devices []vendor.Device) error {

	dyn, err := dynamicFrom(k8s)
	if err != nil {
		return err
	}

	vendors := make([]interface{}, 0, len(states))
	for _, st := range states {
		devList := make([]interface{}, 0, len(st.Devices))
		for _, d := range st.Devices {
			devList = append(devList, map[string]interface{}{
				"uuid":         d.UUID,
				"bdf":          d.BDF,
				"index":        int64(d.Index),
				"model":        d.Model,
				"memoryMiB":    int64(d.MemoryMiB),
				"numa":         int64(d.NUMA),
				"health":       string(d.Health),
				"reason":       d.Reason,
				"capabilities": capabilitiesMap(d.Capabilities),
			})
		}
		vendors = append(vendors, map[string]interface{}{
			"id":      string(st.ID),
			"ready":   st.Ready,
			"reason":  st.Reason,
			"driver":  driverMap(st.Driver),
			"runtime": runtimeMap(st.Runtime),
			"devices": devList,
		})
	}

	body := map[string]interface{}{
		"apiVersion": "accelerator.example.com/v1alpha1",
		"kind":       "AcceleratorNodeProfile",
		"metadata": map[string]interface{}{
			"name": nodeName,
			"labels": map[string]interface{}{
				"app.kubernetes.io/managed-by": "universal-gpu-operator",
			},
		},
		"spec": map[string]interface{}{"nodeName": nodeName},
		"status": map[string]interface{}{
			"observedGeneration": int64(1),
			"lastUpdated":        metav1.Now().UTC().Format(time.RFC3339),
			"vendors":            vendors,
			"warnings":           snap.Warnings,
		},
	}

	u := &unstructured.Unstructured{Object: body}
	_, err = dyn.Resource(profileGVK).Patch(ctx, nodeName, types.ApplyPatchType, mustJSON(body),
		metav1.PatchOptions{FieldManager: "universal-gpu-operator", Force: boolPtr(true)}, "status")
	if err != nil {
		return fmt.Errorf("apply profile: %w", err)
	}
	_ = devices
	return nil
}

// dynamicFrom reuses the rest config behind the typed client. A fresh config is
// cheaper than plumbing the *rest.Config through every caller.
func dynamicFrom(kubernetes.Interface) (dynamic.Interface, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, err
	}
	return dynamic.NewForConfig(cfg)
}

func driverMap(d vendor.DriverInfo) map[string]interface{} {
	mods := map[string]interface{}{}
	for k, v := range d.Modules {
		mods[k] = v
	}
	missing := make([]interface{}, 0, len(d.MissingModules))
	for _, m := range d.MissingModules {
		missing = append(missing, m)
	}
	return map[string]interface{}{
		"version":        d.Version,
		"modules":        mods,
		"missingModules": missing,
		"ready":          d.Ready,
		"message":        d.Message,
	}
}

func runtimeMap(r vendor.RuntimeInfo) map[string]interface{} {
	return map[string]interface{}{
		"name":     r.Name,
		"version":  r.Version,
		"required": r.Required,
		"ready":    r.Ready,
		"message":  r.Message,
	}
}

func capabilitiesMap(c vendor.Capabilities) map[string]interface{} {
	return map[string]interface{}{
		"needsRuntimeHook": c.NeedsRuntimeHook,
		"cdi":              c.CDI,
		"mig":              c.MIG,
		"slicing":          c.Slicing,
		"metrics":          c.Metrics,
		"topology":         c.Topology,
		"sharedControl":    c.SharedControl,
	}
}

func boolPtr(b bool) *bool { return &b }

func mustJSON(v interface{}) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte("{}")
	}
	return b
}
