package ai

import (
	"context"
	"strings"
	"testing"

	"sajni/internal/db"
	"sajni/internal/dbtest"
	"sajni/internal/storage"
)

func TestSearchPatterns(t *testing.T) {
	got := searchPatterns(`  Goa "hotel", ₹2724 c++ `)
	want := []string{`\mGoa`, `\mhotel`, `₹2724`, `\mc\+\+`}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestItemURL(t *testing.T) {
	for _, tc := range []struct{ kind, key, sub, want string }{
		{"task", "12", "", "https://x.app/tasks?focus=12"},
		{"media", "4", "show", "https://x.app/media?tab=shows&id=4"},
		{"media", "4", "movie", "https://x.app/media?tab=movies&id=4"},
		{"journal", "2026-11-16", "", "https://x.app/journal?date=2026-11-16"},
		{"bookmark", "9", "video", "https://x.app/media?tab=videos"},
	} {
		if got := itemURL("https://x.app/", tc.kind, tc.key, tc.sub); got != tc.want {
			t.Errorf("%s:%s = %s, want %s", tc.kind, tc.key, got, tc.want)
		}
	}
	if got := itemURL("", "note", "5", ""); got != "/notes?id=5" {
		t.Errorf("no app URL: %s", got)
	}
}

// Needs a scratch Postgres: SAJNI_TEST_DATABASE_URL=postgres://… go test ./internal/ai
func TestSearchMatchesWordsAndFetchGivesADocument(t *testing.T) {
	d, err := db.New(dbtest.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	store, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	uid, other := "01900000-0000-7000-8000-0000000000e6", "01900000-0000-7000-8000-0000000000e5"
	for _, u := range []string{uid, other} {
		d.Exec(`DELETE FROM users WHERE id = $1`, u)
		if _, err := d.Exec(`INSERT INTO users (id, email, name, timezone) VALUES ($1, $2, 'T', 'Asia/Kolkata')`, u, u+"@test"); err != nil {
			t.Fatal(err)
		}
		defer d.Exec(`DELETE FROM users WHERE id = $1`, u)
	}
	var taskID, otherTask int64
	d.QueryRow(`INSERT INTO tasks (user_id, title, description) VALUES ($1, 'Book Goa hotel', 'near the beach') RETURNING id`, uid).Scan(&taskID)
	d.Exec(`INSERT INTO tasks (user_id, title) VALUES ($1, 'Check current balance')`, uid)
	d.Exec(`INSERT INTO tasks (user_id, title, parent_task_id) VALUES ($1, 'Compare prices', $2)`, uid, taskID)
	d.QueryRow(`INSERT INTO tasks (user_id, title) VALUES ($1, 'Goa hotel for someone else') RETURNING id`, other).Scan(&otherTask)
	d.Exec(`INSERT INTO memos (user_id, content) VALUES ($1, 'Rent is due on the 5th')`, uid)
	d.Exec(`INSERT INTO bookmarks (user_id, url, title, kind) VALUES ($1, 'https://goa.example', 'Goa beaches', 'site')`, uid)

	search := func(args map[string]any) []map[string]any {
		t.Helper()
		got, _, err := runSearch(ctx, d, uid, "https://x.app", args)
		if err != nil {
			t.Fatal(err)
		}
		if p := got.(map[string]any)["partial"]; p != nil {
			t.Fatalf("a kind failed: %v", p)
		}
		return got.(map[string]any)["results"].([]map[string]any)
	}
	ids := func(rs []map[string]any) string {
		var out []string
		for _, r := range rs {
			out = append(out, r["id"].(string))
		}
		return strings.Join(out, ",")
	}

	// Words in any order, across fields; the other user's task stays out.
	if rs := search(map[string]any{"query": "hotel beach goa"}); ids(rs) != "task:"+itoa(taskID) {
		t.Fatalf("hotel beach goa: %v", rs)
	} else if rs[0]["url"] != "https://x.app/tasks?focus="+itoa(taskID) || rs[0]["title"] != "Book Goa hotel" {
		t.Fatalf("result shape: %v", rs[0])
	}
	// Word starts only: "rent" is the memo, not "current".
	if rs := search(map[string]any{"query": "rent"}); len(rs) != 1 || rs[0]["type"] != "memo" {
		t.Fatalf("rent: %v", rs)
	}
	// The old argument name still works, types narrow, bookmarks are found.
	if rs := search(map[string]any{"q": "goa", "types": []any{"bookmark"}}); len(rs) != 1 || rs[0]["type"] != "bookmark" {
		t.Fatalf("goa bookmarks: %v", rs)
	}
	if rs := search(map[string]any{"query": "goa", "limit": 1.0}); len(rs) != 1 {
		t.Fatalf("limit: %v", rs)
	}

	// fetch: the search id gives {id, title, text, url, metadata}.
	got, _, err := fetchDocument(ctx, d, store, uid, "https://x.app", "task:"+itoa(taskID))
	if err != nil {
		t.Fatal(err)
	}
	doc := got.(map[string]any)
	if doc["id"] != "task:"+itoa(taskID) || doc["title"] != "Book Goa hotel" || doc["url"] != "https://x.app/tasks?focus="+itoa(taskID) {
		t.Fatalf("doc: %v", doc)
	}
	if text := doc["text"].(string); !strings.Contains(text, "near the beach") || !strings.Contains(text, "- Compare prices (todo)") {
		t.Fatalf("text: %q", text)
	}
	if meta := doc["metadata"].(map[string]any); meta["status"] != "todo" || meta["title"] != nil || meta["user_id"] != nil {
		t.Fatalf("metadata: %v", meta)
	}
	if _, _, err := fetchDocument(ctx, d, store, uid, "", "task:"+itoa(otherTask)); err == nil {
		t.Fatal("fetched another user's task")
	}
}
