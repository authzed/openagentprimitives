//go:build desktopvm && darwin && arm64 && cgo

package desktopvm

import (
	"github.com/authzed/openagentprimitives/test/desktopvm/offlinekind"
	"time"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const offlineKindHTML = offlinekind.HTML

// Fixed synthetic workload only. Tools write their logs to guest-private storage;
// stdout contains bounded structural facts, never kubeconfig or raw tool logs.
const offlineKindCommand = `set -eu
 test "$1" = offline-kind
 test -d /work && test ! -L /work
 test ! -e /work/native-marker
 phase=prerequisites
 trap 'printf "offline-kind failed phase=%s\n" "$phase" >&2' EXIT
 for tool in systemctl cat awk head docker kind kubectl; do command -v "$tool" >/dev/null; done
 facts=/work/offline-facts
 : > "$facts"
 snapshot() {
  printf '@@ %s.interfaces\n' "$1" >> "$facts"
  for interface in /sys/class/net/*; do printf '%s\n' "${interface##*/}"; done >> "$facts"
  for entry in ipv4 ipv6 resolver; do
   case "$entry" in ipv4) path=/proc/net/route;; ipv6) path=/proc/net/ipv6_route;; resolver) path=/etc/resolv.conf;; esac
   printf '@@ %s.%s\n' "$1" "$entry" >> "$facts"
   head -c 8193 "$path" >> "$facts"
  done
  printf '@@ %s.mounts\n' "$1" >> "$facts"
  awk -F ' - ' '{split($2,a," "); print a[1]}' /proc/self/mountinfo >> "$facts"
 }
 snapshot pre
 phase=docker-start
 systemctl start docker.service > /work/offline.log 2>&1
 phase=import
 /usr/local/bin/ap-offline import >> /work/offline.log 2>&1
 phase=check
 /usr/local/bin/ap-offline check >> /work/offline.log 2>&1
 phase=kind
 /usr/local/bin/ap-offline kind >> /work/offline.log 2>&1
 export KUBECONFIG=/work/kubeconfig
 phase=evidence
 snapshot post
 printf '@@ workload\n' >> "$facts"
 kubectl get pod synthetic -o 'jsonpath={.status.conditions[?(@.type=="Ready")].status}{"\n"}{.spec.containers[0].image}{"\n"}{.spec.containers[0].imagePullPolicy}{"\n"}{.status.containerStatuses[0].imageID}{"\n"}' >> "$facts"
 kubectl logs synthetic >> "$facts"
 printf '@@ images\n' >> "$facts"
 docker image ls --no-trunc --format '{{.Repository}}:{{.Tag}} {{.ID}}' | awk '$1 ~ /^oap-offline\// {print}' >> "$facts"
 printf '@@ done\n' >> "$facts"
 printf '<!doctype html><html><body>Offline kind workload passed</body></html>\n' > /work/result.html
 head -c 65537 "$facts"
 printf marker > /work/native-marker
 sleep 20
 trap - EXIT
`

type offlineKindImage = offlinekind.Image
type offlineKindEvidence = offlinekind.Evidence

func newOfflineKindFixture(image, manifest string) invocationFixture {
	f := newInvocationFixture(image, manifest)
	sub := f.toolkit.Spec.Subcommands[0]
	sub.Path = []string{"offline-kind"}
	f.toolkit.Spec.Subcommands = []api.ToolkitSubcommand{sub}
	f.toolspec.Spec.AllowSubcommands = []string{"offline-kind"}
	f.class.Spec.Tools[0].Command[2] = offlineKindCommand
	return f
}
func newOfflineKindCall(f invocationFixture, o metav1.OwnerReference) *api.ToolCall {
	c := newInvocationCall(f, o, 0, "offline-kind", "")
	c.Spec.Stdin = ""
	c.Spec.Timeout.Duration = 480 * time.Second
	return c
}

func validateOfflineKindOutput(output, facts []byte, images []offlineKindImage) (*offlineKindEvidence, error) {
	return offlinekind.Validate(output, facts, images)
}
