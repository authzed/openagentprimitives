package toolcall

import (
	"context"
	"errors"
	"io"
	"math"
	"testing"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/platform/artifactstore"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds"
	"github.com/stretchr/testify/require"
)

type countedHydrateSource struct {
	remaining, read int64
	closed          bool
}

func (s *countedHydrateSource) Read(p []byte) (int, error) {
	if s.remaining == 0 {
		return 0, io.EOF
	}
	// A logical TiB source is safe even against the old unbounded implementation:
	// stop the fixture at 64 actual bytes rather than allocating its whole size.
	if s.read >= 64 {
		return 0, errors.New("fixture source read exceeded 64 bytes")
	}
	n := int(min(int64(len(p)), s.remaining, 64-s.read))
	clear(p[:n])
	s.remaining -= int64(n)
	s.read += int64(n)
	return n, nil
}
func (s *countedHydrateSource) Close() error { s.closed = true; return nil }

type hydrateSourceStore struct {
	artifactstore.Store
	source *countedHydrateSource
	gets   int
}

func (s *hydrateSourceStore) Get(context.Context, artifactstore.Ref) (io.ReadCloser, error) {
	s.gets++
	return s.source, nil
}

type recordingHydrateTransfer struct {
	transferRuntime
	paths []string
	data  [][]byte
}

func (t *recordingHydrateTransfer) PutFile(_ context.Context, _ sandboxkinds.Handle, p string, b []byte) error {
	t.paths = append(t.paths, p)
	t.data = append(t.data, b)
	return nil
}

type boundedHydrateTransfer struct {
	*recordingHydrateTransfer
	limit int64
}

func (t boundedHydrateTransfer) MaxBufferedFileBytes(sandboxkinds.Handle) int64 { return t.limit }

func TestNativeHydrateStopsAtBufferedLimitPlusOne(t *testing.T) {
	source := &countedHydrateSource{remaining: 1 << 40}
	store := &hydrateSourceStore{source: source}
	r := &Reconciler{Store: store}
	ft := boundedHydrateTransfer{&recordingHydrateTransfer{}, 4}
	e := r.hydrateInputsNative(context.Background(), ft, sandboxkinds.Handle{}, "/work/in/call", []api.InputArtifact{{Path: "input", ArtifactRef: "fixture://large"}})
	require.ErrorContains(t, e, "buffered file limit")
	require.Equal(t, int64(5), source.read)
	require.True(t, source.closed)
	require.Empty(t, ft.paths, "oversized source must never reach PutFile")
}
func TestNativeHydrateRejectsInvalidBufferedLimits(t *testing.T) {
	for _, limit := range []int64{0, -1, math.MaxInt64} {
		t.Run(stringLimit(limit), func(t *testing.T) {
			source := &countedHydrateSource{remaining: 1 << 40}
			store := &hydrateSourceStore{source: source}
			r := &Reconciler{Store: store}
			ft := boundedHydrateTransfer{&recordingHydrateTransfer{}, limit}
			e := r.hydrateInputsNative(context.Background(), ft, sandboxkinds.Handle{}, "/work/in/call", []api.InputArtifact{{Path: "input", ArtifactRef: "fixture://large"}})
			require.ErrorContains(t, e, "buffered file limit")
			require.Zero(t, store.gets)
			require.Zero(t, source.read)
			require.Empty(t, ft.paths)
		})
	}
}
func stringLimit(n int64) string {
	if n == 0 {
		return "zero"
	}
	if n < 0 {
		return "negative"
	}
	return "overflow"
}
func TestNativeHydrateValidAndExistingUnrestrictedPaths(t *testing.T) {
	for _, bounded := range []bool{true, false} {
		t.Run(map[bool]string{true: "bounded exact limit", false: "existing native backend"}[bounded], func(t *testing.T) {
			size := int64(9)
			if bounded {
				size = 4
			}
			source := &countedHydrateSource{remaining: size}
			r := &Reconciler{Store: &hydrateSourceStore{source: source}}
			recorded := &recordingHydrateTransfer{}
			var ft sandboxkinds.FileTransferer = recorded
			if bounded {
				ft = boundedHydrateTransfer{recorded, 4}
			}
			e := r.hydrateInputsNative(context.Background(), ft, sandboxkinds.Handle{}, "/work/in/call", []api.InputArtifact{{Path: "input", ArtifactRef: "fixture://valid"}})
			require.NoError(t, e)
			require.Equal(t, []string{"/work/in/call/input"}, recorded.paths)
			require.Len(t, recorded.data, 1)
			require.Len(t, recorded.data[0], int(size))
			require.True(t, source.closed)
		})
	}
}
