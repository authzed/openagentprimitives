package artifactrender

import (
	"context"
	"errors"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/platform/artifactstore"
)

const (
	// orphanInputAge is how long an upload may wait for its render. The runner
	// creates the render right after the upload and gives up within minutes, so
	// an hour leaves no live create to race.
	orphanInputAge = time.Hour
	// inputSweepInterval is the gap between sweeps.
	inputSweepInterval = time.Hour
)

// InputSweeper deletes uploaded render inputs that no ArtifactRender names.
//
// A runner uploads a large input before it creates the render that will own
// it. If the runner dies in between, or the create is refused, no finalizer
// will ever delete the upload. Every other input is deleted by its render's
// finalizer, so this is the only cleanup left to do. It also collects the input
// of a render finalized without ever being verified, which finalize leaves in
// place.
type InputSweeper struct {
	// Reader must be uncached: a stale NotFound would delete a live render's
	// input.
	Reader client.Reader
	Store  artifactstore.Store
}

// NeedLeaderElection keeps the sweep to one operator replica.
func (s *InputSweeper) NeedLeaderElection() bool { return true }

// Start sweeps on an interval until ctx ends. It implements manager.Runnable.
func (s *InputSweeper) Start(ctx context.Context) error {
	wait.UntilWithContext(ctx, func(ctx context.Context) {
		deleted, err := s.Sweep(ctx)
		if err != nil && ctx.Err() == nil {
			log.FromContext(ctx).Info("artifactrender input sweep incomplete; the next one retries", "deleted", deleted, "err", err.Error())
		}
	}, inputSweepInterval)
	return nil
}

// Sweep makes one pass and returns how many uploads it deleted. A failure on
// one upload is collected and does not stop the rest.
func (s *InputSweeper) Sweep(ctx context.Context) (deleted int, err error) {
	var errs []error
	opts := artifactstore.ListOpts{Prefix: artifactstore.RenderInputPrefix}
	for {
		items, next, err := s.Store.List(ctx, opts)
		if err != nil {
			return deleted, errors.Join(append(errs, fmt.Errorf("list render inputs: %w", err))...)
		}
		for _, it := range items {
			if time.Since(it.CreatedAt) < orphanInputAge {
				continue
			}
			inUse, err := s.inUse(ctx, it)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if inUse {
				continue
			}
			if err := s.Store.Delete(ctx, it.Ref); err != nil {
				errs = append(errs, fmt.Errorf("delete orphaned render input %q: %w", it.Key, err))
				continue
			}
			deleted++
			log.FromContext(ctx).Info("deleted an uploaded render input that no ArtifactRender uses", "key", it.Key, "bytes", it.Size)
		}
		if next == "" {
			return deleted, errors.Join(errs...)
		}
		opts.Continue = next
	}
}

// inUse reports whether the render an upload was stored for exists and names
// it. A key that names no render is nobody's input.
func (s *InputSweeper) inUse(ctx context.Context, it artifactstore.Item) (bool, error) {
	ns, _, render, ok := artifactstore.ParseRenderInputKey(it.Key)
	if !ok {
		return false, nil
	}
	var cr spiceboxv1alpha1.ArtifactRender
	if err := s.Reader.Get(ctx, client.ObjectKey{Namespace: ns, Name: render}, &cr); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("read ArtifactRender %s/%s: %w", ns, render, err)
	}
	return cr.Spec.PayloadRef == string(it.Ref), nil
}
