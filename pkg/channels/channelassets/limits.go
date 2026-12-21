package channelassets

import (
	"errors"
	"fmt"
	"io"

	"github.com/dustin/go-humanize"
)

// MaxArtifactBytes is the absolute ceiling on one artifact, input or output,
// whatever its renderer allows. The operator enforces it on upload and render,
// and webd and the runner when they fetch the rendered bytes back, so an
// artifact the operator accepted is never one a reader cannot load. Fixed on
// purpose: raising it on one side only would break the other.
const MaxArtifactBytes int64 = 10 << 20 // 10 MiB

// MaxWidgetBytes is the ceiling on an MCP-UI widget page. It sits here rather
// than in the mcpui renderer because the runner must check it before uploading
// and must not import (and so register) that renderer.
const MaxWidgetBytes int64 = 5 << 20 // 5 MiB

// ErrTooLarge marks content refused for exceeding a size limit.
var ErrTooLarge = errors.New("content too large")

// ReadAtMost reads r to EOF, or returns ErrTooLarge once it yields more than
// limit bytes. It never returns a partial result: a truncated artifact looks
// like a whole one to whatever displays it.
func ReadAtMost(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%w: more than the %s limit", ErrTooLarge, humanize.IBytes(uint64(limit)))
	}
	return b, nil
}
