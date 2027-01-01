// Package sandboxexecutionauthority observes installation credentials and durably
// fences attempts. Polling is a fallback; retained SessionHold objects are the
// source of truth even when their active interval fits between observations.
package sandboxexecutionauthority

import (
	"context"
	"math"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// +kubebuilder:rbac:groups=agentprimitives.authzed.com,resources=sandboxexecutionauthorities,verbs=get;list;watch
// +kubebuilder:rbac:groups=agentprimitives.authzed.com,resources=sandboxexecutionleases,verbs=get;list;create
// +kubebuilder:rbac:groups=agentprimitives.authzed.com,resources=sandboxexecutionauthorities/status;sandboxexecutionleases/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch

type Reconciler struct {
	Client       client.Client
	Reader       client.Reader
	Installation client.ObjectKey
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	enqueue := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: r.Installation}}
	})
	return ctrl.NewControllerManagedBy(mgr).For(&api.SandboxExecutionAuthority{}).Watches(&corev1.Secret{}, enqueue).Watches(&api.SessionHold{}, enqueue).Complete(r)
}
func (r *Reconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	a := &executionlease.KubernetesAuthority{Client: r.Client, Reader: r.Reader, Installation: r.Installation}
	install, err := a.ObserveInstallation(ctx)
	if err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	var leases api.SandboxExecutionLeaseList
	if err := r.Reader.List(ctx, &leases, client.InNamespace(r.Installation.Namespace)); err != nil {
		return ctrl.Result{}, err
	}
	for i := range leases.Items {
		lease := &leases.Items[i]
		if lease.Spec.AuthorityName != r.Installation.Name {
			continue
		}
		if lease.Status.Revoked {
			continue
		}
		if install == nil || !install.Status.Enabled || (lease.Status.AuthorityGeneration != 0 && (lease.Status.AuthorityGeneration != install.Status.AuthorityGeneration || lease.Status.InstallationUID != string(install.UID))) {
			lease.Status.Revoked = true
			if lease.Status.AuthorityGeneration < math.MaxInt64 {
				lease.Status.AuthorityGeneration++
			}
			lease.Status.Reason = "installation execution authority changed"
			if err := r.Client.Status().Update(ctx, lease); err != nil {
				return ctrl.Result{}, err
			}
		}
	}
	var holds api.SessionHoldList
	if err := r.Reader.List(ctx, &holds); err != nil {
		return ctrl.Result{}, err
	}
	for _, h := range holds.Items {
		var sess api.AgentSession
		ns := h.Spec.SessionRef.Namespace
		if ns == "" {
			ns = h.Namespace
		}
		if err := r.Reader.Get(ctx, client.ObjectKey{Namespace: ns, Name: h.Spec.SessionRef.Name}, &sess); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return ctrl.Result{}, err
		}
		if _, err := FenceSession(ctx, r.Client, r.Reader, &sess, []api.SessionHold{h}); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: executionlease.RenewalInterval}, nil
}

// FenceSession uses retained released-hold evidence, not active-hold sampling.
// ToolCall creation is API-server-authored; caller timestamps cannot make an old
// queued call appear post-release. Equal timestamp precision fences conservatively.
// Returns pending until every affected host termination is observed.
func FenceSession(ctx context.Context, c client.Client, reader client.Reader, sess *api.AgentSession, holds []api.SessionHold) (bool, error) {
	if len(holds) == 0 {
		return false, nil
	}
	var calls api.ToolCallList
	if err := reader.List(ctx, &calls, client.InNamespace(sess.Namespace)); err != nil {
		return false, err
	}
	affected := map[string]bool{}
	pending := false
	for _, tc := range calls.Items {
		e := tc.Status.Execution
		if e == nil || e.OwnerUID != sess.UID {
			continue
		}
		for _, h := range holds {
			if h.Spec.SessionRef.Name != sess.Name || (h.Spec.SessionRef.Namespace != "" && h.Spec.SessionRef.Namespace != sess.Namespace) {
				continue
			}
			fenced, err := executionlease.HoldFencesCall(ctx, reader, &h, tc.CreationTimestamp)
			if err != nil {
				return pending, err
			}
			if fenced {
				affected[string(tc.UID)] = true
				if e.TerminatedAt == nil {
					pending = true
				}
				break
			}
		}
	}
	if len(affected) == 0 {
		return false, nil
	}
	var leases api.SandboxExecutionLeaseList
	if err := reader.List(ctx, &leases); err != nil {
		return pending, err
	}
	for i := range leases.Items {
		lease := &leases.Items[i]
		if !affected[lease.Spec.Scope.ToolCallUID] || lease.Spec.Scope.OwnerUID != string(sess.UID) || lease.Status.Revoked {
			continue
		}
		lease.Status.Revoked = true
		if lease.Status.AuthorityGeneration < math.MaxInt64 {
			lease.Status.AuthorityGeneration++
		}
		lease.Status.Reason = "SessionHold permanently fenced this attempt"
		if err := c.Status().Update(ctx, lease); err != nil {
			return pending, err
		}
	}
	return pending, nil
}
