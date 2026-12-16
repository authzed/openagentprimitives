package v1alpha1

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAgentClassSpec_CheckSubagentPin(t *testing.T) {
	pin := "sha256:" + strings.Repeat("aa", 32)
	other := "sha256:" + strings.Repeat("bb", 32)
	installed := func(digest string) *AgentClass {
		ac := &AgentClass{}
		if digest != "" {
			ac.Status.OapInstall = &OapInstallStatus{Digest: digest}
		}
		return ac
	}
	cases := []struct {
		name        string
		subagents   []string
		requirePins bool
		target      *AgentClass // nil: the class does not exist
		wantRefusal SubagentPinRefusal
		wantLookup  bool // whether the target had to be read at all
	}{
		{name: "unpinned, pins not required: passes without reading the class",
			subagents: []string{"demo-coder"}, target: installed("")},
		{name: "unpinned, pins required: DigestPinRequired without reading the class",
			subagents: []string{"demo-coder"}, requirePins: true, target: installed(pin),
			wantRefusal: SubagentPinRefusalRequired},
		{name: "not named at all, pins required: DigestPinRequired",
			subagents: []string{"demo-writer@" + pin}, requirePins: true, target: installed(pin),
			wantRefusal: SubagentPinRefusalRequired},
		{name: "two different pins: DigestPinConflict without reading the class",
			subagents: []string{"demo-coder@" + pin, "demo-coder@" + other}, target: installed(pin),
			wantRefusal: SubagentPinRefusalConflict},
		{name: "pinned, class does not exist: ClassMissing",
			subagents: []string{"demo-coder@" + pin}, wantRefusal: SubagentPinRefusalClassMissing, wantLookup: true},
		{name: "pinned, no install digest recorded: DigestUnrecorded",
			subagents: []string{"demo-coder@" + pin}, target: installed(""),
			wantRefusal: SubagentPinRefusalUnrecorded, wantLookup: true},
		{name: "pinned, installed digest differs: DigestPinMismatch",
			subagents: []string{"demo-coder@" + pin}, target: installed(other),
			wantRefusal: SubagentPinRefusalMismatch, wantLookup: true},
		{name: "pinned, installed digest matches: passes",
			subagents: []string{"demo-coder@" + pin}, requirePins: true, target: installed(pin), wantLookup: true},
		{name: "same pin written twice, installed digest matches: passes",
			subagents: []string{"demo-coder@" + pin, "demo-coder@" + pin}, target: installed(pin), wantLookup: true},
	}
	seen := map[SubagentPinRefusal]bool{}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := &AgentClassSpec{Subagents: tc.subagents}
			lookedUp := false
			got, err := spec.CheckSubagentPin("demo-coder", tc.requirePins, func() (*AgentClass, error) {
				lookedUp = true
				return tc.target, nil
			})
			require.NoError(t, err)
			assert.Equal(t, tc.wantRefusal, got.Refusal)
			assert.Equal(t, tc.wantRefusal != "", got.Refused())
			assert.Equal(t, tc.wantLookup, lookedUp)
			seen[got.Refusal] = true
		})
	}
	for _, refusal := range SubagentPinRefusals() {
		assert.True(t, seen[refusal], "no case above produces %s", refusal)
	}
}

func TestAgentClassSpec_CheckSubagentPin_ReadErrorIsNotARefusal(t *testing.T) {
	spec := &AgentClassSpec{Subagents: []string{"demo-coder@sha256:" + strings.Repeat("aa", 32)}}
	boom := errors.New("read failed")
	got, err := spec.CheckSubagentPin("demo-coder", true, func() (*AgentClass, error) { return nil, boom })
	require.ErrorIs(t, err, boom)
	assert.False(t, got.Refused(), "a failed read is retried, never reported as a refusal")
}
