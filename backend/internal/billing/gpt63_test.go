package billing

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/sharesub/sharesub/backend/internal/domain"
	"github.com/sharesub/sharesub/backend/migrations"
)

func TestGPT63AstraPrices(t *testing.T) {
	config := EmbeddedPricingConfig()
	for _, test := range []struct {
		name                                    string
		input, text, image, read, write, output int64
	}{
		{"short", 100_000, 480_000, 80_000, 8_000, 100_000, 400_000},
		{"boundary", 272_000, 1_856_000, 80_000, 8_000, 100_000, 400_000},
		{"above_boundary", 272_001, 3_712_016, 160_000, 16_000, 200_000, 600_000},
	} {
		for _, tier := range []struct {
			name   string
			factor int64
		}{{"standard", 1}, {"priority", 2}, {"fast", 2}} {
			t.Run(test.name+"/"+tier.name, func(t *testing.T) {
				usage := domain.TokenUsage{InputTokens: test.input, ImageInputTokens: 10_000, CachedTokens: 20_000, CacheCreationTokens: 10_000, OutputTokens: 10_000}
				want := domain.CostBreakdown{InputMicros: test.text * tier.factor, ImageInputMicros: test.image * tier.factor, CacheReadMicros: test.read * tier.factor, CacheCreationMicros: test.write * tier.factor, OutputMicros: test.output * tier.factor, TotalMicros: (test.text + test.image + test.read + test.write + test.output) * tier.factor}
				got, err := VersionedCost(config, "gpt-6.3-astra", tier.name, []domain.GatewayBillingSegment{{TokenUsage: usage}})
				if err != nil || got != want {
					t.Errorf("versioned cost=%+v err=%v want=%+v", got, err, want)
				}
				if got := AccountCost("gpt-6.3-astra", tier.name, usage, 0); got != want {
					t.Errorf("embedded cost=%+v want=%+v", got, want)
				}
			})
		}
	}
	for _, name := range []string{"gpt-6.3-sol", "gpt-6.3-astral", "gpt-6.3-astra-preview"} {
		if _, ok := ConfigModel(config, name); ok {
			t.Fatalf("unexpected price for %s", name)
		}
	}
}

func TestGPT63PricingMigrationMatchesCatalog(t *testing.T) {
	body, err := migrations.Files.ReadFile("042_gpt63_astra_pricing.sql")
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(string(body), "$models$")
	if len(parts) != 3 {
		t.Fatal("missing model prices")
	}
	var models []domain.ModelPrice
	if err := json.Unmarshal([]byte(parts[1]), &models); err != nil {
		t.Fatal(err)
	}
	if len(models) != 1 || models[0].Model != "gpt-6.3-astra" {
		t.Fatalf("unexpected additions: %+v", models)
	}
	want, ok := ConfigModel(EmbeddedPricingConfig(), "gpt-6.3-astra")
	if !ok || !reflect.DeepEqual(models[0], want) {
		t.Fatalf("migration=%+v catalog=%+v", models[0], want)
	}
}
