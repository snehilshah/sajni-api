package mcp

import (
	"context"
	"regexp"
	"testing"

	"sajni/internal/ai"
	"sajni/internal/config"
	"sajni/internal/reminderqueue"
)

func externalTools(t *testing.T) []ai.Tool {
	t.Helper()
	svc, err := ai.NewService(context.Background(), nil, nil, config.AI{GeminiAPIKey: "test", GeminiModel: "m"}, config.Media{}, reminderqueue.Queue{})
	if err != nil {
		t.Fatal(err)
	}
	return svc.ExternalTools()
}

// Every write tool is destructive or additive, never left to a default, and
// the lists name only real tools.
func TestEveryWriteToolIsClassified(t *testing.T) {
	names := map[string]bool{}
	for _, tool := range externalTools(t) {
		names[tool.Name] = true
		if !tool.Mutating {
			if destructiveTools[tool.Name] || additiveTools[tool.Name] {
				t.Errorf("%s reads only but is classified as a write", tool.Name)
			}
			continue
		}
		if destructiveTools[tool.Name] == additiveTools[tool.Name] {
			t.Errorf("%s: put it in exactly one of destructiveTools and additiveTools", tool.Name)
		}
	}
	for _, list := range []map[string]bool{destructiveTools, additiveTools, idempotentTools, openWorldTools} {
		for n := range list {
			if !names[n] {
				t.Errorf("%s is listed but isn't a tool", n)
			}
		}
	}
	for n := range toolTitles {
		if !names[n] {
			t.Errorf("toolTitles names %s, which isn't a tool", n)
		}
	}
}

func TestAnnotationsAreExplicit(t *testing.T) {
	byName := map[string]map[string]any{}
	for _, tool := range externalTools(t) {
		byName[tool.Name] = describe(tool)["annotations"].(map[string]any)
	}
	for name, a := range byName {
		for _, k := range []string{"readOnlyHint", "destructiveHint", "idempotentHint", "openWorldHint"} {
			if _, ok := a[k].(bool); !ok {
				t.Errorf("%s: %s not set", name, k)
			}
		}
	}
	for name, want := range map[string]bool{"delete_task": true, "update_transaction": true, "forgive_lend": true, "create_task": false, "list_tasks": false} {
		if byName[name]["destructiveHint"] != want {
			t.Errorf("%s destructiveHint = %v, want %v", name, byName[name]["destructiveHint"], want)
		}
	}
	if byName["search"]["readOnlyHint"] != true || byName["tmdb_search"]["openWorldHint"] != true {
		t.Error("search should read only; tmdb_search reaches outside")
	}
}

// A description that names a tool names one that exists.
func TestDescriptionsNameRealTools(t *testing.T) {
	tools := externalTools(t)
	names := map[string]bool{"generate_theme": true, "list_themes": true, "activate_theme": true, "reroll_avatar": true}
	props := map[string]bool{"list_name": true} // fields of results, not tools
	for _, tool := range tools {
		names[tool.Name] = true
		for p := range tool.Schema.Properties {
			props[p] = true
		}
	}
	ref := regexp.MustCompile(`\b(?:list|get|create|update|delete|add|log|mark|set)_[a-z_]+[a-z]\b`)
	for _, tool := range tools {
		text := tool.Description
		for _, p := range tool.Schema.Properties {
			text += " " + p.Description
		}
		for _, m := range ref.FindAllString(text, -1) {
			if !names[m] && !props[m] {
				t.Errorf("%s mentions %s, which isn't a tool", tool.Name, m)
			}
		}
	}
}

func TestDateFormats(t *testing.T) {
	var listTasks, finMonth, createReminder map[string]any
	for _, tool := range externalTools(t) {
		switch tool.Name {
		case "list_tasks":
			listTasks = describe(tool)
		case "finance_month":
			finMonth = describe(tool)
		case "create_reminder":
			createReminder = describe(tool)
		}
	}
	prop := func(d map[string]any, k string) map[string]any {
		return d["inputSchema"].(map[string]any)["properties"].(map[string]any)[k].(map[string]any)
	}
	if prop(listTasks, "due_from")["format"] != "date" {
		t.Errorf("due_from: %v", prop(listTasks, "due_from"))
	}
	if prop(finMonth, "month")["pattern"] == nil || prop(finMonth, "month")["format"] != nil {
		t.Errorf("month: %v", prop(finMonth, "month"))
	}
	if f := prop(createReminder, "starts_at")["format"]; f != nil {
		t.Errorf("starts_at is a timestamp, got format %v", f)
	}
	if s := prop(listTasks, "smart"); len(s["enum"].([]string)) < 5 {
		t.Errorf("smart has no enum: %v", s)
	}
}

func TestTrimRequiredWord(t *testing.T) {
	for _, tc := range []struct {
		in   string
		req  bool
		want string
	}{
		{"Required. Task id.", true, "Task id."},
		{"Required. Task id.", false, "Required. Task id."}, // conditional: keep it
		{"Optional ISO date.", false, "ISO date."},
		{"Optional. new title.", false, "New title."},
		{"Optionally a note.", false, "Optionally a note."},
		{"Optional.", false, ""},
		{"Optional ₹ amount.", false, "₹ amount."},
	} {
		if got := trimRequiredWord(tc.in, tc.req); got != tc.want {
			t.Errorf("%q (required %v) = %q, want %q", tc.in, tc.req, got, tc.want)
		}
	}
}
