package slack

import (
	"context"
	"testing"

	slackapi "github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds/slack/fakeslack"
)

// TestBuildHomeInputForUser_DocsLink pins the seam between the stored class
// and the page: a valid spec.docs reaches the Documentation button, and one
// that would not pass admission is dropped rather than rendered. The fake
// client stores whatever it is given, which is exactly the "reached storage
// some other way" case the read-side check exists for.
func TestBuildHomeInputForUser_DocsLink(t *testing.T) {
	const ns = "demo"
	cases := []struct {
		name string
		docs string
		want string
	}{
		{name: "valid link: carried to the page", docs: "https://docs.example.com/agents/demo-agent", want: "https://docs.example.com/agents/demo-agent"},
		{name: "no link: none on the page"},
		{name: "link with a query string: dropped", docs: "https://docs.example.com/agents?token=abc"},
		{name: "link with credentials: dropped", docs: "https://user:pass@docs.example.com/agents"},
		{name: "http link: dropped", docs: "http://docs.example.com/agents"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, spiceboxv1alpha1.AddToScheme(scheme))
			cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&spiceboxv1alpha1.AgentClass{
				ObjectMeta: metav1.ObjectMeta{Name: "demo-agent", Namespace: ns},
				Spec:       spiceboxv1alpha1.AgentClassSpec{DisplayName: "Demo Agent", Docs: tc.docs},
			}).Build()

			api := fakeslack.New()
			api.SeedUser(&slackapi.User{
				ID: "U_READER", TeamID: "T_HOME",
				Profile: slackapi.UserProfile{Email: "reader@example.com"},
			})
			l := &slackListener{
				api:             api,
				installedTeamID: "T_HOME",
				deps:            channelkinds.Deps{K8sClient: cli},
			}
			bindHomeChannel(l, ns, "demo-agent")

			in, err := l.buildHomeInputForUser(context.Background(), "U_READER")
			require.NoError(t, err)
			require.NotNil(t, in.Agent, "the bound agent's page must render whatever its docs link is")
			assert.Equal(t, tc.want, in.Agent.DocsURL)
		})
	}
}
