package bento

import (
	"fmt"

	"sigs.k8s.io/yaml"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// buildStreamYAML translates a Channel's bento.generate config into
// the YAML Bento's StreamBuilder.SetYAML expects. The output uses our
// locally-registered `forward_to_pipeline` output (see
// forward_output.go) so each generated message lands in the
// channelsd pipeline.
//
// We emit YAML rather than building the underlying internal config
// programmatically because (a) it's the public contract Bento
// guarantees stability on, and (b) it sidesteps version drift in
// the unexported StreamConfig type between bento minor versions.
func buildStreamYAML(ch *spiceboxv1alpha1.Channel) (string, error) {
	if ch.Spec.Bento == nil || ch.Spec.Bento.Generate == nil {
		return "", fmt.Errorf("buildStreamYAML: Channel %q has no spec.bento.generate", ch.Name)
	}
	gen := ch.Spec.Bento.Generate

	// Marshalled rather than written by hand: every value here is author
	// text, and YAML folds a newline inside a hand-quoted scalar into a space,
	// which ran the statements of a multi-line mapping together. sigs.k8s.io's
	// emitter and not yaml.v3's, which drops a leading newline and misindents
	// a leading tab.
	doc, err := yaml.Marshal(map[string]any{
		"input": map[string]any{
			"generate": map[string]any{
				"mapping":  gen.Mapping,
				"interval": gen.Interval,
				"count":    gen.Count,
			},
		},
		"output": map[string]any{
			"forward_to_pipeline": map[string]any{
				"channel_name":      ch.Name,
				"channel_namespace": ch.Namespace,
				"authz_subject":     ch.Spec.AuthzSubject,
			},
		},
	})
	if err != nil {
		return "", fmt.Errorf("buildStreamYAML: marshal stream config for Channel %q: %w", ch.Name, err)
	}
	return string(doc), nil
}
