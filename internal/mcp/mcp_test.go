package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sajni/internal/dbtest"
	"strings"
	"testing"

	"sajni/internal/ai"
	"sajni/internal/auth"
	"sajni/internal/config"
	"sajni/internal/db"
	"sajni/internal/reminderqueue"
)

func TestRedirectRules(t *testing.T) {
	doc := &client{ID: "https://chatgpt.com/oauth/client.json"}
	dcr := &client{ID: "dcr_x", RedirectURIs: []string{"https://app.example/cb", "http://127.0.0.1:3000/callback"}}
	for _, tc := range []struct {
		c    *client
		uri  string
		want bool
	}{
		{doc, "https://chatgpt.com/connector_platform_oauth_redirect", true},
		{doc, "https://chatgpt.com/connector/oauth/abc", true},
		{doc, "https://evil.example/cb", false},
		{doc, "http://chatgpt.com/cb", false},
		{dcr, "https://app.example/cb", true},
		{dcr, "https://app.example/cb2", false},
		{dcr, "http://127.0.0.1:49152/callback", true}, // any loopback port
		{dcr, "http://127.0.0.1:49152/other", false},
		{dcr, "https://app.example/cb#frag", false},
	} {
		if got := tc.c.redirectAllowed(tc.uri); got != tc.want {
			t.Errorf("%s → %s = %v, want %v", tc.c.ID, tc.uri, got, tc.want)
		}
	}
}

func TestSchemaConversion(t *testing.T) {
	svc, _ := ai.NewService(context.Background(), nil, nil, config.AI{GeminiAPIKey: "test", GeminiModel: "m"}, config.Media{}, reminderqueue.Queue{})
	var listTasks map[string]any
	for _, tool := range svc.ExternalTools() {
		if tool.Name == "generate_theme" {
			t.Fatal("app-only tool exposed")
		}
		d := describe(tool)
		b, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), `"STRING"`) || strings.Contains(string(b), `"OBJECT"`) {
			t.Fatalf("%s kept Gemini type names: %s", tool.Name, b)
		}
		if tool.Name == "list_tasks" {
			listTasks = d
		}
	}
	in := listTasks["inputSchema"].(map[string]any)
	if in["type"] != "object" || in["properties"].(map[string]any)["status"].(map[string]any)["type"] != "string" {
		t.Fatalf("list_tasks schema %v", in)
	}
	if listTasks["annotations"].(map[string]any)["readOnlyHint"] != true {
		t.Fatal("list_tasks should be read-only")
	}
}

// Every tool an outside app can see belongs to a toolset (or is always on),
// and every toolset has tools.
func TestEveryExternalToolHasAToolset(t *testing.T) {
	svc, _ := ai.NewService(context.Background(), nil, nil, config.AI{GeminiAPIKey: "test", GeminiModel: "m"}, config.Media{}, reminderqueue.Queue{})
	used := map[string]int{}
	for _, tool := range svc.ExternalTools() {
		id, ok := toolsetOf(tool.Name)
		if !ok {
			t.Errorf("%s is in no toolset: add it to toolsetOfTool or map its in-app group", tool.Name)
		}
		used[id]++
	}
	for _, ts := range toolsets {
		if used[ts.ID] == 0 {
			t.Errorf("toolset %s has no tools", ts.ID)
		}
	}
	if used[""] > 5 {
		t.Errorf("%d tools always on; keep that list short", used[""])
	}
}

// The whole connection: register, approve, swap the code, call tools,
// refresh, disconnect. Needs a scratch Postgres:
// SAJNI_TEST_DATABASE_URL=postgres://… go test ./internal/mcp
func TestConnectFlow(t *testing.T) {
	dsn := dbtest.URL(t)
	if dsn == "" {
		t.Skip("SAJNI_TEST_DATABASE_URL not set")
	}
	d, err := db.New(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	uid := "01900000-0000-7000-8000-0000000000b2"
	d.Exec(`DELETE FROM users WHERE id = $1`, uid)
	if _, err := d.Exec(`INSERT INTO users (id, email, name) VALUES ($1, 'mcp@test', 'T')`, uid); err != nil {
		t.Fatal(err)
	}
	defer d.Exec(`DELETE FROM users WHERE id = $1`, uid)
	d.Exec(`INSERT INTO tasks (user_id, title, status) VALUES ($1, 'Pay rent', 'todo')`, uid)

	svc, err := ai.NewService(context.Background(), d, nil, config.AI{GeminiAPIKey: "test", GeminiModel: "m"}, config.Media{}, reminderqueue.Queue{})
	if err != nil {
		t.Fatal(err)
	}
	s := New(d, svc, "https://www.ohmysajni.com")
	pub, user := http.NewServeMux(), http.NewServeMux()
	s.RegisterPublic(pub)
	s.RegisterUser(user)
	asUser := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), auth.ContextKey{}, uid)))
	})
	do := func(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	form := func(path string, v url.Values) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", path, strings.NewReader(v.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return do(pub, r)
	}
	decode := func(w *httptest.ResponseRecorder) map[string]any {
		var m map[string]any
		json.Unmarshal(w.Body.Bytes(), &m)
		return m
	}

	// Unauthenticated MCP call → 401 pointing at the resource metadata.
	w := do(pub, httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`)))
	if w.Code != 401 || !strings.Contains(w.Header().Get("WWW-Authenticate"), "/.well-known/oauth-protected-resource/mcp") {
		t.Fatalf("challenge %d %q", w.Code, w.Header().Get("WWW-Authenticate"))
	}
	if m := decode(do(pub, httptest.NewRequest("GET", "/.well-known/oauth-authorization-server", nil))); m["client_id_metadata_document_supported"] != true {
		t.Fatalf("AS metadata %v", m)
	}

	// Register a public client.
	w = do(pub, httptest.NewRequest("POST", "/api/oauth/register", strings.NewReader(
		`{"client_name":"Test GPT","redirect_uris":["https://app.example/cb"],"token_endpoint_auth_method":"none"}`)))
	reg := decode(w)
	clientID, _ := reg["client_id"].(string)
	if w.Code != 201 || clientID == "" || reg["client_secret"] != nil {
		t.Fatalf("register %d %v", w.Code, reg)
	}
	defer d.Exec(`DELETE FROM mcp_clients WHERE id = $1`, clientID)

	verifier := strings.Repeat("v", 50)
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {"https://app.example/cb"},
		"state": {"xyz"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"}, "scope": {"read write"}, "resource": {"https://www.ohmysajni.com/mcp"},
	}
	info := decode(do(asUser, httptest.NewRequest("GET", "/api/oauth/request?"+q.Encode(), nil)))
	if info["client_name"] != "Test GPT" || info["write_requested"] != true || info["connected"] != false {
		t.Fatalf("consent info %v", info)
	}
	if len(info["groups"].([]any)) != len(toolsets) || fmt.Sprint(info["toolsets"]) != "[tasks journal notes habits money]" {
		t.Fatalf("consent groups %v / %v", info["groups"], info["toolsets"])
	}
	// A redirect URI the client didn't register is refused outright.
	bad := url.Values{}
	for k, v := range q {
		bad[k] = v
	}
	bad.Set("redirect_uri", "https://evil.example/cb")
	if w := do(asUser, httptest.NewRequest("GET", "/api/oauth/request?"+bad.Encode(), nil)); w.Code != 400 {
		t.Fatalf("bad redirect %d", w.Code)
	}

	// Approve read-only first.
	approve := func(write bool) string {
		b, _ := json.Marshal(map[string]any{"query": q.Encode(), "allow": true, "write": write})
		res := decode(do(asUser, httptest.NewRequest("POST", "/api/oauth/approve", strings.NewReader(string(b)))))
		u, err := url.Parse(res["redirect"].(string))
		if err != nil || u.Query().Get("state") != "xyz" || u.Query().Get("iss") != "https://www.ohmysajni.com" {
			t.Fatalf("approve %v", res)
		}
		return u.Query().Get("code")
	}
	exchange := func(code string) map[string]any {
		w := form("/api/oauth/token", url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {clientID},
			"redirect_uri": {"https://app.example/cb"}, "code_verifier": {verifier}, "resource": {"https://www.ohmysajni.com/mcp"}})
		if w.Code != 200 {
			t.Fatalf("token %d %s", w.Code, w.Body)
		}
		return decode(w)
	}
	code := approve(false)
	if w := form("/api/oauth/token", url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {clientID},
		"code_verifier": {strings.Repeat("x", 50)}}); w.Code != 400 {
		t.Fatalf("wrong verifier accepted: %d", w.Code)
	}
	// The failed try used the code up.
	if w := form("/api/oauth/token", url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {clientID},
		"code_verifier": {verifier}}); w.Code != 400 {
		t.Fatalf("code reused: %d", w.Code)
	}
	tok := exchange(approve(false))
	if tok["scope"] != "read" {
		t.Fatalf("scope %v", tok["scope"])
	}

	rpc := func(access string, body string) (int, map[string]any) {
		r := httptest.NewRequest("POST", "/mcp", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+access)
		w := do(pub, r)
		return w.Code, decode(w)
	}
	toolNames := func(access string) []string {
		_, m := rpc(access, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
		var names []string
		for _, t := range m["result"].(map[string]any)["tools"].([]any) {
			names = append(names, t.(map[string]any)["name"].(string))
		}
		return names
	}
	access := tok["access_token"].(string)
	if code, m := rpc(access, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`); code != 200 ||
		m["result"].(map[string]any)["protocolVersion"] != "2025-06-18" {
		t.Fatalf("initialize %d %v", code, m)
	}
	if code, _ := rpc(access, `{"jsonrpc":"2.0","method":"notifications/initialized"}`); code != 202 {
		t.Fatalf("notification %d", code)
	}
	names := strings.Join(toolNames(access), ",")
	if !strings.Contains(names, "list_tasks") || strings.Contains(names, "create_task") {
		t.Fatalf("read-only tools: %s", names)
	}
	_, m := rpc(access, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_tasks","arguments":{"status":"open"}}}`)
	text := m["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "Pay rent") {
		t.Fatalf("list_tasks → %s", text)
	}
	// search answers as ChatGPT's company knowledge expects: structured
	// results whose ids fetch reads.
	_, m = rpc(access, `{"jsonrpc":"2.0","id":31,"method":"tools/call","params":{"name":"search","arguments":{"query":"rent"}}}`)
	sc, _ := m["result"].(map[string]any)["structuredContent"].(map[string]any)
	results, _ := sc["results"].([]any)
	if len(results) == 0 {
		t.Fatalf("search → %v", m)
	}
	hit := results[0].(map[string]any)
	if hit["title"] != "Pay rent" || !strings.HasPrefix(hit["url"].(string), "/tasks?focus=") {
		t.Fatalf("search hit %v", hit)
	}
	_, m = rpc(access, `{"jsonrpc":"2.0","id":32,"method":"tools/call","params":{"name":"fetch","arguments":{"id":"`+hit["id"].(string)+`"}}}`)
	if doc, _ := m["result"].(map[string]any)["structuredContent"].(map[string]any); doc["title"] != "Pay rent" || doc["text"] == nil {
		t.Fatalf("fetch → %v", m)
	}
	_, m = rpc(access, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"create_task","arguments":{"title":"x"}}}`)
	if m["result"].(map[string]any)["isError"] != true {
		t.Fatalf("read-only write allowed: %v", m)
	}

	// Approving again with changes allowed widens the same connection.
	tok = exchange(approve(true))
	access = tok["access_token"].(string)
	if !strings.Contains(strings.Join(toolNames(access), ","), "create_task") {
		t.Fatal("write tools missing")
	}

	// Every call is recorded with the app's name; a write with what it changed.
	_, m = rpc(access, `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"create_task","arguments":{"title":"Call the bank"}}}`)
	if m["result"].(map[string]any)["isError"] == true {
		t.Fatalf("create_task: %v", m)
	}
	type row struct{ app, tool, outcome, kind, title string }
	var rows []row
	rs, err := d.Query(`SELECT app, tool, outcome, COALESCE(kind,''), COALESCE(title,'') FROM mcp_calls WHERE user_id=$1 ORDER BY id`, uid)
	if err != nil {
		t.Fatal(err)
	}
	for rs.Next() {
		var r row
		rs.Scan(&r.app, &r.tool, &r.outcome, &r.kind, &r.title)
		rows = append(rows, r)
	}
	rs.Close()
	want := []row{
		{"Test GPT", "list_tasks", "ok", "", ""},
		{"Test GPT", "search", "ok", "", ""},
		{"Test GPT", "fetch", "ok", "", ""},
		{"Test GPT", "create_task", "refused", "", ""},
		{"Test GPT", "create_task", "ok", "task_created", "Call the bank"},
	}
	if len(rows) != len(want) {
		t.Fatalf("activity rows %v", rows)
	}
	for i := range want {
		if rows[i] != want[i] {
			t.Errorf("activity %d = %v, want %v", i, rows[i], want[i])
		}
	}

	// 2026-07-28: no handshake; version and capabilities in every
	// request's _meta, routing headers that match the body.
	modern := func(method, name, body string, hdr map[string]string) (int, map[string]any) {
		r := httptest.NewRequest("POST", "/mcp", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+access)
		r.Header.Set("MCP-Protocol-Version", "2026-07-28")
		r.Header.Set("Mcp-Method", method)
		if name != "" {
			r.Header.Set("Mcp-Name", name)
		}
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		w := do(pub, r)
		return w.Code, decode(w)
	}
	const meta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}`
	status, m := modern("server/discover", "", `{"jsonrpc":"2.0","id":10,"method":"server/discover","params":{`+meta+`}}`, nil)
	res, _ := m["result"].(map[string]any)
	if status != 200 || res["resultType"] != "complete" || res["supportedVersions"].([]any)[0] != "2026-07-28" ||
		res["instructions"] == nil || res["ttlMs"] == nil || res["cacheScope"] != "public" ||
		res["_meta"].(map[string]any)["io.modelcontextprotocol/serverInfo"] == nil {
		t.Fatalf("discover %d %v", status, m)
	}
	status, m = modern("tools/list", "", `{"jsonrpc":"2.0","id":11,"method":"tools/list","params":{`+meta+`}}`, nil)
	res, _ = m["result"].(map[string]any)
	if status != 200 || res["resultType"] != "complete" || res["cacheScope"] != "private" || len(res["tools"].([]any)) < 20 {
		t.Fatalf("modern tools/list %d %v", status, m)
	}
	status, m = modern("tools/call", "list_tasks", `{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"list_tasks","arguments":{},`+meta+`}}`, nil)
	res, _ = m["result"].(map[string]any)
	if status != 200 || res["resultType"] != "complete" || !strings.Contains(fmt.Sprint(res["content"]), "Pay rent") {
		t.Fatalf("modern tools/call %d %v", status, m)
	}
	for _, tc := range []struct {
		what, method, name, body string
		hdr                      map[string]string
		status, code             int
	}{
		{"name header off", "tools/call", "delete_task", `{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"list_tasks",` + meta + `}}`, nil, 400, -32020},
		{"method header off", "tools/list", "", `{"jsonrpc":"2.0","id":14,"method":"server/discover","params":{` + meta + `}}`, nil, 400, -32020},
		{"version header off", "tools/list", "", `{"jsonrpc":"2.0","id":15,"method":"tools/list","params":{` + meta + `}}`, map[string]string{"MCP-Protocol-Version": "2025-11-25"}, 400, -32020},
		{"unknown version", "tools/list", "", `{"jsonrpc":"2.0","id":16,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2099-01-01","io.modelcontextprotocol/clientCapabilities":{}}}}`, nil, 400, -32022},
		{"no capabilities", "tools/list", "", `{"jsonrpc":"2.0","id":17,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`, nil, 400, -32602},
		{"ping is gone", "ping", "", `{"jsonrpc":"2.0","id":18,"method":"ping","params":{` + meta + `}}`, nil, 404, -32601},
	} {
		code, m := modern(tc.method, tc.name, tc.body, tc.hdr)
		e, _ := m["error"].(map[string]any)
		if code != tc.status || e == nil || e["code"] != float64(tc.code) {
			t.Errorf("%s: %d %v, want %d / %d", tc.what, code, m, tc.status, tc.code)
		}
		if tc.code == -32022 && fmt.Sprint(e["data"]) != "map[requested:2099-01-01 supported:[2026-07-28 2025-11-25 2025-06-18 2025-03-26 2024-11-05]]" {
			t.Errorf("unsupported version data %v", e["data"])
		}
	}
	// initialize never answers with the handshake-less version.
	if _, m := rpc(access, `{"jsonrpc":"2.0","id":19,"method":"initialize","params":{"protocolVersion":"2026-07-28"}}`); m["result"].(map[string]any)["protocolVersion"] != "2025-11-25" {
		t.Fatalf("initialize 2026-07-28 → %v", m)
	}

	// Groups: an app connected before groups existed sees everything; limit
	// it to tasks and the money tools disappear and are refused.
	var grantID string
	d.QueryRow(`SELECT id FROM mcp_grants WHERE user_id=$1`, uid).Scan(&grantID)
	patch := func(body string) (int, map[string]any) {
		w := do(asUser, httptest.NewRequest("PATCH", "/api/connected-apps/"+grantID, strings.NewReader(body)))
		return w.Code, decode(w)
	}
	if !strings.Contains(strings.Join(toolNames(access), ","), "create_transaction") {
		t.Fatal("NULL toolsets should allow every group")
	}
	if code, m := patch(`{"toolsets":["tasks","nope"]}`); code != 400 {
		t.Fatalf("unknown group accepted: %d %v", code, m)
	}
	if code, m := patch(`{"toolsets":["tasks"]}`); code != 200 || fmt.Sprint(m["toolsets"]) != "[tasks]" || m["can_write"] != true {
		t.Fatalf("patch toolsets %d %v", code, m)
	}
	names = strings.Join(toolNames(access), ",")
	if strings.Contains(names, "create_transaction") || strings.Contains(names, "list_notes") ||
		!strings.Contains(names, "create_task") || !strings.Contains(names, "fetch") || !strings.Contains(names, "get_current_context") {
		t.Fatalf("tasks-only tools: %s", names)
	}
	_, m = rpc(access, `{"jsonrpc":"2.0","id":20,"method":"tools/call","params":{"name":"list_finance_transactions","arguments":{}}}`)
	if res := m["result"].(map[string]any); res["isError"] != true || !strings.Contains(fmt.Sprint(res["content"]), "Money is off for this app") {
		t.Fatalf("money call with money off: %v", m)
	}
	if code, m := patch(`{"can_write":false}`); code != 200 || m["can_write"] != false {
		t.Fatalf("patch can_write %d %v", code, m)
	}
	if strings.Contains(strings.Join(toolNames(access), ","), "create_task") {
		t.Fatal("write tools listed after can_write off")
	}
	patch(`{"can_write":true}`)

	// Activity: changes and refusals, newest first; reads summed up.
	w = do(asUser, httptest.NewRequest("GET", "/api/connected-apps/"+grantID+"/activity", nil))
	act := decode(w)
	items, _ := act["items"].([]any)
	if w.Code != 200 || len(items) == 0 {
		t.Fatalf("activity %d %v", w.Code, act)
	}
	first := items[0].(map[string]any)
	if first["tool"] != "list_finance_transactions" || first["outcome"] != "refused" || first["error"] != "Money is off for this app" {
		t.Fatalf("latest activity %v", first)
	}
	var created map[string]any
	for _, it := range items {
		if it := it.(map[string]any); it["title"] == "Call the bank" {
			created = it
		}
		if it.(map[string]any)["tool"] == "list_tasks" && it.(map[string]any)["outcome"] == "ok" {
			t.Fatalf("a read in the changes list: %v", it)
		}
	}
	if created == nil || created["label"] != "Created task" || !strings.HasPrefix(fmt.Sprint(created["route"]), "/tasks") {
		t.Fatalf("created task row %v", created)
	}
	if sum := fmt.Sprint(act["reads_summary"]); !strings.Contains(sum, "tasks") || !strings.HasPrefix(sum, "Also read in the last 7 days:") {
		t.Fatalf("reads summary %q", sum)
	}
	w = do(asUser, httptest.NewRequest("GET", "/api/connected-apps/"+grantID+"/activity?all=1&limit=2", nil))
	act = decode(w)
	if len(act["items"].([]any)) != 2 || act["has_more"] != true || act["next_cursor"] == nil {
		t.Fatalf("activity page %v", act)
	}
	w = do(asUser, httptest.NewRequest("GET", "/api/connected-apps/"+grantID+"/activity?all=1&cursor="+act["next_cursor"].(string), nil))
	if more := decode(w)["items"].([]any); len(more) < 3 {
		t.Fatalf("next page %v", more)
	}
	if w := do(asUser, httptest.NewRequest("GET", "/api/connected-apps/00000000-0000-0000-0000-000000000000/activity", nil)); w.Code != 404 {
		t.Fatalf("someone else's activity: %d", w.Code)
	}

	// Approving again with groups chosen stores them.
	b, _ := json.Marshal(map[string]any{"query": q.Encode(), "allow": true, "write": true, "toolsets": []string{"notes", "habits"}})
	do(asUser, httptest.NewRequest("POST", "/api/oauth/approve", strings.NewReader(string(b))))
	var stored []string
	d.QueryRow(`SELECT toolsets FROM mcp_grants WHERE id=$1`, grantID).Scan(&stored)
	if fmt.Sprint(stored) != "[notes habits]" {
		t.Fatalf("approved toolsets %v", stored)
	}

	// Refresh: new pair; the old refresh token still works briefly.
	refresh := tok["refresh_token"].(string)
	for range 2 {
		if w := form("/api/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {clientID}}); w.Code != 200 {
			t.Fatalf("refresh %d %s", w.Code, w.Body)
		}
	}

	// Settings lists it; removing it signs the app out at once.
	w = do(asUser, httptest.NewRequest("GET", "/api/connected-apps", nil))
	var apps []map[string]any
	json.Unmarshal(w.Body.Bytes(), &apps)
	if len(apps) != 1 || apps[0]["name"] != "Test GPT" || apps[0]["can_write"] != true || apps[0]["host"] != "app.example" {
		t.Fatalf("apps %s", w.Body)
	}
	if w := do(asUser, httptest.NewRequest("DELETE", "/api/connected-apps/"+apps[0]["id"].(string), nil)); w.Code != 200 {
		t.Fatalf("remove %d", w.Code)
	}
	if code, _ := rpc(access, `{"jsonrpc":"2.0","id":5,"method":"ping"}`); code != 401 {
		t.Fatalf("token alive after removal: %d", code)
	}
	var kept int
	d.QueryRow(`SELECT COUNT(*) FROM mcp_calls WHERE user_id=$1 AND grant_id IS NULL AND app='Test GPT'`, uid).Scan(&kept)
	if kept < 3 {
		t.Fatalf("activity lost with the app: %d rows", kept)
	}
}
