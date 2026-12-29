// Package desktopvm registers the invocation-only Desktop execution backend.
// Backend absence is an error; session pods are never a fallback.
package desktopvm

import (
	"fmt"
	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds/registry"
)

const Name = "desktop-vm"

type Kind struct{}

func init()                                              { registry.Register(Kind{}) }
func (Kind) UsesClusterResources() bool                  { return false }
func (Kind) Name() string                                { return Name }
func (Kind) Supports(f sandboxkinds.Feature) bool        { return f == sandboxkinds.FeatureInvocationLifetime }
func (Kind) WorkspaceDomain() string                     { return "" }
func (Kind) ValidateClass(s api.SpiceboxClassSpec) error { return host.ValidateDesktopClass(s) }
func (Kind) NewRuntime(d sandboxkinds.Deps) (sandboxkinds.Runtime, error) {
	if factory := d.RuntimeFactories[Name]; factory != nil {
		return factory(d)
	}
	return nil, fmt.Errorf("desktop-vm backend unavailable: authenticated bridge is not configured")
}
