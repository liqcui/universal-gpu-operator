package controller

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strings"

	yaml "gopkg.in/yaml.v3"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	"github.com/liqcui/universal-gpu-operator/api/v1alpha1"
)

// NFD integration constants.
//
// The operator publishes a NodeFeatureRule and relies on NFD having the display
// class in its PCI source whitelist. NFD's own default is ["03","0b40","12"], so a
// stock install works; a narrowed install silently produces no pci features and
// therefore no accelerator labels.
const (
	defaultNFDNamespace = "node-feature-discovery"
	nfdWorkerConfigMap  = "nfd-worker-conf"
	nfdWorkerConfigKey  = "nfd-worker.conf"
	nfdWorkerDaemonSet  = "nfd-worker"
	// nfdWorkerConfigDir is where the worker mounts its config directory; the
	// ConfigMap behind it is what this operator needs to edit.
	nfdWorkerConfigDir = "/etc/kubernetes/node-feature-discovery"
	// requiredPCIClass is the display-controller class base our NodeFeatureRule
	// matches on; NFD publishes classes as four hex digits ("0300" and "0302").
	requiredPCIClass = "03"
)

// nfdNamespace resolves where NFD's worker ConfigMap lives.
func nfdNamespace(p *v1alpha1.AcceleratorClusterPolicy) string {
	if p != nil && p.Spec.NodeFeature.NFDNamespace != "" {
		return p.Spec.NodeFeature.NFDNamespace
	}
	return defaultNFDNamespace
}

// syncNFDWorkerConfig merges the required PCI class into NFD's worker config.
//
// This edits another component's ConfigMap, which is why it is off by default
// (spec.nodeFeature.syncWorkerConfig). Two properties make it safe to turn on:
//   - only sources.pci.deviceClassWhitelist is touched; every other key, comment
//     and the file's ordering survive, because the file is edited as a YAML node
//     tree rather than re-serialised from a struct;
//   - it is idempotent: an entry that is already there produces no write, so the
//     NFD worker's config-reload loop is not churned every 30s.
func (r *PolicyReconciler) syncNFDWorkerConfig(ctx context.Context, p *v1alpha1.AcceleratorClusterPolicy) error {
	if p == nil || !p.Spec.NodeFeature.SyncWorkerConfig {
		return nil
	}
	cm, key, err := r.findNFDWorkerConfig(ctx, p)
	if err != nil {
		return err
	}

	existing := ""
	if cm.Data != nil {
		existing = cm.Data[key]
	}
	merged, changed, err := mergeNFDWorkerConfig(existing)
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data[key] = merged
	return r.Update(ctx, cm)
}

// findNFDWorkerConfig locates the ConfigMap the NFD worker actually reads.
//
// The name is not fixed: the kustomize install (configMapGenerator) appends a hash
// (nfd-worker-conf-c2mbm9t788), the Helm chart does not. Reading the worker
// DaemonSet is the only way to tell, and it also handles a reinstall that changed
// the hash. Returns the ConfigMap and the data key holding nfd-worker.conf.
func (r *PolicyReconciler) findNFDWorkerConfig(ctx context.Context, p *v1alpha1.AcceleratorClusterPolicy) (*corev1.ConfigMap, string, error) {
	want := nfdNamespace(p)
	list := &appsv1.DaemonSetList{}
	if err := r.List(ctx, list); err != nil {
		return nil, "", err
	}

	candidates := make([]appsv1.DaemonSet, 0, 1)
	for _, ds := range list.Items {
		if !isNFDWorkerDaemonSet(ds.Name) {
			continue
		}
		if p != nil && p.Spec.NodeFeature.NFDNamespace != "" && ds.Namespace != want {
			continue
		}
		candidates = append(candidates, ds)
	}
	if len(candidates) == 0 {
		return nil, "", fmt.Errorf("no %s DaemonSet found%s: install node-feature-discovery, "+
			"or point spec.nodeFeature.nfdNamespace at its namespace; alternatively turn syncWorkerConfig off",
			nfdWorkerDaemonSet, inNamespace(p))
	}
	sort.Slice(candidates, func(i, j int) bool {
		// Prefer the namespace the policy named, then a stable order.
		iWant := candidates[i].Namespace == want
		jWant := candidates[j].Namespace == want
		if iWant != jWant {
			return iWant
		}
		return candidates[i].Namespace < candidates[j].Namespace
	})
	ds := candidates[0]

	name, key := workerConfigRef(&ds)
	if name == "" {
		return nil, "", fmt.Errorf("%s/%s does not mount a ConfigMap at %s: this build cannot locate NFD's worker config",
			ds.Namespace, ds.Name, nfdWorkerConfigDir)
	}
	cm := &corev1.ConfigMap{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: ds.Namespace, Name: name}, cm); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, "", fmt.Errorf("ConfigMap %s/%s referenced by the NFD worker is missing: %w",
				ds.Namespace, name, err)
		}
		return nil, "", err
	}
	return cm, key, nil
}

// workerConfigRef returns the ConfigMap name and data key the worker mounts.
func workerConfigRef(ds *appsv1.DaemonSet) (name, key string) {
	key = nfdWorkerConfigKey
	mounted := ""
	for _, c := range ds.Spec.Template.Spec.Containers {
		for _, m := range c.VolumeMounts {
			if m.MountPath == nfdWorkerConfigDir {
				mounted = m.Name
			}
		}
	}
	for _, v := range ds.Spec.Template.Spec.Volumes {
		if v.ConfigMap == nil {
			continue
		}
		// Either the volume the worker mounts, or (older manifests) a volume whose
		// ConfigMap is named nfd-worker-conf*.
		if mounted != "" && v.Name != mounted && !strings.HasPrefix(v.ConfigMap.Name, nfdWorkerConfigMap) {
			continue
		}
		if mounted == "" && !strings.HasPrefix(v.ConfigMap.Name, nfdWorkerConfigMap) {
			continue
		}
		if len(v.ConfigMap.Items) > 0 && v.ConfigMap.Items[0].Key != "" {
			key = v.ConfigMap.Items[0].Key
		}
		return v.ConfigMap.Name, key
	}
	return "", key
}

func inNamespace(p *v1alpha1.AcceleratorClusterPolicy) string {
	if p == nil || p.Spec.NodeFeature.NFDNamespace == "" {
		return " (default namespace " + defaultNFDNamespace + ")"
	}
	return " in namespace " + p.Spec.NodeFeature.NFDNamespace
}

// isNFDWorkerDaemonSet matches the upstream "nfd-worker" and the GPU Operator's
// "gpu-operator-node-feature-discovery-worker". The worker name is not unique
// across distributions, so matching the suffix avoids hard-coding one chart.
func isNFDWorkerDaemonSet(name string) bool {
	return name == nfdWorkerDaemonSet ||
		strings.HasSuffix(name, "-nfd-worker") ||
		strings.HasSuffix(name, "-node-feature-discovery-worker")
}

// mergeNFDWorkerConfig ensures sources.pci.deviceClassWhitelist contains "03".
//
// It reports changed=false when the class is already whitelisted, so callers can
// skip the write entirely.
func mergeNFDWorkerConfig(existing string) (string, bool, error) {
	doc := &yaml.Node{}
	if strings.TrimSpace(existing) != "" {
		if err := yaml.Unmarshal([]byte(existing), doc); err != nil {
			return "", false, fmt.Errorf("parse %s: %w", nfdWorkerConfigKey, err)
		}
	}

	root := doc
	if root.Kind == yaml.DocumentNode {
		if len(root.Content) == 0 {
			root.Content = []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}
		}
		root = root.Content[0]
	} else if len(doc.Content) == 0 && doc.Kind == 0 {
		// Empty input: build the smallest config that satisfies the requirement.
		root = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		doc.Kind = yaml.DocumentNode
		doc.Content = []*yaml.Node{root}
	}
	if root.Kind != yaml.MappingNode {
		return "", false, fmt.Errorf("%s: top level is not a mapping", nfdWorkerConfigKey)
	}

	sources := mappingChild(root, "sources", true)
	pci := mappingChild(sources, "pci", true)

	whitelist := mappingChild(pci, "deviceClassWhitelist", false)
	if whitelist != nil && whitelist.Kind == yaml.SequenceNode {
		for _, item := range whitelist.Content {
			if strings.TrimSpace(item.Value) == requiredPCIClass {
				return existing, false, nil
			}
		}
		whitelist.Content = append(whitelist.Content, scalar(requiredPCIClass))
	} else {
		// Either absent or not a sequence we understand: replace it with a sequence
		// that contains the required class. A non-sequence value here would make NFD
		// reject the whole config, so replacing is the only way to keep it valid.
		setMappingChild(pci, "deviceClassWhitelist", &yaml.Node{
			Kind:    yaml.SequenceNode,
			Tag:     "!!seq",
			Content: []*yaml.Node{scalar(requiredPCIClass)},
		})
	}

	// Two-space indent: yaml.v3 defaults to four, which would re-indent the whole
	// file and bury the one-line change in a diff. NFD's own manifests use two.
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(root); err != nil {
		return "", false, fmt.Errorf("marshal %s: %w", nfdWorkerConfigKey, err)
	}
	if err := enc.Close(); err != nil {
		return "", false, fmt.Errorf("marshal %s: %w", nfdWorkerConfigKey, err)
	}
	return buf.String(), true, nil
}

func scalar(v string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: v}
}

// mappingChild returns the value node for key, creating the key when create is set.
func mappingChild(parent *yaml.Node, key string, create bool) *yaml.Node {
	if parent == nil {
		return nil
	}
	for i := 0; i+1 < len(parent.Content); i += 2 {
		if parent.Content[i].Value == key {
			return parent.Content[i+1]
		}
	}
	if !create {
		return nil
	}
	child := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	parent.Content = append(parent.Content, scalar(key), child)
	return child
}

// setMappingChild sets key to val, replacing an existing value in place so the
// file's key order is preserved.
func setMappingChild(parent *yaml.Node, key string, val *yaml.Node) {
	for i := 0; i+1 < len(parent.Content); i += 2 {
		if parent.Content[i].Value == key {
			parent.Content[i+1] = val
			return
		}
	}
	parent.Content = append(parent.Content, scalar(key), val)
}

// legacyWorkerConfigMap is the ConfigMap earlier versions rendered into this
// operator's namespace. It could never be mounted by an NFD worker in another
// namespace, so it was pure noise; it is removed on the first reconcile of this
// version instead of lingering forever (a render list cannot express deletion).
const legacyWorkerConfigMap = "accelerator-nfd-worker-conf"

// removeLegacyWorkerConfig deletes that leftover object if it exists and is ours.
func (r *PolicyReconciler) removeLegacyWorkerConfig(ctx context.Context, namespace string) error {
	cm := &corev1.ConfigMap{}
	key := types.NamespacedName{Namespace: namespace, Name: legacyWorkerConfigMap}
	if err := r.Get(ctx, key, cm); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	// Only delete what we created: an operator may have written its own ConfigMap
	// with that name for unrelated reasons.
	if cm.Labels[FieldManager] == "" && cm.Labels[ComponentLabel] != "nodeFeature" {
		return nil
	}
	if err := r.Delete(ctx, cm); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}
