package artifactstore

import (
	"errors"
	"fmt"
	"strings"
)

// RequireSessionScope returns nil only when ref resolves, in store, to a key
// under "<namespace>/<session>/" — the layout every session-owned artifact is
// written under, and the prefix a per-session token is allowed to read.
//
// It exists for the operator's own reads and deletes on a ref a CR names. The
// operator holds an unrestricted Store, so a ref taken from a spec without this
// check lets whoever wrote the spec reach any session's artifacts through the
// operator. Keys are compared raw: every backend treats a key as a literal
// object name, so "ns/a/../b/x" is its own object, not "ns/b/x".
//
// Fails closed on everything it cannot establish — a nil store, an empty
// namespace or session, and a ref that does not resolve in this store (a
// foreign base, a malformed ref). An unparseable ref proves nothing about who
// owns it.
func RequireSessionScope(store Store, namespace, session string, ref Ref) error {
	if store == nil {
		return errors.New("no artifact store configured, so the scope of an artifact ref cannot be established")
	}
	if namespace == "" || session == "" {
		return fmt.Errorf("artifact ref %q cannot be scoped to a session: namespace %q / session %q is incomplete", ref, namespace, session)
	}
	key, err := store.Key(ref)
	if err != nil {
		return fmt.Errorf("artifact ref %q does not resolve in this artifact store, so it cannot be shown to belong to %s/%s: %w",
			ref, namespace, session, err)
	}
	want := namespace + "/" + session + "/"
	if !strings.HasPrefix(key, want) {
		return fmt.Errorf("artifact %q belongs to another session (key %q is not under %q)", ref, key, want)
	}
	return nil
}

// RenderInputPrefix opens the key of every render input a session runner
// uploaded for one of its own ArtifactRenders. The area is top-level rather
// than under "<ns>/<session>/" so that nothing else can write into it and one
// List finds every object in it: an underscore is not legal in a Kubernetes
// namespace, so no "<ns>/…" key starts this way, and only the operator's upload
// route builds a key here.
const RenderInputPrefix = "_render-input/"

// WorkshopRenderInputDir is the directory under "<ns>/<session>/" where the
// workshop draft route stores the private copy of a bundle each draft render
// reads. It is shared so the controller recognizes exactly what that route
// writes.
const WorkshopRenderInputDir = "workshop-draft-render"

// RenderInputKey is the one key the input of the named ArtifactRender, owned
// by namespace/session, may be uploaded to. The operator derives it; a runner
// chooses only the name of its own render.
//
// Binding the key to the render's name is what keeps two renders from sharing
// an upload: object names are unique in a namespace, so deleting one render's
// input can never take another's.
func RenderInputKey(namespace, session, render string) string {
	return RenderInputPrefix + namespace + "/" + session + "/" + render
}

// ParseRenderInputKey is the inverse of RenderInputKey. ok is false for any key
// that function could not have produced.
func ParseRenderInputKey(key string) (namespace, session, render string, ok bool) {
	rest, found := strings.CutPrefix(key, RenderInputPrefix)
	if !found {
		return "", "", "", false
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", "", "", false
	}
	return parts[0], parts[1], parts[2], true
}

// RequireRenderInput returns nil only when ref is exactly the uploaded input of
// the named ArtifactRender owned by namespace/session. It fails closed like
// RequireSessionScope: a nil store, an empty part and a ref that does not
// resolve in this store are all refusals.
func RequireRenderInput(store Store, namespace, session, render string, ref Ref) error {
	if store == nil {
		return errors.New("no artifact store configured, so an uploaded render input cannot be recognized")
	}
	if namespace == "" || session == "" || render == "" {
		return fmt.Errorf("artifact ref %q cannot be matched to a render: namespace %q / session %q / render %q is incomplete", ref, namespace, session, render)
	}
	key, err := store.Key(ref)
	if err != nil {
		return fmt.Errorf("artifact ref %q does not resolve in this artifact store: %w", ref, err)
	}
	if want := RenderInputKey(namespace, session, render); key != want {
		return fmt.Errorf("artifact %q is not the input uploaded for render %s/%s (key %q, want %q)", ref, namespace, render, key, want)
	}
	return nil
}
