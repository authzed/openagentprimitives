//go:build desktopvm && darwin && arm64 && cgo

package desktopvm

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/jsonpath"
)

func TestOfflineKindFixtureStartsDockerAndImportsBeforeKind(t *testing.T) {
	f := newOfflineKindFixture("sha256:"+strings.Repeat("a", 64), strings.Repeat("b", 64))
	cmd := f.class.Spec.Tools[0].Command[2]
	last := -1
	for _, part := range []string{"systemctl start docker.service", "/usr/local/bin/ap-offline import", "/usr/local/bin/ap-offline check", "/usr/local/bin/ap-offline kind", "export KUBECONFIG=/work/kubeconfig"} {
		i := strings.Index(cmd, part)
		require.Greater(t, i, last, part)
		last = i
	}
	require.NotContains(t, cmd, "docker pull")
	require.Contains(t, cmd, "test ! -e /work/native-marker")
	require.Contains(t, cmd, ".imagePullPolicy")
}
func TestOfflineKindFixturePreservesSmokeAndResourceBounds(t *testing.T) {
	smoke := newInvocationFixture("image", "manifest")
	kind := newOfflineKindFixture("image", "manifest")
	require.Equal(t, fixtureCommand, smoke.class.Spec.Tools[0].Command[2])
	require.Equal(t, smoke.class.Spec.Resources, kind.class.Spec.Resources)
	require.Equal(t, smoke.class.Spec.Sandbox, kind.class.Spec.Sandbox)
	require.Equal(t, 180*time.Second, newInvocationCall(smoke, metav1.OwnerReference{}, 0, "seed", "").Spec.Timeout.Duration)
	call := newOfflineKindCall(kind, metav1.OwnerReference{})
	require.Equal(t, 480*time.Second, call.Spec.Timeout.Duration)
	require.Empty(t, call.Spec.Stdin)
	require.Empty(t, call.Spec.InputArtifacts)
	require.Equal(t, []string{"offline-kind"}, call.Spec.Args)
	require.Equal(t, []string{"offline-kind"}, kind.toolspec.Spec.AllowSubcommands)
}

func validKindFacts() (string, []offlineKindImage) {
	imgs := []offlineKindImage{{Role: "node", Alias: "oap-offline/node:v1", ImageID: "sha256:" + strings.Repeat("a", 64)}, {Role: "workload", Alias: "oap-offline/workload:1", ImageID: "sha256:" + strings.Repeat("b", 64)}}
	sections := []string{"pre.interfaces\nlo\n", "pre.ipv4\nIface Destination Gateway Flags RefCnt Use Metric Mask MTU Window IRTT\n", "pre.ipv6\n00000000000000000000000000000000 00 00000000000000000000000000000000 00 00000000000000000000000000000000 ffffffff 00000001 00000000 00200200 lo\n", "pre.resolver\n", "pre.mounts\next4\nproc\nsysfs\n", "post.interfaces\nlo\ndocker0\nbr-123456abcdef\nveth123abc\n", "post.ipv4\nIface Destination Gateway Flags RefCnt Use Metric Mask MTU Window IRTT\ndocker0 000011AC 00000000 0001 0 0 0 0000FFFF 0 0 0\n", "post.ipv6\n", "post.resolver\n", "post.mounts\next4\noverlay\nproc\n", "workload\nTrue\noap-offline/workload:1\nNever\ncontainerd://sha256:" + strings.Repeat("c", 64) + "\noffline synthetic workload\n", "images\n" + imgs[0].Alias + " " + imgs[0].ImageID + "\n" + imgs[1].Alias + " " + imgs[1].ImageID + "\n"}
	return "@@ " + strings.Join(sections, "@@ ") + "@@ done\n", imgs
}
func TestOfflineKindFactsAllowInternalDockerNetworking(t *testing.T) {
	facts, imgs := validKindFacts()
	e, err := validateOfflineKindOutput([]byte(offlineKindHTML), []byte(facts), imgs)
	require.NoError(t, err)
	require.NotNil(t, e)
	require.True(t, e.Ready)
	require.True(t, e.RootExternalRoutesAbsent)
	require.True(t, e.RootDNSProxyAbsent)
	require.True(t, e.HostSharesAbsent)
	require.False(t, e.ActiveCanariesVerified)
	require.Len(t, e.StructuralFactsSHA256, 64)
}
func TestOfflineKindFactsRejectExternalNetworkOrShares(t *testing.T) {
	facts, imgs := validKindFacts()
	cases := map[string]string{
		"external interface":  strings.Replace(facts, "pre.interfaces\nlo\n", "pre.interfaces\nlo\neth0\n", 1),
		"IPv4 default":        strings.Replace(strings.Replace(facts, "docker0 000011AC", "docker0 00000000", 1), "0000FFFF", "00000000", 1),
		"IPv6 viable default": strings.Replace(facts, "00200200 lo", "00000001 lo", 1),
		"DNS proxy":           strings.Replace(facts, "pre.resolver\n", "pre.resolver\nnameserver 127.0.0.53\n", 1),
		"host share":          strings.Replace(facts, "post.mounts\next4", "post.mounts\nvirtiofs", 1),
		"malformed route":     strings.Replace(facts, "00200200 lo", "nothex lo", 1),
		"duplicate section":   facts + "@@ done\n",
		"oversize":            facts + strings.Repeat("x", 65536),
	}
	for name, bad := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := validateOfflineKindOutput([]byte(offlineKindHTML), []byte(bad), imgs)
			require.Error(t, err)
		})
	}
}
func TestOfflineKindEvidenceRequiresPinnedReadyWorkloadAndCapturedHTML(t *testing.T) {
	facts, imgs := validKindFacts()
	for _, bad := range []string{strings.Replace(facts, "True\n", "False\n", 1), strings.Replace(facts, "Never\n", "Always\n", 1), strings.Replace(facts, imgs[0].ImageID, "sha256:"+strings.Repeat("d", 64), 1), strings.Replace(facts, "offline synthetic workload", "wrong output", 1)} {
		_, err := validateOfflineKindOutput([]byte(offlineKindHTML), []byte(bad), imgs)
		require.Error(t, err)
	}
	_, err := validateOfflineKindOutput([]byte("wrong HTML"), []byte(facts), imgs)
	require.Error(t, err)
}
func TestOfflineKindDiagnosticsBoundedAndRedacted(t *testing.T) {
	_, imgs := validKindFacts()
	_, err := validateOfflineKindOutput([]byte(offlineKindHTML), []byte("Bearer secret-token signed-url?token=secret"), imgs)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "secret")
	require.Less(t, len(err.Error()), 256)
}

func TestOfflineKindFixedCommandAndPodQueryParse(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-n")
	cmd.Stdin = strings.NewReader(offlineKindCommand)
	require.NoError(t, cmd.Run()) // syntax only: never executes the fixture
	prefix := "kubectl get pod synthetic -o 'jsonpath="
	start := strings.Index(offlineKindCommand, prefix)
	require.NotEqual(t, -1, start)
	query := strings.SplitN(offlineKindCommand[start+len(prefix):], "'", 2)[0]
	j := jsonpath.New("fixture")
	require.NoError(t, j.Parse(query))
	var pod any
	require.NoError(t, json.Unmarshal([]byte(`{"spec":{"containers":[{"image":"oap-offline/workload:1","imagePullPolicy":"Never"}]},"status":{"conditions":[{"type":"Ready","status":"True"}],"containerStatuses":[{"imageID":"sha256:abc"}]}}`), &pod))
	var out bytes.Buffer
	require.NoError(t, j.Execute(&out, pod))
	require.Equal(t, "True\noap-offline/workload:1\nNever\nsha256:abc\n", out.String())
}

func TestOfflineKindFactsAllowServiceStartedDockerAndPrivateEFI(t *testing.T) {
	facts, images := validKindFacts()
	facts = strings.Replace(facts, "pre.interfaces\nlo\n", "pre.interfaces\ndocker0\nlo\n", 1)
	facts = strings.Replace(facts, "pre.mounts\next4\n", "pre.mounts\next4\nvfat\n", 1)
	facts = strings.Replace(facts, "post.mounts\next4\n", "post.mounts\next4\nvfat\n", 1)
	evidence, err := validateOfflineKindOutput([]byte(offlineKindHTML), []byte(facts), images)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"lo", "docker0"}, evidence.PreInterfaces)
	// Interface enumeration order is not a confinement property.
	facts = strings.Replace(facts, "pre.interfaces\ndocker0\nlo\n", "pre.interfaces\nlo\ndocker0\n", 1)
	_, err = validateOfflineKindOutput([]byte(offlineKindHTML), []byte(facts), images)
	require.NoError(t, err)
}
func TestOfflineKindPreInterfacesAndRemoteSharesRemainRejected(t *testing.T) {
	facts, images := validKindFacts()
	for _, interfaces := range []string{"docker0\n", "lo\nlo\n", "lo\ndocker0\ndocker0\n", "lo\nbr-123456abcdef\n", "lo\nveth123abc\n", "lo\neth0\n"} {
		bad := strings.Replace(facts, "pre.interfaces\nlo\n", "pre.interfaces\n"+interfaces, 1)
		_, err := validateOfflineKindOutput([]byte(offlineKindHTML), []byte(bad), images)
		require.Error(t, err)
	}
	for _, fs := range []string{"9p", "virtiofs", "nfs", "nfs4", "cifs", "unknown"} {
		bad := strings.Replace(facts, "pre.mounts\next4\n", "pre.mounts\n"+fs+"\n", 1)
		_, err := validateOfflineKindOutput([]byte(offlineKindHTML), []byte(bad), images)
		require.Error(t, err)
	}
}
