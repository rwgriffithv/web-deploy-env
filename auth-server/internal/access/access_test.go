package access

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/token"
)

func TestResolveAccessUserSurfacesStoreErrors(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	user, err := db.InsertUser(context.Background(), store.NewUser{
		Sub: "sub-1", Username: "alice", Name: "Alice", PasswordHash: "salt:hash",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.InsertRefresh(context.Background(), store.NewRefresh{
		Jti: "refresh-1", Sub: user.Sub, FamilyID: "fam-1", TokenHash: "refresh-hash",
		TokenVersion: user.TokenVersion, ExpiresAt: time.Now().Add(time.Hour).Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{SigningSecret: "test-secret"}
	raw, _ := token.CreateAccessToken(
		cfg.SigningSecret,
		token.UserClaims{Sub: user.Sub, Username: user.Username, Name: user.Name, TV: user.TokenVersion},
		300, "fam-1", time.Now(),
	)

	claims, resolved, err := ResolveAccessUser(context.Background(), cfg, db, raw, time.Now())
	if err != nil || claims == nil || resolved == nil {
		t.Fatalf("valid token: claims=%v user=%v err=%v", claims, resolved, err)
	}

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ResolveAccessUser(context.Background(), cfg, db, raw, time.Now()); err == nil {
		t.Fatal("a store failure must be returned, not reported as an invalid token")
	}
}
