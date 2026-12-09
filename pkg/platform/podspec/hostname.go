package podspec

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/x/boundedname"
)

// HostnameFor returns the spec.hostname to set on a pod named podName, or ""
// when the pod name already serves.
//
// A pod may be NAMED with up to 253 bytes, but a hostname is a single DNS
// label of at most 63. Left unset, the kubelet derives the hostname from the
// pod name and silently truncates it to 63, so a long-named pod boots with a
// hostname that is no longer its own name. Pod names here are composed from a
// session name plus per-pod suffixes, and a delegated child's session name
// already embeds its parent's, so a sidecar or sandbox pod crosses that limit
// with quite ordinary names. A workload that derives an identity from its
// hostname (prefixing it, registering it with another system) then builds a
// name that system refuses.
//
// A name that fits returns "", so every pod that already had a usable hostname
// is built exactly as before. A longer one keeps as much of its readable
// prefix as fits, then a hash of the whole name; dots become dashes because a
// pod name is a subdomain and a hostname is not, and the trailing '-' a cut
// can leave is trimmed so the result stays a valid DNS-1123 label.
func HostnameFor(podName string) string {
	if len(podName) <= validation.DNS1123LabelMaxLength {
		return ""
	}
	return boundedname.Shorten(podName, validation.DNS1123LabelMaxLength)
}

// ApplyHostname gives pod the hostname its name calls for and, when that is a
// shortened one, the metadata that ties the hostname back to the pod. It is
// the ONE place a pod builder sets spec.hostname, so the hostname and the keys
// recording it cannot drift apart.
//
// For a pod whose name fits a DNS label it does nothing at all: no hostname,
// no label, no annotation, so such a pod is built exactly as it was before.
// Otherwise it sets spec.hostname to HostnameFor(pod.Name), the
// LabelPodHostname label to that hostname (so the pod can be selected by the
// hostname a log line or an external system shows), and the
// AnnotationPodHostnameSource annotation to the full pod name.
//
// Call it once the pod's name is final, and before copying pod.Labels or
// pod.Annotations anywhere else (a Sandbox's pod template, for one).
func ApplyHostname(pod *corev1.Pod) {
	hostname := HostnameFor(pod.Name)
	if hostname == "" {
		return
	}
	pod.Spec.Hostname = hostname
	if pod.Labels == nil {
		pod.Labels = map[string]string{}
	}
	pod.Labels[spiceboxv1alpha1.LabelPodHostname] = hostname
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[spiceboxv1alpha1.AnnotationPodHostnameSource] = pod.Name
}
