package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func stringPointer(value string) *string { return &value }

func uploadAdmission(uploadID, idempotencyKey, principal string, declared int64) UploadAdmissionRequest {
	return UploadAdmissionRequest{
		UploadID:             uploadID,
		IdempotencyKey:       idempotencyKey,
		GrantJTI:             stringPointer(idempotencyKey),
		Principal:            principal,
		CapabilityIssuer:     "media-issuer",
		CapabilitySubject:    "subject:" + principal,
		DeclaredBytes:        declared,
		Filename:             uploadID + ".bin",
		Visibility:           VisibilityPublic,
		Kind:                 KindImage,
		ChunkSize:            4,
		SessionTTL:           time.Hour,
		FinishMaxDuration:    30 * time.Minute,
		CapabilityExpiresAt:  time.Now().UTC().Add(2 * time.Hour),
		MaxPrincipalSessions: 10,
		MaxTotalSessions:     100,
	}
}

func admitSession(
	t *testing.T,
	db *Store,
	uploadID, idempotencyKey, principal string,
	declared int64,
	maxPrincipal, maxTotal int,
	maxTotalBytes int64,
) *UploadSession {
	t.Helper()
	request := uploadAdmission(uploadID, idempotencyKey, principal, declared)
	request.MaxPrincipalSessions = maxPrincipal
	request.MaxTotalSessions = maxTotal
	request.MaxTotalBytes = maxTotalBytes
	request.CheckQuota = maxTotalBytes > 0
	session, created, err := db.AdmitUploadSession(context.Background(), request)
	if err != nil {
		t.Fatalf("admit %s: %v", uploadID, err)
	}
	if !created {
		t.Fatalf("admit %s did not create a new session", uploadID)
	}
	return session
}

func fullUploadForFinish(
	t *testing.T,
	db *Store,
	uploadID, idempotencyKey, principal string,
	declared int64,
) *UploadSession {
	t.Helper()
	session := admitSession(t, db, uploadID, idempotencyKey, principal, declared, 10, 100, 0)
	token, _, err := db.AcquireAppendLease(context.Background(), uploadID, testHolder(), time.Minute)
	if err != nil {
		t.Fatalf("acquire append lease %s: %v", uploadID, err)
	}
	var offset int64
	for offset < declared {
		length := declared - offset
		if length > session.ChunkSize {
			length = session.ChunkSize
		}
		sha := strings.Repeat("a", 64)
		name := uploadID + "-chunk-" + string(rune('a'+offset))
		if _, err := db.RecordUploadChunk(
			context.Background(), uploadID, token, offset, length, sha, name,
		); err != nil {
			t.Fatalf("record chunk %s at %d: %v", uploadID, offset, err)
		}
		offset += length
	}
	if err := db.ReleaseUploadLease(context.Background(), uploadID, token, "append"); err != nil {
		t.Fatalf("release append lease %s: %v", uploadID, err)
	}
	return session
}

func TestUploadSessionAdmissionIdempotencyCapsAndTTL(t *testing.T) {
	db := openTestStore(t)
	ctx := context.Background()
	request := uploadAdmission("upload-1", "idem-1", "user:one", 10)
	request.MaxPrincipalSessions = 2
	request.MaxTotalSessions = 3

	first, created, err := db.AdmitUploadSession(ctx, request)
	if err != nil || !created {
		t.Fatalf("first admit = %+v, created=%v err=%v", first, created, err)
	}
	if first.UploadID != "upload-1" || first.IdempotencyKey != "idem-1" ||
		first.State != UploadActive || first.BytesReceived != 0 || first.DeclaredBytes != 10 ||
		first.Principal != "user:one" || first.CapabilityIssuer != "media-issuer" ||
		first.CapabilitySubject != "subject:user:one" || first.GrantJTI == nil ||
		*first.GrantJTI != "idem-1" || first.ChunkSize != 4 ||
		first.ExpiresAt == "" || first.CapabilityExpiresAt == "" || first.Lapsed {
		t.Fatalf("first session = %+v", first)
	}

	// Identical binding with a different proposed upload id returns the existing row.
	retry := request
	retry.UploadID = "upload-other"
	same, created, err := db.AdmitUploadSession(ctx, retry)
	if err != nil || created || same == nil || same.UploadID != "upload-1" {
		t.Fatalf("idempotent retry = %+v, created=%v err=%v", same, created, err)
	}
	if other, _ := db.GetUploadSession(ctx, "upload-other"); other != nil {
		t.Fatal("idempotent retry inserted a second session")
	}
	for name, mutate := range map[string]func(*UploadAdmissionRequest){
		"declared":   func(r *UploadAdmissionRequest) { r.DeclaredBytes = 11 },
		"filename":   func(r *UploadAdmissionRequest) { r.Filename = "other.bin" },
		"visibility": func(r *UploadAdmissionRequest) { r.Visibility = VisibilityPrivate },
		"kind":       func(r *UploadAdmissionRequest) { r.Kind = KindVideo },
		"principal":  func(r *UploadAdmissionRequest) { r.Principal = "user:other" },
	} {
		t.Run("conflict-"+name, func(t *testing.T) {
			conflicting := request
			conflicting.UploadID = "upload-conflict-" + name
			mutate(&conflicting)
			if _, _, err := db.AdmitUploadSession(ctx, conflicting); !errors.Is(err, ErrUploadClaimMismatch) {
				t.Fatalf("conflict error = %v, want ErrUploadClaimMismatch", err)
			}
		})
	}

	// A capability shorter than session TTL + finish budget + 5 min retry window fails closed.
	shortCapability := uploadAdmission("upload-short", "idem-short", "user:one", 10)
	shortCapability.CapabilityExpiresAt = time.Now().UTC().Add(30 * time.Minute)
	if _, _, err := db.AdmitUploadSession(ctx, shortCapability); !errors.Is(err, ErrCapabilityTTLTooShort) {
		t.Fatalf("short capability error = %v, want ErrCapabilityTTLTooShort", err)
	}
	if row, _ := db.GetUploadSession(ctx, "upload-short"); row != nil {
		t.Fatal("short capability must not insert a session")
	}

	invalid := request
	invalid.UploadID = "upload-invalid"
	invalid.IdempotencyKey = ""
	if _, _, err := db.AdmitUploadSession(ctx, invalid); err == nil {
		t.Fatal("empty idempotency key must be rejected")
	}
	invalid = request
	invalid.UploadID = "upload-invalid"
	invalid.DeclaredBytes = 0
	if _, _, err := db.AdmitUploadSession(ctx, invalid); err == nil {
		t.Fatal("zero declared bytes must be rejected")
	}

	secondRequest := uploadAdmission("upload-2", "idem-2", "user:one", 10)
	secondRequest.MaxPrincipalSessions = 2
	secondRequest.MaxTotalSessions = 3
	if _, created, err := db.AdmitUploadSession(ctx, secondRequest); err != nil || !created {
		t.Fatalf("second admit created=%v err=%v", created, err)
	}
	thirdRequest := uploadAdmission("upload-3", "idem-3", "user:one", 10)
	thirdRequest.MaxPrincipalSessions = 2
	thirdRequest.MaxTotalSessions = 3
	_, _, err = db.AdmitUploadSession(ctx, thirdRequest)
	var limit *ActiveUploadLimitError
	if !errors.As(err, &limit) || limit.Scope != "principal" || limit.RetryAfterSeconds < 1 {
		t.Fatalf("principal cap = %v", err)
	}

	// Another subject is independent, then the global cap applies.
	fourthRequest := uploadAdmission("upload-4", "idem-4", "user:two", 10)
	fourthRequest.MaxPrincipalSessions = 2
	fourthRequest.MaxTotalSessions = 3
	if _, created, err := db.AdmitUploadSession(ctx, fourthRequest); err != nil || !created {
		t.Fatalf("fourth admit created=%v err=%v", created, err)
	}
	fifthRequest := uploadAdmission("upload-5", "idem-5", "user:three", 10)
	fifthRequest.MaxPrincipalSessions = 2
	fifthRequest.MaxTotalSessions = 3
	_, _, err = db.AdmitUploadSession(ctx, fifthRequest)
	if !errors.As(err, &limit) || limit.Scope != "global" || limit.RetryAfterSeconds < 1 {
		t.Fatalf("global cap = %v", err)
	}

	// Terminal rows stop counting against caps, but their idempotency key remains bound.
	if aborted, err := db.AbortUploadSession(ctx, "upload-2"); err != nil || aborted.State != UploadAborted {
		t.Fatalf("abort upload-2 = %+v, %v", aborted, err)
	}
	retryAborted := secondRequest
	retryAborted.UploadID = "upload-2-retry"
	retried, created, err := db.AdmitUploadSession(ctx, retryAborted)
	if err != nil || created || retried.UploadID != "upload-2" || retried.State != UploadAborted {
		t.Fatalf("retry aborted binding = %+v, created=%v err=%v", retried, created, err)
	}
	sixthRequest := uploadAdmission("upload-6", "idem-6", "user:one", 10)
	sixthRequest.MaxPrincipalSessions = 2
	sixthRequest.MaxTotalSessions = 3
	if _, created, err := db.AdmitUploadSession(ctx, sixthRequest); err != nil || !created {
		t.Fatalf("sixth admit after terminal created=%v err=%v", created, err)
	}

	// Lapsed active rows no longer count against admission caps.
	if _, err := db.db.Exec(
		`UPDATE upload_sessions SET expires_at = clock_timestamp() - interval '1 minute' WHERE upload_id = 'upload-1'`,
	); err != nil {
		t.Fatal(err)
	}
	lapsed, err := db.GetUploadSession(ctx, "upload-1")
	if err != nil || lapsed == nil || !lapsed.Lapsed {
		t.Fatalf("lapsed session = %+v, %v", lapsed, err)
	}
	seventhRequest := uploadAdmission("upload-7", "idem-7", "user:one", 10)
	seventhRequest.MaxPrincipalSessions = 2
	seventhRequest.MaxTotalSessions = 3
	if _, created, err := db.AdmitUploadSession(ctx, seventhRequest); err != nil || !created {
		t.Fatalf("seventh admit after lapse created=%v err=%v", created, err)
	}

	// Service-principal sessions have no grant JTI but still require a non-null key.
	service := uploadAdmission("service-a", "svc-key-a", "service:management", 10)
	service.GrantJTI = nil
	serviceRequest, created, err := db.AdmitUploadSession(ctx, service)
	if err != nil || !created || serviceRequest.GrantJTI != nil ||
		serviceRequest.IdempotencyKey != "svc-key-a" {
		t.Fatalf("service admit = %+v, created=%v err=%v", serviceRequest, created, err)
	}
}

func TestUploadSessionAdmissionQuotaAndExpiredReservations(t *testing.T) {
	db := openTestStore(t)
	ctx := context.Background()
	if _, err := db.InsertBlob(ctx, NewBlob{
		ID: testHash, Mime: "image/png", Ext: "png", Size: 100, Kind: KindImage,
		OriginalPath: "originals/" + testHash + ".token.png",
	}); err != nil {
		t.Fatal(err)
	}

	// A stale active row no longer qualifies for quota reservations.
	admitSession(t, db, "stale", "idem-stale", "user:one", 600, 10, 10, 1000)
	if _, err := db.db.Exec(
		`UPDATE upload_sessions SET expires_at = clock_timestamp() - interval '2 hours' WHERE upload_id = 'stale'`,
	); err != nil {
		t.Fatal(err)
	}
	firstRequest := uploadAdmission("first", "idem-first", "user:one", 600)
	firstRequest.MaxTotalBytes = 1000
	firstRequest.CheckQuota = true
	first, created, err := db.AdmitUploadSession(ctx, firstRequest)
	if err != nil || !created || first.UploadID != "first" {
		t.Fatalf("first admitted = %+v, created=%v err=%v", first, created, err)
	}

	// stored (100) + live reservation (600) + new declared (600) > 1000.
	secondRequest := uploadAdmission("second", "idem-second", "user:two", 600)
	secondRequest.MaxTotalBytes = 1000
	secondRequest.CheckQuota = true
	if _, _, err := db.AdmitUploadSession(ctx, secondRequest); !errors.Is(err, ErrStorageQuotaExceeded) {
		t.Fatalf("quota admission = %v, want ErrStorageQuotaExceeded", err)
	}

	// Terminalizing the first session releases its reservation.
	if _, err := db.AbortUploadSession(ctx, first.UploadID); err != nil {
		t.Fatal(err)
	}
	second, created, err := db.AdmitUploadSession(ctx, secondRequest)
	if err != nil || !created || second.UploadID != "second" {
		t.Fatalf("second admitted = %+v, created=%v err=%v", second, created, err)
	}
}

func TestAdmitIngestCompletesSessionAndReleasesReservation(t *testing.T) {
	db := openTestStore(t)
	ctx := context.Background()
	fullUploadForFinish(t, db, "upload-1", "idem-1", "user:one", 100)

	started, startToken, err := db.StartUploadFinishing(ctx, "upload-1", testHolder())
	if err != nil || started == nil || started.State != UploadFinishing || startToken == "" {
		t.Fatalf("start finish = %+v token=%q err=%v", started, startToken, err)
	}
	_, token, err := db.ClaimFinishLease(ctx, "upload-1", testHolder(), time.Minute, time.Hour)
	if err != nil || token == "" {
		t.Fatalf("claim finish lease = token %q err %v", token, err)
	}

	row, err := db.AdmitIngest(ctx, IngestRequest{
		Blob: NewBlob{
			ID: testHash, Mime: "application/pdf", Ext: "pdf", Size: 100, Kind: KindDocument,
			OriginalPath: "originals/" + testHash + ".token.pdf",
		},
		Asset: NewAsset{
			ID: testAsset, BlobID: testHash, OriginalName: "doc.pdf", Visibility: VisibilityPublic,
		},
		MaxTotalBytes: 100,
		Finish:        &UploadFinish{UploadID: "upload-1", ClaimToken: token},
	})
	if err != nil || row == nil || row.ID != testAsset {
		t.Fatalf("ingest admission = %+v, %v", row, err)
	}
	completed, _ := db.GetUploadSession(ctx, "upload-1")
	if completed == nil || completed.State != UploadCompleted ||
		completed.CompletedAssetID == nil || *completed.CompletedAssetID != testAsset ||
		completed.FinishingAt != nil {
		t.Fatalf("completed session = %+v", completed)
	}
	if lease, err := db.GetUploadLease(ctx, "upload-1"); err != nil || lease != nil {
		t.Fatalf("finish lease after completion = %+v, %v", lease, err)
	}

	// A failed ingest transaction rolls back metadata, session state, and lease removal.
	fullUploadForFinish(t, db, "upload-2", "idem-2", "user:one", 100)
	if _, _, err := db.StartUploadFinishing(ctx, "upload-2", testHolder()); err != nil {
		t.Fatal(err)
	}
	_, token2, err := db.ClaimFinishLease(ctx, "upload-2", testHolder(), time.Minute, time.Hour)
	if err != nil || token2 == "" {
		t.Fatalf("claim second finish lease = token %q err %v", token2, err)
	}
	failedHash := "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	failedAsset := "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	_, err = db.AdmitIngest(ctx, IngestRequest{
		Blob: NewBlob{
			ID: failedHash, Mime: "application/pdf", Ext: "pdf", Size: 100, Kind: KindDocument,
			OriginalPath: "originals/" + failedHash + ".token.pdf",
		},
		Asset: NewAsset{
			ID: failedAsset, BlobID: failedHash, OriginalName: "other.pdf", Visibility: VisibilityPublic,
		},
		MaxTotalBytes: 50,
		Finish:        &UploadFinish{UploadID: "upload-2", ClaimToken: token2},
	})
	if !errors.Is(err, ErrStorageQuotaExceeded) {
		t.Fatalf("rollback ingest = %v, want ErrStorageQuotaExceeded", err)
	}
	active, _ := db.GetUploadSession(ctx, "upload-2")
	if active == nil || active.State != UploadFinishing || active.CompletedAssetID != nil {
		t.Fatalf("rollback session = %+v", active)
	}
	lease, _ := db.GetUploadLease(ctx, "upload-2")
	if lease == nil || lease.ClaimToken != token2 || lease.Operation != "finish" {
		t.Fatalf("rollback lease = %+v", lease)
	}
	if blob, _ := db.GetBlob(ctx, failedHash); blob != nil {
		t.Fatal("failed ingest must not insert a blob")
	}
}

func TestAppendLeaseAndChunkCommitFencing(t *testing.T) {
	db := openTestStore(t)
	ctx := context.Background()
	session := admitSession(t, db, "upload-1", "idem-1", "user:one", 10, 10, 10, 0)
	if session.ChunkSize != 4 {
		t.Fatalf("chunk size = %d, want 4", session.ChunkSize)
	}
	sha := strings.Repeat("a", 64)

	if _, err := db.RecordUploadChunk(ctx, "upload-1", "missing", 0, 4, sha, "file-a"); !errors.Is(err, ErrUploadLeaseLost) {
		t.Fatalf("chunk without lease = %v, want ErrUploadLeaseLost", err)
	}
	token, leased, err := db.AcquireAppendLease(ctx, "upload-1", testHolder(), time.Minute)
	if err != nil || token == "" || leased == nil {
		t.Fatalf("acquire append lease = %q, %+v, %v", token, leased, err)
	}
	lease, err := db.GetUploadLease(ctx, "upload-1")
	if err != nil || lease == nil || lease.ClaimToken != token || lease.Operation != "append" ||
		lease.HolderInstanceID != testHolder().InstanceID || lease.HolderBackendPID != testHolder().BackendPID {
		t.Fatalf("stored lease = %+v, %v", lease, err)
	}
	newOffset, err := db.RecordUploadChunk(ctx, "upload-1", token, 0, 4, sha, "upload-1/chunk-a")
	if err != nil || newOffset != 4 {
		t.Fatalf("record chunk 1 = %d, %v", newOffset, err)
	}
	if _, err := db.RecordUploadChunk(ctx, "upload-1", "wrong", 4, 4, sha, "upload-1/chunk-b"); !errors.Is(err, ErrUploadLeaseLost) {
		t.Fatalf("wrong token = %v, want ErrUploadLeaseLost", err)
	}
	if _, err := db.RecordUploadChunk(ctx, "upload-1", token, 5, 4, sha, "upload-1/chunk-b"); err == nil {
		t.Fatal("wrong offset must fail")
	}
	if _, err := db.RecordUploadChunk(ctx, "upload-1", token, 4, 5, sha, "upload-1/chunk-b"); err == nil {
		t.Fatal("chunk larger than chunk_size must fail")
	}
	newOffset, err = db.RecordUploadChunk(ctx, "upload-1", token, 4, 4, sha, "upload-1/chunk-b")
	if err != nil || newOffset != 8 {
		t.Fatalf("record chunk 2 = %d, %v", newOffset, err)
	}
	newOffset, err = db.RecordUploadChunk(ctx, "upload-1", token, 8, 2, sha, "upload-1/chunk-c")
	if err != nil || newOffset != 10 {
		t.Fatalf("record chunk 3 = %d, %v", newOffset, err)
	}
	if _, err := db.RecordUploadChunk(ctx, "upload-1", token, 10, 1, sha, "upload-1/chunk-d"); err == nil {
		t.Fatal("chunk beyond declared bytes must fail")
	}

	chunks, err := db.ListUploadChunks(ctx, "upload-1")
	if err != nil || len(chunks) != 3 ||
		chunks[0].Offset != 0 || chunks[0].Length != 4 || chunks[0].SHA256 != sha ||
		chunks[0].FileName != "upload-1/chunk-a" || chunks[0].ClaimToken != token ||
		chunks[1].Offset != 4 || chunks[2].Offset != 8 || chunks[2].Length != 2 {
		t.Fatalf("chunks = %+v, %v", chunks, err)
	}
	chunk, err := db.GetUploadChunk(ctx, "upload-1", 4)
	if err != nil || chunk == nil || chunk.FileName != "upload-1/chunk-b" || chunk.Length != 4 {
		t.Fatalf("get chunk = %+v, %v", chunk, err)
	}
	if missing, err := db.GetUploadChunk(ctx, "upload-1", 2); err != nil || missing != nil {
		t.Fatalf("missing chunk = %+v, %v", missing, err)
	}
	names, err := db.ListUploadChunkFileNames(ctx)
	if err != nil || len(names) != 3 {
		t.Fatalf("chunk file names = %v, %v", names, err)
	}
	current, _ := db.GetUploadSession(ctx, "upload-1")
	if current.BytesReceived != 10 || current.State != UploadActive {
		t.Fatalf("session after chunks = %+v", current)
	}

	if err := db.ReleaseUploadLease(ctx, "upload-1", "wrong", "append"); err != nil {
		t.Fatal(err)
	}
	if lease, _ := db.GetUploadLease(ctx, "upload-1"); lease == nil {
		t.Fatal("wrong token release deleted the lease")
	}
	if err := db.ReleaseUploadLease(ctx, "upload-1", token, "append"); err != nil {
		t.Fatal(err)
	}
	if lease, _ := db.GetUploadLease(ctx, "upload-1"); lease != nil {
		t.Fatalf("lease after release = %+v", lease)
	}
	if _, err := db.RecordUploadChunk(ctx, "upload-1", token, 10, 1, sha, "upload-1/chunk-d"); !errors.Is(err, ErrUploadLeaseLost) {
		t.Fatalf("released token chunk = %v, want ErrUploadLeaseLost", err)
	}
}

func TestAppendLeaseRotationAndExpiryFencesOldToken(t *testing.T) {
	db := openTestStore(t)
	ctx := context.Background()
	admitSession(t, db, "upload-1", "idem-1", "user:one", 4, 10, 10, 0)
	sha := strings.Repeat("b", 64)
	firstToken, _, err := db.AcquireAppendLease(ctx, "upload-1", testHolder(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := db.RenewUploadLease(ctx, "upload-1", firstToken, "append", time.Minute); err != nil || !ok {
		t.Fatalf("renew = %v, %v", ok, err)
	}
	if ok, err := db.RenewUploadLease(ctx, "upload-1", firstToken, "finish", time.Minute); err != nil || ok {
		t.Fatalf("renew wrong operation = %v, %v", ok, err)
	}
	if _, err := db.db.Exec(
		`UPDATE upload_leases SET lease_expires_at = clock_timestamp() - interval '1 second' WHERE upload_id = 'upload-1'`,
	); err != nil {
		t.Fatal(err)
	}
	if ok, err := db.RenewUploadLease(ctx, "upload-1", firstToken, "append", time.Minute); err != nil || ok {
		t.Fatalf("renew expired = %v, %v", ok, err)
	}
	if _, err := db.RecordUploadChunk(ctx, "upload-1", firstToken, 0, 4, sha, "upload-1/chunk-a"); !errors.Is(err, ErrUploadLeaseLost) {
		t.Fatalf("expired token chunk = %v, want ErrUploadLeaseLost", err)
	}
	secondToken, _, err := db.AcquireAppendLease(ctx, "upload-1", testHolder(), time.Minute)
	if err != nil || secondToken == firstToken {
		t.Fatalf("rotated lease = %q (old %q) err %v", secondToken, firstToken, err)
	}
	if _, err := db.RecordUploadChunk(ctx, "upload-1", firstToken, 0, 4, sha, "upload-1/chunk-a"); !errors.Is(err, ErrUploadLeaseLost) {
		t.Fatalf("stale token chunk = %v, want ErrUploadLeaseLost", err)
	}
	if newOffset, err := db.RecordUploadChunk(ctx, "upload-1", secondToken, 0, 4, sha, "upload-1/chunk-a"); err != nil || newOffset != 4 {
		t.Fatalf("new token chunk = %d, %v", newOffset, err)
	}
}

func TestUploadChunkDivergenceRule(t *testing.T) {
	db := openTestStore(t)
	ctx := context.Background()
	admitSession(t, db, "upload-1", "idem-1", "user:one", 10, 10, 10, 0)
	if _, _, err := db.AcquireAppendLease(ctx, "upload-1", testHolder(), time.Minute); err != nil {
		t.Fatal(err)
	}

	terminal, attempts, err := db.RecordUploadDivergence(ctx, "upload-1", "hash-mismatch", 3)
	if err != nil || terminal || attempts != 1 {
		t.Fatalf("divergence 1 = terminal %v attempts %d err %v", terminal, attempts, err)
	}
	row, _ := db.GetUploadSession(ctx, "upload-1")
	if row == nil || row.State != UploadActive || row.ResumeAttempts != 1 ||
		row.FailureReason == nil || *row.FailureReason != "hash-mismatch" {
		t.Fatalf("active divergent row = %+v", row)
	}
	terminal, attempts, err = db.RecordUploadDivergence(ctx, "upload-1", "hash-mismatch", 3)
	if err != nil || terminal || attempts != 2 {
		t.Fatalf("divergence 2 = terminal %v attempts %d err %v", terminal, attempts, err)
	}
	terminal, attempts, err = db.RecordUploadDivergence(ctx, "upload-1", "hash-mismatch", 3)
	if err != nil || !terminal || attempts != 3 {
		t.Fatalf("divergence 3 = terminal %v attempts %d err %v", terminal, attempts, err)
	}
	row, _ = db.GetUploadSession(ctx, "upload-1")
	if row == nil || row.State != UploadFailed || row.ResumeAttempts != 3 || row.FinishingAt != nil {
		t.Fatalf("failed divergent row = %+v", row)
	}
	if lease, _ := db.GetUploadLease(ctx, "upload-1"); lease != nil {
		t.Fatalf("divergence terminal left lease = %+v", lease)
	}
	terminal, attempts, err = db.RecordUploadDivergence(ctx, "upload-1", "ignored", 3)
	if err != nil || terminal || attempts != 3 {
		t.Fatalf("post-terminal divergence = terminal %v attempts %d err %v", terminal, attempts, err)
	}
	var terminalErr *UploadTerminalError
	if _, _, err := db.StartUploadFinishing(ctx, "upload-1", testHolder()); !errors.As(err, &terminalErr) || terminalErr.State != UploadFailed {
		t.Fatalf("start finish on failed session = %v", err)
	}
	if _, _, err := db.AcquireAppendLease(ctx, "upload-1", testHolder(), time.Minute); !errors.As(err, &terminalErr) || terminalErr.State != UploadFailed {
		t.Fatalf("append lease on failed session = %v", err)
	}
	if _, _, err := db.RecordUploadDivergence(ctx, "missing", "x", 3); !errors.Is(err, ErrUploadSessionNotActive) {
		t.Fatalf("missing divergence = %v, want ErrUploadSessionNotActive", err)
	}
}

func TestUploadFinishTransitionTakeoverAndCAS(t *testing.T) {
	db := openTestStore(t)
	ctx := context.Background()
	// Incomplete session cannot start finishing.
	admitSession(t, db, "upload-incomplete", "idem-incomplete", "user:one", 4, 10, 10, 0)
	var incomplete *UploadIncompleteError
	if _, _, err := db.StartUploadFinishing(ctx, "upload-incomplete", testHolder()); !errors.As(err, &incomplete) || incomplete.Offset != 0 {
		t.Fatalf("incomplete finish = %v", err)
	}

	fullUploadForFinish(t, db, "upload-1", "idem-1", "user:one", 8)
	started, startToken, err := db.StartUploadFinishing(ctx, "upload-1", testHolder())
	if err != nil || started == nil || started.State != UploadFinishing ||
		started.FinishingAt == nil || startToken == "" {
		t.Fatalf("start finishing = %+v token=%q err=%v", started, startToken, err)
	}
	if _, _, err := db.StartUploadFinishing(ctx, "upload-1", testHolder()); !errors.Is(err, ErrUploadFinishing) {
		t.Fatalf("second start finishing = %v, want ErrUploadFinishing", err)
	}
	session, token1, err := db.ClaimFinishLease(ctx, "upload-1", testHolder(), time.Hour, time.Hour)
	if err != nil || session == nil || session.State != UploadFinishing || token1 == "" {
		t.Fatalf("claim finish lease = %+v token=%q err=%v", session, token1, err)
	}
	if _, _, err := db.ClaimFinishLease(ctx, "upload-1", testHolder(), time.Hour, time.Hour); !errors.Is(err, ErrUploadLeaseHeld) {
		t.Fatalf("claim live finish lease = %v, want ErrUploadLeaseHeld", err)
	}
	if ok, err := db.RenewUploadLease(ctx, "upload-1", token1, "finish", time.Hour); err != nil || !ok {
		t.Fatalf("renew finish lease = %v, %v", ok, err)
	}

	// Wrong/stale finish token cannot complete or fail the session.
	sha := strings.Repeat("c", 64)
	finishRequest := IngestRequest{
		Blob: NewBlob{
			ID: testHash, Mime: "application/pdf", Ext: "pdf", Size: 8, Kind: KindDocument,
			OriginalPath: "originals/" + testHash + ".token.pdf",
		},
		Asset: NewAsset{
			ID: testAsset, BlobID: testHash, OriginalName: "doc.pdf", Visibility: VisibilityPublic,
		},
		Finish: &UploadFinish{UploadID: "upload-1", ClaimToken: "wrong"},
	}
	if _, err := db.AdmitIngest(ctx, finishRequest); !errors.Is(err, ErrUploadLeaseLost) {
		t.Fatalf("wrong finish token ingest = %v, want ErrUploadLeaseLost", err)
	}
	if _, err := db.FailFinishingUpload(ctx, "upload-1", "wrong", "boom"); !errors.Is(err, ErrUploadLeaseLost) {
		t.Fatalf("wrong finish token fail = %v, want ErrUploadLeaseLost", err)
	}

	// Expire the lease and take over with a new token.
	if _, err := db.db.Exec(
		`UPDATE upload_leases SET lease_expires_at = clock_timestamp() - interval '1 second' WHERE upload_id = 'upload-1'`,
	); err != nil {
		t.Fatal(err)
	}
	if ok, err := db.RenewUploadLease(ctx, "upload-1", token1, "finish", time.Hour); err != nil || ok {
		t.Fatalf("renew expired finish lease = %v, %v", ok, err)
	}
	taken, token2, err := db.ClaimFinishLease(ctx, "upload-1", testHolder(), time.Hour, time.Hour)
	if err != nil || taken == nil || token2 == "" || token2 == token1 {
		t.Fatalf("takeover finish lease = %+v token=%q err=%v", taken, token2, err)
	}
	if _, err := db.FailFinishingUpload(ctx, "upload-1", token1, "stale"); !errors.Is(err, ErrUploadLeaseLost) {
		t.Fatalf("stale fail finishing = %v, want ErrUploadLeaseLost", err)
	}
	finishRequest.Finish.ClaimToken = token1
	if _, err := db.AdmitIngest(ctx, finishRequest); !errors.Is(err, ErrUploadLeaseLost) {
		t.Fatalf("stale finish ingest = %v, want ErrUploadLeaseLost", err)
	}
	still, _ := db.GetUploadSession(ctx, "upload-1")
	if still == nil || still.State != UploadFinishing || still.CompletedAssetID != nil {
		t.Fatalf("session after stale claims = %+v", still)
	}

	finishRequest.Finish.ClaimToken = token2
	row, err := db.AdmitIngest(ctx, finishRequest)
	if err != nil || row == nil || row.ID != testAsset {
		t.Fatalf("current finish ingest = %+v, %v", row, err)
	}
	completed, _ := db.GetUploadSession(ctx, "upload-1")
	if completed == nil || completed.State != UploadCompleted ||
		completed.CompletedAssetID == nil || *completed.CompletedAssetID != testAsset {
		t.Fatalf("completed session = %+v", completed)
	}
	if _, err := db.AdmitIngest(ctx, finishRequest); !errors.Is(err, ErrUploadLeaseLost) {
		t.Fatalf("replayed completion = %v, want ErrUploadLeaseLost", err)
	}
	if media, variants, err := db.CountMedia(ctx); err != nil || media != 1 || variants != 0 {
		t.Fatalf("media after completion = %d/%d, %v", media, variants, err)
	}
	_ = sha

	// Finish budget exhaustion fails the session and clears its lease.
	fullUploadForFinish(t, db, "upload-budget", "idem-budget", "user:two", 4)
	if _, _, err := db.StartUploadFinishing(ctx, "upload-budget", testHolder()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(
		`UPDATE upload_sessions SET finishing_at = clock_timestamp() - interval '2 hours' WHERE upload_id = 'upload-budget'`,
	); err != nil {
		t.Fatal(err)
	}
	if _, token, err := db.ClaimFinishLease(ctx, "upload-budget", testHolder(), time.Minute, time.Hour); !errors.Is(err, ErrFinishBudgetExceeded) || token != "" {
		t.Fatalf("finish budget claim = token %q err %v", token, err)
	}
	budgetRow, _ := db.GetUploadSession(ctx, "upload-budget")
	if budgetRow == nil || budgetRow.State != UploadFailed || budgetRow.FailureReason == nil ||
		*budgetRow.FailureReason != "finish_timeout" || budgetRow.FinishingAt != nil {
		t.Fatalf("budget failed row = %+v", budgetRow)
	}
	if lease, _ := db.GetUploadLease(ctx, "upload-budget"); lease != nil {
		t.Fatalf("budget failed lease = %+v", lease)
	}
}

func TestUploadAbortExpiryAndTerminalCleanup(t *testing.T) {
	db := openTestStore(t)
	ctx := context.Background()
	sha := strings.Repeat("d", 64)

	// Active abort removes leases, is idempotent, and rejects later mutations.
	admitSession(t, db, "upload-active", "idem-active", "user:one", 4, 10, 100, 0)
	token, _, err := db.AcquireAppendLease(ctx, "upload-active", testHolder(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.RecordUploadChunk(ctx, "upload-active", token, 0, 4, sha, "upload-active/chunk-a"); err != nil {
		t.Fatal(err)
	}
	aborted, err := db.AbortUploadSession(ctx, "upload-active")
	if err != nil || aborted == nil || aborted.State != UploadAborted {
		t.Fatalf("abort active = %+v, %v", aborted, err)
	}
	if lease, _ := db.GetUploadLease(ctx, "upload-active"); lease != nil {
		t.Fatalf("abort left lease = %+v", lease)
	}
	again, err := db.AbortUploadSession(ctx, "upload-active")
	if err != nil || again == nil || again.State != UploadAborted {
		t.Fatalf("abort idempotent = %+v, %v", again, err)
	}
	var terminalErr *UploadTerminalError
	if _, err := db.AbortUploadSession(ctx, "upload-active"); err != nil {
		t.Fatalf("second abort = %v", err)
	}
	if _, _, err := db.StartUploadFinishing(ctx, "upload-active", testHolder()); !errors.As(err, &terminalErr) || terminalErr.State != UploadAborted {
		t.Fatalf("start finish aborted = %v", err)
	}
	if _, err := db.RecordUploadChunk(ctx, "upload-active", token, 0, 4, sha, "upload-active/chunk-a"); !errors.As(err, &terminalErr) || terminalErr.State != UploadAborted {
		t.Fatalf("chunk on aborted = %v", err)
	}

	// Clearing chunks under lease only works for terminal sessions without a lease.
	removed, err := db.ClearUploadChunksUnderLease(ctx, "upload-active")
	if err != nil || len(removed) != 1 || removed[0].FileName != "upload-active/chunk-a" {
		t.Fatalf("clear chunks = %+v, %v", removed, err)
	}
	if chunks, _ := db.ListUploadChunks(ctx, "upload-active"); len(chunks) != 0 {
		t.Fatalf("chunks after clear = %+v", chunks)
	}
	if removed, err := db.ClearUploadChunksUnderLease(ctx, "upload-active"); err != nil || len(removed) != 0 {
		t.Fatalf("idempotent clear chunks = %+v, %v", removed, err)
	}

	// Lapsed active abort transitions to expired.
	admitSession(t, db, "upload-lapsed", "idem-lapsed", "user:two", 4, 10, 100, 0)
	if _, err := db.db.Exec(
		`UPDATE upload_sessions SET expires_at = clock_timestamp() - interval '1 minute' WHERE upload_id = 'upload-lapsed'`,
	); err != nil {
		t.Fatal(err)
	}
	expired, err := db.AbortUploadSession(ctx, "upload-lapsed")
	if err != nil || expired == nil || expired.State != UploadExpired {
		t.Fatalf("abort lapsed = %+v, %v", expired, err)
	}

	// Finishing and completed sessions reject abort.
	fullUploadForFinish(t, db, "upload-finishing", "idem-finishing", "user:three", 4)
	if _, _, err := db.StartUploadFinishing(ctx, "upload-finishing", testHolder()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AbortUploadSession(ctx, "upload-finishing"); !errors.Is(err, ErrUploadFinishing) {
		t.Fatalf("abort finishing = %v, want ErrUploadFinishing", err)
	}
	if _, err := db.ClearUploadChunksUnderLease(ctx, "upload-finishing"); !errors.Is(err, ErrUploadSessionNotActive) {
		t.Fatalf("clear finishing chunks = %v, want ErrUploadSessionNotActive", err)
	}
	admitSession(t, db, "upload-active-clear", "idem-active-clear", "user:four", 4, 10, 100, 0)
	token, _, err = db.AcquireAppendLease(ctx, "upload-active-clear", testHolder(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.RecordUploadChunk(ctx, "upload-active-clear", token, 0, 4, sha, "upload-active-clear/a"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ClearUploadChunksUnderLease(ctx, "upload-active-clear"); !errors.Is(err, ErrUploadSessionNotActive) {
		t.Fatalf("clear active chunks = %v, want ErrUploadSessionNotActive", err)
	}

	// ExpireLapsedUploadSessions skips rows with a live append lease and finishing rows.
	admitSession(t, db, "upload-expire", "idem-expire", "user:five", 4, 10, 100, 0)
	if _, err := db.db.Exec(
		`UPDATE upload_sessions SET expires_at = clock_timestamp() - interval '1 minute' WHERE upload_id = 'upload-expire'`,
	); err != nil {
		t.Fatal(err)
	}
	admitSession(t, db, "upload-leased", "idem-leased", "user:five", 4, 10, 100, 0)
	token, _, err = db.AcquireAppendLease(ctx, "upload-leased", testHolder(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(
		`UPDATE upload_sessions SET expires_at = clock_timestamp() - interval '1 minute' WHERE upload_id = 'upload-leased'`,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(
		`UPDATE upload_sessions SET expires_at = clock_timestamp() - interval '1 minute' WHERE upload_id = 'upload-finishing'`,
	); err != nil {
		t.Fatal(err)
	}
	expiredIDs, err := db.ExpireLapsedUploadSessions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gotExpired := map[string]bool{}
	for _, id := range expiredIDs {
		gotExpired[id] = true
	}
	if !gotExpired["upload-expire"] || gotExpired["upload-leased"] || gotExpired["upload-finishing"] {
		t.Fatalf("expired ids = %v", expiredIDs)
	}
	if row, _ := db.GetUploadSession(ctx, "upload-expire"); row == nil || row.State != UploadExpired {
		t.Fatalf("expired row = %+v", row)
	}
	if row, _ := db.GetUploadSession(ctx, "upload-leased"); row == nil || row.State != UploadActive || !row.Lapsed {
		t.Fatalf("leased lapsed row = %+v", row)
	}
	if row, _ := db.GetUploadSession(ctx, "upload-finishing"); row == nil || row.State != UploadFinishing {
		t.Fatalf("finishing row = %+v", row)
	}
	if err := db.ReleaseUploadLease(ctx, "upload-leased", token, "append"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(
		`UPDATE upload_leases SET lease_expires_at = clock_timestamp() - interval '1 second' WHERE upload_id = 'upload-leased'`,
	); err != nil {
		t.Fatal(err)
	}
	expiredIDs, err = db.ExpireLapsedUploadSessions(ctx)
	if err != nil || len(expiredIDs) != 1 || expiredIDs[0] != "upload-leased" {
		t.Fatalf("expired leased after lease lapse = %v, %v", expiredIDs, err)
	}

	// Retention cleanup requires both terminal retention and capability expiry + 1h.
	admitSession(t, db, "upload-retain-old", "idem-retain-old", "user:seven", 4, 10, 100, 0)
	if _, err := db.AbortUploadSession(ctx, "upload-retain-old"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(
		`UPDATE upload_sessions
		 SET updated_at = clock_timestamp() - interval '2 hours',
		     capability_expires_at = clock_timestamp() - interval '2 hours'
		 WHERE upload_id = 'upload-retain-old'`,
	); err != nil {
		t.Fatal(err)
	}
	admitSession(t, db, "upload-retain-cap", "idem-retain-cap", "user:seven", 4, 10, 100, 0)
	if _, err := db.AbortUploadSession(ctx, "upload-retain-cap"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(
		`UPDATE upload_sessions
		 SET updated_at = clock_timestamp() - interval '2 hours',
		     capability_expires_at = clock_timestamp() + interval '2 hours'
		 WHERE upload_id = 'upload-retain-cap'`,
	); err != nil {
		t.Fatal(err)
	}
	// A terminal row with uncleaned chunk rows must not be purged and orphan
	// its chunk files.
	admitSession(t, db, "upload-retain-chunk", "idem-retain-chunk", "user:seven", 4, 10, 100, 0)
	token, _, err = db.AcquireAppendLease(ctx, "upload-retain-chunk", testHolder(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.RecordUploadChunk(ctx, "upload-retain-chunk", token, 0, 4, sha, "upload-retain-chunk/a"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AbortUploadSession(ctx, "upload-retain-chunk"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(
		`UPDATE upload_sessions
		 SET updated_at = clock_timestamp() - interval '2 hours',
		     capability_expires_at = clock_timestamp() - interval '2 hours'
		 WHERE upload_id = 'upload-retain-chunk'`,
	); err != nil {
		t.Fatal(err)
	}
	removedCount, err := db.CleanupTerminalUploadSessions(ctx, time.Hour)
	if err != nil || removedCount != 1 {
		t.Fatalf("terminal retention removed = %d, %v", removedCount, err)
	}
	if row, _ := db.GetUploadSession(ctx, "upload-retain-old"); row != nil {
		t.Fatalf("old terminal session not removed: %+v", row)
	}
	if row, _ := db.GetUploadSession(ctx, "upload-retain-cap"); row == nil {
		t.Fatal("session still inside capability window was removed")
	}
	if row, _ := db.GetUploadSession(ctx, "upload-retain-chunk"); row == nil {
		t.Fatal("session with uncleaned chunks must not be purged")
	}
	if _, err := db.ClearUploadChunksUnderLease(ctx, "upload-retain-chunk"); err != nil {
		t.Fatal(err)
	}
	if removedCount, err := db.CleanupTerminalUploadSessions(ctx, time.Hour); err != nil || removedCount != 1 {
		t.Fatalf("terminal retention after chunk clear = %d, %v", removedCount, err)
	}
	if row, _ := db.GetUploadSession(ctx, "upload-retain-chunk"); row != nil {
		t.Fatalf("chunk-cleared terminal session not removed: %+v", row)
	}

	// Terminal cleanup listing respects grace and excludes leased terminal rows.
	if _, err := db.db.Exec(
		`UPDATE upload_sessions SET updated_at = clock_timestamp() - interval '5 minutes' WHERE upload_id = 'upload-retain-cap'`,
	); err != nil {
		t.Fatal(err)
	}
	if rows, err := db.ListTerminalUploadSessionsForCleanup(ctx, 10*time.Minute); err != nil || len(rows) != 0 {
		t.Fatalf("within grace cleanup list = %+v, %v", rows, err)
	}
	if _, err := db.db.Exec(
		`UPDATE upload_sessions SET updated_at = clock_timestamp() - interval '11 minutes' WHERE upload_id = 'upload-retain-cap'`,
	); err != nil {
		t.Fatal(err)
	}
	if rows, err := db.ListTerminalUploadSessionsForCleanup(ctx, 10*time.Minute); err != nil || len(rows) != 1 || rows[0].UploadID != "upload-retain-cap" {
		t.Fatalf("past grace cleanup list = %+v, %v", rows, err)
	}
}
