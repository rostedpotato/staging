package store

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

// bookSlot creates an active whole-range booking for a provisioned user.
func bookSlot(t *testing.T, st *Store, slot, username string, start, end time.Time) (*User, *Reservation) {
	t.Helper()
	u, err := st.CreateUser(username, username, RoleEngineering, "TempPass123!")
	if err != nil {
		t.Fatal(err)
	}
	res, err := st.CreateReservationWithDetails(slot, u.ID, u.Username, u.Username, "team-x", "testing", "https://linear.app/x/y-1", start, end)
	if err != nil {
		t.Fatal(err)
	}
	return u, res
}

func TestRequestCollaborator_HappyPath(t *testing.T) {
	st := newTestStore(t)
	now := time.Now()
	_, res := bookSlot(t, st, "dev-01", "qa1", now, now.Add(24*time.Hour))
	eng, err := st.CreateUser("eng1", "Eng One", RoleEngineering, "TempPass123!")
	if err != nil {
		t.Fatal(err)
	}

	c, err := st.RequestCollaborator(res.ID, eng.ID, eng.Username, eng.Name, "team-y", "https://linear.app/x/y-1")
	if err != nil {
		t.Fatal(err)
	}
	if c.Status != CollabPending {
		t.Fatalf("status = %q, want pending", c.Status)
	}

	// Owner is already a holder; the pending co-owner is not yet.
	if ok, _ := st.IsHolder(*res, eng.ID); ok {
		t.Fatal("pending co-owner must not be a holder yet")
	}

	if err := st.DecideCollaborator(c.ID, true, res.UserID); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.IsHolder(*res, eng.ID); err != nil || !ok {
		t.Fatalf("approved co-owner must be a holder: ok=%v err=%v", ok, err)
	}
	// Owner remains a holder too.
	if ok, _ := st.IsHolder(*res, res.UserID); !ok {
		t.Fatal("owner must remain a holder")
	}
}

func TestRequestCollaborator_OwnerCannotRequestOwnBooking(t *testing.T) {
	st := newTestStore(t)
	now := time.Now()
	owner, res := bookSlot(t, st, "dev-01", "qa1", now, now.Add(24*time.Hour))

	_, err := st.RequestCollaborator(res.ID, owner.ID, owner.Username, owner.Name, "team-x", "https://linear.app/x/y-1")
	if !errors.Is(err, ErrCollabIsOwner) {
		t.Fatalf("got %v, want ErrCollabIsOwner", err)
	}
}

// TestRequestCollaborator_MultipleActiveAllowed checks the current behavior:
// several different users may each have their own active (pending/approved)
// co-owner request on the same booking at once, up to
// MaxCollaboratorsPerReservation. (Prior to the multi-co-owner change, a
// second user's request was rejected while any one request was pending; now
// only a given USER's own second request is rejected - see
// TestRequestCollaborator_SameUserCannotDoubleRequest - and the booking-wide
// cap is MaxCollaboratorsPerReservation, see TestRequestCollaborator_MaxCap.)
func TestRequestCollaborator_MultipleActiveAllowed(t *testing.T) {
	st := newTestStore(t)
	now := time.Now()
	_, res := bookSlot(t, st, "dev-01", "qa1", now, now.Add(24*time.Hour))
	eng1, _ := st.CreateUser("eng1", "Eng One", RoleEngineering, "TempPass123!")
	eng2, _ := st.CreateUser("eng2", "Eng Two", RoleEngineering, "TempPass123!")

	if _, err := st.RequestCollaborator(res.ID, eng1.ID, eng1.Username, eng1.Name, "t", "https://linear.app/x/y-1"); err != nil {
		t.Fatal(err)
	}
	// A different user's request while the first is still pending is allowed.
	if _, err := st.RequestCollaborator(res.ID, eng2.ID, eng2.Username, eng2.Name, "t", "https://linear.app/x/y-1"); err != nil {
		t.Fatalf("second user's request should be allowed, got %v", err)
	}
}

// TestRequestCollaborator_SameUserCannotDoubleRequest checks a single user
// cannot hold two active requests on the same booking at once.
func TestRequestCollaborator_SameUserCannotDoubleRequest(t *testing.T) {
	st := newTestStore(t)
	now := time.Now()
	_, res := bookSlot(t, st, "dev-01", "qa1", now, now.Add(24*time.Hour))
	eng1, _ := st.CreateUser("eng1", "Eng One", RoleEngineering, "TempPass123!")

	if _, err := st.RequestCollaborator(res.ID, eng1.ID, eng1.Username, eng1.Name, "t", "https://linear.app/x/y-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RequestCollaborator(res.ID, eng1.ID, eng1.Username, eng1.Name, "t", "https://linear.app/x/y-1"); !errors.Is(err, ErrCollabExists) {
		t.Fatalf("got %v, want ErrCollabExists for a second request from the same user", err)
	}
}

// TestRequestCollaborator_MaxCap checks the booking-wide cap
// (MaxCollaboratorsPerReservation) is enforced once enough distinct users
// have an active request.
func TestRequestCollaborator_MaxCap(t *testing.T) {
	st := newTestStore(t)
	now := time.Now()
	_, res := bookSlot(t, st, "dev-01", "qa1", now, now.Add(24*time.Hour))
	for i := 0; i < MaxCollaboratorsPerReservation; i++ {
		username := fmt.Sprintf("cap-user-%d", i)
		u, err := st.CreateUser(username, username, RoleEngineering, "TempPass123!")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.RequestCollaborator(res.ID, u.ID, u.Username, u.Name, "t", "https://linear.app/x/y-1"); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	one, err := st.CreateUser("overflow", "Overflow", RoleEngineering, "TempPass123!")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RequestCollaborator(res.ID, one.ID, one.Username, one.Name, "t", "https://linear.app/x/y-1"); !errors.Is(err, ErrCollabFull) {
		t.Fatalf("got %v, want ErrCollabFull once the cap is reached", err)
	}
}

func TestRequestCollaborator_NewRequestAllowedAfterPreviousGone(t *testing.T) {
	st := newTestStore(t)
	now := time.Now()
	_, res := bookSlot(t, st, "dev-01", "qa1", now, now.Add(24*time.Hour))
	eng1, _ := st.CreateUser("eng1", "Eng One", RoleEngineering, "TempPass123!")
	eng2, _ := st.CreateUser("eng2", "Eng Two", RoleEngineering, "TempPass123!")

	c1, err := st.RequestCollaborator(res.ID, eng1.ID, eng1.Username, eng1.Name, "t", "https://linear.app/x/y-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DecideCollaborator(c1.ID, false, res.UserID); err != nil { // rejected
		t.Fatal(err)
	}
	// Rejected is no longer "active"; a new request from the same user must
	// be allowed again.
	if _, err := st.RequestCollaborator(res.ID, eng1.ID, eng1.Username, eng1.Name, "t", "https://linear.app/x/y-1"); err != nil {
		t.Fatalf("new request after rejection: %v", err)
	}

	// Approve eng2 too (a second, distinct co-owner), then have them leave
	// (revoke); a new request from eng2 must then be allowed again.
	c2, err := st.RequestCollaborator(res.ID, eng2.ID, eng2.Username, eng2.Name, "t", "https://linear.app/x/y-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DecideCollaborator(c2.ID, true, res.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RequestCollaborator(res.ID, eng2.ID, eng2.Username, eng2.Name, "t", "https://linear.app/x/y-1"); !errors.Is(err, ErrCollabExists) {
		t.Fatalf("got %v, want ErrCollabExists for eng2's own second request while already approved", err)
	}
	if err := st.RevokeCollaborator(c2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RequestCollaborator(res.ID, eng2.ID, eng2.Username, eng2.Name, "t", "https://linear.app/x/y-1"); err != nil {
		t.Fatalf("new request after revoke: %v", err)
	}
}

func TestRequestCollaborator_InactiveReservationRejected(t *testing.T) {
	st := newTestStore(t)
	now := time.Now()
	_, res := bookSlot(t, st, "dev-01", "qa1", now, now.Add(24*time.Hour))
	eng, _ := st.CreateUser("eng1", "Eng One", RoleEngineering, "TempPass123!")

	if err := st.Release(res.ID, ResReleased); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RequestCollaborator(res.ID, eng.ID, eng.Username, eng.Name, "t", "https://linear.app/x/y-1"); err == nil {
		t.Fatal("expected error requesting co-ownership of a released booking")
	}
}

func TestDecideCollaborator_OnlyPendingCanBeDecided(t *testing.T) {
	st := newTestStore(t)
	now := time.Now()
	_, res := bookSlot(t, st, "dev-01", "qa1", now, now.Add(24*time.Hour))
	eng, _ := st.CreateUser("eng1", "Eng One", RoleEngineering, "TempPass123!")
	c, err := st.RequestCollaborator(res.ID, eng.ID, eng.Username, eng.Name, "t", "https://linear.app/x/y-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DecideCollaborator(c.ID, true, res.UserID); err != nil {
		t.Fatal(err)
	}
	// Deciding again must fail: no longer pending.
	if err := st.DecideCollaborator(c.ID, true, res.UserID); !errors.Is(err, ErrCollabNotFound) {
		t.Fatalf("got %v, want ErrCollabNotFound", err)
	}
	if err := st.DecideCollaborator(99999, true, res.UserID); !errors.Is(err, ErrCollabNotFound) {
		t.Fatalf("unknown id: got %v, want ErrCollabNotFound", err)
	}
}

func TestRevokeCollaborator_OnlyApprovedCanBeRevoked(t *testing.T) {
	st := newTestStore(t)
	now := time.Now()
	_, res := bookSlot(t, st, "dev-01", "qa1", now, now.Add(24*time.Hour))
	eng, _ := st.CreateUser("eng1", "Eng One", RoleEngineering, "TempPass123!")
	c, err := st.RequestCollaborator(res.ID, eng.ID, eng.Username, eng.Name, "t", "https://linear.app/x/y-1")
	if err != nil {
		t.Fatal(err)
	}
	// Still pending: revoke must fail (use DecideCollaborator to reject instead).
	if err := st.RevokeCollaborator(c.ID); !errors.Is(err, ErrCollabNotFound) {
		t.Fatalf("got %v, want ErrCollabNotFound", err)
	}
	if err := st.DecideCollaborator(c.ID, true, res.UserID); err != nil {
		t.Fatal(err)
	}
	if err := st.RevokeCollaborator(c.ID); err != nil {
		t.Fatal(err)
	}
	if ok, _ := st.IsHolder(*res, eng.ID); ok {
		t.Fatal("revoked co-owner must no longer be a holder")
	}
	// Revoking again must fail: no longer approved.
	if err := st.RevokeCollaborator(c.ID); !errors.Is(err, ErrCollabNotFound) {
		t.Fatalf("second revoke: got %v, want ErrCollabNotFound", err)
	}
}

func TestIsHolder_InactiveReservationHasNoHolders(t *testing.T) {
	st := newTestStore(t)
	now := time.Now()
	owner, res := bookSlot(t, st, "dev-01", "qa1", now, now.Add(24*time.Hour))
	eng, _ := st.CreateUser("eng1", "Eng One", RoleEngineering, "TempPass123!")
	c, err := st.RequestCollaborator(res.ID, eng.ID, eng.Username, eng.Name, "t", "https://linear.app/x/y-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DecideCollaborator(c.ID, true, res.UserID); err != nil {
		t.Fatal(err)
	}
	if err := st.Release(res.ID, ResReleased); err != nil {
		t.Fatal(err)
	}
	released, err := st.ReservationByID(res.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := st.IsHolder(*released, owner.ID); ok {
		t.Fatal("released booking: owner must no longer be a holder")
	}
	if ok, _ := st.IsHolder(*released, eng.ID); ok {
		t.Fatal("released booking: co-owner must no longer be a holder")
	}
}

func TestIsHolder_StrangerIsNotAHolder(t *testing.T) {
	st := newTestStore(t)
	now := time.Now()
	_, res := bookSlot(t, st, "dev-01", "qa1", now, now.Add(24*time.Hour))
	stranger, _ := st.CreateUser("stranger", "Stranger", RoleEngineering, "TempPass123!")
	if ok, err := st.IsHolder(*res, stranger.ID); err != nil || ok {
		t.Fatalf("ok=%v err=%v, want false/nil", ok, err)
	}
}

func TestPendingRequestsForOwner(t *testing.T) {
	st := newTestStore(t)
	now := time.Now()
	owner, res := bookSlot(t, st, "dev-01", "qa1", now, now.Add(24*time.Hour))
	eng, _ := st.CreateUser("eng1", "Eng One", RoleEngineering, "TempPass123!")

	if list, err := st.PendingRequestsForOwner(owner.ID); err != nil || len(list) != 0 {
		t.Fatalf("list=%v err=%v, want empty", list, err)
	}
	if _, err := st.RequestCollaborator(res.ID, eng.ID, eng.Username, eng.Name, "t", "https://linear.app/x/y-1"); err != nil {
		t.Fatal(err)
	}
	list, err := st.PendingRequestsForOwner(owner.ID)
	if err != nil || len(list) != 1 || list[0].UserID != eng.ID {
		t.Fatalf("list=%+v err=%v", list, err)
	}
}

func TestCollaboratorsForReservations_ApprovedOnly(t *testing.T) {
	st := newTestStore(t)
	now := time.Now()
	_, res1 := bookSlot(t, st, "dev-01", "qa1", now, now.Add(24*time.Hour))
	_, res2 := bookSlot(t, st, "dev-02", "qa2", now, now.Add(24*time.Hour))
	eng, _ := st.CreateUser("eng1", "Eng One", RoleEngineering, "TempPass123!")

	c, err := st.RequestCollaborator(res1.ID, eng.ID, eng.Username, eng.Name, "t", "https://linear.app/x/y-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DecideCollaborator(c.ID, true, res1.UserID); err != nil {
		t.Fatal(err)
	}

	m, err := st.CollaboratorsForReservations([]int64{res1.ID, res2.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(m) != 1 {
		t.Fatalf("map=%+v, want exactly res1", m)
	}
	if got := m[res1.ID]; len(got) != 1 || got[0].UserID != eng.ID {
		t.Fatalf("res1 entry = %+v", got)
	}
	if _, ok := m[res2.ID]; ok {
		t.Fatal("res2 must have no collaborator rows")
	}

	// Empty input must not error and must return an empty map.
	if m2, err := st.CollaboratorsForReservations(nil); err != nil || len(m2) != 0 {
		t.Fatalf("m2=%v err=%v", m2, err)
	}
}

// Pending requests must be included (the bookings page needs them to render
// Approve/Reject and "waiting" states), but rejected/revoked history must not
// leak into this batch view.
func TestCollaboratorsForReservations_PendingIncluded_HistoryExcluded(t *testing.T) {
	st := newTestStore(t)
	now := time.Now()
	_, res1 := bookSlot(t, st, "dev-01", "qa1", now, now.Add(24*time.Hour))
	_, res2 := bookSlot(t, st, "dev-02", "qa2", now, now.Add(24*time.Hour))
	_, res3 := bookSlot(t, st, "dev-03", "qa3", now, now.Add(24*time.Hour))
	eng1, _ := st.CreateUser("eng1", "Eng One", RoleEngineering, "TempPass123!")
	eng2, _ := st.CreateUser("eng2", "Eng Two", RoleEngineering, "TempPass123!")
	eng3, _ := st.CreateUser("eng3", "Eng Three", RoleEngineering, "TempPass123!")

	// res1: pending request (never decided).
	if _, err := st.RequestCollaborator(res1.ID, eng1.ID, eng1.Username, eng1.Name, "t", "https://linear.app/x/y-1"); err != nil {
		t.Fatal(err)
	}
	// res2: rejected request (history, must be excluded).
	c2, err := st.RequestCollaborator(res2.ID, eng2.ID, eng2.Username, eng2.Name, "t", "https://linear.app/x/y-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DecideCollaborator(c2.ID, false, res2.UserID); err != nil {
		t.Fatal(err)
	}
	// res3: approved then revoked (history, must be excluded).
	c3, err := st.RequestCollaborator(res3.ID, eng3.ID, eng3.Username, eng3.Name, "t", "https://linear.app/x/y-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DecideCollaborator(c3.ID, true, res3.UserID); err != nil {
		t.Fatal(err)
	}
	if err := st.RevokeCollaborator(c3.ID); err != nil {
		t.Fatal(err)
	}

	m, err := st.CollaboratorsForReservations([]int64{res1.ID, res2.ID, res3.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(m) != 1 {
		t.Fatalf("map=%+v, want only res1 (pending); res2/res3 are history", m)
	}
	if got := m[res1.ID]; len(got) != 1 || got[0].Status != CollabPending {
		t.Fatalf("res1 entry = %+v", got)
	}
}

func TestMyCollaboratorRequest(t *testing.T) {
	st := newTestStore(t)
	now := time.Now()
	_, res := bookSlot(t, st, "dev-01", "qa1", now, now.Add(24*time.Hour))
	eng, _ := st.CreateUser("eng1", "Eng One", RoleEngineering, "TempPass123!")

	if c, err := st.MyCollaboratorRequest(res.ID, eng.ID); err != nil || c != nil {
		t.Fatalf("c=%v err=%v, want nil", c, err)
	}
	if _, err := st.RequestCollaborator(res.ID, eng.ID, eng.Username, eng.Name, "t", "https://linear.app/x/y-1"); err != nil {
		t.Fatal(err)
	}
	c, err := st.MyCollaboratorRequest(res.ID, eng.ID)
	if err != nil || c == nil || c.Status != CollabPending {
		t.Fatalf("c=%+v err=%v", c, err)
	}
}

func TestCollaboratorsForReservation_KeepsHistory(t *testing.T) {
	st := newTestStore(t)
	now := time.Now()
	_, res := bookSlot(t, st, "dev-01", "qa1", now, now.Add(24*time.Hour))
	eng1, _ := st.CreateUser("eng1", "Eng One", RoleEngineering, "TempPass123!")
	eng2, _ := st.CreateUser("eng2", "Eng Two", RoleEngineering, "TempPass123!")

	c1, _ := st.RequestCollaborator(res.ID, eng1.ID, eng1.Username, eng1.Name, "t", "https://linear.app/x/y-1")
	_ = st.DecideCollaborator(c1.ID, false, res.UserID)
	c2, _ := st.RequestCollaborator(res.ID, eng2.ID, eng2.Username, eng2.Name, "t", "https://linear.app/x/y-1")
	_ = st.DecideCollaborator(c2.ID, true, res.UserID)

	list, err := st.CollaboratorsForReservation(res.ID)
	if err != nil || len(list) != 2 {
		t.Fatalf("list=%+v err=%v, want 2 historical rows", list, err)
	}
}

func TestEncodeParseLinearURLs(t *testing.T) {
	if got := EncodeLinearURLs(nil); got != "" {
		t.Fatalf("empty encode = %q", got)
	}
	if got := EncodeLinearURLs([]string{"https://linear.app/a/1"}); got != "https://linear.app/a/1" {
		t.Fatalf("single encode = %q, want verbatim URL", got)
	}
	multi := EncodeLinearURLs([]string{"https://linear.app/a/1", "  ", "https://linear.app/a/2"})
	got := ParseLinearURLs(multi)
	if len(got) != 2 || got[0] != "https://linear.app/a/1" || got[1] != "https://linear.app/a/2" {
		t.Fatalf("multi roundtrip = %v", got)
	}
	if legacy := ParseLinearURLs("https://linear.app/legacy/1"); len(legacy) != 1 || legacy[0] != "https://linear.app/legacy/1" {
		t.Fatalf("legacy single-URL parse = %v", legacy)
	}
	if empty := ParseLinearURLs(""); len(empty) != 0 {
		t.Fatalf("empty parse = %v", empty)
	}
}
