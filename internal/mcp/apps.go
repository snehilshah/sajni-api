package mcp

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"sajni/internal/ai"
	"sajni/internal/auth"
)

// Settings → Connected apps: the groups an app may use, whether it may
// change things, and what it did.

func (s *Server) listGroups(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, toolsets)
}

// updateApp changes a connection's groups and/or whether it may change
// things. It applies to the app's next request; its tokens stay valid.
func (s *Server) updateApp(w http.ResponseWriter, r *http.Request) {
	uid, _ := auth.UserIDFromContext(r.Context())
	var body struct {
		Toolsets *[]string `json:"toolsets"`
		CanWrite *bool     `json:"can_write"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request"})
		return
	}
	if body.Toolsets == nil && body.CanWrite == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "nothing to change"})
		return
	}
	var sets []string
	if body.Toolsets != nil {
		var err error
		if sets, err = parseToolsets(*body.Toolsets); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}
	scope := ""
	if body.CanWrite != nil {
		scope = scopeRead
		if *body.CanWrite {
			scope += " " + scopeWrite
		}
	}
	var gotScope string
	var gotSets []string
	var gotNull bool
	err := s.db.QueryRowContext(r.Context(), `
		UPDATE mcp_grants SET
			toolsets = CASE WHEN $3 THEN $4::text[] ELSE toolsets END,
			scope = COALESCE(NULLIF($5, ''), scope)
		WHERE id::text = $1 AND user_id = $2
		RETURNING scope, toolsets, toolsets IS NULL`,
		r.PathValue("id"), uid, body.Toolsets != nil, sets, scope).Scan(&gotScope, &gotSets, &gotNull)
	if errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "Couldn't save the change."})
		return
	}
	log.Info().Str("uid", uid).Str("grant", r.PathValue("id")).Str("scope", gotScope).Strs("toolsets", gotSets).Msg("mcp app changed")
	writeJSON(w, http.StatusOK, map[string]any{
		"can_write": strings.Contains(gotScope, scopeWrite),
		"toolsets":  grantToolsets(gotSets, gotNull),
	})
}

// appActivity lists what an app did, newest first: changes (and refused
// or failed tries) by default, every call with ?all=1. reads_summary sums
// up its reads of the last 7 days in one line.
func (s *Server) appActivity(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	uid, _ := auth.UserIDFromContext(ctx)
	id := r.PathValue("id")
	var owned bool
	s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mcp_grants WHERE id::text=$1 AND user_id=$2)`, id, uid).Scan(&owned)
	if !owned {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	limit := 30
	if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil {
		limit = min(max(v, 1), 100)
	}
	cursor, _ := strconv.ParseInt(r.URL.Query().Get("cursor"), 10, 64)
	all := r.URL.Query().Get("all") == "1"
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, at, tool, writes, outcome, COALESCE(error,''), COALESCE(kind,''), COALESCE(title,''), COALESCE(route,'')
		FROM mcp_calls
		WHERE grant_id::text = $1 AND user_id = $2 AND ($3 OR writes OR outcome <> 'ok') AND ($4 = 0 OR id < $4)
		ORDER BY id DESC LIMIT $5`, id, uid, all, cursor, limit+1)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var (
			rid                                 int64
			at                                  time.Time
			tool, outcome, why, kind, title, rt string
			writes                              bool
		)
		if err := rows.Scan(&rid, &at, &tool, &writes, &outcome, &why, &kind, &title, &rt); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		item := map[string]any{"id": rid, "at": at, "tool": tool, "writes": writes, "outcome": outcome, "label": toolLabel(tool)}
		if outcome == "ok" && kind != "" {
			item["label"] = ai.KindLabel(kind)
		}
		if why != "" {
			item["error"] = why
		}
		if title != "" {
			item["title"] = title
		}
		if rt != "" {
			item["route"] = rt
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	out := map[string]any{"has_more": len(items) > limit}
	if len(items) > limit {
		items = items[:limit]
		out["next_cursor"] = strconv.FormatInt(items[limit-1]["id"].(int64), 10)
	}
	out["items"] = items
	if sum := s.readsSummary(r, id, uid); sum != "" {
		out["reads_summary"] = sum
	}
	writeJSON(w, http.StatusOK, out)
}

// readsSummary: "Also read in the last 7 days: tasks 11 times, reminders 2."
func (s *Server) readsSummary(r *http.Request, grant, uid string) string {
	rows, err := s.db.QueryContext(r.Context(), `
		SELECT tool, COUNT(*) FROM mcp_calls
		WHERE grant_id::text = $1 AND user_id = $2 AND NOT writes AND outcome = 'ok' AND at > NOW() - INTERVAL '7 days'
		GROUP BY tool ORDER BY COUNT(*) DESC, tool LIMIT 8`, grant, uid)
	if err != nil {
		return ""
	}
	defer rows.Close()
	var parts []string
	for rows.Next() {
		var tool string
		var n int
		if rows.Scan(&tool, &n) != nil {
			continue
		}
		p := fmt.Sprintf("%s %d", readNoun(tool), n)
		if len(parts) == 0 {
			if n == 1 {
				p += " time"
			} else {
				p += " times"
			}
		}
		parts = append(parts, p)
	}
	if len(parts) == 0 {
		return ""
	}
	return "Also read in the last 7 days: " + strings.Join(parts, ", ") + "."
}

// toolLabel names a tool for people: "delete_transaction" → "Delete transaction".
func toolLabel(tool string) string {
	t := strings.ReplaceAll(tool, "_", " ")
	if t == "" {
		return t
	}
	return strings.ToUpper(t[:1]) + t[1:]
}

// readNoun names what a read tool reads: "list_tasks" → "tasks".
func readNoun(tool string) string {
	switch tool {
	case "get_current_context":
		return "today's date"
	case "fetch":
		return "items opened"
	case "find_free_slots":
		return "free time"
	}
	for _, p := range []string{"list_", "get_"} {
		tool = strings.TrimPrefix(tool, p)
	}
	return strings.ReplaceAll(tool, "_", " ")
}
