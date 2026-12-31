package httpapi

import (
	"context"
	"strings"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/profiles"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/store"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/testdb"
)

func TestNewRequiresExplicitCapabilityContract(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(context.Background(), store.Options{URL: testdb.DSN(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := config.Config{SettingsSeeds: map[string]string{}}
	policy, err := settings.New(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(policy.Close)
	profileService, err := profiles.New(db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(Deps{
		Config:   cfg,
		Store:    db,
		Settings: policy,
		Profiles: profileService,
	}); err == nil || !strings.Contains(err.Error(), "capability contract") {
		t.Fatalf("New without contract = %v, want capability contract error", err)
	}
}
