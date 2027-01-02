package ai

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/mail"
	"net/url"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"google.golang.org/genai"

	"sajni/internal/db"
	"sajni/internal/finstats"
	"sajni/internal/habitperiod"
	mediastatus "sajni/internal/media"
	sharednote "sajni/internal/note"
	"sajni/internal/plan"
	"sajni/internal/reminderqueue"
	"sajni/internal/storage"
	"sajni/internal/taskrepeat"
)

// Tool wraps a function declaration with its server-side handler. The
// handler always receives the authenticated user id, never trusting any
// userId argument from the model.
//
// Returning (data, meta, err):
//
//	data — JSON-serializable result the model sees as the function's return
//	meta — optional UI hint surfaced via the tool_result event (e.g.
//	       {"kind":"task_created","id":42,"title":"…"}). nil for read tools.
type Tool struct {
	Name        string
	Description string
	Schema      *genai.Schema
	Mutating    bool
	Handler     func(ctx context.Context, uid string, args map[string]any) (data any, meta map[string]any, err error)
}

// renamedTools maps a tool's old name to its current one, so saved chats
// (and connected apps holding an old tool list) still reach it.
var renamedTools = map[string]string{
	"complete_task": "mark_task_done", // 2026-11-22: tasks say "done" everywhere
}

// ToolName is the current name for name (itself unless it was renamed).
func ToolName(name string) string {
	if n, ok := renamedTools[name]; ok {
		return n
	}
	return name
}

// dispatch looks up a tool by name and invokes it. Unknown tools and
// bad-arg errors come back as structured errors so the model can recover.
func (s *Service) dispatch(ctx context.Context, uid string, name string, args map[string]any) (any, map[string]any, error) {
	name = ToolName(name)
	for _, t := range s.tools {
		if t.Name == name {
			// Any model call a tool makes is counted for this user.
			data, meta, err := t.Handler(WithUser(ctx, uid), uid, args)
			if kind, _ := meta["kind"].(string); kind != "" && meta["label"] == nil {
				meta["label"] = KindLabel(kind)
			}
			// Let native caches (widgets) know a write landed.
			if err == nil && s.OnChange != nil {
				kind, _ := meta["kind"].(string)
				switch {
				case strings.HasPrefix(kind, "habit"):
					s.OnChange(uid, "habits")
				case strings.HasPrefix(kind, "task"):
					s.OnChange(uid, "tasks")
				}
			}
			return data, meta, err
		}
	}
	return nil, nil, fmt.Errorf("unknown tool: %s", name)
}

// kindLabels name the write tools' meta kinds where the plain reading of
// the kind ("journal_created" → "Created journal") would be off.
var kindLabels = map[string]string{
	"task_done":              "Marked task done",
	"journal_created":        "Saved journal entry",
	"memo_created":           "Saved memo",
	"media_added":            "Added to library",
	"transaction_created":    "Recorded transaction",
	"lend_created":           "Recorded lend",
	"lend_repayment_created": "Recorded repayment",
	"biller_paid":            "Paid bill",
	"habit_logged":           "Logged habit",
	"event_logged":           "Logged event",
	"capture_tracking":       "Changed capture tracking",
	"avatar_rerolled":        "New avatar",
	"folder_created":         "Created folder",
	"note_appended":          "Added to note",
}

var kindVerbs = map[string]string{
	"created": "Created", "updated": "Updated", "deleted": "Deleted", "completed": "Completed",
	"added": "Added", "logged": "Logged", "moved": "Moved", "skipped": "Skipped",
	"snoozed": "Snoozed", "activated": "Activated", "commented": "Commented on",
	"changed": "Changed", "paid": "Paid", "settled": "Settled", "rerolled": "Rerolled",
	"scratched": "Scratched", "unpinned": "Unpinned", "blocked": "Blocked", "rescheduled": "Rescheduled", "pinned": "Pinned",
}

// KindLabel is the short past-tense line a client shows for a write
// ("Created task", "Deleted event entry"); clients fall back to it for kinds
// they don't know, so a new write tool never shows a raw kind.
func KindLabel(kind string) string {
	if l, ok := kindLabels[kind]; ok {
		return l
	}
	parts := strings.Split(kind, "_")
	if len(parts) >= 2 {
		if verb, ok := kindVerbs[parts[len(parts)-1]]; ok {
			noun := strings.Join(parts[:len(parts)-1], " ")
			noun = strings.TrimPrefix(noun, "thinking ")
			return verb + " " + noun
		}
	}
	return strings.ReplaceAll(kind, "_", " ")
}

// page shapes a list read: the query fetched one row past limit, so
// has_more tells the model the list was cut (it must not sum or count a
// cut list as if it were everything).
//
// offset is where this page started; next_offset, set when more follow, is
// the offset for the next page.
func page(out []map[string]any, limit, offset int64) map[string]any {
	more := int64(len(out)) > limit
	if more {
		out = out[:limit]
	}
	res := map[string]any{"items": out, "count": len(out), "has_more": more}
	if more {
		res["next_offset"] = offset + limit
	}
	return res
}

// argOffset is a list tool's "offset": rows to skip, from a previous page's
// next_offset.
func argOffset(args map[string]any) int64 { return min(max(argInt(args, "offset", 0), 0), 100000) }

const offsetHelp = "Rows to skip: pass next_offset from the previous page to get the next one."

// ----- schema helpers -----

func obj(props map[string]*genai.Schema, required ...string) *genai.Schema {
	return &genai.Schema{Type: genai.TypeObject, Properties: props, Required: required}
}
func str(d string) *genai.Schema  { return &genai.Schema{Type: genai.TypeString, Description: d} }
func intg(d string) *genai.Schema { return &genai.Schema{Type: genai.TypeInteger, Description: d} }
func strEnum(d string, vals ...string) *genai.Schema {
	return &genai.Schema{Type: genai.TypeString, Description: d, Enum: vals}
}
func num(d string) *genai.Schema { return &genai.Schema{Type: genai.TypeNumber, Description: d} }
func boolean(d string) *genai.Schema {
	return &genai.Schema{Type: genai.TypeBoolean, Description: d}
}

func arrayOf(item *genai.Schema, d string) *genai.Schema {
	return &genai.Schema{Type: genai.TypeArray, Items: item, Description: d}
}

// splitsSchema is the people sharing a bill, each with their share.
func splitsSchema(d string) *genai.Schema {
	return arrayOf(obj(map[string]*genai.Schema{
		"person": str("Required. Who owes this share. Reuse the exact name from list_lends."),
		"share":  num("Required. Their part of the bill."),
	}, "person", "share"), d)
}

// ----- argument helpers -----

// argSplits reads a splits array ([{person, share}]); absent → nil.
func argSplits(args map[string]any, k string) ([]db.SplitShare, error) {
	raw, ok := args[k].([]any)
	if !ok || len(raw) == 0 {
		return nil, nil
	}
	out := make([]db.SplitShare, 0, len(raw))
	for _, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s: each entry needs person and share", k)
		}
		person := strings.TrimSpace(argStr(m, "person"))
		share := argFloat(m, "share")
		if person == "" || share <= 0 {
			return nil, fmt.Errorf("%s: each entry needs a person and a share above zero", k)
		}
		out = append(out, db.SplitShare{Borrower: person, Share: share})
	}
	return out, nil
}

func argStr(args map[string]any, k string) string {
	if v, ok := args[k]; ok && v != nil {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

func argInt(args map[string]any, k string, def int64) int64 {
	if v, ok := args[k]; ok && v != nil {
		switch n := v.(type) {
		case float64:
			return int64(n)
		case int64:
			return n
		case int:
			return int64(n)
		}
	}
	return def
}

func argBool(args map[string]any, k string, def bool) bool {
	if v, ok := args[k]; ok && v != nil {
		if b, ok := v.(bool); ok {
			return b
		}
	}
	return def
}

func argFloat(args map[string]any, k string) float64 {
	if v, ok := args[k]; ok && v != nil {
		switch n := v.(type) {
		case float64:
			return n
		case int64:
			return float64(n)
		case int:
			return float64(n)
		}
	}
	return 0
}

func argStrSlice(args map[string]any, k string) []string {
	if v, ok := args[k]; ok && v != nil {
		if arr, ok := v.([]any); ok {
			out := make([]string, 0, len(arr))
			for _, x := range arr {
				if s, ok := x.(string); ok && s != "" {
					out = append(out, s)
				}
			}
			return out
		}
	}
	return nil
}

func argInt64Slice(args map[string]any, k string) []int64 {
	if v, ok := args[k]; ok && v != nil {
		if arr, ok := v.([]any); ok {
			out := make([]int64, 0, len(arr))
			for _, x := range arr {
				switch n := x.(type) {
				case float64:
					out = append(out, int64(n))
				case int64:
					out = append(out, n)
				case int:
					out = append(out, int64(n))
				}
			}
			return out
		}
	}
	return nil
}

// userTZLoc resolves the user's captured IANA timezone, falling back to
// Asia/Kolkata for older accounts without one. Cloud Run runs UTC, so deriving a
// "today" or a due-date from a bare time.Now() shifts the day by 5.5h and
// mis-resolves "today"/"tomorrow" for anyone awake past midnight IST. Mirrors
// the api package's userLocation (kept local to avoid an import cycle).
func userTZLoc(ctx context.Context, d *db.DB, uid string) *time.Location {
	var tz string
	d.QueryRowContext(ctx, `SELECT COALESCE(timezone,'') FROM users WHERE id=$1`, uid).Scan(&tz)
	if tz == "" {
		tz = "Asia/Kolkata"
	}
	if l, err := time.LoadLocation(tz); err == nil {
		return l
	}
	if l, err := time.LoadLocation("Asia/Kolkata"); err == nil {
		return l
	}
	return time.UTC
}

// argTxnAt reads a money tool's "date" (YYYY-MM-DD) and optional "time"
// (HH:MM) in the user's zone. No time keeps now's clock, so "yesterday's
// lunch" lands yesterday at this minute rather than at midnight (the API's
// resolveTxnAt rule). No date → now.
func argTxnAt(ctx context.Context, d *db.DB, uid string, args map[string]any) (time.Time, error) {
	loc := userTZLoc(ctx, d, uid)
	now := time.Now().In(loc)
	date := strings.TrimSpace(argStr(args, "date"))
	if date == "" {
		return now, nil
	}
	day, err := time.ParseInLocation("2006-01-02", date, loc)
	if err != nil {
		return now, fmt.Errorf("date must be YYYY-MM-DD")
	}
	hh, mm, ss := now.Hour(), now.Minute(), now.Second()
	if v := strings.TrimSpace(argStr(args, "time")); v != "" {
		t, err := time.Parse("15:04", v)
		if err != nil {
			return now, fmt.Errorf("time must be HH:MM (24-hour)")
		}
		hh, mm, ss = t.Hour(), t.Minute(), 0
	}
	return time.Date(day.Year(), day.Month(), day.Day(), hh, mm, ss, 0, loc), nil
}

// userTZNow is time.Now() in the user's timezone. See userTZLoc.
func userTZNow(ctx context.Context, d *db.DB, uid string) time.Time {
	return time.Now().In(userTZLoc(ctx, d, uid))
}

// buildTools constructs the registry. Captures *Service so tools can
// reach the DB and storage backend.
func (s *Service) buildTools() []Tool {
	d := s.db
	store := s.store
	tmdbAPIKey := s.tmdbAPIKey
	queue := s.reminderQueue
	tools := []Tool{
		// ---------------- READ ----------------
		{
			Name:        "get_current_context",
			Description: "Returns today's date, weekday and time, and a quick summary of the user's day (open task count, habits done/pending, recent memo count). The <now> block in the user's message already has the dates; use this only for fresh counts later in a long chat.",
			Schema:      obj(map[string]*genai.Schema{}),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return getCurrentContextTool(ctx, d, uid)
			},
		},
		{
			Name:        "list_tasks",
			Description: "List the user's tasks with optional filters. Use this before suggesting actions on tasks. Smart filters: 'my_day' (due today), 'important' (starred), 'planned' (has due date), 'week' (week-scoped tasks for the current week), 'month' (month goals for the current month), 'missed' (overdue and still open — past due_date, not done/scratched; a month goal's child sessions are rolled up to the goal, not listed individually), 'blocked', 'inbox' (no list). Scratched (abandoned) tasks are excluded from every smart filter; pass status='scratched' to see them. due_from/due_to match each task's deadline: its due_date, else the Sunday of its week (week tasks), else the last day of its month (month goals); due_by shows it when it isn't due_date. Sorted by starred, priority, then deadline. Each row has open_days (days since created, open tasks only), missed_count (times it went past its date unfinished) and list_name.",
			Schema: obj(map[string]*genai.Schema{
				"smart":     strEnum("Smart-list shortcut: 'my_day' | 'important' | 'planned' | 'week' | 'month' | 'missed' | 'blocked' | 'inbox' | 'all'.", "my_day", "important", "planned", "week", "month", "missed", "blocked", "inbox", "all"),
				"list_id":   intg("Filter to a specific user list."),
				"parent_id": intg("Set to non-zero to fetch children of a parent task. Default returns top-level only."),
				"status":    strEnum("Filter by status: 'open' (todo, in progress or blocked: anything still to do), 'todo', 'in_progress', 'blocked', 'done', 'scratched'.", "open", "todo", "in_progress", "blocked", "done", "scratched"),
				"due_from":  str("Deadline on or after, ISO date YYYY-MM-DD."),
				"due_to":    str("Deadline on or before, ISO date YYYY-MM-DD."),
				"priority":  strEnum("Filter by priority: 'max', 'high', 'medium', 'low'.", "max", "high", "medium", "low"),
				"important": boolean("Restrict to starred tasks."),
				"limit":     intg("Maximum tasks to return (default 50, at most 200)."),
				"offset":    intg(offsetHelp),
			}),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return listTasksTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "list_task_lists",
			Description: "List the user's custom task lists (groupings) with their open-task counts. Use to disambiguate when a request mentions a list by name (e.g. 'add to my Work list').",
			Schema:      obj(map[string]*genai.Schema{}),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return listTaskListsTool(ctx, d, uid)
			},
		},
		{
			Name:        "list_habits",
			Description: "List the user's habits with done-today flag and total log count.",
			Schema:      obj(map[string]*genai.Schema{}),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return listHabitsTool(ctx, d, uid)
			},
		},
		{
			Name:        "list_events",
			Description: "List tracked life events with their last occurrence, entry count, and numeric variables.",
			Schema: obj(map[string]*genai.Schema{
				"archived": boolean("List archived events instead of active events."),
			}),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return listEventsTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "list_event_entries",
			Description: "List recent occurrences for one tracked event, newest first.",
			Schema: obj(map[string]*genai.Schema{
				"event_id": intg("Required event id."),
				"limit":    intg("Maximum entries, default 20 and maximum 100."),
			}, "event_id"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return listEventEntriesTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "list_journal_entries",
			Description: "List recent journal entry dates. Use get_journal_entry to read content.",
			Schema: obj(map[string]*genai.Schema{
				"date_from": str("Lower bound ISO date."),
				"date_to":   str("Upper bound ISO date."),
				"limit":     intg("Default 20, at most 100."),
				"offset":    intg(offsetHelp),
			}),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return listJournalTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "get_journal_entry",
			Description: "Read the full content of one journal entry by date.",
			Schema: obj(map[string]*genai.Schema{
				"date": str("ISO date YYYY-MM-DD."),
			}, "date"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return getJournalTool(ctx, d, store, uid, argStr(args, "date"))
			},
		},
		{
			Name:        "list_recent_memos",
			Description: "Read recent memos. Optional substring filter via 'query'.",
			Schema: obj(map[string]*genai.Schema{
				"limit":  intg("Default 20, at most 100."),
				"offset": intg(offsetHelp),
				"query":  str("Optional ILIKE substring."),
			}),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return listMemosTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "list_media",
			Description: "List the user's media library. Use to avoid recommending things they already have.",
			Schema: obj(map[string]*genai.Schema{
				"status": strEnum("Canonical media status: 'pending', 'in_progress', 'complete', 'waiting', 'new_season', 'upcoming', 'dropped', 'scratched', or 'archived'. new_season is system-detected and read-only.", "pending", "in_progress", "complete", "waiting", "new_season", "upcoming", "dropped", "scratched", "archived"),
				"type":   strEnum("'movie', 'show', 'book'.", "movie", "show", "book"),
				"limit":  intg("Default 30, at most 100."),
				"offset": intg(offsetHelp),
			}),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return listMediaTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "list_bookmarks",
			Description: "List the user's saved bookmarks (links to videos, articles, sites). Filter by kind, unread (read-later queue), or a substring query.",
			Schema: obj(map[string]*genai.Schema{
				"kind":   strEnum("'video' | 'site'.", "video", "site"),
				"unread": boolean("true = only the read-later queue, false = only already-read."),
				"query":  str("Optional ILIKE substring over title/url/note."),
				"limit":  intg("Default 30."),
			}),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return listBookmarksTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "media_taste",
			Description: "Returns the user's taste profile: top-rated titles, favourite genres (weighted by rating), completion vs. drop ratio per type, and most-recently completed entries. Call this once BEFORE tmdb_search when recommending anything so the suggestion is personalised, not generic.",
			Schema:      obj(map[string]*genai.Schema{}),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return mediaTasteTool(ctx, d, uid)
			},
		},
		{
			Name:        "list_finance_accounts",
			Description: "List finance accounts with current computed balance.",
			Schema:      obj(map[string]*genai.Schema{}),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return listAccountsTool(ctx, d, uid)
			},
		},
		{
			Name:        "list_finance_transactions",
			Description: "List finance transactions with filters, newest first. Each row has its account, category_id/category_name and the slate it sits on; totals_by_type sums every matching row (not just this page), so use it for totals instead of adding up pages. Filter by slate_id to see everything on one slate — that is how you answer 'what did the Goa trip cost'. Types: expense, income, transfer_out/transfer_in (a transfer_out with to_investment went into that investment), lend (money someone owes), lend_repayment, refund (money back on a purchase; nets off spending, not income) and writeoff (an adjusted lend: the user let it go, so it counts as spending and moves no money; shown as \"Adjusted\").",
			Schema: obj(map[string]*genai.Schema{
				"account_id":    intg("Filter by account."),
				"category_name": str("Filter by category name; several separated by commas match any of them. 'Unknown' = expenses, income and refunds still waiting for a category (the fallback every such row gets when nothing better fits)."),
				"date_from":     str("ISO date."),
				"date_to":       str("ISO date."),
				"slate_id":      intg("Filter to one slate, from list_slates. Plain is a real slate, so pass its id to see normal life only."),
				"types":         arrayOf(strEnum("", "expense", "income", "transfer_out", "transfer_in", "lend", "lend_repayment", "refund", "writeoff"), "Optional: only these types."),
				"query":         str("Optional words to find in the description, note or amount, e.g. 'swiggy' or 2724."),
				"limit":         intg("Default 50, at most 200."),
				"offset":        intg(offsetHelp),
			}),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return listTxnsTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "list_investments",
			Description: "List the user's investments (SIPs, mutual funds, RDs, FDs): id, name, type, invested_amount, per_cycle amount and frequency, the linked account, auto_debit and next_debit_date. A payment into one is a transfer, not spending.",
			Schema:      obj(map[string]*genai.Schema{}),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return listInvestmentsTool(ctx, d, uid)
			},
		},
		{
			Name:        "list_captures",
			Description: "What the phone's automatic money capture heard lately (bank SMS, payment-app and bank-mail notifications) and what Sajni did with each: created (logged as a transaction, txn_id), absorbed (another copy of a payment already logged, e.g. the bank's email after its SMS; reason names it), confirmed (an RD/SIP instalment Sajni had already posted), asked (same reference, different amount; the user was asked), review (no account matched; the user was asked to file it), ignored (not money that moved, e.g. cashback promos), failed (could not be read). offered = a one-tap link shown with a new row (settle:Person = 'Paid back · Person'), offer_taken = whether the user tapped it (an experiment: untaken offers are false positives). For 'why wasn't X captured', 'why is this a duplicate', 'what did my bank send'. Message text is kept 30 days. Read-only.",
			Schema: obj(map[string]*genai.Schema{
				"outcome": str("Only this outcome (created, absorbed, confirmed, asked, review, ignored, failed)."),
				"search":  str("Words to find in the message, sender or title, e.g. a merchant or an amount like 2724."),
				"days":    intg("How far back, default 7, at most 365."),
				"limit":   intg("Default 30, at most 100."),
			}),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return listCapturesTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "set_capture_tracking",
			Description: "Stop or resume automatic capture for an account the user doesn't keep in Sajni (a Zomato Money wallet, a meal card): messages naming it are ignored instead of asking the user to file them. hint is the account as the messages name it (list_captures shows it as account_hint), e.g. 'Zomato Money' or '7287'. list_captures returns the current list as not_tracked.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"hint":  str("Required. The account as messages name it."),
				"track": boolean("Required. false = stop asking about it, true = ask again."),
				"label": str("Optional display name, e.g. 'Zomato Money'."),
			}, "hint", "track"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return setCaptureTrackingTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "list_lends",
			Description: "List money the user has lent, including borrower, source account, principal, repaid (payments pinned to this lend), outstanding (what is left of it once the person's overall total is spread over their lends, oldest cleared first), optional due date, and status. A lend is a receivable asset, not an expense.",
			Schema:      obj(map[string]*genai.Schema{}),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return listLendsTool(ctx, d, uid)
			},
		},
		{
			Name:        "finance_month",
			Description: "How a month's money went, for 'why is this month so high', 'what did I spend on', savings questions: spent (expenses + adjusted lends − refunds; lends and split shares excluded), split into recurring (payments linked to a Recurring item: Home Contrib, subscriptions, bills) and everyday (the rest); income, saved and savings rate; vs_usual and everyday_vs_usual (Plain spending to the same day, or the whole month once it's over, minus the average of up to 3 earlier months the user recorded in full; usual_basis names them, e.g. 'October': say 'vs October' when it is one month); early = before the 5th, when salary and card bills haven't come in, so don't compare yet; projected month end; categories with change vs usual (positive = driving it up, negative = holding it down; rows still waiting for a category show as Unknown); standouts: payments out of the ordinary with a reason (everyday ones at or above big_line, the size at which payments made up half of the last 90 days' everyday spending; recurring ones well above their usual amount); places (everyday spending by title, with counts); recurring_items: this month's cycles of Recurring items (paid, part_paid = a bill paid in parts not yet marked done, paid = so far, to_come, not_recorded; last = the cycle before's amount); a 12-month trend with recurring and everyday. flow = the month from the salary down, for 'what can I still spend', 'what was left': salary (income linked to an income Recurring item; all income when from_salary is false) − recurring = to_spend, − everyday = left; other_income (interest, cashback) is apart and never in left; in a running month salary_to_come and recurring_to_come are the expected parts already counted in salary and recurring. average = the same figures averaged over the last finished months ('what do I spend in a month'). made_up = what everyday adds up to: top payments (less their refunds), then rest by category. A running month's own row in the trend takes salary, to_spend and left from flow, but its recurring is only what is paid so far. A refund linked to its purchase counts in the month of the purchase. Slates count in totals but not in comparisons. For what's inside one category use finance_category. Read-only.",
			Schema: obj(map[string]*genai.Schema{
				"month": str("YYYY-MM. Defaults to this month."),
			}),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return financeMonthTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "finance_category",
			Description: "One spending category in a month, for 'why is Food so high', 'what made subscriptions go up', 'what did I spend on Party': spent, count, typical payment, usual and change (as finance_month), its spending in the last six months, places (titles) with each one's change vs usual (what moved it, rises and falls), every payment that month (newest first; refunds negative; recurring = linked to a Recurring item), and for_others (what was paid for other people in it, not counted in spent). category_id comes from finance_month's categories or list_finance_categories. Read-only.",
			Schema: obj(map[string]*genai.Schema{
				"category_id": intg("The spending category's id."),
				"month":       str("YYYY-MM. Defaults to this month."),
			}, "category_id"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return financeCategoryTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "list_slates",
			Description: "List the user's slates with each one's lifetime transaction count and total spend. A slate answers 'is this normal life or not?' — every transaction is in exactly one. 'Plain' (is_plain=true) is normal life and is where everything lands by default; every other slate is an outlier the user named, like a trip or a one-off purchase. Budgets ignore slates they do not explicitly name, which is what keeps the user's baseline spending clean.",
			Schema:      obj(map[string]*genai.Schema{}),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return listSlatesTool(ctx, d, uid)
			},
		},
		{
			Name:        "create_slate",
			Description: "Create a slate — a named bundle of spending that sits outside normal life, like 'Goa Trip' or 'Fridge'. Transactions filed into it stop counting toward the user's ordinary budgets. Use move_transactions_to_slate afterwards to put existing transactions in it.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"name":  str("Required. e.g. 'Goa Trip'."),
				"color": str("Optional hex color."),
			}, "name"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return createSlateTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "update_slate",
			Description: "Rename, recolor or archive a slate. Archiving keeps a finished trip out of the pickers without touching its transactions — budgets that name it keep counting them. Plain cannot be renamed or archived. To actually remove a slate's spending from itself, move the transactions back to Plain instead.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"slate_id": intg("Required. From list_slates."),
				"name":     str("New name."),
				"color":    str("New hex color."),
				"archived": {Type: genai.TypeBoolean, Description: "true to archive, false to bring it back."},
			}, "slate_id"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return updateSlateTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "move_transactions_to_slate",
			Description: "Move existing transactions into a slate in one go — the retroactive sweep. Use this when the user realises after the fact that a run of spending was a trip or something unusual: get the ids from list_finance_transactions, then move them. Pass slate_id=0 to move them back to Plain (normal life).",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"transaction_ids": arrayOf(intg(""), "Required. Transaction ids from list_finance_transactions."),
				"slate_id":        intg("Target slate from list_slates; 0 or omitted = Plain."),
			}, "transaction_ids"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return moveToSlateTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "list_finance_categories",
			Description: "List the user's finance categories (such as 'Food & Dining', 'Rent', 'Utilities', 'Salary', etc.) with their kind ('expense' or 'income'). Each kind has one 'Unknown' (fallback: true): where a row goes when no better category fits; it can't be deleted or renamed, and a row in it still needs sorting.",
			Schema: obj(map[string]*genai.Schema{
				"kind": strEnum("Optional filter: 'expense' | 'income'.", "expense", "income"),
			}),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return listCategoriesTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "list_finance_budgets",
			Description: "List the user's budgets with their window, total budget amount, total actual spent, and category breakdown (target vs spent). A budget is a lens, not a container: several can read the same transaction, nothing resets, and each one owns the window it was created for (window_start/window_end may be empty, meaning no date bound). slate_names, when present, is the only spending it counts; when absent it counts Plain (normal life) only. Use this to see if the user is over budget or analyzing spending.",
			Schema: obj(map[string]*genai.Schema{
				"limit": intg("Maximum budgets to return (default 10)."),
			}),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return listBudgetsTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "create_budget",
			Description: "Create a budget — a spending limit over a window, with optional per-category caps and an optional slate lens. Budgets never reset: to budget next month, create another one with the next window. Leave slate_ids empty to count normal life only (Plain), which is what the user wants for an ordinary budget; pass a single outlier slate to budget that trip or event instead.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"name":         str("Required. e.g. 'August household' or 'Goa trip'."),
				"total_amount": num("Required. Overall limit."),
				"start_date":   str("Optional ISO date. Omit both dates for no date bound."),
				"end_date":     str("Optional ISO date."),
				"slate_ids":    arrayOf(intg(""), "Optional slate ids from list_slates. Empty = Plain (normal life) only."),
				"caps":         arrayOf(obj(map[string]*genai.Schema{"category_id": intg("From list_finance_categories."), "amount": num("Cap for that category.")}), "Optional soft per-category caps. They warn, they do not block."),
			}, "name", "total_amount"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return createBudgetTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "tmdb_search",
			Description: "Search TMDB for real movie or show metadata (title, year, release_date, release_state, poster, overview). Use this before recommending media so the suggestion comes with real data and an external_id you can pass to add_media.",
			Schema: obj(map[string]*genai.Schema{
				"q":    str("Movie or show title to search."),
				"type": strEnum("'movie' or 'show'. Defaults to movie.", "movie", "show"),
			}, "q"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return tmdbSearchTool(ctx, argStr(args, "q"), argStr(args, "type"), tmdbAPIKey)
			},
		},
		{
			Name:        "find_free_slots",
			Description: "Find available time blocks of the requested duration on a given day, considering tasks with scheduled_at. Respects work hours (default 09:00–21:00).",
			Schema: obj(map[string]*genai.Schema{
				"date":         str("ISO date YYYY-MM-DD."),
				"duration_min": intg("Slot length in minutes. Default 60."),
				"earliest":     str("HH:MM lower bound (default 09:00)."),
				"latest":       str("HH:MM upper bound (default 21:00)."),
			}, "date"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return findFreeSlotsTool(ctx, d, uid, args)
			},
		},

		// ---------------- WRITE ----------------
		{
			Name:        "create_task",
			Description: "Create a new task. Resolve relative dates ('tomorrow', 'next monday') from today's date (get_current_context only if you don't have it). Use list_task_lists to look up list_id by name; use list_tasks to find a parent_task_id when nesting. Explicit 'remind me to X at <time>' wording belongs in create_reminder, not here. A task given scheduled_at reminds the user at that time by default (as in the apps); pass remind=false only when the user says the time is just for planning.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"title":            str("Required. Short title."),
				"description":      str("Optional details."),
				"priority":         strEnum("'max' | 'high' | 'medium' | 'low' (max = the most urgent). Default 'medium'.", "max", "high", "medium", "low"),
				"color":            str("Optional task accent: #2D5A4F, #7C9A92, #C49A6C, #A14B4F, #4F6FA1, #8B6FA1, or #7A7A7A."),
				"due_date":         str("Optional ISO date YYYY-MM-DD."),
				"week_of":          str("Optional. Makes this a week-scoped task with no specific day — pass the ISO Monday date (YYYY-MM-DD) of the target week. Shows in the 'This Week' list. Mutually exclusive with due_date."),
				"month_of":         str("Optional. Makes this a month goal with no specific day — pass the ISO 1st-of-month date (YYYY-MM-DD), e.g. 2026-06-01. Shows in the 'This Month' list; the user breaks it into dated child sessions (create them with parent_task_id + due_date). Mutually exclusive with due_date and week_of. Don't invent session dates — create only the goal unless the user gives a schedule."),
				"scheduled_at":     str("Optional ISO timestamp with offset, e.g. 2026-05-30T17:00:00+05:30. The event/reminder time."),
				"remind":           boolean("Optional. Notify the user at scheduled_at (their email/push choice). Defaults to true when scheduled_at is given; false turns it off."),
				"notify_emails":    arrayOf(str(""), "Optional. Extra email addresses to also notify when this task's reminders fire (e.g. a friend for a meet-up). Max 3."),
				"duration_minutes": intg("Optional. Default 30."),
				"list_id":          intg("Optional. Place the task inside this user list."),
				"parent_task_id":   intg("Optional. Make this a subtask of the given task id."),
				"important":        boolean("Optional. Star the task (Important smart list)."),
				"steps":            arrayOf(str(""), "Optional inline checklist (array of step text strings)."),
				"tags":             arrayOf(str(""), "Optional tag list."),
				"plan_id":          intg("Optional. Puts the task in a Journal plan (from list_plans): it lands on due_date when the plan runs that day, else on the plan's next occurrence. The plan's own alert covers it, so leave remind off."),
				"recurrence":       taskRepeatSchema(),
			}, "title"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return createTaskTool(ctx, d, queue, uid, args)
			},
		},
		{
			Name:        "create_task_list",
			Description: "Create a new top-level task list (grouping). Useful when the user says 'put these under a new Work list' or similar.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"name":  str("Required. Display name."),
				"color": str("Optional hex like '#2D5A4F'."),
				"icon":  str("Optional icon hint (free-form, frontend may map)."),
			}, "name"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return createTaskListTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "update_task",
			Description: "Edit an existing task in place: title, description, priority, due_date, repeat, and/or move it between lists. This is the only way to move or promote a task to a different list — pass list_id (resolve names via list_task_lists), or to_inbox=true to clear its list. Only the fields you pass change. For reminder/scheduled-time edits use reschedule_task instead.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"id":             intg("Required. Task id (use list_tasks to find it)."),
				"title":          str("Optional. New title."),
				"description":    str("Optional. New details."),
				"priority":       strEnum("Optional. 'max' | 'high' | 'medium' | 'low'.", "max", "high", "medium", "low"),
				"color":          str("Optional task accent from the supported muted palette. Pass an empty string to clear it."),
				"due_date":       str("Optional. New due date, ISO YYYY-MM-DD."),
				"list_id":        intg("Optional. Move the task into this list."),
				"parent_task_id": intg("Optional. Re-parent as a subtask of this task id."),
				"to_inbox":       boolean("Optional. true clears the task's list (promote to Inbox). Ignored when list_id is set."),
				"recurrence":     taskRepeatSchema(),
				"stop_repeating": boolean("Optional. true makes a repeating task one-off."),
			}, "id"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return updateTaskTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "set_task_important",
			Description: "Toggle or set the 'important' star on a task.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"id":        intg("Task id."),
				"important": boolean("true to star, false to unstar."),
			}, "id", "important"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				id := argInt(args, "id", 0)
				if id == 0 {
					return nil, nil, fmt.Errorf("missing id")
				}
				val := argBool(args, "important", false)
				res, err := d.ExecContext(ctx, `UPDATE tasks SET important=$1, updated_at=NOW() WHERE id=$2 AND user_id=$3`, val, id, uid)
				if err != nil {
					return nil, nil, err
				}
				if n, _ := res.RowsAffected(); n == 0 {
					return nil, nil, fmt.Errorf("task not found")
				}
				return map[string]any{"id": id, "important": val},
					map[string]any{"kind": "task_updated", "id": id, "route": "/tasks"}, nil
			},
		},
		{
			Name:        "block_task",
			Description: "Mark a task blocked by one other active task. Use list_tasks to resolve both ids. Chains are allowed; self-links, terminal blockers, and cycles are rejected. Blocked tasks remain eligible for reminders and can become missed.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"id":         intg("Required. Task that cannot proceed."),
				"blocker_id": intg("Required. Active task that must resolve first."),
			}, "id", "blocker_id"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return blockTaskTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "mark_task_done",
			Description: "Mark a task as done. Refused while any of its subtasks are still open or any of its steps are unticked: tell the user which ones remain.",
			Mutating:    true,
			Schema:      obj(map[string]*genai.Schema{"id": intg("Task id.")}, "id"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				id := argInt(args, "id", 0)
				if id == 0 {
					return nil, nil, fmt.Errorf("missing id")
				}
				var prev string
				d.QueryRowContext(ctx, `SELECT status FROM tasks WHERE id=$1 AND user_id=$2`, id, uid).Scan(&prev)
				if prev == "" {
					return nil, nil, fmt.Errorf("task not found")
				}
				if n := db.OpenSubtaskCount(ctx, d, uid, int64(id)); n > 0 {
					return nil, nil, fmt.Errorf("%s", db.OpenSubtasksMessage(n))
				}
				if n := db.OpenStepCount(ctx, d, uid, int64(id)); n > 0 && prev != "done" {
					return nil, nil, fmt.Errorf("%s", db.OpenStepsMessage(n))
				}
				_, err := d.Exec(`UPDATE tasks SET status='done', blocked_by_task_id=NULL, updated_at=NOW() WHERE id=$1 AND user_id=$2`, id, uid)
				if err == nil && prev != "done" {
					// The task's history shows it, as when done in the app.
					d.ExecContext(ctx, `INSERT INTO task_events (user_id, task_id, kind, from_val, to_val) VALUES ($1,$2,'status',$3,'done')`, uid, id, prev)
				}
				if err != nil {
					return nil, nil, err
				}
				unblockAITaskDependents(ctx, d, uid, id)
				// Marking the last open session of a month goal done finishes it.
				var doneGoal int64
				if err := d.QueryRow(`
					UPDATE tasks g SET status='done', blocked_by_task_id=NULL, updated_at=NOW()
					 WHERE g.user_id=$2 AND g.month_of IS NOT NULL
					   AND g.status NOT IN ('done','scratched')
					   AND g.id = (SELECT parent_task_id FROM tasks WHERE id=$1 AND user_id=$2)
					   AND EXISTS (SELECT 1 FROM tasks c WHERE c.parent_task_id=g.id AND c.user_id=$2)
					   AND NOT EXISTS (SELECT 1 FROM tasks c WHERE c.parent_task_id=g.id AND c.user_id=$2 AND c.status NOT IN ('done','scratched'))
					 RETURNING g.id`, id, uid).Scan(&doneGoal); err == nil {
					unblockAITaskDependents(ctx, d, uid, doneGoal)
				}
				return map[string]any{"id": id, "status": "done"},
					map[string]any{"kind": "task_done", "id": id}, nil
			},
		},
		{
			Name:        "reschedule_task",
			Description: "Move an existing task's due date and/or time. The main way to clear 'missed' (overdue) tasks — set due_date to a future day. Resolve relative dates from today's date (get_current_context only if you don't have it). Moving a past due_date forward is recorded as a reschedule in the task's lifecycle (not a miss). Pass scheduled_at to also set a time + reminder; due_date follows the scheduled day if omitted.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"id":           intg("Required. Task id (use list_tasks, smart='missed' to find overdue ones)."),
				"due_date":     str("New due date, ISO YYYY-MM-DD."),
				"scheduled_at": str("Optional new event time, ISO with offset e.g. 2026-06-06T17:00:00+05:30. Re-arms the reminder."),
				"remind":       boolean("Optional. Notify the user at scheduled_at. Giving a task without a time its first scheduled_at turns this on unless you pass false."),
			}, "id"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return rescheduleTaskTool(ctx, d, queue, uid, args)
			},
		},
		{
			Name:        "scratch_task",
			Description: "Scratch (abandon) a task the user has decided not to do — it drops out of open lists, My Day, Missed, and reminders, but is kept (struck-through) and reversible. Prefer this over delete_task when the user says 'drop', 'skip', 'never mind', 'cancel' a task. Pass unscratch=true to restore it to 'todo'.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"id":        intg("Required. Task id."),
				"unscratch": boolean("Optional. true restores a scratched task back to 'todo'."),
			}, "id"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return scratchTaskTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "delete_task",
			Description: "Delete a task permanently.",
			Mutating:    true,
			Schema:      obj(map[string]*genai.Schema{"id": intg("Task id.")}, "id"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				id := argInt(args, "id", 0)
				if id == 0 {
					return nil, nil, fmt.Errorf("missing id")
				}
				var exists int
				d.QueryRowContext(ctx, `SELECT 1 FROM tasks WHERE id=$1 AND user_id=$2`, id, uid).Scan(&exists)
				if exists != 1 {
					return nil, nil, fmt.Errorf("task not found")
				}
				unblockAITaskTreeDependents(ctx, d, uid, id)
				// As in the app: the rows cascade down the subtasks, but tags
				// and backlinks sit in side tables keyed by id.
				d.ExecContext(ctx, `
					WITH RECURSIVE tree AS (
						SELECT id FROM tasks WHERE id=$1 AND user_id=$2
						UNION
						SELECT t.id FROM tasks t JOIN tree ON t.parent_task_id=tree.id WHERE t.user_id=$2
					), gone_tags AS (
						DELETE FROM tags WHERE user_id=$2 AND entity_type='task' AND entity_id IN (SELECT id FROM tree)
					)
					DELETE FROM backlinks WHERE user_id=$2 AND source_type='task' AND source_id IN (SELECT id FROM tree)`, id, uid)
				d.DeleteTaskFiles(ctx, store, uid, int64(id))
				_, err := d.Exec(`DELETE FROM tasks WHERE id=$1 AND user_id=$2`, id, uid)
				if err != nil {
					return nil, nil, err
				}
				return map[string]any{"id": id, "deleted": true},
					map[string]any{"kind": "task_deleted", "id": id}, nil
			},
		},
		{
			Name:        "add_task_reminder",
			Description: "Add a reminder to a task at a specific time. A task can carry multiple reminders on any date — each emails the user at that instant, independent of the task's own time. Resolve relative times from today's date (get_current_context only if you don't have it); use list_tasks to find the task id.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"task_id":   intg("Required. Task to remind about."),
				"remind_at": str("Required. ISO timestamp with offset, e.g. 2026-06-27T09:00:00+05:30."),
			}, "task_id", "remind_at"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				tid := argInt(args, "task_id", 0)
				at := strings.TrimSpace(argStr(args, "remind_at"))
				if tid == 0 || at == "" {
					return nil, nil, fmt.Errorf("missing task_id or remind_at")
				}
				var owned int
				d.QueryRowContext(ctx, `SELECT 1 FROM tasks WHERE id=$1 AND user_id=$2`, tid, uid).Scan(&owned)
				if owned != 1 {
					return nil, nil, fmt.Errorf("task not found")
				}
				var rid int64
				var remindAt time.Time
				if err := d.QueryRowContext(ctx, `INSERT INTO task_reminders (user_id, task_id, remind_at) VALUES ($1,$2,$3) RETURNING id, remind_at`, uid, tid, at).Scan(&rid, &remindAt); err != nil {
					return nil, nil, err
				}
				enqueueMultiReminder(ctx, queue, rid, remindAt)
				return map[string]any{"id": rid, "task_id": tid, "remind_at": at},
					map[string]any{"kind": "task_updated", "id": tid, "route": "/tasks"}, nil
			},
		},
		{
			Name:        "create_habit",
			Description: "Create a new habit to track.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"name":      str("Required. Short label, 20 characters max (e.g. 'Morning walk')."),
				"frequency": strEnum("'daily' | 'weekly' | 'fortnightly' | 'monthly'. Default 'daily'.", "daily", "weekly", "fortnightly", "monthly"),
				"color":     str("Hex like '#2D5A4F'."),
			}, "name"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return createHabitTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "log_habit",
			Description: "Log that a habit was completed in the cadence period containing a given date.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"habit_id": intg("Habit id."),
				"date":     str("ISO date. Defaults to today."),
			}, "habit_id"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return logHabitPeriodTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "create_event",
			Description: "Create a tracked life event such as Haircut, Beard trim, Leave, or Car service.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"name":        str("Required event name."),
				"description": str("Optional definition of what counts as this event."),
				"color":       str("Hex colour like '#2D5A4F'."),
				"icon":        str("Icon key such as calendar, scissors, briefcase, car, heart, or star."),
			}, "name"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return createEventTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "update_event",
			Description: "Rename, describe, recolour, re-icon, archive, or restore a tracked event.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"event_id":    intg("Required event id."),
				"name":        str("New event name."),
				"description": str("New event description."),
				"color":       str("New hex colour."),
				"icon":        str("New icon key."),
				"archived":    boolean("True to archive, false to restore."),
			}, "event_id"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return updateEventTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "delete_event",
			Description: "Permanently delete a tracked event and all its entries and variable values.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"event_id": intg("Required event id."),
			}, "event_id"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return deleteEventTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "add_event_variable",
			Description: "Add a numeric variable to a tracked event, such as Cost with unit ₹ or Length with unit mm.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"event_id": intg("Required event id."),
				"name":     str("Required variable name."),
				"unit":     str("Optional unit such as ₹, mm, km, kg, or days."),
			}, "event_id", "name"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return addEventVariableTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "update_event_variable",
			Description: "Rename a numeric event variable or change its unit.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"event_id":    intg("Required event id."),
				"variable_id": intg("Required variable id."),
				"name":        str("New variable name."),
				"unit":        str("New unit."),
			}, "event_id", "variable_id"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return updateEventVariableTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "delete_event_variable",
			Description: "Permanently delete an event variable and every historical value recorded for it.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"event_id":    intg("Required event id."),
				"variable_id": intg("Required variable id."),
			}, "event_id", "variable_id"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return deleteEventVariableTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "log_event",
			Description: "Record one timestamped occurrence for a tracked event.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"event_id":    intg("Required event id."),
				"occurred_at": str("RFC3339 timestamp with offset. Defaults to now."),
				"note":        str("Optional occurrence note."),
				"values": arrayOf(obj(map[string]*genai.Schema{
					"variable_id": intg("Variable id."),
					"value":       num("Numeric value."),
				}, "variable_id", "value"), "Optional numeric values."),
			}, "event_id"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return logEventTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "update_event_entry",
			Description: "Update the timestamp, note, or numeric values of an event occurrence.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"event_id":    intg("Required event id."),
				"entry_id":    intg("Required occurrence id."),
				"occurred_at": str("New RFC3339 timestamp with offset."),
				"note":        str("New note."),
				"values": arrayOf(obj(map[string]*genai.Schema{
					"variable_id": intg("Variable id."),
					"value":       num("Numeric value."),
				}, "variable_id", "value"), "Replacement numeric values."),
			}, "event_id", "entry_id"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return updateEventEntryTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "delete_event_entry",
			Description: "Permanently delete one event occurrence.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"event_id": intg("Required event id."),
				"entry_id": intg("Required occurrence id."),
			}, "event_id", "entry_id"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return deleteEventEntryTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "create_memo",
			Description: "Capture a quick memo / note-to-self.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"content": str("The memo body."),
				"pinned":  boolean("Pin to top."),
				"tags":    arrayOf(str(""), "Optional tags."),
			}, "content"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return createMemoTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "create_journal_entry",
			Description: "Write in the journal for a date. Adds the text to the end of that day's entry (creating it if needed); mode='replace' overwrites the whole day and is only for when the user asks to rewrite it. Markdown; optional location_label (short, e.g. 'Cinepolis, Vashi') sets the location pill.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"date":           str("ISO date. Defaults to today in the user's timezone."),
				"content":        str("Markdown to add (or, with mode='replace', the whole entry)."),
				"mode":           strEnum("append (default) or replace.", "append", "replace"),
				"location_label": str("Optional short place label like 'Cinepolis, Vashi'. Omit to keep the current one."),
			}, "content"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return createJournalTool(ctx, d, store, uid, args)
			},
		},
		{
			Name:        "create_note",
			Description: "Create a markdown note in the user's notes. Optional folder path (e.g. 'work/q2'). If title is empty, it's derived from the first content line.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"title":       str("Optional. If empty, derived from first content line."),
				"content":     str("Markdown body."),
				"folder":      str("Optional. Folder path like 'work/q2'."),
				"description": str("Optional one-line summary shown on the notes home cards."),
				"tags":        arrayOf(str(""), "Optional tags; added to the text as #tag."),
			}, "content"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return createNoteTool(ctx, d, store, uid, args)
			},
		},
		{
			Name:        "create_folder",
			Description: "Create a folder under the user's notes tree. Path uses '/' separators (e.g. 'work/q2').",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"path": str("Required. Folder path like 'work/q2'."),
			}, "path"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return createFolderTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "pin_note",
			Description: "Pin or unpin a note so it sorts to the top of the notes list.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"note_id": intg("Note id."),
				"pinned":  boolean("true to pin, false to unpin. Defaults to true."),
			}, "note_id"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return pinNoteTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "pin_folder",
			Description: "Pin or unpin a notes folder so it sorts to the top of the folder tree.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"path":   str("Folder path like 'work/q2'."),
				"pinned": boolean("true to pin, false to unpin. Defaults to true."),
			}, "path"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return pinFolderTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "add_media",
			Description: "Add a movie / show / book to the user's library. Call this whenever the user mentions a title they have consumed, are consuming, or plan to consume. Status mapping: 'complete' for past-tense (\"I watched\", \"already saw\", \"finished\", \"just read\"), 'in_progress' for current consumption (\"halfway through\", \"on episode 4\"), 'pending' for intent (\"want to watch\", \"need to read\"). Do not use task status 'done' for media. If you have an external_id from tmdb_search, pass it along with poster_url, year, release_date, and genre to fully populate the entry.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"title":        str("Required. Exact title."),
				"type":         strEnum("'movie' | 'show' | 'book'.", "movie", "show", "book"),
				"status":       strEnum("'pending' | 'in_progress' | 'complete' | 'waiting' | 'dropped' | 'scratched' | 'archived'. Pick based on the user's wording — past tense ⇒ 'complete'. Default 'pending' only when unclear. Upcoming is derived automatically from a future release_date.", "pending", "in_progress", "complete", "waiting", "dropped", "scratched", "archived"),
				"external_id":  str("Optional TMDB external id from tmdb_search."),
				"year":         intg("Optional release year."),
				"release_date": str("Optional release date from tmdb_search, YYYY-MM-DD."),
				"genre":        str("Optional."),
				"poster_url":   str("Optional."),
				"rating":       intg("Optional 1–5 star rating, only when user expressed one."),
			}, "title", "type"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return addMediaTool(ctx, d, uid, args, tmdbAPIKey)
			},
		},
		{
			Name:        "create_bookmark",
			Description: "Save a link (website, video, article) to the user's bookmarks. New bookmarks land in the read-later queue (unread).",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"url":   str("Required. Full http(s) URL."),
				"title": str("Optional. If omitted the host is used."),
				"note":  str("Optional context. #tags are extracted."),
			}, "url"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return createBookmarkTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "update_bookmark",
			Description: "Update a bookmark: mark read/unread, archive/unarchive, or change title/note. Use list_bookmarks first to find the id.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"id":       intg("Required. Bookmark id."),
				"unread":   boolean("false = mark as read."),
				"archived": boolean("true = archive."),
				"title":    str("Optional new title."),
				"note":     str("Optional new note."),
			}, "id"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return updateBookmarkTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "list_billers",
			Description: "List the user's recurring items (shown as Billers): payments that repeat (Home Contrib, ChatGPT, electricity) and money expected in (income: true, e.g. Salary). kind 'subscription' = a fixed amount, 'bill' = it varies (amount is an estimate). Each has its next due date, account, frequency and whether Sajni posts it by itself (auto_renew); otherwise it waits for the payment, which ticks it when one that fits is recorded. state is 'upcoming' (nothing owed yet: a fixed item, income, or a bill with no bill_day), 'awaiting_bill' (a varying bill whose bill hasn't come; it comes on bill_date), 'due' (the bill has come), 'paid' (this cycle is done and its due date hasn't passed) or 'not_recorded' (its day passed with nothing recorded). in_parts items (electricity: sometimes an advance, then the rest) gather every payment that fits into the open bill until the user marks it done (mark_biller_done); so_far is what the open bill holds. suggestions lists things paid monthly that aren't items yet (offer to make one; never create without the user). Use for 'what's coming up?' or 'did Home Contrib go?'.",
			Schema: obj(map[string]*genai.Schema{
				"include_archived": boolean("Include archived rows."),
			}),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return listBillersTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "list_card_bills",
			Description: "Credit card bills, worked out from each card's own transactions (nothing to set up). Per card: owed (what it owes now), open (the running cycle: its bill so far), and bills, latest first. A cycle runs from one statement day to the next (a charge on the statement day goes on the next bill); a bill is what the card owed when its cycle closed, with its due date, paid, left, paid_on and state (due | paid | late | none); refunded = the part of paid that refunds after the close covered (the user paid paid − refunded). Breakdown: spends (the user's own), for_others (shares paid for people, now lends), cashback, refunds, carried (unpaid from the last bill). Paying a bill is a transfer to the card (create_transaction type transfer with to_account_id), never spending. partial = the cycle began before the card was in Sajni. Use for 'what's my slice bill?' or 'is my card paid?'.",
			Schema: obj(map[string]*genai.Schema{
				"account_id": intg("One card only."),
			}),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				cards, err := db.ListCardBills(ctx, d, uid, argInt(args, "account_id", 0), time.Now(), userTZLoc(ctx, d, uid))
				return map[string]any{"cards": cards}, nil, err
			},
		},
		{
			Name:        "create_biller",
			Description: "Create a recurring item (shown as a Biller). kind='subscription' for a fixed amount (Netflix, Home Contrib ₹22,000) or 'bill' when it varies (electricity; amount is an optional estimate). income=true for money expected in (Salary). By default it waits: a payment that fits (same direction; its account, or with no account_id any account but the payment must mention a word of the item's name, e.g. 'MSEDCL Electricity'; the amount; a day in that cycle: after the previous due date up to this one, or late while this due date is nearer than the next) ticks it, and if nothing is recorded by 8 pm on the due day the user gets one nudge. auto_renew=true makes Sajni post it itself on the due date (needs account_id); only for payments that send no message.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"name":          str("Required. e.g. 'Netflix', 'Home Contrib', 'Salary'."),
				"kind":          strEnum("'subscription' (fixed amount, default) or 'bill' (varies).", "subscription", "bill"),
				"amount":        num("Required for a fixed amount; the estimate when it varies."),
				"frequency":     strEnum("weekly | fortnightly | monthly | bimonthly | quarterly | yearly. Default monthly.", "weekly", "fortnightly", "monthly", "bimonthly", "quarterly", "yearly"),
				"next_due_date": str("ISO date of the next payment. Defaults to today. Its day of the month is kept (a 31st stays the last day in shorter months)."),
				"account_id":    intg("The account it is paid from (or lands in, for income). Required when auto_renew=true."),
				"category_id":   intg("Optional category (an income category for income)."),
				"income":        boolean("Money expected in (Salary), not a payment."),
				"auto_renew":    boolean("Sajni posts it itself on each due date. Off by default."),
				"remind_task":   boolean("If true (and not auto_renew), a 'Pay {name}' task is made each cycle."),
				"alert_days":    intg("Days before the due date to alert (default 3)."),
				"in_parts":      boolean("Paid in parts (an advance, then the rest; or all at once): payments add up on the open bill, which is paid only once marked done (mark_biller_done)."),
				"bill_day":      intg("For kind 'bill' paid out monthly or less often: the day of the month its bill comes (1–31; later than the due day = the month before). From then it reads due and the user is notified; omit if unknown."),
				"notes":         str("Optional."),
			}, "name"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return createBillerTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "pay_biller",
			Description: "Mark one cycle of a recurring item paid and move its due date on. Default: posts a row on the item's account (an expense, or income for income items; pass amount for the actual). With attach_txn_ids it links rows already recorded instead and posts nothing; prefer that when the payment is already in transactions (a payment that fits usually ticks the item by itself). Pass due_date from list_billers so a repeat can't pay the next cycle too; already_paid=true means that cycle was recorded before. On an in_parts item the payment is one more part of that bill, which stays open (so_far = its total) unless done=true.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"biller_id":      intg("Required."),
				"due_date":       str("The cycle's due date as list_billers shows it (next_due_date)."),
				"amount":         num("Override the item's amount for this cycle (the actual, when it varies)."),
				"paid_date":      str("ISO date. Defaults to the user's today."),
				"attach_txn_ids": arrayOf(intg(""), "Existing transaction ids to link as this cycle's payment (nothing is posted)."),
				"done":           boolean("in_parts items only: this payment finishes the bill."),
			}, "biller_id"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return payBillerTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "mark_biller_done",
			Description: "Mark the open bill of a recurring item paid in parts (in_parts, e.g. electricity: an advance, then the rest) done at what its payments add up to, and move the item to its next cycle. A bill with nothing paid is refused (record a payment with pay_biller first). done=false reopens the latest bill instead, so more payments can join it.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"biller_id": intg("Required."),
				"due_date":  str("The bill's due date (list_billers next_due_date). Default: the open one."),
				"done":      boolean("false = reopen the latest bill. Default true."),
			}, "biller_id"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return markBillerDoneTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "unlink_biller_payment",
			Description: "Undo one recorded cycle of a recurring item: a payment Sajni attached to the wrong item, or a cycle marked paid by mistake. The cycle is due again; its transactions stay as they are. payment_id comes from the item's payments (list_billers gives last_payment_id for the newest).",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"biller_id":  intg("Required."),
				"payment_id": intg("Required. The cycle's payment id."),
				"txn_id":     intg("Only take this one transaction out of the bill (a part paid in parts); the rest stay."),
			}, "biller_id", "payment_id"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return unlinkBillerPaymentTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "dismiss_recurring_suggestion",
			Description: "Hide a 'looks like it repeats' suggestion for good (the user says it doesn't repeat). key comes from list_billers' suggestions. To accept one instead, create_biller with its title, amount, account and next_due_date.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"key": str("Required. The suggestion's key."),
			}, "key"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return dismissRecurringSuggestionTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "time_travel",
			Description: "Semantic event lookup across journals, memos, notes, transactions, media, and journal location pills. Use for 'when did I last X?', 'how long since I met Y?', 'what was that place I went to in March?'. Returns ranked matches with date + a short context excerpt.",
			Schema: obj(map[string]*genai.Schema{
				"query":     str("Required. Natural language query e.g. 'last time I met Jay'."),
				"types":     arrayOf(str(""), "Optional whitelist: journal, memo, note, transaction, media, location."),
				"date_from": str("Optional ISO lower bound."),
				"date_to":   str("Optional ISO upper bound."),
				"limit":     intg("Default 10."),
			}, "query"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return timeTravelTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "reroll_avatar",
			Description: "Generate a different profile avatar for the user. The new avatar stays consistent across pages, sessions, and devices until rerolled again.",
			Mutating:    true,
			Schema:      obj(map[string]*genai.Schema{}),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return rerollAvatarTool(ctx, d, uid)
			},
		},
		{
			Name:        "generate_theme",
			Description: "Generate and immediately activate a new Material 3 color theme from a natural-language prompt (e.g. 'dusty rose calm' or 'forest morning'). Picks primary, secondary, tertiary, and neutral seed colors and saves the theme to the user's profile.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"prompt": str("Required. Free-form description of the mood, vibe, or palette."),
			}, "prompt"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return generateThemeTool(ctx, s, uid, args)
			},
		},
		{
			Name:        "list_themes",
			Description: "List the user's saved AI-generated color themes. Built-in presets are selected directly in Settings and are not part of this list. Useful before activating a saved theme by name.",
			Schema:      obj(map[string]*genai.Schema{}),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return listThemesTool(ctx, d, uid)
			},
		},
		{
			Name:        "activate_theme",
			Description: "Switch the user to a saved theme by id. Use list_themes first to find the id.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"id": intg("Theme id."),
			}, "id"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return activateThemeTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "list_insights",
			Description: "List the user's generated cross-module insights (spending spikes, habit streak correlations, journal cadence, etc). Optionally filter by window.",
			Schema: obj(map[string]*genai.Schema{
				"window": strEnum("Optional: 1w | 2w | 1m | 6m | 1y.", "1w", "2w", "1m", "6m", "1y"),
				"limit":  intg("Default 10."),
			}),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return listInsightsTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "list_thinking_projects",
			Description: "List the user's Thinking projects (containers of typed thought-cards). Use to find an existing project before adding a thought, or to summarize what the user is currently thinking about.",
			Schema:      obj(map[string]*genai.Schema{}),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return listThinkingProjectsTool(ctx, d, uid)
			},
		},
		{
			Name:        "get_thinking_project",
			Description: "Read one Thinking project with its cards, open/closed states, recent comments, and answer or resolution history. Use when the user references a project by name and you need its current context before answering or acting.",
			Schema: obj(map[string]*genai.Schema{
				"id": intg("Project id."),
			}, "id"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return getThinkingProjectAITool(ctx, d, uid, args)
			},
		},
		{
			Name:        "create_thinking_project",
			Description: "Start a new Thinking project. Use when the user asks to 'start thinking about X' or 'open a project for Y'. Returns the new project id so you can immediately add_thought cards to it.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"title":       str("Required. Short title for the project."),
				"description": str("Optional one-line description."),
			}, "title"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return createThinkingProjectAITool(ctx, d, uid, args)
			},
		},
		{
			Name:        "add_thought",
			Description: "Add a typed thought-card to a Thinking project. Pick the most fitting kind: 'note' (fallback), 'entity', 'question', 'idea', 'reflection', 'claim', 'fact', 'hypothesis', 'evidence', 'contradiction', 'decision', 'todo'. The backend asynchronously enriches the card with meaning + connections to other cards.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"project_id": intg("Required. The Thinking project id (use list_thinking_projects)."),
				"kind":       strEnum("One of: note | entity | question | idea | reflection | claim | fact | hypothesis | evidence | contradiction | decision | todo. Default 'note'.", "note", "entity", "question", "idea", "reflection", "claim", "fact", "hypothesis", "evidence", "contradiction", "decision", "todo"),
				"content":    str("Required. The thought body (markdown ok)."),
			}, "project_id", "content"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return addThoughtTool(ctx, s, uid, args)
			},
		},
		{
			Name:        "comment_on_thought",
			Description: "Add a user-supplied comment to a Thinking card's thread. Use for new context, progress, or an explanation the user wants to retain. Read the project first to find the card id. Do not invent the user's comment.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"card_id": intg("Required. Thinking card id."),
				"comment": str("Required. The user's comment."),
			}, "card_id", "comment"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return commentThinkingCardTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "update_thought_comment",
			Description: "Edit one ordinary user comment in a Thinking card thread. Read the project first to get the card and event ids. Answer, resolution, and reopen events are immutable.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"card_id":  intg("Required. Thinking card id."),
				"event_id": intg("Required. Comment event id from the card thread."),
				"comment":  str("Required. Replacement comment text supplied by the user."),
			}, "card_id", "event_id", "comment"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return updateThinkingCardCommentTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "delete_thought_comment",
			Description: "Delete one ordinary user comment from a Thinking card thread. Read the project first to get the card and event ids. Answer, resolution, and reopen events are immutable.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"card_id":  intg("Required. Thinking card id."),
				"event_id": intg("Required. Comment event id from the card thread."),
			}, "card_id", "event_id"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return deleteThinkingCardCommentTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "set_thought_state",
			Description: "Complete/reopen a todo, answer/reopen a question, or resolve/reopen a contradiction in a Thinking project. Answering a question and resolving a contradiction require the user's comment. A todo completion comment is optional. Do not infer an answer or resolution from an AI summary alone.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"card_id": intg("Required. Thinking card id."),
				"closed":  boolean("Required. true to complete/answer/resolve; false to reopen."),
				"comment": str("Required when answering a question or resolving a contradiction; optional for todos and reopening."),
			}, "card_id", "closed"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return setThinkingCardStateTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "create_transaction",
			Description: "Record a finance transaction against an existing account and assign a category. Paying into an investment (an RD instalment, a SIP) is type 'transfer' with to_investment_id from list_investments: it leaves the account, adds to the invested amount and is never spending; no category. Money back from one (an RD maturing) is type 'transfer' with from_investment_id: never income except the part above what was invested. Use list_finance_accounts to get account_id. Specify either category_id or category_name; if category_name is specified, the backend will auto-match it to the closest existing category. Slates: omit slate_id and it files under Plain (normal life); pass a slate id from list_slates for an outlier like a trip. A refund (money back on a purchase) is type 'refund' with the purchase's expense category: it lowers that spending and is not income. A bill shared with someone is an expense with split_with + split_share (their part); shared with several people, use splits instead (one entry per person, the rest is the user's part). Lending money is an expense with split_with and split_share equal to amount. Money received from someone who owes the user is income with from_person; add toward_lend_id only when it was clearly for one of their lends (from list_lends), otherwise it counts toward their overall total.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"account_id":         intg("Required. The target account ID."),
				"category_id":        intg("Optional category identifier."),
				"category_name":      str("Optional category name (e.g. 'Food', 'Groceries', 'Rent') to auto-match on backend. For a refund, the expense category it came back to."),
				"type":               strEnum("'expense' | 'income' | 'refund' | 'transfer'. Default 'expense'. Card or app cashback is a 'refund' (unlinked) in the Cashback category, not income. 'transfer' moves money from account_id to another account (to_account_id: paying a credit card bill, moving savings) or into an investment (to_investment_id); it is never spending and takes no category.", "expense", "income", "refund", "transfer"),
				"to_investment_id":   intg("Transfer only: the investment (list_investments) the money goes into."),
				"from_investment_id": intg("Transfer only: money coming back from this investment (list_investments) into account_id, e.g. an RD maturing or a SIP redeemed. amount is everything received; up to what's still invested comes back as a transfer (not income), the rest is filed as Interest income. Once nothing is left invested the investment is closed."),
				"to_account_id":      intg("Transfer only: the account (list_finance_accounts) the money goes to, e.g. the credit card a bill payment went to."),
				"note":               str("Optional longer note (a reference number, who it was with). #tags in it are picked up."),
				"amount":             num("Positive amount. For a split bill, the whole bill."),
				"description":        str("Required. A short title for what it was."),
				"date":               str("ISO date. Defaults to today."),
				"time":               str("Optional HH:MM (24-hour, the user's time) when the user gave one. Defaults to the current time."),
				"slate_id":           intg("Omit → Plain (normal life); N → that slate."),
				"refund_of":          intg("Refund only, optional: the original expense id from list_finance_transactions. Its category and slate are reused when none is given."),
				"split_with":         str("Expense only, optional: the person who owes part of this bill. Reuse the exact name from list_lends."),
				"split_share":        num("With split_with: their part of the bill. Equal to amount when all of it is theirs."),
				"splits":             splitsSchema("Expense only, optional, instead of split_with: everyone who owes part of this bill, with their share. Shares may add up to the whole amount (the user paid for them all)."),
				"from_person":        str("Income only, optional: the person paying the user back (as named in list_lends)."),
				"toward_lend_id":     intg("With from_person, optional: the lend id (list_lends) this payment was for. Omit for their overall total."),
			}, "account_id", "amount", "description"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return createTxnTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "mark_paid_for",
			Description: "Mark existing expenses as paid on someone's behalf (e.g. Dad's electricity bill on the user's card, a friend's purchase on the user's discount card). Each whole transaction becomes money that person owes; it leaves spending. To split one bill between several people, pass that one id with splits instead of borrower. Card charges default their due date to that card cycle's bill due date. Get ids from list_finance_transactions.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"borrower":        str("The person, e.g. 'Dad'. Reuse the exact name from list_lends when they already owe. Required unless splits is given."),
				"transaction_ids": arrayOf(intg(""), "Required. Expense ids from list_finance_transactions."),
				"due_date":        str("Optional ISO due date. Omit for the card-cycle default."),
				"share":           num("Optional, one transaction only: the person's part of a shared bill (e.g. half). The rest stays the user's spending. Omit for the whole bill."),
				"splits":          splitsSchema("Optional, one transaction only, instead of borrower: several people sharing the bill, each with their share. The rest stays the user's spending. Also adds people to a bill that is already split."),
			}, "transaction_ids"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return markPaidForTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "set_split_share",
			Description: "Change how much of a paid-for bill a person owes. The bill's total never changes; the rest is the user's spending. A share equal to the whole bill makes all of it theirs. Get lend_id from list_lends.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"lend_id": intg("Required. A paid-for lend from list_lends."),
				"share":   num("Required. Their new part of the bill."),
			}, "lend_id", "share"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return setSplitShareTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "forgive_lend",
			Description: "Adjust part or all of what a person owes (shown as \"Adjusted\"; the user's word for letting it go). The adjusted amount stops being owed and counts as the user's spending on that day (no money moves). Only when the user clearly says to adjust it, let it go, forgive or write it off. Call it an adjustment in replies, never forgiving.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"borrower":       str("Required. The person, as named in list_lends."),
				"amount":         num("Required. At most what they owe."),
				"category_name":  str("Optional expense category it counts under, e.g. 'Gifts'. Defaults to Others."),
				"date":           str("ISO date. Defaults to today."),
				"time":           str("Optional HH:MM (24-hour, the user's time). Defaults to the current time."),
				"note":           str("Optional note."),
				"toward_lend_id": intg("Optional. The lend id (list_lends) being adjusted. Omit for their overall total."),
			}, "borrower", "amount"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return forgiveLendTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "settle_lends",
			Description: "Mark existing credits (money received) as that person paying back what they owe. Every payment lowers their overall total; with toward_lend_id it also pays off that one lend (any extra still counts overall). Without it no single lend is marked as paid. Get credit ids from list_finance_transactions (type income).",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"borrower":        str("Required. The person, as named in list_lends."),
				"transaction_ids": arrayOf(intg(""), "Required. Income transaction ids."),
				"toward_lend_id":  intg("Optional. The lend id (list_lends) these were for. Omit for their overall total."),
			}, "borrower", "transaction_ids"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return settleLendsTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "set_payment_toward",
			Description: "Change which lend a payment back (or an adjustment) counts toward: one of that person's lends, or their overall total. Get the payment's transaction id from list_finance_transactions (type lend_repayment) and lend ids from list_lends.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"transaction_id": intg("Required. The payment's transaction id."),
				"toward_lend_id": intg("The lend id it was for. 0 or omitted = the person's overall total."),
			}, "transaction_id"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return setPaymentTowardTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "edit_adjustment",
			Description: "Change an adjustment (a writeoff: a lend the user let go): its amount, the expense category it counts under, or its date and time. The amount can't exceed what the person owes without it. Get its transaction id from list_finance_transactions (type writeoff).",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"transaction_id": intg("Required. The adjustment's transaction id."),
				"amount":         num("Optional new amount."),
				"category_name":  str("Optional expense category it counts under."),
				"date":           str("Optional ISO date YYYY-MM-DD."),
				"time":           str("Optional HH:MM (24-hour, the user's time), with date. Defaults to the current time."),
			}, "transaction_id"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return editAdjustmentTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "update_transaction",
			Description: "Update an existing finance transaction by id — change its account, category, slate, amount, type, description, or date. On a split bill (has split_share in list_finance_transactions) amount is the user's own part; change the other person's part with set_split_share. To move it to another account pass account_id (balances recompute automatically). To recategorize, pass category_name (auto-matched against existing categories, same as create) or category_id. To move it between slates pass slate_id (0 = Plain). A lend_repayment (money someone paid back) or writeoff only takes a new description here; change a writeoff's amount, category or date with edit_adjustment. Use list_finance_transactions to find the id first.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"id":                       intg("Required. Transaction id to update."),
				"account_id":               intg("Optional. Move the transaction to this account id."),
				"category_id":              intg("Optional category id."),
				"category_name":            str("Optional category name to auto-match (e.g. 'Groceries', 'Rent')."),
				"type":                     strEnum("Optional 'expense' | 'income' | 'refund'. A credit that was money back on a purchase is 'refund' (pass its expense category too).", "expense", "income", "refund"),
				"amount":                   num("Optional positive amount."),
				"description":              str("Optional new description."),
				"note":                     str("Optional new note; an empty string clears it. #tags in it are picked up."),
				"date":                     str("Optional ISO date YYYY-MM-DD."),
				"slate_id":                 intg("Optional. Move to this slate; 0 = Plain. Omitted = untouched."),
				"transfer_with_account_id": intg("Optional. Turn this expense or income into a transfer with that account (money that only moved between the user's own accounts: a wallet top-up, a UPI Lite load, cash a friend sent back by UPI). An expense becomes money out to that account, an income money in from it; the category goes. Only description may be passed with it. Never delete and re-create for this."),
			}, "id"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return updateTxnTool(ctx, d, uid, args)
			},
		},
		{
			Name:        "set_investment_auto_debit",
			Description: "Enable or disable auto-debit on a recurring investment (SIP/RD) from list_investments: when on, each cycle (monthly/quarterly/yearly) Sajni records a transfer from the linked account into the investment (never spending) and notifies the user. Requires a linked account and a per-cycle amount.",
			Mutating:    true,
			Schema: obj(map[string]*genai.Schema{
				"investment_id":   intg("Required."),
				"enabled":         boolean("Required. true = enable auto-debit."),
				"account_id":      intg("Optionally (re)link this account."),
				"next_debit_date": str("Optional ISO date for the first/next debit. Defaults to a projection of the start date."),
			}, "investment_id", "enabled"),
			Handler: func(ctx context.Context, uid string, args map[string]any) (any, map[string]any, error) {
				return setInvestmentAutoDebitTool(ctx, d, uid, args)
			},
		},
	}
	tools = append(tools, financeSetupTools(d)...)
	tools = append(tools, owedTools(d)...)
	tools = append(tools, planTools(d, queue)...)
	tools = append(tools, searchTool(s), fetchTool(s))
	tools = append(tools, noteTools(d, store)...)
	return append(tools, standaloneReminderTools(d, queue)...)
}

// ----- handler implementations -----

func getCurrentContextTool(ctx context.Context, d *db.DB, uid string) (any, map[string]any, error) {
	now := userTZNow(ctx, d, uid)
	today := now.Format("2006-01-02")
	out := map[string]any{
		"today":     today,
		"weekday":   now.Weekday().String(),
		"timestamp": now.Format(time.RFC3339),
		"timezone":  now.Location().String(),
		// Tomorrow, this week (Mon–Sun), next week and this month.
		"dates": nowDates(now),
	}
	// "open" excludes scratched (abandoned) as well as done.
	var openTasks, dueToday, missed, memos7d int
	d.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE user_id=$1 AND status NOT IN ('done','scratched')`, uid).Scan(&openTasks)
	d.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE user_id=$1 AND status NOT IN ('done','scratched') AND due_date=$2`, uid, today).Scan(&dueToday)
	d.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE user_id=$1 AND status NOT IN ('done','scratched') AND due_date < $2`, uid, today).Scan(&missed)
	habitsTotal, habitsDone := currentHabitPeriodProgress(ctx, d, uid, now)
	d.QueryRowContext(ctx, `SELECT COUNT(*) FROM memos WHERE user_id=$1 AND created_at > NOW() - INTERVAL '7 days'`, uid).Scan(&memos7d)
	out["open_tasks"] = openTasks
	out["tasks_due_today"] = dueToday
	out["tasks_missed"] = missed
	out["habits"] = map[string]any{"total": habitsTotal, "done_current_period": habitsDone}
	out["recent_memos_7d"] = memos7d
	return out, nil, nil
}

func listTasksTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	clauses := []string{"user_id=$1"}
	vals := []any{uid}

	// "active" excludes scratched (abandoned) and done. Dates are the user's
	// local day, not the server's UTC CURRENT_DATE.
	const active = "status NOT IN ('done','scratched')"
	nowLocal := userTZNow(ctx, d, uid)
	today := nowLocal.Format("2006-01-02")
	switch argStr(args, "smart") {
	case "my_day":
		clauses = append(clauses, fmt.Sprintf("due_date = $%d", len(vals)+1), active)
		vals = append(vals, today)
	case "important":
		clauses = append(clauses, "important = TRUE", active)
	case "planned":
		clauses = append(clauses, "due_date IS NOT NULL", active)
	case "week":
		// Week-scoped tasks for the current Monday-anchored week.
		now := userTZNow(ctx, d, uid)
		mon := now.AddDate(0, 0, -((int(now.Weekday()) + 6) % 7)).Format("2006-01-02")
		clauses = append(clauses, fmt.Sprintf("week_of = $%d", len(vals)+1), active)
		vals = append(vals, mon)
	case "month":
		// Month goals for the current 1st-anchored month.
		now := userTZNow(ctx, d, uid)
		first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location()).Format("2006-01-02")
		clauses = append(clauses, fmt.Sprintf("month_of = $%d", len(vals)+1), active)
		vals = append(vals, first)
	case "blocked":
		clauses = append(clauses, "status='blocked'")
	case "missed":
		// Child sessions of a month goal roll up to the goal — never list them
		// here individually (mirrors the REST Missed list).
		clauses = append(clauses, fmt.Sprintf("due_date < $%d", len(vals)+1), active,
			"NOT EXISTS (SELECT 1 FROM tasks mgp WHERE mgp.id = tasks.parent_task_id AND mgp.month_of IS NOT NULL)")
		vals = append(vals, today)
	case "inbox":
		clauses = append(clauses, "list_id IS NULL")
	case "all":
		// no extra filter
	}

	if lid := argInt(args, "list_id", 0); lid != 0 {
		clauses = append(clauses, fmt.Sprintf("list_id=$%d", len(vals)+1))
		vals = append(vals, lid)
	}

	// parent_id: 0 = top-level only (default unless smart/list filter set);
	// non-zero = children of that parent.
	if pid := argInt(args, "parent_id", 0); pid != 0 {
		clauses = append(clauses, fmt.Sprintf("parent_task_id=$%d", len(vals)+1))
		vals = append(vals, pid)
	} else if argStr(args, "smart") == "" && argInt(args, "list_id", 0) == 0 {
		clauses = append(clauses, "parent_task_id IS NULL")
	}

	if s := argStr(args, "status"); s == "open" {
		clauses = append(clauses, active)
	} else if s != "" {
		clauses = append(clauses, fmt.Sprintf("status=$%d", len(vals)+1))
		vals = append(vals, s)
	}
	if p := argStr(args, "priority"); p != "" {
		clauses = append(clauses, fmt.Sprintf("priority=$%d", len(vals)+1))
		vals = append(vals, p)
	}
	if argBool(args, "important", false) {
		clauses = append(clauses, "important=TRUE")
	}
	// A task's deadline: its day, else the end of its week or month.
	const deadline = `COALESCE(tasks.due_date, tasks.week_of + 6, (tasks.month_of + INTERVAL '1 month' - INTERVAL '1 day')::date)`
	if df := argStr(args, "due_from"); df != "" {
		clauses = append(clauses, fmt.Sprintf("%s >= $%d", deadline, len(vals)+1))
		vals = append(vals, df)
	}
	if dt := argStr(args, "due_to"); dt != "" {
		clauses = append(clauses, fmt.Sprintf("%s <= $%d", deadline, len(vals)+1))
		vals = append(vals, dt)
	}
	limit := min(max(argInt(args, "limit", 50), 1), 200)
	offset := argOffset(args)
	q := `SELECT id,title,COALESCE(description,''),status,priority,
	             COALESCE(due_date::text,''),COALESCE(scheduled_at::text,''),
	             COALESCE(duration_minutes,30),
	             list_id,parent_task_id,blocked_by_task_id,important,
	             (SELECT COUNT(*) FROM tasks c WHERE c.parent_task_id = tasks.id),
	             COALESCE((SELECT p.title FROM tasks p WHERE p.id = tasks.parent_task_id), ''),
	             recurrence, COALESCE(week_of::text,''), COALESCE(month_of::text,''), plan_id,
	             COALESCE(` + deadline + `::text, ''),
	             COALESCE((SELECT l.name FROM task_lists l WHERE l.id = tasks.list_id), ''),
	             (SELECT COUNT(*) FROM task_due_history h WHERE h.task_id = tasks.id AND h.outcome = 'missed'),
	             created_at
	      FROM tasks WHERE ` + strings.Join(clauses, " AND ") +
		fmt.Sprintf(` ORDER BY (status='done') ASC, important DESC NULLS LAST,
		              CASE priority WHEN 'max' THEN 0 WHEN 'high' THEN 1 WHEN 'medium' THEN 2 WHEN 'low' THEN 3 ELSE 4 END,
		              %s NULLS LAST, created_at DESC, id DESC LIMIT %d OFFSET %d`, deadline, limit+1, offset)
	rows, err := d.QueryContext(ctx, q, vals...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id int64
		var title, desc, status, priority, due, sched string
		var dur int
		var listID, parentID, blockedByID sql.NullInt64
		var important bool
		var subCount int
		var parentTitle, weekOf, monthOf string
		var recurrenceRaw []byte
		var planID sql.NullInt64
		var dueBy, listName string
		var missedCount int
		var created time.Time
		rows.Scan(&id, &title, &desc, &status, &priority, &due, &sched, &dur,
			&listID, &parentID, &blockedByID, &important, &subCount, &parentTitle,
			&recurrenceRaw, &weekOf, &monthOf, &planID, &dueBy, &listName, &missedCount, &created)
		row := map[string]any{
			"id": id, "title": title,
			"status": status, "priority": priority,
			"due_date": due, "duration_minutes": dur,
			"important": important, "subtask_count": subCount,
		}
		// Empty fields are left out: every byte is input tokens.
		if desc != "" {
			row["description"] = desc
		}
		if sched != "" {
			row["scheduled_at"] = sched
		}
		if dueBy != "" && dueBy != due {
			row["due_by"] = dueBy
		}
		if listName != "" {
			row["list_name"] = listName
		}
		if missedCount > 0 {
			row["missed_count"] = missedCount
		}
		if status != "done" && status != "scratched" {
			row["open_days"] = daysBetween(created.In(nowLocal.Location()), nowLocal)
		}
		if listID.Valid {
			row["list_id"] = listID.Int64
		}
		if parentID.Valid {
			row["parent_task_id"] = parentID.Int64
			row["parent_task_title"] = parentTitle
		}
		if blockedByID.Valid {
			row["blocked_by_task_id"] = blockedByID.Int64
		}
		if rule := taskrepeat.Decode(recurrenceRaw); rule.Recurring() {
			row["recurrence"] = rule
		}
		if weekOf != "" {
			row["week_of"] = weekOf
		}
		if monthOf != "" {
			row["month_of"] = monthOf
		}
		if planID.Valid {
			row["plan_id"] = planID.Int64
		}
		out = append(out, row)
	}
	return page(out, limit, offset), nil, nil
}

// daysBetween counts calendar days from a to b in their own zone.
func daysBetween(a, b time.Time) int {
	da := time.Date(a.Year(), a.Month(), a.Day(), 0, 0, 0, 0, time.UTC)
	db := time.Date(b.Year(), b.Month(), b.Day(), 0, 0, 0, 0, time.UTC)
	return int(db.Sub(da).Hours() / 24)
}

func listTaskListsTool(ctx context.Context, d *db.DB, uid string) (any, map[string]any, error) {
	rows, err := d.QueryContext(ctx, `
		SELECT l.id, l.name, l.color, l.icon,
		       COALESCE(c.cnt, 0)
		FROM task_lists l
		LEFT JOIN (
			SELECT list_id, COUNT(*) AS cnt FROM tasks
			WHERE user_id=$1 AND parent_task_id IS NULL AND status NOT IN ('done','scratched')
			GROUP BY list_id
		) c ON c.list_id = l.id
		WHERE l.user_id=$1
		ORDER BY l.sort_order ASC, l.id ASC`, uid)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id int64
		var name, color, icon string
		var cnt int
		rows.Scan(&id, &name, &color, &icon, &cnt)
		out = append(out, map[string]any{
			"id": id, "name": name, "color": color, "icon": icon, "open_count": cnt,
		})
	}
	return map[string]any{"items": out, "count": len(out)}, nil, nil
}

func createTaskListTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	name := argStr(args, "name")
	if name == "" {
		return nil, nil, fmt.Errorf("missing name")
	}
	color := argStr(args, "color")
	if color == "" {
		color = "#2D5A4F"
	}
	icon := argStr(args, "icon")
	if icon == "" {
		icon = "list"
	}
	var id int64
	err := d.QueryRowContext(ctx, `
		INSERT INTO task_lists (user_id, name, color, icon, sort_order)
		VALUES ($1, $2, $3, $4, COALESCE((SELECT MAX(sort_order)+1 FROM task_lists WHERE user_id=$1), 0))
		RETURNING id`, uid, name, color, icon).Scan(&id)
	if err != nil {
		return nil, nil, err
	}
	return map[string]any{"id": id, "name": name},
		map[string]any{"kind": "task_list_created", "id": id, "title": name, "route": "/tasks"}, nil
}

func listHabitsTool(ctx context.Context, d *db.DB, uid string) (any, map[string]any, error) {
	now := userTZNow(ctx, d, uid)
	today := now.Format("2006-01-02")
	rows, err := d.QueryContext(ctx, `
		SELECT h.id, h.name, h.frequency,
		  (SELECT COUNT(*) FROM habit_logs l WHERE l.habit_id=h.id AND l.user_id=$1) AS total_logs,
		  EXISTS(SELECT 1 FROM habit_logs l WHERE l.habit_id=h.id AND l.user_id=$1 AND l.logged_date=$2) AS done_today
		FROM habits h WHERE h.user_id=$1 ORDER BY h.id`, uid, today)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, total int64
		var name, freq string
		var done bool
		rows.Scan(&id, &name, &freq, &total, &done)
		period := habitperiod.ForDate(now, freq)
		var doneCurrent bool
		d.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM habit_logs
			WHERE user_id=$1 AND habit_id=$2 AND logged_date BETWEEN $3 AND $4
		)`, uid, id, period.Start, period.End).Scan(&doneCurrent)
		out = append(out, map[string]any{
			"id": id, "name": name, "frequency": freq,
			"total_logs": total, "done_today": done,
			"done_current_period": doneCurrent,
			"period_start":        period.Start.Format("2006-01-02"),
			"period_end":          period.End.Format("2006-01-02"),
		})
	}
	return map[string]any{"items": out, "count": len(out), "today": today}, nil, nil
}

func listJournalTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	clauses := []string{"user_id=$1"}
	vals := []any{uid}
	if df := argStr(args, "date_from"); df != "" {
		clauses = append(clauses, fmt.Sprintf("date >= $%d", len(vals)+1))
		vals = append(vals, df)
	}
	if dt := argStr(args, "date_to"); dt != "" {
		clauses = append(clauses, fmt.Sprintf("date <= $%d", len(vals)+1))
		vals = append(vals, dt)
	}
	limit := min(max(argInt(args, "limit", 20), 1), 100)
	offset := argOffset(args)
	q := `SELECT id, date::text FROM journal_entries WHERE ` +
		strings.Join(clauses, " AND ") +
		fmt.Sprintf(` ORDER BY date DESC LIMIT %d OFFSET %d`, limit+1, offset)
	rows, err := d.QueryContext(ctx, q, vals...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id int64
		var date string
		rows.Scan(&id, &date)
		out = append(out, map[string]any{"id": id, "date": date})
	}
	return page(out, limit, offset), nil, nil
}

func getJournalTool(ctx context.Context, d *db.DB, store storage.Storage, uid string, date string) (any, map[string]any, error) {
	if date == "" {
		return nil, nil, fmt.Errorf("missing date")
	}
	var id int64
	var blobKey string
	err := d.QueryRowContext(ctx, `SELECT id, blob_key FROM journal_entries WHERE user_id=$1 AND date=$2`, uid, date).
		Scan(&id, &blobKey)
	if err == sql.ErrNoRows {
		return nil, nil, fmt.Errorf("no entry for %s", date)
	}
	if err != nil {
		return nil, nil, err
	}
	content := ""
	if blobKey != "" {
		data, _, e := store.Get(ctx, blobKey)
		if e == nil {
			content = string(data)
		}
	}
	return map[string]any{"id": id, "date": date, "content": content}, nil, nil
}

func listMemosTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	limit := min(max(argInt(args, "limit", 20), 1), 100)
	offset := argOffset(args)
	q := argStr(args, "query")
	rows, err := d.QueryContext(ctx, `
		SELECT id, content, pinned, created_at
		FROM memos
		WHERE user_id=$1 AND ($2 = '' OR content ILIKE '%' || $2 || '%')
		ORDER BY pinned DESC, created_at DESC, id DESC LIMIT $3 OFFSET $4`, uid, q, limit+1, offset)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id int64
		var content, created string
		var pinned bool
		rows.Scan(&id, &content, &pinned, &created)
		out = append(out, map[string]any{"id": id, "content": content, "pinned": pinned, "created_at": created})
	}
	return page(out, limit, offset), nil, nil
}

// mediaTasteTool digests the library into a small taste profile so the
// model can recommend in the user's voice instead of pulling from
// generic popularity. Cheap enough to call on every recommendation
// turn (a handful of small queries).
func mediaTasteTool(ctx context.Context, d *db.DB, uid string) (any, map[string]any, error) {
	out := map[string]any{}

	// Top-rated finished titles (weighted "what they loved").
	rows, err := d.QueryContext(ctx, `
		SELECT title, type, COALESCE(genre,''), COALESCE(rating,0), COALESCE(year,0)
		  FROM media
		 WHERE user_id=$1 AND rating IS NOT NULL AND rating >= 4
		 ORDER BY rating DESC, updated_at DESC LIMIT 12`, uid)
	favs := []map[string]any{}
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var title, mtype, genre string
			var rating, year int
			rows.Scan(&title, &mtype, &genre, &rating, &year)
			favs = append(favs, map[string]any{"title": title, "type": mtype, "genre": genre, "rating": rating, "year": year})
		}
	}
	out["favourites"] = favs

	// Genre affinity: sum of ratings per genre token (cheap weighting).
	genreScore := map[string]int{}
	genreCount := map[string]int{}
	grows, err := d.QueryContext(ctx, `
		SELECT COALESCE(genre,''), COALESCE(rating,0), status
		  FROM media WHERE user_id=$1`, uid)
	if err == nil {
		defer grows.Close()
		for grows.Next() {
			var genre, status string
			var rating int
			grows.Scan(&genre, &rating, &status)
			if genre == "" {
				continue
			}
			for _, g := range strings.Split(genre, ",") {
				g = strings.TrimSpace(g)
				if g == "" {
					continue
				}
				w := rating
				if w == 0 {
					if status == "complete" {
						w = 3 // completion implies some signal
					} else {
						continue
					}
				}
				genreScore[g] += w
				genreCount[g]++
			}
		}
	}
	type gentry struct {
		Name  string `json:"genre"`
		Score int    `json:"weight"`
		Count int    `json:"count"`
	}
	gtop := []gentry{}
	for g, s := range genreScore {
		gtop = append(gtop, gentry{g, s, genreCount[g]})
	}
	// Insertion sort by score desc (small list).
	for i := 1; i < len(gtop); i++ {
		for j := i; j > 0 && gtop[j].Score > gtop[j-1].Score; j-- {
			gtop[j], gtop[j-1] = gtop[j-1], gtop[j]
		}
	}
	if len(gtop) > 8 {
		gtop = gtop[:8]
	}
	out["top_genres"] = gtop

	// Completion vs. drop ratio per type — a coarse "how do they
	// engage" signal.
	stats := map[string]any{}
	srows, err := d.QueryContext(ctx, `
		SELECT type,
		       COUNT(*) FILTER (WHERE status='complete') AS completed,
		       COUNT(*) FILTER (WHERE status='dropped' OR status='scratched') AS dropped,
		       COUNT(*) FILTER (WHERE status='in_progress') AS in_progress,
		       COUNT(*) AS total
		  FROM media WHERE user_id=$1 GROUP BY type`, uid)
	if err == nil {
		defer srows.Close()
		for srows.Next() {
			var mtype string
			var done, dropped, inProg, total int
			srows.Scan(&mtype, &done, &dropped, &inProg, &total)
			stats[mtype] = map[string]any{
				"completed": done, "dropped": dropped, "in_progress": inProg, "total": total,
			}
		}
	}
	out["engagement"] = stats

	// Last 5 completed — fresh "context for what they just enjoyed".
	rrows, err := d.QueryContext(ctx, `
		SELECT m.title, m.type, COALESCE(m.genre,''), COALESCE(m.rating,0), e.created_at::text
		  FROM media m
		  JOIN media_events e ON e.media_id=m.id AND e.user_id=m.user_id AND e.kind='completed'
		 WHERE m.user_id=$1
		 ORDER BY e.created_at DESC LIMIT 5`, uid)
	recent := []map[string]any{}
	if err == nil {
		defer rrows.Close()
		for rrows.Next() {
			var title, mtype, genre, when string
			var rating int
			rrows.Scan(&title, &mtype, &genre, &rating, &when)
			recent = append(recent, map[string]any{
				"title": title, "type": mtype, "genre": genre, "rating": rating, "completed_at": when,
			})
		}
	}
	out["recently_completed"] = recent

	// Library size — also tells the model how much signal we have.
	var libSize int
	d.QueryRowContext(ctx, `SELECT COUNT(*) FROM media WHERE user_id=$1`, uid).Scan(&libSize)
	out["library_size"] = libSize

	return out, nil, nil
}

func listMediaTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	clauses := []string{"user_id=$1"}
	vals := []any{uid}
	if s := argStr(args, "status"); s != "" {
		status, ok := mediastatus.NormalizeStatus(s)
		if !ok {
			return nil, nil, fmt.Errorf("invalid media status: %s", s)
		}
		clauses = append(clauses, fmt.Sprintf("status=$%d", len(vals)+1))
		vals = append(vals, string(status))
	}
	if t := argStr(args, "type"); t != "" {
		clauses = append(clauses, fmt.Sprintf("type=$%d", len(vals)+1))
		vals = append(vals, t)
	}
	limit := min(max(argInt(args, "limit", 30), 1), 100)
	offset := argOffset(args)
	q := `SELECT id, title, type, status, COALESCE(rating,0), COALESCE(genre,''), COALESCE(year,0)
	      FROM media WHERE ` + strings.Join(clauses, " AND ") +
		fmt.Sprintf(` ORDER BY updated_at DESC, id DESC LIMIT %d OFFSET %d`, limit+1, offset)
	rows, err := d.QueryContext(ctx, q, vals...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id int64
		var title, mtype, status, genre string
		var rating, year int
		rows.Scan(&id, &title, &mtype, &status, &rating, &genre, &year)
		out = append(out, map[string]any{"id": id, "title": title, "type": mtype, "status": status, "rating": rating, "genre": genre, "year": year})
	}
	return page(out, limit, offset), nil, nil
}

func listAccountsTool(ctx context.Context, d *db.DB, uid string) (any, map[string]any, error) {
	rows, err := d.QueryContext(ctx, `
		SELECT a.id, a.name, a.type, a.institution, a.currency,
		       a.opening_balance + COALESCE((SELECT SUM(`+db.BalanceDelta("t")+`)
		                                     FROM fin_transactions t WHERE t.account_id=a.id AND t.user_id=a.user_id),0) AS balance
		FROM fin_accounts a WHERE a.user_id=$1 AND a.archived=FALSE ORDER BY a.id`, uid)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id int64
		var name, atype, inst, currency string
		var balance float64
		rows.Scan(&id, &name, &atype, &inst, &currency, &balance)
		out = append(out, map[string]any{"id": id, "name": name, "type": atype, "institution": inst, "currency": currency, "balance": balance})
	}
	return map[string]any{"items": out, "count": len(out)}, nil, nil
}

func listTxnsTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	// $2 is the user's timezone, for the calendar day of each row.
	clauses := []string{"t.user_id=$1"}
	vals := []any{uid, userTZLoc(ctx, d, uid).String()}
	if a := argInt(args, "account_id", 0); a > 0 {
		clauses = append(clauses, fmt.Sprintf("t.account_id=$%d", len(vals)+1))
		vals = append(vals, a)
	}
	if names := strings.TrimSpace(argStr(args, "category_name")); names != "" {
		var ids []int64
		none := false
		for _, n := range strings.Split(names, ",") {
			switch n = strings.TrimSpace(n); strings.ToLower(n) {
			case "":
			case "unknown", "uncategorised", "uncategorized", "none":
				none = true
			default:
				if c := resolveCategoryID(ctx, d, uid, n); c > 0 {
					ids = append(ids, c)
				}
			}
		}
		if len(ids) == 0 && !none {
			return nil, nil, fmt.Errorf("no category named %q", names)
		}
		clause := fmt.Sprintf("t.category_id = ANY($%d)", len(vals)+1)
		if none {
			clause = "(" + clause + " OR t.category_id IN (SELECT id FROM fin_categories WHERE user_id = $1 AND fallback) OR (t.category_id IS NULL AND t.type IN ('expense','income','refund','writeoff')))"
		}
		clauses = append(clauses, clause)
		vals = append(vals, ids)
	}
	if df := argStr(args, "date_from"); df != "" {
		clauses = append(clauses, fmt.Sprintf("(t.txn_at AT TIME ZONE $2)::date >= $%d", len(vals)+1))
		vals = append(vals, df)
	}
	if dt := argStr(args, "date_to"); dt != "" {
		clauses = append(clauses, fmt.Sprintf("(t.txn_at AT TIME ZONE $2)::date <= $%d", len(vals)+1))
		vals = append(vals, dt)
	}
	// slate_id=N filters to that slate. Plain is a real row, so no sentinel.
	if p := argInt(args, "slate_id", 0); p > 0 {
		clauses = append(clauses, fmt.Sprintf("t.slate_id=$%d", len(vals)+1))
		vals = append(vals, p)
	}
	if types := argStrSlice(args, "types"); len(types) > 0 {
		clauses = append(clauses, fmt.Sprintf("t.type = ANY($%d::text[])", len(vals)+1))
		vals = append(vals, types)
	}
	if words := searchPatterns(argStr(args, "query")); len(words) > 0 {
		clauses = append(clauses, strings.ReplaceAll(matchAll("t.description", "t.note", "t.amount::text"), "$2", fmt.Sprintf("$%d", len(vals)+1)))
		vals = append(vals, words)
	}
	where := strings.Join(clauses, " AND ")
	limit := min(max(argInt(args, "limit", 50), 1), 200)
	offset := argOffset(args)
	q := `SELECT t.id, t.account_id, a.name, t.type, t.amount, t.description, (t.txn_at AT TIME ZONE $2)::date::text, t.category_id, COALESCE(c.name, ''), t.slate_id, s.name,
	      t.split_of, t.refund_of,
	      (SELECT json_agg(json_build_object('person', l.borrower, 'share', sp.amount, 'lend_id', l.id) ORDER BY sp.id)
	         FROM fin_transactions sp JOIN fin_lends l ON l.source_transaction_id = sp.id WHERE sp.split_of = t.id),
	      t.investment_id, COALESCE((SELECT i.name FROM fin_investments i WHERE i.id = t.investment_id), '')
	      FROM fin_transactions t
	      JOIN fin_accounts a ON a.id = t.account_id
	      LEFT JOIN fin_categories c ON c.id = t.category_id
	      JOIN fin_slates s ON s.id = t.slate_id
	      WHERE ` + where +
		fmt.Sprintf(` ORDER BY t.txn_at DESC, t.id DESC LIMIT %d OFFSET %d`, limit+1, offset)
	rows, err := d.QueryContext(ctx, q, vals...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, acct int64
		var acctName, ttype, desc, date string
		var amount float64
		var catID sql.NullInt64
		var slateID int64
		var catName, slateName string
		var splitOf, refundOf sql.NullInt64
		var splitWith []byte
		var investmentID sql.NullInt64
		var investmentName string
		rows.Scan(&id, &acct, &acctName, &ttype, &amount, &desc, &date, &catID, &catName, &slateID, &slateName, &splitOf, &refundOf, &splitWith, &investmentID, &investmentName)
		row := map[string]any{
			"id": id, "account_id": acct, "account": acctName, "type": ttype, "amount": amount,
			"description": desc, "date": date, "category_name": catName,
		}
		// A split bill: amount is the user's part, split_with each other
		// person's share (split_share their total); each split_of row is one
		// share as a lend.
		if len(splitWith) > 0 {
			var with []struct {
				Person string  `json:"person"`
				Share  float64 `json:"share"`
				LendID int64   `json:"lend_id"`
			}
			if json.Unmarshal(splitWith, &with) == nil && len(with) > 0 {
				var total float64
				for _, w := range with {
					total += w.Share
				}
				row["split_with"], row["split_share"] = with, math.Round(total*100)/100
			}
		}
		if splitOf.Valid {
			row["split_of"] = splitOf.Int64
		}
		// Money into an investment, back out of it, or the gain it paid.
		if investmentID.Valid {
			switch row["type"] {
			case "transfer_in":
				row["from_investment_id"], row["from_investment"] = investmentID.Int64, investmentName
			case "income":
				row["earned_on_investment"] = investmentName
			default:
				row["to_investment_id"], row["to_investment"] = investmentID.Int64, investmentName
			}
		}
		if refundOf.Valid {
			row["refund_of"] = refundOf.Int64
		}
		if catID.Valid {
			row["category_id"] = catID.Int64
		}
		if slateID > 0 {
			row["slate_id"] = slateID
			row["slate_name"] = slateName
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	res := page(out, limit, offset)
	// Totals over every matching row, not just this page, so a sum never
	// needs every page.
	// ($2, the timezone, is named so its type is known when no date filter uses it.)
	trows, err := d.QueryContext(ctx, `SELECT t.type, SUM(t.amount), COUNT(*) FROM fin_transactions t
		WHERE `+where+` AND $2::text <> '' GROUP BY t.type ORDER BY t.type`, vals...)
	if err != nil {
		log.Warn().Err(err).Msg("list_finance_transactions totals")
	} else {
		totals := map[string]any{}
		for trows.Next() {
			var ttype string
			var sum float64
			var n int64
			if trows.Scan(&ttype, &sum, &n) == nil {
				totals[ttype] = map[string]any{"sum": math.Round(sum*100) / 100, "count": n}
			}
		}
		trows.Close()
		res["totals_by_type"] = totals
	}
	return res, nil, nil
}

func tmdbReleaseState(releaseDate string) string {
	releaseDate = strings.TrimSpace(releaseDate)
	if len(releaseDate) < len("2006-01-02") {
		return "unknown"
	}
	releaseDate = releaseDate[:len("2006-01-02")]
	if _, err := time.Parse("2006-01-02", releaseDate); err != nil {
		return "unknown"
	}
	if releaseDate <= time.Now().Format("2006-01-02") {
		return "released"
	}
	return "upcoming"
}

func tmdbSearchTool(ctx context.Context, query, mediaType, apiKey string) (any, map[string]any, error) {
	if apiKey == "" {
		return nil, nil, fmt.Errorf("TMDB_API_KEY not configured")
	}
	if query == "" {
		return nil, nil, fmt.Errorf("missing q")
	}
	endpoint := "movie"
	if mediaType == "show" || mediaType == "tv" {
		endpoint = "tv"
	}
	u := fmt.Sprintf("https://api.themoviedb.org/3/search/%s?api_key=%s&query=%s&page=1",
		endpoint, apiKey, url.QueryEscape(query))
	req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var raw struct {
		Results []map[string]any `json:"results"`
	}
	json.Unmarshal(body, &raw)
	out := []map[string]any{}
	for i, item := range raw.Results {
		if i >= 8 {
			break
		}
		title, _ := item["title"].(string)
		if title == "" {
			title, _ = item["name"].(string)
		}
		release, _ := item["release_date"].(string)
		if release == "" {
			release, _ = item["first_air_date"].(string)
		}
		year := ""
		if len(release) >= 4 {
			year = release[:4]
		}
		poster, _ := item["poster_path"].(string)
		if poster != "" {
			poster = "https://image.tmdb.org/t/p/w300" + poster
		}
		overview, _ := item["overview"].(string)
		idRaw := item["id"]
		out = append(out, map[string]any{
			"external_id":   fmt.Sprintf("tmdb:%s:%v", endpoint, idRaw),
			"title":         title,
			"year":          year,
			"release_date":  release,
			"release_state": tmdbReleaseState(release),
			"poster_url":    poster,
			"overview":      overview,
		})
	}
	return map[string]any{"items": out, "count": len(out)}, nil, nil
}

func findFreeSlotsTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	date := argStr(args, "date")
	if date == "" {
		return nil, nil, fmt.Errorf("missing date")
	}
	dur := argInt(args, "duration_min", 60)
	earliest := argStr(args, "earliest")
	if earliest == "" {
		earliest = "09:00"
	}
	latest := argStr(args, "latest")
	if latest == "" {
		latest = "21:00"
	}
	dayStart, err := time.Parse("2006-01-02 15:04", date+" "+earliest)
	if err != nil {
		return nil, nil, fmt.Errorf("bad earliest: %w", err)
	}
	dayEnd, err := time.Parse("2006-01-02 15:04", date+" "+latest)
	if err != nil {
		return nil, nil, fmt.Errorf("bad latest: %w", err)
	}
	rows, err := d.QueryContext(ctx, `
		SELECT scheduled_at, COALESCE(duration_minutes,30), title FROM tasks
		WHERE user_id=$1 AND scheduled_at IS NOT NULL
		  AND scheduled_at::date = $2::date
		ORDER BY scheduled_at`, uid, date)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	type block struct {
		start, end time.Time
		title      string
	}
	var busy []block
	for rows.Next() {
		var st time.Time
		var dm int
		var title string
		if err := rows.Scan(&st, &dm, &title); err == nil {
			busy = append(busy, block{start: st, end: st.Add(time.Duration(dm) * time.Minute), title: title})
		}
	}
	free := []map[string]any{}
	cur := dayStart
	for _, b := range busy {
		if b.start.After(cur) && int64(b.start.Sub(cur).Minutes()) >= dur {
			free = append(free, map[string]any{
				"start":        cur.Format("15:04"),
				"end":          b.start.Format("15:04"),
				"duration_min": int64(b.start.Sub(cur).Minutes()),
			})
		}
		if b.end.After(cur) {
			cur = b.end
		}
	}
	if dayEnd.After(cur) && int64(dayEnd.Sub(cur).Minutes()) >= dur {
		free = append(free, map[string]any{
			"start":        cur.Format("15:04"),
			"end":          dayEnd.Format("15:04"),
			"duration_min": int64(dayEnd.Sub(cur).Minutes()),
		})
	}
	return map[string]any{"date": date, "free_slots": free, "busy_count": len(busy)}, nil, nil
}

// ----- write handlers -----

func unblockAITaskDependents(ctx context.Context, d *db.DB, uid string, blockerID int64) {
	rows, err := d.QueryContext(ctx, `
		UPDATE tasks SET status='todo', blocked_by_task_id=NULL, updated_at=NOW()
		 WHERE user_id=$1 AND blocked_by_task_id=$2 AND status='blocked'
		 RETURNING id`, uid, blockerID)
	if err != nil {
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		d.ExecContext(ctx, `INSERT INTO task_events (user_id,task_id,kind,from_val,to_val) VALUES ($1,$2,'status','blocked','todo')`, uid, id)
	}
}

func unblockAITaskTreeDependents(ctx context.Context, d *db.DB, uid string, rootID int64) {
	rows, err := d.QueryContext(ctx, `
		WITH RECURSIVE tree AS (
			SELECT id FROM tasks WHERE id=$1 AND user_id=$2
			UNION
			SELECT t.id FROM tasks t JOIN tree ON t.parent_task_id=tree.id WHERE t.user_id=$2
		)
		UPDATE tasks SET status='todo',blocked_by_task_id=NULL,updated_at=NOW()
		 WHERE user_id=$2 AND status='blocked' AND blocked_by_task_id IN (SELECT id FROM tree)
		 RETURNING id`, rootID, uid)
	if err != nil {
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		d.ExecContext(ctx, `INSERT INTO task_events (user_id,task_id,kind,from_val,to_val) VALUES ($1,$2,'status','blocked','todo')`, uid, id)
	}
}

func blockTaskTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	id := argInt(args, "id", 0)
	blockerID := argInt(args, "blocker_id", 0)
	if id == 0 || blockerID == 0 || id == blockerID {
		return nil, nil, fmt.Errorf("invalid task or blocker id")
	}
	var active bool
	if err := d.QueryRowContext(ctx, `SELECT status NOT IN ('done','scratched') FROM tasks WHERE id=$1 AND user_id=$2`, blockerID, uid).Scan(&active); err != nil || !active {
		return nil, nil, fmt.Errorf("blocker must be an active task")
	}
	var current string
	if err := d.QueryRowContext(ctx, `SELECT status FROM tasks WHERE id=$1 AND user_id=$2`, id, uid).Scan(&current); err != nil {
		return nil, nil, fmt.Errorf("task not found")
	}
	var cycle bool
	if err := d.QueryRowContext(ctx, `
		WITH RECURSIVE chain AS (
			SELECT id,blocked_by_task_id FROM tasks WHERE id=$1 AND user_id=$2
			UNION ALL
			SELECT t.id,t.blocked_by_task_id FROM tasks t JOIN chain c ON t.id=c.blocked_by_task_id WHERE t.user_id=$2
		) SELECT EXISTS(SELECT 1 FROM chain WHERE id=$3)`, blockerID, uid, id).Scan(&cycle); err != nil || cycle {
		return nil, nil, fmt.Errorf("blocking relationship would create a cycle")
	}
	if _, err := d.ExecContext(ctx, `UPDATE tasks SET status='blocked',blocked_by_task_id=$1,updated_at=NOW() WHERE id=$2 AND user_id=$3`, blockerID, id, uid); err != nil {
		return nil, nil, err
	}
	if current != "blocked" {
		d.ExecContext(ctx, `INSERT INTO task_events (user_id,task_id,kind,from_val,to_val) VALUES ($1,$2,'status',$3,'blocked')`, uid, id, current)
	}
	return map[string]any{"id": id, "status": "blocked", "blocked_by_task_id": blockerID},
		map[string]any{"kind": "task_updated", "id": id, "route": "/tasks"}, nil
}

// sanitizeAITaskEmails mirrors the REST sanitizeNotifyEmails guard (trim,
// RFC-validate, lowercase, de-dup, cap at 3) for the AI create path, which
// lives in a different package and can't reach the api helper.
func sanitizeAITaskEmails(in []string) []string {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, e := range in {
		addr, err := mail.ParseAddress(strings.TrimSpace(e))
		if err != nil {
			continue
		}
		a := strings.ToLower(addr.Address)
		if seen[a] {
			continue
		}
		seen[a] = true
		out = append(out, a)
		if len(out) >= 3 {
			break
		}
	}
	return out
}

func validAITaskColor(value string) bool {
	switch strings.ToUpper(strings.TrimSpace(value)) {
	case "#2D5A4F", "#7C9A92", "#C49A6C", "#A14B4F", "#4F6FA1", "#8B6FA1", "#7A7A7A":
		return true
	default:
		return false
	}
}

func createTaskTool(ctx context.Context, d *db.DB, queue reminderqueue.Queue, uid string, args map[string]any) (any, map[string]any, error) {
	title := argStr(args, "title")
	if title == "" {
		return nil, nil, fmt.Errorf("missing title")
	}
	desc := argStr(args, "description")
	priority := argStr(args, "priority")
	switch priority {
	case "low", "medium", "high", "max":
	default:
		priority = "medium"
	}
	var colorArg any
	if color := strings.ToUpper(strings.TrimSpace(argStr(args, "color"))); color != "" {
		if !validAITaskColor(color) {
			return nil, nil, fmt.Errorf("unsupported task color")
		}
		colorArg = color
	}
	dueDate := argStr(args, "due_date")
	weekOf := argStr(args, "week_of")
	monthOf := argStr(args, "month_of")
	scheduled := argStr(args, "scheduled_at")
	dur := argInt(args, "duration_minutes", 30)
	important := argBool(args, "important", false)
	// A time means a reminder unless the caller says otherwise (the clients do the same).
	remind := argBool(args, "remind", strings.TrimSpace(scheduled) != "")

	var (
		id        int64
		dueArg    any = nil
		weekArg   any = nil
		monthArg  any = nil
		schArg    any = nil
		listArg   any = nil
		parentArg any = nil
	)
	if dueDate != "" {
		dueArg = dueDate
	}
	if weekOf != "" {
		weekArg = weekOf
		dueArg = nil
	}
	if monthOf != "" {
		monthArg = monthOf
		dueArg = nil
		weekArg = nil
	}
	notifyJSON := "[]"
	if b, err := json.Marshal(sanitizeAITaskEmails(argStrSlice(args, "notify_emails"))); err == nil {
		notifyJSON = string(b)
	}
	if scheduled != "" && weekArg == nil && monthArg == nil {
		schArg = scheduled
		// Keep due_date aligned to the scheduled day (user's tz) when the model
		// set a time but no explicit date. Without this the task carries a
		// reminder yet has a NULL due_date, so it never surfaces in My Day /
		// Today / Planned — the "schedules well but timing feels off" glitch.
		if dueArg == nil {
			if t, err := time.Parse(time.RFC3339, scheduled); err == nil {
				dueArg = t.In(userTZLoc(ctx, d, uid)).Format("2006-01-02")
			}
		}
	}
	if lid := argInt(args, "list_id", 0); lid != 0 {
		// Validate list ownership.
		var ok int
		d.QueryRowContext(ctx, `SELECT 1 FROM task_lists WHERE id=$1 AND user_id=$2`, lid, uid).Scan(&ok)
		if ok != 1 {
			return nil, nil, fmt.Errorf("no task list %d; call list_task_lists for the ids", lid)
		}
		listArg = lid
	}
	if pid := argInt(args, "parent_task_id", 0); pid != 0 {
		var ok int
		d.QueryRowContext(ctx, `SELECT 1 FROM tasks WHERE id=$1 AND user_id=$2`, pid, uid).Scan(&ok)
		if ok != 1 {
			return nil, nil, fmt.Errorf("no task %d to put this under; call list_tasks for the ids", pid)
		}
		parentArg = pid
	}

	// Steps: accept array of strings ("buy milk") or array of objects.
	var stepsJSON any = "[]"
	if raw, ok := args["steps"].([]any); ok && len(raw) > 0 {
		type stepRow struct {
			ID   string `json:"id"`
			Text string `json:"text"`
			Done bool   `json:"done"`
		}
		out := make([]stepRow, 0, len(raw))
		for i, item := range raw {
			text := ""
			done := false
			if s, ok := item.(string); ok {
				text = s
			} else if m, ok := item.(map[string]any); ok {
				if t, ok := m["text"].(string); ok {
					text = t
				}
				if d, ok := m["done"].(bool); ok {
					done = d
				}
			}
			text = strings.TrimSpace(text)
			if text == "" {
				continue
			}
			out = append(out, stepRow{ID: fmt.Sprintf("s_%d_%d", time.Now().UnixNano(), i), Text: text, Done: done})
		}
		if b, err := json.Marshal(out); err == nil {
			stepsJSON = string(b)
		}
	}

	// A plan task lands on a plan occurrence.
	var planArg any
	route := "/tasks"
	if pid := argInt(args, "plan_id", 0); pid != 0 {
		date, _, err := plan.Occurrence(ctx, d, uid, pid, dueDate)
		if err != nil {
			return nil, nil, err
		}
		planArg, dueArg, weekArg, monthArg = pid, date, nil, nil
		route = "/journal?date=" + date
	}
	recurrence := "{}"
	if raw, ok := args["recurrence"]; ok && raw != nil {
		str := func(v any) string { s, _ := v.(string); return s }
		rule, err := taskrepeat.Normalize(reminderRuleFromAny(raw), taskrepeat.Scope{Due: str(dueArg), Week: str(weekArg), Month: str(monthArg)})
		if err != nil {
			return nil, nil, err
		}
		recurrence = taskrepeat.Encode(rule)
	}

	var scheduledAt sql.NullTime
	err := d.QueryRowContext(ctx, `
		INSERT INTO tasks (user_id, title, description, priority, color, status, due_date, week_of, month_of, scheduled_at, remind,
		                   notify_emails, duration_minutes, list_id, parent_task_id, important, steps, plan_id, recurrence)
		VALUES ($1,$2,$3,$4,$5,'todo',$6,$7,$8,$9,$10,$11::jsonb,$12,$13,$14,$15,$16::jsonb,$17,$18::jsonb)
		RETURNING id, scheduled_at`,
		uid, title, desc, priority, colorArg, dueArg, weekArg, monthArg, schArg, remind && schArg != nil, notifyJSON, dur, listArg, parentArg, important, stepsJSON, planArg, recurrence,
	).Scan(&id, &scheduledAt)
	if err != nil {
		return nil, nil, err
	}
	// The task's history starts here, as it does for one made in the app.
	d.ExecContext(ctx, `INSERT INTO task_events (user_id, task_id, kind, from_val, to_val) VALUES ($1,$2,'created','',$3)`, uid, id, title)
	if remind && scheduledAt.Valid {
		enqueueTaskReminder(ctx, queue, id, scheduledAt.Time)
	}
	contentForTags := title + " " + desc
	for _, t := range argStrSlice(args, "tags") {
		contentForTags += " #" + t
	}
	if err := d.SyncTags(ctx, uid, "task", id, contentForTags); err != nil {
		return nil, nil, err
	}
	return map[string]any{"id": id, "title": title},
		map[string]any{"kind": "task_created", "id": id, "title": title, "route": route}, nil
}

// rescheduleTaskTool moves a task's due_date and/or scheduled_at. Mirrors the
// REST updateTask reschedule semantics: moving a past due day forward records
// a 'rescheduled' lifecycle row (so the Missed banner stops counting it) and
// an audit event; setting a time re-arms the reminder by clearing reminded_at.
func rescheduleTaskTool(ctx context.Context, d *db.DB, queue reminderqueue.Queue, uid string, args map[string]any) (any, map[string]any, error) {
	id := argInt(args, "id", 0)
	if id == 0 {
		return nil, nil, fmt.Errorf("missing id")
	}
	due := strings.TrimSpace(argStr(args, "due_date"))
	sched := strings.TrimSpace(argStr(args, "scheduled_at"))
	_, hasRemind := args["remind"]
	if due == "" && sched == "" && !hasRemind {
		return nil, nil, fmt.Errorf("nothing to change: pass due_date and/or scheduled_at")
	}

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()

	var oldDue sql.NullString
	var oldScheduled sql.NullTime
	var status string
	var remind bool
	if err := tx.QueryRowContext(ctx, `SELECT due_date::text, scheduled_at, status, remind FROM tasks WHERE id=$1 AND user_id=$2 FOR UPDATE`, id, uid).
		Scan(&oldDue, &oldScheduled, &status, &remind); err != nil {
		return nil, nil, fmt.Errorf("task not found")
	}

	loc := userTZLoc(ctx, d, uid)
	now := time.Now()
	today := now.In(loc).Format("2006-01-02")
	if due == "" && sched != "" {
		if parsed, parseErr := time.Parse(time.RFC3339, sched); parseErr == nil {
			due = parsed.In(loc).Format("2006-01-02")
		}
	}
	if due != "" && due < today {
		return nil, nil, fmt.Errorf("schedule_would_be_past")
	}

	delta := 0
	if due != "" && oldDue.Valid {
		from, fromErr := time.ParseInLocation("2006-01-02", oldDue.String, loc)
		to, toErr := time.ParseInLocation("2006-01-02", due, loc)
		if fromErr != nil || toErr != nil {
			return nil, nil, fmt.Errorf("due_date must be YYYY-MM-DD")
		}
		delta = aiCalendarDays(from, to)
	}

	nextScheduled := oldScheduled
	if sched != "" {
		parsed, parseErr := time.Parse(time.RFC3339, sched)
		if parseErr != nil || (due != "" && parsed.In(loc).Format("2006-01-02") != due) {
			return nil, nil, fmt.Errorf("scheduled_at must be an ISO timestamp on due_date")
		}
		nextScheduled = sql.NullTime{Time: parsed, Valid: true}
	} else if delta != 0 && oldScheduled.Valid {
		nextScheduled = sql.NullTime{Time: shiftAICalendarDays(oldScheduled.Time, delta, loc), Valid: true}
	}

	type shiftedReminder struct {
		id int64
		at time.Time
	}
	shifted := []shiftedReminder{}
	if delta != 0 {
		rows, queryErr := tx.QueryContext(ctx, `SELECT id,remind_at FROM task_reminders WHERE task_id=$1 AND user_id=$2 FOR UPDATE`, id, uid)
		if queryErr != nil {
			return nil, nil, queryErr
		}
		for rows.Next() {
			var item shiftedReminder
			var at time.Time
			if scanErr := rows.Scan(&item.id, &at); scanErr != nil {
				rows.Close()
				return nil, nil, scanErr
			}
			item.at = shiftAICalendarDays(at, delta, loc)
			shifted = append(shifted, item)
		}
		rows.Close()
	}
	if nextScheduled.Valid && !nextScheduled.Time.After(now) {
		return nil, nil, fmt.Errorf("schedule_would_be_past")
	}
	for _, item := range shifted {
		if !item.at.After(now) {
			return nil, nil, fmt.Errorf("schedule_would_be_past")
		}
	}

	if due != "" {
		od := ""
		if oldDue.Valid {
			od = oldDue.String
		}
		if od != "" && od != due && status != "done" && status != "scratched" && od < today {
			var cnt int
			tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_due_history WHERE user_id=$1 AND task_id=$2 AND due_date=$3`, uid, id, od).Scan(&cnt)
			if cnt == 0 {
				tx.ExecContext(ctx, `INSERT INTO task_due_history (user_id, task_id, due_date, outcome) VALUES ($1,$2,$3,'rescheduled')`, uid, id, od)
			} else {
				tx.ExecContext(ctx, `UPDATE task_due_history SET outcome='rescheduled' WHERE user_id=$1 AND task_id=$2 AND due_date=$3`, uid, id, od)
			}
		}
		if od != due {
			tx.ExecContext(ctx, `INSERT INTO task_events (user_id, task_id, kind, from_val, to_val) VALUES ($1,$2,'rescheduled',$3,$4)`, uid, id, od, due)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET due_date=$1,week_of=NULL,month_of=NULL,scheduled_at=$2,reminded_at=NULL,reminder_claimed_until=NULL,updated_at=NOW() WHERE id=$3 AND user_id=$4`, due, nextScheduled, id, uid); err != nil {
			return nil, nil, err
		}
	}

	if sched != "" && due == "" {
		// Only a real change re-arms; the same time restated must not re-fire.
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET scheduled_at=$1::timestamptz,
			reminded_at = CASE WHEN date_trunc('minute', scheduled_at) IS DISTINCT FROM date_trunc('minute', $1::timestamptz) THEN NULL ELSE reminded_at END,
			reminder_claimed_until=NULL,updated_at=NOW() WHERE id=$2 AND user_id=$3`, nextScheduled, id, uid); err != nil {
			return nil, nil, err
		}
	}

	// A first time switches the reminder on, as picking one does in the apps.
	if !hasRemind && sched != "" && !oldScheduled.Valid && !remind {
		hasRemind = true
		args["remind"] = true
	}
	if hasRemind {
		remind = argBool(args, "remind", false)
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET remind=$1,
			reminded_at = CASE WHEN remind IS DISTINCT FROM $1 THEN NULL ELSE reminded_at END,
			reminder_claimed_until=NULL,updated_at=NOW() WHERE id=$2 AND user_id=$3`, remind, id, uid); err != nil {
			return nil, nil, err
		}
	}
	for _, item := range shifted {
		if _, err := tx.ExecContext(ctx, `UPDATE task_reminders SET remind_at=$1,sent_at=NULL,claimed_until=NULL WHERE id=$2 AND user_id=$3`, item.at, item.id, uid); err != nil {
			return nil, nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	if (nextScheduled.Valid && remind) || sched != "" || hasRemind {
		enqueueTaskReminderFromDB(ctx, d, queue, uid, int64(id))
	}
	for _, item := range shifted {
		enqueueMultiReminder(ctx, queue, item.id, item.at)
	}

	return map[string]any{"id": id, "due_date": due, "scheduled_at": sched},
		map[string]any{"kind": "task_updated", "id": id, "route": "/tasks"}, nil
}

func aiCalendarDays(from, to time.Time) int {
	a := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)
	b := time.Date(to.Year(), to.Month(), to.Day(), 0, 0, 0, 0, time.UTC)
	return int(b.Sub(a).Hours() / 24)
}

func shiftAICalendarDays(value time.Time, days int, loc *time.Location) time.Time {
	local := value.In(loc).AddDate(0, 0, days)
	return time.Date(local.Year(), local.Month(), local.Day(), local.Hour(), local.Minute(), local.Second(), local.Nanosecond(), loc)
}

// scratchTaskTool flips a task to (or back from) the 'scratched' status — an
// abandoned task kept for the record but excluded from open lists, smart
// views, and the reminder cron. Reversible via unscratch.
func scratchTaskTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	id := argInt(args, "id", 0)
	if id == 0 {
		return nil, nil, fmt.Errorf("missing id")
	}
	var cur string
	if err := d.QueryRowContext(ctx, `SELECT status FROM tasks WHERE id=$1 AND user_id=$2`, id, uid).Scan(&cur); err != nil {
		return nil, nil, fmt.Errorf("task not found")
	}
	next := "scratched"
	if argBool(args, "unscratch", false) {
		next = "todo"
	}
	if cur != next {
		if _, err := d.ExecContext(ctx, `UPDATE tasks SET status=$1, blocked_by_task_id=NULL, updated_at=NOW() WHERE id=$2 AND user_id=$3`, next, id, uid); err != nil {
			return nil, nil, err
		}
		d.ExecContext(ctx, `INSERT INTO task_events (user_id, task_id, kind, from_val, to_val) VALUES ($1,$2,'status',$3,$4)`, uid, id, cur, next)
		if next == "scratched" {
			unblockAITaskDependents(ctx, d, uid, id)
		}
	}
	return map[string]any{"id": id, "status": next},
		map[string]any{"kind": "task_updated", "id": id, "route": "/tasks"}, nil
}

func enqueueTaskReminderFromDB(ctx context.Context, d *db.DB, queue reminderqueue.Queue, uid string, id int64) {
	var scheduledAt time.Time
	err := d.QueryRowContext(ctx, `
		SELECT scheduled_at
		  FROM tasks
		 WHERE id = $1
		   AND user_id = $2
		   AND remind = TRUE
		   AND reminded_at IS NULL
		   AND scheduled_at IS NOT NULL
		   AND status NOT IN ('done','scratched')`,
		id, uid).Scan(&scheduledAt)
	if err == sql.ErrNoRows {
		return
	}
	if err != nil {
		log.Warn().Err(err).Int64("task", id).Msg("AI reminder enqueue lookup failed")
		return
	}
	enqueueTaskReminder(ctx, queue, id, scheduledAt)
}

func enqueueTaskReminder(ctx context.Context, queue reminderqueue.Queue, id int64, scheduledAt time.Time) {
	if err := queue.EnqueueTask(ctx, id, scheduledAt); err != nil {
		log.Warn().Err(err).Int64("task", id).Msg("AI reminder cloud task enqueue failed")
	}
}

func enqueueMultiReminder(ctx context.Context, queue reminderqueue.Queue, id int64, remindAt time.Time) {
	if err := queue.EnqueueMulti(ctx, id, remindAt); err != nil {
		log.Warn().Err(err).Int64("reminder", id).Msg("AI task_reminder cloud task enqueue failed")
	}
}

// updateTaskTool edits a task's mutable fields in place. Only the fields the
// model actually passes are touched; everything else stays as-is. This is the
// AI's path to move/promote a task between lists (list_id / to_inbox) — the gap
// the read/write tool split previously had no cover for. Time/reminder edits
// stay with reschedule_task, which owns the reschedule lifecycle bookkeeping.
func updateTaskTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	id := argInt(args, "id", 0)
	if id == 0 {
		return nil, nil, fmt.Errorf("missing id")
	}
	var exists int
	d.QueryRowContext(ctx, `SELECT 1 FROM tasks WHERE id=$1 AND user_id=$2`, id, uid).Scan(&exists)
	if exists != 1 {
		return nil, nil, fmt.Errorf("task not found")
	}

	var (
		sets []string
		vals []any
	)
	add := func(frag string, v any) {
		vals = append(vals, v)
		sets = append(sets, fmt.Sprintf("%s=$%d", frag, len(vals)))
	}

	var (
		titleUpdated = false
		descUpdated  = false
	)
	if _, ok := args["title"]; ok {
		if t := strings.TrimSpace(argStr(args, "title")); t != "" {
			add("title", t)
			titleUpdated = true
		}
	}
	if _, ok := args["description"]; ok {
		add("description", argStr(args, "description"))
		descUpdated = true
	}
	if _, ok := args["priority"]; ok {
		if p := strings.TrimSpace(argStr(args, "priority")); p == "max" || p == "high" || p == "medium" || p == "low" {
			add("priority", p)
		}
	}
	if _, ok := args["color"]; ok {
		color := strings.ToUpper(strings.TrimSpace(argStr(args, "color")))
		if color == "" {
			add("color", nil)
		} else if validAITaskColor(color) {
			add("color", color)
		} else {
			return nil, nil, fmt.Errorf("unsupported task color")
		}
	}
	if _, ok := args["due_date"]; ok {
		if due := strings.TrimSpace(argStr(args, "due_date")); due != "" {
			add("due_date", due)
			// Day/week/month scope are exclusive — a day clears week + month.
			sets = append(sets, "week_of=NULL", "month_of=NULL")
		}
	}
	if lid := argInt(args, "list_id", 0); lid != 0 {
		var ok int
		d.QueryRowContext(ctx, `SELECT 1 FROM task_lists WHERE id=$1 AND user_id=$2`, lid, uid).Scan(&ok)
		if ok != 1 {
			return nil, nil, fmt.Errorf("list not found")
		}
		add("list_id", lid)
	} else if argBool(args, "to_inbox", false) {
		add("list_id", nil)
	}
	if pid := argInt(args, "parent_task_id", 0); pid != 0 {
		var ok int
		d.QueryRowContext(ctx, `SELECT 1 FROM tasks WHERE id=$1 AND user_id=$2`, pid, uid).Scan(&ok)
		if ok != 1 {
			return nil, nil, fmt.Errorf("parent task not found")
		}
		if db.ParentWouldLoop(ctx, d, uid, int64(id), int64(pid)) {
			return nil, nil, fmt.Errorf("a task can't go under itself or one of its own subtasks")
		}
		add("parent_task_id", pid)
	}

	var rule *taskrepeat.Rule
	if raw, ok := args["recurrence"]; ok && raw != nil {
		r := reminderRuleFromAny(raw)
		rule = &r
	}
	if argBool(args, "stop_repeating", false) {
		rule = &taskrepeat.Rule{}
	}
	if len(sets) == 0 && rule == nil {
		return nil, nil, fmt.Errorf("nothing to update: pass at least one of title, description, priority, color, due_date, list_id, parent_task_id, to_inbox, recurrence, stop_repeating")
	}

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	if len(sets) > 0 {
		vals = append(vals, id, uid)
		q := fmt.Sprintf(`UPDATE tasks SET %s, updated_at=NOW() WHERE id=$%d AND user_id=$%d`,
			strings.Join(sets, ", "), len(vals)-1, len(vals))
		if _, err := tx.ExecContext(ctx, q, vals...); err != nil {
			return nil, nil, err
		}
	}
	if err := taskrepeat.Fit(ctx, tx, uid, int64(id), rule); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	if titleUpdated || descUpdated {
		var finalTitle, finalDesc string
		if err := d.QueryRowContext(ctx, `SELECT title, description FROM tasks WHERE id=$1 AND user_id=$2`, id, uid).Scan(&finalTitle, &finalDesc); err == nil {
			contentForTags := finalTitle + " " + finalDesc
			_ = d.SyncTags(ctx, uid, "task", id, contentForTags)
		}
	}
	return map[string]any{"id": id, "updated": true},
		map[string]any{"kind": "task_updated", "id": id, "route": "/tasks"}, nil
}

func createHabitTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	name, err := habitperiod.CleanName(argStr(args, "name"))
	if err != nil {
		return nil, nil, err
	}
	freq := argStr(args, "frequency")
	if freq == "" {
		freq = "daily"
	}
	if !habitperiod.ValidFrequency(freq) {
		return nil, nil, fmt.Errorf("frequency must be daily, weekly, fortnightly, or monthly")
	}
	color := argStr(args, "color")
	if color == "" {
		color = "#2D5A4F"
	}
	var id int64
	err = d.QueryRowContext(ctx, `INSERT INTO habits (user_id, name, frequency, color) VALUES ($1,$2,$3,$4) RETURNING id`,
		uid, name, freq, color).Scan(&id)
	if err != nil {
		return nil, nil, err
	}
	return map[string]any{"id": id, "name": name},
		map[string]any{"kind": "habit_created", "id": id, "title": name, "route": "/habits"}, nil
}

func logHabitPeriodTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	hid := argInt(args, "habit_id", 0)
	if hid == 0 {
		return nil, nil, fmt.Errorf("missing habit_id")
	}
	dateValue := argStr(args, "date")
	if dateValue == "" {
		dateValue = userTZNow(ctx, d, uid).Format("2006-01-02")
	}
	date, err := habitperiod.ParseDate(dateValue)
	if err != nil {
		return nil, nil, err
	}

	var frequency string
	if err := d.QueryRowContext(ctx, `SELECT frequency FROM habits WHERE id=$1 AND user_id=$2`, hid, uid).Scan(&frequency); err != nil {
		return nil, nil, fmt.Errorf("habit not found")
	}
	period := habitperiod.ForDate(date, frequency)
	current := habitperiod.ForDate(userTZNow(ctx, d, uid), frequency)
	if period.Start.After(current.Start) {
		return nil, nil, fmt.Errorf("cannot log a future habit period")
	}
	if _, err := d.ExecContext(ctx, `
		INSERT INTO habit_logs (user_id, habit_id, logged_date)
		SELECT $1, $2, $3
		WHERE NOT EXISTS (
			SELECT 1 FROM habit_logs
			WHERE user_id=$1 AND habit_id=$2 AND logged_date BETWEEN $3 AND $4
		)
		ON CONFLICT DO NOTHING`,
		uid, hid, period.Start, period.End,
	); err != nil {
		return nil, nil, err
	}
	result := map[string]any{
		"habit_id":     hid,
		"period_start": period.Start.Format("2006-01-02"),
		"period_end":   period.End.Format("2006-01-02"),
	}
	return result, map[string]any{
		"kind": "habit_logged", "habit_id": hid,
		"date": period.Start.Format("2006-01-02"),
	}, nil
}

type eventToolVariable struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Unit string `json:"unit"`
}

type eventToolValueInput struct {
	VariableID int64
	Value      float64
}

func listEventsTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	archived := argBool(args, "archived", false)
	rows, err := d.QueryContext(ctx, `
		SELECT e.id, e.name, e.description, e.color, e.icon, e.archived,
		       (SELECT MAX(occurred_at) FROM event_entries ee
		        WHERE ee.user_id=e.user_id AND ee.event_id=e.id),
		       (SELECT COUNT(*) FROM event_entries ee
		        WHERE ee.user_id=e.user_id AND ee.event_id=e.id)
		FROM events e WHERE e.user_id=$1 AND e.archived=$2
		ORDER BY e.updated_at DESC`, uid, archived)
	if err != nil {
		return nil, nil, fmt.Errorf("list events: %w", err)
	}
	defer rows.Close()

	type eventResult struct {
		ID             int64               `json:"id"`
		Name           string              `json:"name"`
		Description    string              `json:"description"`
		Color          string              `json:"color"`
		Icon           string              `json:"icon"`
		Archived       bool                `json:"archived"`
		LastOccurredAt *time.Time          `json:"last_occurred_at"`
		TotalEntries   int                 `json:"total_entries"`
		Variables      []eventToolVariable `json:"variables"`
	}
	events := []eventResult{}
	for rows.Next() {
		var event eventResult
		var last sql.NullTime
		if err := rows.Scan(
			&event.ID, &event.Name, &event.Description, &event.Color, &event.Icon,
			&event.Archived, &last, &event.TotalEntries,
		); err != nil {
			return nil, nil, fmt.Errorf("scan event: %w", err)
		}
		if last.Valid {
			event.LastOccurredAt = &last.Time
		}
		event.Variables = []eventToolVariable{}
		varRows, err := d.QueryContext(ctx, `
			SELECT id, name, unit FROM event_variables
			WHERE user_id=$1 AND event_id=$2
			ORDER BY sort_order, id`, uid, event.ID)
		if err == nil {
			for varRows.Next() {
				var variable eventToolVariable
				if varRows.Scan(&variable.ID, &variable.Name, &variable.Unit) == nil {
					event.Variables = append(event.Variables, variable)
				}
			}
			varRows.Close()
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate events: %w", err)
	}
	return events, nil, nil
}

func listEventEntriesTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	eventID := argInt(args, "event_id", 0)
	if eventID == 0 {
		return nil, nil, fmt.Errorf("missing event_id")
	}
	limit := argInt(args, "limit", 20)
	if limit < 1 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	var owned bool
	if err := d.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE id=$1 AND user_id=$2)`, eventID, uid).Scan(&owned); err != nil {
		return nil, nil, fmt.Errorf("check event: %w", err)
	}
	if !owned {
		return nil, nil, fmt.Errorf("event not found")
	}

	rows, err := d.QueryContext(ctx, `
		SELECT id, occurred_at, note FROM event_entries
		WHERE user_id=$1 AND event_id=$2
		ORDER BY occurred_at DESC, id DESC LIMIT $3`, uid, eventID, limit)
	if err != nil {
		return nil, nil, fmt.Errorf("list event entries: %w", err)
	}
	defer rows.Close()

	type valueResult struct {
		VariableID int64   `json:"variable_id"`
		Name       string  `json:"name"`
		Unit       string  `json:"unit"`
		Value      float64 `json:"value"`
	}
	type entryResult struct {
		ID         int64         `json:"id"`
		OccurredAt time.Time     `json:"occurred_at"`
		Note       string        `json:"note"`
		Values     []valueResult `json:"values"`
	}
	entries := []entryResult{}
	for rows.Next() {
		var entry entryResult
		if err := rows.Scan(&entry.ID, &entry.OccurredAt, &entry.Note); err != nil {
			return nil, nil, fmt.Errorf("scan event entry: %w", err)
		}
		entry.Values = []valueResult{}
		valueRows, err := d.QueryContext(ctx, `
			SELECT v.id, v.name, v.unit, ev.value
			FROM event_entry_values ev
			JOIN event_variables v ON v.id=ev.variable_id
			WHERE ev.entry_id=$1 AND v.user_id=$2
			ORDER BY v.sort_order, v.id`, entry.ID, uid)
		if err == nil {
			for valueRows.Next() {
				var value valueResult
				if valueRows.Scan(&value.VariableID, &value.Name, &value.Unit, &value.Value) == nil {
					entry.Values = append(entry.Values, value)
				}
			}
			valueRows.Close()
		}
		entries = append(entries, entry)
	}
	return entries, nil, nil
}

func createEventTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	name := strings.TrimSpace(argStr(args, "name"))
	if name == "" {
		return nil, nil, fmt.Errorf("missing name")
	}
	description := strings.TrimSpace(argStr(args, "description"))
	color := strings.TrimSpace(argStr(args, "color"))
	if color == "" {
		color = "#2D5A4F"
	}
	icon := strings.TrimSpace(argStr(args, "icon"))
	if icon == "" {
		icon = "calendar"
	}
	var id int64
	err := d.QueryRowContext(ctx, `
		INSERT INTO events(user_id, name, description, color, icon)
		VALUES ($1,$2,$3,$4,$5) RETURNING id`,
		uid, name, description, color, icon,
	).Scan(&id)
	if err != nil {
		return nil, nil, fmt.Errorf("create event: %w", err)
	}
	result := map[string]any{"id": id, "name": name}
	meta := map[string]any{
		"kind": "event_created", "id": id, "title": name,
		"route": fmt.Sprintf("/habits?tab=events&id=%d", id),
	}
	return result, meta, nil
}

func updateEventTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	eventID := argInt(args, "event_id", 0)
	if eventID == 0 {
		return nil, nil, fmt.Errorf("missing event_id")
	}
	sets := []string{}
	values := []any{}
	add := func(column string, value any) {
		values = append(values, value)
		sets = append(sets, fmt.Sprintf("%s=$%d", column, len(values)))
	}
	if _, ok := args["name"]; ok {
		name := strings.TrimSpace(argStr(args, "name"))
		if name == "" {
			return nil, nil, fmt.Errorf("name cannot be empty")
		}
		add("name", name)
	}
	if _, ok := args["description"]; ok {
		add("description", strings.TrimSpace(argStr(args, "description")))
	}
	if _, ok := args["color"]; ok {
		add("color", strings.TrimSpace(argStr(args, "color")))
	}
	if _, ok := args["icon"]; ok {
		add("icon", strings.TrimSpace(argStr(args, "icon")))
	}
	if _, ok := args["archived"]; ok {
		add("archived", argBool(args, "archived", false))
	}
	if len(sets) == 0 {
		return nil, nil, fmt.Errorf("nothing to update")
	}
	values = append(values, eventID, uid)
	query := fmt.Sprintf(`
		UPDATE events SET %s, updated_at=NOW()
		WHERE id=$%d AND user_id=$%d`,
		strings.Join(sets, ", "), len(values)-1, len(values),
	)
	result, err := d.ExecContext(ctx, query, values...)
	if err != nil {
		return nil, nil, fmt.Errorf("update event: %w", err)
	}
	affected, _ := result.RowsAffected()
	if affected == 0 {
		return nil, nil, fmt.Errorf("event not found")
	}
	data := map[string]any{"id": eventID, "updated": true}
	meta := map[string]any{
		"kind": "event_updated", "id": eventID,
		"route": fmt.Sprintf("/habits?tab=events&id=%d", eventID),
	}
	return data, meta, nil
}

func deleteEventTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	eventID := argInt(args, "event_id", 0)
	if eventID == 0 {
		return nil, nil, fmt.Errorf("missing event_id")
	}
	result, err := d.ExecContext(ctx, `DELETE FROM events WHERE id=$1 AND user_id=$2`, eventID, uid)
	if err != nil {
		return nil, nil, fmt.Errorf("delete event: %w", err)
	}
	affected, _ := result.RowsAffected()
	if affected == 0 {
		return nil, nil, fmt.Errorf("event not found")
	}
	data := map[string]any{"id": eventID, "deleted": true}
	meta := map[string]any{"kind": "event_deleted", "id": eventID, "route": "/habits?tab=events"}
	return data, meta, nil
}

func addEventVariableTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	eventID := argInt(args, "event_id", 0)
	name := strings.TrimSpace(argStr(args, "name"))
	if eventID == 0 || name == "" {
		return nil, nil, fmt.Errorf("missing event_id or name")
	}
	var count int
	if err := d.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM event_variables v
		JOIN events e ON e.id=v.event_id
		WHERE v.user_id=$1 AND v.event_id=$2 AND e.user_id=$1`,
		uid, eventID,
	).Scan(&count); err != nil {
		return nil, nil, fmt.Errorf("count event variables: %w", err)
	}
	if count >= 6 {
		return nil, nil, fmt.Errorf("an event can have at most 6 variables")
	}
	var variableID int64
	err := d.QueryRowContext(ctx, `
		INSERT INTO event_variables(user_id, event_id, name, unit, sort_order)
		SELECT $1,$2,$3,$4,$5 FROM events WHERE id=$2 AND user_id=$1
		RETURNING id`,
		uid, eventID, name, strings.TrimSpace(argStr(args, "unit")), count,
	).Scan(&variableID)
	if err == sql.ErrNoRows {
		return nil, nil, fmt.Errorf("event not found")
	}
	if err != nil {
		return nil, nil, fmt.Errorf("add event variable: %w", err)
	}
	data := map[string]any{"id": variableID, "event_id": eventID, "name": name}
	meta := map[string]any{
		"kind": "event_updated", "id": eventID,
		"route": fmt.Sprintf("/habits?tab=events&id=%d", eventID),
	}
	return data, meta, nil
}

func updateEventVariableTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	eventID := argInt(args, "event_id", 0)
	variableID := argInt(args, "variable_id", 0)
	if eventID == 0 || variableID == 0 {
		return nil, nil, fmt.Errorf("missing event_id or variable_id")
	}
	sets := []string{}
	values := []any{}
	if _, ok := args["name"]; ok {
		name := strings.TrimSpace(argStr(args, "name"))
		if name == "" {
			return nil, nil, fmt.Errorf("name cannot be empty")
		}
		values = append(values, name)
		sets = append(sets, fmt.Sprintf("name=$%d", len(values)))
	}
	if _, ok := args["unit"]; ok {
		values = append(values, strings.TrimSpace(argStr(args, "unit")))
		sets = append(sets, fmt.Sprintf("unit=$%d", len(values)))
	}
	if len(sets) == 0 {
		return nil, nil, fmt.Errorf("nothing to update")
	}
	values = append(values, variableID, eventID, uid)
	query := fmt.Sprintf(`
		UPDATE event_variables SET %s
		WHERE id=$%d AND event_id=$%d AND user_id=$%d`,
		strings.Join(sets, ", "), len(values)-2, len(values)-1, len(values),
	)
	result, err := d.ExecContext(ctx, query, values...)
	if err != nil {
		return nil, nil, fmt.Errorf("update event variable: %w", err)
	}
	affected, _ := result.RowsAffected()
	if affected == 0 {
		return nil, nil, fmt.Errorf("event variable not found")
	}
	data := map[string]any{"id": variableID, "event_id": eventID, "updated": true}
	meta := map[string]any{
		"kind": "event_updated", "id": eventID,
		"route": fmt.Sprintf("/habits?tab=events&id=%d", eventID),
	}
	return data, meta, nil
}

func deleteEventVariableTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	eventID := argInt(args, "event_id", 0)
	variableID := argInt(args, "variable_id", 0)
	if eventID == 0 || variableID == 0 {
		return nil, nil, fmt.Errorf("missing event_id or variable_id")
	}
	result, err := d.ExecContext(ctx, `
		DELETE FROM event_variables
		WHERE id=$1 AND event_id=$2 AND user_id=$3`,
		variableID, eventID, uid,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("delete event variable: %w", err)
	}
	affected, _ := result.RowsAffected()
	if affected == 0 {
		return nil, nil, fmt.Errorf("event variable not found")
	}
	data := map[string]any{"id": variableID, "event_id": eventID, "deleted": true}
	meta := map[string]any{
		"kind": "event_updated", "id": eventID,
		"route": fmt.Sprintf("/habits?tab=events&id=%d", eventID),
	}
	return data, meta, nil
}

func logEventTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	eventID := argInt(args, "event_id", 0)
	if eventID == 0 {
		return nil, nil, fmt.Errorf("missing event_id")
	}
	occurredAt := userTZNow(ctx, d, uid)
	if raw := strings.TrimSpace(argStr(args, "occurred_at")); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid occurred_at: %w", err)
		}
		occurredAt = parsed
	}
	values, _, err := eventToolValues(args)
	if err != nil {
		return nil, nil, err
	}

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("begin event log: %w", err)
	}
	defer tx.Rollback()
	var entryID int64
	err = tx.QueryRowContext(ctx, `
		INSERT INTO event_entries(user_id, event_id, occurred_at, note)
		SELECT $1,$2,$3,$4 FROM events WHERE id=$2 AND user_id=$1
		RETURNING id`,
		uid, eventID, occurredAt, strings.TrimSpace(argStr(args, "note")),
	).Scan(&entryID)
	if err == sql.ErrNoRows {
		return nil, nil, fmt.Errorf("event not found")
	}
	if err != nil {
		return nil, nil, fmt.Errorf("log event: %w", err)
	}
	if err := insertAIEventValues(ctx, tx, uid, eventID, entryID, values); err != nil {
		return nil, nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE events SET updated_at=NOW() WHERE id=$1 AND user_id=$2`, eventID, uid); err != nil {
		return nil, nil, fmt.Errorf("touch event: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("commit event log: %w", err)
	}
	data := map[string]any{"id": entryID, "event_id": eventID, "occurred_at": occurredAt}
	meta := map[string]any{
		"kind": "event_logged", "id": eventID, "entry_id": entryID,
		"route": fmt.Sprintf("/habits?tab=events&id=%d", eventID),
	}
	return data, meta, nil
}

func updateEventEntryTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	eventID := argInt(args, "event_id", 0)
	entryID := argInt(args, "entry_id", 0)
	if eventID == 0 || entryID == 0 {
		return nil, nil, fmt.Errorf("missing event_id or entry_id")
	}
	values, valuesPresent, err := eventToolValues(args)
	if err != nil {
		return nil, nil, err
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("begin event entry update: %w", err)
	}
	defer tx.Rollback()

	var owned bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM event_entries WHERE id=$1 AND event_id=$2 AND user_id=$3
		)`, entryID, eventID, uid).Scan(&owned); err != nil {
		return nil, nil, fmt.Errorf("check event entry: %w", err)
	}
	if !owned {
		return nil, nil, fmt.Errorf("event entry not found")
	}
	if raw, ok := args["occurred_at"]; ok && raw != nil {
		occurredAt, err := time.Parse(time.RFC3339, strings.TrimSpace(argStr(args, "occurred_at")))
		if err != nil {
			return nil, nil, fmt.Errorf("invalid occurred_at: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE event_entries SET occurred_at=$1, updated_at=NOW()
			WHERE id=$2 AND event_id=$3 AND user_id=$4`,
			occurredAt, entryID, eventID, uid,
		); err != nil {
			return nil, nil, fmt.Errorf("update event entry time: %w", err)
		}
	}
	if _, ok := args["note"]; ok {
		if _, err := tx.ExecContext(ctx, `
			UPDATE event_entries SET note=$1, updated_at=NOW()
			WHERE id=$2 AND event_id=$3 AND user_id=$4`,
			strings.TrimSpace(argStr(args, "note")), entryID, eventID, uid,
		); err != nil {
			return nil, nil, fmt.Errorf("update event entry note: %w", err)
		}
	}
	if valuesPresent {
		if _, err := tx.ExecContext(ctx, `DELETE FROM event_entry_values WHERE entry_id=$1`, entryID); err != nil {
			return nil, nil, fmt.Errorf("clear event values: %w", err)
		}
		if err := insertAIEventValues(ctx, tx, uid, eventID, entryID, values); err != nil {
			return nil, nil, err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE events SET updated_at=NOW() WHERE id=$1 AND user_id=$2`, eventID, uid); err != nil {
		return nil, nil, fmt.Errorf("touch event: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("commit event entry update: %w", err)
	}
	data := map[string]any{"id": entryID, "event_id": eventID, "updated": true}
	meta := map[string]any{
		"kind": "event_logged", "id": eventID, "entry_id": entryID,
		"route": fmt.Sprintf("/habits?tab=events&id=%d", eventID),
	}
	return data, meta, nil
}

func deleteEventEntryTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	eventID := argInt(args, "event_id", 0)
	entryID := argInt(args, "entry_id", 0)
	if eventID == 0 || entryID == 0 {
		return nil, nil, fmt.Errorf("missing event_id or entry_id")
	}
	result, err := d.ExecContext(ctx, `
		DELETE FROM event_entries WHERE id=$1 AND event_id=$2 AND user_id=$3`,
		entryID, eventID, uid,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("delete event entry: %w", err)
	}
	affected, _ := result.RowsAffected()
	if affected == 0 {
		return nil, nil, fmt.Errorf("event entry not found")
	}
	_, _ = d.ExecContext(ctx, `UPDATE events SET updated_at=NOW() WHERE id=$1 AND user_id=$2`, eventID, uid)
	data := map[string]any{"id": entryID, "event_id": eventID, "deleted": true}
	meta := map[string]any{
		"kind": "event_logged", "id": eventID,
		"route": fmt.Sprintf("/habits?tab=events&id=%d", eventID),
	}
	return data, meta, nil
}

func eventToolValues(args map[string]any) ([]eventToolValueInput, bool, error) {
	raw, present := args["values"]
	if !present || raw == nil {
		return nil, false, nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, true, fmt.Errorf("values must be an array")
	}
	values := make([]eventToolValueInput, 0, len(items))
	seen := map[int64]bool{}
	for _, item := range items {
		valueMap, ok := item.(map[string]any)
		if !ok {
			return nil, true, fmt.Errorf("each value must be an object")
		}
		variableID := argInt(valueMap, "variable_id", 0)
		if variableID == 0 {
			return nil, true, fmt.Errorf("variable_id is required")
		}
		if seen[variableID] {
			return nil, true, fmt.Errorf("variable %d appears more than once", variableID)
		}
		seen[variableID] = true
		values = append(values, eventToolValueInput{
			VariableID: variableID,
			Value:      argFloat(valueMap, "value"),
		})
	}
	return values, true, nil
}

func insertAIEventValues(
	ctx context.Context,
	tx *sql.Tx,
	uid string,
	eventID int64,
	entryID int64,
	values []eventToolValueInput,
) error {
	for _, value := range values {
		result, err := tx.ExecContext(ctx, `
			INSERT INTO event_entry_values(entry_id, variable_id, value)
			SELECT $1, v.id, $2 FROM event_variables v
			WHERE v.id=$3 AND v.event_id=$4 AND v.user_id=$5`,
			entryID, value.Value, value.VariableID, eventID, uid,
		)
		if err != nil {
			return fmt.Errorf("insert variable %d: %w", value.VariableID, err)
		}
		affected, _ := result.RowsAffected()
		if affected != 1 {
			return fmt.Errorf("variable %d does not belong to this event", value.VariableID)
		}
	}
	return nil
}

func currentHabitPeriodProgress(ctx context.Context, d *db.DB, uid string, now time.Time) (total, done int) {
	rows, err := d.QueryContext(ctx, `SELECT id, frequency FROM habits WHERE user_id=$1`, uid)
	if err != nil {
		return 0, 0
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var frequency string
		if rows.Scan(&id, &frequency) != nil {
			continue
		}
		total++
		period := habitperiod.ForDate(now, frequency)
		var completed bool
		d.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM habit_logs
			WHERE user_id=$1 AND habit_id=$2 AND logged_date BETWEEN $3 AND $4
		)`, uid, id, period.Start, period.End).Scan(&completed)
		if completed {
			done++
		}
	}
	return total, done
}

func createMemoTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	content := argStr(args, "content")
	if content == "" {
		return nil, nil, fmt.Errorf("missing content")
	}
	pinned := argBool(args, "pinned", false)
	var id int64
	err := d.QueryRowContext(ctx, `INSERT INTO memos (user_id, content, pinned) VALUES ($1,$2,$3) RETURNING id`,
		uid, content, pinned).Scan(&id)
	if err != nil {
		return nil, nil, err
	}
	for _, tag := range argStrSlice(args, "tags") {
		d.ExecContext(ctx, `INSERT INTO tags (user_id, entity_type, entity_id, tag) VALUES ($1,'memo',$2,$3)`, uid, id, tag)
	}
	preview := content
	if len(preview) > 60 {
		preview = preview[:60] + "…"
	}
	return map[string]any{"id": id},
		map[string]any{"kind": "memo_created", "id": id, "title": preview, "route": "/"}, nil
}

func createJournalTool(ctx context.Context, d *db.DB, store storage.Storage, uid string, args map[string]any) (any, map[string]any, error) {
	content := strings.TrimSpace(argStr(args, "content"))
	if content == "" {
		return nil, nil, fmt.Errorf("missing content")
	}
	date := argStr(args, "date")
	if date == "" {
		date = userTZNow(ctx, d, uid).Format("2006-01-02")
	}
	if _, err := time.Parse("2006-01-02", date); err != nil {
		return nil, nil, fmt.Errorf("date must be YYYY-MM-DD")
	}
	replace := argStr(args, "mode") == "replace"
	blobKey := storage.UserKey(uid, "journal", date+".md")
	// Append keeps what's already written that day: new text goes after a
	// blank line, so a "log this" from any assistant never wipes the entry.
	if !replace {
		old, _, err := store.Get(ctx, blobKey)
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return nil, nil, fmt.Errorf("read entry: %w", err)
		}
		if prev := strings.TrimRight(string(old), " \n"); prev != "" {
			content = prev + "\n\n" + content
		}
	}
	if err := store.Put(ctx, blobKey, []byte(content), "text/markdown"); err != nil {
		return nil, nil, err
	}
	var loc *string
	if v, ok := args["location_label"].(string); ok && strings.TrimSpace(v) != "" {
		v = strings.TrimSpace(v)
		loc = &v
	}
	var id int64
	err := d.QueryRowContext(ctx, `
		INSERT INTO journal_entries (user_id, date, blob_key, location_label) VALUES ($1,$2,$3,COALESCE($4,''))
		ON CONFLICT (user_id, date) DO UPDATE SET blob_key=EXCLUDED.blob_key,
		  location_label=COALESCE($4, journal_entries.location_label), updated_at=NOW()
		RETURNING id`, uid, date, blobKey, loc).Scan(&id)
	if err != nil {
		return nil, nil, err
	}
	_ = db.SyncTags(ctx, d, uid, "journal", id, content)
	_ = db.SyncBacklinks(ctx, d, uid, "journal", id, content)
	mode := "appended"
	if replace {
		mode = "replaced"
	}
	return map[string]any{"id": id, "date": date, "mode": mode},
		map[string]any{"kind": "journal_created", "id": id, "title": date, "route": "/journal?date=" + date}, nil
}

func deriveNoteTitle(content string) string {
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		line = strings.TrimLeft(line, "#")
		line = strings.TrimSpace(line)
		if line != "" {
			if len(line) > 80 {
				line = line[:80]
			}
			return line
		}
	}
	return "Untitled"
}

func createNoteTool(ctx context.Context, d *db.DB, store storage.Storage, uid string, args map[string]any) (any, map[string]any, error) {
	content := argStr(args, "content")
	title := strings.TrimSpace(argStr(args, "title"))
	if title == "" {
		title = deriveNoteTitle(content)
	}
	folder := sharednote.NormalizeFolder(argStr(args, "folder"))

	// Tags live in the text (#tag), as the app keeps them: a tag stored
	// only in the tags table would vanish at the next save.
	var tagLine []string
	for _, tag := range argStrSlice(args, "tags") {
		tag = strings.Join(strings.Fields(strings.TrimPrefix(strings.TrimSpace(tag), "#")), "-")
		if tag != "" && !strings.Contains(content, "#"+tag) {
			tagLine = append(tagLine, "#"+tag)
		}
	}
	if len(tagLine) > 0 {
		content = strings.TrimRight(content, "\n") + "\n\n" + strings.Join(tagLine, " ") + "\n"
	}
	created, err := sharednote.Create(ctx, d, store, sharednote.CreateInput{
		UserID: uid, Title: title, Content: content, Folder: folder, Description: argStr(args, "description"),
	})
	if err != nil {
		return nil, nil, fmt.Errorf("create note: %w", err)
	}
	id := created.ID
	return map[string]any{"id": id, "title": title, "folder": folder},
		map[string]any{"kind": "note_created", "id": id, "title": title, "route": fmt.Sprintf("/notes?id=%d", id)}, nil
}

func createFolderTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	path := sharednote.NormalizeFolder(argStr(args, "path"))
	if path == "" {
		return nil, nil, fmt.Errorf("missing path")
	}
	_, err := d.ExecContext(ctx,
		`INSERT INTO note_folders (user_id, path) VALUES ($1, $2) ON CONFLICT DO NOTHING`, uid, path)
	if err != nil {
		return nil, nil, err
	}
	return map[string]any{"path": path},
		map[string]any{"kind": "folder_created", "title": path, "route": "/notes"}, nil
}

func pinNoteTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	id := argInt(args, "note_id", 0)
	if id == 0 {
		return nil, nil, fmt.Errorf("missing note_id")
	}
	pinned := argBool(args, "pinned", true)
	var title string
	err := d.QueryRowContext(ctx,
		`UPDATE notes SET pinned = $1 WHERE id = $2 AND user_id = $3 RETURNING title`,
		pinned, id, uid).Scan(&title)
	if err != nil {
		return nil, nil, fmt.Errorf("note not found")
	}
	kind := "note_pinned"
	if !pinned {
		kind = "note_unpinned"
	}
	return map[string]any{"id": id, "title": title, "pinned": pinned},
		map[string]any{"kind": kind, "id": id, "title": title, "route": fmt.Sprintf("/notes?id=%d", id)}, nil
}

func pinFolderTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	path := sharednote.NormalizeFolder(argStr(args, "path"))
	if path == "" {
		return nil, nil, fmt.Errorf("missing path")
	}
	pinned := argBool(args, "pinned", true)
	_, err := d.ExecContext(ctx,
		`INSERT INTO note_folders (user_id, path, pinned) VALUES ($1, $2, $3)
		 ON CONFLICT (user_id, path) DO UPDATE SET pinned = $3`,
		uid, path, pinned)
	if err != nil {
		return nil, nil, err
	}
	kind := "folder_pinned"
	if !pinned {
		kind = "folder_unpinned"
	}
	return map[string]any{"path": path, "pinned": pinned},
		map[string]any{"kind": kind, "title": path, "route": "/notes"}, nil
}

func logAIMediaEvent(ctx context.Context, d *db.DB, uid string, mediaID int64, kind string, meta map[string]any) {
	raw := []byte("{}")
	if meta != nil {
		if b, err := json.Marshal(meta); err == nil {
			raw = b
		}
	}
	_, _ = d.ExecContext(ctx,
		`INSERT INTO media_events (user_id, media_id, kind, meta) VALUES ($1, $2, $3, $4::jsonb)`,
		uid, mediaID, kind, string(raw),
	)
}

func logAIMediaStatusEvent(ctx context.Context, d *db.DB, uid string, mediaID int64, status string) {
	switch status {
	case string(mediastatus.StatusInProgress):
		logAIMediaEvent(ctx, d, uid, mediaID, "started", nil)
	case string(mediastatus.StatusComplete):
		logAIMediaEvent(ctx, d, uid, mediaID, "completed", nil)
	case string(mediastatus.StatusDropped):
		logAIMediaEvent(ctx, d, uid, mediaID, "dropped", nil)
	}
}

func addMediaTool(ctx context.Context, d *db.DB, uid string, args map[string]any, tmdbAPIKey string) (any, map[string]any, error) {
	title := argStr(args, "title")
	mtype := argStr(args, "type")
	if title == "" || mtype == "" {
		return nil, nil, fmt.Errorf("missing title or type")
	}
	rawStatus := argStr(args, "status")
	statusValue, ok := mediastatus.NormalizeStatus(rawStatus)
	if !ok {
		return nil, nil, fmt.Errorf("invalid media status: %s", rawStatus)
	}
	if statusValue == mediastatus.StatusNewSeason {
		return nil, nil, fmt.Errorf("new_season status is automatic")
	}
	status := string(statusValue)
	releaseDate := normalizeReleaseDate(argStr(args, "release_date"))
	year := argInt(args, "year", 0)
	var yearArg any
	if year > 0 {
		yearArg = year
	}
	rating := argInt(args, "rating", 0)
	var ratingArg any
	if rating >= 1 && rating <= 5 {
		ratingArg = rating
	}
	// Dedupe — if the user already has the same title+type, update its
	// status instead of inserting a duplicate. Lite tier sometimes
	// triggers add_media twice for the same title in one round.
	var existingID int64
	var existingStatus string
	var existingReleaseDate string
	d.QueryRowContext(ctx,
		`SELECT id, status, COALESCE(release_date::text,'') FROM media WHERE user_id=$1 AND LOWER(title)=LOWER($2) AND type=$3 LIMIT 1`,
		uid, title, mtype).Scan(&existingID, &existingStatus, &existingReleaseDate)
	if existingID > 0 {
		if releaseDate == "" {
			releaseDate = existingReleaseDate
		}
		status = string(mediastatus.ResolveStatus(mtype, statusValue, releaseDate, userTZNow(ctx, d, uid)))
		var duplicateReleaseDate any
		if releaseDate != "" {
			duplicateReleaseDate = releaseDate
		}
		_, err := d.ExecContext(ctx,
			`UPDATE media
			    SET status=$1, rating=COALESCE($2, rating),
			        release_date=COALESCE($3::date, release_date), updated_at=NOW()
			  WHERE id=$4 AND user_id=$5`,
			status, ratingArg, duplicateReleaseDate, existingID, uid)
		if err != nil {
			return nil, nil, err
		}
		if status != existingStatus {
			logAIMediaStatusEvent(ctx, d, uid, existingID, status)
		}
		return map[string]any{"id": existingID, "title": title, "updated": true},
			map[string]any{"kind": "media_added", "id": existingID, "title": title, "route": "/media"}, nil
	}

	// Metadata: when the model didn't supply an external_id, route through
	// the same enrichment the manual Add flow uses (TMDB / Open Library) so
	// AI-added titles get poster, year, genre, and (for shows) season data.
	extID := argStr(args, "external_id")
	genre := argStr(args, "genre")
	poster := argStr(args, "poster_url")
	var seasonsTotal, episodesTotal int
	var seasonEpisodes []int
	if extID == "" {
		meta := enrichMediaMeta(ctx, title, mtype, tmdbAPIKey)
		extID = meta.ExternalID
		if poster == "" {
			poster = meta.PosterURL
		}
		if genre == "" {
			genre = meta.Genre
		}
		if releaseDate == "" {
			releaseDate = meta.ReleaseDate
		}
		if year == 0 && meta.Year > 0 {
			year = int64(meta.Year)
			yearArg = year
		}
		seasonsTotal, episodesTotal, seasonEpisodes = meta.SeasonsTotal, meta.EpisodesTotal, meta.SeasonEpisodes
	}
	seJSON := []byte("[]")
	if len(seasonEpisodes) > 0 {
		if b, err := json.Marshal(seasonEpisodes); err == nil {
			seJSON = b
		}
	}
	var releaseDateArg any
	if releaseDate != "" {
		releaseDateArg = releaseDate
	}
	status = string(mediastatus.ResolveStatus(mtype, statusValue, releaseDate, userTZNow(ctx, d, uid)))

	var id int64
	err := d.QueryRowContext(ctx, `
		INSERT INTO media (user_id, title, type, status, external_id, year, genre, poster_url, rating,
		                   release_date, seasons_total, episodes_total, season_episodes)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13::jsonb) RETURNING id`,
		uid, title, mtype, status,
		extID, yearArg, genre, poster, ratingArg,
		releaseDateArg, seasonsTotal, episodesTotal, string(seJSON)).Scan(&id)
	if err != nil {
		return nil, nil, err
	}
	logAIMediaEvent(ctx, d, uid, id, "added", map[string]any{
		"title":  title,
		"type":   mtype,
		"status": status,
	})
	logAIMediaStatusEvent(ctx, d, uid, id, status)
	return map[string]any{"id": id, "title": title},
		map[string]any{"kind": "media_added", "id": id, "title": title, "route": "/media"}, nil
}

func financeToolTimestamp(ctx context.Context, d *db.DB, uid, value string) (time.Time, error) {
	if value == "" {
		return userTZNow(ctx, d, uid), nil
	}
	parsed, err := time.ParseInLocation("2006-01-02", value, userTZLoc(ctx, d, uid))
	if err != nil {
		return time.Time{}, fmt.Errorf("date must be YYYY-MM-DD")
	}
	return parsed, nil
}

func financeToolMoney(value float64) float64 {
	return math.Round(value*100) / 100
}

func listLendsTool(ctx context.Context, d *db.DB, uid string) (any, map[string]any, error) {
	rows, err := d.QueryContext(ctx, `
		SELECT l.id, l.source_account_id, a.name, l.borrower, l.principal,
		       st.repaid, st.outstanding, COALESCE(NULLIF(t.description,''), l.description), l.note,
		       (l.lent_at AT TIME ZONE COALESCE(NULLIF(u.timezone,''),'Asia/Kolkata'))::date::text,
		       l.due_date::text
		FROM fin_lends l
		JOIN fin_lend_state st ON st.lend_id=l.id
		JOIN fin_accounts a ON a.id=l.source_account_id AND a.user_id=l.user_id
		JOIN fin_transactions t ON t.id=l.source_transaction_id
		JOIN users u ON u.id=l.user_id
		WHERE l.user_id=$1
		ORDER BY (st.outstanding>0) DESC, l.lent_at DESC`, uid)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, accountID int64
		var account, borrower, description, note, lentAt string
		var principal, repaid, outstanding float64
		var dueDate sql.NullString
		if err := rows.Scan(&id, &accountID, &account, &borrower, &principal, &repaid, &outstanding,
			&description, &note, &lentAt, &dueDate); err != nil {
			return nil, nil, err
		}
		principal = financeToolMoney(principal)
		repaid = financeToolMoney(repaid)
		outstanding = financeToolMoney(outstanding)
		status := "open"
		if outstanding == 0 {
			status = "settled"
		}
		var due any
		if dueDate.Valid {
			due = dueDate.String
		}
		items = append(items, map[string]any{
			"id": id, "source_account_id": accountID, "source_account": account,
			"borrower": borrower, "principal": principal, "repaid": repaid,
			"outstanding": outstanding, "description": description, "note": note,
			"lent_at": lentAt, "due_date": due, "status": status,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return map[string]any{"items": items, "count": len(items)}, nil, nil
}

func createTxnTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	acct := argInt(args, "account_id", 0)
	if acct == 0 {
		return nil, nil, fmt.Errorf("missing account_id")
	}
	ttype := argStr(args, "type")
	if ttype == "" {
		ttype = "expense"
	}
	if ttype != "expense" && ttype != "income" && ttype != "refund" && ttype != "transfer" {
		return nil, nil, fmt.Errorf("type must be expense, income, refund or transfer (into an investment); lending is an expense with split_with")
	}
	amount := argFloat(args, "amount")
	if amount <= 0 {
		return nil, nil, fmt.Errorf("amount must be positive")
	}
	desc := strings.TrimSpace(argStr(args, "description"))
	if desc == "" {
		return nil, nil, fmt.Errorf("description is required: give it a short title")
	}
	txnAt, err := argTxnAt(ctx, d, uid, args)
	if err != nil {
		return nil, nil, err
	}
	if ttype == "transfer" {
		if argInt(args, "to_account_id", 0) > 0 {
			return transferBetweenAccountsTool(ctx, d, uid, acct, amount, desc, txnAt, args)
		}
		if argInt(args, "from_investment_id", 0) > 0 {
			return transferFromInvestmentTool(ctx, d, uid, acct, amount, desc, txnAt, args)
		}
		return transferToInvestmentTool(ctx, d, uid, acct, amount, desc, txnAt, args)
	}

	// Resolve Category
	catID := argInt(args, "category_id", 0)
	catName := strings.TrimSpace(argStr(args, "category_name"))

	if catID == 0 && catName != "" {
		// 1. Try exact case-insensitive match
		// A refund nets off spending, so it files under an expense category;
		// prefer the category of the transaction's own kind when names repeat.
		kind := "expense"
		if ttype == "income" {
			kind = "income"
		}
		err := d.QueryRowContext(ctx, `SELECT id FROM fin_categories WHERE user_id = $1 AND LOWER(name) = LOWER($2) ORDER BY (kind = $3) DESC LIMIT 1`, uid, catName, kind).Scan(&catID)
		if err != nil || catID == 0 {
			// 2. Try substring match
			d.QueryRowContext(ctx, `SELECT id FROM fin_categories WHERE user_id = $1 AND name ILIKE $2 ORDER BY (kind = $3) DESC LIMIT 1`, uid, "%"+catName+"%", kind).Scan(&catID)
		}
		// 3. Nothing by that name: left blank, the row lands in Unknown.
	}

	// A refund can point at its purchase and borrow its category and slate.
	refundOf := argInt(args, "refund_of", 0)
	var refundArg any
	var refundSlate int64
	if ttype == "refund" && refundOf > 0 {
		var origCat sql.NullInt64
		if err := d.QueryRowContext(ctx, `SELECT category_id, slate_id FROM fin_transactions WHERE id = $1 AND user_id = $2 AND type = 'expense'`,
			refundOf, uid).Scan(&origCat, &refundSlate); err != nil {
			return nil, nil, fmt.Errorf("refund_of must be one of the user's expenses")
		}
		refundArg = refundOf
		if catID == 0 && origCat.Valid {
			catID = origCat.Int64
		}
	}

	var catArg any = nil
	if catID > 0 {
		catArg = catID
	}

	// Slate (mirrors api.resolveSlateID; duplicated to avoid an import cycle).
	// No mode and no null state: absent or 0 means Plain, always.
	var slateArg int64
	if err := d.QueryRowContext(ctx, `SELECT id FROM fin_slates WHERE user_id = $1 AND is_plain`, uid).Scan(&slateArg); err != nil {
		return nil, nil, fmt.Errorf("no slate available")
	}
	if p := argInt(args, "slate_id", 0); p > 0 {
		var okSlate bool
		d.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM fin_slates WHERE id = $1 AND user_id = $2 AND NOT archived)`, p, uid).Scan(&okSlate)
		if !okSlate {
			return nil, nil, fmt.Errorf("slate not found")
		}
		slateArg = p
	} else if refundSlate > 0 {
		slateArg = refundSlate
	}

	splitWith := strings.TrimSpace(argStr(args, "split_with"))
	splitShare := argFloat(args, "split_share")
	splits, err := argSplits(args, "splits")
	if err != nil {
		return nil, nil, err
	}
	fromPerson := strings.TrimSpace(argStr(args, "from_person"))
	if (splitWith != "" || len(splits) > 0) && ttype != "expense" {
		return nil, nil, fmt.Errorf("split_with and splits only apply to an expense")
	}
	if splitWith != "" && len(splits) > 0 {
		return nil, nil, fmt.Errorf("use split_with for one person or splits for several, not both")
	}
	if splitWith != "" && (splitShare <= 0 || splitShare > amount) {
		return nil, nil, fmt.Errorf("split_share must be above zero and at most the amount")
	}
	if fromPerson != "" && ttype != "income" {
		return nil, nil, fmt.Errorf("from_person only applies to income")
	}

	// txn_at: the model's date (and time, if it gave one), else now; a date
	// alone keeps now's clock rather than midnight.
	note := strings.TrimSpace(argStr(args, "note"))
	insArgs := []any{uid, acct, catArg, ttype, amount, desc, slateArg, refundArg, txnAt, note}
	txnCol := "$9"
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	var id int64
	if err := tx.QueryRowContext(ctx,
		`INSERT INTO fin_transactions (user_id, account_id, category_id, type, amount, description, slate_id, refund_of, txn_at, note)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,`+txnCol+`,$10) RETURNING id`,
		insArgs...).Scan(&id); err != nil {
		return nil, nil, err
	}
	switch {
	case splitWith != "":
		if _, err := db.MarkPaidFor(ctx, tx, uid, splitWith, []int64{id}, nil, false, userTZLoc(ctx, d, uid), splitShare); err != nil {
			return nil, nil, err
		}
	case len(splits) > 0:
		if _, err := db.SplitBill(ctx, tx, uid, id, splits, nil, false, userTZLoc(ctx, d, uid)); err != nil {
			return nil, nil, err
		}
	case fromPerson != "":
		if err := db.SettleWith(ctx, tx, uid, fromPerson, []int64{id}, optLendID(args)); err != nil {
			return nil, nil, err
		}
	}
	if err := db.SyncTags(ctx, tx, uid, "transaction", id, note); err != nil {
		return nil, nil, err
	}
	// A payment that fits a recurring item ticks it.
	recurring, _, err := db.MatchRecurring(ctx, tx, uid, id, false)
	if err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	if recurring.Name != "" {
		res := map[string]any{"id": id, "amount": amount, "type": ttype, "recurring": recurring.Name, "recurring_due": recurring.Due}
		if recurring.InParts {
			res["recurring_bill_so_far"] = recurring.SoFar // a part of a bill paid in parts; mark_biller_done finishes it
		}
		return res,
			map[string]any{"kind": "transaction_created", "id": id, "title": fmt.Sprintf("%s %.2f", ttype, amount), "route": "/finance/transactions"}, nil
	}
	return map[string]any{"id": id, "amount": amount, "type": ttype},
		map[string]any{"kind": "transaction_created", "id": id, "title": fmt.Sprintf("%s %.2f", ttype, amount), "route": "/finance/transactions"}, nil
}

// resolveCategoryID maps a category_name to an existing category id using
// the same exact→substring→Other fallback as createTxnTool. Returns 0 when
// nothing matches and no Other category exists.
func resolveCategoryID(ctx context.Context, d *db.DB, uid, name string) int64 {
	var catID int64
	if err := d.QueryRowContext(ctx, `SELECT id FROM fin_categories WHERE user_id = $1 AND LOWER(name) = LOWER($2) LIMIT 1`, uid, name).Scan(&catID); err != nil || catID == 0 {
		d.QueryRowContext(ctx, `SELECT id FROM fin_categories WHERE user_id = $1 AND name ILIKE $2 LIMIT 1`, uid, "%"+name+"%").Scan(&catID)
	}
	if catID == 0 {
		d.QueryRowContext(ctx, `SELECT id FROM fin_categories WHERE user_id = $1 AND (LOWER(name) = 'other' OR LOWER(name) = 'others') LIMIT 1`, uid).Scan(&catID)
	}
	return catID
}

// updateTxnTool mutates an existing transaction. Only the fields the model
// passes are touched; category_name is resolved to an id server-side.
// makeTransferTool: update_transaction's transfer_with_account_id.
func makeTransferTool(ctx context.Context, d *db.DB, uid string, id, other int64, title string) (any, map[string]any, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	pair, err := db.MakeTransfer(ctx, tx, uid, id, other)
	if err != nil {
		return nil, nil, err
	}
	if title != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE fin_transactions SET description = $1, updated_at = NOW() WHERE id IN ($2,$3) AND user_id = $4`, title, id, pair, uid); err != nil {
			return nil, nil, err
		}
	}
	if err := db.LearnPayeeTransfer(ctx, tx, uid, id, other); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return map[string]any{"id": id, "pair_id": pair, "transfer": true},
		map[string]any{"kind": "transaction_updated", "id": id, "route": "/finance/transactions"}, nil
}

func updateTxnTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	id := argInt(args, "id", 0)
	if id == 0 {
		return nil, nil, fmt.Errorf("missing id")
	}
	var owned int
	var storedType string
	d.QueryRowContext(ctx, `SELECT 1,type FROM fin_transactions WHERE id=$1 AND user_id=$2`, id, uid).Scan(&owned, &storedType)
	if owned != 1 {
		return nil, nil, fmt.Errorf("transaction not found")
	}
	if v, ok := args["description"]; ok && v != nil && strings.TrimSpace(argStr(args, "description")) == "" {
		return nil, nil, fmt.Errorf("description can't be blank")
	}
	if other := argInt(args, "transfer_with_account_id", 0); other > 0 {
		return makeTransferTool(ctx, d, uid, int64(id), int64(other), strings.TrimSpace(argStr(args, "description")))
	}
	if storedType == "lend_repayment" || storedType == "writeoff" {
		// A payment's money is the lends' business; only its title can change.
		if v, ok := args["description"]; !ok || v == nil {
			return nil, nil, fmt.Errorf("only a repayment's description can change here; use set_payment_toward to re-point it and edit_adjustment for an adjustment's amount, category or date")
		}
		if _, err := d.ExecContext(ctx, `UPDATE fin_transactions SET description=$1, updated_at=NOW() WHERE id=$2 AND user_id=$3`,
			strings.TrimSpace(argStr(args, "description")), id, uid); err != nil {
			return nil, nil, err
		}
		return map[string]any{"id": id, "updated": true},
			map[string]any{"kind": "transaction_updated", "id": id, "route": "/finance/transactions"}, nil
	}
	if storedType == "lend" {
		return nil, nil, fmt.Errorf("manage lending entries with list_lends, settle_lends and forgive_lend")
	}
	var isSplit bool
	d.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM fin_transactions WHERE split_of = $1 AND user_id = $2)`, id, uid).Scan(&isSplit)

	sets := []string{"updated_at = NOW()"}
	vals := []any{}
	ph := 1
	add := func(col string, v any) {
		sets = append(sets, fmt.Sprintf("%s = $%d", col, ph))
		vals = append(vals, v)
		ph++
	}

	if acctID := argInt(args, "account_id", 0); acctID > 0 {
		add("account_id", acctID)
	}
	catID := argInt(args, "category_id", 0)
	if catID == 0 {
		if catName := strings.TrimSpace(argStr(args, "category_name")); catName != "" {
			catID = resolveCategoryID(ctx, d, uid, catName)
		}
	}
	if catID > 0 {
		add("category_id", catID)
	}
	if t := argStr(args, "type"); (t == "expense" || t == "income" || t == "refund") && t != storedType {
		// A refund is a credit: only income and refund trade places.
		switch {
		case storedType == "transfer_out" || storedType == "transfer_in":
			return nil, nil, fmt.Errorf("a transfer's type can't change")
		case isSplit:
			return nil, nil, fmt.Errorf("a split bill's type can't change; remove the split first")
		case t == "refund" && storedType != "income", storedType == "refund" && t != "income":
			return nil, nil, fmt.Errorf("only income can become a refund, and a refund only income")
		}
		add("type", t)
		if t == "income" {
			add("refund_of", nil)
		}
		// The old category belongs to the old kind (a refund files under an
		// expense category); drop it unless a new one came with the switch.
		if (t == "refund" || storedType == "refund") && catID == 0 {
			add("category_id", nil)
		}
	}
	if amt := argFloat(args, "amount"); amt > 0 {
		add("amount", amt)
	}
	if v, ok := args["description"]; ok && v != nil {
		add("description", argStr(args, "description"))
	}
	_, noteGiven := args["note"]
	if noteGiven {
		add("note", strings.TrimSpace(argStr(args, "note")))
	}
	if dt := argStr(args, "date"); dt != "" {
		sets = append(sets, fmt.Sprintf("txn_at = ($%d::timestamp AT TIME ZONE 'Asia/Kolkata')", ph))
		vals = append(vals, dt)
		ph++
	}
	// slate_id: 0 = Plain, N = that slate, omitted = untouched. Never NULL.
	if v, ok := args["slate_id"]; ok && v != nil {
		p := argInt(args, "slate_id", 0)
		if p > 0 {
			var okSlate bool
			d.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM fin_slates WHERE id = $1 AND user_id = $2 AND NOT archived)`, p, uid).Scan(&okSlate)
			if !okSlate {
				return nil, nil, fmt.Errorf("slate not found")
			}
			add("slate_id", p)
		} else {
			var plain int64
			if err := d.QueryRowContext(ctx, `SELECT id FROM fin_slates WHERE user_id = $1 AND is_plain`, uid).Scan(&plain); err == nil {
				add("slate_id", plain)
			}
		}
	}
	if len(sets) == 1 {
		return nil, nil, fmt.Errorf("nothing to update")
	}

	vals = append(vals, id, uid)
	q := "UPDATE fin_transactions SET " + strings.Join(sets, ", ") +
		fmt.Sprintf(" WHERE id=$%d AND user_id=$%d", ph, ph+1)
	// One transaction: a split bill's new date can be refused by its share's
	// payments, and then nothing changes.
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	invID, invOld, toInvestment, err := db.InvestmentTransfer(ctx, tx, uid, int64(id))
	if err != nil {
		return nil, nil, err
	}
	if _, err := tx.ExecContext(ctx, q, vals...); err != nil {
		return nil, nil, err
	}
	// A payment into an investment: its invested amount follows the amount.
	if toInvestment {
		if err := db.FollowInvestmentTransfer(ctx, tx, uid, int64(id), invID, invOld); err != nil {
			return nil, nil, err
		}
	}
	// Keep a transfer pair's back-reference in sync when the account moves.
	if acctID := argInt(args, "account_id", 0); acctID > 0 {
		if _, err := tx.ExecContext(ctx, "UPDATE fin_transactions SET linked_account=$1, updated_at=NOW() WHERE transfer_pair=$2 AND user_id=$3", acctID, id, uid); err != nil {
			return nil, nil, err
		}
	}
	if isSplit {
		if err := db.SyncSplit(ctx, tx, uid, int64(id)); err != nil {
			return nil, nil, err
		}
	}
	if noteGiven {
		if err := db.SyncTags(ctx, tx, uid, "transaction", int64(id), strings.TrimSpace(argStr(args, "note"))); err != nil {
			return nil, nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return map[string]any{"id": id, "updated": true},
		map[string]any{"kind": "transaction_updated", "id": id, "route": "/finance/transactions"}, nil
}

// financeMonthTool is Finance → Analytics for the model. The per-day lines
// are left out: the model needs the findings, not the chart.
func financeMonthTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	now := time.Now().In(userTZLoc(ctx, d, uid))
	month, err := finstats.ParseMonth(strings.TrimSpace(argStr(args, "month")), now)
	if err != nil {
		return nil, nil, err
	}
	rep, err := finstats.Build(ctx, d, uid, month, now)
	if err != nil {
		return nil, nil, err
	}
	// The chart data and what standouts and places already say are left out.
	rep.Cumulative, rep.Days = nil, nil
	if len(rep.Places) > 10 {
		rep.Places = rep.Places[:10]
	}
	return rep, nil, nil
}

// financeCategoryTool is one category's panel in Finance → Analytics.
func financeCategoryTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	now := time.Now().In(userTZLoc(ctx, d, uid))
	month, err := finstats.ParseMonth(strings.TrimSpace(argStr(args, "month")), now)
	if err != nil {
		return nil, nil, err
	}
	catID := int64(argInt(args, "category_id", 0))
	if catID <= 0 {
		return nil, nil, fmt.Errorf("category_id is required (list_finance_categories gives the ids)")
	}
	rep, err := finstats.BuildCategory(ctx, d, uid, catID, month, now)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, fmt.Errorf("no spending category %d", catID)
	}
	if err != nil {
		return nil, nil, err
	}
	return rep, nil, nil
}

func listCategoriesTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	kind := argStr(args, "kind")
	clauses := []string{"user_id=$1"}
	vals := []any{uid}
	if kind != "" {
		clauses = append(clauses, "kind=$2")
		vals = append(vals, kind)
	}
	q := `SELECT id, name, kind, color, icon, fallback FROM fin_categories WHERE ` +
		strings.Join(clauses, " AND ") + ` ORDER BY kind, name`
	rows, err := d.QueryContext(ctx, q, vals...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id int64
		var name, k, color, icon string
		var fallback bool
		rows.Scan(&id, &name, &k, &color, &icon, &fallback)
		item := map[string]any{"id": id, "name": name, "kind": k, "color": color, "icon": icon}
		if fallback {
			item["fallback"] = true // Unknown: rows waiting for a category
		}
		out = append(out, item)
	}
	return map[string]any{"items": out, "count": len(out)}, nil, nil
}

func listBudgetsTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	limit := argInt(args, "limit", 10)
	// Budgets have no period and their window is optional, so both dates come
	// back as '' when unset — aiBudgetLens reads that as "no date bound".
	rows, err := d.QueryContext(ctx, `SELECT id, name, COALESCE(start_date::text,''), COALESCE(end_date::text,''), total_amount
		FROM fin_budgets WHERE user_id = $1 ORDER BY start_date DESC NULLS LAST, id DESC LIMIT $2`, uid, limit)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	out := []map[string]any{}
	for rows.Next() {
		var id int64
		var name, ws, we string
		var totalAmount float64
		rows.Scan(&id, &name, &ws, &we, &totalAmount)

		// Slate lens. No rows = Plain only (mirrors api.budgetLens —
		// duplicated for the import cycle).
		var slateIDs []int64
		var slateNames []string
		srows, _ := d.QueryContext(ctx, `SELECT s.id, s.name FROM fin_budget_slates bs
			JOIN fin_slates s ON s.id = bs.slate_id WHERE bs.budget_id = $1`, id)
		if srows != nil {
			for srows.Next() {
				var sid int64
				var sname string
				srows.Scan(&sid, &sname)
				slateIDs = append(slateIDs, sid)
				slateNames = append(slateNames, sname)
			}
			srows.Close()
		}

		// Fetch items breakdown
		items := []map[string]any{}
		itemRows, _ := d.QueryContext(ctx, `
			SELECT i.id, i.category_id, i.amount, COALESCE(c.name, 'Other')
			FROM fin_budget_items i
			LEFT JOIN fin_categories c ON c.id = i.category_id
			WHERE i.budget_id = $1`, id)
		if itemRows != nil {
			for itemRows.Next() {
				var itemID int64
				var catID sql.NullInt64
				var amt float64
				var catName string
				itemRows.Scan(&itemID, &catID, &amt, &catName)
				var spent float64
				if catID.Valid {
					// Caps inherit the budget's slate lens.
					q, qa := aiBudgetLens(uid, ws, we, slateIDs, catID.Int64)
					d.QueryRowContext(ctx, q, qa...).Scan(&spent)
				}
				item := map[string]any{
					"id": itemID, "category_name": catName, "amount": amt, "spent": spent,
				}
				if catID.Valid {
					item["category_id"] = catID.Int64
				}
				items = append(items, item)
			}
			itemRows.Close()
		}

		var totalSpent float64
		q, qa := aiBudgetLens(uid, ws, we, slateIDs, 0)
		d.QueryRowContext(ctx, q, qa...).Scan(&totalSpent)

		row := map[string]any{
			"id": id, "name": name,
			"window_start": ws, "window_end": we,
			"total_amount": totalAmount, "spent": totalSpent,
			"items": items,
		}
		if len(slateNames) > 0 {
			row["slate_ids"] = slateIDs
			row["slate_names"] = slateNames
		}
		out = append(out, row)
	}
	return map[string]any{"items": out, "count": len(out)}, nil, nil
}

// aiBudgetLens mirrors api.budgetLens (duplicated to avoid an import cycle
// between internal/ai and internal/api). slateIDs empty = Plain only; an
// empty window = no date bound; catID > 0 restricts to that category.
func aiBudgetLens(uid, from, to string, slateIDs []int64, catID int64) (string, []any) {
	q := `SELECT COALESCE(SUM(` + db.Spend("t") + `),0) FROM fin_transactions t
		JOIN fin_slates s ON s.id = t.slate_id
		WHERE t.user_id = $1 AND t.type IN ` + db.SpendTypes
	args := []any{uid}
	if len(slateIDs) > 0 {
		args = append(args, slateIDs)
		q += fmt.Sprintf(" AND t.slate_id = ANY($%d)", len(args))
	} else {
		q += " AND s.is_plain"
	}
	if catID > 0 {
		args = append(args, catID)
		q += fmt.Sprintf(" AND t.category_id = $%d", len(args))
	}
	if from != "" && to != "" {
		args = append(args, from, to)
		q += fmt.Sprintf(" AND (t.txn_at AT TIME ZONE 'Asia/Kolkata')::date BETWEEN $%d AND $%d", len(args)-1, len(args))
	}
	return q, args
}

func markPaidForTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	borrower := strings.TrimSpace(argStr(args, "borrower"))
	var due *string
	if v := argStr(args, "due_date"); v != "" {
		if _, err := time.Parse("2006-01-02", v); err != nil {
			return nil, nil, fmt.Errorf("due_date must be YYYY-MM-DD")
		}
		due = &v
	}
	splits, err := argSplits(args, "splits")
	if err != nil {
		return nil, nil, err
	}
	txnIDs := argInt64Slice(args, "transaction_ids")
	if len(splits) > 0 && len(txnIDs) != 1 {
		return nil, nil, fmt.Errorf("splits apply to one transaction at a time")
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	var ids []int64
	if len(splits) > 0 {
		ids, err = db.SplitBill(ctx, tx, uid, txnIDs[0], splits, due, false, userTZLoc(ctx, d, uid))
		borrower = splits[0].Borrower
	} else {
		ids, err = db.MarkPaidFor(ctx, tx, uid, borrower, txnIDs, due, false, userTZLoc(ctx, d, uid), argFloat(args, "share"))
	}
	if err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return map[string]any{"lend_ids": ids, "borrower": borrower},
		map[string]any{"kind": "lend_created", "id": ids[0], "title": borrower, "route": "/finance/lends"}, nil
}

func setSplitShareTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	lendID := int64(argInt(args, "lend_id", 0))
	share := argFloat(args, "share")
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	if err := db.SetPaidForShare(ctx, tx, uid, lendID, share); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return map[string]any{"lend_id": lendID, "share": share},
		map[string]any{"kind": "lend_updated", "id": lendID, "route": "/finance/lends"}, nil
}

func forgiveLendTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	borrower := strings.TrimSpace(argStr(args, "borrower"))
	var catArg *int64
	name := strings.TrimSpace(argStr(args, "category_name"))
	if name == "" {
		name = "Others"
	}
	if c := resolveCategoryID(ctx, d, uid, name); c > 0 {
		id := int64(c)
		catArg = &id
	}
	at, err := argTxnAt(ctx, d, uid, args)
	if err != nil {
		return nil, nil, err
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	txnID, err := db.Forgive(ctx, tx, uid, borrower, argFloat(args, "amount"), catArg, at, argStr(args, "note"), optLendID(args))
	if err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return map[string]any{"forgiven": true, "borrower": borrower, "transaction_id": txnID},
		map[string]any{"kind": "lend_updated", "id": txnID, "title": borrower, "route": "/finance/lends"}, nil
}

// optLendID reads toward_lend_id; absent or 0 = the person's overall total.
func optLendID(args map[string]any) *int64 {
	if id := int64(argInt(args, "toward_lend_id", 0)); id > 0 {
		return &id
	}
	return nil
}

func editAdjustmentTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	id := int64(argInt(args, "transaction_id", 0))
	var amount *float64
	if v, ok := args["amount"]; ok && v != nil {
		a := argFloat(args, "amount")
		amount = &a
	}
	var catID *int64
	if name := strings.TrimSpace(argStr(args, "category_name")); name != "" {
		c := resolveCategoryID(ctx, d, uid, name)
		if c <= 0 {
			return nil, nil, fmt.Errorf("no category named %q", name)
		}
		catID = &c
	}
	var at *time.Time
	if strings.TrimSpace(argStr(args, "date")) != "" {
		v, err := argTxnAt(ctx, d, uid, args)
		if err != nil {
			return nil, nil, err
		}
		at = &v
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	if err := db.EditAdjustment(ctx, tx, uid, id, amount, catID, at); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return map[string]any{"id": id, "updated": true},
		map[string]any{"kind": "lend_updated", "id": id, "route": "/finance/lends"}, nil
}

func setPaymentTowardTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	var settlementID int64
	if err := d.QueryRowContext(ctx, `SELECT id FROM fin_lend_settlements WHERE transaction_id = $1 AND user_id = $2`,
		argInt(args, "transaction_id", 0), uid).Scan(&settlementID); err != nil {
		return nil, nil, fmt.Errorf("that transaction isn't a payment back")
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	lendID := optLendID(args)
	if err := db.SetSettlementLend(ctx, tx, uid, settlementID, lendID); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return map[string]any{"updated": true, "toward_lend_id": lendID},
		map[string]any{"kind": "lend_updated", "id": settlementID, "title": "Payment", "route": "/finance/lends"}, nil
}

func settleLendsTool(ctx context.Context, d *db.DB, uid string, args map[string]any) (any, map[string]any, error) {
	borrower := strings.TrimSpace(argStr(args, "borrower"))
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	if err := db.SettleWith(ctx, tx, uid, borrower, argInt64Slice(args, "transaction_ids"), optLendID(args)); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return map[string]any{"settled": true, "borrower": borrower},
		map[string]any{"kind": "lend_repayment_created", "id": 0, "title": borrower, "route": "/finance/lends"}, nil
}
