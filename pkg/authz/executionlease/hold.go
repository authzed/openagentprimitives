package executionlease

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ReleaseWitness is created only AFTER an authorized Released disposition and
// unpredictable nonce have been persisted on hold status. A namespace editor
// cannot pre-create an earlier timestamp with a predictable hold-derived name.
// The API server supplies both witness and ToolCall creation timestamps; the
// operator wall clock never participates in execution admission ordering.
func ReleaseWitness(h *api.SessionHold) *corev1.ConfigMap {
	sum := sha256.Sum256([]byte(string(h.UID) + "\x00" + h.Status.ReleaseNonce))
	immutable, controller := true, true
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: h.Namespace, Name: "hold-release-" + hex.EncodeToString(sum[:20]), OwnerReferences: []metav1.OwnerReference{{APIVersion: api.SchemeBuilder.GroupVersion.String(), Kind: "SessionHold", Name: h.Name, UID: h.UID, Controller: &controller}}}, Immutable: &immutable, Data: map[string]string{"holdUID": string(h.UID), "releaseNonce": h.Status.ReleaseNonce}}
}
func ValidateReleaseWitness(h *api.SessionHold, w *corev1.ConfigMap) error {
	want := ReleaseWitness(h)
	if h.UID == "" || h.Status.ReleaseNonce == "" || w.Name != want.Name || w.Namespace != want.Namespace || w.UID == "" || w.CreationTimestamp.IsZero() || !w.DeletionTimestamp.IsZero() || w.Immutable == nil || !*w.Immutable || w.Data["holdUID"] != string(h.UID) || w.Data["releaseNonce"] != h.Status.ReleaseNonce {
		return fmt.Errorf("invalid SessionHold release witness")
	}
	if len(w.OwnerReferences) != 1 || w.OwnerReferences[0].APIVersion != want.OwnerReferences[0].APIVersion || w.OwnerReferences[0].Kind != "SessionHold" || w.OwnerReferences[0].Name != h.Name || w.OwnerReferences[0].UID != h.UID || w.OwnerReferences[0].Controller == nil || !*w.OwnerReferences[0].Controller {
		return fmt.Errorf("SessionHold release witness owner mismatch")
	}
	if h.Status.ReleaseWitnessUID != "" && (h.Status.ReleaseWitnessUID != string(w.UID) || h.Status.ReleasedAt == nil || !h.Status.ReleasedAt.Equal(&w.CreationTimestamp)) {
		return fmt.Errorf("SessionHold release witness identity changed")
	}
	return nil
}

// HoldFencesCall verifies the retained witness freshly before treating any call
// as post-release. Missing/replaced/tampered evidence denies admission even when
// status still contains a previously valid boundary. Old/ambiguous calls never
// need that read: they are already permanently fenced by the retained hold.
func HoldFencesCall(ctx context.Context, reader client.Reader, h *api.SessionHold, created metav1.Time) (bool, error) {
	if h.FencesCall(created) {
		return true, nil
	}
	var witness corev1.ConfigMap
	if err := reader.Get(ctx, client.ObjectKeyFromObject(ReleaseWitness(h)), &witness); err != nil {
		return true, err
	}
	if err := ValidateReleaseWitness(h, &witness); err != nil {
		return true, err
	}
	return false, nil
}
