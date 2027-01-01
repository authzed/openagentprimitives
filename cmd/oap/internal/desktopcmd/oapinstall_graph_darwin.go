//go:build darwin && arm64

package desktopcmd

import (
	"context"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/authzed/openagentprimitives/cmd/oap/internal/agentcmd"
	"github.com/authzed/openagentprimitives/cmd/oap/internal/kube"
	"github.com/authzed/openagentprimitives/pkg/platform/oap"
	"github.com/authzed/openagentprimitives/pkg/platform/oap/install"
)

// newDesktopOapWorkflow builds the non-interactive desktop workflow. source
// carries only the provenance fields (SourceKind/SourceRef/SourceDigest); the
// rest of the options are fixed here.
func newDesktopOapWorkflow(ctx context.Context, kb *kube.Bundle, out io.Writer, root *oap.Bundle, namespace string, source install.InstallOpts, adopt adoptHook) *install.Workflow {
	capacity := agentcmd.NewCapacityQuestions(ctx, kb)
	rootName := root.Manifest.Agent.Name
	return &install.Workflow{
		Client: kb.Controller,
		Options: install.InstallOpts{
			Namespace:           namespace,
			SourceKind:          source.SourceKind,
			SourceRef:           source.SourceRef,
			SourceDigest:        source.SourceDigest,
			Interactive:         false,
			AdoptSecretsAllowed: true,
		},
		Hooks: install.WorkflowHooks{
			CapacityQuestions: func(hookCtx context.Context, node install.NodeContext, crs []*unstructured.Unstructured) ([]oap.Question, []string, error) {
				questions, notices, err := capacity(hookCtx, crs)
				for _, notice := range notices {
					fmt.Fprintf(out, "install %s: %s\n", desktopGraphPath(rootName, node.Path), notice)
				}
				return questions, notices, err
			},
			AdoptDecision: adopt,
		},
	}
}

// adoptHook decides, during planning, which existing objects an install
// takes over. Planning changes nothing; the decision takes effect only if
// the plan is executed.
type adoptHook = func(context.Context, install.NodeContext, []install.Conflict) ([]string, error)

// dialogAdoptDecision asks with the native, Cancel-default adopt dialog, for
// the file picker, where nothing else has shown the person these objects.
func dialogAdoptDecision(rootName string) adoptHook {
	return func(_ context.Context, node install.NodeContext, conflicts []install.Conflict) ([]string, error) {
		title, message := adoptDialogText(conflicts)
		message = fmt.Sprintf("Agent path: %s\n\n%s", desktopGraphPath(rootName, node.Path), message)
		if !desktopAdoptDialog(title, message) {
			return nil, nil
		}
		return conflictKeys(conflicts), nil
	}
}

// errLinkSecretTakeover refuses an install link that would take over an
// existing Secret. Adopting one overwrites its data, which the summary line
// in an approval dialog is not the place to agree to: the file picker and
// the CLI ask about each Secret explicitly.
type errLinkSecretTakeover struct{ name string }

func (e *errLinkSecretTakeover) Error() string {
	return fmt.Sprintf("the install would take over the existing Secret %s, which an install link never does", e.name)
}

// recordedAdoptDecision accepts every conflict while recording each in
// takesOver, for an install link: the approval dialog that follows lists
// them all, so approving it is approving the takeover, and declining it
// executes nothing. One dialog, not an adopt prompt for an install not yet
// approved. A Secret is the exception: the plan is refused, with nothing
// recorded and no dialog shown.
func recordedAdoptDecision(rootName string, takesOver *[]string) adoptHook {
	return func(_ context.Context, node install.NodeContext, conflicts []install.Conflict) ([]string, error) {
		for _, c := range conflicts {
			if c.Secret {
				return nil, &errLinkSecretTakeover{name: c.String()}
			}
		}
		for _, c := range conflicts {
			entry := c.String()
			if len(node.Path) > 0 {
				entry = node.Path.String() + ": " + entry
			}
			*takesOver = append(*takesOver, entry)
		}
		return conflictKeys(conflicts), nil
	}
}

func conflictKeys(conflicts []install.Conflict) []string {
	keys := make([]string, 0, len(conflicts))
	for _, c := range conflicts {
		keys = append(keys, c.Key())
	}
	return keys
}

func desktopGraphPath(root string, path oap.DependencyPath) string {
	if len(path) == 0 {
		return root
	}
	return root + " > " + path.String()
}

// writeDesktopGraphResult reports only graph identity and non-secret result
// metadata. Question answers and synthesized Secret values never enter the
// GraphResult and are therefore not available to this formatter.
func writeDesktopGraphResult(out io.Writer, result *install.GraphResult) {
	if result == nil {
		return
	}
	nodes := slices.Clone(result.Nodes)
	sort.SliceStable(nodes, func(i, j int) bool { return nodes[i].Path.String() < nodes[j].Path.String() })
	for _, node := range nodes {
		if node.Result == nil {
			continue
		}
		fmt.Fprintf(out, "install %s: installed %s (kinds=%v secrets=%d adopted=%v)\n",
			desktopGraphPath(result.RootName, node.Path), node.Name,
			node.Result.AppliedKinds, node.Result.SecretsCreated, node.Result.Adopted)
		for _, warning := range node.Result.Warnings {
			fmt.Fprintf(out, "install %s: %s\n", desktopGraphPath(result.RootName, node.Path), warning)
		}
	}
	for _, notice := range result.Notices {
		fmt.Fprintf(out, "warning: %s\n", notice)
	}
}

func desktopRootResult(result *install.GraphResult) *install.Result {
	if result == nil {
		return nil
	}
	var root *install.Result
	for _, node := range result.Nodes {
		if len(node.Path) == 0 {
			root = node.Result
			break
		}
	}
	if root == nil {
		return nil
	}
	copy := *root
	copy.AppliedKinds = slices.Clone(root.AppliedKinds)
	copy.Adopted = slices.Clone(root.Adopted)
	copy.Warnings = slices.Clone(root.Warnings)
	copy.Warnings = append(copy.Warnings, result.Notices...)
	for _, node := range result.Nodes {
		if len(node.Path) == 0 || node.Result == nil {
			continue
		}
		copy.SecretsCreated += node.Result.SecretsCreated
		copy.Adopted = append(copy.Adopted, node.Result.Adopted...)
		for _, warning := range node.Result.Warnings {
			copy.Warnings = append(copy.Warnings, fmt.Sprintf("%s: %s", desktopGraphPath(result.RootName, node.Path), warning))
		}
	}
	sort.Strings(copy.Adopted)
	copy.Adopted = slices.Compact(copy.Adopted)
	copy.Warnings = slices.DeleteFunc(copy.Warnings, func(warning string) bool { return strings.TrimSpace(warning) == "" })
	return &copy
}
