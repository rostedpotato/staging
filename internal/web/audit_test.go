package web

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"parkee/staging-platform/internal/store"
)

func TestAudit_RBAC(t *testing.T) {
	ts, st := newTestServer(t)
	admin := provisionAndLogin(t, ts, st, "boss", store.RoleAdmin)
	eng := provisionAndLogin(t, ts, st, "dev", store.RoleEngineering)

	r, _ := admin.Get(ts.URL + "/audit")
	if r.StatusCode != http.StatusOK {
		t.Fatalf("admin /audit: want 200, got %d", r.StatusCode)
	}
	r.Body.Close()

	r, _ = eng.Get(ts.URL + "/audit")
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("eng /audit: want 403, got %d", r.StatusCode)
	}
	r.Body.Close()
}

func TestAudit_Search(t *testing.T) {
	ts, st := newTestServer(t)
	admin := provisionAndLogin(t, ts, st, "boss", store.RoleAdmin)
	_ = provisionAndLogin(t, ts, st, "dev", store.RoleEngineering)

	// Generate an auditable action: promote dev -> admin (writes SET_ROLE).
	dev, _ := st.UserByUsername("dev")
	post(t, admin, ts.URL+"/admin/users/role",
		url.Values{"id": {itoa(dev.ID)}, "role": {"admin"}}).Body.Close()

	// Search matches the SET_ROLE action.
	page := body(t, admin, ts.URL+"/audit?q=SET_ROLE")
	if !strings.Contains(page, "SET_ROLE") {
		t.Fatal("search q=SET_ROLE should list the SET_ROLE entry")
	}
	if !strings.Contains(page, "dev") {
		t.Fatal("SET_ROLE entry should reference dev in metadata")
	}

	// Search by actor email returns their LOGIN entries.
	page = body(t, admin, ts.URL+"/audit?q=boss")
	if !strings.Contains(page, "LOGIN") {
		t.Fatal("search by actor should list their LOGIN entry")
	}

	// A query that matches nothing yields no rows.
	page = body(t, admin, ts.URL+"/audit?q=zzz_no_match_zzz")
	if strings.Contains(page, "SET_ROLE") || strings.Contains(page, "LOGIN") {
		t.Fatal("non-matching query should return no audit rows")
	}
}

// TestAudit_CategoryFilter checks that checking "Bookings" hides login/logout
// noise, and that checking "Login/Logout" shows only session entries.
func TestAudit_CategoryFilter(t *testing.T) {
	ts, st := newTestServer(t, "dev-04")
	admin := provisionAndLogin(t, ts, st, "boss", store.RoleAdmin)

	// Generate a RESERVE (resource_type=reservation) entry alongside the
	// LOGIN entries already produced by provisionAndLogin.
	post(t, admin, ts.URL+"/bookings/create", url.Values{
		"slot": {"dev-04"}, "name": {"Boss"}, "team": {"QA"}, "purpose": {"test"},
		"startDate": {"2031-01-01"}, "endDate": {"2031-01-01"}, "linearUrl": {"https://linear.app/x/y-1"}}).Body.Close()

	// Unfiltered: both LOGIN and RESERVE show up.
	page := body(t, admin, ts.URL+"/audit")
	if !strings.Contains(page, "LOGIN") || !strings.Contains(page, "RESERVE") {
		t.Fatal("unfiltered audit should show both LOGIN and RESERVE")
	}

	// cat=booking: RESERVE shown, LOGIN hidden.
	page = body(t, admin, ts.URL+"/audit?cat=booking")
	if !strings.Contains(page, "RESERVE") {
		t.Fatal("cat=booking should show RESERVE")
	}
	if strings.Contains(page, ">LOGIN<") {
		t.Fatal("cat=booking must exclude LOGIN noise")
	}

	// cat=session: LOGIN shown, RESERVE hidden.
	page = body(t, admin, ts.URL+"/audit?cat=session")
	if !strings.Contains(page, "LOGIN") {
		t.Fatal("cat=session should show LOGIN")
	}
	if strings.Contains(page, "RESERVE") {
		t.Fatal("cat=session must exclude RESERVE")
	}
}

// TestAudit_DateRangeFilter checks the From/To date filter narrows results,
// and that a malformed date is rejected instead of silently ignored.
func TestAudit_DateRangeFilter(t *testing.T) {
	ts, st := newTestServer(t)
	admin := provisionAndLogin(t, ts, st, "boss", store.RoleAdmin)

	future := time.Now().AddDate(1, 0, 0).Format("2006-01-02")
	page := body(t, admin, ts.URL+"/audit?from="+future)
	if strings.Contains(page, "LOGIN") {
		t.Fatal("from=far future should exclude today's LOGIN entry")
	}

	past := time.Now().AddDate(-1, 0, 0).Format("2006-01-02")
	page = body(t, admin, ts.URL+"/audit?from="+past)
	if !strings.Contains(page, "LOGIN") {
		t.Fatal("from=far past should still include today's LOGIN entry")
	}

	resp, _ := admin.Get(ts.URL + "/audit?from=not-a-date")
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed from date: want 400, got %d", resp.StatusCode)
	}
	if !strings.Contains(body, "invalid") {
		t.Fatalf("expected an error message about the invalid date, got: %s", body)
	}
}

// TestAuditExport_RBAC checks only admins can export, and CSV export is
// disallowed for non-admins just like the page itself.
func TestAuditExport_RBAC(t *testing.T) {
	ts, st := newTestServer(t)
	admin := provisionAndLogin(t, ts, st, "boss", store.RoleAdmin)
	eng := provisionAndLogin(t, ts, st, "dev", store.RoleEngineering)

	r, _ := admin.Get(ts.URL + "/audit/export")
	if r.StatusCode != http.StatusOK {
		t.Fatalf("admin /audit/export: want 200, got %d", r.StatusCode)
	}
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/csv") {
		t.Fatalf("Content-Type = %q, want text/csv", ct)
	}
	r.Body.Close()

	r, _ = eng.Get(ts.URL + "/audit/export")
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("eng /audit/export: want 403, got %d", r.StatusCode)
	}
	r.Body.Close()
}

// TestAuditExport_AllDataAndFiltered checks exporting with no filter returns
// every row (unlimited, unlike the 300-row page cap), and that exporting with
// cat=booking only includes reservation rows.
func TestAuditExport_AllDataAndFiltered(t *testing.T) {
	ts, st := newTestServer(t, "dev-04")
	admin := provisionAndLogin(t, ts, st, "boss", store.RoleAdmin)

	post(t, admin, ts.URL+"/bookings/create", url.Values{
		"slot": {"dev-04"}, "name": {"Boss"}, "team": {"QA"}, "purpose": {"test"},
		"startDate": {"2031-02-01"}, "endDate": {"2031-02-01"}, "linearUrl": {"https://linear.app/x/y-1"}}).Body.Close()

	resp, err := admin.Get(ts.URL + "/audit/export")
	if err != nil {
		t.Fatal(err)
	}
	csvBody := readBody(t, resp)
	if !strings.HasPrefix(csvBody, "id,time_utc,actor,action,resource_type,resource_id,metadata,time_local") {
		t.Fatalf("unexpected CSV header: %s", firstLine(csvBody))
	}
	if !strings.Contains(csvBody, "RESERVE") || !strings.Contains(csvBody, "LOGIN") {
		t.Fatal("unfiltered export should include both RESERVE and LOGIN")
	}

	resp, err = admin.Get(ts.URL + "/audit/export?cat=booking")
	if err != nil {
		t.Fatal(err)
	}
	csvBody = readBody(t, resp)
	if !strings.Contains(csvBody, "RESERVE") {
		t.Fatal("filtered export should include RESERVE")
	}
	if strings.Contains(csvBody, "LOGIN") {
		t.Fatal("cat=booking export must exclude LOGIN noise")
	}

	// The export itself is audited.
	page := body(t, admin, ts.URL+"/audit?q=EXPORT_AUDIT_CSV")
	if !strings.Contains(page, "EXPORT_AUDIT_CSV") {
		t.Fatal("the export action itself should be audited")
	}
}

// Timestamps on admin pages must be shown in local time (WIB in production),
// not the raw RFC3339 UTC strings they are stored as.
func TestAdminPages_ShowLocalTimeNotUTC(t *testing.T) {
	ts, st := newTestServer(t, "dev-04")
	admin := provisionAndLogin(t, ts, st, "boss", store.RoleAdmin)

	zone := time.Now().Local().Format("MST")
	rawUTC := regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z`)

	// LOGIN audit row + last_login were just written by provisionAndLogin.
	u, _ := st.UserByUsername("boss")
	if !u.LastLogin.Valid {
		t.Fatal("expected last_login to be set after login")
	}
	wantLocal := u.LastLoginTime().Local().Format("2006-01-02 15:04")

	for _, path := range []string{"/audit", "/admin/users", "/admin/discovery"} {
		page := body(t, admin, ts.URL+path)
		if !strings.Contains(page, "("+zone+")") {
			t.Errorf("%s: expected a %q column header", path, "("+zone+")")
		}
		// Raw UTC may only appear inside a title="..." tooltip, never as cell text.
		stripped := regexp.MustCompile(`title="[^"]*"`).ReplaceAllString(page, "")
		if m := rawUTC.FindString(stripped); m != "" {
			t.Errorf("%s: raw UTC timestamp %q rendered as text", path, m)
		}
	}
	if page := body(t, admin, ts.URL+"/admin/users"); !strings.Contains(page, wantLocal) {
		t.Errorf("/admin/users: expected last login %q in local time", wantLocal)
	}
	if strings.Contains(body(t, admin, ts.URL+"/audit"), "Time (UTC)") {
		t.Error("/audit: header must no longer say UTC")
	}
}

func firstLine(s string) string {
	if i := strings.Index(s, "\n"); i >= 0 {
		return s[:i]
	}
	return s
}

func TestAudit_PagingAndReadableDetails(t *testing.T) {
	ts, st := newTestServer(t)
	admin := provisionAndLogin(t, ts, st, "boss", store.RoleAdmin)
	_ = st.Audit(0, "qa", "RESERVE", "reservation", "1", map[string]any{
		"slot": "oldest-env", "linearUrls": []string{"https://linear.app/t/issue/QA-1"}})

	page := body(t, admin, ts.URL+"/audit?cat=booking")
	for _, want := range []string{"Booked env", "oldest-env", `href="https://linear.app/t/issue/QA-1"`} {
		if !strings.Contains(page, want) {
			t.Errorf("audit page missing %q", want)
		}
	}
	if strings.Contains(page, "Older →") {
		t.Error("a single page must not offer an older one")
	}

	for i := 0; i < auditPageSize; i++ {
		_ = st.Audit(0, "qa", "RELEASE", "reservation", "2", map[string]any{"slot": "newer-env"})
	}
	first := body(t, admin, ts.URL+"/audit?cat=booking")
	if strings.Contains(first, "oldest-env") || !strings.Contains(first, "cat=booking&amp;page=2") {
		t.Error("page 1 must hold the newest rows and link to page 2 keeping the filters")
	}
	second := body(t, admin, ts.URL+"/audit?cat=booking&page=2")
	if !strings.Contains(second, "oldest-env") || !strings.Contains(second, "← Newer") {
		t.Error("page 2 must hold the oldest row and link back")
	}
}

func TestAudit_HideLoginLogoutKeepsEverythingElse(t *testing.T) {
	ts, st := newTestServer(t)
	admin := provisionAndLogin(t, ts, st, "boss", store.RoleAdmin)
	_ = st.Audit(0, "boss", "EXPORT_AUDIT_CSV", "audit", "", nil)

	var cats []string
	for _, c := range store.AuditCategories {
		if c.Key != "session" {
			cats = append(cats, "cat="+c.Key)
		}
	}
	page := body(t, admin, ts.URL+"/audit?"+strings.Join(cats, "&"))
	if !strings.Contains(page, "EXPORT_AUDIT_CSV") {
		t.Error("hiding login/logout must not hide CSV export entries")
	}
	if strings.Contains(page, ">LOGIN<") {
		t.Error("login entries must be hidden")
	}
}
