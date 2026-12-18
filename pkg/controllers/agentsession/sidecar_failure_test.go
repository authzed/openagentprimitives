package agentsession

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// timeoutNetError is a net.Error that reports Timeout, standing in for a dial,
// TLS-handshake or Client.Timeout failure.
type timeoutNetError struct{}

func (timeoutNetError) Error() string   { return "i/o timeout" }
func (timeoutNetError) Timeout() bool   { return true }
func (timeoutNetError) Temporary() bool { return true }

func TestIsTransientSidecarError(t *testing.T) {
	blip := apierrors.NewServiceUnavailable("apiserver blip")
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"wrapped 503: transient", fmt.Errorf("create sidecar secret %q: %w", "x", blip), true},
		{"429: transient", apierrors.NewTooManyRequests("slow down", 1), true},
		{"conflict: transient", apierrors.NewConflict(schema.GroupResource{Resource: "secrets"}, "x", assert.AnError), true},
		{"deadline exceeded: transient", fmt.Errorf("get pod: %w", context.DeadlineExceeded), true},
		{
			"client-side timeout (url.Error wrapping a timeout net.Error): transient",
			fmt.Errorf("get pod: %w", &url.Error{Op: "Get", URL: "https://apiserver/api/v1/pods/x", Err: timeoutNetError{}}),
			true,
		},
		{
			"http2 connection lost: transient",
			fmt.Errorf("update secret: %w", errors.New("http2: client connection lost")),
			true,
		},
		{
			"timed-out federation mint at the issuer: transient",
			fmt.Errorf("resolve minted credential for sidecar %q: federated x mint: idjag: leg 1 token-exchange: POST https://idp/token: %w",
				"x", &url.Error{Op: "Post", URL: "https://idp/token", Err: timeoutNetError{}}),
			true,
		},
		{
			"issuer refused the mint (status 401): not transient",
			fmt.Errorf("resolve minted credential for sidecar %q: githubApp ns/x mint: %w", "x",
				errors.New("githubapp: access_tokens exchange for installation 1: status 401")),
			false,
		},
		{"internal error (a failing admission webhook): not transient", apierrors.NewInternalError(assert.AnError), false},
		{
			"unexpected server error: not transient",
			apierrors.NewGenericServerResponse(500, "create", schema.GroupResource{Resource: "secrets"}, "x", "webhook failed", 0, true),
			false,
		},
		{"not found: not transient", apierrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, "x"), false},
		{"invalid: not transient", apierrors.NewInvalid(schema.GroupKind{Kind: "Pod"}, "x", nil), false},
		{"forbidden: not transient", apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "x", assert.AnError), false},
		{"plain error (revoked credential): not transient", fmt.Errorf("sidecar %q credential has been revoked", "x"), false},
		{
			"indeterminate use_token check wrapping a 503: not transient, it fails closed",
			&sidecarTokenAuthzUnavailableError{err: fmt.Errorf("check errored: %w", blip)},
			false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isTransientSidecarError(tc.err))
		})
	}
}
