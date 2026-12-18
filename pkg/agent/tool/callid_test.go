package tool_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/authzed/openagentprimitives/pkg/agent/tool"
)

func TestCallID(t *testing.T) {
	assert.Empty(t, tool.CallIDFrom(context.Background()))
	assert.Equal(t, "toolu_1", tool.CallIDFrom(tool.WithCallID(context.Background(), "toolu_1")))
}
