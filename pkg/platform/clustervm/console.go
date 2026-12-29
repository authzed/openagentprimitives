package clustervm

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/gorilla/websocket"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/rest"
	kubewebsocket "k8s.io/client-go/transport/websocket"
)

const consoleProtocol = "plain.kubevirt.io"
const consoleMessageLimit = 1<<20 + 6

// OpenConsole connects to one KubeVirt VMI's serial console using the same
// Kubernetes authentication as config. It is a byte transport only: the caller
// must bind the observed VMI UID and guest protocol to the frozen attempt before
// sending any tool data. A lost connection must never trigger automatic replay.
func OpenConsole(ctx context.Context, config *rest.Config, namespace, name string) (io.ReadWriteCloser, error) {
	if config == nil || len(validation.IsDNS1123Label(namespace)) != 0 || len(validation.IsDNS1123Label(name)) != 0 {
		return nil, fmt.Errorf("invalid cluster VM console target")
	}
	u, err := url.Parse(config.Host)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || config.TLSClientConfig.Insecure {
		return nil, fmt.Errorf("cluster VM console requires a verified Kubernetes HTTPS endpoint")
	}
	u.Path = strings.TrimSuffix(u.Path, "/") + "/apis/subresources.kubevirt.io/v1/namespaces/" + namespace + "/virtualmachineinstances/" + name + "/console"
	u.RawPath = ""
	rt, holder, err := kubewebsocket.RoundTripperFor(config)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	ws, err := kubewebsocket.Negotiate(rt, holder, req, consoleProtocol)
	if err != nil {
		return nil, err
	}
	ws.SetReadLimit(consoleMessageLimit)
	connCtx, cancel := context.WithCancel(ctx)
	conn := &consoleConn{ws: ws, cancel: cancel}
	context.AfterFunc(connCtx, func() { _ = conn.Close() })
	return conn, nil
}

// consoleConn joins binary WebSocket messages into one duplex byte stream.
// Gorilla allows one concurrent reader and writer; writes are serialized here.
type consoleConn struct {
	ws      *websocket.Conn
	cancel  context.CancelFunc
	reader  io.Reader
	writeMu sync.Mutex
	closeMu sync.Once
}

func (c *consoleConn) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		if c.reader == nil {
			kind, reader, err := c.ws.NextReader()
			if err != nil {
				return 0, err
			}
			if kind != websocket.BinaryMessage {
				_ = c.Close()
				return 0, fmt.Errorf("cluster VM console sent a nonbinary message")
			}
			c.reader = reader
		}
		n, err := c.reader.Read(p)
		if err == io.EOF {
			c.reader = nil
			if n > 0 {
				return n, nil
			}
			continue
		}
		return n, err
	}
}

func (c *consoleConn) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(p) > consoleMessageLimit {
		return 0, fmt.Errorf("cluster VM console write exceeds message limit")
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	w, err := c.ws.NextWriter(websocket.BinaryMessage)
	if err != nil {
		return 0, err
	}
	n, writeErr := w.Write(p)
	closeErr := w.Close()
	if writeErr != nil {
		return n, writeErr
	}
	if n != len(p) {
		return n, io.ErrShortWrite
	}
	return n, closeErr
}

func (c *consoleConn) Close() error {
	var err error
	c.closeMu.Do(func() {
		c.cancel()
		err = c.ws.Close()
	})
	return err
}
