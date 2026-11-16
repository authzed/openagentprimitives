//go:build darwin && arm64

package desktopcmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// runAcceptanceLifecycle uses the real Desktop bring-up and bounded shutdown.
// Readiness is emitted only after installation and execution trust are ready;
// shutdown uncertainty is an error and never causes ownership files to be erased.
func runAcceptanceLifecycle(ctx context.Context, out io.Writer, bringUp func() error, shutdown func(context.Context) error) (result error) {
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), quitShutdownTimeout)
		defer cancel()
		result = errors.Join(result, shutdown(stopCtx))
	}()
	if err := bringUp(); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(out, "desktop acceptance ready"); err != nil {
		return err
	}
	<-ctx.Done()
	return nil
}

func acceptanceDirectories(support, resources, defaultSupport string) (string, error) {
	canonical := func(path string) (string, error) {
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			return "", err
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return "", err
		}
		if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
			return "", fmt.Errorf("acceptance directory must be private: %s", path)
		}
		return resolved, nil
	}
	a, err := canonical(support)
	if err != nil {
		return "", err
	}
	b, err := canonical(resources)
	if err != nil {
		return "", err
	}
	d, err := filepath.EvalSymlinks(defaultSupport)
	if os.IsNotExist(err) {
		d = filepath.Clean(defaultSupport)
	} else if err != nil {
		return "", err
	}
	overlaps := func(x, y string) bool {
		return x == y || strings.HasPrefix(x, y+string(filepath.Separator)) || strings.HasPrefix(y, x+string(filepath.Separator))
	}
	if overlaps(a, d) || overlaps(b, d) || overlaps(a, b) {
		return "", fmt.Errorf("acceptance paths must not overlap each other or persistent Desktop")
	}
	return b, nil
}
