package profiles_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/keywords"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/profiles"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/store"
)

const fixtureDir = "../../testdata/kws"

func newCompiler(t *testing.T) *keywords.Compiler {
	t.Helper()
	compiler, err := keywords.NewCompiler(
		filepath.Join(fixtureDir, "bpe.model"),
		filepath.Join(fixtureDir, "tokens.txt"),
	)
	if err != nil {
		t.Fatal(err)
	}
	return compiler
}

func openStore(t *testing.T) *store.Store {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "db", "speech.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func newService(t *testing.T) (*profiles.Service, *store.Store) {
	t.Helper()
	db := openStore(t)
	service, err := profiles.New(db, newCompiler(t))
	if err != nil {
		t.Fatal(err)
	}
	return service, db
}

func validInput() profiles.Input {
	return profiles.Input{
		Label:    "Interrupt",
		Purpose:  "interrupt",
		Match:    "standalone",
		Confirm:  "asr",
		Keywords: []string{"stop", "cancel"},
	}
}

func revision(t *testing.T, db *store.Store, id string) int64 {
	t.Helper()
	stored, err := db.KeywordProfile(context.Background(), id)
	if err != nil || stored == nil {
		t.Fatalf("stored profile = %+v, %v", stored, err)
	}
	return stored.Revision
}

func TestLoadCompilesStoredProfiles(t *testing.T) {
	ctx := context.Background()
	service, db := newService(t)
	if _, err := db.UpsertKeywordProfile(ctx, store.KeywordProfile{
		ID: "interrupt", Label: "Interrupt", Purpose: "interrupt",
		Match: "standalone", Confirm: "asr", Enabled: true,
		Keywords: []string{"stop", "cancel"}, Revision: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := service.Load(ctx, 3.0, 0.1); err != nil {
		t.Fatal(err)
	}
	if invalid := service.Invalid(); len(invalid) != 0 {
		t.Fatalf("invalid = %+v", invalid)
	}
	snapshot, ok := service.Snapshot("interrupt")
	if !ok || snapshot.Profile.ID != "interrupt" || snapshot.Buffer == nil {
		t.Fatalf("snapshot = %+v, %v", snapshot, ok)
	}
	if snapshot.Buffer.String() == "" {
		t.Fatal("compiled buffer is empty")
	}
	list := service.List()
	if len(list) != 1 || list[0].ID != "interrupt" || len(list[0].Keywords) != 2 {
		t.Fatalf("list = %+v", list)
	}
	if got, ok := service.Get("interrupt"); !ok || got.Label != "Interrupt" {
		t.Fatalf("get = %+v, %v", got, ok)
	}
}

func TestLoadRecordsInvalidEnabledProfile(t *testing.T) {
	ctx := context.Background()
	service, db := newService(t)
	// Bypass the management write to simulate a stored profile whose model
	// vocabulary changed underneath it.
	if _, err := db.UpsertKeywordProfile(ctx, store.KeywordProfile{
		ID: "broken", Label: "Broken", Purpose: "command",
		Match: "standalone", Confirm: "none", Enabled: true,
		Keywords: []string{"stop 1"}, Revision: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := service.Load(ctx, 3.0, 0.1); err != nil {
		t.Fatal(err)
	}
	invalid := service.Invalid()
	if len(invalid) != 1 || invalid[0].ID != "broken" || invalid[0].Reason == "" {
		t.Fatalf("invalid = %+v", invalid)
	}
	snapshot, ok := service.Snapshot("broken")
	if !ok || snapshot.Buffer != nil {
		t.Fatalf("snapshot = %+v, %v", snapshot, ok)
	}
}

func TestDisabledProfileStoresWithoutCompiling(t *testing.T) {
	ctx := context.Background()
	service, _ := newService(t)
	disabled := false
	input := validInput()
	input.Enabled = &disabled
	input.Keywords = []string{"stop 1"} // grammar-valid, does not tokenize
	got, err := service.Put(ctx, "broken", input, 3.0, 0.1)
	if err != nil {
		t.Fatalf("put disabled profile: %v", err)
	}
	if got.Enabled {
		t.Fatal("profile is enabled")
	}
	if invalid := service.Invalid(); len(invalid) != 0 {
		t.Fatalf("invalid = %+v", invalid)
	}
	snapshot, ok := service.Snapshot("broken")
	if !ok || snapshot.Profile.Enabled || snapshot.Buffer != nil {
		t.Fatalf("snapshot = %+v, %v", snapshot, ok)
	}
}

func TestPutInvalidLeavesOldSnapshot(t *testing.T) {
	ctx := context.Background()
	service, _ := newService(t)
	if _, err := service.Put(ctx, "interrupt", validInput(), 3.0, 0.1); err != nil {
		t.Fatal(err)
	}
	before, ok := service.Snapshot("interrupt")
	if !ok || before.Buffer == nil {
		t.Fatal("missing initial snapshot")
	}
	first := before.Buffer.String()

	input := validInput()
	input.Keywords = []string{"stop 1"}
	if _, err := service.Put(ctx, "interrupt", input, 3.0, 0.1); !errors.Is(err, keywords.ErrUnknownToken) {
		t.Fatalf("put invalid = %v", err)
	}
	after, ok := service.Snapshot("interrupt")
	if !ok || after.Buffer == nil || after.Buffer.String() != first {
		t.Fatalf("snapshot changed: %+v", after)
	}
	if profile, _ := service.Get("interrupt"); len(profile.Keywords) != 2 {
		t.Fatalf("profile changed: %+v", profile)
	}
}

func TestPutDefaults(t *testing.T) {
	ctx := context.Background()
	service, _ := newService(t)
	input := profiles.Input{Label: "Defaults", Purpose: "wake", Keywords: []string{"hello"}}
	got, err := service.Put(ctx, "wake", input, 3.0, 0.1)
	if err != nil {
		t.Fatal(err)
	}
	if got.Match != "standalone" || got.Confirm != "asr" || !got.Enabled {
		t.Fatalf("defaults = %+v", got)
	}
}

func TestRevisionBumpsOnPutAndRecompile(t *testing.T) {
	ctx := context.Background()
	service, db := newService(t)
	if _, err := service.Put(ctx, "interrupt", validInput(), 3.0, 0.1); err != nil {
		t.Fatal(err)
	}
	if got := revision(t, db, "interrupt"); got != 1 {
		t.Fatalf("revision after first put = %d", got)
	}
	if _, err := service.Put(ctx, "interrupt", validInput(), 3.0, 0.1); err != nil {
		t.Fatal(err)
	}
	if got := revision(t, db, "interrupt"); got != 2 {
		t.Fatalf("revision after second put = %d", got)
	}
	snapshot, _ := service.Snapshot("interrupt")
	before := snapshot.Buffer.Revision()
	beforeString := snapshot.Buffer.String()
	if err := service.Recompile(ctx, 2.0, 0.5); err != nil {
		t.Fatal(err)
	}
	if got := revision(t, db, "interrupt"); got != 3 {
		t.Fatalf("revision after recompile = %d", got)
	}
	after, _ := service.Snapshot("interrupt")
	if after.Buffer.Revision() != before+1 {
		t.Fatalf("buffer revision = %d, want %d", after.Buffer.Revision(), before+1)
	}
	if after.Buffer.String() == beforeString {
		t.Fatal("recompile did not apply the new score/threshold")
	}
}

func TestSnapshotIsPinned(t *testing.T) {
	ctx := context.Background()
	service, _ := newService(t)
	if _, err := service.Put(ctx, "interrupt", validInput(), 3.0, 0.1); err != nil {
		t.Fatal(err)
	}
	pinned, _ := service.Snapshot("interrupt")
	first := pinned.Buffer.String()

	input := validInput()
	input.Keywords = []string{"pause"}
	if _, err := service.Put(ctx, "interrupt", input, 3.0, 0.1); err != nil {
		t.Fatal(err)
	}
	if pinned.Buffer.String() != first {
		t.Fatalf("pinned buffer changed: %q -> %q", first, pinned.Buffer.String())
	}
	fresh, _ := service.Snapshot("interrupt")
	if fresh.Buffer.String() == first {
		t.Fatal("new snapshot reused the old buffer")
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
	if _, err := service.Put(ctx, "off", input, 3.0, 0.1); err != nil {
		t.Fatal(err)
	}
	if service.HasUsable() {
		t.Fatal("disabled profile counts as usable")
	}
	if _, err := service.Put(ctx, "interrupt", validInput(), 3.0, 0.1); err != nil {
		t.Fatal(err)
	}
	if !service.HasUsable() {
		t.Fatal("enabled compiled profile is not usable")
	}
}

func TestListGetDelete(t *testing.T) {
	ctx := context.Background()
	service, _ := newService(t)
	for _, id := range []string{"media", "interrupt"} {
		input := validInput()
		input.Label = id
		if _, err := service.Put(ctx, id, input, 3.0, 0.1); err != nil {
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

func TestRecompileRecordsInvalidWithoutFailing(t *testing.T) {
	ctx := context.Background()
	service, db := newService(t)
	if _, err := db.UpsertKeywordProfile(ctx, store.KeywordProfile{
		ID: "broken", Label: "Broken", Purpose: "command",
		Match: "standalone", Confirm: "none", Enabled: true,
		Keywords: []string{"stop 1"}, Revision: 3,
	}); err != nil {
		t.Fatal(err)
	}
	if err := service.Load(ctx, 3.0, 0.1); err != nil {
		t.Fatal(err)
	}
	if err := service.Recompile(ctx, 2.0, 0.5); err != nil {
		t.Fatal(err)
	}
	if invalid := service.Invalid(); len(invalid) != 1 || invalid[0].ID != "broken" {
		t.Fatalf("invalid = %+v", invalid)
	}
	if got := revision(t, db, "broken"); got != 3 {
		t.Fatalf("invalid profile revision changed: %d", got)
	}

	// Fixing the profile clears the invalid record.
	if _, err := service.Put(ctx, "broken", profiles.Input{
		Label: "Fixed", Purpose: "command", Confirm: "none", Keywords: []string{"stop"},
	}, 2.0, 0.5); err != nil {
		t.Fatal(err)
	}
	if invalid := service.Invalid(); len(invalid) != 0 {
		t.Fatalf("invalid after fix = %+v", invalid)
	}
}

func TestRecompileSkipsDisabledProfiles(t *testing.T) {
	ctx := context.Background()
	service, db := newService(t)
	disabled := false
	input := validInput()
	input.Enabled = &disabled
	if _, err := service.Put(ctx, "off", input, 3.0, 0.1); err != nil {
		t.Fatal(err)
	}
	if err := service.Recompile(ctx, 2.0, 0.5); err != nil {
		t.Fatal(err)
	}
	if got := revision(t, db, "off"); got != 1 {
		t.Fatalf("disabled revision = %d", got)
	}
}
