package agentsession

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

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
