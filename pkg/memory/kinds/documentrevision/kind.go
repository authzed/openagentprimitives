// Package documentrevision is the memory Kind for one revision of a named
// document kept on a resource: a series of append-only entries, one per
// revision, from which the current text is the highest revision present.
//
// There is no head entry. A mutable head would be a second thing to keep
// consistent with the revisions and a place for one session to silently
// rewrite what another wrote; instead each revision's ID is derived from the
// document name and revision number, so the next revision's ID is knowable
// and the latest one is found by probing (see Latest).
package documentrevision

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/authzed/openagentprimitives/pkg/memory"
)

// KindName is the registered name of this memory Kind.
const KindName = "document_revision"

// IDPrefix is the entry-id prefix.
const IDPrefix = "docrev-"

// MaxTextBytes caps one revision's text.
const MaxTextBytes = 256 << 10

// MaxSummaryBytes caps one revision's summary: a line saying what changed,
// not a second copy of the text outside MaxTextBytes.
const MaxSummaryBytes = 512

// ErrDocumentRevisionGap reports a write of a revision that is not the one
// after the document's latest.
var ErrDocumentRevisionGap = errors.New("memory: document revision is not the next one")

// ErrDocumentNotFound reports a read of a document, or of a revision of one,
// that the pool does not hold.
var ErrDocumentNotFound = errors.New("memory: no such document")

var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// Author names who wrote a revision. It comes from the writing session, never
// from a tool argument.
type Author struct {
	Session    string `json:"session"` // "<ns>/<name>"
	AgentClass string `json:"agentClass"`
	Subject    string `json:"subject"` // acting subject: "user:…", "service:…" or "agentsession:…"
}

// TextKey is the Content key a revision's text is stored under. A reader that
// needs a revision's name, number, summary or author but not its text names it
// in memory.Query.OmitContentKeys, so a listing does not read up to
// MaxTextBytes per revision to throw it away.
const TextKey = "text"

// Content is one document revision's payload.
type Content struct {
	Name     string `json:"name"`
	Revision int    `json:"revision"` // starts at 1
	Text     string `json:"text"`
	Summary  string `json:"summary"`
	Author   Author `json:"author"`
}

// ValidName reports whether name is an acceptable document name.
func ValidName(name string) error {
	if !namePattern.MatchString(name) {
		return fmt.Errorf("documentrevision: name %q must match %s", name, namePattern)
	}
	return nil
}

// EntryID is the deterministic entry ID of one revision of a named document.
// The name is hashed so the ID stays a fixed shape whatever the name holds.
func EntryID(name string, revision int) string {
	sum := sha256.Sum256([]byte(name))
	return IDPrefix + hex.EncodeToString(sum[:])[:16] + "-" + strconv.Itoa(revision)
}

// Validate checks a Content is storable.
func Validate(c Content) error {
	if err := ValidName(c.Name); err != nil {
		return err
	}
	if c.Revision < 1 {
		return fmt.Errorf("documentrevision: revision %d must be at least 1", c.Revision)
	}
	if len(c.Text) > MaxTextBytes {
		return fmt.Errorf("documentrevision: text is %d bytes, over the %d byte limit", len(c.Text), MaxTextBytes)
	}
	if strings.TrimSpace(c.Text) == "" {
		return errors.New("documentrevision: text is blank")
	}
	if len(c.Summary) > MaxSummaryBytes {
		return fmt.Errorf("documentrevision: summary is %d bytes, over the %d byte limit", len(c.Summary), MaxSummaryBytes)
	}
	return nil
}

// NewEntry builds one revision Entry ready to sign and store: Kind, the
// derived ID, CreatedAt stamped now, and the marshaled Content. Scope is left
// unset — it is a property of WHERE the entry is written, not of what it IS.
//
// The one place this Kind's Entry gets assembled: EntryID is derived from the
// content, and EntryDigest signs ID and CreatedAt along with everything else
// (pkg/memory/provenance/digest.go), so an entry built by hand with either
// missing signs a digest that cannot re-verify. Every writer of this Kind
// goes through here.
func NewEntry(c Content) (memory.Entry, error) {
	if err := Validate(c); err != nil {
		return memory.Entry{}, err
	}
	content, err := json.Marshal(c)
	if err != nil {
		return memory.Entry{}, fmt.Errorf("documentrevision: marshal content: %w", err)
	}
	return memory.Entry{
		Kind:      KindName,
		ID:        EntryID(c.Name, c.Revision),
		CreatedAt: time.Now().UTC(),
		Content:   content,
	}, nil
}

// Decode reads a document revision's Content back out of its Entry.
func Decode(e memory.Entry) (Content, error) {
	if e.Kind != KindName {
		return Content{}, fmt.Errorf("documentrevision: entry %q is kind %q, not %q", e.ID, e.Kind, KindName)
	}
	var c Content
	if err := json.Unmarshal(e.Content, &c); err != nil {
		return Content{}, fmt.Errorf("documentrevision: decode content: %w", err)
	}
	return c, nil
}

type Kind struct{}

func (Kind) Name() string     { return KindName }
func (Kind) IDPrefix() string { return IDPrefix }

// WriteAuthority: the agent authors revisions through its per-session memory
// bearer. SessionWritten is a claim about the THREAT model
// (memory.WriteAuthority's own doc): the session's agent loop is an acceptable
// author of this record. That holds only because nothing reads a document to
// make an authorization decision; a later session's model reads it like any
// other tool result. If a component ever reads documents to decide something,
// this must become ComponentWritten before it ships.
func (Kind) WriteAuthority() memory.WriteAuthority { return memory.SessionWritten }

// Retention: append-only. A document is multi-writer — every session holding
// write_document on the resource can revise it — so a mutable entry would let
// one session rewrite another's text with no trace, steering every future
// reader. A change is a new revision, never an edit to an old one.
func (Kind) Retention() memory.Retention {
	return memory.Retention{AppendOnly: true}
}

func (Kind) ContentSchema() reflect.Type { return reflect.TypeOf(Content{}) }

// IndexedFields: none. Revisions are never indexed for search; they are
// fetched by their derived ID.
func (Kind) IndexedFields() []string { return nil }

// ExcludedFromSearch: a revision is a whole document's text. Indexing it would
// send that text to the embedding provider on Postgres, and a ranked hit would
// hand it to any session that searches. It is fetched by derived ID instead.
func (Kind) ExcludedFromSearch() bool { return true }

func (Kind) NewScopeHooks(_ memory.Scope) memory.ScopeHooks { return hooks{} }

type hooks struct{}

func (hooks) OnSignal(_ context.Context, _ memory.Signal) error { return nil }

func init() { memory.RegisterKind(Kind{}) }
