package runner

import (
	"log/slog"

	"github.com/authzed/openagentprimitives/pkg/agent/tool/meta/capability"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// DocsURLOf returns the class's documentation link for WithDocsURL, or "" when
// it has none or the stored value is not an acceptable link. An unacceptable
// one is logged and left out of the prompt rather than handed to the model to
// repeat: admission applies the same rule, so this is a class that reached
// storage some other way.
func DocsURLOf(logger *slog.Logger, class *spiceboxv1alpha1.AgentClass) string {
	if class == nil {
		return ""
	}
	docsURL, err := class.Spec.DocsURL()
	if err != nil {
		logger.Info("AgentClass spec.docs is not an acceptable link; omitting it from the system prompt",
			"class", class.Namespace+"/"+class.Name, "err", err.Error())
		return ""
	}
	return docsURL
}

// docsLinkSectionTitle heads the section WithDocsURL renders.
const docsLinkSectionTitle = "Documentation for this agent"

// docsLinkSection tells the agent where its own usage documentation lives, so
// "how do I use you?" gets the link the class author published rather than a
// guess.
func docsLinkSection(url string) capability.PromptSection {
	return capability.PromptSection{
		Title: docsLinkSectionTitle,
		Body: "Documentation on how to use you is published at " + url + " . " +
			"When someone asks how to use you, what you can do, or where to read more, " +
			"share that link exactly as written — do not shorten it, add to it, or substitute another.",
	}
}

// WithDocsURL appends a section naming the class's documentation link.
// Callers pass DocsURLOf's result — the VALIDATED link — and ""
// renders nothing. Like the self-mention section it precedes the
// capability-contributed ones and is not one of them: no tool gates it.
func WithDocsURL(url string) ComposeOption {
	return func(c *composeConfig) { c.docsURL = url }
}
