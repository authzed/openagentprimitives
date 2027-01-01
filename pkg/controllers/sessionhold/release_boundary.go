package sessionhold

import (
	"context"
	"fmt"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;create

// ensureReleaseBoundary completes the second phase of an authorized release
// only from operator Reconcile. Human decision callers have no witness access.
// A crash after disposition but before witness/status writes leaves the hold
// released for Session behavior, but denies ALL invocation admission until this
// controller completes the boundary. Existing witnesses are never replaced.
func (r *Reconciler) ensureReleaseBoundary(ctx context.Context, h *api.SessionHold) error {
	if !h.IsReleased() {
		return fmt.Errorf("release witness requires authorized Released disposition")
	}
	if h.Status.ReleaseNonce == "" {
		prior := h.DeepCopy()
		h.Status.ReleaseNonce = uuid.NewString()
		h.Status.ReleasedAt = nil
		h.Status.ReleaseWitnessUID = ""
		if err := r.Client.Status().Patch(ctx, h, client.MergeFromWithOptions(prior, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
	}
	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
	}
	wanted := executionlease.ReleaseWitness(h)
	var witness corev1.ConfigMap
	err := reader.Get(ctx, client.ObjectKeyFromObject(wanted), &witness)
	if apierrors.IsNotFound(err) && h.Status.ReleaseWitnessUID == "" {
		witness = *wanted
		if err := r.Client.Create(ctx, &witness); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if err := executionlease.ValidateReleaseWitness(h, &witness); err != nil {
		return err
	}
	if h.Status.ReleaseWitnessUID != "" {
		return nil
	}
	prior := h.DeepCopy()
	h.Status.ReleaseWitnessUID = string(witness.UID)
	h.Status.ReleasedAt = witness.CreationTimestamp.DeepCopy()
	return r.Client.Status().Patch(ctx, h, client.MergeFromWithOptions(prior, client.MergeFromWithOptimisticLock{}))
}
