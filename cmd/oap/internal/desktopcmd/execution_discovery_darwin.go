//go:build darwin && arm64

package desktopcmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"syscall"
	"time"

	"github.com/authzed/openagentprimitives/cmd/oap/internal/kube"
	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// executionStartupClient preflights only a new installation. Never retry a
// provisioning write or an established installation's operational trust check.
func executionStartupClient(ctx context.Context, bundle *kube.Bundle, initialized bool) (client.Client, error) {
	if bundle == nil || bundle.Controller == nil {
		return nil, fmt.Errorf("execution client configuration is incomplete")
	}
	if initialized {
		return bundle.Controller, nil
	}
	if bundle.REST == nil {
		return nil, fmt.Errorf("execution discovery configuration is incomplete")
	}
	startupCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	discoveryConfig := rest.CopyConfig(bundle.REST)
	discoveryConfig.Timeout = 2 * time.Second
	httpClient, err := rest.HTTPClientFor(discoveryConfig)
	if err != nil {
		return nil, err
	}
	discoveryClient, err := discovery.NewDiscoveryClientForConfigAndClient(discoveryConfig, httpClient)
	if err != nil {
		return nil, err
	}
	var lastErr error
	failed := func() (client.Client, error) {
		return nil, fmt.Errorf("waiting for Desktop execution API discovery: %w", errors.Join(startupCtx.Err(), lastErr))
	}
	for {
		if startupCtx.Err() != nil {
			return failed()
		}
		mapper, err := readExecutionMapper(startupCtx, discoveryClient.RESTClient())
		lastErr = err
		// Check after the last read as well: a late response cannot extend startup.
		if startupCtx.Err() != nil {
			return failed()
		}
		if err == nil {
			// A static mapper retains no startup context or discovery HTTP client. Data
			// requests keep the original REST config and caller-owned context/timeouts.
			ready, err := client.New(bundle.REST, client.Options{Scheme: kube.Scheme, Mapper: mapper})
			if startupCtx.Err() != nil {
				return failed()
			}
			return ready, err
		}
		if !executionDiscoveryTransient(err) {
			return nil, err
		}
		retry := time.NewTimer(time.Second)
		select {
		case <-startupCtx.Done():
			retry.Stop()
			return failed()
		case <-retry.C:
		}
	}
}

type executionDiscoveryTarget struct {
	kind     schema.GroupVersionKind
	resource string
}

func readExecutionMapper(ctx context.Context, discoveryClient rest.Interface) (meta.RESTMapper, error) {
	targets := []executionDiscoveryTarget{
		{corev1.SchemeGroupVersion.WithKind("Secret"), "secrets"},
		{api.SchemeGroupVersion.WithKind("SandboxExecutionAuthority"), "sandboxexecutionauthorities"},
		{appsv1.SchemeGroupVersion.WithKind("Deployment"), "deployments"},
		{networkingv1.SchemeGroupVersion.WithKind("NetworkPolicy"), "networkpolicies"},
	}
	groups := make([]*restmapper.APIGroupResources, 0, len(targets))
	for _, target := range targets {
		gv := target.kind.GroupVersion()
		path := "/apis/" + gv.String()
		if gv.Group == "" {
			path = "/api/" + gv.Version
		}
		requestCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		// Discovery's normal RESTMapper uses context.TODO and hidden request retries.
		// Exact version reads with MaxRetries(0) leave the whole retry budget here.
		body, err := discoveryClient.Get().AbsPath(path).MaxRetries(0).Do(requestCtx).Raw()
		if err == nil {
			err = requestCtx.Err()
		}
		cancel()
		if err != nil {
			return nil, err
		}
		var resources metav1.APIResourceList
		if err = json.Unmarshal(body, &resources); err != nil {
			return nil, fmt.Errorf("invalid execution API discovery: %w", err)
		}
		if resources.GroupVersion != gv.String() {
			return nil, fmt.Errorf("execution discovery returned unexpected group/version for %s", target.kind.Kind)
		}
		version := metav1.GroupVersionForDiscovery{GroupVersion: gv.String(), Version: gv.Version}
		groups = append(groups, &restmapper.APIGroupResources{Group: metav1.APIGroup{Name: gv.Group, Versions: []metav1.GroupVersionForDiscovery{version}, PreferredVersion: version}, VersionedResources: map[string][]metav1.APIResource{gv.Version: resources.APIResources}})
	}
	mapper := restmapper.NewDiscoveryRESTMapper(groups)
	for _, target := range targets {
		mapping, err := mapper.RESTMapping(target.kind.GroupKind(), target.kind.Version)
		if err != nil {
			return nil, err
		}
		if mapping.GroupVersionKind != target.kind || mapping.Resource != target.kind.GroupVersion().WithResource(target.resource) || mapping.Scope.Name() != meta.RESTScopeNameNamespace {
			return nil, fmt.Errorf("execution discovery returned unexpected resource or scope for %s", target.kind.Kind)
		}
	}
	return mapper, nil
}

func executionDiscoveryTransient(err error) bool {
	if apierrors.IsServiceUnavailable(err) || apierrors.IsTooManyRequests(err) || apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) || apierrors.IsNotFound(err) || meta.IsNoMatchError(err) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	var timeout net.Error
	return errors.As(err, &timeout) && timeout.Timeout()
}
