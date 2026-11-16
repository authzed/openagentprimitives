// Package desktopcmd implements `oap desktop`, the macOS menubar app: a local
// VM running a single-node cluster, the setup window that brings it up, and
// the .oap install flow a double-clicked bundle takes. Everything but the
// command wiring is macOS/Apple-Silicon only; other platforms link the stub.
package desktopcmd

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"time"

	"github.com/authzed/openagentprimitives/cmd/oap/internal/apcmd"
	"github.com/spf13/cobra"
)

// NewCmd registers `oap desktop` — the macOS menubar app that drives a
// local, single-user agent-primitives deployment: it boots a lightweight
// Linux VM (Apple Virtualization.framework), installs agent-primitives into
// it, and gives the user a menu to open the built-in chat / dashboard, stop,
// or uninstall.
//
// This file carries NO build tag: it wires the cobra command on every
// platform so `oap --help` lists `desktop` consistently. The actual
// implementation is platform-specific (see runDesktop in desktop_darwin.go /
// desktop_stub.go) — cgo (fyne.io/systray + Code-Hex/vz) is only pulled in on
// darwin/arm64, so `CGO_ENABLED=0 GOOS=linux go build ./cmd/oap` still builds
// clean (desktop_darwin.go is excluded by its build tag; desktop_stub.go's
// runDesktop just returns an unsupported-platform error).
func NewCmd(g *apcmd.Globals) *cobra.Command {
	opts := desktopOptions{}
	cmd := &cobra.Command{
		Use:   "desktop",
		Short: "Run the oap macOS menubar app (local VM + built-in chat; macOS/Apple Silicon only)",
		Long: `desktop drives a local, single-user agent-primitives deployment from a
menubar app: it boots a lightweight Linux VM (Virtualization.framework),
installs agent-primitives into it with a persistent SQLite memory backend,
and gives you a menu to open the built-in chat, open the admin dashboard,
stop the VM, or uninstall.

Only supported on macOS (Apple Silicon). On other platforms this command
returns an error explaining why.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := validateDesktopOptions(opts); err != nil {
				return err
			}
			return runDesktop(context.WithValue(cmd.Context(), desktopOptionsKey{}, opts), cmd.OutOrStdout(), g)
		},
	}
	cmd.PersistentFlags().StringVar(&opts.Support, "support-dir", "", "Use an isolated absolute Desktop support directory")
	cmd.Flags().BoolVar(&opts.WithoutGraphiti, "without-graphiti", false, "Disable Graphiti for isolated testing (requires --support-dir)")
	cmd.Flags().BoolVar(&opts.Execution, "execution-vm", false, "Enable disposable execution VMs (requires isolated --support-dir)")
	cmd.Flags().StringVar(&opts.Resources, "resources-dir", "", "Use explicitly supplied Desktop bundle resources")
	cmd.Flags().BoolVar(&opts.AcceptanceHeadless, "acceptance-headless", false, "Run isolated native acceptance without desktop UI")
	if err := cmd.Flags().MarkHidden("acceptance-headless"); err != nil {
		panic(err)
	}
	admin := &cobra.Command{Use: "execution", Short: "Locally stop or reset Desktop execution admission"}
	for _, action := range []string{"stop", "reset"} {
		action := action
		admin.AddCommand(&cobra.Command{Use: action, Args: cobra.NoArgs, Short: action + " local execution VMs", RunE: func(cmd *cobra.Command, _ []string) error {
			if opts.Support == "" || !filepath.IsAbs(opts.Support) {
				return fmt.Errorf("execution administration requires absolute --support-dir")
			}
			return executionAdmin(cmd.Context(), cmd.OutOrStdout(), opts.Support, action)
		}})
	}
	cmd.AddCommand(admin)
	return cmd
}

type desktopOptions struct {
	WithoutGraphiti    bool
	Execution          bool
	AcceptanceHeadless bool
	Support, Resources string
}
type desktopOptionsKey struct{}

func validateDesktopOptions(o desktopOptions) error {
	if o.AcceptanceHeadless && (!o.Execution || o.Support == "" || o.Resources == "") {
		return fmt.Errorf("--acceptance-headless requires --execution-vm and explicit private support/resources directories")
	}

	if o.WithoutGraphiti && o.Support == "" {
		return fmt.Errorf("--without-graphiti requires an isolated --support-dir")
	}
	if o.Execution && o.Support == "" {
		return fmt.Errorf("--execution-vm requires an isolated --support-dir")
	}
	if o.Support != "" && (!filepath.IsAbs(o.Support) || filepath.Clean(o.Support) == string(filepath.Separator)) {
		return fmt.Errorf("--support-dir must be an absolute private directory")
	}
	if o.Resources != "" && !filepath.IsAbs(o.Resources) {
		return fmt.Errorf("--resources-dir must be absolute")
	}
	return nil
}
func executionAdmin(ctx context.Context, out io.Writer, support, action string) error {
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(support, "execution-admin.sock"))
	}}
	defer transport.CloseIdleConnections()
	c := &http.Client{Transport: transport, Timeout: 30 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://local/"+action, nil)
	if err != nil {
		return err
	}
	response, err := c.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 4096))
	if err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("Desktop execution: %s", data)
	}
	_, err = fmt.Fprintln(out, string(data))
	return err
}
