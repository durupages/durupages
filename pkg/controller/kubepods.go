// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// System label keys and values (ARCHITECTURE 6.1). These always win over the
// tenant's custom PodLabels and cannot be overridden.
const (
	labelAppName    = "app.kubernetes.io/name"
	labelTenantID   = "durupages.io/tenant-id"
	labelGeneration = "durupages.io/controller-generation"
	appNameWorker   = "durupages-worker"

	workerContainerName = "durupages-worker"
	bundlesVolumeName   = "bundles"
	bundlesMountPath    = "/bundles"
)

// systemLabelPrefixes are reserved for the platform; tenant metadata may not use
// them.
var systemLabelPrefixes = []string{"durupages.io/", "app.kubernetes.io/"}

// KubePodsOptions configures the Kubernetes-backed PodManager.
type KubePodsOptions struct {
	// Client is the Kubernetes clientset (use kubernetes/fake in tests).
	Client kubernetes.Interface
	// Namespace is where worker pods are created (required).
	Namespace string
	// Image is the worker container image (shim + workerd) (required).
	Image string
	// ServiceAccountName is the unprivileged worker service account.
	ServiceAccountName string
	// Generation is the controller generation stamped on pods for reconcile.
	Generation string
	// DefaultCPULimit / DefaultMemLimit apply when a PodSpec omits its own.
	DefaultCPULimit string
	DefaultMemLimit string
	// CPURequest / MemRequest are what the scheduler reserves for a pod. Empty
	// means as much as the limit, which is what Kubernetes makes of it. A request
	// above a tenant's own limit is lowered to it.
	CPURequest string
	MemRequest string
	// CommonPodOverrides is cluster-wide worker pod configuration -- node
	// selector, tolerations, affinity, DNS, priority, plus metadata -- applied
	// to every worker pod regardless of tenant (see LoadWorkerPodOverridesFile).
	// The zero value disables the feature. Its metadata fields are validated by
	// NewKubePods, since a bad key here would fail every pod creation instead
	// of one.
	CommonPodOverrides WorkerPodOverrides
}

// kubePods is the Kubernetes PodManager: it creates bare pods (no
// Deployment/ReplicaSet) so the controller can drive per-pod lifecycle.
type kubePods struct {
	opts KubePodsOptions
}

var _ PodManager = (*kubePods)(nil)

// NewKubePods validates opts and returns a Kubernetes PodManager.
func NewKubePods(opts KubePodsOptions) (*kubePods, error) {
	if opts.Client == nil {
		return nil, errors.New("controller: KubePods Client is required")
	}
	if opts.Namespace == "" {
		return nil, errors.New("controller: KubePods Namespace is required")
	}
	if opts.Image == "" {
		return nil, errors.New("controller: KubePods Image is required")
	}
	if err := validateWorkerPodOverrides(opts.CommonPodOverrides); err != nil {
		return nil, err
	}
	for _, q := range []string{opts.CPURequest, opts.MemRequest} {
		if q == "" {
			continue
		}
		if _, err := resource.ParseQuantity(q); err != nil {
			return nil, fmt.Errorf("controller: invalid resource request %q: %w", q, err)
		}
	}
	return &kubePods{opts: opts}, nil
}

// Create builds and creates a single bare worker pod. Tenant labels/annotations
// are validated (system prefixes rejected) then merged so the system labels
// always win.
//
// Annotation/label precedence is tenant first, cluster-wide second: where the
// two name the same key, the operator's value stands. The cluster-wide set is a
// platform policy — scrape targets, mesh injection, chargeback — declared once
// for every worker pod in the cluster, and a policy a tenant can opt out of by
// naming the same key in its own PodAnnotations/PodLabels is not a policy.
// Tenants keep every key the operator has not claimed. The rest of
// CommonPodOverrides (node selector, tolerations, affinity, DNS, priority) has
// no tenant-level equivalent to merge with -- it is cluster-wide only, applied
// as given.
func (k *kubePods) Create(ctx context.Context, spec PodSpec) error {
	if err := validateNoSystemKeys(spec.Labels); err != nil {
		return err
	}
	if err := validateNoSystemKeys(spec.Annotations); err != nil {
		return err
	}
	// A tenant may not weaken its own pod's confinement. The pod/container
	// securityContext (seccomp, dropped caps, read-only rootfs, non-root) is set
	// as struct fields a tenant cannot reach, but the AppArmor/seccomp *beta/
	// alpha annotations* predate those fields and are still honoured on many
	// clusters, so a tenant annotation like
	// container.apparmor.security.beta.kubernetes.io/<container>: unconfined
	// would strip the profile. That stays within the tenant's own pod (no
	// cross-tenant break), but ARCHITECTURE 6.1 says the system security context
	// must not be overridable; this closes the annotation-shaped hole beside the
	// struct fields. Operator CommonPodOverrides are trusted and not filtered.
	if err := validateNoSecurityAnnotations(spec.Annotations); err != nil {
		return err
	}
	ov := k.opts.CommonPodOverrides

	labels := mergeMap(mergeMap(spec.Labels, ov.Labels), map[string]string{
		labelAppName:    appNameWorker,
		labelTenantID:   spec.TenantID,
		labelGeneration: k.opts.Generation,
	})
	annotations := mergeMap(spec.Annotations, ov.Annotations)

	resources, err := k.resourceRequirements(spec)
	if err != nil {
		return err
	}

	falseVal := false
	trueVal := true
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        spec.Name,
			Namespace:   k.opts.Namespace,
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: corev1.PodSpec{
			RestartPolicy:                corev1.RestartPolicyNever,
			AutomountServiceAccountToken: &falseVal,
			ServiceAccountName:           k.opts.ServiceAccountName,
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot:   &trueVal,
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			NodeSelector:              ov.NodeSelector,
			Tolerations:               ov.Tolerations,
			Affinity:                  ov.Affinity,
			TopologySpreadConstraints: ov.TopologySpreadConstraints,
			DNSPolicy:                 ov.DNSPolicy,
			DNSConfig:                 ov.DNSConfig,
			PriorityClassName:         ov.PriorityClassName,
			RuntimeClassName:          ov.RuntimeClassName,
			Volumes: []corev1.Volume{{
				Name:         bundlesVolumeName,
				VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
			}},
			Containers: []corev1.Container{{
				Name:      workerContainerName,
				Image:     k.opts.Image,
				Env:       envVars(spec.Env),
				Resources: resources,
				SecurityContext: &corev1.SecurityContext{
					RunAsNonRoot:             &trueVal,
					AllowPrivilegeEscalation: &falseVal,
					ReadOnlyRootFilesystem:   &trueVal,
					SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
				VolumeMounts: []corev1.VolumeMount{{
					Name:      bundlesVolumeName,
					MountPath: bundlesMountPath,
				}},
			}},
		},
	}

	if spec.TerminationGrace > 0 {
		seconds := int64(spec.TerminationGrace.Seconds())
		pod.Spec.TerminationGracePeriodSeconds = &seconds
	}

	_, err = k.opts.Client.CoreV1().Pods(k.opts.Namespace).Create(ctx, pod, metav1.CreateOptions{})
	return err
}

// Delete removes the named pod. A missing pod is not an error.
func (k *kubePods) Delete(ctx context.Context, name string) error {
	err := k.opts.Client.CoreV1().Pods(k.opts.Namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// List returns worker pods filtered by the app label, mapping the tenant-id
// label into ExistingPod.
func (k *kubePods) List(ctx context.Context) ([]ExistingPod, error) {
	list, err := k.opts.Client.CoreV1().Pods(k.opts.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: labelAppName + "=" + appNameWorker,
	})
	if err != nil {
		return nil, err
	}
	out := make([]ExistingPod, 0, len(list.Items))
	for i := range list.Items {
		p := &list.Items[i]
		out = append(out, ExistingPod{
			Name:     p.Name,
			TenantID: p.Labels[labelTenantID],
			Labels:   p.Labels,
			// Worker pods run with RestartPolicyNever, so PodFailed is terminal:
			// the container exited non-zero and Kubernetes will not retry it.
			Failed:   p.Status.Phase == corev1.PodFailed,
			Deleting: p.DeletionTimestamp != nil,
		})
	}
	return out, nil
}

// resourceRequirements builds container resource limits and requests from the spec, falling
// back to the manager defaults.
func (k *kubePods) resourceRequirements(spec PodSpec) (corev1.ResourceRequirements, error) {
	cpu := spec.CPULimit
	if cpu == "" {
		cpu = k.opts.DefaultCPULimit
	}
	mem := spec.MemLimit
	if mem == "" {
		mem = k.opts.DefaultMemLimit
	}
	limits := corev1.ResourceList{}
	if cpu != "" {
		q, err := resource.ParseQuantity(cpu)
		if err != nil {
			return corev1.ResourceRequirements{}, fmt.Errorf("controller: invalid CPU limit %q: %w", cpu, err)
		}
		limits[corev1.ResourceCPU] = q
	}
	if mem != "" {
		q, err := resource.ParseQuantity(mem)
		if err != nil {
			return corev1.ResourceRequirements{}, fmt.Errorf("controller: invalid memory limit %q: %w", mem, err)
		}
		limits[corev1.ResourceMemory] = q
	}
	requests := corev1.ResourceList{}
	for name, want := range map[corev1.ResourceName]string{
		corev1.ResourceCPU: k.opts.CPURequest, corev1.ResourceMemory: k.opts.MemRequest,
	} {
		if want == "" {
			continue
		}
		q := resource.MustParse(want) // checked by NewKubePods
		if limit, ok := limits[name]; ok && q.Cmp(limit) > 0 {
			q = limit
		}
		requests[name] = q
	}
	var out corev1.ResourceRequirements
	if len(limits) > 0 {
		out.Limits = limits
	}
	if len(requests) > 0 {
		out.Requests = requests
	}
	return out, nil
}

// validateNoSystemKeys rejects tenant metadata that collides with reserved
// system prefixes. Keys are lowercased before comparison, matching how
// apimachinery treats key case and how validateMetadataMap validates, so the
// two agree (Kubernetes would reject a mixed-case prefix anyway, but the check
// should not depend on that).
func validateNoSystemKeys(m map[string]string) error {
	for k := range m {
		lk := strings.ToLower(k)
		for _, prefix := range systemLabelPrefixes {
			if strings.HasPrefix(lk, prefix) {
				return fmt.Errorf("controller: metadata key %q uses reserved system prefix %q", k, prefix)
			}
		}
	}
	return nil
}

// securityAnnotationPrefixes name the container security profile through an
// annotation rather than a securityContext field. A tenant setting any of them
// on its own worker pod could relax the confinement the platform pins, so they
// are rejected on tenant metadata (see Create). Lowercase; matched
// case-insensitively.
var securityAnnotationPrefixes = []string{
	"container.apparmor.security.beta.kubernetes.io/",
	"apparmor.security.beta.kubernetes.io/",
	"seccomp.security.alpha.kubernetes.io/",
	"container.seccomp.security.alpha.kubernetes.io/",
}

// validateNoSecurityAnnotations rejects tenant annotations that would override
// the worker container's security profile (AppArmor/seccomp beta/alpha
// annotations still honoured by many clusters).
func validateNoSecurityAnnotations(m map[string]string) error {
	for k := range m {
		lk := strings.ToLower(k)
		for _, prefix := range securityAnnotationPrefixes {
			if strings.HasPrefix(lk, prefix) {
				return fmt.Errorf("controller: annotation key %q sets a container security profile, "+
					"which the platform pins and a tenant may not override", k)
			}
		}
	}
	return nil
}

// mergeMap copies base then overlays win (win takes precedence). Returns nil
// only when both are empty.
func mergeMap(base, win map[string]string) map[string]string {
	if len(base) == 0 && len(win) == 0 {
		return nil
	}
	out := make(map[string]string, len(base)+len(win))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range win {
		out[k] = v
	}
	return out
}

// envVars converts an env map into a deterministically ordered EnvVar slice.
func envVars(env map[string]string) []corev1.EnvVar {
	if len(env) == 0 {
		return nil
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]corev1.EnvVar, 0, len(keys))
	for _, k := range keys {
		out = append(out, corev1.EnvVar{Name: k, Value: env[k]})
	}
	return out
}
