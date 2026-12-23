package agentsession

import (
	"context"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/platform/artifacts"
	"github.com/authzed/openagentprimitives/pkg/platform/artifactstore"
)

// screenshotSweepTimeout bounds the finalizer's screenshot sweep, so a slow or
// unreachable artifact store delays finalization by at most this long.
const screenshotSweepTimeout = 30 * time.Second

// sweepInteractionScreenshots deletes every interaction screenshot stored
// under the session's prefix (artifacts.InteractionScreenshotPrefix). A
// screenshot is normally deleted by the finalizer of the ArtifactRender that
// references it, but bytes stored by an operator that crashed before it
// created the render have no render, and nothing else would ever delete them.
//
// Best-effort: a list or delete failure is logged with the session and the
// object, and the sweep moves on; it never returns an error, so it never
// blocks the session's finalizer. Deleting bytes a render still references is
// harmless here: the session is being deleted, its renders go with it, and a
// render's own delete of an already-deleted object succeeds.
func (r *Reconciler) sweepInteractionScreenshots(ctx context.Context, sess *spiceboxv1alpha1.AgentSession) {
	logger := log.FromContext(ctx).WithValues("session", sess.Namespace+"/"+sess.Name)
	if r.ArtifactStore == nil {
		logger.Info("finalize: no artifact store configured; stored interaction screenshots are not swept")
		return
	}
	sctx, cancel := context.WithTimeout(ctx, screenshotSweepTimeout)
	defer cancel()
	prefix := artifacts.InteractionScreenshotPrefix(sess.Namespace, sess.Name)
	deleted, failed := 0, 0
	cont := ""
	for {
		items, next, err := r.ArtifactStore.List(sctx, artifactstore.ListOpts{Prefix: prefix, Continue: cont})
		if err != nil {
			logger.Info("finalize: listing stored interaction screenshots failed (best-effort); any left are orphaned",
				"prefix", prefix, "deleted", deleted, "err", err.Error())
			return
		}
		for _, it := range items {
			if err := r.ArtifactStore.Delete(sctx, it.Ref); err != nil {
				failed++
				logger.Info("finalize: deleting a stored interaction screenshot failed (best-effort); it is orphaned",
					"key", it.Key, "err", err.Error())
				continue
			}
			deleted++
		}
		if next == "" {
			break
		}
		cont = next
	}
	if deleted > 0 || failed > 0 {
		logger.Info("finalize: swept stored interaction screenshots", "prefix", prefix, "deleted", deleted, "failed", failed)
	}
}
