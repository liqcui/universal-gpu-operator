package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"

	"github.com/liqcui/universal-gpu-operator/pkg/discovery"
	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
)

// profileGVK identifies the AcceleratorNodeProfile CRD.
var profileGVK = schema.GroupVersionResource{
	Group:    "accelerator.ugo.ai",
	Version:  "v1alpha1",
	Resource: "acceleratornodeprofiles",
}

// profileFieldManager is the SSA owner of the profile status.
const profileFieldManager = "universal-gpu-operator/node-agent"

// writeProfile upserts the per-node profile.
//
// Two constraints shape this function:
//
//   - The profile's *spec* is required by the CRD schema (nodeName), so the
//     object must be created before its status subresource can be written. A
//     server-side apply against the status subresource alone fails with 404 on
//     the first cycle after a node is added — which is exactly when it matters.
//   - The agent has no typed scheme for this CRD on purpose (layering rule in
//     0003), so everything here is unstructured.
func (a *Agent) writeProfile(ctx context.Context, snap *discovery.Snapshot, states []VendorState) error {
	dyn, err := a.dynamicClient()
	if err != nil {
		return err
	}
	ri := dyn.Resource(profileGVK)

	body := map[string]interface{}{
		"apiVersion": "accelerator.ugo.ai/v1alpha1",
		"kind":       "AcceleratorNodeProfile",
		"metadata": map[string]interface{}{
			"name": a.cfg.NodeName,
			"labels": map[string]interface{}{
				"app.kubernetes.io/managed-by": "universal-gpu-operator",
			},
		},
		"spec": map[string]interface{}{"nodeName": a.cfg.NodeName},
	}

	live, err := ri.Get(ctx, a.cfg.NodeName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		u := &unstructured.Unstructured{Object: body}
		live, err = ri.Create(ctx, u, metav1.CreateOptions{FieldManager: profileFieldManager})
		if err != nil {
			return fmt.Errorf("create profile: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("get profile: %w", err)
	}

	status := a.profileStatus(snap, states)
	// observedGeneration must describe the object it was observed on: reporting a
	// constant would tell every reader the report is always up to date.
	status["observedGeneration"] = live.GetGeneration()

	statusBody := map[string]interface{}{
		"apiVersion": "accelerator.ugo.ai/v1alpha1",
		"kind":       "AcceleratorNodeProfile",
		"metadata":   map[string]interface{}{"name": a.cfg.NodeName},
		"status":     status,
	}
	raw, err := json.Marshal(statusBody)
	if err != nil {
		return fmt.Errorf("marshal profile status: %w", err)
	}
	if _, err := ri.Namespace("").Patch(ctx, a.cfg.NodeName, types.ApplyPatchType, raw,
		metav1.PatchOptions{FieldManager: profileFieldManager, Force: boolPtr(true)}, "status"); err != nil {
		return fmt.Errorf("apply profile status: %w", err)
	}
	return nil
}

func (a *Agent) profileStatus(snap *discovery.Snapshot, states []VendorState) map[string]interface{} {
	vendorList := make([]interface{}, 0, len(states))
	totalDevices := int64(0)
	for _, st := range states {
		devList := make([]interface{}, 0, len(st.Devices))
		totalDevices += int64(len(st.Devices))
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
		driver := driverMap(st.Driver)
		// An adapter that never got as far as the driver check leaves Driver
		// zero-valued; saying "ready=false, no modules" without the reason would
		// read as "driver installed but broken". The vendor reason is the truth.
		if st.Reason != "" && !st.Driver.Ready && driver["message"] == "" {
			driver["message"] = st.Reason
		}
		vendorList = append(vendorList, map[string]interface{}{
			"id":      string(st.ID),
			"ready":   st.Ready,
			"reason":  st.Reason,
			"driver":  driver,
			"runtime": runtimeMap(st.Runtime),
			"devices": devList,
			// Capabilities are static per adapter, but publishing them per vendor
			// is what lets the scheduler answer "can this node MIG?" without
			// reading adapter code.
			"capabilities": capabilitiesMap(vendorCapabilities(st.ID)),
		})
	}

	warnings := make([]interface{}, 0, len(snap.Warnings))
	for _, w := range snap.Warnings {
		warnings = append(warnings, w)
	}

	// Arrays must be non-nil: the CRD schema types `warnings` as an array, and
	// encoding a nil []string as JSON null makes the whole status apply fail with
	// `status.warnings: Invalid value: "null"`. This silently discarded every
	// profile on cluster-c even though the cards were enumerated.
	return map[string]interface{}{
		"lastUpdated": metav1.Now().UTC().Format(time.RFC3339),
		"vendors":     vendorList,
		"devices":     totalDevices,
		"warnings":    warnings,
	}
}

func vendorCapabilities(id vendors.ID) vendors.Capabilities {
	caps, _ := vendors.CapabilitiesOf(id)
	return caps
}

// dynamicClient lazily builds (and then reuses) the dynamic client.
//
// Rebuilding it per cycle re-reads the service-account token and re-parses the
// cluster CA on every reconcile — measurable at fleet scale, and pointless.
func (a *Agent) dynamicClient() (dynamic.Interface, error) {
	if a.dyn != nil {
		return a.dyn, nil
	}
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, err
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	a.dyn = dyn
	return dyn, nil
}

func driverMap(d vendors.DriverInfo) map[string]interface{} {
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

func runtimeMap(r vendors.RuntimeInfo) map[string]interface{} {
	return map[string]interface{}{
		"name":     r.Name,
		"version":  r.Version,
		"required": r.Required,
		"ready":    r.Ready,
		"message":  r.Message,
	}
}

func capabilitiesMap(c vendors.Capabilities) map[string]interface{} {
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
