package installcmd

import (
	"context"
	"fmt"
	"io"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	"github.com/authzed/openagentprimitives/cmd/oap/internal/initpipeline"
	"github.com/authzed/openagentprimitives/cmd/oap/internal/kube"
	"github.com/authzed/openagentprimitives/cmd/oap/internal/progress"
	"github.com/authzed/openagentprimitives/pkg/platform/manifests"
)

func (cfg InstallConfig) coreComponents(bundle *kube.Bundle, tags manifests.Tags, statefulClass string, mirrorMap map[string]string) []initpipeline.Component {
	comps := buildCoreComponents(bundle, tags, statefulClass, cfg.Strat, cfg.Ext, mirrorMap)
	if cfg.WithoutGraphiti {
		// No other component depends on Graphiti; keep the remaining DAG intact,
		// including Neo4j. The same list feeds both the plan and executor.
		comps = slices.DeleteFunc(comps, func(c initpipeline.Component) bool { return c.Name == "graphiti" })
	}
	return comps
}

func (cfg InstallConfig) prepareGraphiti(ctx context.Context, out io.Writer, bundle *kube.Bundle) (bool, error) {
	if !cfg.WithoutGraphiti {
		return ensureGraphitiConfig(ctx, out, bundle.REST)
	}
	// Use the caller's authenticated client. Fetch then Update retains the
	// resourceVersion precondition so a concurrent change fails rather than
	// silently overwriting it. Never read or reconcile credentials here.
	var deployment appsv1.Deployment
	if err := bundle.Controller.Get(ctx, types.NamespacedName{Namespace: "agentprimitives-system", Name: "spicebox-graphiti"}, &deployment); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("get graphiti deployment to disable: %w", err)
	}
	if deployment.Spec.Replicas != nil && *deployment.Spec.Replicas == 0 {
		return false, nil
	}
	zero := int32(0)
	deployment.Spec.Replicas = &zero
	if err := bundle.Controller.Update(ctx, &deployment); err != nil {
		return false, fmt.Errorf("scale graphiti deployment to zero: %w", err)
	}
	return false, nil
}

func (cfg InstallConfig) warnGraphitiReadiness(ctx context.Context, bundle *kube.Bundle, rep progress.Reporter) {
	if cfg.WithoutGraphiti {
		return
	}
	if ready, err := deploymentReady(bundle.Typed, "agentprimitives-system", "spicebox-graphiti")(ctx); err != nil {
		rep.Warn("couldn't confirm graphiti readiness: %v", err)
	} else if !ready {
		rep.Warn("graphiti is not ready: knowledge-graph and memory features are degraded until graphiti is running")
	}
}
