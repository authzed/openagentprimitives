package desktopvm

import (
	"context"
	"fmt"
	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds"
	"github.com/authzed/openagentprimitives/pkg/tools/vmguest"
	"strings"
)

func (r *Runtime) MaxBufferedFileBytes(h sandboxkinds.Handle) int64 {
	if _, err := r.handle(h); err != nil {
		return 0
	}
	return min(r.config.FileBytes, vmguest.MaxBufferedFileSize)
}
func (r *Runtime) PutFile(ctx context.Context, h sandboxkinds.Handle, path string, data []byte) error {
	id, err := r.handle(h)
	if err != nil {
		return err
	}
	path, err = desktopGuestPath(path)
	if err != nil {
		return err
	}
	limit := r.MaxBufferedFileBytes(h)
	if limit <= 0 || int64(len(data)) > limit {
		return fmt.Errorf("Desktop buffered file limit exceeded")
	}
	_, err = r.config.Client.File(ctx, "put", host.BridgeRequest{Scope: id.Scope, Handle: id.Handle, Path: path}, data, limit)
	return err
}
func (r *Runtime) GetFile(ctx context.Context, h sandboxkinds.Handle, path string) ([]byte, error) {
	id, err := r.handle(h)
	if err != nil {
		return nil, err
	}
	path, err = desktopGuestPath(path)
	if err != nil {
		return nil, err
	}
	return r.config.Client.File(ctx, "get", host.BridgeRequest{Scope: id.Scope, Handle: id.Handle, Path: path}, nil, r.MaxBufferedFileBytes(h))
}

var _ sandboxkinds.FileTransferer = (*Runtime)(nil)
var _ sandboxkinds.FileTransferLimits = (*Runtime)(nil)

// The guest protocol is rooted at the native profile's canonical /work. Keep
// controller and tool paths in that namespace without exposing arbitrary guest
// absolute paths or cleaning away an attempted traversal.
func desktopGuestPath(path string) (string, error) {
	if strings.HasPrefix(path, "/work/") {
		path = strings.TrimPrefix(path, "/work/")
	}
	if path == "" || len(path) > 4096 || strings.HasPrefix(path, "/") || strings.ContainsAny(path, "\x00\\") {
		return "", fmt.Errorf("invalid Desktop workspace path")
	}
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == "." || part == ".." || len(part) > 255 {
			return "", fmt.Errorf("invalid Desktop workspace component")
		}
	}
	return path, nil
}
