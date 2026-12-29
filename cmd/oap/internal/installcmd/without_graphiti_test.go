package installcmd

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/authzed/openagentprimitives/cmd/oap/internal/initpipeline"
	"github.com/authzed/openagentprimitives/cmd/oap/internal/kube"
	"github.com/authzed/openagentprimitives/cmd/oap/internal/progress"
	"github.com/authzed/openagentprimitives/pkg/platform/cloud"
	"github.com/authzed/openagentprimitives/pkg/platform/manifests"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func graphitiFixture() *appsv1.Deployment {
	replicas := int32(2)
	return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "spicebox-graphiti", Namespace: "agentprimitives-system", Labels: map[string]string{"keep": "label"}, Annotations: map[string]string{"keep": "annotation"}, ResourceVersion: "7"}, Spec: appsv1.DeploymentSpec{Replicas: &replicas, Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "graphiti", Image: "synthetic:dev"}}}}}}
}

func TestWithoutGraphitiCorePlanAndExecution(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "default", true: "disabled"}[disabled], func(t *testing.T) {
			cfg := InstallConfig{WithoutGraphiti: disabled, Strat: cloud.MustFor(cloud.KeyDesktop)}
			comps := cfg.coreComponents(&kube.Bundle{}, manifests.Tags{}, "", nil)
			by := componentByName(comps)
			if disabled {
				require.NotContains(t, by, "graphiti")
			} else {
				require.Contains(t, by, "graphiti")
				assert.NotNil(t, by["graphiti"].Manifests)
				assert.NotNil(t, by["graphiti"].Wait)
			}
			for _, name := range []string{"NATS", "SpiceDB", "channelsd", "neo4j", "operator", "webd", "authzd", "extractord"} {
				require.Contains(t, by, name)
			}
			for _, c := range comps {
				for _, dep := range c.DependsOn {
					assert.Contains(t, by, dep)
				}
			}
			var out bytes.Buffer
			rep := progress.New(&out, bytes.NewReader(nil), true)
			proceed, err := confirmPlan(comps, WebdRoutingOpts{}, rep, bytes.NewReader(nil), &out, true, false)
			require.NoError(t, err)
			assert.True(t, proceed)
			if disabled {
				assert.NotContains(t, out.String(), "Graphiti")
			} else {
				assert.Contains(t, out.String(), "Graphiti")
			}
			// Execute the actual selected DAG with synthetic side effects. A retained
			// Graphiti component fails immediately rather than waiting two minutes.
			if disabled {
				for i := range comps {
					if comps[i].Name == "graphiti" {
						continue
					}
					comps[i].Manifests = nil
					comps[i].Wait = nil
				}
				require.NoError(t, initpipeline.Run(context.Background(), comps, initpipeline.ExecDeps{Rep: rep, Apply: func(context.Context, [][]byte) error { return errors.New("unexpected apply") }}))
			}
		})
	}
}

func TestWithoutGraphitiScalesExistingDeploymentOnly(t *testing.T) {
	initial := graphitiFixture()
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "spicebox-graphiti-config", Namespace: initial.Namespace}, Data: map[string][]byte{"openai-api-key": []byte("synthetic-unchanged")}}
	c := ctrlfake.NewClientBuilder().WithScheme(kube.Scheme).WithObjects(initial, secret).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				return errors.New("credential read forbidden")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
	cfg := InstallConfig{WithoutGraphiti: true}
	var out bytes.Buffer
	for i := 0; i < 2; i++ {
		_, err := cfg.prepareGraphiti(context.Background(), &out, &kube.Bundle{Controller: c})
		require.NoError(t, err)
	}
	var got appsv1.Deployment
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(initial), &got))
	expected := initial.DeepCopy()
	zero := int32(0)
	expected.Spec.Replicas = &zero
	expected.ResourceVersion = got.ResourceVersion
	assert.Equal(t, expected, &got)
	var secrets corev1.SecretList
	require.NoError(t, c.List(context.Background(), &secrets))
	require.Len(t, secrets.Items, 1)
	assert.Equal(t, secret.Data, secrets.Items[0].Data)
	assert.NotContains(t, out.String(), "OPENAI_API_KEY")
}

func TestWithoutGraphitiMissingDeploymentNoop(t *testing.T) {
	c := ctrlfake.NewClientBuilder().WithScheme(kube.Scheme).Build()
	_, err := (InstallConfig{WithoutGraphiti: true}).prepareGraphiti(context.Background(), &bytes.Buffer{}, &kube.Bundle{Controller: c})
	require.NoError(t, err)
	var deployments appsv1.DeploymentList
	require.NoError(t, c.List(context.Background(), &deployments))
	assert.Empty(t, deployments.Items)
	var secrets corev1.SecretList
	require.NoError(t, c.List(context.Background(), &secrets))
	assert.Empty(t, secrets.Items)
}

func TestWithoutGraphitiAPIErrorsPropagate(t *testing.T) {
	for _, operation := range []string{"get", "update"} {
		t.Run(operation, func(t *testing.T) {
			sentinel := apierrors.NewConflict(schema.GroupResource{Group: "apps", Resource: "deployments"}, "spicebox-graphiti", errors.New("concurrent change"))
			funcs := interceptor.Funcs{}
			if operation == "get" {
				funcs.Get = func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					return sentinel
				}
			} else {
				funcs.Update = func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.UpdateOption) error {
					assert.Equal(t, "7", obj.GetResourceVersion())
					return sentinel
				}
			}
			c := ctrlfake.NewClientBuilder().WithScheme(kube.Scheme).WithObjects(graphitiFixture()).WithInterceptorFuncs(funcs).Build()
			_, err := (InstallConfig{WithoutGraphiti: true}).prepareGraphiti(context.Background(), &bytes.Buffer{}, &kube.Bundle{Controller: c})
			require.ErrorIs(t, err, sentinel)
			var got appsv1.Deployment
			if operation == "update" {
				require.NoError(t, c.Get(context.Background(), types.NamespacedName{Name: "spicebox-graphiti", Namespace: "agentprimitives-system"}, &got))
				assert.EqualValues(t, 2, *got.Spec.Replicas)
			}
		})
	}
}

func TestGraphitiFinalReadinessRespectsOptOut(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "default warns", true: "disabled skips"}[disabled], func(t *testing.T) {
			c := fake.NewSimpleClientset()
			c.PrependReactor("get", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("synthetic readiness failure")
			})
			var out bytes.Buffer
			(InstallConfig{WithoutGraphiti: disabled}).warnGraphitiReadiness(context.Background(), &kube.Bundle{Typed: c}, progress.New(&out, bytes.NewReader(nil), true))
			if disabled {
				assert.Empty(t, c.Actions())
				assert.Empty(t, out.String())
			} else {
				assert.Contains(t, out.String(), "couldn't confirm graphiti readiness")
				assert.Contains(t, out.String(), "synthetic readiness failure")
			}
		})
	}
}
