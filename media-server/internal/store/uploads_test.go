package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func stringPointer(value string) *string { return &value }

func admitSession(
	t *testing.T,
	db *Store,
	uploadID, jti, principal string,
	declared int64,
	maxPrincipal, maxTotal int,
	maxTotalBytes int64,
	now time.Time,
) *UploadSession {
	t.Helper()
	session, err := db.AdmitUploadSession(context.Background(), UploadAdmissionRequest{
		UploadID:             uploadID,
		GrantJTI:             stringPointer(jti),
		Principal:            principal,
		DeclaredBytes:        declared,
		MaxPrincipalSessions: maxPrincipal,
		MaxTotalSessions:     maxTotal,
		MaxTotalBytes:        maxTotalBytes,
		CheckQuota:           maxTotalBytes > 0,
		Expiration:           time.Hour,
		Now:                  now,
	})
	if err != nil {
		t.Fatalf("admit %s: %v", uploadID, err)
	}
	return session
}

func TestUploadSessionAdmissionAndCaps(t *testing.T) {
	db := openTestStore(t)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	first := admitSession(t, db, "upload-1", "jti-1", "user:one", 10, 2, 10, 0, now)
	if first.State != UploadActive || first.BytesReceived != 0 || first.DeclaredBytes != 10 {
		t.Fatalf("first session = %+v", first)
	}
	byJTI, err := db.GetUploadSessionByJTI(context.Background(), "jti-1")
	if err != nil || byJTI == nil || byJTI.UploadID != "upload-1" {
		t.Fatalf("binding = %+v, %v", byJTI, err)
	}
	if missing, err := db.GetUploadSessionByJTI(context.Background(), "missing"); err != nil || missing != nil {
		t.Fatalf("missing binding = %+v, %v", missing, err)
	}
	if missing, err := db.GetUploadSession(context.Background(), "missing"); err != nil || missing != nil {
		t.Fatalf("missing session = %+v, %v", missing, err)
	}

	_, err = db.AdmitUploadSession(context.Background(), UploadAdmissionRequest{
		UploadID: "upload-duplicate", GrantJTI: stringPointer("jti-1"),
		Principal: "user:one", DeclaredBytes: 10,
		MaxPrincipalSessions: 2, MaxTotalSessions: 10, Expiration: time.Hour, Now: now,
	})
	if !errors.Is(err, ErrUploadGrantReused) {
		t.Fatalf("duplicate jti = %v", err)
	}

	admitSession(t, db, "upload-2", "jti-2", "user:one", 10, 2, 10, 0, now)
	_, err = db.AdmitUploadSession(context.Background(), UploadAdmissionRequest{
		UploadID: "upload-3", GrantJTI: stringPointer("jti-3"),
		Principal: "user:one", DeclaredBytes: 10,
		MaxPrincipalSessions: 2, MaxTotalSessions: 10, Expiration: time.Hour, Now: now,
	})
	var limit *ActiveUploadLimitError
	if !errors.As(err, &limit) || limit.Scope != "principal" {
		t.Fatalf("principal cap = %v", err)
	}
	if !limit.EarliestExpiry.Equal(now.Add(time.Hour)) {
		t.Fatalf("earliest expiry = %v", limit.EarliestExpiry)
	}

	// Another subject is independent.
	admitSession(t, db, "upload-4", "jti-4", "user:two", 10, 2, 10, 0, now)

	// The global cap spans profiles and subjects.
	_, err = db.AdmitUploadSession(context.Background(), UploadAdmissionRequest{
		UploadID: "upload-5", GrantJTI: stringPointer("jti-5"),
		Principal: "user:three", DeclaredBytes: 10,
		MaxPrincipalSessions: 2, MaxTotalSessions: 3, Expiration: time.Hour, Now: now,
	})
	if !errors.As(err, &limit) || limit.Scope != "global" {
		t.Fatalf("global cap = %v", err)
	}

	// Internal sessions have a NULL binding and do not collide on the unique
	// grant_jti index.
	for index := 0; index < 2; index++ {
		session, err := db.AdmitUploadSession(context.Background(), UploadAdmissionRequest{
			UploadID: "service-" + string(rune('a'+index)), GrantJTI: nil,
			Principal: "service:management", DeclaredBytes: 0,
			MaxPrincipalSessions: 4, MaxTotalSessions: 20, Expiration: time.Hour, Now: now,
		})
		if err != nil || session.GrantJTI != nil {
			t.Fatalf("service admission %d = %+v, %v", index, session, err)
		}
	}
}

func TestUploadSessionTransitionsAccountingAndRetention(t *testing.T) {
	db := openTestStore(t)
	created := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	session := admitSession(t, db, "upload-1", "jti-1", "user:one", 100, 3, 10, 0, created)

	if err := db.AddUploadBytesReceived(context.Background(), session.UploadID, 25, created.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	current, err := db.GetUploadSession(context.Background(), session.UploadID)
	if err != nil || current.BytesReceived != 25 {
		t.Fatalf("accounting = %+v, %v", current, err)
	}

	terminalAt := created.Add(2 * time.Minute)
	changed, err := db.TransitionActiveUploadSession(
		context.Background(), session.UploadID, UploadCompleted, terminalAt,
	)
	if err != nil || !changed {
		t.Fatalf("complete = %v, %v", changed, err)
	}
	changed, err = db.TransitionActiveUploadSession(
		context.Background(), session.UploadID, UploadFailed, terminalAt.Add(time.Minute),
	)
	if err != nil || changed {
		t.Fatalf("terminal overwrite = %v, %v", changed, err)
	}
	// Byte accounting remains allowed after a terminal transition.
	if err := db.AddUploadBytesReceived(
		context.Background(), session.UploadID, 5, terminalAt.Add(2*time.Minute),
	); err != nil {
		t.Fatal(err)
	}
	current, _ = db.GetUploadSession(context.Background(), session.UploadID)
	if current.State != UploadCompleted || current.BytesReceived != 30 {
		t.Fatalf("terminal session = %+v", current)
	}

	retention := time.Hour
	boundary := terminalAt.Add(2 * time.Minute).Add(retention)
	removed, err := db.CleanupTerminalUploadSessions(context.Background(), retention, boundary)
	if err != nil || removed != 0 {
		t.Fatalf("at boundary removed = %d, %v", removed, err)
	}
	removed, err = db.CleanupTerminalUploadSessions(
		context.Background(), retention, boundary.Add(time.Second),
	)
	if err != nil || removed != 1 {
		t.Fatalf("past boundary removed = %d, %v", removed, err)
	}
	if current, _ := db.GetUploadSession(context.Background(), session.UploadID); current != nil {
		t.Fatal("terminal row should be removed past retention")
	}

	// Active rows are never deleted by retention.
	active := admitSession(t, db, "upload-2", "jti-2", "user:one", 10, 3, 10, 0, created)
	removed, err = db.CleanupTerminalUploadSessions(
		context.Background(), 0, created.Add(24*time.Hour),
	)
	if err != nil || removed != 0 {
		t.Fatalf("active retention removed = %d, %v", removed, err)
	}
	if current, _ := db.GetUploadSession(context.Background(), active.UploadID); current == nil {
		t.Fatal("active row must survive retention")
	}
}

func TestUploadReservationsExcludeExpiredRows(t *testing.T) {
	db := openTestStore(t)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	if _, err := db.InsertBlob(context.Background(), NewBlob{
		ID: testHash, Mime: "image/png", Ext: "png", Size: 100, Kind: KindImage,
	}); err != nil {
		t.Fatal(err)
	}

	// A stale active row no longer qualifies for caps or reservations.
	stale := admitSession(t, db, "stale", "jti-stale", "user:one", 600, 10, 10, 1000,
		now.Add(-2*time.Hour))
	first := admitSession(t, db, "first", "jti-first", "user:one", 600, 10, 10, 1000, now)
	if stale.UploadID == first.UploadID {
		t.Fatal("unexpected session id collision")
	}

	// stored (100) + first reservation (600) + new declared (600) > 1000.
	_, err := db.AdmitUploadSession(context.Background(), UploadAdmissionRequest{
		UploadID: "second", GrantJTI: stringPointer("jti-second"),
		Principal: "user:two", DeclaredBytes: 600,
		MaxPrincipalSessions: 10, MaxTotalSessions: 10, MaxTotalBytes: 1000,
		CheckQuota: true, Expiration: time.Hour, Now: now,
	})
	if !errors.Is(err, ErrStorageQuotaExceeded) {
		t.Fatalf("quota admission = %v", err)
	}

	// Completing the first session releases its own reservation; the stale
	// row was already excluded.
	if _, err := db.TransitionActiveUploadSession(
		context.Background(), first.UploadID, UploadCompleted, now,
	); err != nil {
		t.Fatal(err)
	}
	admitSession(t, db, "second", "jti-second", "user:two", 600, 10, 10, 1000, now)
}

func TestAdmitIngestCompletesSessionAndReleasesReservation(t *testing.T) {
	db := openTestStore(t)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	session := admitSession(t, db, "upload-1", "jti-1", "user:one", 100, 3, 10, 100, now)

	// The session's own reservation is released inside the transaction, so
	// actual additions equal to the declared size fit exactly.
	row, err := db.AdmitIngest(context.Background(), IngestRequest{
		Blob: NewBlob{
			ID: testHash, Mime: "application/pdf", Ext: "pdf", Size: 100, Kind: KindDocument,
		},
		Asset: NewAsset{
			ID: testAsset, BlobID: testHash, OriginalName: "doc.pdf", Visibility: VisibilityPublic,
		},
		MaxTotalBytes:    100,
		SessionID:        session.UploadID,
		UploadExpiration: time.Hour,
		Now:              now,
	})
	if err != nil || row == nil {
		t.Fatalf("ingest admission = %+v, %v", row, err)
	}
	completed, _ := db.GetUploadSession(context.Background(), session.UploadID)
	if completed == nil || completed.State != UploadCompleted {
		t.Fatalf("completed session = %+v", completed)
	}

	// A failed ingest transaction rolls the session CAS back to active.
	second := admitSession(t, db, "upload-2", "jti-2", "user:one", 100, 3, 10, 0, now)
	_, err = db.AdmitIngest(context.Background(), IngestRequest{
		Blob: NewBlob{
			ID:   "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
			Mime: "application/pdf", Ext: "pdf", Size: 10, Kind: KindDocument,
		},
		Asset: NewAsset{
			ID:           "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
			BlobID:       "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
			OriginalName: "other.pdf", Visibility: VisibilityPublic,
		},
		MaxTotalBytes:    50,
		SessionID:        second.UploadID,
		UploadExpiration: time.Hour,
		Now:              now,
	})
	if !errors.Is(err, ErrStorageQuotaExceeded) {
		t.Fatalf("rollback ingest = %v", err)
	}
	active, _ := db.GetUploadSession(context.Background(), second.UploadID)
	if active == nil || active.State != UploadActive {
		t.Fatalf("rollback session = %+v", active)
	}
}

func TestReconcileActiveServiceSessions(t *testing.T) {
	db := openTestStore(t)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	if _, err := db.AdmitUploadSession(context.Background(), UploadAdmissionRequest{
		UploadID: "service-1", GrantJTI: nil, Principal: "service:management",
		DeclaredBytes: 0, MaxPrincipalSessions: 4, MaxTotalSessions: 10,
		Expiration: time.Hour, Now: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AdmitUploadSession(context.Background(), UploadAdmissionRequest{
		UploadID: "service-2", GrantJTI: nil, Principal: "service:management",
		DeclaredBytes: 0, MaxPrincipalSessions: 4, MaxTotalSessions: 10,
		Expiration: time.Hour, Now: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.TransitionActiveUploadSession(
		context.Background(), "service-2", UploadCompleted, now,
	); err != nil {
		t.Fatal(err)
	}
	changed, err := db.ReconcileActiveServiceSessions(context.Background(), "service:management", now)
	if err != nil || changed != 1 {
		t.Fatalf("reconcile = %d, %v", changed, err)
	}
	first, _ := db.GetUploadSession(context.Background(), "service-1")
	second, _ := db.GetUploadSession(context.Background(), "service-2")
	if first == nil || first.State != UploadFailed || second == nil || second.State != UploadCompleted {
		t.Fatalf("reconciled sessions = %+v / %+v", first, second)
	}
}
