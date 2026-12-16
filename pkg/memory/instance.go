package memory

import "time"

// SessionInstance identifies one AgentSession object among all those that have
// held its namespace/name. A session's memory scope is keyed by name and its
// append-only records outlive the object, so a session created under a used
// name reads its predecessor's records too; Owns tells them apart.
type SessionInstance struct {
	// UID is the AgentSession's metadata.uid.
	UID string
	// CreatedAt is its metadata.creationTimestamp.
	CreatedAt time.Time
}

// Owns reports whether a record stamped with session UID stamp and written at
// `at` belongs to this session. A record that carries no stamp, because it was
// written before records carried one, is judged by time: it belongs unless it is
// older than the session. The zero SessionInstance owns every record.
func (s SessionInstance) Owns(stamp string, at time.Time) bool {
	if s.UID == "" {
		return true
	}
	if stamp != "" {
		return stamp == s.UID
	}
	return !at.Before(s.CreatedAt)
}
