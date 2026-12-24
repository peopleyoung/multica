package datasettools

import (
	"encoding/json"
	"testing"
)

func TestCatalogHasUniqueNamesAndValidSchemas(t *testing.T) {
	tools := All()
	if len(tools) == 0 {
		t.Fatal("tool catalog is empty")
	}

	seen := make(map[string]struct{}, len(tools))
	for _, tool := range tools {
		if tool.Name == "" {
			t.Fatal("tool has no name")
		}
		if _, exists := seen[tool.Name]; exists {
			t.Fatalf("duplicate tool name %q", tool.Name)
		}
		seen[tool.Name] = struct{}{}

		var schema map[string]any
		if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
			t.Errorf("tool %q has invalid JSON schema: %v", tool.Name, err)
		}
		if SchemaDigest(tool.InputSchema) == "" {
			t.Errorf("tool %q has no schema digest", tool.Name)
		}
	}
}

func TestProviderDigestIncludesToolSchemas(t *testing.T) {
	original := tools[0].InputSchema
	defer func() { tools[0].InputSchema = original }()

	before := ProviderDigest()
	tools[0].InputSchema = json.RawMessage(`{"type":"object","additionalProperties":true}`)
	if after := ProviderDigest(); after == before {
		t.Fatal("provider digest did not change when a tool schema changed")
	}
}
