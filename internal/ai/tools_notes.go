package ai

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"google.golang.org/genai"

	"sajni/internal/db"
	sharednote "sajni/internal/note"
	"sajni/internal/storage"
)

// Notes: find, edit, move and add to notes. There's deliberately no delete
// tool (the owner deletes notes in the app).
func noteTools(d *db.DB, store storage.Storage) []Tool {
	return []Tool{
		{
			Name:        "list_notes",
			Description: "List the user's notes, pinned first, then most recently edited. Filter by folder (includes its subfolders), tag, or words in the title or summary. Rows carry a ref; fetch(ref) reads a note's text. Also returns every folder path.",
			Schema: obj(map[string]*genai.Schema{
				"folder": str("Folder path like 'work/q2'."),
				"tag":    str("Tag without the #."),
				"query":  str("Words in the title or summary."),
				"pinned": boolean("Only pinned notes."),
				"limit":  intg("Default 30, max 100."),
				"offset": intg(offsetHelp),
			}),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return listNotesTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "update_note",
			Description: "Change a note: rename it (title), move it (folder; '' is the top level), change its summary (description), or replace its whole text (content). To add to a note, use append_to_note. Before replacing the text, fetch the note and keep what the user didn't ask to change.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"note_id":     intg("Note id."),
				"title":       str("New title."),
				"folder":      str("Folder to move it to, like 'work/q2'; '' for the top level."),
				"description": str("One-line summary shown on the note's card."),
				"content":     str("The note's whole new text, in Markdown."),
			}, "note_id"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return updateNoteTool(ctx, d, store, uid, args)
			},
		},
		{
			Name:        "append_to_note",
			Description: "Add Markdown to the end of a note, after a blank line. The rest of the note is kept as it is.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"note_id": intg("Note id."),
				"content": str("Markdown to add."),
			}, "note_id", "content"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				id := argInt(args, "note_id", 0)
				text := strings.TrimSpace(argStr(args, "content"))
				if id == 0 || text == "" {
					return nil, nil, fmt.Errorf("note_id and content are required")
				}
				up, err := sharednote.Append(ctx, d, store, uid, id, text)
				return noteWritten(id, up, "note_appended", err)
			},
		},
	}
}

func listNotesTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	limit := min(max(argInt(args, "limit", 30), 1), 100)
	offset := argOffset(args)
	where := []string{"n.user_id = $1"}
	params := []any{uid}
	arg := func(v any) string {
		params = append(params, v)
		return fmt.Sprintf("$%d", len(params))
	}
	if f := sharednote.NormalizeFolder(argStr(args, "folder")); f != "" {
		p := arg(f)
		where = append(where, "(n.folder = "+p+" OR n.folder LIKE "+p+" || '/%')")
	}
	if t := strings.TrimPrefix(strings.TrimSpace(argStr(args, "tag")), "#"); t != "" {
		where = append(where, "EXISTS (SELECT 1 FROM tags t WHERE t.user_id = n.user_id AND t.entity_type = 'note' AND t.entity_id = n.id AND LOWER(t.tag) = LOWER("+arg(t)+"))")
	}
	if q := strings.TrimSpace(argStr(args, "query")); q != "" {
		p := arg(q)
		where = append(where, "(n.title ILIKE '%' || "+p+" || '%' OR n.description ILIKE '%' || "+p+" || '%')")
	}
	if argBool(args, "pinned", false) {
		where = append(where, "n.pinned")
	}
	lim := arg(limit + 1)
	rows, err := d.QueryContext(ctx, `
		SELECT n.id, n.title, n.folder, n.description, n.pinned, n.updated_at,
		       COALESCE((SELECT array_agg(t.tag ORDER BY t.tag) FROM tags t
		                 WHERE t.user_id = n.user_id AND t.entity_type = 'note' AND t.entity_id = n.id), '{}')
		FROM notes n WHERE `+strings.Join(where, " AND ")+`
		ORDER BY n.pinned DESC, n.updated_at DESC, n.id DESC LIMIT `+lim+` OFFSET `+arg(offset), params...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id int64
		var title, folder, desc, updated string
		var pinned bool
		var tags []string
		if err := rows.Scan(&id, &title, &folder, &desc, &pinned, &updated, &tags); err != nil {
			return nil, nil, err
		}
		row := map[string]any{"ref": fmt.Sprintf("note:%d", id), "id": id, "title": title, "updated_at": updated}
		if folder != "" {
			row["folder"] = folder
		}
		if desc != "" {
			row["description"] = desc
		}
		if pinned {
			row["pinned"] = true
		}
		if len(tags) > 0 {
			row["tags"] = tags
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	res := page(out, limit, offset)
	var folders []string
	d.QueryRowContext(ctx, `SELECT COALESCE(array_agg(DISTINCT f ORDER BY f), '{}') FROM (
		SELECT folder AS f FROM notes WHERE user_id = $1 AND folder <> ''
		UNION SELECT path FROM note_folders WHERE user_id = $1) x`, uid).Scan(&folders)
	res["folders"] = folders
	return res, nil, nil
}

func updateNoteTool(ctx context.Context, d *db.DB, store storage.Storage, uid string, args map[string]any) (any, map[string]any, error) {
	id := argInt(args, "note_id", 0)
	if id == 0 {
		return nil, nil, fmt.Errorf("missing note_id")
	}
	in := sharednote.UpdateInput{UserID: uid, ID: id}
	given := func(k string) *string {
		if _, ok := args[k]; !ok {
			return nil
		}
		v := argStr(args, k)
		return &v
	}
	in.Title, in.Folder, in.Description, in.Content = given("title"), given("folder"), given("description"), given("content")
	if in.Title == nil && in.Folder == nil && in.Description == nil && in.Content == nil {
		return nil, nil, fmt.Errorf("nothing to change: give title, folder, description or content")
	}
	if in.Title != nil && strings.TrimSpace(*in.Title) == "" {
		return nil, nil, fmt.Errorf("a note's title can't be empty")
	}
	if in.Content != nil && strings.TrimSpace(*in.Content) == "" {
		return nil, nil, fmt.Errorf("content can't be empty; notes aren't cleared or deleted from here")
	}
	up, err := sharednote.Update(ctx, d, store, in)
	return noteWritten(id, up, "note_updated", err)
}

func noteWritten(id int64, up sharednote.Updated, kind string, err error) (any, map[string]any, error) {
	if errors.Is(err, sharednote.ErrNotFound) {
		return nil, nil, fmt.Errorf("note not found")
	}
	if err != nil {
		return nil, nil, err
	}
	out := map[string]any{"id": id, "ref": fmt.Sprintf("note:%d", id), "title": up.Title, "updated_at": up.UpdatedAt}
	if up.Folder != "" {
		out["folder"] = up.Folder
	}
	return out, map[string]any{"kind": kind, "id": id, "title": up.Title, "route": fmt.Sprintf("/notes?id=%d", id)}, nil
}
