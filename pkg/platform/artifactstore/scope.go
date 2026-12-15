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
