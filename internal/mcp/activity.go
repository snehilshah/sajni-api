package mcp

import (
	"context"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"
)

// activity is one tool call by a connected app, for the mcp_calls record.
type activity struct {
	tool    string
	writes  bool
	outcome string // ok | error | refused | repeated
	err     error
	ms      int64
	bytes   int
	meta    map[string]any // what a write changed: kind, id, title, route
}

// record stores a connected app's tool call. It runs after the tool and
// never fails the call: a lost row is only logged.
func (s *Server) record(ctx context.Context, who *caller, a activity) {
	str := func(k string) any {
		if v, ok := a.meta[k]; ok && v != nil && fmt.Sprint(v) != "" {
			return fmt.Sprint(v)
		}
		return nil
	}
	var errText any
	if a.err != nil {
		e := a.err.Error()
		if len(e) > 300 {
			e = e[:300]
		}
		errText = e
	}
	title := str("title")
	if t, ok := title.(string); ok && len(t) > 200 {
		title = t[:200]
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if _, err := s.db.ExecContext(wctx, `
		INSERT INTO mcp_calls (user_id, grant_id, client_id, app, tool, writes, outcome, error, ms, result_bytes, kind, item, title, route)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
		who.uid, who.grant, who.clientID, who.client, a.tool, a.writes, a.outcome, errText, a.ms, a.bytes,
		str("kind"), str("id"), title, str("route")); err != nil {
		log.Warn().Err(err).Str("tool", a.tool).Msg("mcp activity not recorded")
	}
}
