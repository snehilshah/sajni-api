package ai

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"sajni/internal/db"
	"sajni/internal/dbtest"
	sharednote "sajni/internal/note"
	"sajni/internal/storage"
)

// The AI's note tools list, edit, move and add to notes the way the app
// does: #tags and [[links]] follow the text, tags given to create_note
// survive the next save, and an unknown or emptied note is refused.
func TestAINoteTools(t *testing.T) {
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
	uid := "01900000-0000-7000-8000-0000000000e8"
	d.Exec(`DELETE FROM users WHERE id = $1`, uid)
	if _, err := d.Exec(`INSERT INTO users (id, email, name) VALUES ($1, $2, 'T')`, uid, uid+"@test"); err != nil {
		t.Fatal(err)
	}
	defer d.Exec(`DELETE FROM users WHERE id = $1`, uid)

	s := &Service{db: d, store: store}
	s.tools = s.buildTools()
	call := func(name string, args map[string]any) (map[string]any, map[string]any, error) {
		out, meta, err := s.dispatch(ctx, uid, name, args)
		m, _ := out.(map[string]any)
		return m, meta, err
	}
	tags := func(id int64) string {
		var got string
		d.QueryRow(`SELECT COALESCE(string_agg(tag, ',' ORDER BY tag), '') FROM tags WHERE user_id=$1 AND entity_type='note' AND entity_id=$2`, uid, id).Scan(&got)
		return got
	}
	text := func(id int64) string {
		got, err := sharednote.Text(ctx, d, store, uid, id)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	out, _, err := call("create_note", map[string]any{"title": "Goa packing", "content": "Sunscreen #trip\nSee [[Goa plan]]", "folder": "/travel/", "tags": []any{"goa", "#trip"}})
	if err != nil {
		t.Fatal(err)
	}
	id := out["id"].(int64)
	if got := tags(id); got != "goa,trip" {
		t.Errorf("create tags = %q, want goa,trip", got)
	}
	if !strings.Contains(text(id), "#goa") {
		t.Errorf("tag not written into the text: %q", text(id))
	}
	var links int
	d.QueryRow(`SELECT COUNT(*) FROM backlinks WHERE user_id=$1 AND source_type='note' AND source_id=$2`, uid, id).Scan(&links)
	if links != 1 {
		t.Errorf("create backlinks = %d, want 1", links)
	}

	if _, _, err := call("append_to_note", map[string]any{"note_id": float64(id), "content": "Hotel: Taj, Baga #hotel"}); err != nil {
		t.Fatal(err)
	}
	if got := text(id); !strings.HasPrefix(got, "Sunscreen #trip") || !strings.HasSuffix(got, "\n\nHotel: Taj, Baga #hotel\n") {
		t.Errorf("append text = %q", got)
	}
	if got := tags(id); got != "goa,hotel,trip" {
		t.Errorf("append tags = %q", got)
	}

	// Move and rename without touching the text; the folder is cleaned.
	_, meta, err := call("update_note", map[string]any{"note_id": float64(id), "title": "Goa list", "folder": "trips//2026/"})
	if err != nil {
		t.Fatal(err)
	}
	if meta["kind"] != "note_updated" || meta["route"] != fmt.Sprintf("/notes?id=%d", id) {
		t.Errorf("meta = %v", meta)
	}
	var title, folder string
	d.QueryRow(`SELECT title, folder FROM notes WHERE id=$1`, id).Scan(&title, &folder)
	if title != "Goa list" || folder != "trips/2026" || tags(id) != "goa,hotel,trip" {
		t.Errorf("after move: %q in %q, tags %q", title, folder, tags(id))
	}

	// Replacing the text re-syncs tags and links.
	if _, _, err := call("update_note", map[string]any{"note_id": float64(id), "content": "Only #beach now"}); err != nil {
		t.Fatal(err)
	}
	d.QueryRow(`SELECT COUNT(*) FROM backlinks WHERE user_id=$1 AND source_type='note' AND source_id=$2`, uid, id).Scan(&links)
	if tags(id) != "beach" || links != 0 {
		t.Errorf("replace: tags %q, links %d", tags(id), links)
	}

	// Refusals.
	for _, c := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"update_note", map[string]any{"note_id": float64(id), "content": "  "}, "can't be empty"},
		{"update_note", map[string]any{"note_id": float64(id), "title": ""}, "can't be empty"},
		{"update_note", map[string]any{"note_id": float64(id)}, "nothing to change"},
		{"update_note", map[string]any{"note_id": float64(999999999), "title": "x"}, "not found"},
		{"append_to_note", map[string]any{"note_id": float64(999999999), "content": "x"}, "not found"},
	} {
		if _, _, err := call(c.name, c.args); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s %v: err = %v, want %q", c.name, c.args, err, c.want)
		}
	}

	// list_notes: folder includes subfolders; tag and query filter.
	call("create_note", map[string]any{"title": "Standup", "content": "#work", "folder": "work"})
	for _, c := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"folder": "trips"}, "Goa list"},
		{map[string]any{"tag": "#BEACH"}, "Goa list"},
		{map[string]any{"query": "stand"}, "Standup"},
	} {
		res, _, err := call("list_notes", c.args)
		if err != nil {
			t.Fatal(err)
		}
		items := res["items"].([]map[string]any)
		if len(items) != 1 || items[0]["title"] != c.want {
			t.Errorf("list_notes %v = %v, want only %q", c.args, items, c.want)
		}
	}
	res, _, _ := call("list_notes", nil)
	if f := strings.Join(res["folders"].([]string), ","); f != "trips/2026,work" {
		t.Errorf("folders = %q", f)
	}
}
