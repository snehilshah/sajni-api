package mcp

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
	"google.golang.org/genai"

	"sajni/internal/ai"
)

// Protocol versions. modernVersion (2026-07-28) has no handshake: every
// request names its version in _meta and server/discover replaces
// initialize. The older ones start with initialize; their methods are the
// same across them. Both kinds are served side by side.
const modernVersion = "2026-07-28"

var (
	legacyVersions    = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}
	supportedVersions = append([]string{modernVersion}, legacyVersions...)
)

// Request and result _meta keys (2026-07-28).
const (
	metaVersion    = "io.modelcontextprotocol/protocolVersion"
	metaClientCaps = "io.modelcontextprotocol/clientCapabilities"
	metaServerInfo = "io.modelcontextprotocol/serverInfo"
)

// Error codes (2026-07-28).
const (
	codeHeaderMismatch      = -32020
	codeUnsupportedProtocol = -32022
)

// How long a client may cache a list (ttlMs). The tool list is per
// connection (scope, toolsets), so it's never shared across tokens.
const (
	discoverTTL  = time.Hour
	toolsListTTL = 5 * time.Minute
)

// caller is who an access token belongs to.
type caller struct {
	uid      string
	grant    string
	clientID string
	client   string // app name, for logs and the activity record
	write    bool
	toolsets map[string]bool // nil = every toolset
}

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// handleMCP is the streamable HTTP endpoint. Stateless: every POST carries
// its own bearer token and gets a plain JSON reply; there is no SSE stream.
func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	who, err := s.authenticate(r)
	if err != nil {
		s.challenge(w, err)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	body = bytes.TrimSpace(body)
	var msgs []rpcMessage
	batch := len(body) > 0 && body[0] == '['
	if batch {
		err = json.Unmarshal(body, &msgs)
	} else {
		var m rpcMessage
		err = json.Unmarshal(body, &m)
		msgs = []rpcMessage{m}
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32700, Message: "parse error"}})
		return
	}
	if !batch && isModern(msgs[0]) {
		s.serveModern(w, r, who, msgs[0])
		return
	}
	var out []rpcResponse
	for _, m := range msgs {
		// Notifications and replies from the client need no answer.
		if len(m.ID) == 0 || string(m.ID) == "null" || m.Method == "" {
			continue
		}
		res, rerr := s.dispatch(r.Context(), who, m)
		out = append(out, rpcResponse{JSONRPC: "2.0", ID: m.ID, Result: res, Error: rerr})
	}
	switch {
	case len(out) == 0:
		w.WriteHeader(http.StatusAccepted)
	case batch:
		writeJSON(w, http.StatusOK, out)
	default:
		writeJSON(w, http.StatusOK, out[0])
	}
}

func (s *Server) dispatch(ctx context.Context, who *caller, m rpcMessage) (any, *rpcError) {
	switch m.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(m.Params, &p)
		version := legacyVersions[0]
		if slices.Contains(legacyVersions, p.ProtocolVersion) {
			version = p.ProtocolVersion
		}
		return map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      s.serverInfo(),
			"instructions":    ai.MCPInstructions,
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": s.toolsFor(who)}, nil
	case "tools/call":
		return s.toolsCall(ctx, who, m.Params)
	}
	return nil, &rpcError{Code: -32601, Message: "method not found: " + m.Method}
}

func (s *Server) serverInfo() map[string]any {
	return map[string]any{"name": "sajni", "title": "Sajni", "version": "1.0.0", "websiteUrl": s.base}
}

// toolsFor is the tool list a connection sees, in registry order.
func (s *Server) toolsFor(who *caller) []map[string]any {
	list := []map[string]any{}
	for _, t := range s.toolList() {
		if (who.write || !t.tool.Mutating) && who.allows(t.tool.Name) {
			list = append(list, t.descriptor)
		}
	}
	return list
}

func (s *Server) toolsCall(ctx context.Context, who *caller, params json.RawMessage) (map[string]any, *rpcError) {
	var p struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &rpcError{Code: -32602, Message: "invalid params"}
	}
	return s.callTool(ctx, who, p.Name, p.Arguments)
}

// ---------- 2026-07-28 ----------

// requestMeta is the _meta of a request's params.
func requestMeta(m rpcMessage) map[string]json.RawMessage {
	var p struct {
		Meta map[string]json.RawMessage `json:"_meta"`
	}
	json.Unmarshal(m.Params, &p)
	return p.Meta
}

// isModern: a 2026-07-28 request names its version in _meta (or is
// server/discover, which only that version has). Older clients start with
// initialize and send no version per request.
func isModern(m rpcMessage) bool {
	if m.Method == "server/discover" {
		return true
	}
	_, ok := requestMeta(m)[metaVersion]
	return ok
}

// serveModern answers one 2026-07-28 request: the version and the
// required _meta are checked, the Mcp-Method/Mcp-Name/MCP-Protocol-Version
// headers must match the body, and every result says resultType.
func (s *Server) serveModern(w http.ResponseWriter, r *http.Request, who *caller, m rpcMessage) {
	fail := func(status int, e *rpcError) {
		log.Warn().Str("uid", who.uid).Str("client", who.client).Str("method", m.Method).Int("code", e.Code).
			Str("reason", e.Message).Msg("mcp request refused")
		id := m.ID
		if len(id) == 0 {
			id = json.RawMessage("null")
		}
		writeJSON(w, status, rpcResponse{JSONRPC: "2.0", ID: id, Error: e})
	}
	meta := requestMeta(m)
	var version string
	json.Unmarshal(meta[metaVersion], &version)
	if version == "" {
		fail(http.StatusBadRequest, &rpcError{Code: -32602, Message: "_meta needs " + metaVersion + " and " + metaClientCaps})
		return
	}
	if version != modernVersion {
		fail(http.StatusBadRequest, &rpcError{Code: codeUnsupportedProtocol, Message: "Unsupported protocol version: " + version,
			Data: map[string]any{"supported": supportedVersions, "requested": version}})
		return
	}
	var caps map[string]any
	if json.Unmarshal(meta[metaClientCaps], &caps) != nil || caps == nil {
		fail(http.StatusBadRequest, &rpcError{Code: -32602, Message: "_meta needs " + metaClientCaps})
		return
	}
	if msg := headerMismatch(r, m, version); msg != "" {
		fail(http.StatusBadRequest, &rpcError{Code: codeHeaderMismatch, Message: msg})
		return
	}
	if len(m.ID) == 0 || string(m.ID) == "null" {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	var res map[string]any
	var rerr *rpcError
	switch m.Method {
	case "server/discover":
		res = map[string]any{
			"supportedVersions": supportedVersions,
			"capabilities":      map[string]any{"tools": map[string]any{}},
			"instructions":      ai.MCPInstructions,
			"ttlMs":             discoverTTL.Milliseconds(),
			"cacheScope":        "public",
		}
	case "tools/list":
		res = map[string]any{"tools": s.toolsFor(who), "ttlMs": toolsListTTL.Milliseconds(), "cacheScope": "private"}
	case "tools/call":
		res, rerr = s.toolsCall(r.Context(), who, m.Params)
	default:
		fail(http.StatusNotFound, &rpcError{Code: -32601, Message: "method not found: " + m.Method})
		return
	}
	if rerr != nil {
		fail(http.StatusBadRequest, rerr)
		return
	}
	res["resultType"] = "complete"
	res["_meta"] = map[string]any{metaServerInfo: s.serverInfo()}
	writeJSON(w, http.StatusOK, rpcResponse{JSONRPC: "2.0", ID: m.ID, Result: res})
}

// headerMismatch checks the routing headers a 2026-07-28 request must
// carry against its body; "" when they agree.
func headerMismatch(r *http.Request, m rpcMessage, version string) string {
	check := func(header, want string) string {
		got := r.Header.Get(header)
		if got == want {
			return ""
		}
		if got == "" {
			return "Header mismatch: " + header + " header is missing (expected '" + want + "')"
		}
		return "Header mismatch: " + header + " header value '" + got + "' does not match body value '" + want + "'"
	}
	if msg := check("MCP-Protocol-Version", version); msg != "" {
		return msg
	}
	if msg := check("Mcp-Method", m.Method); msg != "" {
		return msg
	}
	if m.Method == "tools/call" {
		var p struct {
			Name string `json:"name"`
		}
		json.Unmarshal(m.Params, &p)
		return check("Mcp-Name", p.Name)
	}
	return ""
}

func (s *Server) callTool(ctx context.Context, who *caller, name string, args map[string]any) (map[string]any, *rpcError) {
	name = ai.ToolName(name)
	var entry *toolEntry
	for i, t := range s.toolList() {
		if t.tool.Name == name {
			entry = &s.toolList()[i]
			break
		}
	}
	if entry == nil {
		s.record(ctx, who, activity{tool: name, outcome: "error", err: errors.New("unknown tool")})
		return nil, &rpcError{Code: -32602, Message: "unknown tool: " + name}
	}
	writes := entry.tool.Mutating
	if !who.allows(name) {
		id, _ := toolsetOf(name)
		why := toolsetLabel(id) + " is off for this app"
		s.record(ctx, who, activity{tool: name, writes: writes, outcome: "refused", err: errors.New(why)})
		return toolText(why+". The user can turn it on in Sajni: Settings, Connected apps.", true), nil
	}
	if writes && !who.write {
		s.record(ctx, who, activity{tool: name, writes: true, outcome: "refused"})
		return toolText("This connection can only read Sajni. To allow changes, remove Sajni from this app and connect it again with changes allowed.", true), nil
	}
	// Apps resend a change when a reply is slow; the same change from the
	// same user within a short window runs once and both get its answer.
	if writes && addsSomething(name) {
		key := dedupeKey(who.uid, name, args)
		if res, again := s.recent.claim(key); again {
			log.Info().Str("uid", who.uid).Str("client", who.client).Str("tool", name).Msg("mcp call repeated, not run")
			s.record(ctx, who, activity{tool: name, writes: true, outcome: "repeated"})
			return res, nil
		}
		var res map[string]any
		// Deferred, so a panic can't leave identical calls waiting forever.
		defer func() { s.recent.finish(key, res) }()
		res = s.runTool(ctx, who, name, writes, args)
		return res, nil
	}
	return s.runTool(ctx, who, name, writes, args), nil
}

func (s *Server) runTool(ctx context.Context, who *caller, name string, writes bool, args map[string]any) map[string]any {
	start := time.Now()
	tctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	data, meta, err := s.ai.CallTool(tctx, who.uid, name, args)
	ms := time.Since(start).Milliseconds()
	ev := log.Info()
	var res map[string]any
	size := 0
	if err != nil {
		ev = log.Warn().Err(err)
		res = toolText("Error: "+err.Error(), true)
	} else {
		b, merr := json.Marshal(data)
		if merr != nil {
			b = []byte(`{"error":"result could not be encoded"}`)
		}
		size = len(b)
		ev = ev.Int("result_bytes", size)
		res = toolText(string(b), false)
		if outputSchemas[name] != nil {
			var structured map[string]any
			if json.Unmarshal(b, &structured) == nil && structured != nil {
				res["structuredContent"] = structured
			}
		}
	}
	ev.Str("uid", who.uid).Str("client", who.client).Str("tool", name).Bool("ok", err == nil).
		Int64("ms", ms).Msg("mcp call")
	a := activity{tool: name, writes: writes, outcome: "ok", err: err, ms: ms, bytes: size, meta: meta}
	if err != nil {
		a.outcome = "error"
	}
	s.record(ctx, who, a)
	return res
}

func toolText(text string, isError bool) map[string]any {
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": text}},
		"isError": isError,
	}
}

// ---------- auth ----------

var errNoToken = errors.New("no token")

// authenticate resolves the bearer token to its user and grant.
func (s *Server) authenticate(r *http.Request) (*caller, error) {
	h := r.Header.Get("Authorization")
	tok, ok := strings.CutPrefix(h, "Bearer ")
	if !ok {
		tok, ok = strings.CutPrefix(h, "bearer ")
	}
	tok = strings.TrimSpace(tok)
	if !ok || tok == "" {
		return nil, errNoToken
	}
	var who caller
	var scope string
	var sets []string
	var stale bool
	err := s.db.QueryRowContext(r.Context(), `
		SELECT g.id, g.user_id, g.scope, g.toolsets, c.id, c.name,
		       g.last_used_at IS NULL OR g.last_used_at < NOW() - INTERVAL '5 minutes'
		FROM mcp_tokens t
		JOIN mcp_grants g ON g.id = t.grant_id
		JOIN mcp_clients c ON c.id = g.client_id
		JOIN users u ON u.id = g.user_id AND u.deleted_at IS NULL
		WHERE t.token_hash = $1 AND t.kind = 'access' AND t.expires_at > NOW()`, hash(tok)).
		Scan(&who.grant, &who.uid, &scope, &sets, &who.clientID, &who.client, &stale)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			log.Warn().Err(err).Msg("mcp token lookup")
		}
		return nil, errors.New("invalid token")
	}
	who.write = strings.Contains(scope, scopeWrite)
	if sets != nil {
		who.toolsets = map[string]bool{}
		for _, id := range sets {
			who.toolsets[id] = true
		}
	}
	if stale {
		s.db.ExecContext(r.Context(), `UPDATE mcp_grants SET last_used_at = NOW() WHERE id = $1`, who.grant)
	}
	return &who, nil
}

// challenge sends the 401 that starts an app's sign-in (RFC 9728).
func (s *Server) challenge(w http.ResponseWriter, err error) {
	v := `Bearer resource_metadata="` + s.prmURL() + `", scope="` + scopeRead + " " + scopeWrite + `"`
	if !errors.Is(err, errNoToken) {
		v += `, error="invalid_token", error_description="The access token is missing, expired or revoked."`
	}
	w.Header().Set("WWW-Authenticate", v)
	writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
}

// ---------- tool list ----------

type toolEntry struct {
	tool       ai.Tool
	descriptor map[string]any
}

func (s *Server) toolList() []toolEntry {
	s.toolsOnce.Do(func() {
		if s.ai == nil {
			return
		}
		for _, t := range s.ai.ExternalTools() {
			s.tools = append(s.tools, toolEntry{tool: t, descriptor: describe(t)})
		}
	})
	return s.tools
}

func describe(t ai.Tool) map[string]any {
	scope := scopeRead
	if t.Mutating {
		scope = scopeWrite
	}
	schemes := []map[string]any{{"type": "oauth2", "scopes": []string{scope}}}
	title := toolTitles[t.Name]
	if title == "" {
		title = strings.ReplaceAll(t.Name, "_", " ")
		title = strings.ToUpper(title[:1]) + title[1:]
	}
	d := map[string]any{
		"name":            t.Name,
		"title":           title,
		"description":     t.Description,
		"inputSchema":     inputSchema(t.Schema),
		"annotations":     annotations(t.Name, title, t.Mutating),
		"securitySchemes": schemes,
		"_meta":           map[string]any{"securitySchemes": schemes},
	}
	if out := outputSchemas[t.Name]; out != nil {
		d["outputSchema"] = out
	}
	return d
}

// inputSchema turns a Gemini schema into JSON Schema. The top level is
// always an object.
func inputSchema(sc *genai.Schema) map[string]any {
	out := jsonSchema(sc)
	out["type"] = "object"
	if _, ok := out["properties"]; !ok {
		out["properties"] = map[string]any{}
	}
	return out
}

// A string the description calls a date gets format "date" (or a YYYY-MM
// pattern) for apps that check arguments. Gemini's own schema can't carry
// these, so they're only added here. Fields that also take a time, or an
// empty string to clear, are left alone.
var (
	dateFieldRe   = regexp.MustCompile(`ISO date|YYYY-MM`)
	notJustDateRe = regexp.MustCompile(`(?i)timestamp|offset|RFC3339|HH:MM|clear|''`)
)

// trimRequiredWord drops a leading "Required." or "Optional." that the
// schema's required list already says (the in-app model, which reads the
// same text, keeps it).
func trimRequiredWord(d string, required bool) string {
	word := "Optional"
	if required {
		word = "Required."
	}
	rest, ok := strings.CutPrefix(d, word)
	if !ok {
		return d
	}
	if !required {
		rest, _ = strings.CutPrefix(rest, ".")
		if rest != "" && rest[0] != ' ' {
			return d // "Optionally…"
		}
	}
	rest = strings.TrimSpace(rest)
	if r, n := utf8.DecodeRuneInString(rest); n > 0 {
		rest = string(unicode.ToUpper(r)) + rest[n:]
	}
	return rest
}

func jsonSchema(sc *genai.Schema) map[string]any {
	out := map[string]any{}
	if sc == nil {
		return out
	}
	if sc.Type != "" && sc.Type != genai.TypeUnspecified {
		out["type"] = strings.ToLower(string(sc.Type))
	}
	if sc.Description != "" {
		out["description"] = sc.Description
	}
	if len(sc.Enum) > 0 {
		out["enum"] = sc.Enum
	}
	if sc.Format != "" {
		out["format"] = sc.Format
	} else if sc.Type == genai.TypeString {
		switch {
		case !dateFieldRe.MatchString(sc.Description) || notJustDateRe.MatchString(sc.Description):
		case strings.Contains(sc.Description, "YYYY-MM") && !strings.Contains(sc.Description, "YYYY-MM-DD"):
			out["pattern"] = `^\d{4}-\d{2}$`
		default:
			out["format"] = "date"
		}
	}
	if sc.Items != nil {
		out["items"] = jsonSchema(sc.Items)
	}
	if len(sc.Properties) > 0 {
		props := map[string]any{}
		for k, v := range sc.Properties {
			p := jsonSchema(v)
			if d, ok := p["description"].(string); ok {
				if d = trimRequiredWord(d, slices.Contains(sc.Required, k)); d != "" {
					p["description"] = d
				} else {
					delete(p, "description")
				}
			}
			props[k] = p
		}
		out["properties"] = props
	}
	if len(sc.Required) > 0 {
		out["required"] = sc.Required
	}
	return out
}
