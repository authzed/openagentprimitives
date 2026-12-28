package clustervm

import (
	"testing"

	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

func validIntent() Intent {
	return Intent{Namespace: "vm-lab", Scope: executionlease.Scope{InstallationID: "install", OwnerUID: "owner", ToolCallUID: "call", AttemptID: "attempt", PolicyDigest: "policy"}, Image: "registry.example/guest@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Architecture: "arm64", CPUs: 2, Memory: resource.MustParse("3Gi"), DiskLimit: resource.MustParse("12Gi")}
}

func TestBuildVMIHasNoGuestNetworkOrSharedState(t *testing.T) {
	vmi, err := BuildVMI(validIntent())
	require.NoError(t, err)
	require.Equal(t, "kubevirt.io/v1", vmi.GetAPIVersion())
	require.Equal(t, "VirtualMachineInstance", vmi.GetKind())
	devices, ok, err := unstructured.NestedMap(vmi.Object, "spec", "domain", "devices")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, false, devices["autoattachPodInterface"])
	require.Equal(t, true, devices["autoattachSerialConsole"])
	require.Equal(t, false, devices["autoattachVSOCK"])
	require.NotContains(t, devices, "interfaces")
	require.NotContains(t, vmi.Object["spec"], "networks")
	require.NotContains(t, vmi.Object["spec"], "accessCredentials")
	volumes, ok, err := unstructured.NestedSlice(vmi.Object, "spec", "volumes")
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, volumes, 1)
	require.Equal(t, map[string]any{"name": "root", "containerDisk": map[string]any{"image": validIntent().Image, "imagePullPolicy": "IfNotPresent"}}, volumes[0])
}

func TestBuildVMIRejectsMutableOrUnboundedInput(t *testing.T) {
	for name, modify := range map[string]func(*Intent){
		"mutable image": func(i *Intent) { i.Image = "registry.example/guest:latest" },
		"bad digest":    func(i *Intent) { i.Image = "registry.example/guest@sha256:bad" },
		"URL": func(i *Intent) {
			i.Image = "https://registry.example/guest@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		},
		"bad scope":       func(i *Intent) { i.Scope.OwnerUID = "" },
		"bad platform":    func(i *Intent) { i.Architecture = "riscv64" },
		"zero cpu":        func(i *Intent) { i.CPUs = 0 },
		"excess cpu":      func(i *Intent) { i.CPUs = 65 },
		"zero memory":     func(i *Intent) { i.Memory = resource.Quantity{} },
		"excess memory":   func(i *Intent) { i.Memory = resource.MustParse("257Gi") },
		"overflow memory": func(i *Intent) { i.Memory = resource.MustParse("1e30") },
		"zero disk":       func(i *Intent) { i.DiskLimit = resource.Quantity{} },
		"excess disk":     func(i *Intent) { i.DiskLimit = resource.MustParse("2Ti") },
		"overflow disk":   func(i *Intent) { i.DiskLimit = resource.MustParse("1e30") },
	} {
		t.Run(name, func(t *testing.T) {
			i := validIntent()
			modify(&i)
			_, err := BuildVMI(i)
			require.Error(t, err)
		})
	}
}

func TestObservedVMIRejectsChangedIdentityAndSpec(t *testing.T) {
	i := validIntent()
	vmi, err := BuildVMI(i)
	require.NoError(t, err)
	vmi.SetUID(types.UID("vm-uid"))
	require.NoError(t, ValidateObservedVMI(i, vmi))

	changed := vmi.DeepCopy()
	require.NoError(t, unstructured.SetNestedField(changed.Object, true, "spec", "domain", "devices", "autoattachPodInterface"))
	require.ErrorContains(t, ValidateObservedVMI(i, changed), "spec differs")
	changed = vmi.DeepCopy()
	require.NoError(t, unstructured.SetNestedSlice(changed.Object, []any{map[string]any{"name": "default", "pod": map[string]any{}}}, "spec", "networks"))
	require.ErrorContains(t, ValidateObservedVMI(i, changed), "spec differs")
	changed = vmi.DeepCopy()
	changed.SetUID("")
	require.ErrorContains(t, ValidateObservedVMI(i, changed), "identity")
	changed = vmi.DeepCopy()
	changed.SetName("other")
	require.ErrorContains(t, ValidateObservedVMI(i, changed), "identity")
	changed = vmi.DeepCopy()
	changed.SetAnnotations(map[string]string{"kubevirt.io/hookSidecars": "unexpected"})
	require.ErrorContains(t, ValidateObservedVMI(i, changed), "metadata")
	changed = vmi.DeepCopy()
	changed.SetLabels(map[string]string{"app.kubernetes.io/managed-by": "openagentprimitives", "agentprimitives.authzed.com/execution-attempt": "true", "extra": "unexpected"})
	require.ErrorContains(t, ValidateObservedVMI(i, changed), "metadata")
	changed = vmi.DeepCopy()
	changed.SetAnnotations(map[string]string{"kubevirt.io/pci-topology-version": "v3"})
	require.NoError(t, ValidateObservedVMI(i, changed))
	changed = vmi.DeepCopy()
	changed.SetAnnotations(map[string]string{
		"kubevirt.io/pci-topology-version":         "v3",
		"kubevirt.io/latest-observed-api-version":  "v1",
		"kubevirt.io/storage-observed-api-version": "v1",
	})
	require.NoError(t, ValidateObservedVMI(i, changed))
	changed.SetAnnotations(map[string]string{"kubevirt.io/pci-topology-version": "v2"})
	require.ErrorContains(t, ValidateObservedVMI(i, changed), "metadata")
	changed.SetAnnotations(map[string]string{"unknown.example/empty": ""})
	require.ErrorContains(t, ValidateObservedVMI(i, changed), "metadata")
	changed = vmi.DeepCopy()
	labels := changed.GetLabels()
	labels["kubevirt.io/nodeName"] = "node-one"
	changed.SetLabels(labels)
	require.NoError(t, unstructured.SetNestedField(changed.Object, "node-one", "status", "nodeName"))
	require.NoError(t, ValidateObservedVMI(i, changed))
	require.NoError(t, unstructured.SetNestedField(changed.Object, "node-two", "status", "nodeName"))
	require.ErrorContains(t, ValidateObservedVMI(i, changed), "metadata")

	other := i
	other.Scope.PolicyDigest = "changed"
	otherName, err := AttemptName(other.Scope)
	require.NoError(t, err)
	require.NotEqual(t, vmi.GetName(), otherName)
}
