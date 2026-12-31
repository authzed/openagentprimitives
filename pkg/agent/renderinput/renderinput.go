// Package renderinput creates an ArtifactRender with its input attached, for
// every place the runner makes one. It owns one decision: whether the input
// travels inside the CR or is uploaded to the operator first.
package renderinput

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/authzed/openagentprimitives/pkg/agent/outage"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/memory/httpclient"
)

// InlineMax is the largest input sent inside the CR. Base64 adds a third and
// etcd refuses an object over about 1.5 MiB, so the hard ceiling is near
// 1.1 MiB; staying well under it keeps renders cheap to list and watch.
const InlineMax = 256 << 10 // 256 KiB

// Uploader stores the input of a render about to be created and returns the
// ref for its spec.payloadRef. *httpclient.Client is the production one.
type Uploader interface {
	UploadRenderInput(ctx context.Context, namespace, session, render string, data []byte) (ref string, err error)
}

// Create attaches payload to cr, which session owns, and creates it: inline up
// to InlineMax, otherwise uploaded and referenced. Both the upload and the
// create wait out an operator restart.
//
// cr's name must be unique to this call: it is also where the upload is stored.
// The ref always comes from the operator, never from a caller or the model.
//
// A nil up leaves a large payload inline, which works up to the API server's
// own object limit and fails there with its error. An upload whose create then
// fails is removed by the operator's sweep.
func Create(ctx context.Context, c client.Client, up Uploader, session string, cr *spiceboxv1alpha1.ArtifactRender, payload []byte) error {
	cr.Spec.Payload, cr.Spec.PayloadRef = payload, ""
	if len(payload) > InlineMax {
		if up == nil {
			slog.Info("no render-input uploader wired; sending a large payload inside the ArtifactRender, which the API server may refuse",
				"session", cr.Namespace+"/"+session, "render", cr.Name, "bytes", len(payload))
		} else {
			ref, err := upload(ctx, up, session, cr, payload)
			if err != nil {
				slog.Info("uploading a render's input failed",
					"session", cr.Namespace+"/"+session, "render", cr.Name, "bytes", len(payload), "err", err.Error())
				return fmt.Errorf("upload render input: %w", err)
			}
			cr.Spec.Payload, cr.Spec.PayloadRef = nil, ref
		}
	}
	return outage.Default.Create(ctx, c, cr)
}

// upload stores payload, waiting out an operator restart. Only a 4xx is final:
// the operator answered. The context bounds the total, because each attempt
// also retries briefly inside the client.
func upload(ctx context.Context, up Uploader, session string, cr *spiceboxv1alpha1.ArtifactRender, payload []byte) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, outage.Default.Budget)
	defer cancel()
	w := outage.Default.NewWaiter("write", "upload render input", "namespace", cr.Namespace, "name", cr.Name)
	for {
		ref, err := up.UploadRenderInput(ctx, cr.Namespace, session, cr.Name, payload)
		if err == nil {
			w.Admitted()
			return ref, nil
		}
		if code, answered := httpclient.StatusCode(err); answered && code < http.StatusInternalServerError {
			return "", err
		}
		if !w.Wait(ctx, err) {
			return "", err
		}
	}
}
