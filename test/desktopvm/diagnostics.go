//go:build desktopvm && darwin && arm64 && cgo

package desktopvm

import (
	"bytes"
	"io"
	"regexp"
	"strings"
)

var sensitiveDiagnostic = regexp.MustCompile(`(?i)authorization|token|secret|password|api[_-]?key|signature|credential|private.?key|https?://`)

type diagnosticWriter struct {
	out                    io.Writer
	remaining              int
	pending                []byte
	overflow, privateBlock bool
	truncated              bool
}

func newDiagnosticWriter(out io.Writer, limit int) *diagnosticWriter {
	return &diagnosticWriter{out: out, remaining: limit}
}
func (w *diagnosticWriter) line() error {
	line := string(w.pending)
	w.pending = w.pending[:0]
	if strings.Contains(line, "-----BEGIN ") {
		w.privateBlock = true
	}
	masked := w.privateBlock || sensitiveDiagnostic.MatchString(line)
	if strings.Contains(line, "-----END ") {
		w.privateBlock = false
	}
	if w.overflow {
		line = "[oversized diagnostic line omitted]"
	} else if masked {
		line = "[REDACTED diagnostic line]"
	}
	w.overflow = false
	if w.remaining <= 0 {
		w.truncated = true
		return nil
	}
	line += "\n"
	if len(line) > w.remaining {
		w.truncated = true
		line = line[:w.remaining]
	}
	n, err := io.WriteString(w.out, line)
	w.remaining -= n
	return err
}
func (w *diagnosticWriter) Write(p []byte) (int, error) {
	for _, b := range p {
		if b == '\n' {
			if err := w.line(); err != nil {
				return 0, err
			}
			continue
		}
		if len(w.pending) < 8192 && !w.overflow {
			w.pending = append(w.pending, b)
		} else {
			w.overflow = true
		}
	}
	return len(p), nil
}
func (w *diagnosticWriter) Close() error {
	if len(w.pending) > 0 || w.overflow {
		return w.line()
	}
	return nil
}

var diagnosticURL = regexp.MustCompile(`https?://[^\s"<>]+`)

func invocationDiagnostic(text string, limit int) string {
	// Remove complete URLs (including signed query parameters) before applying
	// the existing conservative credential/PEM-line filter. Keep useful errno.
	text = diagnosticURL.ReplaceAllString(text, "[URL omitted]")
	var out bytes.Buffer
	w := newDiagnosticWriter(&out, limit)
	_, _ = w.Write([]byte(text))
	_ = w.Close()
	return strings.TrimSuffix(out.String(), "\n")
}
