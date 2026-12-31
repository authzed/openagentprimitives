package capability

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDocumentsCapabilityIsOptIn(t *testing.T) {
	c, ok := Lookup("documents")
	require.True(t, ok, "documents must self-register")
	assert.False(t, c.DefaultOn(), "a document write tool must not become ambient")
	assert.False(t, c.Infrastructural())
}

func TestDocumentsCapabilityOffersThreeToolsWithMemory(t *testing.T) {
	c, _ := Lookup("documents")
	tools, skip := c.Offer(OfferContext{Ctx: context.Background(), Granted: true, Enabled: true, Env: RunnerEnv{MemoryAvailable: true}})
	assert.Nil(t, skip)
	assert.Equal(t, []string{"read_document", "write_document", "list_documents"}, toolNames(tools))
}

func TestDocumentsCapabilitySkipsWithoutMemory(t *testing.T) {
	c, _ := Lookup("documents")
	tools, skip := c.Offer(OfferContext{Ctx: context.Background(), Granted: true, Enabled: true, Env: RunnerEnv{MemoryAvailable: false}})
	require.NotNil(t, skip)
	assert.Equal(t, "documents", skip.Capability)
	assert.NotEmpty(t, skip.Reason)
	assert.Empty(t, tools)
}

// Adding the document tools to memory would hand them to every class that
// already grants memory; they are a capability of their own.
func TestMemoryCapabilityDoesNotOfferDocumentTools(t *testing.T) {
	c, _ := Lookup("memory")
	tools, _ := c.Offer(OfferContext{Ctx: context.Background(), Granted: true, Enabled: true,
		Env: RunnerEnv{MemoryAvailable: true, SearchAvailable: true}})
	for _, n := range toolNames(tools) {
		assert.NotContains(t, []string{"read_document", "write_document", "list_documents"}, n)
	}
}
