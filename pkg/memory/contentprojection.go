package memory

import (
	"encoding/json"
	"fmt"
	"regexp"
)

var contentKeyRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// ValidContentKey reports whether key may be named in OmitContentKeys: a plain
// top-level identifier. The SQL backends render it into a JSON path or a
// jsonb key list, so anything with a dot, quote or bracket is refused rather
// than read as a path into nested content.
func ValidContentKey(key string) bool { return contentKeyRe.MatchString(key) }

// StripContentKeys returns content without the named top-level keys: the
// projection Query.OmitContentKeys asks a backend for, for a backend that
// holds Content as bytes rather than in a JSON column. Content that is not a
// JSON object, or names none of the keys, is returned unchanged.
//
// A projected entry is not the stored entry. Its Content no longer matches its
// Provenance, so it must never be verified, re-put, or compared with what the
// store holds; it exists to be read and dropped.
func StripContentKeys(content json.RawMessage, keys []string) json.RawMessage {
	if len(keys) == 0 || len(content) == 0 {
		return content
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(content, &obj); err != nil || obj == nil {
		return content
	}
	removed := false
	for _, k := range keys {
		if _, ok := obj[k]; ok {
			delete(obj, k)
			removed = true
		}
	}
	if !removed {
		return content
	}
	out, err := json.Marshal(obj)
	if err != nil {
		// Unreachable: every value was valid JSON a moment ago. Returning the
		// full content reads more than was asked, never less.
		return content
	}
	return out
}

// validateContentProjection refuses an OmitContentKeys entry that is not a
// plain key, wrapping ErrInvalidQuery: it blames the caller, so httpsrv
// answers 400 rather than 500 and the client does not retry it.
func validateContentProjection(keys []string) error {
	for _, k := range keys {
		if !ValidContentKey(k) {
			return fmt.Errorf("%w: OmitContentKeys entry %q is not a top-level content key", ErrInvalidQuery, k)
		}
	}
	return nil
}
