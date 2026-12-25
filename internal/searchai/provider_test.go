package searchai

import (
	"testing"

	"agy-byom/internal/config"
)

func TestMergeModelCatalogDisablesRenamedModelTools(t *testing.T) {
	existing := []config.ModelConfig{{
		ID:            "rewritten-helium-id",
		Alias:         "rewritten-helium-alias",
		Name:          "Custom Helium",
		Enabled:       true,
		EmulatedTools: []string{"*"},
		SupportsTools: true,
	}}

	merged := MergeModelCatalog(existing, nil)
	if len(merged) != 5 {
		t.Fatalf("expected renamed model plus four catalog entries, got %+v", merged)
	}
	if len(merged[0].EmulatedTools) != 0 || merged[0].SupportsTools {
		t.Fatalf("renamed model kept tool emulation after opt-out: %+v", merged[0])
	}
}

func TestVariantForModelConfigPrefersIDOverDisplayName(t *testing.T) {
	variant := VariantForModelConfig(config.ModelConfig{
		ID:    ModelID + "-helium",
		Alias: ModelAlias + "-helium",
		Name:  "Carbon Research",
	})
	if variant != VariantHelium {
		t.Fatalf("variant = %q, want %q", variant, VariantHelium)
	}
}
