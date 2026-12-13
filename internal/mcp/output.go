package mcp

// outputSchemas describe the structuredContent a tool returns. Only search
// and fetch declare one: ChatGPT's deep research and company knowledge read
// them as structured results. Every other tool answers in text alone, since
// apps that show the model both copies would pay for each result twice.
var outputSchemas = map[string]map[string]any{
	"search": {
		"type": "object",
		"properties": map[string]any{
			"results": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"id":       map[string]any{"type": "string", "description": "kind:id; pass it to fetch."},
						"title":    map[string]any{"type": "string"},
						"url":      map[string]any{"type": "string", "description": "Where the item opens in Sajni."},
						"type":     map[string]any{"type": "string"},
						"subtitle": map[string]any{"type": "string"},
					},
					"required": []string{"id", "title", "url"},
				},
			},
			"count":    map[string]any{"type": "integer"},
			"has_more": map[string]any{"type": "boolean", "description": "More matched than limit; narrow the query or types."},
			"partial":  map[string]any{"type": "string"},
		},
		"required": []string{"results"},
	},
	"fetch": {
		"type": "object",
		"properties": map[string]any{
			"id":        map[string]any{"type": "string"},
			"title":     map[string]any{"type": "string"},
			"text":      map[string]any{"type": "string", "description": "The item's body."},
			"url":       map[string]any{"type": "string"},
			"metadata":  map[string]any{"type": "object", "description": "Every other field of the item."},
			"truncated": map[string]any{"type": "boolean"},
		},
		"required": []string{"id", "title", "text", "url"},
	},
}
