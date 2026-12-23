//go:build mage
// +build mage

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"

	"github.com/magefile/mage/mg"
	"sigs.k8s.io/yaml"

	"github.com/authzed/openagentprimitives/pkg/platform/kubeyaml"
)

// Check groups repository consistency checks that are not Go tests.
type Check mg.Namespace

// toolspecCopies pairs a toolspec shipped in an example with the testdata copy
// a Go test runs against. Tests may not read examples/, so the copy exists, and
// this check is what keeps it from drifting from the spec it stands for.
var toolspecCopies = []struct {
	shipped, name, copy string
}{
	{
		shipped: "examples/codecovbot/manifests/toolspecs.yaml",
		name:    "codecovbot-gh-ro",
		copy:    "pkg/tools/toolspec/validator/testdata/codecovbot-gh-ro.yaml",
	},
}

// ToolspecCopies fails when a testdata copy of a shipped toolspec differs from
// the `spec` of the SpiceboxToolspec it copies. The comparison is of decoded
// values, so comments and formatting may differ.
func (Check) ToolspecCopies() error {
	for _, c := range toolspecCopies {
		shipped, err := shippedToolspec(c.shipped, c.name)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(c.copy)
		if err != nil {
			return fmt.Errorf("read %s: %w", c.copy, err)
		}
		var copied any
		if err := yaml.Unmarshal(data, &copied); err != nil {
			return fmt.Errorf("decode %s: %w", c.copy, err)
		}
		if !reflect.DeepEqual(shipped, copied) {
			return fmt.Errorf("%s has drifted from SpiceboxToolspec %s in %s; copy its spec over.\nshipped: %v\ncopy:    %v", c.copy, c.name, c.shipped, shipped, copied)
		}
		fmt.Printf("%s matches %s in %s\n", c.copy, c.name, c.shipped)
	}
	return nil
}

// shippedToolspec returns the spec of the named SpiceboxToolspec in a manifest
// stream, normalized through JSON so it compares equal to a decoded copy.
func shippedToolspec(path, name string) (any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	objs, err := kubeyaml.Split(data)
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	for _, o := range objs {
		if o.GetKind() != "SpiceboxToolspec" || o.GetName() != name {
			continue
		}
		raw, err := json.Marshal(o.Object["spec"])
		if err != nil {
			return nil, fmt.Errorf("encode %s spec: %w", name, err)
		}
		var spec any
		if err := json.Unmarshal(raw, &spec); err != nil {
			return nil, fmt.Errorf("normalize %s spec: %w", name, err)
		}
		return spec, nil
	}
	return nil, fmt.Errorf("%s has no SpiceboxToolspec named %s", path, name)
}
