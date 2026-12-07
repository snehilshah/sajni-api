package mcp

// Tool annotations (MCP ToolAnnotations) tell an app how careful to be with
// a tool: ChatGPT and Claude ask before running destructive tools, and
// ChatGPT's app review wants readOnlyHint, destructiveHint and openWorldHint
// set, and set right, on every tool.
//
// Every write tool is placed in exactly one of destructiveTools and
// additiveTools (TestEveryWriteToolIsClassified), so a new one can't slip
// through as "not destructive" by default.
//
// Destructive: it deletes, or overwrites something the user can't simply
// flip back from what they see: text, amounts, dates of record, or which
// debt a payment counts toward. Additive: it only adds, or flips a state the
// user can flip back (done, starred, pinned, scratched, snoozed, skipped).

var destructiveTools = set(
	// deletes
	"delete_task", "delete_event", "delete_event_variable", "delete_event_entry", "delete_thought_comment",
	"delete_transaction", "delete_plan", "delete_reminder", "delete_reminder_history",
	// overwrites
	"update_task", "update_event", "update_event_variable", "update_event_entry", "update_bookmark",
	"update_thought_comment", "update_transaction", "update_finance_account", "update_investment",
	"update_note", "update_reminder", "update_slate", "save_plan", "edit_adjustment",
	"create_journal_entry", // mode='replace' overwrites the day
	// money: changes what existing transactions mean
	"move_transactions_to_slate", "mark_paid_for", "set_split_share", "forgive_lend", "settle_lends",
	"set_payment_toward", "borrow", "pay_back", "net_off", "undo_owed", "unlink_biller_payment",
	"dismiss_recurring_suggestion", // hidden for good
)

var additiveTools = set(
	"create_task", "create_task_list", "add_task_reminder", "set_task_important", "block_task", "mark_task_done",
	"reschedule_task", "scratch_task", "skip_task_occurrence", "add_task_to_plan",
	"create_habit", "log_habit",
	"create_event", "add_event_variable", "log_event",
	"create_memo", "create_note", "create_folder", "append_to_note", "pin_note", "pin_folder",
	"add_media", "create_bookmark",
	"create_biller", "pay_biller", "mark_biller_done",
	"create_thinking_project", "add_thought", "comment_on_thought", "set_thought_state",
	"create_transaction", "create_finance_account", "create_investment", "set_investment_auto_debit",
	"create_slate", "create_budget", "set_capture_tracking", "lend_before_sajni",
	"create_reminder", "snooze_reminder", "skip_reminder_occurrence",
)

// idempotentTools: calling one again with the same arguments changes
// nothing more. Read-only tools are idempotent too.
var idempotentTools = set(
	"delete_task", "delete_event", "delete_event_variable", "delete_event_entry", "delete_thought_comment",
	"delete_transaction", "delete_plan", "delete_reminder", "delete_reminder_history",
	"update_task", "update_event", "update_event_variable", "update_event_entry", "update_bookmark",
	"update_thought_comment", "update_transaction", "update_finance_account", "update_investment",
	"update_note", "update_reminder", "update_slate", "edit_adjustment",
	"set_task_important", "block_task", "mark_task_done", "reschedule_task", "scratch_task",
	"pin_note", "pin_folder", "set_thought_state", "set_investment_auto_debit", "set_capture_tracking",
	"set_split_share", "set_payment_toward", "move_transactions_to_slate", "dismiss_recurring_suggestion",
)

// openWorldTools reach outside Sajni.
var openWorldTools = set("tmdb_search")

// toolTitles replace the title made from the name where that reads badly.
var toolTitles = map[string]string{
	"tmdb_search":         "Search TMDB",
	"fetch":               "Read an item",
	"search":              "Search Sajni",
	"lend_before_sajni":   "Record an old lend",
	"get_current_context": "Today and counts",
	"net_off":             "Net off debts",
}

func set(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// annotations for one tool.
func annotations(name, title string, mutating bool) map[string]any {
	return map[string]any{
		"title":           title,
		"readOnlyHint":    !mutating,
		"destructiveHint": mutating && destructiveTools[name],
		"idempotentHint":  !mutating || idempotentTools[name],
		"openWorldHint":   openWorldTools[name],
	}
}
