//go:build desktopvm && darwin && arm64 && cgo

package desktopvm

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"io"
	"os"
	"path/filepath"
	"regexp"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	native "github.com/authzed/openagentprimitives/pkg/platform/desktopvm/vz"
	"golang.org/x/sys/unix"
)

type invocationAPIObservation struct {
	Mode, FinishedAt                      string
	ExitCode                              *int32
	ObservedAt                            string
	AttemptID, SandboxKind, DispatchState string
	TerminatedAt, CleanupCompletedAt      string
	Conditions                            []invocationCondition
	ConditionsTruncated                   bool
}
type invocationCondition struct{ Type, Status, Reason, Message string }

type invocationEvidence struct {
	AdminStop                                                     *adminStopEvidence   `json:",omitempty"`
	OfflineKind                                                   *offlineKindEvidence `json:",omitempty"`
	APIObservation                                                invocationAPIObservation
	Name, ToolCallUID, AttemptID, PolicyDigest, Handle, Directory string
	BirthObservedAt, CleanupObservedAt                            string
	Physical, Helper, Supervisor                                  native.ProcessIdentity
	ControllerTerminatedAt, ControllerCleanedAt                   string
	HostTerminatedAt, HostCleanedAt                               string
	PhysicalAbsent, HelperAbsent, SupervisorAbsent, DomainRemoved bool
	OutputSource, OutputSHA256                                    string
}

// Journal reads never trust a caller-supplied handle/path. Match the live API
// attempt to a bounded host record under this harness's fresh private support.
func readInvocationRecord(support string, tc *api.ToolCall) (host.Record, error) {
	var zero host.Record
	// Recover reserves the host journal before the controller publishes its
	// sandbox binding. An intent-only API snapshot is pending, never evidence
	// that a populated binding failed validation.
	if tc.Status.Execution == nil || tc.Status.Execution.Sandbox == nil {
		return zero, os.ErrNotExist
	}
	directory := filepath.Join(support, "execution-journal")
	entries, err := os.ReadDir(directory)
	if err != nil {
		return zero, err
	}
	if len(entries) > 4096 {
		return zero, fmt.Errorf("unexpected journal size")
	}
	for _, entry := range entries {
		if !regexp.MustCompile(`^[a-f0-9]{64}\.json$`).MatchString(entry.Name()) {
			continue
		}
		f, err := os.OpenFile(filepath.Join(directory, entry.Name()), os.O_RDONLY|unix.O_NOFOLLOW, 0)
		if err != nil {
			return zero, err
		}
		st, err := f.Stat()
		if err != nil {
			f.Close()
			return zero, err
		}
		if !st.Mode().IsRegular() || st.Mode().Perm() != 0600 || st.Size() > 1<<20 {
			f.Close()
			return zero, fmt.Errorf("invalid journal file")
		}
		var r host.Record
		err = json.NewDecoder(io.LimitReader(f, 1<<20)).Decode(&r)
		closeErr := f.Close()
		if err != nil {
			return zero, err
		}
		if closeErr != nil {
			return zero, closeErr
		}
		if r.Scope.ToolCallUID != string(tc.UID) {
			continue
		}
		e := tc.Status.Execution
		if r.Scope.InstallationID != e.InstallationID || r.Scope.AttemptID != e.AttemptID || r.Scope.PolicyDigest != e.PolicyDigest || r.Scope.OwnerUID != string(e.OwnerUID) {
			return zero, fmt.Errorf("journal does not bind live attempt scope")
		}
		if e.Sandbox.Kind != "desktop-vm" || e.Sandbox.Prewarmed {
			return zero, fmt.Errorf("journal has no fresh native API binding")
		}
		var binding struct {
			Handle host.Handle
			Scope  executionlease.Scope
		}
		raw, err := base64.RawURLEncoding.DecodeString(e.Sandbox.Ref)
		if err != nil || len(raw) > 8192 {
			return zero, fmt.Errorf("invalid API binding")
		}
		if err = json.Unmarshal(raw, &binding); err != nil || binding.Handle != r.Ownership.Handle || binding.Scope != r.Scope {
			return zero, fmt.Errorf("API handle does not identify journal domain")
		}
		expected := filepath.Join(support, "execution-journal-guests", string(r.Ownership.Handle))
		if string(r.Ownership.Handle)+".json" != entry.Name() || r.Ownership.Directory != expected || r.Ownership.Token == "" {
			return zero, fmt.Errorf("journal ownership escaped isolated domain")
		}
		return r, nil
	}
	return zero, os.ErrNotExist
}

// pollInvocationRecord is the live poll's pending/error contract. A missing
// record is retried under the caller's existing bounded polling deadline.
func pollInvocationRecord(support string, tc *api.ToolCall) (host.Record, bool, error) {
	r, err := readInvocationRecord(support, tc)
	if os.IsNotExist(err) {
		return host.Record{}, false, nil
	}
	return r, err == nil, err
}
