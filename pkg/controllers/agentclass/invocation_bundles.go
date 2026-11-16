package agentclass

import (
	"context"
	"fmt"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	toolspecregistry "github.com/authzed/openagentprimitives/pkg/tools/toolspec/registry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Invocation guests never receive control-plane or fetch credentials. Resolve
// the actual toolkit revision rather than treating an unresolved description as
// having no credential requirements. Session bundles keep their identity rules.
func validateInvocationToolkit(ctx context.Context, reader client.Reader, ts *api.SpiceboxToolspec) error {
	registry, err := toolspecregistry.NewWithBuiltins(reader)
	if err != nil {
		return err
	}
	tk, err := registry.Resolve(ctx, ts.Spec.Toolkit.Name, ts.Spec.Toolkit.Revision)
	if err != nil {
		return err
	}
	for _, env := range tk.Env.Allowed {
		if env.Sensitive {
			return fmt.Errorf("invocation toolkit %q declares credential environment %q", tk.Name, env.Name)
		}
	}
	for _, subcommand := range tk.Subcommands {
		if len(subcommand.Effects.Creds.Required) > 0 {
			return fmt.Errorf("invocation toolkit %q requires credentials", tk.Name)
		}
	}
	return nil
}
