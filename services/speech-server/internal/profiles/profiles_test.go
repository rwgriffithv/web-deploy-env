package profiles_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/phrases"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/profiles"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/store"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/testdb"
)

func openStore(t *testing.T) *store.Store {
	t.Helper()
	db, err := store.Open(context.Background(), store.Options{URL: testdb.DSN(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func newService(t *testing.T) (*profiles.Service, *store.Store) {
	t.Helper()
	db := openStore(t)
	service, err := profiles.New(db)
	if err != nil {
		t.Fatal(err)
	}
	return service, db
}

func validInput() profiles.Input {
	return profiles.Input{
		Label:   "Interrupt",
		Phrases: []string{"stop", "cancel"},
	}
}

func storedProfile(id string, enabled bool, phrases ...string) store.PhraseProfile {
	return store.PhraseProfile{
		ID:      id,
		Label:   "Interrupt",
		Enabled: enabled,
		Phrases: phrases,
	}
}

func TestLoadStoredProfiles(t *testing.T) {
	ctx := context.Background()
	service, db := newService(t)
	if err := db.UpsertPhraseProfile(ctx, storedProfile("interrupt", true, "stop", "cancel")); err != nil {
		t.Fatal(err)
	}
	if err := service.Load(ctx); err != nil {
		t.Fatal(err)
	}
	snapshot, ok := service.Snapshot("interrupt")
	if !ok || snapshot.Profile.ID != "interrupt" || len(snapshot.Profile.Phrases) != 2 {
		t.Fatalf("snapshot = %+v, %v", snapshot, ok)
	}
	list := service.List()
	if len(list) != 1 || list[0].ID != "interrupt" || len(list[0].Phrases) != 2 {
		t.Fatalf("list = %+v", list)
	}
	if got, ok := service.Get("interrupt"); !ok || got.Label != "Interrupt" {
		t.Fatalf("get = %+v, %v", got, ok)
	}
}

func TestLoadFailsClosedForInvalidEnabledProfile(t *testing.T) {
	ctx := context.Background()
	service, db := newService(t)
	if err := db.UpsertPhraseProfile(ctx, storedProfile("broken", true, "stop_now")); err != nil {
		t.Fatal(err)
	}
	err := service.Load(ctx)
	var loadErr *profiles.LoadError
	if !errors.As(err, &loadErr) {
		t.Fatalf("err = %v, want *profiles.LoadError", err)
	}
	if loadErr.ID != "broken" || loadErr.Reason == "" {
		t.Fatalf("load error = %+v", loadErr)
	}
	if strings.Contains(err.Error(), "stop_now") {
		t.Fatalf("load error contains phrase text: %v", err)
	}
	if _, ok := service.Snapshot("broken"); ok {
		t.Fatal("failed load published a snapshot")
	}
}

func TestLoadAllowsInvalidDisabledProfile(t *testing.T) {
	ctx := context.Background()
	service, db := newService(t)
	if err := db.UpsertPhraseProfile(ctx, storedProfile("off", false, "stop_now")); err != nil {
		t.Fatal(err)
	}
	if err := service.Load(ctx); err != nil {
		t.Fatal(err)
	}
	snapshot, ok := service.Snapshot("off")
	if !ok || snapshot.Profile.Enabled {
		t.Fatalf("snapshot = %+v, %v", snapshot, ok)
	}
	if service.HasUsable() {
		t.Fatal("disabled profile counts as usable")
	}
}

func TestPutValidatesAndLeavesOldSnapshot(t *testing.T) {
	ctx := context.Background()
	service, _ := newService(t)
	if _, err := service.Put(ctx, "interrupt", validInput()); err != nil {
		t.Fatal(err)
	}
	before, ok := service.Snapshot("interrupt")
	if !ok {
		t.Fatal("missing initial snapshot")
	}

	input := validInput()
	input.Phrases = []string{"stop_now"}
	if _, err := service.Put(ctx, "interrupt", input); !errors.Is(err, phrases.ErrInvalidProfile) {
		t.Fatalf("put invalid = %v", err)
	}
	after, ok := service.Snapshot("interrupt")
	if !ok || len(after.Profile.Phrases) != 2 || after.Profile.Phrases[0] != before.Profile.Phrases[0] {
		t.Fatalf("snapshot changed: %+v", after)
	}
	if profile, _ := service.Get("interrupt"); len(profile.Phrases) != 2 {
		t.Fatalf("profile changed: %+v", profile)
	}
}

func TestPutDefaultsAndNormalization(t *testing.T) {
	ctx := context.Background()
	service, db := newService(t)
	input := profiles.Input{Label: "  Defaults  ", Phrases: []string{" stop-watch ", "Don’t"}}
	got, err := service.Put(ctx, "wake", input)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Enabled || got.Label != "Defaults" {
		t.Fatalf("defaults = %+v", got)
	}
	if len(got.Phrases) != 2 || got.Phrases[0] != "stop watch" || got.Phrases[1] != "Don't" {
		t.Fatalf("phrases = %+v", got.Phrases)
	}
	stored, err := db.PhraseProfile(ctx, "wake")
	if err != nil || stored == nil || stored.Phrases[0] != "stop watch" {
		t.Fatalf("stored = %+v, %v", stored, err)
	}
}

func TestSnapshotIsPinned(t *testing.T) {
	ctx := context.Background()
	service, _ := newService(t)
	if _, err := service.Put(ctx, "interrupt", validInput()); err != nil {
		t.Fatal(err)
	}
	pinned, _ := service.Snapshot("interrupt")
	first := pinned.Profile.Phrases[0]

	input := validInput()
	input.Phrases = []string{"pause"}
	if _, err := service.Put(ctx, "interrupt", input); err != nil {
		t.Fatal(err)
	}
	if pinned.Profile.Phrases[0] != first {
		t.Fatalf("pinned profile changed: %+v", pinned.Profile)
	}
	fresh, _ := service.Snapshot("interrupt")
	if fresh.Profile.Phrases[0] == first {
		t.Fatal("new snapshot reused the old phrases")
	}
}

func TestHasUsable(t *testing.T) {
	ctx := context.Background()
	service, _ := newService(t)
	if service.HasUsable() {
		t.Fatal("empty service reports a usable profile")
	}
	disabled := false
	input := validInput()
	input.Enabled = &disabled
	if _, err := service.Put(ctx, "off", input); err != nil {
		t.Fatal(err)
	}
	if service.HasUsable() {
		t.Fatal("disabled profile counts as usable")
	}
	if _, err := service.Put(ctx, "interrupt", validInput()); err != nil {
		t.Fatal(err)
	}
	if !service.HasUsable() {
		t.Fatal("enabled profile is not usable")
	}
}

func TestListGetDelete(t *testing.T) {
	ctx := context.Background()
	service, _ := newService(t)
	for _, id := range []string{"media", "interrupt"} {
		input := validInput()
		input.Label = id
		if _, err := service.Put(ctx, id, input); err != nil {
			t.Fatal(err)
		}
	}
	list := service.List()
	if len(list) != 2 || list[0].ID != "interrupt" || list[1].ID != "media" {
		t.Fatalf("list = %+v", list)
	}
	if _, ok := service.Get("missing"); ok {
		t.Fatal("missing profile found")
	}
	deleted, err := service.Delete(ctx, "media")
	if err != nil || !deleted {
		t.Fatalf("delete = %v, %v", deleted, err)
	}
	if _, ok := service.Snapshot("media"); ok {
		t.Fatal("deleted profile still has a snapshot")
	}
	deleted, err = service.Delete(ctx, "media")
	if err != nil || deleted {
		t.Fatalf("second delete = %v, %v", deleted, err)
	}
}

func TestPutRejectsInvalidID(t *testing.T) {
	ctx := context.Background()
	service, _ := newService(t)
	if _, err := service.Put(ctx, "Bad ID", validInput()); !errors.Is(err, phrases.ErrInvalidProfile) {
		t.Fatalf("err = %v, want ErrInvalidProfile", err)
	}
}
