package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Shared by the source-only regression and the explicitly gated native fixture.
const holdGuestMarker = "oap-native-sessionhold-dispatched-v1\n"
const holdGuestCommand = `set -eu
trap '' TERM INT HUP
printf 'oap-native-sessionhold-dispatched-v1\n'
while :; do :; done
`

// holdReadTap recognizes only the fixed stdout marker across read boundaries.
// It never changes bytes, retains arbitrary output, or sees host-side grants.
type holdReadTap struct {
	io.ReadWriteCloser
	mu          sync.Mutex
	header      [6]byte
	headerN     int
	remaining   uint32
	operation   byte
	invalid     bool
	tail        []byte
	observed    time.Time
	read, write holdIOProgress
}

func (r *holdReadTap) Read(p []byte) (int, error) {
	r.mu.Lock()
	r.read.begin()
	r.mu.Unlock()
	n, err := r.ReadWriteCloser.Read(p)
	errorText := ""
	if err != nil {
		errorText = holdDiagnostic(err.Error())
	}
	r.mu.Lock()
	r.read.returned(p[:n], errorText)
	defer r.mu.Unlock()
	// vmguest/protocol.go pins v1 six-byte headers, stdout opcode 4 and
	// MaxFrame=1MiB. Observe payload bytes ONLY in that frame type. No complete
	// frame/output is retained: six header bytes and <one marker prefix suffice.
	for _, v := range p[:n] {
		if r.invalid || !r.observed.IsZero() {
			break
		}
		if r.remaining == 0 {
			r.header[r.headerN] = v
			r.headerN++
			if r.headerN < 6 {
				continue
			}
			r.headerN = 0
			r.operation = r.header[1]
			r.remaining = binary.BigEndian.Uint32(r.header[2:])
			if r.header[0] != 1 || r.operation < 1 || r.operation > 15 || r.remaining > 1<<20 {
				r.invalid = true
				r.tail = nil
			}
			continue
		}
		r.remaining--
		if r.operation != 4 {
			continue
		}
		r.tail = append(r.tail, v)
		for len(r.tail) > 0 && !bytes.HasPrefix([]byte(holdGuestMarker), r.tail) {
			r.tail = r.tail[1:]
		}
		if len(r.tail) == len(holdGuestMarker) {
			r.observed = time.Now()
			r.tail = nil
		}
	}
	return n, err
}
func (r *holdReadTap) at() time.Time { r.mu.Lock(); defer r.mu.Unlock(); return r.observed }

type holdTapInput struct{ io.Reader }

func (r holdTapInput) Write(p []byte) (int, error) { return len(p), nil }
func (r holdTapInput) Close() error                { return nil }

func TestNativeSessionHoldReadTapPreservesFragmentedGuestBytes(t *testing.T) {
	payload := holdTestFrame(12, bytes.Repeat([]byte{'x'}, 1000))
	payload = append(payload, holdTestFrame(4, []byte(holdGuestMarker[:11]))...)
	payload = append(payload, holdTestFrame(4, []byte(holdGuestMarker[11:]))...)
	payload = append(payload, holdTestFrame(6, []byte("0"))...)
	tap := &holdReadTap{ReadWriteCloser: holdTapInput{bytes.NewReader(payload)}}
	var got bytes.Buffer
	b := make([]byte, 3)
	for {
		n, err := tap.Read(b)
		got.Write(b[:n])
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
	}
	require.Equal(t, payload, got.Bytes())
	require.False(t, tap.at().IsZero())
	require.Empty(t, tap.tail)
}
func TestNativeSessionHoldReadTapDoesNotInventDispatch(t *testing.T) {
	tap := &holdReadTap{ReadWriteCloser: holdTapInput{bytes.NewReader(holdTestFrame(5, bytes.Repeat([]byte{'x'}, 10000)))}}
	_, err := io.Copy(io.Discard, tap)
	require.NoError(t, err)
	require.True(t, tap.at().IsZero())
	require.Less(t, len(tap.tail), len(holdGuestMarker))
}

func holdTestFrame(op byte, p []byte) []byte {
	h := make([]byte, 6)
	h[0] = 1
	h[1] = op
	binary.BigEndian.PutUint32(h[2:], uint32(len(p)))
	return append(h, p...)
}
func TestNativeSessionHoldReadTapRejectsMarkerInErrorOrFileData(t *testing.T) {
	for _, op := range []byte{1, 5, 6, 10, 12} {
		t.Run(string(rune('a'+op)), func(t *testing.T) {
			tap := &holdReadTap{ReadWriteCloser: holdTapInput{bytes.NewReader(holdTestFrame(op, []byte(holdGuestMarker)))}}
			_, err := io.Copy(io.Discard, tap)
			require.NoError(t, err)
			require.True(t, tap.at().IsZero(), "marker outside actual stdout must not qualify")
		})
	}
}

func TestNativeSessionHoldReadTapRejectsInvalidFrameHeaders(t *testing.T) {
	for _, header := range [][]byte{{2, 4, 0, 0, 0, 1}, {1, 4, 0, 16, 0, 1}, {1, 16, 0, 0, 0, 1}} {
		input := append(append([]byte(nil), header...), []byte(holdGuestMarker)...)
		tap := &holdReadTap{ReadWriteCloser: holdTapInput{bytes.NewReader(input)}}
		got, err := io.ReadAll(tap)
		require.NoError(t, err)
		require.Equal(t, input, got)
		require.True(t, tap.at().IsZero())
		require.True(t, tap.invalid)
	}
}

func holdPreflightEnv(values map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) { v, ok := values[key]; return v, ok }
}
func holdConfiguredEnv() map[string]string {
	return map[string]string{"OAP_NATIVE_SESSIONHOLD": "1", "OAP_SESSIONHOLD_SPICEDB": "/private/tmp/reviewed-spicedb", "OAP_SESSIONHOLD_SPICEDB_SHA256": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", "KUBEBUILDER_ASSETS": holdTestEnvtestAssets}
}
func TestNativeSessionHoldPreflightRejectsAmbientEnvtestSelection(t *testing.T) {
	for _, value := range []string{"true", "TRUE", "tRuE"} {
		t.Run(value, func(t *testing.T) {
			values := holdConfiguredEnv()
			values["USE_EXISTING_CLUSTER"] = value
			_, enabled, err := holdNativePreflight(holdPreflightEnv(values))
			require.ErrorContains(t, err, "USE_EXISTING_CLUSTER")
			require.False(t, enabled)
		})
	}
	for _, key := range []string{"TEST_ASSET_KUBE_APISERVER", "TEST_ASSET_ETCD", "TEST_ASSET_KUBECTL"} {
		for _, value := range []string{"", "/ambient/executable"} {
			t.Run(key+value, func(t *testing.T) {
				values := holdConfiguredEnv()
				values[key] = value
				_, enabled, err := holdNativePreflight(holdPreflightEnv(values))
				require.ErrorContains(t, err, key)
				require.False(t, enabled)
			})
		}
	}
}
func TestNativeSessionHoldPreflightRequiresCompleteExplicitOptIn(t *testing.T) {
	for _, values := range []map[string]string{nil, {"KUBEBUILDER_ASSETS": holdTestEnvtestAssets}, {"KUBEBUILDER_ASSETS": "/other/integration-assets"}} {
		_, enabled, err := holdNativePreflight(holdPreflightEnv(values))
		require.NoError(t, err)
		require.False(t, enabled)
	}
	keys := []string{"OAP_NATIVE_SESSIONHOLD", "OAP_SESSIONHOLD_SPICEDB", "OAP_SESSIONHOLD_SPICEDB_SHA256"}
	for mask := 1; mask < 7; mask++ {
		values := holdConfiguredEnv()
		for i, key := range keys {
			if mask&(1<<i) == 0 {
				delete(values, key)
			}
		}
		_, enabled, err := holdNativePreflight(holdPreflightEnv(values))
		require.Error(t, err, "partial dedicated input mask %d", mask)
		require.False(t, enabled)
	}
	for _, value := range []string{"", "0", "true", "yes", " 1", "1 "} {
		values := holdConfiguredEnv()
		values[keys[0]] = value
		_, enabled, err := holdNativePreflight(holdPreflightEnv(values))
		require.ErrorContains(t, err, "OAP_NATIVE_SESSIONHOLD")
		require.False(t, enabled)
	}
}
func TestNativeSessionHoldPreflightRejectsMalformedRequiredInputs(t *testing.T) {
	for _, test := range []struct{ key, value string }{
		{"OAP_SESSIONHOLD_SPICEDB", ""}, {"OAP_SESSIONHOLD_SPICEDB", "relative/spicedb"},
		{"OAP_SESSIONHOLD_SPICEDB_SHA256", ""}, {"OAP_SESSIONHOLD_SPICEDB_SHA256", "abcd"},
		{"OAP_SESSIONHOLD_SPICEDB_SHA256", "zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"},
		{"KUBEBUILDER_ASSETS", ""}, {"KUBEBUILDER_ASSETS", "relative/assets"}, {"KUBEBUILDER_ASSETS", "/"}, {"KUBEBUILDER_ASSETS", "/reviewed/../assets"},
	} {
		t.Run(test.key+test.value, func(t *testing.T) {
			values := holdConfiguredEnv()
			values[test.key] = test.value
			_, enabled, err := holdNativePreflight(holdPreflightEnv(values))
			require.ErrorContains(t, err, test.key)
			require.False(t, enabled)
		})
	}
	values := holdConfiguredEnv()
	delete(values, "KUBEBUILDER_ASSETS")
	_, enabled, err := holdNativePreflight(holdPreflightEnv(values))
	require.ErrorContains(t, err, "KUBEBUILDER_ASSETS")
	require.False(t, enabled)
}
func TestNativeSessionHoldPreflightAcceptsOwnedCompleteConfiguration(t *testing.T) {
	for _, existing := range []string{"", "false", "FALSE"} {
		values := holdConfiguredEnv()
		values["USE_EXISTING_CLUSTER"] = existing
		inputs, enabled, err := holdNativePreflight(holdPreflightEnv(values))
		require.NoError(t, err)
		require.True(t, enabled)
		require.Equal(t, values["OAP_SESSIONHOLD_SPICEDB"], inputs.SpiceDBBinary)
		require.Equal(t, values["OAP_SESSIONHOLD_SPICEDB_SHA256"], inputs.SpiceDBSHA256)
		require.Equal(t, values["KUBEBUILDER_ASSETS"], inputs.EnvtestAssets)
	}
}

const holdTestEnvtestAssets = "/private/tmp/reviewed-envtest"

type holdNativeInputs struct{ SpiceDBBinary, SpiceDBSHA256, EnvtestAssets string }

// holdNativePreflight reads without mutating process environment. General
// envtest assets alone are not native opt-in; any dedicated input, including
// an explicitly empty one, requires a complete, explicit native configuration.
func holdNativePreflight(lookup func(string) (string, bool)) (holdNativeInputs, bool, error) {
	opt, optPresent := lookup("OAP_NATIVE_SESSIONHOLD")
	binary, binaryPresent := lookup("OAP_SESSIONHOLD_SPICEDB")
	pin, pinPresent := lookup("OAP_SESSIONHOLD_SPICEDB_SHA256")
	bundlePresent := false
	for _, key := range []string{"OAP_NATIVE_SESSIONHOLD_EXECUTION_DIR", "OAP_NATIVE_SESSIONHOLD_WORKER_SHA256", "OAP_NATIVE_SESSIONHOLD_IMAGE_SHA256", "OAP_NATIVE_SESSIONHOLD_CATALOG_SHA256"} {
		if _, present := lookup(key); present {
			bundlePresent = true
		}
	}
	if !optPresent && !binaryPresent && !pinPresent && !bundlePresent {
		return holdNativeInputs{}, false, nil
	}
	reject := func(message string) (holdNativeInputs, bool, error) {
		return holdNativeInputs{}, false, fmt.Errorf("native SessionHold preflight: %s", message)
	}
	if !optPresent || opt != "1" {
		return reject("OAP_NATIVE_SESSIONHOLD must be explicitly 1 when dedicated native inputs are supplied")
	}
	if !binaryPresent || !filepath.IsAbs(binary) {
		return reject("OAP_SESSIONHOLD_SPICEDB requires an absolute reviewed binary path")
	}
	decoded, err := hex.DecodeString(pin)
	if !pinPresent || err != nil || len(decoded) != sha256.Size {
		return reject("OAP_SESSIONHOLD_SPICEDB_SHA256 requires a complete SHA256 pin")
	}
	existing, _ := lookup("USE_EXISTING_CLUSTER")
	if strings.EqualFold(existing, "true") {
		return reject("USE_EXISTING_CLUSTER selects an ambient cluster and is forbidden")
	}
	// envtest uses LookupEnv for these, so even an empty override is unsafe.
	for _, key := range []string{"TEST_ASSET_KUBE_APISERVER", "TEST_ASSET_ETCD", "TEST_ASSET_KUBECTL"} {
		if _, present := lookup(key); present {
			return reject(key + " overrides the pinned owned envtest assets and is forbidden")
		}
	}
	assets, present := lookup("KUBEBUILDER_ASSETS")
	if !present || !filepath.IsAbs(assets) || filepath.Clean(assets) != assets || assets == string(filepath.Separator) {
		return reject("KUBEBUILDER_ASSETS requires an explicit absolute clean asset directory")
	}
	return holdNativeInputs{SpiceDBBinary: binary, SpiceDBSHA256: pin, EnvtestAssets: assets}, true, nil
}

func TestNativeSessionHoldPreflightRecognizesDiagnosticIntent(t *testing.T) {
	for _, key := range []string{"OAP_NATIVE_SESSIONHOLD_EXECUTION_DIR", "OAP_NATIVE_SESSIONHOLD_WORKER_SHA256", "OAP_NATIVE_SESSIONHOLD_IMAGE_SHA256", "OAP_NATIVE_SESSIONHOLD_CATALOG_SHA256"} {
		for _, value := range []string{"", "malformed"} {
			t.Run(key+value, func(t *testing.T) {
				_, enabled, err := holdNativePreflight(holdPreflightEnv(map[string]string{key: value}))
				require.Error(t, err)
				require.False(t, enabled)
			})
		}
	}
}
