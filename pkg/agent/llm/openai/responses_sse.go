package openai

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/ssestream"
)

// The SDK's default SSE decoder emits a frame for a blank line even when the
// frame contains only a heartbeat comment. Its JSON decoder then reports
// "unexpected end of JSON input". Keep this decoder scoped to Responses calls.
const responsesSSEContentType = "application/x-oap-responses-events"
const maxResponsesSSEBytes int64 = 64 << 20

func init() {
	ssestream.RegisterDecoder(responsesSSEContentType, func(body io.ReadCloser) ssestream.Decoder {
		scanner := bufio.NewScanner(body)
		scanner.Buffer(make([]byte, 64<<10), 16<<20)
		return &responsesSSEDecoder{body: body, scanner: scanner}
	})
}

func responsesSSEOption() option.RequestOption {
	return option.WithMiddleware(func(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
		response, err := next(req)
		if err == nil && response != nil && strings.HasPrefix(strings.ToLower(response.Header.Get("Content-Type")), "text/event-stream") {
			response.Header.Set("Content-Type", responsesSSEContentType)
		}
		return response, err
	})
}

type responsesSSEDecoder struct {
	body    io.ReadCloser
	scanner *bufio.Scanner
	event   ssestream.Event
	err     error
	done    bool
	bytes   int64
}

func (d *responsesSSEDecoder) Event() ssestream.Event { return d.event }
func (d *responsesSSEDecoder) Err() error             { return d.err }
func (d *responsesSSEDecoder) Close() error           { return d.body.Close() }

func (d *responsesSSEDecoder) Next() bool {
	if d.done || d.err != nil {
		return false
	}
	var eventType string
	var data bytes.Buffer
	for d.scanner.Scan() {
		line := d.scanner.Bytes()
		d.bytes += int64(len(line)) + 1
		if d.bytes > maxResponsesSSEBytes {
			d.err = fmt.Errorf("Responses SSE stream exceeds limit")
			return false
		}
		if len(line) == 0 {
			if data.Len() == 0 {
				eventType = ""
				continue
			}
			d.event = ssestream.Event{Type: eventType, Data: bytes.Clone(data.Bytes())}
			return true
		}
		name, value, _ := bytes.Cut(line, []byte(":"))
		if len(value) > 0 && value[0] == ' ' {
			value = value[1:]
		}
		switch string(name) {
		case "event":
			eventType = string(value)
		case "data":
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			if len(value) == 0 {
				continue
			}
			data.Write(value)
			if data.Len() > 16<<20 {
				d.err = fmt.Errorf("Responses SSE event exceeds limit")
				return false
			}
		}
	}
	d.done = true
	if d.scanner.Err() != nil {
		d.err = d.scanner.Err()
		return false
	}
	if data.Len() > 0 {
		d.event = ssestream.Event{Type: eventType, Data: bytes.Clone(data.Bytes())}
		return true
	}
	return false
}
