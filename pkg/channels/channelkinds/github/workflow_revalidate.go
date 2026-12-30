package github

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// errCohortSuperseded marks a revalidation that established the cohort is no
// longer the current one: the input Channel or target AgentClass changed or is
// gone, or the provider no longer admits this exact run set. Any other
// revalidation error means only that currency could not be checked, and is
// worth retrying; it must not be read as supersession.
var errCohortSuperseded = errors.New("workflow cohort superseded")

// errCohortConfigChanged is the supersession in which nothing about the pull
// request or its CI moved: the same commit, base and run set would still be
// admitted, but under a different input Channel or AgentClass configuration.
// It wraps errCohortSuperseded, so everything that treats a cohort as
// superseded still does; what it adds is that the check run can say exactly
// what to do next (rerun CI) rather than only that the verdict was refused.
var errCohortConfigChanged = fmt.Errorf("%w: input Channel or target AgentClass configuration changed", errCohortSuperseded)

type workflowClassIdentity struct {
	Generation int64  `json:"generation"`
	UID        string `json:"uid"`
}
type workflowSnapshot struct {
	ChannelUID        string                `json:"channel_uid"`
	ChannelGeneration int64                 `json:"channel_generation"`
	AgentClass        workflowClassIdentity `json:"agent_class"`
	Repository        string                `json:"repository"`
	PR                int                   `json:"pr_number"`
	HeadSHA           string                `json:"head_sha"`
	BaseSHA           string                `json:"base_sha"`
	RunHeadSHA        string                `json:"run_head_sha"`
	Runs              []workflowRun         `json:"runs"`
}

func loadWorkflowClassIdentity(ctx context.Context, c client.Reader, ch *api.Channel) (workflowClassIdentity, error) {
	if ch.Spec.AgentClass == "" {
		return workflowClassIdentity{}, nil
	}
	if c == nil {
		return workflowClassIdentity{}, fmt.Errorf("workflow readiness needs a Kubernetes client to resolve AgentClass generation")
	}
	var class api.AgentClass
	if err := c.Get(ctx, client.ObjectKey{Namespace: ch.Namespace, Name: ch.Spec.AgentClass}, &class); err != nil {
		return workflowClassIdentity{}, fmt.Errorf("workflow readiness AgentClass: %w", err)
	}
	return workflowClassIdentity{Generation: class.Generation, UID: string(class.UID)}, nil
}
func revalidateWorkflowCohort(ctx context.Context, c client.Reader, key client.ObjectKey, b *api.ChannelBinding, provider workflowProvider) error {
	var current api.Channel
	if err := c.Get(ctx, key, &current); err != nil {
		if kerrors.IsNotFound(err) {
			return fmt.Errorf("%w: input Channel is gone", errCohortSuperseded)
		}
		return fmt.Errorf("read current input Channel: %w", err)
	}
	var snapshot workflowSnapshot
	raw := []byte(b.External["workflow_runs"])
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return fmt.Errorf("invalid workflow cohort snapshot: %w", err)
	}
	digest := sha256.Sum256(raw)
	if hex.EncodeToString(digest[:]) != b.External["trigger_cohort"] {
		return fmt.Errorf("workflow cohort snapshot fingerprint mismatch")
	}
	if string(current.UID) != snapshot.ChannelUID {
		return fmt.Errorf("%w: input Channel was replaced", errCohortSuperseded)
	}
	identity, err := loadWorkflowClassIdentity(ctx, c, &current)
	if err != nil {
		if kerrors.IsNotFound(err) {
			return fmt.Errorf("%w: target AgentClass is gone", errCohortSuperseded)
		}
		return err
	}
	configChanged := current.Generation != snapshot.ChannelGeneration || identity != snapshot.AgentClass
	if len(snapshot.Runs) == 0 {
		return fmt.Errorf("workflow snapshot has no prerequisites")
	}
	event := workflowEvent{Action: "completed", Run: snapshot.Runs[0]}
	event.Repository.FullName = snapshot.Repository
	body, err := json.Marshal(event)
	if err != nil {
		return err
	}
	// Draft state is not part of the cohort (see holdDraft), so a pull request
	// converted to draft mid-review is still the same cohort. Admission would
	// hold it instead of answering Ready, which would read as supersession and
	// refuse the verdict; the draft check is turned off on this call's copy.
	if current.Spec.GitHub != nil {
		gh := *current.Spec.GitHub
		gh.SkipDrafts = ptr.To(false)
		current.Spec.GitHub = &gh
	}
	ready, err := admitWorkflow(ctx, &current, body, provider, identity)
	if err != nil {
		return err
	}
	for _, admission := range ready.Ready {
		if !configChanged && admission.ChannelKey == b.Key && admission.External["trigger_cohort"] == b.External["trigger_cohort"] {
			return nil
		}
		if configChanged && sameCIEvidence(snapshot, admission.External["workflow_runs"]) {
			return fmt.Errorf("%w (channel generation %d -> %d, agent class generation %d -> %d)", errCohortConfigChanged,
				snapshot.ChannelGeneration, current.Generation, snapshot.AgentClass.Generation, identity.Generation)
		}
	}
	return fmt.Errorf("%w: PR revision, base or workflow attempt changed: %s", errCohortSuperseded, ready.Reason)
}

// sameCIEvidence reports whether a fresh admission's snapshot names the same
// pull request, commits and run attempts as the recorded one, ignoring only
// the configuration identity the two were admitted under.
func sameCIEvidence(recorded workflowSnapshot, fresh string) bool {
	var current workflowSnapshot
	if err := json.Unmarshal([]byte(fresh), &current); err != nil {
		return false
	}
	recorded.ChannelGeneration, recorded.AgentClass = 0, workflowClassIdentity{}
	current.ChannelGeneration, current.AgentClass = 0, workflowClassIdentity{}
	a, errA := json.Marshal(recorded)
	b, errB := json.Marshal(current)
	return errA == nil && errB == nil && string(a) == string(b)
}
