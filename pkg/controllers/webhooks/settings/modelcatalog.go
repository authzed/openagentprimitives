package settings

import (
	"fmt"
	"regexp"

	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

var accessProgramKey = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// ModelCatalogError validates a settings spec's model catalog. "" = OK.
// Cluster entries must carry a complete TokenRef; at most one Default; no
// duplicate names; the Default must not be denied. Namespace entries are
// name-only narrowing refs — TokenRef and Default are forbidden.
func ModelCatalogError(spec *v1.SettingsSpec, isCluster bool) string {
	if spec == nil || spec.ModelCatalog == nil {
		return ""
	}
	denied := map[string]bool{}
	if spec.Limits != nil {
		for _, n := range spec.Limits.DeniedModels {
			denied[n] = true
		}
	}
	seen := map[string]bool{}
	defaults := 0
	for _, e := range *spec.ModelCatalog {
		if e.Name == "" {
			return "catalog entry has an empty name"
		}
		if seen[e.Name] {
			return fmt.Sprintf("duplicate catalog entry %q", e.Name)
		}
		seen[e.Name] = true
		if isCluster {
			if profile := e.OpenAIResponses; profile != nil {
				if e.Provider != "openai" || len(profile.AccessPrograms) > 8 {
					return fmt.Sprintf("cluster catalog entry %q has an invalid Responses profile", e.Name)
				}
				for key, value := range profile.AccessPrograms {
					if !accessProgramKey.MatchString(key) || len(value) == 0 || len(value) > 128 {
						return fmt.Sprintf("cluster catalog entry %q has an invalid Responses profile value", e.Name)
					}
				}
			}
			if e.TokenRef == nil || e.TokenRef.Namespace == "" || e.TokenRef.Name == "" || e.TokenRef.Key == "" {
				return fmt.Sprintf("cluster catalog entry %q must set tokenRef.{namespace,name,key}", e.Name)
			}
			if e.Default {
				defaults++
				if denied[e.Name] {
					return fmt.Sprintf("default catalog entry %q is also in deniedModels", e.Name)
				}
			}
		} else {
			if e.OpenAIResponses != nil {
				return fmt.Sprintf("namespace catalog entry %q must not set a Responses profile", e.Name)
			}
			if e.TokenRef != nil {
				return fmt.Sprintf("namespace catalog entry %q must not set tokenRef (central tokens are cluster-only)", e.Name)
			}
			if e.Default {
				return fmt.Sprintf("namespace catalog entry %q must not set default", e.Name)
			}
		}
	}
	if defaults > 1 {
		return "more than one catalog entry marked default"
	}
	return ""
}
