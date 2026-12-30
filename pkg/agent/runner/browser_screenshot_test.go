package runner

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
)

// browserScreenshotTestScheme builds a scheme carrying the ArtifactRender CRD
// type, for the dispatch tests' fake client.
func browserScreenshotTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, spiceboxv1alpha1.AddToScheme(s), "AddToScheme")
	return s
}

// fakeScreenshotStore records what the runner hands the operator.
type fakeScreenshotStore struct {
	mu    sync.Mutex
	err   error
	calls []fakeScreenshotPut
}

type fakeScreenshotPut struct {
	ns, session, requestRef string
	png                     []byte
}

func (f *fakeScreenshotStore) PutInteractionScreenshot(_ context.Context, ns, session, requestRef string, png []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fakeScreenshotPut{ns: ns, session: session, requestRef: requestRef, png: png})
	return f.err
}

func (f *fakeScreenshotStore) puts() []fakeScreenshotPut {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeScreenshotPut(nil), f.calls...)
}

func TestCaptureBrowserScreenshot(t *testing.T) {
	sess := channelevents.SessionRef{Namespace: "ns", Name: "s"}
	png := []byte("\x89PNG\r\n\x1a\nPIXELS")
	webd := func() string { return "https://webd.example" }

	cases := []struct {
		name        string
		store       *fakeScreenshotStore
		noStore     bool
		webd        func() string
		captureErr  error
		wantLink    bool
		wantNote    string
		wantCapture int
		wantPuts    int
	}{
		{name: "stored through the operator: link to this request, no note",
			store: &fakeScreenshotStore{}, webd: webd, wantLink: true, wantCapture: 1, wantPuts: 1},
		{name: "no screenshot storage: nothing captured, a note says so",
			noStore: true, webd: webd, wantNote: "no storage for screenshots"},
		{name: "webd address unknown: nothing captured, a note says so",
			store: &fakeScreenshotStore{}, wantNote: "address is not configured"},
		{name: "capture fails: nothing stored, a note says so",
			store: &fakeScreenshotStore{}, webd: webd, captureErr: errors.New("cdp: target closed"), wantNote: "could not be captured", wantCapture: 1},
		{name: "store fails: no link, a note says so",
			store: &fakeScreenshotStore{err: errors.New("operator answered 500")}, webd: webd, wantNote: "could not be saved", wantCapture: 1, wantPuts: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := &Loop{WebdBaseURL: tc.webd}
			if !tc.noStore {
				l.ScreenshotStore = tc.store
			}
			cap := &fakeCapturer{png: png, err: tc.captureErr}
			link, note := l.captureBrowserScreenshotFn(sess, cap)(context.Background(), "req-1")

			assert.Equal(t, tc.wantCapture, cap.callCount())
			if tc.wantLink {
				assert.True(t, channelevents.ScreenshotURLNames(link, sess, "req-1"))
				assert.Empty(t, note)
			} else {
				assert.Empty(t, link)
				assert.Contains(t, note, tc.wantNote)
			}
			if tc.store != nil {
				puts := tc.store.puts()
				require.Len(t, puts, tc.wantPuts)
				if tc.wantPuts > 0 {
					assert.Equal(t, fakeScreenshotPut{ns: "ns", session: "s", requestRef: "req-1", png: png}, puts[0],
						"the exact bytes, for exactly this session's request")
				}
			}
		})
	}
}

func TestWithScreenshot_NoteRidesTheFieldsOnlyWithoutALink(t *testing.T) {
	base := []channelevents.InteractionField{{Label: "Site", Value: "example.com"}}

	link, fields := withScreenshot(context.Background(), func(context.Context, string) (string, string) {
		return "https://webd.example/interaction-screenshot?request=r&session=ns%2Fs", ""
	}, "r", base, 0)
	assert.NotEmpty(t, link)
	assert.Equal(t, base, fields)

	link, fields = withScreenshot(context.Background(), func(context.Context, string) (string, string) {
		return "", "Not available: this installation has no storage for screenshots."
	}, "r", base, 0)
	assert.Empty(t, link)
	require.Len(t, fields, 2)
	assert.Equal(t, screenshotUnavailableLabel, fields[1].Label)
}

// TestWithScreenshot_NoteNeverFollowsPlanConsentTerms pins that the "no
// screenshot" note on a plan card that re-asks reminder consent lands BEFORE
// the consent terms, which ValidatePlanConsents (and channelsd on arrival)
// requires to be the card's last fields.
func TestWithScreenshot_NoteNeverFollowsPlanConsentTerms(t *testing.T) {
	consents := []channelevents.InteractionRequestPayload{{
		Lead:   "Send a reminder every Monday",
		Fields: []channelevents.InteractionField{{Label: "Channel", Value: "#team"}},
	}}
	terms := channelevents.PlanConsentFields(consents)
	require.NotEmpty(t, terms)
	base := append([]channelevents.InteractionField{{Label: "Site", Value: "example.com"}}, terms...)

	_, fields := withScreenshot(context.Background(), func(context.Context, string) (string, string) {
		return "", "Not available: the page could not be captured."
	}, "r", base, len(terms))

	require.Len(t, fields, len(base)+1)
	assert.Equal(t, terms, fields[len(fields)-len(terms):], "the consent terms are still the last fields")
	assert.Equal(t, screenshotUnavailableLabel, fields[len(fields)-len(terms)-1].Label, "the note sits just before them")
	assert.Equal(t, "Site", fields[0].Label)
	assert.Len(t, base, 1+len(terms), "the caller's slice is not modified")
}
