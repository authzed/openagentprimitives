// Package offlinekind validates bounded acceptance evidence without any runtime or network operations.
package offlinekind

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const HTML = "<!doctype html><html><body>Offline kind workload passed</body></html>\n"

type Image struct{ Role, Alias, ImageID string }
type Evidence struct {
	RootExternalRoutesAbsent, RootDNSProxyAbsent, HostSharesAbsent bool
	PreInterfaces, PostInterfaces                                  []string
	Ready                                                          bool
	RuntimeImageID                                                 string
	NodeConfigID, WorkloadConfigID                                 string
	StructuralFactsSHA256                                          string
	// Structural evidence is not an active egress/canary test.
	ActiveCanariesVerified bool
}

var internalInterface = regexp.MustCompile(`^(lo|docker0|br-[0-9a-f]{12}|veth[0-9a-f]+)$`)
var runtimeImageDigest = regexp.MustCompile(`^(?:[a-zA-Z0-9./:_-]+@|[a-z]+://)?sha256:[0-9a-f]{64}$`)

func Validate(output, stdout []byte, images []Image) (*Evidence, error) {
	fail := func(reason string) (*Evidence, error) {
		return nil, fmt.Errorf("offline kind evidence: %s", reason)
	}
	if !bytes.Equal(output, []byte(HTML)) {
		return fail("captured HTML mismatch")
	}
	if len(stdout) > 65536 {
		return fail("facts exceed limit")
	}
	names := []string{"pre.interfaces", "pre.ipv4", "pre.ipv6", "pre.resolver", "pre.mounts", "post.interfaces", "post.ipv4", "post.ipv6", "post.resolver", "post.mounts", "workload", "images", "done"}
	sections := map[string]string{}
	text := string(stdout)
	for i, name := range names {
		header := "@@ " + name + "\n"
		if !strings.HasPrefix(text, header) {
			return fail("missing or unordered section")
		}
		text = strings.TrimPrefix(text, header)
		if i == len(names)-1 {
			if text != "" {
				return fail("trailing facts")
			}
			break
		}
		end := strings.Index(text, "@@ ")
		if end < 0 || end > 8192 {
			return fail("missing or oversized section")
		}
		sections[name] = text[:end]
		text = text[end:]
	}
	for _, phase := range []string{"pre", "post"} {
		interfaces := strings.Fields(sections[phase+".interfaces"])
		if len(interfaces) == 0 || len(interfaces) > 128 {
			return fail("interface facts invalid")
		}
		seen := map[string]bool{}
		// Agent Requires->offline import->Docker starts docker0 before this command.
		// Pre-kind bridges/veth would still indicate unexpected prior workload state.
		for _, name := range interfaces {
			if seen[name] || !internalInterface.MatchString(name) || (phase == "pre" && name != "lo" && name != "docker0") {
				return fail("external or malformed interface")
			}
			seen[name] = true
		}
		if !seen["lo"] {
			return fail("loopback missing")
		}
		if err := validateKindRoutes(sections[phase+".ipv4"], sections[phase+".ipv6"], seen); err != nil {
			return fail(err.Error())
		}
		for _, line := range strings.Split(sections[phase+".resolver"], "\n") {
			line = strings.TrimSpace(line)
			if line != "" && !strings.HasPrefix(line, "#") {
				return fail("root resolver is not empty")
			}
		}
		mounts := strings.Fields(sections[phase+".mounts"])
		if len(mounts) == 0 {
			return fail("mount facts missing")
		}
		for _, fs := range mounts {
			switch fs {
			// The prepared owned disk mounts its UEFI partition at /boot/efi.
			case "ext4", "vfat", "proc", "sysfs", "tmpfs", "devtmpfs", "devpts", "cgroup2", "securityfs", "pstore", "bpf", "tracefs", "debugfs", "configfs", "mqueue", "hugetlbfs", "overlay", "fusectl", "binfmt_misc", "autofs", "nsfs", "ramfs", "squashfs", "efivarfs":
			default:
				return fail("shared or unknown filesystem")
			}
		}
	}
	expected := map[string]Image{}
	for _, img := range images {
		if (img.Role != "node" && img.Role != "workload") || expected[img.Role].Role != "" || !runtimeImageDigest.MatchString(img.ImageID) {
			return fail("trusted image metadata invalid")
		}
		expected[img.Role] = img
	}
	if len(expected) != 2 {
		return fail("trusted images incomplete")
	}
	loaded := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(sections["images"]), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 || loaded[f[0]] != "" {
			return fail("loaded image facts invalid")
		}
		loaded[f[0]] = f[1]
	}
	if len(loaded) != 2 {
		return fail("unexpected loaded image set")
	}
	for _, img := range expected {
		if loaded[img.Alias] != img.ImageID {
			return fail("loaded image identity mismatch")
		}
	}
	fields := strings.Split(strings.TrimSuffix(sections["workload"], "\n"), "\n")
	if len(fields) != 5 || fields[0] != "True" || fields[1] != expected["workload"].Alias || fields[2] != "Never" || !runtimeImageDigest.MatchString(fields[3]) || fields[4] != "offline synthetic workload" {
		return fail("workload not pinned, ready, or successful")
	}
	sum := sha256.Sum256(stdout)
	return &Evidence{PreInterfaces: strings.Fields(sections["pre.interfaces"]), PostInterfaces: strings.Fields(sections["post.interfaces"]), StructuralFactsSHA256: hex.EncodeToString(sum[:]), RootExternalRoutesAbsent: true, RootDNSProxyAbsent: true, HostSharesAbsent: true, Ready: true, RuntimeImageID: fields[3], NodeConfigID: expected["node"].ImageID, WorkloadConfigID: expected["workload"].ImageID}, nil
}

func hexField(s string, width int) (uint64, error) {
	if len(s) != width {
		return 0, fmt.Errorf("route field width")
	}
	return strconv.ParseUint(s, 16, 64)
}
func validateKindRoutes(v4, v6 string, interfaces map[string]bool) error {
	bad := func() error { return fmt.Errorf("malformed route facts") }
	lines := strings.Split(strings.TrimSpace(v4), "\n")
	if len(lines) == 0 || strings.Join(strings.Fields(lines[0]), " ") != "Iface Destination Gateway Flags RefCnt Use Metric Mask MTU Window IRTT" {
		return bad()
	}
	for _, line := range lines[1:] {
		f := strings.Fields(line)
		if len(f) != 11 || !interfaces[f[0]] {
			return bad()
		}
		dest, e1 := hexField(f[1], 8)
		gateway, e2 := hexField(f[2], 8)
		flags, e3 := strconv.ParseUint(f[3], 16, 32)
		mask, e4 := hexField(f[7], 8)
		if e1 != nil || e2 != nil || e3 != nil || e4 != nil {
			return bad()
		}
		for _, i := range []int{4, 5, 6, 8, 9, 10} {
			if _, err := strconv.ParseUint(f[i], 10, 64); err != nil {
				return bad()
			}
		}
		if flags&1 != 0 && flags&0x200 == 0 && ((dest == 0 && mask == 0) || gateway != 0) {
			return fmt.Errorf("viable external IPv4 route")
		}
	}
	for _, line := range strings.Split(strings.TrimSpace(v6), "\n") {
		if line == "" {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 10 || !interfaces[f[9]] {
			return bad()
		}
		for _, i := range []int{0, 2, 4} {
			if len(f[i]) != 32 {
				return bad()
			}
			if _, err := hexField(f[i][:16], 16); err != nil {
				return bad()
			}
			if _, err := hexField(f[i][16:], 16); err != nil {
				return bad()
			}
		}
		for _, i := range []int{1, 3} {
			n, err := hexField(f[i], 2)
			if err != nil || n > 128 {
				return bad()
			}
		}
		for _, i := range []int{5, 6, 7, 8} {
			if _, err := hexField(f[i], 8); err != nil {
				return bad()
			}
		}
		flags, _ := hexField(f[8], 8)
		// Linux exports reject/unreachable dummy defaults on lo. They cannot carry
		// traffic and are not an external default route. An UP non-reject route is.
		if flags&1 != 0 && flags&0x200 == 0 && ((f[0] == strings.Repeat("0", 32) && f[1] == "00") || f[4] != strings.Repeat("0", 32)) {
			return fmt.Errorf("viable external IPv6 route")
		}
	}
	return nil
}
