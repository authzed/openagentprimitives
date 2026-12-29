package clustervm

import (
	"context"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
)

func consoleConfig(server *httptest.Server) *rest.Config {
	return &rest.Config{Host: server.URL, BearerToken: "fixture-token", TLSClientConfig: rest.TLSClientConfig{
		CAData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}),
	}}
}

func TestConsoleUsesKubernetesAuthAndPreservesBinaryStream(t *testing.T) {
	seen := make(chan string, 1)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/apis/subresources.kubevirt.io/v1/namespaces/lab/virtualmachineinstances/vm-one/console" || r.Header.Get("Authorization") != "Bearer fixture-token" {
			http.Error(w, "unexpected console target or authorization", http.StatusForbidden)
			return
		}
		seen <- r.URL.Path
		upgrader := websocket.Upgrader{Subprotocols: []string{consoleProtocol}, CheckOrigin: func(*http.Request) bool { return true }}
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		for _, expected := range []string{"abc", "def"} {
			kind, bytes, err := ws.ReadMessage()
			if err != nil || kind != websocket.BinaryMessage || string(bytes) != expected {
				return
			}
		}
		_ = ws.WriteMessage(websocket.BinaryMessage, []byte("ab"))
		_ = ws.WriteMessage(websocket.BinaryMessage, []byte("cdef"))
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn, err := OpenConsole(ctx, consoleConfig(server), "lab", "vm-one")
	require.NoError(t, err)
	defer conn.Close()
	require.Equal(t, "/apis/subresources.kubevirt.io/v1/namespaces/lab/virtualmachineinstances/vm-one/console", <-seen)
	_, err = conn.Write([]byte("abc"))
	require.NoError(t, err)
	_, err = conn.Write([]byte("def"))
	require.NoError(t, err)
	var got [6]byte
	_, err = io.ReadFull(conn, got[:])
	require.NoError(t, err)
	require.Equal(t, "abcdef", string(got[:]))

	cancel()
	done := make(chan error, 1)
	go func() { _, e := conn.Read(make([]byte, 1)); done <- e }()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("console read ignored cancellation")
	}
}

func TestConsoleRejectsUnverifiedEndpointAndProtocol(t *testing.T) {
	_, err := OpenConsole(context.Background(), &rest.Config{Host: "http://127.0.0.1:1234"}, "lab", "vm-one")
	require.ErrorContains(t, err, "verified Kubernetes HTTPS")
	_, err = OpenConsole(context.Background(), &rest.Config{Host: "https://example.invalid"}, "bad/name", "vm-one")
	require.ErrorContains(t, err, "target")

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		ws, e := upgrader.Upgrade(w, r, nil)
		if e == nil {
			defer ws.Close()
		}
	}))
	defer server.Close()
	_, err = OpenConsole(context.Background(), consoleConfig(server), "lab", "vm-one")
	require.Error(t, err)
}
