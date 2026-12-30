package store

import (
	"encoding/json"
	"strings"
	"time"
)

type AuditEntry struct {
	ID            int64
	ActorUsername string
	Action        string
	ResourceType  string
	ResourceID    string
	Metadata      string
	CreatedAt     string
}

// CreatedTime parses CreatedAt (stored as RFC3339 UTC) into a time.Time.
func (e AuditEntry) CreatedTime() time.Time { return parseTime(e.CreatedAt) }

// AuditCategory groups related resource_type values for the /audit page's
// category filter, so "noisy" entries (every login/logout) can be excluded
// from a view or export that only cares about, say, bookings.
type AuditCategory struct {
	Key   string   // used in the ?cat= query param and CSV filenames
	Label string   // shown in the UI
	Types []string // audit_logs.resource_type values in this category
}

// AuditCategories lists every known category, covering every resource_type
// ever passed to Store.Audit across the codebase (see each package's calls
// to st.Audit). "session" (LOGIN/LOGOUT/SET_OWN_PASSWORD) is kept separate
// and labeled as noise, since it is by far the highest-volume, least
// interesting action for most audit review purposes - exactly what the admin
// wants to exclude by default.
var AuditCategories = []AuditCategory{
	{Key: "booking", Label: "Bookings", Types: []string{"reservation"}},
	{Key: "deploy", Label: "Deployments", Types: []string{"deployment"}},
	{Key: "env", Label: "Env power", Types: []string{"env"}},
	{Key: "discovery", Label: "Discovery", Types: []string{"discovery"}},
	{Key: "user", Label: "User management", Types: []string{"user"}},
	{Key: "settings", Label: "Settings", Types: []string{"setting", "slot", "audit"}},
	{Key: "session", Label: "Login/Logout (noise)", Types: []string{"session"}},
}

// resourceTypesFor returns the resource_type values for one or more category
// keys, ignoring unknown keys. An empty/nil input matches nothing (caller
// should treat that as "no category filter").
func resourceTypesFor(keys []string) []string {
	var out []string
	for _, k := range keys {
		for _, c := range AuditCategories {
			if c.Key == k {
				out = append(out, c.Types...)
			}
		}
	}
	return out
}

// Audit records a privileged or notable action. metadata may be nil.
func (s *Store) Audit(userID int64, actorUsername, action, resType, resID string, metadata map[string]any) error {
	var meta string
	if metadata != nil {
		if b, err := json.Marshal(metadata); err == nil {
			meta = string(b)
		}
	}
	var uid any
	if userID > 0 {
		uid = userID
	}
	_, err := s.db.Exec(`
		INSERT INTO audit_logs
			(user_id, actor_username, action, resource_type, resource_id, metadata, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		uid, actorUsername, action, resType, resID, meta, nowUTC())
	return err
}

// RecentAudit returns the most recent audit entries (up to limit).
func (s *Store) RecentAudit(limit int) ([]AuditEntry, error) {
	return s.SearchAudit("", limit)
}

// SearchAudit filters audit entries by a query matching actor/action/resource.
// An empty query returns the most recent entries. Kept as a thin wrapper
// around SearchAuditFiltered for existing callers/tests.
func (s *Store) SearchAudit(query string, limit int) ([]AuditEntry, error) {
	return s.SearchAuditFiltered(AuditFilter{Query: query, Limit: limit})
}

// AuditFilter narrows SearchAuditFiltered. Zero values mean "no restriction"
// on that dimension; From/To are inclusive bounds in UTC.
type AuditFilter struct {
	Query      string    // substring match on actor/action/resource/metadata
	Categories []string  // AuditCategory keys; empty = every category
	From       time.Time // zero = no lower bound
	To         time.Time // zero = no upper bound
	Limit      int       // <=0 = unbounded (used by CSV export)
	Offset     int       // rows to skip; only applied together with Limit
}

// SearchAuditFiltered is the single query behind both the /audit page and its
// CSV export: same filters, the page just also caps Limit. Entries are
// stored with created_at as RFC3339 UTC text, which sorts lexicographically
// the same as chronologically, so From/To compare directly as strings without
// needing SQLite date functions.
func (s *Store) SearchAuditFiltered(f AuditFilter) ([]AuditEntry, error) {
	var where []string
	var args []any

	if q := strings.TrimSpace(f.Query); q != "" {
		like := "%" + q + "%"
		where = append(where, `(actor_username LIKE ? OR action LIKE ? OR resource_type LIKE ?
			OR resource_id LIKE ? OR metadata LIKE ?)`)
		args = append(args, like, like, like, like, like)
	}
	if types := resourceTypesFor(f.Categories); len(types) > 0 {
		placeholders := make([]string, len(types))
		for i, t := range types {
			placeholders[i] = "?"
			args = append(args, t)
		}
		where = append(where, "resource_type IN ("+strings.Join(placeholders, ",")+")")
	}
	if !f.From.IsZero() {
		where = append(where, "created_at >= ?")
		args = append(args, f.From.UTC().Format(time.RFC3339))
	}
	if !f.To.IsZero() {
		where = append(where, "created_at <= ?")
		args = append(args, f.To.UTC().Format(time.RFC3339))
	}

	q := `SELECT id, actor_username, action, resource_type, resource_id, metadata, created_at FROM audit_logs`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	q += ` ORDER BY id DESC`
	if f.Limit > 0 {
		q += ` LIMIT ? OFFSET ?`
		args = append(args, f.Limit, max(f.Offset, 0))
	}

	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		if err := rows.Scan(&e.ID, &e.ActorUsername, &e.Action, &e.ResourceType,
			&e.ResourceID, &e.Metadata, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
