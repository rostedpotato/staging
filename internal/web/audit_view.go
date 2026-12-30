package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"parkee/staging-platform/internal/store"
)

// This file turns raw audit entries into what the /audit page shows: a
// readable action, its target, and the metadata as labelled values instead of
// one long JSON string. The raw JSON stays available per row.

type auditDetail struct{ Label, Value string }

type auditRow struct {
	store.AuditEntry
	Day       string // set only on the first row of a day
	Clock     string
	Title     string // readable action
	Tone      string // CSS modifier: good, warn, bad or ""
	Target    string
	TargetURL string
	Details   []auditDetail
	Links     []string // Linear issue links
	ActorURL  string   // the same filters, searching for this actor
}

var auditActions = map[string]struct{ title, tone string }{
	"RESERVE":           {"Booked env", "good"},
	"RELEASE":           {"Released booking", ""},
	"OVERRIDE":          {"Overrode booking", "warn"},
	"REQUEST_COLLAB":    {"Asked to join", ""},
	"APPROVE_COLLAB":    {"Approved co-owner", "good"},
	"REJECT_COLLAB":     {"Rejected co-owner", "warn"},
	"LEAVE_COLLAB":      {"Left as co-owner", ""},
	"REVOKE_COLLAB":     {"Removed co-owner", "warn"},
	"DEPLOY":            {"Deployed", "good"},
	"ROLLBACK":          {"Rolled back", "warn"},
	"LOGIN":             {"Signed in", ""},
	"LOGOUT":            {"Signed out", ""},
	"SET_OWN_PASSWORD":  {"Changed own password", ""},
	"CREATE_USER":       {"Created user", "good"},
	"RESET_PASSWORD":    {"Reset password", "warn"},
	"SET_ROLE":          {"Changed role", "warn"},
	"SET_STATUS":        {"Changed user status", "warn"},
	"CREATE_MANUAL_ENV": {"Added env", "good"},
	"UPDATE_MANUAL_ENV": {"Edited env", ""},
	"DELETE_MANUAL_ENV": {"Deleted env", "bad"},
	"RUN_DISCOVERY":     {"Ran discovery", ""},
	"APPLY_DISCOVERY":   {"Applied discovery", "good"},
	"DISCARD_DISCOVERY": {"Discarded discovery", ""},
	"SET_AUTO_POWER":    {"Changed auto power", "warn"},
	"EXPORT_AUDIT_CSV":  {"Exported audit CSV", ""},
}

var auditKeyLabels = map[string]string{
	"start": "From", "end": "Until", "name": "Name", "team": "Team",
	"purpose": "Purpose", "owner": "Owner", "requester": "Requester",
	"revoked": "Removed", "role": "Role", "status": "Status",
	"reason": "Reason", "error": "Error", "ref": "Ref", "refType": "Ref type",
	"from": "From deployment", "server": "Server", "rows": "Rows",
}

// auditHidden are keys already shown elsewhere (target) or of no use to a
// reader (internal ids).
var auditHidden = map[string]bool{"slot": true, "service": true, "username": true, "collabID": true, "linearUrls": true}

func buildAuditRows(entries []store.AuditEntry, filters url.Values) []auditRow {
	rows := make([]auditRow, 0, len(entries))
	prevDay := ""
	for _, e := range entries {
		row := auditRow{AuditEntry: e, Title: e.Action}
		if a, ok := auditActions[e.Action]; ok {
			row.Title, row.Tone = a.title, a.tone
		} else if strings.HasSuffix(e.Action, "_FAILED") {
			row.Title, row.Tone = strings.ReplaceAll(e.Action, "_", " "), "bad"
		} else {
			row.Title = strings.ReplaceAll(e.Action, "_", " ")
		}
		if t := e.CreatedTime(); !t.IsZero() {
			local := t.In(bookingLoc)
			row.Clock = local.Format("15:04:05")
			if day := local.Format("Monday, 2 January 2006"); day != prevDay {
				row.Day, prevDay = day, day
			}
		}

		meta := map[string]any{}
		dec := json.NewDecoder(bytes.NewReader([]byte(e.Metadata)))
		dec.UseNumber()
		_ = dec.Decode(&meta)
		row.Target, row.TargetURL = auditTarget(e, meta)

		if list, ok := meta["linearUrls"].([]any); ok {
			for _, v := range list {
				if u, ok := v.(string); ok && u != "" {
					row.Links = append(row.Links, u)
				}
			}
		}
		keys := make([]string, 0, len(meta))
		for k := range meta {
			if !auditHidden[k] {
				keys = append(keys, k)
			}
		}
		// Alphabetical, except that a booking reads "From" before "Until".
		rank := func(k string) string {
			if k == "end" {
				return "start~"
			}
			return k
		}
		sort.Slice(keys, func(i, j int) bool { return rank(keys[i]) < rank(keys[j]) })
		for _, k := range keys {
			v := auditValue(meta[k])
			if v == "" {
				continue
			}
			label := auditKeyLabels[k]
			if label == "" {
				label = k
			}
			row.Details = append(row.Details, auditDetail{label, v})
		}

		q := url.Values{}
		for k, v := range filters {
			q[k] = v
		}
		q.Set("q", e.ActorUsername)
		row.ActorURL = "/audit?" + q.Encode()
		rows = append(rows, row)
	}
	return rows
}

func auditTarget(e store.AuditEntry, meta map[string]any) (string, string) {
	str := func(k string) string { s, _ := meta[k].(string); return s }
	switch e.ResourceType {
	case "reservation":
		if s := str("slot"); s != "" {
			return s, ""
		}
		return "booking #" + e.ResourceID, ""
	case "deployment":
		t := "#" + e.ResourceID
		if s := str("slot"); s != "" {
			t = s + " · " + str("service") + " " + t
		}
		return t, "/deployments/" + url.PathEscape(e.ResourceID)
	case "user":
		if s := str("username"); s != "" {
			return s, ""
		}
	case "session":
		return "", ""
	}
	if e.ResourceID == "" {
		return "", ""
	}
	return e.ResourceType + " " + e.ResourceID, ""
}

// auditValue renders one metadata value as short text ("" = nothing to show).
func auditValue(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		if t, err := time.Parse(time.RFC3339, x); err == nil {
			return t.In(bookingLoc).Format("2006-01-02 15:04")
		}
		return x
	case []any:
		var parts []string
		for _, item := range x {
			if s := auditValue(item); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, ", ")
	case map[string]any:
		var parts []string
		for k, item := range x {
			if s := auditValue(item); s != "" {
				parts = append(parts, k+": "+s)
			}
		}
		sort.Strings(parts)
		return strings.Join(parts, ", ")
	}
	return fmt.Sprint(v)
}

// auditChip is one quick date range link above the table.
type auditChip struct {
	Label, URL string
	Active     bool
}

func auditDateChips(q, from, to string, cats []string, now time.Time) []auditChip {
	today := now.In(bookingLoc)
	end := today.Format(auditDateLayout)
	ago := func(days int) string { return today.AddDate(0, 0, -days).Format(auditDateLayout) }
	ranges := []struct{ label, from, to string }{
		{"All time", "", ""},
		{"Today", end, end},
		{"Last 7 days", ago(6), end},
		{"Last 30 days", ago(29), end},
	}
	out := make([]auditChip, 0, len(ranges))
	for _, r := range ranges {
		link := "/audit"
		if query := string(buildExportQuery(q, r.from, r.to, cats)); query != "" {
			link += "?" + query
		}
		out = append(out, auditChip{r.label, link, from == r.from && to == r.to})
	}
	return out
}
