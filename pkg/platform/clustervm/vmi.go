// Package clustervm defines the KubeVirt resource and console boundary for
// fresh invocation VMs. It has no authority to create resources by itself.
package clustervm

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"strings"

	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
)

var imageDigest = regexp.MustCompile(`^[^@\s]+@sha256:[a-f0-9]{64}$`)

// Intent is trusted, frozen installation input. Callers must persist ownership
// before creating the VMI; the complete scope determines its stable name.
type Intent struct {
	Namespace string
	Scope     executionlease.Scope
	Image     string
	// Architecture is the reviewed guest image platform, never inferred from a
	// mutable node assignment after the attempt is reserved.
	Architecture string
	CPUs         uint32
	Memory       resource.Quantity
	DiskLimit    resource.Quantity
}

func (i Intent) Validate() error {
	if len(validation.IsDNS1123Label(i.Namespace)) != 0 {
		return fmt.Errorf("cluster VM requires a DNS label namespace")
	}
	if err := i.Scope.Validate(); err != nil {
		return err
	}
	if !imageDigest.MatchString(i.Image) || strings.Contains(i.Image, "://") {
		return fmt.Errorf("cluster VM requires an immutable OCI image digest")
	}
	if _, err := name.NewDigest(i.Image, name.StrictValidation); err != nil {
		return fmt.Errorf("invalid cluster VM OCI image digest: %w", err)
	}
	if i.Architecture != "arm64" && i.Architecture != "amd64" {
		return fmt.Errorf("cluster VM requires a reviewed arm64 or amd64 architecture")
	}
	if i.CPUs < 1 || i.CPUs > 64 || i.Memory.Sign() <= 0 || i.Memory.Cmp(resource.MustParse("256Gi")) > 0 || i.DiskLimit.Sign() <= 0 || i.DiskLimit.Cmp(resource.MustParse("1Ti")) > 0 {
		return fmt.Errorf("cluster VM requires positive bounded CPU, memory and disk")
	}
	return nil
}

// AttemptName is derived only from the complete frozen execution scope. A
// changed owner or policy cannot accidentally adopt another attempt's VMI.
func AttemptName(scope executionlease.Scope) (string, error) {
	if err := scope.Validate(); err != nil {
		return "", err
	}
	data, err := json.Marshal(scope)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return fmt.Sprintf("vm-%x", sum[:25]), nil
}

// BuildVMI returns an ephemeral VMI with no guest network, no cloud-init,
// service-account volume, PVC, host disk, shared filesystem, or warm state.
// The host-side virt-launcher still needs cluster egress controls and its own
// credentials; no claim about host-side isolation follows from this shape.
func BuildVMI(i Intent) (*unstructured.Unstructured, error) {
	if err := i.Validate(); err != nil {
		return nil, err
	}
	vmName, err := AttemptName(i.Scope)
	if err != nil {
		return nil, err
	}
	scopeBytes, err := json.Marshal(i.Scope)
	if err != nil {
		return nil, err
	}
	machineType := "q35"
	if i.Architecture == "arm64" {
		machineType = "virt"
	}
	vmi := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kubevirt.io/v1",
		"kind":       "VirtualMachineInstance",
		"metadata": map[string]any{
			"namespace": i.Namespace,
			"name":      vmName,
			"labels": map[string]any{
				"app.kubernetes.io/managed-by":                  "openagentprimitives",
				"agentprimitives.authzed.com/execution-attempt": "true",
			},
		},
		"spec": map[string]any{
			"terminationGracePeriodSeconds": int64(0),
			"architecture":                  i.Architecture,
			"evictionStrategy":              "None",
			"domain": map[string]any{
				"cpu":      map[string]any{"cores": int64(i.CPUs), "model": "host-passthrough"},
				"features": map[string]any{"acpi": map[string]any{"enabled": true}},
				"firmware": map[string]any{
					"uuid":       uuid.NewSHA1(uuid.NameSpaceOID, append([]byte("oap-invocation-vm:"), scopeBytes...)).String(),
					"bootloader": map[string]any{"efi": map[string]any{"secureBoot": false}},
				},
				"machine": map[string]any{"type": machineType},
				"memory":  map[string]any{"guest": i.Memory.String()},
				"resources": map[string]any{
					"requests": map[string]any{"memory": i.Memory.String(), "ephemeral-storage": i.DiskLimit.String()},
					"limits":   map[string]any{"memory": i.Memory.String(), "ephemeral-storage": i.DiskLimit.String()},
				},
				"devices": map[string]any{
					"autoattachPodInterface":   false,
					"autoattachGraphicsDevice": false,
					"autoattachSerialConsole":  true,
					"autoattachVSOCK":          false,
					"disks": []any{map[string]any{
						"name": "root",
						"disk": map[string]any{"bus": "virtio"},
					}},
				},
			},
			"volumes": []any{map[string]any{
				"name": "root", "containerDisk": map[string]any{"image": i.Image, "imagePullPolicy": "IfNotPresent"},
			}},
		},
	}}
	return vmi, nil
}

// ValidateObservedVMI rejects mutation by defaults, presets, or admission
// webhooks before the guest is trusted. Any newly needed KubeVirt default must
// be reviewed and explicitly admitted here; metadata/status may vary.
func ValidateObservedVMI(i Intent, observed *unstructured.Unstructured) error {
	expected, err := BuildVMI(i)
	if err != nil {
		return err
	}
	if observed == nil || observed.GetAPIVersion() != expected.GetAPIVersion() || observed.GetKind() != expected.GetKind() || observed.GetNamespace() != expected.GetNamespace() || observed.GetName() != expected.GetName() || observed.GetUID() == "" {
		return fmt.Errorf("cluster VM observed identity differs or is unassigned")
	}
	if !reflect.DeepEqual(observed.Object["spec"], expected.Object["spec"]) {
		return fmt.Errorf("cluster VM observed spec differs from approved offline template")
	}
	if !approvedVMILabels(observed, expected.GetLabels()) || !approvedVMIAnnotations(observed.GetAnnotations()) {
		return fmt.Errorf("cluster VM observed metadata differs from approved offline template")
	}
	return nil
}

// Once scheduled, KubeVirt records its chosen node as a label. It is accepted
// only when it agrees with the VMI status; the provider must separately check
// that this node belongs to the approved execution pool.
func approvedVMILabels(observed *unstructured.Unstructured, expected map[string]string) bool {
	labels := observed.GetLabels()
	if node, ok := labels["kubevirt.io/nodeName"]; ok {
		statusNode, found, err := unstructured.NestedString(observed.Object, "status", "nodeName")
		if err != nil || !found || node == "" || node != statusNode {
			return false
		}
		labels = make(map[string]string, len(labels)-1)
		for key, value := range observed.GetLabels() {
			if key != "kubevirt.io/nodeName" {
				labels[key] = value
			}
		}
	}
	return reflect.DeepEqual(labels, expected)
}

// KubeVirt v1.9 injects these controller-owned annotations during admission and
// reconciliation. Other annotations can enable sidecars or change guest
// behavior and are refused.
func approvedVMIAnnotations(annotations map[string]string) bool {
	approved := map[string]string{
		"kubevirt.io/pci-topology-version":         "v3",
		"kubevirt.io/latest-observed-api-version":  "v1",
		"kubevirt.io/storage-observed-api-version": "v1",
	}
	for key, value := range annotations {
		expected, ok := approved[key]
		if !ok || expected != value {
			return false
		}
	}
	return true
}
