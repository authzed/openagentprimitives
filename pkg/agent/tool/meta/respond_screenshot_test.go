package meta_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/platform/artifacts"
)

// screenshotRender is a Ready render owned by owner and marked as the redacted
// page screenshot taken for an approval request.
func screenshotRender(name, owner string) *spiceboxv1alpha1.ArtifactRender {
	cr := childRender(name, owner, spiceboxv1alpha1.ArtifactRenderPhaseReady)
	if owner == parentName {
		cr.OwnerReferences[0].UID = parentUID
	}
	artifacts.MarkInteractionScreenshot(cr, "req-1")
	return cr
}

// An approval screenshot shows the signed-in page and is meant only for the
// people who can decide its request. respond_to_user must refuse to attach it
// whether it is named directly or through a delegation that returned it, and
// publish nothing.
func TestRespond_RejectsInteractionScreenshotAttachment(t *testing.T) {
	cases := []struct {
		name   string
		objs   []client.Object
		handle string
	}{
		{
			name:   "own screenshot render: refused, nothing published",
			objs:   []client.Object{screenshotRender("ar-demo-parent-shot-1", parentName)},
			handle: "ar-demo-parent-shot-1",
		},
		{
			name: "screenshot returned by a delegated child: refused, nothing published",
			objs: []client.Object{
				succeededDelegation(parentName, "ar-child-shot-1"),
				screenshotRender("ar-child-shot-1", childName),
			},
			handle: delegation + "/ar-child-shot-1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tl, publishes, _ := respondWith(t, tc.objs...)
			res := respondAttaching(t, tl, tc.handle)
			assert.True(t, res.IsError, "attaching an approval screenshot must be refused: %s", res.Content)
			assert.Contains(t, res.Content, "private to that request's approvers")
			assert.Zero(t, *publishes, "nothing may be published when an attachment is an approval screenshot")
		})
	}
}
