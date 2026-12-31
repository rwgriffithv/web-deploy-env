package httpapi

import (
	"context"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"
)

func TestGcBeginAndCompleteRun(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	now := e.clock.Unix()
	row, err := e.server.db.BeginGcRun(ctx, "test-gc-run", store.GcTriggerManual, now)
	if err != nil {
		t.Fatal(err)
	}
	if row.RunID == "" || row.State == "" {
		t.Fatalf("begin run = %+v", row)
	}
	if err := e.server.db.UpdateGcRunProgress(ctx, "test-gc-run", store.GcResult{EmailJobsPurged: 1}, now); err != nil {
		t.Fatal(err)
	}
	latest, err := e.server.db.GetGcRun(ctx)
	if err != nil || latest == nil || latest.RunID != "test-gc-run" {
		t.Fatalf("latest gc run = %+v, %v", latest, err)
	}
	_ = time.Second
}
