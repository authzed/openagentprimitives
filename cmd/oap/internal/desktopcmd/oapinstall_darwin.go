//go:build darwin && arm64

package desktopcmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/authzed/openagentprimitives/cmd/oap/internal/apcmd"
	"github.com/authzed/openagentprimitives/cmd/oap/internal/desktop"
	"github.com/authzed/openagentprimitives/cmd/oap/internal/desktop/menubaricons"
	"github.com/authzed/openagentprimitives/cmd/oap/internal/kube"
	"github.com/authzed/openagentprimitives/pkg/platform/oap"
	"github.com/authzed/openagentprimitives/pkg/platform/oap/install"
)

// installChoice is the outcome of the pre-install confirm dialog.
type installChoice int

const (
	installCancel installChoice = iota
	installViewReadme
	installConfirm
	// installDialogFailed means the dialog could not be shown (no display,
	// osascript failure). It is not a cancel: the user never saw the prompt.
	installDialogFailed
)

// installDialogText derives the confirm dialog's title and body from the
// bundle: displayName (falling back to agent.name) and the short description,
// each bundle-supplied field flattened by desktop.FlattenDialogText so it cannot
// forge a line of the dialog or hide text in it.
func installDialogText(b *oap.Bundle) (title, message string) {
	a := b.Manifest.Agent
	title = a.DisplayName
	if title == "" {
		title = a.Name
	}
	title = desktop.FlattenDialogText(title, maxDialogTitleRunes)
	message = fmt.Sprintf("Install %s v%s into your local cluster?", title, desktop.FlattenDialogText(a.Version, maxDialogTitleRunes))
	if desc := desktop.FlattenDialogText(a.Description, maxDialogDescriptionRunes); desc != "" {
		message = desc + "\n\n" + message
	}
	return title, message
}

// installConfirmDialog shows a native confirm dialog before installing. When
// hasReadme is true it offers a "View README" button. defaultButton names the
// button Return presses ("Install" for a file the user just picked, "Cancel"
// for an install link). Returns the user's choice; the Cancel button maps to
// installCancel, and any other failure to installDialogFailed with the error.
// Either way nothing is installed. A package var so tests drive the callers
// without osascript.
var installConfirmDialog = func(title, message string, hasReadme bool, defaultButton string) (installChoice, error) {
	buttons := `{"Cancel", "Install"}`
	if hasReadme {
		buttons = `{"Cancel", "View README", "Install"}`
	}
	out, err := osascript(
		`display dialog (item 1 of argv) with title (item 2 of argv) buttons `+buttons+` default button (item 3 of argv) cancel button "Cancel"`,
		message, title, defaultButton).Output()
	return classifyInstallDialog(out, err)
}

// osascriptUserCanceled is the AppleScript error number osascript reports
// (on stderr, with a non-zero exit) when the dialog's cancel button is chosen.
const osascriptUserCanceled = "(-128)"

// classifyInstallDialog maps osascript's result for the install dialog onto
// a choice. Only the cancel button's -128 error is a cancel; every other
// error is installDialogFailed, returned with the error so it gets logged.
func classifyInstallDialog(out []byte, err error) (installChoice, error) {
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && strings.Contains(string(exitErr.Stderr), osascriptUserCanceled) {
			return installCancel, nil
		}
		return installDialogFailed, fmt.Errorf("show install dialog: %w", err)
	}
	if strings.Contains(string(out), "View README") {
		return installViewReadme, nil
	}
	return installConfirm, nil
}

// dialogFailedMessage is the notification when the install dialog could not
// be shown, for both the file picker and install links.
const dialogFailedMessage = "Couldn't show the install dialog — see logs."

// adoptDialogText renders the adopt confirmation. The menu bar has no
// multi-select affordance, so the dialog is all-or-nothing — which makes
// enumerating every object, and saying plainly what adopting each one costs,
// the only consent this surface can offer.
func adoptDialogText(conflicts []install.Conflict) (title, message string) {
	title = "Adopt existing objects?"
	var b strings.Builder
	b.WriteString("These objects already exist and were not created by this install:\n\n")
	for _, c := range conflicts {
		if c.Secret {
			fmt.Fprintf(&b, "  • %s — overwrites this Secret's data\n", c)
			continue
		}
		fmt.Fprintf(&b, "  • %s\n", c)
	}
	b.WriteString("\nAdopting overwrites each object's spec with this bundle's, and uninstalling the agent will delete it.")
	return title, b.String()
}

// desktopAdoptDialog shows the native confirm. A package var so tests drive
// the decision without osascript, mirroring how installConfirmDialog is
// exercised.
var desktopAdoptDialog = func(title, message string) bool {
	// Default button is Cancel, not Adopt: a stray Return keypress must not
	// seize somebody's object.
	if _, err := osascript(
		`display dialog (item 1 of argv) with title (item 2 of argv) buttons {"Cancel", "Adopt & Install"} default button "Cancel" cancel button "Cancel"`,
		message, title).Output(); err != nil {
		return false // cancel button (non-zero exit) or no display
	}
	return true
}

// desktopAdoptDecision is the InstallOpts.AdoptDecision hook for the menu bar.
// Confirming adopts every listed object; cancelling returns no keys, which
// Install turns into a *ConflictError that aborts with nothing written.
func desktopAdoptDecision(_ context.Context, conflicts []install.Conflict) ([]string, error) {
	title, message := adoptDialogText(conflicts)
	if !desktopAdoptDialog(title, message) {
		return nil, nil
	}
	keys := make([]string, 0, len(conflicts))
	for _, c := range conflicts {
		keys = append(keys, c.Key())
	}
	return keys, nil
}

// readmeTempPath returns the temp-file path the README preview is written to,
// with the agent name reduced to a single path element so the file always
// lands directly in dir.
//
// The name arrives from the bundle's own manifest via oap.Unpack, which
// verifies blob digests and hardens layer-tar extraction but never runs
// Manifest.Validate — and the preview dialog calls this BEFORE
// installOapFromPath, the one step that does validate. filepath.Join Cleans
// its arguments, so a raw "../.."-laden name would resolve outside dir
// entirely: the look-before-you-install action would write a file of the
// bundle author's choosing. Reducing to filepath.Base makes that
// unrepresentable rather than merely unlikely.
func readmeTempPath(dir, name string) string {
	base := filepath.Base(filepath.Clean(name))
	// Clean maps "", ".." and "/" to path elements that are not a usable
	// file-name stem; name the file after nothing rather than hide it.
	if base == "." || base == ".." || base == string(filepath.Separator) {
		base = "agent"
	}
	return filepath.Join(dir, base+"-README.md")
}

// openReadme writes the bundle README to a temp file and opens it in the
// default viewer so the user can read rendered markdown before installing.
func openReadme(name string, readme []byte) {
	f := readmeTempPath(os.TempDir(), name)
	if err := os.WriteFile(f, readme, 0o644); err != nil {
		notify("OAP Desktop", fmt.Sprintf("Could not open README: %v", err))
		return
	}
	if err := exec.Command("open", f).Run(); err != nil {
		notify("OAP Desktop", fmt.Sprintf("Could not open README: %v", err))
	}
}

// errNeedsConfig is returned by installOapFromPath when the bundle carries at
// least one REQUIRED install question with no manifest default. The menu bar
// has no form to collect an answer — unlike the CLI's --set/--values/huh
// prompt (cmd/oap/internal/agentcmd/install.go) or the admin UI's
// missing-questions form (pkg/web/admind/oapinstall.go) — so this defers to
// the dashboard's install flow instead of hanging or guessing a value.
// installOapFromPath applies NOTHING when it returns this error.
var errNeedsConfig = errors.New("agent needs configuration before it can be installed from the menu bar")

// installOapFromPath validates a packed graph, plans every node through the
// shared workflow without prompting, and applies it leaves first. Any required
// question without a default anywhere in the graph returns errNeedsConfig
// before mutation. Capacity suggestions are accepted non-interactively;
// adoption remains one native, path-qualified all-or-nothing dialog per node.
func installOapFromPath(ctx context.Context, kb *kube.Bundle, out io.Writer, oapBytes []byte, namespace string) (*install.Result, error) {
	return installOapBundle(ctx, kb, out, oapBytes, namespace, bundleSource{})
}

// bundleSource is the provenance stamped onto an install (see
// install.InstallOpts.SourceKind). The zero value is a local file: its
// digest is then the bundle's own oap.Digest. An install link is a registry
// source, recorded with the link's ref and the OCI digest Prepare verified or
// resolved, so the install can be traced back to exactly what was approved.
type bundleSource struct {
	Ref, Digest string
}

// installOapBundle is installOapFromPath with explicit provenance.
func installOapBundle(ctx context.Context, kb *kube.Bundle, out io.Writer, oapBytes []byte, namespace string, src bundleSource) (*install.Result, error) {
	b, err := oap.Unpack(oapBytes)
	if err != nil {
		return nil, fmt.Errorf("unpack .oap: %w", err)
	}
	if err := b.Validate(); err != nil {
		return nil, fmt.Errorf("invalid .oap bundle: %w", err)
	}
	opts := install.InstallOpts{SourceKind: "file", SourceDigest: src.Digest}
	if src.Ref != "" {
		opts.SourceKind, opts.SourceRef = "registry", src.Ref
	} else {
		if opts.SourceDigest, err = oap.Digest(oapBytes); err != nil {
			return nil, fmt.Errorf("digest .oap: %w", err)
		}
	}
	dp, err := planDesktopBundle(ctx, kb, out, b, namespace, opts, dialogAdoptDecision(b.Manifest.Agent.Name))
	if err != nil {
		return nil, err
	}
	return executeDesktopPlan(ctx, dp)
}

// desktopPlan is a desktop install worked out without changing the cluster:
// the workflow and the plan it made, which only that workflow can execute.
type desktopPlan struct {
	workflow *install.Workflow
	plan     *install.GraphPlan
	out      io.Writer
}

// planDesktopBundle plans b non-interactively (question defaults and capacity
// suggestions taken, adoption decided by adopt). A required question with no
// default is errNeedsConfig. Nothing on the cluster changes.
func planDesktopBundle(ctx context.Context, kb *kube.Bundle, out io.Writer, b *oap.Bundle, namespace string, source install.InstallOpts, adopt adoptHook) (*desktopPlan, error) {
	workflow := newDesktopOapWorkflow(ctx, kb, out, b, namespace, source, adopt)
	plan, err := workflow.Plan(ctx, b, install.GraphAnswers{Interactive: false})
	if err != nil {
		var missing *install.MissingAnswersError
		if errors.As(err, &missing) {
			return nil, errNeedsConfig
		}
		return nil, err
	}
	return &desktopPlan{workflow: workflow, plan: plan, out: out}, nil
}

// executeDesktopPlan applies dp exactly as planned.
func executeDesktopPlan(ctx context.Context, dp *desktopPlan) (*install.Result, error) {
	workflow, out := dp.workflow, dp.out
	graphResult, err := workflow.Execute(ctx, dp.plan)
	if err != nil {
		// Workflow errors already carry the install and logical agent path.
		// Returned as-is so the caller
		// (installAgentFromFile) surfaces it via a native notification, which
		// has no CLI flag to prescribe, so it deliberately does NOT get the
		// --adopt remediation cmd/oap's wrapConflictError adds — see
		// install.ConflictError's doc comment for why the library error itself
		// stays flag-free.
		return nil, err
	}
	writeDesktopGraphResult(out, graphResult)
	result := desktopRootResult(graphResult)
	if result == nil {
		return nil, fmt.Errorf("install graph returned no root result")
	}
	return result, nil
}

// chooseOapFileDialog is chooseOapFile, swapped by tests.
var chooseOapFileDialog = chooseOapFile

// chooseOapFile shows the native macOS "choose file" dialog restricted to
// .oap files and returns the chosen file's POSIX path. Mirrors notify/
// confirmDialog's osascript-wrapper style. False means the user cancelled —
// osascript exits non-zero on "User canceled." — or the dialog otherwise
// couldn't be shown (e.g. no display attached); either way the caller treats
// it identically as "nothing to install", never as an error to surface.
func chooseOapFile() (string, bool) {
	out, err := osascript(`POSIX path of (choose file of type {"oap"} with prompt "Choose a .oap agent bundle")`).Output()
	if err != nil {
		return "", false
	}
	path := strings.TrimSpace(string(out))
	if path == "" {
		return "", false
	}
	return path, true
}

// installAgentFromFile is the "Install agent from .oap…" menu action: choose
// a .oap file via the native file picker, read it, and install it into
// demoChatNamespace — the same namespace the built-in chat's agent selector
// lists from (see chatSessionNamespace/applyDemoAgentClass) — so a
// freshly-installed agent shows up in "New chat" immediately. The status icon
// flips to a working state for the duration and is restored to Running
// afterward regardless of outcome: the cluster itself stays up whether the
// install succeeded, needed configuration, or failed outright.
//
// It takes the same gate as oap:// links, from before the file picker opens
// until the install ends, so only one install of either kind runs at a time:
// two installs of one bundle would apply the same objects concurrently, and
// each would set the menu bar back to Running when it ended, under the
// other. A second install is refused with a notice rather than queued: this
// one was chosen deliberately and can simply be chosen again, while a queued
// one would start unannounced, after a dialog the user may have walked away
// from.
func (s *desktopState) installAgentFromFile() {
	if !s.linkGate.Acquire() {
		s.logf("install agent: file install refused, another install is in progress")
		installNotify(installBusyMessage)
		return
	}
	defer s.releaseLinkGate()

	path, ok := chooseOapFileDialog()
	if !ok {
		return // user cancelled (or no display) — not an error, nothing to notify
	}
	label := filepath.Base(path)

	data, err := os.ReadFile(path)
	if err != nil {
		s.logf("install agent: read %s: %v", path, err)
		notify("OAP Desktop", fmt.Sprintf("Could not read %s: %v", label, err))
		return
	}

	// Confirm-with-preview: if the bundle ships a README, let the user read it
	// and confirm before we apply anything. A README-less bundle keeps the
	// one-click behavior (no dialog).
	// An unpack failure here is not reported on its own: installOapFromPath
	// unpacks again and reports it as the install's failure.
	preview, uerr := oap.Unpack(data)
	if uerr != nil {
		preview = nil
	}
	if preview != nil && len(preview.Readme) > 0 {
		title, message := installDialogText(preview)
	confirm:
		for {
			choice, derr := installConfirmDialog(title, message, true, "Install")
			switch choice {
			case installViewReadme:
				openReadme(preview.Manifest.Agent.Name, preview.Readme)
				continue
			case installConfirm:
				break confirm
			case installDialogFailed:
				s.logf("install agent: %s: %v", label, derr)
				notify("OAP Desktop", dialogFailedMessage)
				return
			default: // installCancel
				s.logf("install agent: %s cancelled at confirm dialog", label)
				return
			}
		}
	}

	s.installApproved(data, label, installDisplayName(preview, label), bundleSource{})
}

// installBusyMessage is the notice for a file install refused because another
// install (from a link or a file) holds the gate.
const installBusyMessage = "Another agent install is already in progress. Try again once it finishes."

// Seams for the cluster half of installApproved, swapped by tests so the
// running-state checks are exercised without a VM.
var (
	clusterBundle = func(dg *apcmd.Globals) (*kube.Bundle, error) { return dg.Bundle() }
	installBundle = func(s *desktopState, kb *kube.Bundle, data []byte, src bundleSource) (*install.Result, error) {
		return installOapBundle(s.ctx, kb, s.logWriter(), data, demoChatNamespace, src)
	}
	installStatus = (*desktopState).setStatus
	// executeLinkPlan runs an install plan the user approved from a link.
	executeLinkPlan = func(s *desktopState, dp *desktopPlan) (*install.Result, error) {
		return executeDesktopPlan(s.ctx, dp)
	}
)

// runningClusterBundle is the client for the running cluster, or
// errClusterNotRunning. Every path that reads or changes the cluster on the
// user's behalf goes through it, and through the clusterBundle seam.
func (s *desktopState) runningClusterBundle() (*kube.Bundle, error) {
	dg := s.runningCluster()
	if dg == nil {
		return nil, errClusterNotRunning
	}
	kb, err := clusterBundle(dg)
	if err != nil {
		return nil, fmt.Errorf("could not connect to the local cluster: %w", err)
	}
	return kb, nil
}

// runningCluster returns the cluster's client config while the cluster is
// running, and nil otherwise. s.dg is set once and never cleared, so it alone
// says nothing about whether the VM is up; running is what Stop and
// Uninstall clear, under s.mu, the moment they are confirmed.
func (s *desktopState) runningCluster() *apcmd.Globals {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.running {
		return nil
	}
	return s.dg
}

// installApproved installs bundle bytes the user has already approved into
// demoChatNamespace — the post-approval half shared by the .oap file picker
// and oap:// install links. label names the source in logs (a file name or an
// OCI ref); name is what the user sees (see installDisplayName). The outcome
// is shown by runInstallWithProgress (installprogress_darwin.go): a progress
// window while it runs, then the new chat or a dialog. src is the provenance
// recorded on the install.
//
// Approval can take as long as the user leaves a dialog open, and Stop or
// Uninstall may be chosen meanwhile, so the cluster is checked at the moment
// the install proceeds, not when the request arrived: once before the
// progress window opens, and again as the install starts. A cluster stopped
// DURING the install makes it fail against the downed VM; the menu bar is
// then left to the stop, never set back to Running.
func (s *desktopState) installApproved(data []byte, label, name string, src bundleSource) {
	s.runApprovedInstall(label, name, func(kb *kube.Bundle) (*install.Result, error) {
		return installBundle(s, kb, data, src)
	})
}

// installPlanned executes a plan the user approved from an install link:
// the plan its approval dialog summarized, with the same running checks as
// installApproved.
func (s *desktopState) installPlanned(dp *desktopPlan, label, name string) {
	s.runApprovedInstall(label, name, func(*kube.Bundle) (*install.Result, error) {
		return executeLinkPlan(s, dp)
	})
}

// runApprovedInstall is the shared half of installApproved and
// installPlanned: check the cluster runs, show progress, run, report.
func (s *desktopState) runApprovedInstall(label, name string, run func(*kube.Bundle) (*install.Result, error)) {
	// Fail before the progress window opens: an install that cannot start
	// should not flash a window up first.
	kb, err := s.runningClusterBundle()
	if err != nil {
		s.logf("install agent: %s refused: %v", label, err)
		s.reportInstallOutcome(name, label, nil, err)
		return
	}

	s.runInstallWithProgress(name, label, func() (*install.Result, error) {
		if s.runningCluster() == nil {
			return nil, errClusterNotRunning
		}
		installStatus(s, menubaricons.StateSetup, "Installing agent…", "OAP Desktop — installing agent…")
		defer s.restoreRunningStatus()
		return run(kb)
	})
}

// restoreRunningStatus sets the menu bar back to Running after an install,
// but only while the cluster still runs: a Stop or Uninstall confirmed
// during the install has set (or is setting) its own state.
func (s *desktopState) restoreRunningStatus() {
	if s.runningCluster() == nil {
		s.logf("install agent: cluster stopped during the install; leaving the menu bar to the stop")
		return
	}
	installStatus(s, menubaricons.StateRunning, "Running", "OAP Desktop — running")
}
