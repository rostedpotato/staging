package web

import (
	"encoding/csv"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"time"

	"parkee/staging-platform/internal/auth"
	"parkee/staging-platform/internal/store"
)

// auditDateLayout is the <input type="date"> value format used by the
// audit page's From/To filter fields.
const auditDateLayout = "2006-01-02"

// auditPageLimit caps how many rows the HTML page renders (CSV export has no
// such cap - see handleAuditExport).
const auditPageLimit = 300

// auditCategoryView is one checkbox in the category filter, with whether it
// is currently selected (so the template can pre-check it after a submit).
type auditCategoryView struct {
	store.AuditCategory
	Checked bool
}

type auditPage struct {
	Username   string
	IsAdmin    bool
	Entries    []store.AuditEntry
	Query      string
	From       string // yyyy-mm-dd, as typed
	To         string // yyyy-mm-dd, as typed
	Categories []auditCategoryView
	// ExportQuery carries the current filters (minus pagination) so the
	// "Export CSV" link can reuse exactly what's on screen. It is built from
	// scratch (not the raw request query string) and typed as template.URL
	// so html/template emits it as "k=v&k2=v2" instead of escaping the whole
	// thing into a single opaque value (which would 404 the export).
	ExportQuery template.URL
	Truncated   bool // true if Entries was capped by auditPageLimit
	Error       string
}

// buildExportQuery reconstructs a clean, html/template-safe query string from
// the parsed filter inputs (not r.URL.RawQuery - see ExportQuery's doc).
func buildExportQuery(q, from, to string, cats []string) template.URL {
	v := url.Values{}
	if q != "" {
		v.Set("q", q)
	}
	if from != "" {
		v.Set("from", from)
	}
	if to != "" {
		v.Set("to", to)
	}
	for _, c := range cats {
		v.Add("cat", c)
	}
	return template.URL(v.Encode())
}

// parseAuditFilter reads q/cat/from/to from the request into an
// store.AuditFilter, plus the raw from/to strings (for redisplaying the
// form) and the selected category keys (for the checkbox view). "to" is
// treated as inclusive through the end of that calendar day.
func parseAuditFilter(r *http.Request) (f store.AuditFilter, fromStr, toStr string, cats []string, err error) {
	q := r.URL.Query()
	f.Query = strings.TrimSpace(q.Get("q"))
	cats = q["cat"]
	f.Categories = cats

	fromStr = strings.TrimSpace(q.Get("from"))
	if fromStr != "" {
		t, perr := time.ParseInLocation(auditDateLayout, fromStr, bookingLoc)
		if perr != nil {
			return f, fromStr, toStr, cats, fmt.Errorf("invalid from date %q", fromStr)
		}
		f.From = t
	}
	toStr = strings.TrimSpace(q.Get("to"))
	if toStr != "" {
		t, perr := time.ParseInLocation(auditDateLayout, toStr, bookingLoc)
		if perr != nil {
			return f, fromStr, toStr, cats, fmt.Errorf("invalid to date %q", toStr)
		}
		// Inclusive through the end of the day the admin picked.
		f.To = t.Add(24*time.Hour - time.Nanosecond)
	}
	return f, fromStr, toStr, cats, nil
}

// categoryViews builds the checkbox list, marking any key in selected.
func categoryViews(selected []string) []auditCategoryView {
	sel := map[string]bool{}
	for _, k := range selected {
		sel[k] = true
	}
	out := make([]auditCategoryView, 0, len(store.AuditCategories))
	for _, c := range store.AuditCategories {
		out = append(out, auditCategoryView{AuditCategory: c, Checked: sel[c.Key]})
	}
	return out
}

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	f, fromStr, toStr, cats, err := parseAuditFilter(r)
	errMsg := ""
	var entries []store.AuditEntry
	if err != nil {
		errMsg = err.Error()
	} else {
		f.Limit = auditPageLimit + 1 // +1 so we can tell if it was truncated
		entries, err = s.st.SearchAuditFiltered(f)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	truncated := len(entries) > auditPageLimit
	if truncated {
		entries = entries[:auditPageLimit]
	}

	u := auth.UserFrom(r.Context())
	data := auditPage{
		Query:       f.Query,
		From:        fromStr,
		To:          toStr,
		Categories:  categoryViews(cats),
		Entries:     entries,
		ExportQuery: buildExportQuery(f.Query, fromStr, toStr, cats),
		Truncated:   truncated,
		Error:       errMsg,
	}
	if u != nil {
		data.Username = u.Username
		data.IsAdmin = true // route is admin-only
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if errMsg != "" {
		// Still render the page (with the bad input echoed back) rather than
		// a bare 400, so the admin can see and fix their date typo in place.
		w.WriteHeader(http.StatusBadRequest)
	}
	if err := s.tmpl.ExecuteTemplate(w, "audit.html", data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// handleAuditExport streams every matching audit entry as CSV, using the
// exact same filters as the HTML page (q/cat/from/to) but with NO row limit:
// leaving from/to empty exports the entire table, since SearchAuditFiltered
// only limits rows when Limit > 0.
func (s *Server) handleAuditExport(w http.ResponseWriter, r *http.Request) {
	f, _, _, _, err := parseAuditFilter(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	entries, err := s.st.SearchAuditFiltered(f)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	u := auth.UserFrom(r.Context())
	_ = s.st.Audit(u.ID, u.Username, "EXPORT_AUDIT_CSV", "audit", "",
		map[string]any{"rows": len(entries), "query": f.Query, "categories": f.Categories})

	filename := "audit-" + time.Now().In(bookingLoc).Format("2006-01-02-150405") + ".csv"
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))

	cw := csv.NewWriter(w)
	// time_utc stays first and unchanged (machine-readable, sortable, and
	// what existing consumers of this export expect); the local-time column
	// is appended at the end so it doesn't shift any existing column.
	_ = cw.Write([]string{"id", "time_utc", "actor", "action", "resource_type", "resource_id", "metadata", "time_local"})
	for _, e := range entries {
		local := ""
		if t := e.CreatedTime(); !t.IsZero() {
			local = t.In(bookingLoc).Format("2006-01-02 15:04:05 MST")
		}
		_ = cw.Write([]string{
			fmt.Sprintf("%d", e.ID), e.CreatedAt, e.ActorUsername, e.Action,
			e.ResourceType, e.ResourceID, e.Metadata, local,
		})
	}
	cw.Flush()
}
