package ai

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/rs/zerolog/log"
	"google.golang.org/genai"

	"sajni/internal/db"
	"sajni/internal/storage"
)

// search and fetch follow the shape ChatGPT's deep research and company
// knowledge expect of any MCP server (developers.openai.com/api/docs/mcp):
// search(query) gives {results: [{id, title, url}]} and fetch(id) gives
// {id, title, text, url, metadata}. A result's id is a ref ("task:12"), so
// it goes straight into fetch. The in-app chat uses the same two tools.

// searchTypes are the kinds search looks through, in this order.
var searchTypes = []string{"memo", "task", "note", "habit", "event", "media", "bookmark", "transaction", "reminder", "project"}

// searchSQL finds one kind's rows. $1 user, $2 word patterns (every one must
// match one of the row's fields), $3 row cap, $4 the user's timezone. Each
// row gives id, title, subtitle, sub-kind (for the link) and a time to rank by.
var searchSQL = map[string]string{
	"memo": `SELECT id, LEFT(content, 80), '', '', updated_at FROM memos
		WHERE user_id=$1 AND ` + matchAll("content"),
	"task": `SELECT id, title, status, '', updated_at FROM tasks
		WHERE user_id=$1 AND ` + matchAll("title", "description"),
	"note": `SELECT id, title, folder, '', updated_at FROM notes
		WHERE user_id=$1 AND ` + matchAll("title", "folder", "description"),
	"habit": `SELECT id, name, frequency, '', created_at FROM habits
		WHERE user_id=$1 AND ` + matchAll("name"),
	"event": `SELECT e.id, e.name, COALESCE((SELECT ee.note FROM event_entries ee
			WHERE ee.user_id=e.user_id AND ee.event_id=e.id AND ee.note <> '' ORDER BY ee.occurred_at DESC LIMIT 1), ''), '', e.updated_at
		FROM events e
		WHERE e.user_id=$1 AND ` + matchAll("e.name", "e.description",
		"COALESCE((SELECT string_agg(ee.note, ' ') FROM event_entries ee WHERE ee.user_id=e.user_id AND ee.event_id=e.id), '')"),
	"media": `SELECT id, title, type, type, updated_at FROM media
		WHERE user_id=$1 AND ` + matchAll("title", "genre", "notes", "platform"),
	"bookmark": `SELECT id, COALESCE(NULLIF(title, ''), url), site_name, kind, updated_at FROM bookmarks
		WHERE user_id=$1 AND ` + matchAll("title", "url", "site_name", "note"),
	"transaction": `SELECT t.id,
			t.description || ' - ' || (t.txn_at AT TIME ZONE $4)::date::text,
			a.currency || ' ' || t.amount::text || ' ' || t.type, '', t.txn_at
		FROM fin_transactions t JOIN fin_accounts a ON a.id = t.account_id
		WHERE t.user_id=$1 AND ` + matchAll("t.description", "t.note", "t.amount::text"),
	"reminder": `SELECT id, message, CASE WHEN active THEN 'active' ELSE 'done' END, '', updated_at FROM reminders
		WHERE user_id=$1 AND ` + matchAll("message", "notes"),
	"project": `SELECT id, title, LEFT(description, 80), '', updated_at FROM thinking_projects
		WHERE user_id=$1 AND ` + matchAll("title", "description", "thesis"),
}

// matchAll: every pattern in $2 matches at least one of cols.
func matchAll(cols ...string) string {
	ors := make([]string, len(cols))
	for i, c := range cols {
		ors[i] = c + " ~* p"
	}
	return "NOT EXISTS (SELECT 1 FROM unnest($2::text[]) p WHERE NOT (" + strings.Join(ors, " OR ") + "))"
}

// searchPatterns turns a query into one case-insensitive pattern per word,
// each anchored at the start of a word: "rent" finds "Rent" and "rental",
// not "current". Words match in any order and in any field.
func searchPatterns(q string) []string {
	out := []string{}
	for _, w := range strings.Fields(q) {
		w = strings.Trim(w, `"'.,;:!?()`)
		if w == "" {
			continue
		}
		p := regexp.QuoteMeta(w)
		if r := []rune(w)[0]; unicode.IsLetter(r) || unicode.IsDigit(r) {
			p = `\m` + p
		}
		out = append(out, p)
	}
	return out
}

func searchTool(s *Service) Tool {
	return Tool{
		Name: "search",
		Description: "Find the user's items by words: memos, tasks, notes (title, folder and summary, not the body), habits, events, " +
			"movies/shows/books, bookmarks, transactions (description, note or amount), reminders and projects. " +
			"Every word must appear, each at the start of a word, in any order. Newest first. " +
			"Each result's id (task:12) goes to fetch for the whole item. Journal text isn't searched: use time_travel or list_journal_entries.",
		Schema: obj(map[string]*genai.Schema{
			"query": str("Words to find, e.g. 'goa hotel' or a merchant or amount like 2724."),
			"types": arrayOf(strEnum("", searchTypes...), "Optional: only these kinds."),
			"limit": intg("Results to return (default 20, at most 50)."),
		}, "query"),
		Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
			return runSearch(ctx, s.db, uid, s.AppURL, args)
		},
	}
}

func runSearch(ctx context.Context, d *db.DB, uid, appURL string, args map[string]any) (any, map[string]any, error) {
	q := argStr(args, "query")
	if q == "" {
		q = argStr(args, "q") // the name before 2026-12
	}
	limit := int(min(max(argInt(args, "limit", 20), 1), 50))
	want := map[string]bool{}
	for _, t := range argStrSlice(args, "types") {
		want[strings.ToLower(strings.TrimSpace(t))] = true
	}
	patterns := searchPatterns(q)
	tz := userTZLoc(ctx, d, uid).String()

	type hit struct {
		row map[string]any
		at  time.Time
	}
	var hits []hit
	var errs []error
	ran := 0
	for _, kind := range searchTypes {
		if len(want) > 0 && !want[kind] {
			continue
		}
		ran++
		qargs := []any{uid, patterns, limit + 1}
		if kind == "transaction" {
			qargs = append(qargs, tz)
		}
		rows, err := d.QueryContext(ctx, searchSQL[kind]+` ORDER BY 5 DESC LIMIT $3`, qargs...)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", kind, err))
			continue
		}
		for rows.Next() {
			var id int64
			var title, sub, subKind string
			var at time.Time
			if err := rows.Scan(&id, &title, &sub, &subKind, &at); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", kind, err))
				break
			}
			ref := fmt.Sprintf("%s:%d", kind, id)
			r := map[string]any{"id": ref, "type": kind, "title": title, "url": itemURL(appURL, kind, fmt.Sprint(id), subKind)}
			if sub != "" {
				r["subtitle"] = sub
			}
			hits = append(hits, hit{r, at})
		}
		if err := rows.Err(); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", kind, err))
		}
		rows.Close()
	}
	if len(errs) > 0 {
		log.Warn().Err(errors.Join(errs...)).Str("uid", uid).Msg("search")
		if len(errs) >= ran {
			return nil, nil, fmt.Errorf("search failed: %w", errs[0])
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].at.After(hits[j].at) })
	more := len(hits) > limit
	if more {
		hits = hits[:limit]
	}
	results := make([]map[string]any, len(hits))
	for i, h := range hits {
		results[i] = h.row
	}
	out := map[string]any{"results": results, "count": len(results), "has_more": more}
	if len(errs) > 0 {
		out["partial"] = "some kinds could not be searched"
	}
	return out, nil, nil
}

// itemURL is where the item opens in the web app. appURL "" gives a path.
func itemURL(appURL, kind, key, subKind string) string {
	var p string
	switch kind {
	case "task":
		p = "/tasks?focus=" + key
	case "note":
		p = "/notes?id=" + key
	case "memo":
		p = "/memos?id=" + key
	case "journal":
		p = "/journal?date=" + key
	case "habit":
		p = "/habits?focus=" + key
	case "event":
		p = "/habits?tab=events&id=" + key
	case "media":
		tab := map[string]string{"show": "shows", "book": "books"}[subKind]
		if tab == "" {
			tab = "movies"
		}
		p = "/media?tab=" + tab + "&id=" + key
	case "bookmark":
		if subKind == "video" {
			p = "/media?tab=videos"
		} else {
			p = "/media?tab=sites"
		}
	case "transaction":
		p = "/finance/transactions"
	case "reminder":
		p = "/tasks"
	case "project":
		p = "/projects/" + key
	default:
		p = "/"
	}
	return strings.TrimRight(appURL, "/") + p
}

// ---------- fetch ----------

// fetchBody is the field that holds an item's text, by kind.
var fetchBody = map[string]string{
	"task": "description", "note": "content", "memo": "content", "journal": "content",
	"media": "notes", "bookmark": "note", "reminder": "notes", "event": "description",
	"project": "description", "transaction": "note",
}

// fetchTitle is the field that names an item, by kind.
var fetchTitle = map[string]string{
	"task": "title", "note": "title", "media": "title", "bookmark": "title", "reminder": "message",
	"habit": "name", "event": "name", "project": "title", "transaction": "description",
}

func fetchTool(s *Service) Tool {
	return Tool{
		Name: "fetch",
		Description: "Read one item in full by its id, as search and the list tools give them: " +
			"task:12, note:5 (with its text), memo:3, transaction:88, media:4, bookmark:9, reminder:2, habit:1, event:7, project:6, " +
			"or journal:2026-11-16. Gives title, text (the body), url and metadata (every other field). " +
			"Timestamps are UTC; convert to the user's time zone before reading out a day or time.",
		Schema: obj(map[string]*genai.Schema{
			"id": str("kind:id, e.g. note:5 or journal:2026-11-16."),
		}, "id"),
		Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
			ref := argStr(args, "id")
			if ref == "" {
				ref = argStr(args, "ref") // the name before 2026-12
			}
			return fetchDocument(ctx, s.db, s.store, uid, s.AppURL, ref)
		},
	}
}

// fetchDocument reads an item (runFetch) and shapes it as a document.
func fetchDocument(ctx context.Context, d *db.DB, store storage.Storage, uid, appURL, ref string) (any, map[string]any, error) {
	got, _, err := runFetch(ctx, d, store, uid, ref)
	if err != nil {
		return nil, nil, err
	}
	row, _ := got.(map[string]any)
	if row == nil {
		return nil, nil, fmt.Errorf("nothing at %s", ref)
	}
	kind, key, _ := strings.Cut(strings.TrimSpace(ref), ":")
	kind, key = strings.ToLower(strings.TrimSpace(kind)), strings.TrimSpace(key)
	id := kind + ":" + key

	meta := map[string]any{}
	for k, v := range row {
		meta[k] = v
	}
	delete(meta, "ref")

	title := ""
	if f := fetchTitle[kind]; f != "" {
		title, _ = meta[f].(string)
		delete(meta, f)
	}
	text := ""
	if f := fetchBody[kind]; f != "" {
		text, _ = meta[f].(string)
		delete(meta, f)
	}
	switch kind {
	case "journal":
		title = "Journal, " + key
	case "memo":
		title = firstLine(text, 80)
	case "task":
		if subs, ok := meta["subtasks"].([]any); ok && len(subs) > 0 {
			var b strings.Builder
			b.WriteString(text)
			if text != "" {
				b.WriteString("\n\n")
			}
			b.WriteString("Subtasks:")
			for _, s := range subs {
				if m, ok := s.(map[string]any); ok {
					fmt.Fprintf(&b, "\n- %v (%v)", m["title"], m["status"])
				}
			}
			text = b.String()
		}
	}
	if text == "" {
		text = title
	}
	subKind := ""
	switch kind {
	case "media":
		subKind, _ = meta["type"].(string)
	case "bookmark":
		subKind, _ = meta["kind"].(string)
	}
	doc := map[string]any{"id": id, "title": title, "text": text, "url": itemURL(appURL, kind, key, subKind), "metadata": meta}
	if cut, _ := meta["truncated"].(bool); cut {
		doc["truncated"] = true
		delete(meta, "truncated")
	}
	return doc, nil, nil
}

func firstLine(s string, n int) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	s, _ = clipChars(s, n)
	return s
}
