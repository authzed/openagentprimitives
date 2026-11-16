package desktopvm

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// BridgeClient uses only trusted startup configuration. POST requests have no
// replay key and no GetBody, so net/http cannot transparently replay a dispatch.
// A lost exec result is always indeterminate; the broker retains its dispatch ID.
type BridgeClient struct {
	endpoint string
	client   *http.Client
}

func NewBridgeClient(endpoint string, config *tls.Config) (*BridgeClient, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Path != "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || config == nil || config.InsecureSkipVerify || len(config.Certificates) != 1 || config.RootCAs == nil {
		return nil, fmt.Errorf("invalid authenticated Desktop endpoint")
	}
	tr := &http.Transport{TLSClientConfig: config.Clone(), MaxConnsPerHost: 8, MaxIdleConnsPerHost: 8}
	return &BridgeClient{endpoint: endpoint, client: &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return fmt.Errorf("bridge redirects forbidden") }}}, nil
}
func (c *BridgeClient) Call(ctx context.Context, method string, r BridgeRequest) (BridgeResponse, error) {
	var out BridgeResponse
	payload, err := json.Marshal(r)
	if err != nil {
		return out, err
	}
	if int64(len(payload)) > bridgeRequestLimit {
		return out, fmt.Errorf("bridge request exceeds limit")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+"/"+method, io.NopCloser(bytes.NewReader(payload)))
	if err != nil {
		return out, err
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := c.client.Do(req)
	if err != nil {
		return out, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return out, fmt.Errorf("Desktop bridge refused request (%d)", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, bridgeResponseLimit+1))
	if err != nil {
		return out, err
	}
	if int64(len(data)) > bridgeResponseLimit {
		return out, fmt.Errorf("bridge response exceeds limit")
	}
	if err := strictJSON(bytes.NewReader(data), &out); err != nil {
		return out, err
	}
	if out.Error != "" {
		return out, fmt.Errorf("Desktop bridge: %s", out.Error)
	}
	return out, nil
}

// File transfers carry a bounded metadata header and raw bytes, avoiding a
// second base64-sized whole-file buffer on either side of the bridge.
func (c *BridgeClient) File(ctx context.Context, method string, r BridgeRequest, data []byte, limit int64) ([]byte, error) {
	if limit <= 0 || limit > 64<<20 || int64(len(data)) > limit {
		return nil, fmt.Errorf("invalid buffered file limit")
	}
	metadata, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	if len(metadata) > 6000 {
		return nil, fmt.Errorf("file metadata too large")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+"/"+method, io.NopCloser(bytes.NewReader(data)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-OAP-Invocation", base64.RawURLEncoding.EncodeToString(metadata))
	response, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Desktop file transfer refused (%d)", response.StatusCode)
	}
	result, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(result)) > limit {
		return nil, fmt.Errorf("Desktop file exceeds buffered limit")
	}
	return result, nil
}
