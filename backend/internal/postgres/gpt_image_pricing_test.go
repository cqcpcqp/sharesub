package postgres

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/sharesub/sharesub/backend/internal/billing"
	"github.com/sharesub/sharesub/backend/internal/domain"
	"github.com/sharesub/sharesub/backend/migrations"
)

func TestGPTImagePricingMigrationPreservesPublishedPrices(t *testing.T) {
	store := membershipTestStore(t)
	ctx := context.Background()
	current := func() domain.PricingVersion {
		t.Helper()
		id, err := store.CurrentPricingID(ctx)
		if err != nil {
			t.Fatal(err)
		}
		version, err := store.PricingVersion(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return version
	}
	version := current()
	names := []string{"gpt-image-2.5-flare", "gpt-image-2.5-sunburst", "gpt-image-2.5-flare-2026-09-08", "gpt-image-2.5-sunburst-2026-09-08", "gpt-image-2.6-flare", "gpt-image-2.6-sunburst"}
	catalog := billing.EmbeddedPricingConfig()
	for _, name := range names {
		got, ok := billing.ConfigModel(version.Config, name)
		want, found := billing.ConfigModel(catalog, name)
		if !ok || !found || got != want {
			t.Fatalf("fresh install: %s got %+v want %+v", name, got, want)
		}
	}

	// Simulate a partial install with a custom Flare rate and custom image tiers.
	config := version.Config
	config.Image1KMicros = 98765
	config.Models = slices.DeleteFunc(config.Models, func(m domain.ModelPrice) bool { return slices.Contains(names[1:], m.Model) })
	for i := range config.Models {
		if config.Models[i].Model == names[0] {
			config.Models[i].Standard.ImageOutput = 7654321
		}
	}
	if _, err := store.pool.Exec(ctx, `UPDATE pricing_versions SET config=$1 WHERE id=$2`, config, version.ID); err != nil {
		t.Fatal(err)
	}
	body, err := migrations.Files.ReadFile("043_gpt_image_25_26_pricing.sql")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := store.pool.Exec(ctx, string(body)); err != nil {
			t.Fatal(err)
		}
	}
	next := current()
	if next.ID != version.ID+1 || len(next.Config.Models) != len(config.Models)+len(names)-1 {
		t.Fatalf("unexpected pricing publication %d -> %d", version.ID, next.ID)
	}
	old, err := store.PricingVersion(ctx, version.ID)
	if err != nil || !reflect.DeepEqual(config, old.Config) {
		t.Fatalf("historical config changed: %v", err)
	}
	for _, name := range names[1:] {
		got, ok := billing.ConfigModel(next.Config, name)
		want, _ := billing.ConfigModel(catalog, name)
		if !ok || got != want {
			t.Fatalf("upgrade: %s got %+v want %+v", name, got, want)
		}
	}
	next.Config.Models = next.Config.Models[:len(config.Models)]
	if !reflect.DeepEqual(config, next.Config) {
		t.Fatal("changed existing configuration")
	}
}
