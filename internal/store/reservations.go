package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

const (
	ResActive     = "active"
	ResReleased   = "released"
	ResExpired    = "expired"
	ResOverridden = "overridden"
)

// ErrConflict is returned when a booking overlaps an existing active one.
var ErrConflict = errors.New("slot already reserved for that time window")

// ConflictError wraps ErrConflict with who already holds the clashing
// booking, so the UI can tell the requester who to go negotiate with.
type ConflictError struct {
	Username string
	Name     string
	Team     string
	Until    time.Time
}

func (e *ConflictError) Error() string { return ErrConflict.Error() }
func (e *ConflictError) Unwrap() error { return ErrConflict }

type Reservation struct {
	ID       int64
	Slot     string
	UserID   int64
	Username string
	Name     string
	Team     string
	Purpose  string
	// LinearURL stores one or more Linear issue URLs for this booking.
	// Single-URL bookings store the plain URL directly (legacy and 1-link
	// format); multi-URL bookings store a JSON string array. Use LinearLinks()
	// to read the list uniformly.
	LinearURL  string
	Start      time.Time
	End        time.Time
	Status     string
	CreatedAt  string
	ReleasedAt time.Time // zero if still active/never released
}

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

// EffectiveEnd is when the booking really stopped holding the env: its planned
// end, or the release time if it was released earlier. An expired booking also
// carries a released_at (the moment the platform noticed it was over), which
// is later than the planned end and must never be shown as the end.
func (r Reservation) EffectiveEnd() time.Time {
	if !r.ReleasedAt.IsZero() && r.ReleasedAt.Before(r.End) {
		return r.ReleasedAt
	}
	return r.End
}

// CreatedTime is when the booking was made.
func (r Reservation) CreatedTime() time.Time { return parseTime(r.CreatedAt) }

// LinearLinks returns all Linear issue URLs attached to this booking.
func (r Reservation) LinearLinks() []string { return ParseLinearURLs(r.LinearURL) }

// EncodeLinearURLs serializes one or more Linear URLs for storage in a
// linear_url column. A single URL is stored verbatim (compatible with legacy
// rows and single-link callers); multiple URLs are stored as a JSON array.
func EncodeLinearURLs(urls []string) string {
	var clean []string
	for _, u := range urls {
		if t := strings.TrimSpace(u); t != "" {
			clean = append(clean, t)
		}
	}
	switch len(clean) {
	case 0:
		return ""
	case 1:
		return clean[0]
	default:
		b, _ := json.Marshal(clean)
		return string(b)
	}
}

// ParseLinearURLs decodes a stored linear_url column (empty, single URL, or
// JSON array) into a slice of non-empty URLs.
func ParseLinearURLs(raw string) []string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	if strings.HasPrefix(s, "[") {
		var list []string
		if json.Unmarshal([]byte(s), &list) == nil {
			var out []string
			for _, u := range list {
				if t := strings.TrimSpace(u); t != "" {
					out = append(out, t)
				}
			}
			return out
		}
	}
	return []string{s}
}

// CreateReservation inserts an active booking after checking for overlap with
// other active bookings of the same slot. The check + insert run in one
// transaction so two simultaneous requests cannot both succeed.
func (s *Store) CreateReservation(slot string, userID int64, username, purpose string, start, end time.Time) (*Reservation, error) {
	return s.CreateReservationWithDetails(slot, userID, username, username, "", purpose, "", start, end)
}

// CreateReservationWithDetails inserts a booking with the display name,
// team, and Linear issue URL supplied by the requester after checking for
// overlap. linearURL validation (required, must look like a Linear issue
// link) is the web layer's responsibility; the store only persists it.
func (s *Store) CreateReservationWithDetails(slot string, userID int64, username, name, team, purpose, linearURL string, start, end time.Time) (*Reservation, error) {
	if !end.After(start) {
		return nil, errors.New("end time must be after start time")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	// Overlap: existing.start < new.end AND existing.end > new.start. Grab
	// who holds it too, so the caller can show "booked by X until Y" instead
	// of a generic conflict message.
	var otherUser, otherName, otherTeam string
	var otherEnd string
	err = tx.QueryRow(`
		SELECT username, name, team, end_time FROM reservations
		WHERE slot = ? AND status = 'active'
		  AND start_time < ? AND end_time > ?
		LIMIT 1`,
		slot, end.UTC().Format(time.RFC3339), start.UTC().Format(time.RFC3339)).
		Scan(&otherUser, &otherName, &otherTeam, &otherEnd)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err == nil {
		return nil, &ConflictError{Username: otherUser, Name: otherName, Team: otherTeam, Until: parseTime(otherEnd)}
	}

	now := nowUTC()
	res, err := tx.Exec(`
		INSERT INTO reservations
			(slot, user_id, username, name, team, purpose, linear_url, start_time, end_time, status, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'active', ?)`,
		slot, userID, username, name, team, purpose, linearURL,
		start.UTC().Format(time.RFC3339), end.UTC().Format(time.RFC3339), now)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &Reservation{
		ID: id, Slot: slot, UserID: userID, Username: username, Name: name, Team: team, Purpose: purpose,
		LinearURL: linearURL, Start: start, End: end, Status: ResActive, CreatedAt: now,
	}, nil
}

// ActiveForSlot returns the current active, non-expired reservation for a slot,
// or nil. It first lazily marks past-due active rows as expired.
func (s *Store) ActiveForSlot(slot string) (*Reservation, error) {
	s.ExpireDue()
	row := s.db.QueryRow(`
		SELECT id, slot, user_id, username, name, team, purpose, linear_url, start_time, end_time, status, created_at, released_at
		FROM reservations
		WHERE slot = ? AND status = 'active' AND start_time <= ? AND end_time > ?
		ORDER BY start_time LIMIT 1`,
		slot, nowUTC(), nowUTC())
	return scanRes(row)
}

// ListActive returns all active reservations (current + upcoming).
func (s *Store) ListActive() ([]Reservation, error) {
	s.ExpireDue()
	rows, err := s.db.Query(`
		SELECT id, slot, user_id, username, name, team, purpose, linear_url, start_time, end_time, status, created_at, released_at
		FROM reservations WHERE status = 'active' ORDER BY slot, start_time`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanResList(rows)
}

// ListForUser returns recent reservations made by a user.
func (s *Store) ListForUser(userID int64, limit int) ([]Reservation, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.Query(`
		SELECT id, slot, user_id, username, name, team, purpose, linear_url, start_time, end_time, status, created_at, released_at
		FROM reservations WHERE user_id = ? ORDER BY id DESC LIMIT ?`, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanResList(rows)
}

// historySortColumns maps a sort key from the UI to a safe SQL ORDER BY
// clause. Only whitelisted values are ever interpolated into the query.
var historySortColumns = map[string]string{
	"date_desc": "start_time DESC",
	"date_asc":  "start_time ASC",
	"slot_asc":  "slot ASC, start_time DESC",
	"slot_desc": "slot DESC, start_time DESC",
}

// ListHistory returns reservations (any status) whose window overlaps
// [from, to], optionally filtered to one slot and sorted by sortKey (see
// historySortColumns; defaults to date_desc) - used by the dashboard to show
// a rolling window of past/upcoming bookings across all slots, with the
// exact start/end time (not just whole-day), since a booking can be
// released early.
func (s *Store) ListHistory(from, to time.Time, slot, sortKey string) ([]Reservation, error) {
	s.ExpireDue()
	orderBy, ok := historySortColumns[sortKey]
	if !ok {
		orderBy = historySortColumns["date_desc"]
	}
	args := []any{to.UTC().Format(time.RFC3339), from.UTC().Format(time.RFC3339)}
	q := `
		SELECT id, slot, user_id, username, name, team, purpose, linear_url, start_time, end_time, status, created_at, released_at
		FROM reservations
		WHERE start_time < ? AND end_time > ?`
	if slot != "" {
		q += ` AND slot = ?`
		args = append(args, slot)
	}
	q += ` ORDER BY ` + orderBy
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanResList(rows)
}

func (s *Store) ReservationByID(id int64) (*Reservation, error) {
	row := s.db.QueryRow(`
		SELECT id, slot, user_id, username, name, team, purpose, linear_url, start_time, end_time, status, created_at, released_at
		FROM reservations WHERE id = ?`, id)
	return scanRes(row)
}

// Release ends a reservation with the given final status (released/overridden).
func (s *Store) Release(id int64, status string) error {
	r, err := s.db.Exec(`
		UPDATE reservations SET status = ?, released_at = ?
		WHERE id = ? AND status = 'active'`, status, nowUTC(), id)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return errors.New("reservation not active or not found")
	}
	return nil
}

// LastBookingEnds returns, per slot, when its most recent finished booking
// ended: the planned end, or the release time if it was released early.
func (s *Store) LastBookingEnds() (map[string]time.Time, error) {
	s.ExpireDue()
	rows, err := s.db.Query(`
		SELECT slot, MAX(CASE WHEN released_at IS NOT NULL AND released_at < end_time
		                      THEN released_at ELSE end_time END)
		FROM reservations WHERE status != 'active' GROUP BY slot`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var slot, end string
		if err := rows.Scan(&slot, &end); err != nil {
			return nil, err
		}
		out[slot] = parseTime(end)
	}
	return out, rows.Err()
}

// ExpireDue flags active reservations whose end_time has passed as expired.
func (s *Store) ExpireDue() {
	_, _ = s.db.Exec(`
		UPDATE reservations SET status = 'expired', released_at = ?
		WHERE status = 'active' AND end_time <= ?`, nowUTC(), nowUTC())
}

func scanRes(row rowScanner) (*Reservation, error) {
	var r Reservation
	var start, end string
	var released sql.NullString
	err := row.Scan(&r.ID, &r.Slot, &r.UserID, &r.Username, &r.Name, &r.Team, &r.Purpose, &r.LinearURL,
		&start, &end, &r.Status, &r.CreatedAt, &released)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	r.Start, r.End = parseTime(start), parseTime(end)
	if released.Valid {
		r.ReleasedAt = parseTime(released.String)
	}
	return &r, nil
}

func scanResList(rows *sql.Rows) ([]Reservation, error) {
	var out []Reservation
	for rows.Next() {
		var r Reservation
		var start, end string
		var released sql.NullString
		if err := rows.Scan(&r.ID, &r.Slot, &r.UserID, &r.Username, &r.Name, &r.Team, &r.Purpose, &r.LinearURL,
			&start, &end, &r.Status, &r.CreatedAt, &released); err != nil {
			return nil, err
		}
		r.Start, r.End = parseTime(start), parseTime(end)
		if released.Valid {
			r.ReleasedAt = parseTime(released.String)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
