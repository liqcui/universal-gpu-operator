package controller

import (
	"context"
	"fmt"
	"sort"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/liqcui/universal-gpu-operator/api/v1alpha1"
)

// FieldManager is the server-side apply owner. Shared by apply and cleanup.
const FieldManager = "universal-gpu-operator"

// Labels owned by this operator.
const (
	ManagedByLabel = "app.kubernetes.io/managed-by"
	ComponentLabel = "app.kubernetes.io/component"
	PartOfLabel    = "app.kubernetes.io/part-of"
	PartOfValue    = "universal-gpu-operator"
)

// AgentServiceAccount is the identity used by the device-plugin DaemonSet.
const AgentServiceAccount = "accelerator-agent"

// LabelerServiceAccount is deliberately not the same as AgentServiceAccount: the
// labeler runs on every node, including nodes with no accelerator, and needs only
// `nodes patch`. Sharing one token would let a device-plugin bug write node
// labels, and vice versa.
const LabelerServiceAccount = "accelerator-labeler"

// HostPath is one hostPath mount.
type HostPath struct {
	Path     string
	ReadOnly bool
	Create   bool
}

// DaemonSetOpts is the union of what the three DaemonSets need.
type DaemonSetOpts struct {
	Name           string
	Namespace      string
	Image          string
	Args           []string
	Env            map[string]string
	NodeSelector   map[string]string
	Tolerations    []corev1.Toleration
	HostPaths      []HostPath
	Component      string
	Ports          []corev1.ContainerPort
	Annotations    map[string]string
	ServiceAccount string
	// Privileged lets the container open host devices (vendor SMI telemetry).
	// It is opt-in per component because allocation never needs it.
	Privileged bool
}

// BuildDaemonSet assembles a DaemonSet with the operator's house security style.
func BuildDaemonSet(opts DaemonSetOpts) *appsv1.DaemonSet {
	labels := map[string]string{
		ManagedByLabel: FieldManager,
		PartOfLabel:    PartOfValue,
		ComponentLabel: opts.Component,
		"app":          opts.Name,
	}
	selector := map[string]string{"app": opts.Name}

	volumes := make([]corev1.Volume, 0, len(opts.HostPaths))
	mounts := make([]corev1.VolumeMount, 0, len(opts.HostPaths))
	for i, hp := range opts.HostPaths {
		name := fmt.Sprintf("host-%d", i)
		hostType := corev1.HostPathDirectory
		if hp.Create {
			hostType = corev1.HostPathDirectoryOrCreate
		}
		volumes = append(volumes, corev1.Volume{
			Name:         name,
			VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: hp.Path, Type: &hostType}},
		})
		mounts = append(mounts, corev1.VolumeMount{Name: name, MountPath: hp.Path, ReadOnly: hp.ReadOnly})
	}

	env := make([]corev1.EnvVar, 0, len(opts.Env)+1)
	env = append(env, corev1.EnvVar{
		Name:      "NODE_NAME",
		ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.nodeName"}},
	})
	keys := make([]string, 0, len(opts.Env))
	for k := range opts.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		env = append(env, corev1.EnvVar{Name: k, Value: opts.Env[k]})
	}

	sa := opts.ServiceAccount
	if sa == "" {
		sa = AgentServiceAccount
	}
	maxUnavailable := intstr.FromInt32(1)

	securityContext := &corev1.SecurityContext{
		AllowPrivilegeEscalation: boolPtr(false),
		ReadOnlyRootFilesystem:   boolPtr(true),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
	if opts.Privileged {
		// Privileged overrides the capability drop; keeping the three together
		// would claim a restriction that is not in effect. readOnlyRootFilesystem
		// stays: ppu-smi only needs to read devices.
		securityContext = &corev1.SecurityContext{
			Privileged:             boolPtr(true),
			ReadOnlyRootFilesystem: boolPtr(true),
		}
	}

	return &appsv1.DaemonSet{
		TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "DaemonSet"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      opts.Name,
			Namespace: opts.Namespace,
			Labels:    labels,
		},
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: selector},
			UpdateStrategy: appsv1.DaemonSetUpdateStrategy{
				Type:          appsv1.RollingUpdateDaemonSetStrategyType,
				RollingUpdate: &appsv1.RollingUpdateDaemonSet{MaxUnavailable: &maxUnavailable},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      merge(labels, selector),
					Annotations: opts.Annotations,
				},
				Spec: corev1.PodSpec{
					ServiceAccountName: sa,
					NodeSelector:       opts.NodeSelector,
					Tolerations:        opts.Tolerations,
					Containers: []corev1.Container{{
						Name:            "agent",
						Image:           opts.Image,
						ImagePullPolicy: corev1.PullIfNotPresent,
						Args:            opts.Args,
						Env:             env,
						Ports:           opts.Ports,
						VolumeMounts:    mounts,
						SecurityContext: securityContext,
					}},
					Volumes: volumes,
				},
			},
		},
	}
}

// JobOpts describes the validation Job.
type JobOpts struct {
	Name                 string
	Namespace            string
	Image                string
	Command              []string
	Args                 []string
	NodeSelector         map[string]string
	Component            string
	ResourceName         string
	Count                int64
	ActiveDeadlineSecond int64
}

// BuildJob builds a Job that requests one accelerator and checks the device nodes.
func BuildJob(opts JobOpts) *batchv1.Job {
	labels := map[string]string{
		ManagedByLabel: FieldManager,
		PartOfLabel:    PartOfValue,
		ComponentLabel: opts.Component,
		"app":          opts.Name,
	}
	backoff := int32(1)
	deadline := opts.ActiveDeadlineSecond
	if deadline == 0 {
		deadline = 300
	}
	limits := corev1.ResourceRequirements{}
	if opts.ResourceName != "" && opts.Count > 0 {
		q := resource.MustParse(fmt.Sprintf("%d", opts.Count))
		limits.Limits = corev1.ResourceList{corev1.ResourceName(opts.ResourceName): q}
	}

	return &batchv1.Job{
		TypeMeta:   metav1.TypeMeta{APIVersion: "batch/v1", Kind: "Job"},
		ObjectMeta: metav1.ObjectMeta{Name: opts.Name, Namespace: opts.Namespace, Labels: labels},
		Spec: batchv1.JobSpec{
			BackoffLimit:          &backoff,
			ActiveDeadlineSeconds: &deadline,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					NodeSelector:  opts.NodeSelector,
					Containers: []corev1.Container{{
						Name:            "validator",
						Image:           opts.Image,
						ImagePullPolicy: corev1.PullIfNotPresent,
						Command:         opts.Command,
						Args:            opts.Args,
						Resources:       limits,
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: boolPtr(false),
							ReadOnlyRootFilesystem:   boolPtr(true),
							Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
						},
					}},
				},
			},
		},
	}
}

// BuildService builds the metrics Service.
func BuildService(name, namespace, component string, port int32, selector map[string]string) *corev1.Service {
	return &corev1.Service{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				ManagedByLabel: FieldManager,
				PartOfLabel:    PartOfValue,
				ComponentLabel: component,
				"app":          name,
			},
		},
		Spec: corev1.ServiceSpec{
			Selector: selector,
			Ports: []corev1.ServicePort{{
				Name:       "metrics",
				Port:       port,
				TargetPort: intstr.FromInt32(port),
			}},
		},
	}
}

// BuildConfigMap builds the NFD worker config.
func BuildConfigMap(name, namespace, component string, data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				ManagedByLabel: FieldManager,
				PartOfLabel:    PartOfValue,
				ComponentLabel: component,
			},
		},
		Data: data,
	}
}

// Apply performs server-side apply for every object.
func Apply(ctx context.Context, c client.Client, objs []client.Object) error {
	for _, obj := range objs {
		u, err := toUnstructured(obj)
		if err != nil {
			return err
		}
		if err := c.Patch(ctx, u, client.Apply, client.FieldOwner(FieldManager), client.ForceOwnership); err != nil {
			return fmt.Errorf("apply %s/%s: %w", u.GetKind(), u.GetName(), err)
		}
	}
	return nil
}

// Cleanup deletes only objects this operator owns.
func Cleanup(ctx context.Context, c client.Client, objs []client.Object) error {
	for _, obj := range objs {
		live, err := toUnstructured(obj)
		if err != nil {
			return err
		}
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), live); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
		if live.GetLabels()[ManagedByLabel] != FieldManager {
			continue
		}
		policy := metav1.DeletePropagationBackground
		if err := c.Delete(ctx, live, &client.DeleteOptions{PropagationPolicy: &policy}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

func toUnstructured(obj client.Object) (*unstructured.Unstructured, error) {
	if u, ok := obj.(*unstructured.Unstructured); ok {
		return u, nil
	}
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return nil, err
	}
	return &unstructured.Unstructured{Object: m}, nil
}

// ObserveDaemonSet converts live state into a component status.
func ObserveDaemonSet(ctx context.Context, c client.Client, name, namespace string) (v1alpha1.ComponentStatus, error) {
	ds := &appsv1.DaemonSet{}
	if err := c.Get(ctx, client.ObjectKey{Name: name, Namespace: namespace}, ds); err != nil {
		if apierrors.IsNotFound(err) {
			return status(name, v1alpha1.StateNotReady, "NotFound", "DaemonSet does not exist"), nil
		}
		return v1alpha1.ComponentStatus{}, err
	}

	st := status(name, v1alpha1.StateNotReady, "AwaitingRollout", "")
	st.Ready = ds.Status.NumberReady
	st.Desired = ds.Status.DesiredNumberScheduled

	if ds.Status.ObservedGeneration < ds.Generation {
		return st, nil
	}
	if ds.Status.DesiredNumberScheduled == 0 {
		st.Reason = "NoMatchingNode"
		st.Message = "nodeSelector matches no node; check the label chain"
		return st, nil
	}
	if ds.Status.NumberReady == ds.Status.DesiredNumberScheduled {
		st.State = v1alpha1.StateReady
		st.Reason = "None"
		return st, nil
	}
	st.Reason = "PodsNotReady"
	st.Message = fmt.Sprintf("%d/%d ready", ds.Status.NumberReady, ds.Status.DesiredNumberScheduled)
	return st, nil
}

// ObserveEveryNodeDaemonSet reports a DaemonSet expected on every node (the
// labeler). A NotReady node cannot run any pod; counting its missing pod against
// the component makes one dead CPU node hold the whole policy in NotReady, which
// in turn blocks the accelerator validator and looks like an operator failure.
// Desired/Ready are therefore compared on Ready nodes only, and the ignored
// nodes are named in the message. Every Ready node must still have a ready pod.
func ObserveEveryNodeDaemonSet(ctx context.Context, c client.Client, name, namespace string) (v1alpha1.ComponentStatus, error) {
	ds := &appsv1.DaemonSet{}
	if err := c.Get(ctx, client.ObjectKey{Name: name, Namespace: namespace}, ds); err != nil {
		if apierrors.IsNotFound(err) {
			return status(name, v1alpha1.StateNotReady, "NotFound", "DaemonSet does not exist"), nil
		}
		return v1alpha1.ComponentStatus{}, err
	}

	st := status(name, v1alpha1.StateNotReady, "AwaitingRollout", "")
	st.Ready = ds.Status.NumberReady
	st.Desired = ds.Status.DesiredNumberScheduled
	if ds.Status.ObservedGeneration < ds.Generation {
		return st, nil
	}
	if ds.Status.DesiredNumberScheduled == 0 {
		st.Reason = "NoMatchingNode"
		st.Message = "nodeSelector matches no node; check the label chain"
		return st, nil
	}

	nodes := &corev1.NodeList{}
	if err := c.List(ctx, nodes); err != nil {
		return st, nil
	}
	notReady := make([]string, 0, 1)
	for _, n := range nodes.Items {
		ready := false
		for _, cond := range n.Status.Conditions {
			if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
				ready = true
				break
			}
		}
		if !ready {
			notReady = append(notReady, n.Name)
		}
	}
	desired := ds.Status.DesiredNumberScheduled - int32(len(notReady))
	if desired < 0 {
		desired = 0
	}
	st.Desired = desired
	if st.Ready > desired {
		st.Ready = desired
	}
	sort.Strings(notReady)
	ignored := ""
	if len(notReady) > 0 {
		ignored = fmt.Sprintf(" (%d NotReady node(s) ignored: %s)", len(notReady), joinLimited(notReady))
	}
	if desired == 0 {
		st.Reason = "NoReadyNode"
		st.Message = "no Ready node to run the labeler" + ignored
		return st, nil
	}
	if ds.Status.NumberReady >= desired {
		st.State = v1alpha1.StateReady
		st.Reason = "None"
		st.Message = ignored
		return st, nil
	}
	st.Reason = "PodsNotReady"
	st.Message = fmt.Sprintf("%d/%d ready%s", ds.Status.NumberReady, desired, ignored)
	return st, nil
}

// ObserveJob reports success only after the Job completes.
func ObserveJob(ctx context.Context, c client.Client, name, namespace string) (v1alpha1.ComponentStatus, error) {
	job := &batchv1.Job{}
	if err := c.Get(ctx, client.ObjectKey{Name: name, Namespace: namespace}, job); err != nil {
		if apierrors.IsNotFound(err) {
			return status(name, v1alpha1.StateNotReady, "NotFound", "Job does not exist"), nil
		}
		return v1alpha1.ComponentStatus{}, err
	}
	st := status(name, v1alpha1.StateNotReady, "JobRunning", "")
	if job.Status.Succeeded > 0 {
		st.State = v1alpha1.StateReady
		st.Reason = "ValidationSucceeded"
		return st, nil
	}
	if job.Status.Failed > 1 {
		st.State = v1alpha1.StateError
		st.Reason = "ValidationFailed"
		st.Message = "kubectl -n " + namespace + " logs job/" + name
	}
	return st, nil
}

// ObserveService reports the metrics Service existence.
func ObserveService(ctx context.Context, c client.Client, name, namespace string) (v1alpha1.ComponentStatus, error) {
	svc := &corev1.Service{}
	if err := c.Get(ctx, client.ObjectKey{Name: name, Namespace: namespace}, svc); err != nil {
		if apierrors.IsNotFound(err) {
			return status(name, v1alpha1.StateNotReady, "NotFound", "Service does not exist"), nil
		}
		return v1alpha1.ComponentStatus{}, err
	}
	return status(name, v1alpha1.StateReady, "None", ""), nil
}

func status(name, state, reason, message string) v1alpha1.ComponentStatus {
	return v1alpha1.ComponentStatus{
		Name:      name,
		State:     state,
		Reason:    reason,
		Message:   message,
		UpdatedAt: metav1.Now(),
	}
}

func merge(a, b map[string]string) map[string]string {
	out := make(map[string]string, len(a)+len(b))
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}

func boolPtr(b bool) *bool { return &b }
