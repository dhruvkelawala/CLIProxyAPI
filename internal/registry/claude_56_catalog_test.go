package registry

import (
	"slices"
	"testing"

	"github.com/MoeForge/moego/json"
)

// TestEmbeddedCatalogIncludesClaude56Models checks the built-in catalog that
// ships in the binary, so it holds even when remote catalog updates are off.
func TestEmbeddedCatalogIncludesClaude56Models(t *testing.T) {
	var catalog staticModelsJSON
	if errUnmarshal := json.Unmarshal(embeddedModelsJSON, &catalog); errUnmarshal != nil {
		t.Fatalf("unmarshal embedded models.json: %v", errUnmarshal)
	}
	if errValidate := validateModelsCatalog(&catalog); errValidate != nil {
		t.Fatalf("validate embedded models.json: %v", errValidate)
	}

	wantLevels := []string{"low", "medium", "high", "xhigh", "max"}
	for _, tc := range []struct {
		id          string
		displayName string
	}{
		{id: "claude-opus-5-6", displayName: "Claude Opus 5.6"},
		{id: "claude-sonnet-5-6", displayName: "Claude Sonnet 5.6"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			idx := slices.IndexFunc(catalog.Claude, func(m *ModelInfo) bool { return m != nil && m.ID == tc.id })
			if idx < 0 {
				t.Fatalf("%s missing from embedded claude catalog", tc.id)
			}
			model := catalog.Claude[idx]
			if model.Type != "claude" || model.OwnedBy != "anthropic" || model.DisplayName != tc.displayName {
				t.Fatalf("identity = type %q owner %q name %q", model.Type, model.OwnedBy, model.DisplayName)
			}
			if model.ContextLength != 1000000 || model.MaxCompletionTokens != 128000 {
				t.Fatalf("limits = context %d max completion %d, want 1000000/128000", model.ContextLength, model.MaxCompletionTokens)
			}
			if model.NativeCapabilities == nil || model.NativeCapabilities.WebSearch == nil || !*model.NativeCapabilities.WebSearch {
				t.Fatalf("native_capabilities.web_search not true: %#v", model.NativeCapabilities)
			}
			if model.Thinking == nil {
				t.Fatal("thinking metadata missing")
			}
			if model.Thinking.ZeroAllowed || !model.Thinking.DynamicAllowed || !slices.Equal(model.Thinking.Levels, wantLevels) {
				t.Fatalf("thinking = %#v, want levels %v, dynamic only", model.Thinking, wantLevels)
			}
			if !slices.Equal(model.SupportedInputModalities, []string{"text", "image"}) {
				t.Fatalf("input modalities = %v, want [text image]", model.SupportedInputModalities)
			}
		})
	}
}
