package mcp

import (
	"fmt"
	"strings"

	"sajni/internal/ai"
)

// Toolsets are the groups of tools the owner lets each connected app use
// (mcp_grants.toolsets; NULL = every group, as for apps connected before
// groups existed). An app is only told about, and can only call, the
// tools in its groups, so its model reads less text each conversation.
// A few tools are always on: every group needs them.
type toolset struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	About   string `json:"about"`
	Default bool   `json:"default"` // on for a new connection
}

var toolsets = []toolset{
	{"tasks", "Tasks and reminders", "Tasks, lists, plans, reminders, free time", true},
	{"journal", "Journal and memos", "Journal days, memos, on this day", true},
	{"notes", "Notes", "Find, write, edit and move notes", true},
	{"habits", "Habits", "Your habits and check-ins", true},
	{"money", "Money", "Transactions, accounts, budgets, recurring, card bills", true},
	{"lends", "Lends and money owed", "Splits, who owes whom, paying back", false},
	{"investments", "Investments", "RDs, FDs, SIPs", false},
	{"media", "Media and bookmarks", "Movies, shows, books, saved links", false},
	{"projects", "Projects", "Projects, thoughts, comments", false},
	{"events", "Tracked events", "Things you log with values", false},
}

// The in-app tool groups (ai.GroupOf) map onto toolsets; the in-app core
// tools are placed one by one. "" = always on.
var (
	toolsetOfGroup = map[string]string{
		"tasks": "tasks", "reminders": "tasks", "money": "money", "people": "lends", "investments": "investments",
		"library": "media", "notes": "notes", "habits": "habits", "events": "events", "projects": "projects",
	}
	toolsetOfTool = map[string]string{
		"get_current_context": "", "search": "", "fetch": "", "list_insights": "",
		"create_task": "tasks", "update_task": "tasks", "list_tasks": "tasks", "mark_task_done": "tasks",
		"reschedule_task": "tasks", "list_task_lists": "tasks", "find_free_slots": "tasks", "list_plans": "tasks",
		"create_reminder": "tasks", "list_reminders": "tasks",
		"create_journal_entry": "journal", "list_journal_entries": "journal", "get_journal_entry": "journal",
		"create_memo": "journal", "list_recent_memos": "journal", "time_travel": "journal",
		"list_habits": "habits", "log_habit": "habits",
		"create_transaction": "money", "update_transaction": "money", "list_finance_transactions": "money",
		"list_finance_categories": "money", "list_finance_accounts": "money",
		"add_media": "media",
	}
)

// toolsetOf is the toolset a tool belongs to ("" = always on); ok is false
// for a tool no toolset covers (TestEveryExternalToolHasAToolset).
func toolsetOf(tool string) (string, bool) {
	if id, ok := toolsetOfTool[tool]; ok {
		return id, true
	}
	id, ok := toolsetOfGroup[ai.GroupOf(tool)]
	return id, ok
}

func toolsetLabel(id string) string {
	for _, t := range toolsets {
		if t.ID == id {
			return t.Label
		}
	}
	return id
}

// parseToolsets checks ids from a client; it keeps the catalogue's order.
func parseToolsets(ids []string) ([]string, error) {
	want := map[string]bool{}
	for _, id := range ids {
		want[strings.TrimSpace(id)] = true
	}
	out := []string{}
	for _, t := range toolsets {
		if want[t.ID] {
			out = append(out, t.ID)
			delete(want, t.ID)
		}
	}
	for id := range want {
		return nil, fmt.Errorf("unknown group %q", id)
	}
	return out, nil
}

// grantToolsets is the toolsets a grant row allows (nil column = all).
func grantToolsets(stored []string, null bool) []string {
	if null {
		all := make([]string, len(toolsets))
		for i, t := range toolsets {
			all[i] = t.ID
		}
		return all
	}
	return stored
}

func defaultToolsets() []string {
	var out []string
	for _, t := range toolsets {
		if t.Default {
			out = append(out, t.ID)
		}
	}
	return out
}

// allows reports whether who may see and call tool.
func (who *caller) allows(tool string) bool {
	id, _ := toolsetOf(tool)
	return id == "" || who.toolsets == nil || who.toolsets[id]
}
