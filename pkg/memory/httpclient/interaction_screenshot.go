package httpclient

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// PutInteractionScreenshot stores the redacted page screenshot taken for one
// of this session's interaction requests, through the operator's write-only
// /interaction-screenshot route (pkg/memory/httpsrv). The operator chooses
// where the bytes go and records them; nothing comes back, and the session
// cannot read them through this route. The caller's token must be the
// session's own.
func (c *Client) PutInteractionScreenshot(ctx context.Context, ns, session, requestRef string, png []byte) error {
	u := strings.TrimRight(c.baseURL, "/") + "/interaction-screenshot/" + url.PathEscape(ns) + "/" + url.PathEscape(session) +
		"?" + url.Values{"request": {requestRef}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(png))
	if err != nil {
		return fmt.Errorf("interaction screenshot: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "image/png")
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("interaction screenshot: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		msg, rerr := io.ReadAll(io.LimitReader(resp.Body, 512))
		if rerr != nil {
			msg = []byte("(response body unreadable: " + rerr.Error() + ")")
		}
		return fmt.Errorf("interaction screenshot: operator answered %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}
