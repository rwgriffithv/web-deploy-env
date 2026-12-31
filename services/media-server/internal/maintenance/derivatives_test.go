package maintenance

import (
	"context"
	"testing"
	"time"
)

func TestReconcileKeepsReferencedTokenDerivativeAndRemovesOrphans(t *testing.T) {
	deps := newDeps(t)
	_, posterRel := insertVideoBlob(t, deps, hash)
	old := time.Now().Add(-48 * time.Hour)
	posterAbs := writeDurableFile(t, deps, posterRel, old)

	orphanRel := originalRel(t, deps, freshHash, "png")
	orphanAbs := writeDurableFile(t, deps, orphanRel, old)
	_, orphanDerivativeRel := derivativePaths(t, deps, spareHash, "poster", "webp", pathToken)
	orphanDerivativeAbs := writeDurableFile(t, deps, orphanDerivativeRel, old)

	result, err := RunGC(context.Background(), deps)
	if err != nil {
		t.Fatal(err)
	}
	if result.RemovedOrphanFiles != 2 || result.FailedFiles != 0 {
		t.Fatalf("result = %+v", result)
	}
	if !deps.Storage.Exists(posterAbs) {
		t.Fatal("ready poster token file must survive reconcile")
	}
	for _, path := range []string{orphanAbs, orphanDerivativeAbs} {
		if deps.Storage.Exists(path) {
			t.Fatalf("orphan token file survived: %s", path)
		}
	}
}

func TestDiagnoseMissingDerivativeMarksFailed(t *testing.T) {
	deps := newDeps(t)
	insertVideoBlob(t, deps, hash)

	result, err := RunGC(context.Background(), deps)
	if err != nil {
		t.Fatal(err)
	}
	if result.MissingFiles != 1 {
		t.Fatalf("missing files = %d, result = %+v", result.MissingFiles, result)
	}
	row, err := deps.DB.GetDerivative(context.Background(), hash, "poster", "jpg")
	if err != nil || row == nil || row.Status != "failed" ||
		row.LastError == nil || *row.LastError != "missing file" {
		t.Fatalf("poster row = %+v, %v", row, err)
	}
	if blob, _ := deps.DB.GetBlob(context.Background(), hash); blob == nil {
		t.Fatal("diagnostics must not delete blob metadata")
	}
}

func TestPurgeEnqueuesAndDrainsOriginalAndDerivativeDeletion(t *testing.T) {
	deps := newDeps(t)
	originalRelPath, posterRel := insertVideoBlob(t, deps, hash)
	originalAbs := writeDurableFile(t, deps, originalRelPath, time.Now())
	posterAbs := writeDurableFile(t, deps, posterRel, time.Now())

	if _, err := deps.DB.DeleteUnreferencedAsset(context.Background(), assetID); err != nil {
		t.Fatal(err)
	}
	items, err := deps.DB.ListDueFileDeletions(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("outbox = %+v, want original and ready derivative rows", items)
	}
	kinds := map[string]bool{}
	for _, item := range items {
		kinds[item.Kind] = true
	}
	if !kinds["original"] || !kinds["derivative"] {
		t.Fatalf("outbox kinds = %+v", kinds)
	}
	ageFileDeletions(t, deps)
	removed, failed, err := DrainFileDeletions(context.Background(), deps, "")
	if err != nil || removed != 2 || failed != 0 {
		t.Fatalf("drain = %d/%d, %v", removed, failed, err)
	}
	if deps.Storage.Exists(originalAbs) || deps.Storage.Exists(posterAbs) {
		t.Fatal("ready derivative and original files must be unlinked")
	}
	if pending, _ := deps.DB.CountFileDeletions(context.Background()); pending != 0 {
		t.Fatal("outbox rows should be completed")
	}
}
