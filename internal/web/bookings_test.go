package web

import (
	"context"
	"net/url"
	"strings"
	"testing"
	"time"

	"parkee/staging-platform/internal/store"
)

func day(offset int) string { return time.Now().AddDate(0, 0, offset).Format("2006-01-02") }

func TestParseBookingRange(t *testing.T) {
	today := time.Now().In(bookingLoc)

	// Single day (no end date): 00:00:00 .. 23:59:59 of that day.
	s, e, err := parseBookingRange(day(1), "")
	if err != nil {
		t.Fatal(err)
	}
	if e.Sub(s) != 24*time.Hour-time.Second {
		t.Fatalf("single day span = %v", e.Sub(s))
	}

	// 14 days, both ends included: ends at 23:59:59 of the 14th day.
	s, e, err = parseBookingRange(day(1), day(14))
	if err != nil {
		t.Fatal(err)
	}
	if got := e.Sub(s); got != 14*24*time.Hour-time.Second {
		t.Fatalf("14-day span = %v", got)
	}
	if e.Hour() != 23 || e.Minute() != 59 || e.Second() != 59 {
		t.Fatalf("end should be 23:59:59, got %v", e)
	}

	// Starting today is allowed (only past days are rejected).
	if _, _, err := parseBookingRange(today.Format("2006-01-02"), ""); err != nil {
		t.Fatalf("today should be bookable: %v", err)
	}

	for name, c := range map[string][2]string{
		"missing start":  {"", day(3)},
		"bad start":      {"nope", ""},
		"bad end":        {day(1), "31-12-2026"},
		"end before":     {day(5), day(2)},
		"past start":     {day(-1), day(3)},
		"over the limit": {day(1), day(1 + maxBookingDays)}, // maxBookingDays+1 days
	} {
		if _, _, err := parseBookingRange(c[0], c[1]); err == nil {
			t.Fatalf("%s: want error", name)
		}
	}
	// Exactly the limit is fine.
	if _, _, err := parseBookingRange(day(1), day(maxBookingDays)); err != nil {
		t.Fatalf("exactly %d days should be allowed: %v", maxBookingDays, err)
	}
}

func TestBookingPage_GroupsStagingAndAutomation(t *testing.T) {
	ts, st := newTestServer(t, "ho", "dev-09")
	if err := st.ApplyEnvChanges([]store.EnvChange{{Name: "0vt", Server: store.ServerAutomation, Kind: "new"}}); err != nil {
		t.Fatal(err)
	}
	u := provisionAndLogin(t, ts, st, "qa", store.RoleEngineering)
	page := body(t, u, ts.URL+"/bookings")

	sIdx := strings.Index(page, `<optgroup label="Staging">`)
	aIdx := strings.Index(page, `<optgroup label="Staging Automation">`)
	if sIdx < 0 || aIdx < 0 || sIdx > aIdx {
		t.Fatalf("want Staging group before Staging Automation group (staging=%d automation=%d)", sIdx, aIdx)
	}
	stagingGroup, autoGroup := page[sIdx:aIdx], page[aIdx:]
	if !strings.Contains(stagingGroup, `value="ho"`) || !strings.Contains(stagingGroup, `value="dev-09"`) {
		t.Fatal("staging envs missing from the Staging group")
	}
	if strings.Contains(stagingGroup, `value="0vt"`) {
		t.Fatal("automation env leaked into the Staging group")
	}
	if !strings.Contains(autoGroup, `value="0vt"`) || strings.Contains(autoGroup, `value="ho"`) {
		t.Fatal("0vt must be only in the Staging Automation group")
	}
	for _, want := range []string{`name="name" maxlength="120" required`, `name="team" maxlength="120" required`, `name="purpose" placeholder="e.g. Payment QA" maxlength="200" required`, `id="bookCal"`, `type="hidden" name="startDate"`, `type="hidden" name="endDate"`} {
		if !strings.Contains(page, want) {
			t.Fatalf("booking form missing %s", want)
		}
	}
}

func TestBookingCreate_DateRange(t *testing.T) {
	ts, st := newTestServer(t, "ho")
	u := provisionAndLogin(t, ts, st, "qa", store.RoleEngineering)
	other := provisionAndLogin(t, ts, st, "dev", store.RoleEngineering)

	// 14-day booking.
	r := post(t, u, ts.URL+"/bookings/create", url.Values{
		"slot": {"ho"}, "name": {"Brian"}, "team": {"QA"}, "startDate": {day(1)}, "endDate": {day(14)}, "purpose": {"regression"}, "linearUrl": {"https://linear.app/x/y-1"}})
	r.Body.Close()
	if loc := r.Header.Get("Location"); !strings.Contains(loc, "notice=") {
		t.Fatalf("14-day booking should succeed, redirect=%q", loc)
	}
	active, _ := st.ListActive()
	if len(active) != 1 || active[0].End.Sub(active[0].Start) != 14*24*time.Hour-time.Second {
		t.Fatalf("stored booking wrong: %+v", active)
	}
	if active[0].Name != "Brian" || active[0].Team != "QA" || active[0].Username != "qa" {
		t.Fatalf("booking should preserve display details and account username: %+v", active[0])
	}

	// Any day inside that range is taken for someone else; the day after is free.
	r = post(t, other, ts.URL+"/bookings/create", url.Values{"slot": {"ho"}, "name": {"Devi"}, "team": {"QA"}, "startDate": {day(7)}, "purpose": {"smoke"}, "linearUrl": {"https://linear.app/x/y-1"}})
	r.Body.Close()
	if loc := r.Header.Get("Location"); !strings.Contains(loc, "already+booked+by+Brian") {
		t.Fatalf("overlap inside the range must be refused, redirect=%q", loc)
	}
	r = post(t, other, ts.URL+"/bookings/create", url.Values{"slot": {"ho"}, "name": {"Devi"}, "team": {"QA"}, "startDate": {day(15)}, "purpose": {"smoke"}, "linearUrl": {"https://linear.app/x/y-1"}})
	r.Body.Close()
	if loc := r.Header.Get("Location"); !strings.Contains(loc, "notice=") {
		t.Fatalf("the day after the range should be free, redirect=%q", loc)
	}

	// Over the limit is refused with a clear message.
	r = post(t, u, ts.URL+"/bookings/create", url.Values{
		"slot": {"ho"}, "name": {"Brian"}, "team": {"QA"}, "startDate": {day(40)}, "endDate": {day(40 + maxBookingDays)}, "purpose": {"regression"}, "linearUrl": {"https://linear.app/x/y-1"}})
	r.Body.Close()
	if loc := r.Header.Get("Location"); !strings.Contains(loc, "at+most+30+days") {
		t.Fatalf("too-long booking must be refused, redirect=%q", loc)
	}
}

func TestBookingCreate_ConflictFallsBackToUsernameWhenNameIsEmpty(t *testing.T) {
	ts, st := newTestServer(t, "ho")
	provisionAndLogin(t, ts, st, "legacy-owner", store.RoleEngineering)
	requester := provisionAndLogin(t, ts, st, "qa", store.RoleEngineering)
	owner, err := st.UserByUsername("legacy-owner")
	if err != nil {
		t.Fatal(err)
	}

	start, end, err := parseBookingRange(day(1), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateReservationWithDetails("ho", owner.ID, owner.Username, "", "", "legacy", "https://linear.app/x/y-1", start, end); err != nil {
		t.Fatal(err)
	}

	r := post(t, requester, ts.URL+"/bookings/create", url.Values{
		"slot": {"ho"}, "name": {"QA User"}, "team": {"QA"}, "startDate": {day(1)}, "purpose": {"smoke"}, "linearUrl": {"https://linear.app/x/y-1"}})
	r.Body.Close()
	if loc := r.Header.Get("Location"); !strings.Contains(loc, "already+booked+by+legacy-owner") {
		t.Fatalf("empty booking name should fall back to username, redirect=%q", loc)
	}
}

func TestBookingPage_SendsBookedDaysPerSlot(t *testing.T) {
	ts, st := newTestServer(t, "ho", "dev-09")
	owner := provisionAndLogin(t, ts, st, "budi", store.RoleEngineering)
	viewer := provisionAndLogin(t, ts, st, "qa", store.RoleEngineering)

	// A hostile purpose must not be able to break out of the <script> block.
	evil := `</script><script>alert("x")</script>`
	r := post(t, owner, ts.URL+"/bookings/create", url.Values{
		"slot": {"ho"}, "name": {"Budi"}, "team": {"Platform"}, "startDate": {day(2)}, "endDate": {day(4)}, "purpose": {evil}, "linearUrl": {"https://linear.app/x/y-1"}})
	r.Body.Close()
	r = post(t, owner, ts.URL+"/bookings/create", url.Values{"slot": {"dev-09"}, "name": {"Budi"}, "team": {"Platform"}, "startDate": {day(6)}, "purpose": {"regression"}, "linearUrl": {"https://linear.app/x/y-1"}})
	r.Body.Close()

	page := body(t, viewer, ts.URL+"/bookings")
	i := strings.Index(page, "var booked = ")
	if i < 0 {
		t.Fatal("page has no booked-days data")
	}
	data := page[i : i+strings.Index(page[i:], ";\n")]

	for _, want := range []string{`"ho":[`, `"dev-09":[`, `"name":"Budi"`, `"team":"Platform"`, `"s":"` + day(2) + `"`, `"e":"` + day(4) + `"`, `"mine":false`} {
		if !strings.Contains(data, want) {
			t.Fatalf("booked data missing %s:\n%s", want, data)
		}
	}
	if strings.Contains(page, evil) || strings.Contains(page, `<script>alert("x")`) {
		t.Fatal("purpose leaked into the page unescaped")
	}

	// The owner sees their own booking flagged as theirs.
	if own := body(t, owner, ts.URL+"/bookings"); !strings.Contains(own, `"mine":true`) {
		t.Fatal(`owner's booking should have "mine":true`)
	}
	// An env nobody booked has no entry.
	if strings.Contains(data, `"0vt":`) {
		t.Fatal("unbooked env must not appear in the data")
	}
}

// TestBookingCreate_RequiresLinearURL checks a booking cannot be created
// without a Linear issue link, and that the link must look like a real
// linear.app URL (not just any non-empty text).
func TestBookingCreate_RequiresLinearURL(t *testing.T) {
	ts, st := newTestServer(t, "ho")
	u := provisionAndLogin(t, ts, st, "qa", store.RoleEngineering)

	r := post(t, u, ts.URL+"/bookings/create", url.Values{
		"slot": {"ho"}, "name": {"Brian"}, "team": {"QA"}, "startDate": {day(1)}, "purpose": {"regression"}})
	r.Body.Close()
	if loc := r.Header.Get("Location"); !strings.Contains(loc, "error=") {
		t.Fatalf("booking without a Linear link should be rejected, got %s", loc)
	}
	if n, _ := st.ListActive(); len(n) != 0 {
		t.Fatal("no booking should have been created")
	}

	r = post(t, u, ts.URL+"/bookings/create", url.Values{
		"slot": {"ho"}, "name": {"Brian"}, "team": {"QA"}, "startDate": {day(1)}, "purpose": {"regression"},
		"linearUrl": {"https://example.com/not-linear"}})
	r.Body.Close()
	if loc := r.Header.Get("Location"); !strings.Contains(loc, "error=") {
		t.Fatalf("booking with a non-linear.app link should be rejected, got %s", loc)
	}

	r = post(t, u, ts.URL+"/bookings/create", url.Values{
		"slot": {"ho"}, "name": {"Brian"}, "team": {"QA"}, "startDate": {day(1)}, "purpose": {"regression"},
		"linearUrl": {"https://linear.app/team/issue/ABC-123"}})
	r.Body.Close()
	if loc := r.Header.Get("Location"); !strings.Contains(loc, "notice=") {
		t.Fatalf("booking with a valid Linear link should succeed, got %s", loc)
	}
	active, _ := st.ListActive()
	if len(active) != 1 || active[0].LinearURL != "https://linear.app/team/issue/ABC-123" {
		t.Fatalf("Linear URL not stored: %+v", active)
	}
}

// TestDashboard_LinearDropdownShowsOwnerAndCoOwners checks the dashboard
// slotcard's Linear dropdown lists the booking owner first, then every
// approved co-owner, each with their own Linear link.
func TestDashboard_LinearDropdownShowsOwnerAndCoOwners(t *testing.T) {
	srv, ts, st := newTestServerFull(t, nil, "ho")
	owner := provisionAndLogin(t, ts, st, "qa1", store.RoleEngineering)
	eng := provisionAndLogin(t, ts, st, "eng1", store.RoleEngineering)

	r := post(t, owner, ts.URL+"/bookings/create", url.Values{
		"slot": {"ho"}, "name": {"QA One"}, "team": {"team-qa"}, "startDate": {day(0)}, "purpose": {"testing"},
		"linearUrl": {"https://linear.app/x/owner-issue"}})
	r.Body.Close()
	active, _ := st.ListActive()
	if len(active) != 1 {
		t.Fatalf("expected one active booking, got %d", len(active))
	}
	resID := active[0].ID

	r = post(t, eng, ts.URL+"/bookings/collab/request", url.Values{
		"id": {itoa(resID)}, "name": {"eng1"}, "team": {"team-eng"}, "linearUrl": {"https://linear.app/x/eng-issue"}})
	r.Body.Close()
	c := collabFor(t, st, resID, "eng1")
	r = post(t, owner, ts.URL+"/bookings/collab/decide", url.Values{"id": {itoa(c.ID)}, "decision": {"approve"}})
	r.Body.Close()

	srv.refreshStatus(context.Background())
	page := body(t, owner, ts.URL+"/")
	if !strings.Contains(page, "https://linear.app/x/owner-issue") {
		t.Fatalf("owner's Linear link missing from dashboard: %s", page)
	}
	if !strings.Contains(page, "https://linear.app/x/eng-issue") {
		t.Fatalf("co-owner's Linear link missing from dashboard: %s", page)
	}
	if !strings.Contains(page, "eng1 (team-eng)") {
		t.Fatalf("co-owner's name missing from dashboard dropdown: %s", page)
	}
}

func TestBookingCreate_MultipleLinearURLs(t *testing.T) {
	ts, st := newTestServer(t, "ho")
	u := provisionAndLogin(t, ts, st, "qa", store.RoleEngineering)

	// Booking form renders the "+ Add Linear link" button.
	formPage := body(t, u, ts.URL+"/bookings")
	if !strings.Contains(formPage, "add-linear-btn") || !strings.Contains(formPage, "+ Add Linear link") {
		t.Fatalf("booking form missing add-linear button")
	}

	// Submitting 2 valid links + 1 blank extra input + 1 duplicate succeeds,
	// stores both unique links, and ignores the blank/duplicate.
	r := post(t, u, ts.URL+"/bookings/create", url.Values{
		"slot":      {"ho"},
		"name":      {"Brian"},
		"team":      {"QA"},
		"startDate": {day(1)},
		"purpose":   {"regression"},
		"linearUrl": {
			"https://linear.app/parkee/issue/ABC-123/first",
			"",
			"https://linear.app/parkee/issue/DEF-456/second",
			"https://linear.app/parkee/issue/ABC-123/first",
		},
	})
	loc := r.Header.Get("Location")
	r.Body.Close()
	if !strings.Contains(loc, "notice=") {
		t.Fatalf("multi-Linear booking should succeed, got %s", loc)
	}

	active, _ := st.ListActive()
	if len(active) != 1 {
		t.Fatalf("expected 1 booking, got %d", len(active))
	}
	links := active[0].LinearLinks()
	if len(links) != 2 || links[0] != "https://linear.app/parkee/issue/ABC-123/first" || links[1] != "https://linear.app/parkee/issue/DEF-456/second" {
		t.Fatalf("stored LinearLinks = %v", links)
	}

	// Both issue keys show up in the bookings table.
	bookingsPage := body(t, u, ts.URL+"/bookings")
	if !strings.Contains(bookingsPage, "ABC-123") || !strings.Contains(bookingsPage, "DEF-456") {
		t.Fatalf("expected both issue keys on /bookings table:\n%s", bookingsPage)
	}

	// Invalid 2nd link rejects the whole booking.
	r = post(t, u, ts.URL+"/bookings/create", url.Values{
		"slot":      {"ho"},
		"name":      {"Brian"},
		"team":      {"QA"},
		"startDate": {day(5)},
		"purpose":   {"regression"},
		"linearUrl": {"https://linear.app/parkee/issue/ABC-123", "https://evil.example.com/nope"},
	})
	loc = r.Header.Get("Location")
	r.Body.Close()
	if !strings.Contains(loc, "error=") {
		t.Fatalf("invalid 2nd Linear URL should be rejected, got %s", loc)
	}

	// Exceeding maxLinearLinksPerUser (10) is rejected.
	var tooMany []string
	for i := 0; i < maxLinearLinksPerUser+1; i++ {
		tooMany = append(tooMany, "https://linear.app/parkee/issue/CAP-"+itoa(int64(i+1)))
	}
	r = post(t, u, ts.URL+"/bookings/create", url.Values{
		"slot":      {"ho"},
		"name":      {"Brian"},
		"team":      {"QA"},
		"startDate": {day(6)},
		"purpose":   {"regression"},
		"linearUrl": tooMany,
	})
	loc = r.Header.Get("Location")
	r.Body.Close()
	if !strings.Contains(loc, "error=") {
		t.Fatalf("exceeding max Linear links should be rejected, got %s", loc)
	}
}

func TestDashboard_LinearDropdownShowsMultipleLinksPerUser(t *testing.T) {
	srv, ts, st := newTestServerFull(t, nil, "ho")
	owner := provisionAndLogin(t, ts, st, "qa1", store.RoleEngineering)
	eng := provisionAndLogin(t, ts, st, "eng1", store.RoleEngineering)

	r := post(t, owner, ts.URL+"/bookings/create", url.Values{
		"slot": {"ho"}, "name": {"QA One"}, "team": {"team-qa"}, "startDate": {day(0)}, "purpose": {"testing"},
		"linearUrl": {
			"https://linear.app/parkee/issue/QA-101/task-one",
			"https://linear.app/parkee/issue/QA-102/task-two",
		},
	})
	r.Body.Close()
	active, _ := st.ListActive()
	resID := active[0].ID

	r = post(t, eng, ts.URL+"/bookings/collab/request", url.Values{
		"id":   {itoa(resID)},
		"name": {"eng1"},
		"team": {"team-eng"},
		"linearUrl": {
			"https://linear.app/parkee/issue/ENG-201/backend",
			"https://linear.app/parkee/issue/ENG-202/fix",
		},
	})
	r.Body.Close()
	c := collabFor(t, st, resID, "eng1")
	r = post(t, owner, ts.URL+"/bookings/collab/decide", url.Values{"id": {itoa(c.ID)}, "decision": {"approve"}})
	r.Body.Close()

	srv.refreshStatus(context.Background())
	page := body(t, owner, ts.URL+"/")
	for _, want := range []string{
		"https://linear.app/parkee/issue/QA-101/task-one",
		"https://linear.app/parkee/issue/QA-102/task-two",
		"https://linear.app/parkee/issue/ENG-201/backend",
		"https://linear.app/parkee/issue/ENG-202/fix",
		"QA-101 ↗", "QA-102 ↗", "ENG-201 ↗", "ENG-202 ↗",
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("dashboard dropdown missing %q:\n%s", want, page)
		}
	}
}
