package slack

import (
	"context"
	"strings"
	"testing"

	slackapi "github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
)

// screenshotRequest is an approver-scoped DM-only prompt that also posts a
// public note in the channel, carrying a screenshot link — the shape that has
// both a private and a public rendering at once.
func screenshotRequest(t *testing.T) (channelevents.InteractionRequestPayload, string) {
	t.Helper()
	p := publicNoteRequest("*demo-agent* wants to act on example.com")
	p.AgentSessionRef = channelevents.SessionRef{Namespace: "agents", Name: "demo"}
	link := channelevents.InteractionScreenshotURL("https://webd.example", p.AgentSessionRef, p.RequestRef)
	require.NotEmpty(t, link)
	p.ScreenshotURL = link
	return p, link
}

// renderedSlackMessages returns every message the fake client was asked to
// post, as (public?, text+blocks) pairs. A message posted to the conversation
// channel is public; an ephemeral or a DM (opened conversation) is private.
func renderedSlackMessages(t *testing.T, fc *fakeSlackClient, publicChannel string) (public, private []string) {
	t.Helper()
	for _, call := range fc.postMessageCalls {
		_, vals, err := slackapi.UnsafeApplyMsgOptions("test-token", call.channelID, "http://test.invalid/", call.options...)
		require.NoError(t, err)
		s := vals.Get("text") + "\n" + unescapedBlocksJSON(t, call.options)
		if call.channelID == publicChannel {
			public = append(public, s)
		} else {
			private = append(private, s)
		}
	}
	for _, call := range fc.postEphemeralCalls {
		_, vals, err := slackapi.UnsafeApplyMsgOptions("test-token", call.channelID, "http://test.invalid/", call.options...)
		require.NoError(t, err)
		private = append(private, vals.Get("text")+"\n"+unescapedBlocksJSON(t, call.options))
	}
	for _, call := range fc.updateCalls {
		public = append(public, unescapedBlocksJSON(t, call.opts))
	}
	return public, private
}

func TestInteractionScreenshotLink_OnlyOnThePrivatePrompt(t *testing.T) {
	registerToolApprovalCategory(t)
	fc := &fakeSlackClient{}
	s := &interactionSender{client: fc, delivery: newInteractionDeliveryStore()}
	p, link := screenshotRequest(t)

	_, err := s.Send(context.Background(), sessionWithChannel("CHAN", ""),
		interactionEnvelope(t, channelevents.KindInteractionRequest, p))
	require.NoError(t, err)

	public, private := renderedSlackMessages(t, fc, "CHAN")
	require.NotEmpty(t, public, "the public note was posted")
	require.NotEmpty(t, private, "the approver's prompt was posted")
	for _, m := range public {
		assert.NotContains(t, m, link, "the public note must never carry the screenshot link")
		assert.NotContains(t, m, "interaction-screenshot")
	}
	found := false
	for _, m := range private {
		if strings.Contains(m, link) {
			found = true
		}
	}
	assert.True(t, found, "the private prompt to the approver carries the link")
	assert.Empty(t, fc.uploadFileCalls, "the screenshot is never uploaded into Slack")

	// Resolved: the prompt and the public note are edited to the verdict, and
	// neither edit carries the link.
	applied := channelevents.InteractionAppliedPayload{
		AgentSessionRef: p.AgentSessionRef, Category: p.Category, RequestRef: p.RequestRef,
		Outcome: channelevents.OutcomeApproved,
	}
	fc.updateCalls = nil
	_, err = s.Send(context.Background(), sessionWithChannel("CHAN", ""),
		interactionEnvelope(t, channelevents.KindInteractionApplied, applied))
	require.NoError(t, err)
	require.NotEmpty(t, fc.updateCalls, "the resolution edits what was posted")
	for _, u := range fc.updateCalls {
		assert.NotContains(t, unescapedBlocksJSON(t, u.opts), "interaction-screenshot",
			"a card edited to its verdict carries no screenshot link")
	}
	assert.Empty(t, fc.uploadFileCalls)
}

func TestInteractionScreenshotLink_NeverOnABroadcastToParticipants(t *testing.T) {
	registerToolApprovalCategory(t)
	fc := &fakeSlackClient{}
	s := &interactionSender{client: fc, delivery: newInteractionDeliveryStore()}
	p, link := screenshotRequest(t)
	p.Audience = channelevents.InteractionAudience{Scope: channelevents.AudienceParticipants}

	_, err := s.Send(context.Background(), sessionWithChannel("CHAN", ""),
		interactionEnvelope(t, channelevents.KindInteractionRequest, p))
	require.NoError(t, err)

	public, private := renderedSlackMessages(t, fc, "CHAN")
	for _, m := range append(public, private...) {
		assert.NotContains(t, m, link)
	}
	assert.Empty(t, fc.uploadFileCalls)
}
