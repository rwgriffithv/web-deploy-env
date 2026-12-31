package uploads

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
)

type statusResponse struct {
	UploadID  string  `json:"uploadId"`
	State     string  `json:"state"`
	Offset    int64   `json:"offset"`
	Length    int64   `json:"length"`
	ChunkSize int64   `json:"chunkSize"`
	ExpiresAt string  `json:"expiresAt"`
	AssetID   *string `json:"assetId,omitempty"`
	Error     *string `json:"error,omitempty"`
}

type errorResponse struct {
	Error  string `json:"error"`
	State  string `json:"state,omitempty"`
	Offset *int64 `json:"offset,omitempty"`
}

type stateError struct {
	status  int
	message string
	state   string
}

func (e *stateError) Error() string { return e.message }

type incompleteError struct {
	offset int64
}

func (e *incompleteError) Error() string { return "upload_incomplete" }

type offsetMismatchError struct {
	offset int64
}

func (e *offsetMismatchError) Error() string { return "offset_mismatch" }

type createRequest struct {
	Length     *int64  `json:"length"`
	Filename   *string `json:"filename"`
	Visibility *string `json:"visibility"`
	Kind       *string `json:"kind"`
}

func (s *Service) Handler() http.Handler {
	return http.HandlerFunc(s.serveUpload)
}

func (s *Service) serveUpload(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if path == UploadRoutePrefix || path == UploadRoutePrefix+"/" {
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleCreate(w, r)
		return
	}
	trimmed := strings.TrimPrefix(path, UploadRoutePrefix+"/")
	if trimmed == path || trimmed == "" {
		s.writeNotFound(w)
		return
	}
	segments := strings.Split(trimmed, "/")
	switch {
	case len(segments) == 1:
		if !uploadIDPattern.MatchString(segments[0]) {
			s.writeNotFound(w)
			return
		}
		switch r.Method {
		case http.MethodGet:
			s.handleStatus(w, r, segments[0], false)
		case http.MethodHead:
			s.handleStatus(w, r, segments[0], true)
		case http.MethodDelete:
			s.handleDelete(w, r, segments[0])
		default:
			s.methodNotAllowed(w, "GET, HEAD, DELETE")
		}
	case len(segments) == 2 && segments[1] == "complete":
		if !uploadIDPattern.MatchString(segments[0]) {
			s.writeNotFound(w)
			return
		}
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleComplete(w, r, segments[0])
	case len(segments) == 3 && segments[1] == "chunks":
		if !uploadIDPattern.MatchString(segments[0]) {
			s.writeNotFound(w)
			return
		}
		if r.Method != http.MethodPut {
			s.methodNotAllowed(w, http.MethodPut)
			return
		}
		offset, err := strconv.ParseInt(segments[2], 10, 64)
		if err != nil || offset < 0 || strconv.FormatInt(offset, 10) != segments[2] {
			s.writeError(w, apierr.New(400, "validation_error"))
			return
		}
		s.handleChunk(w, r, segments[0], offset)
	default:
		// Unknown methods/forms under the upload prefix are rejected with 405
		// and Allow, never with a legacy protocol response.
		s.methodNotAllowed(w, "GET, HEAD, POST, PUT, DELETE")
	}
}

func (s *Service) writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if w.Header().Get("Cache-Control") == "" {
		w.Header().Set("Cache-Control", "no-store")
	}
	if payload == nil {
		w.WriteHeader(status)
		return
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"internal_error"}`))
		return
	}
	w.WriteHeader(status)
	_, _ = w.Write(encoded)
}

func (s *Service) writeNotFound(w http.ResponseWriter) {
	s.writeJSON(w, http.StatusNotFound, errorResponse{Error: "upload_not_found"})
}

func (s *Service) methodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	s.writeJSON(w, http.StatusMethodNotAllowed, errorResponse{Error: "method_not_allowed"})
}

func (s *Service) writeError(w http.ResponseWriter, err error) {
	if err == nil {
		return
	}
	var apiErr *apierr.Error
	if errors.As(err, &apiErr) {
		if apiErr.Status == http.StatusTooManyRequests {
			s.counters.RateLimited().Add(1)
		}
		if apiErr.Status == http.StatusServiceUnavailable {
			s.counters.Overloaded().Add(1)
		}
		if apiErr.RetryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(apiErr.RetryAfter))
		}
		s.writeJSON(w, apiErr.Status, errorResponse{Error: apiErr.Message})
		return
	}
	var stateErr *stateError
	if errors.As(err, &stateErr) {
		s.writeJSON(w, stateErr.status, errorResponse{Error: stateErr.message, State: stateErr.state})
		return
	}
	var incomplete *incompleteError
	if errors.As(err, &incomplete) {
		offset := incomplete.offset
		s.writeJSON(w, http.StatusConflict, errorResponse{Error: "upload_incomplete", Offset: &offset})
		return
	}
	var mismatch *offsetMismatchError
	if errors.As(err, &mismatch) {
		offset := mismatch.offset
		s.writeJSON(w, http.StatusConflict, errorResponse{Error: "offset_mismatch", Offset: &offset})
		return
	}
	if errors.Is(err, store.ErrPendingPublicationConflict) {
		w.Header().Set("Retry-After", "1")
		s.writeJSON(w, http.StatusServiceUnavailable, errorResponse{Error: "storage_unavailable"})
		return
	}
	var roleErr *store.QueueFullError
	if errors.As(err, &roleErr) {
		w.Header().Set("Retry-After", "1")
		s.writeJSON(w, http.StatusServiceUnavailable, errorResponse{Error: "storage_unavailable"})
		return
	}
	s.logger.Error("upload operation failed", "err", err)
	s.writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal_error"})
}

func effectiveState(session *store.UploadSession) string {
	if session.State == store.UploadActive && session.Lapsed {
		return string(store.UploadExpired)
	}
	return string(session.State)
}

func responseFromSession(session *store.UploadSession) statusResponse {
	response := statusResponse{
		UploadID:  session.UploadID,
		State:     effectiveState(session),
		Offset:    session.BytesReceived,
		Length:    session.DeclaredBytes,
		ChunkSize: session.ChunkSize,
		ExpiresAt: session.ExpiresAt,
		AssetID:   session.CompletedAssetID,
		Error:     session.FailureReason,
	}
	return response
}

func (s *Service) handleCreate(w http.ResponseWriter, r *http.Request) {
	auth, err := s.authenticateCreate(r)
	if err != nil {
		s.writeError(w, err)
		return
	}
	defer r.Body.Close()
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, config.JSONBodyLimit))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			s.writeError(w, apierr.New(413, "payload_too_large"))
			return
		}
		s.writeError(w, apierr.New(400, "validation_error"))
		return
	}
	request, err := decodeCreate(body)
	if err != nil {
		s.writeError(w, err)
		return
	}
	if *request.Length <= 0 {
		s.writeError(w, apierr.New(400, "validation_error"))
		return
	}
	if auth.MaxBytes <= 0 || *request.Length > auth.MaxBytes {
		s.writeError(w, apierr.New(413, "length_exceeds_limit"))
		return
	}
	filename, err := normalizeFilename(*request.Filename)
	if err != nil {
		s.writeError(w, err)
		return
	}
	visibility := store.Visibility(*request.Visibility)
	if visibility != store.VisibilityPublic && visibility != store.VisibilityPrivate {
		s.writeError(w, apierr.New(400, "validation_error"))
		return
	}
	kind := store.MediaKind("")
	if request.Kind != nil && *request.Kind != "" {
		kind = store.MediaKind(*request.Kind)
		if !kind.Valid() {
			s.writeError(w, apierr.New(400, "validation_error"))
			return
		}
	}
	if !auth.IsService {
		if string(visibility) != auth.Visibility ||
			(auth.Kind != "" && string(kind) != auth.Kind) {
			s.writeError(w, apierr.New(403, "binding_mismatch"))
			return
		}
	}
	uploadID, err := newUploadID()
	if err != nil {
		s.writeError(w, err)
		return
	}
	chunkSize := s.cfg.UploadChunkBytes
	if chunkSize <= 0 {
		s.writeError(w, apierr.New(500, "internal_error"))
		return
	}
	maxTotalBytes := int64(0)
	if gb := s.settings.Get("max_total_gb"); gb > 0 {
		maxTotalBytes = int64(gb) * 1024 * 1024 * 1024
	}
	capabilityExpires := auth.CapabilityExpiresAt
	if auth.IsService {
		// Service sessions have no capability JWT; derive their retention bound
		// from PostgreSQL time so pod clock skew cannot shorten the window.
		dbNow, nowErr := s.db.Now(r.Context())
		if nowErr != nil {
			s.writeError(w, s.mapStoreError(r.Context(), nowErr))
			return
		}
		capabilityExpires = dbNow.Add(
			s.cfg.UploadSessionTTL + s.cfg.UploadFinishMaxDuration + 6*time.Minute + time.Hour,
		)
	}
	var grantJTI *string
	if !auth.IsService && auth.IdempotencyKey != "" {
		jti := auth.IdempotencyKey
		grantJTI = &jti
	}
	session, created, err := s.db.AdmitUploadSession(r.Context(), store.UploadAdmissionRequest{
		UploadID:             uploadID,
		IdempotencyKey:       auth.IdempotencyKey,
		GrantJTI:             grantJTI,
		Principal:            auth.Principal,
		CapabilityIssuer:     auth.Issuer,
		CapabilitySubject:    auth.Subject,
		DeclaredBytes:        *request.Length,
		Filename:             filename,
		Visibility:           visibility,
		Kind:                 kind,
		ChunkSize:            chunkSize,
		SessionTTL:           s.cfg.UploadSessionTTL,
		FinishMaxDuration:    s.cfg.UploadFinishMaxDuration,
		CapabilityExpiresAt:  capabilityExpires,
		MaxPrincipalSessions: s.principalSessionLimit(auth),
		MaxTotalSessions:     s.settings.Get("upload_sessions_total"),
		MaxTotalBytes:        maxTotalBytes,
		CheckQuota:           true,
	})
	if err != nil {
		s.writeError(w, s.mapStoreError(r.Context(), err))
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	s.writeJSON(w, status, responseFromSession(session))
}

func decodeCreate(body []byte) (*createRequest, error) {
	trimmed := strings.TrimSpace(string(body))
	if !strings.HasPrefix(trimmed, "{") {
		return nil, apierr.New(400, "validation_error")
	}
	decoder := json.NewDecoder(strings.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	var request createRequest
	if err := decoder.Decode(&request); err != nil {
		return nil, apierr.New(400, "validation_error")
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, apierr.New(400, "validation_error")
	}
	if request.Length == nil || request.Filename == nil || request.Visibility == nil {
		return nil, apierr.New(400, "validation_error")
	}
	return &request, nil
}

func (s *Service) principalSessionLimit(auth *authInfo) int {
	if auth.IsService {
		return s.settings.Get("upload_service_sessions")
	}
	return s.settings.Get("upload_sessions_per_subject")
}

func (s *Service) authenticateCreate(r *http.Request) (*authInfo, error) {
	auth, err := s.authenticate(r)
	if err != nil {
		return nil, err
	}
	header := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if auth.IsService {
		if header == "" || !idempotencyPattern.MatchString(header) {
			return nil, apierr.New(400, "validation_error")
		}
		auth.IdempotencyKey = header
		return auth, nil
	}
	if auth.IdempotencyKey == "" {
		return nil, apierr.New(401, "capability_invalid")
	}
	if header != "" && header != auth.IdempotencyKey {
		return nil, apierr.New(409, "upload_claim_mismatch")
	}
	return auth, nil
}

func (s *Service) authenticateScoped(r *http.Request) (*authInfo, error) {
	auth, err := s.authenticate(r)
	if err != nil {
		return nil, err
	}
	if !auth.IsService {
		// Capability expiry is verified by the JWT verifier; the session also
		// snapshots its expiry and is rejected after expiry below.
	}
	return auth, nil
}

func (s *Service) handleStatus(w http.ResponseWriter, r *http.Request, uploadID string, head bool) {
	auth, err := s.authenticateScoped(r)
	if err != nil {
		s.writeError(w, err)
		return
	}
	session, err := s.loadBoundSession(r.Context(), auth, uploadID)
	if err != nil {
		s.writeError(w, err)
		return
	}
	response := responseFromSession(session)
	if head {
		encoded, err := json.Marshal(response)
		if err != nil {
			s.writeError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Length", strconv.Itoa(len(encoded)))
		w.WriteHeader(http.StatusOK)
		return
	}
	s.writeJSON(w, http.StatusOK, response)
}

func (s *Service) handleDelete(w http.ResponseWriter, r *http.Request, uploadID string) {
	auth, err := s.authenticateScoped(r)
	if err != nil {
		s.writeError(w, err)
		return
	}
	if _, err := s.loadBoundSession(r.Context(), auth, uploadID); err != nil {
		s.writeError(w, err)
		return
	}
	lock, err := s.db.AcquireUploadLock(r.Context(), uploadID)
	if err != nil {
		s.writeError(w, s.mapStoreError(r.Context(), err))
		return
	}
	session, abortErr := s.db.AbortUploadSession(r.Context(), uploadID)
	if abortErr == nil && session != nil && (session.State == store.UploadAborted || session.State == store.UploadExpired) {
		chunks, clearErr := s.db.ClearUploadChunksUnderLease(r.Context(), uploadID)
		if clearErr == nil {
			for _, chunk := range chunks {
				if abs, pathErr := s.storage.AbsTmpPath(chunk.FileName); pathErr == nil {
					_ = s.storage.RemoveFileAndSync(abs)
				}
			}
			if dir, dirErr := s.storage.UploadScratchRel(uploadID, "cleanup-token"); dirErr == nil {
				if sessionDir, absErr := s.storage.AbsTmpPath(dir); absErr == nil {
					_ = s.storage.RemoveTree(strings.TrimSuffix(sessionDir, "/cleanup-token"))
				}
			}
		}
	}
	_ = lock.Release()
	if abortErr != nil {
		s.writeError(w, s.mapStoreError(r.Context(), abortErr))
		return
	}
	if session == nil {
		s.writeNotFound(w)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) handleChunk(w http.ResponseWriter, r *http.Request, uploadID string, offset int64) {
	auth, err := s.authenticateScoped(r)
	if err != nil {
		s.writeError(w, err)
		return
	}
	session, err := s.loadBoundSession(r.Context(), auth, uploadID)
	if err != nil {
		s.writeError(w, err)
		return
	}
	if err := checkWritableState(session); err != nil {
		s.writeError(w, err)
		return
	}
	contentLength := r.ContentLength
	if contentLength <= 0 || len(r.TransferEncoding) > 0 {
		if len(r.TransferEncoding) > 0 || contentLength < 0 {
			s.writeError(w, apierr.New(411, "length_required"))
			return
		}
		if contentLength == 0 {
			s.writeError(w, apierr.New(400, "validation_error"))
			return
		}
		s.writeError(w, apierr.New(411, "length_required"))
		return
	}
	if contentLength > session.ChunkSize {
		s.writeError(w, apierr.New(413, "length_exceeds_limit"))
		return
	}
	if offset == session.BytesReceived && contentLength > session.DeclaredBytes-session.BytesReceived {
		s.writeError(w, apierr.New(413, "length_exceeds_limit"))
		return
	}
	hashHeader := r.Header.Get("Upload-Chunk-SHA256")
	if !chunkHashPattern.MatchString(hashHeader) {
		s.writeError(w, apierr.New(400, "validation_error"))
		return
	}
	if offset > session.BytesReceived {
		s.writeError(w, &offsetMismatchError{offset: session.BytesReceived})
		return
	}
	if offset < session.BytesReceived {
		committed, err := s.db.GetUploadChunk(r.Context(), uploadID, offset)
		if err != nil {
			s.writeError(w, err)
			return
		}
		if committed == nil || committed.Length != contentLength || committed.SHA256 != hashHeader {
			terminal, _, divergenceErr := s.db.RecordUploadDivergence(r.Context(), uploadID,
				"chunk_mismatch_at_committed_offset", 5)
			if divergenceErr != nil {
				s.writeError(w, s.mapStoreError(r.Context(), divergenceErr))
				return
			}
			if terminal {
				s.writeError(w, &stateError{status: http.StatusConflict, message: "upload_terminal", state: string(store.UploadFailed)})
				return
			}
			s.writeError(w, apierr.New(422, "chunk_hash_mismatch"))
			return
		}
		abs, err := s.storage.AbsTmpPath(committed.FileName)
		if err != nil {
			s.writeError(w, err)
			return
		}
		if !s.storage.Exists(abs) {
			terminal, _, divergenceErr := s.db.RecordUploadDivergence(r.Context(), uploadID,
				"committed_chunk_file_missing", 5)
			if divergenceErr != nil {
				s.writeError(w, s.mapStoreError(r.Context(), divergenceErr))
				return
			}
			if terminal {
				s.writeError(w, &stateError{status: http.StatusConflict, message: "upload_terminal", state: string(store.UploadFailed)})
				return
			}
			s.writeError(w, apierr.New(422, "chunk_hash_mismatch"))
			return
		}
		s.writeJSON(w, http.StatusOK, responseFromSession(session))
		return
	}

	// From here the request may read a body; apply the global request deadline
	// and per-read stall deadline, reserve a pod-local stream slot, then take
	// the shared byte-rate tokens before acquiring the upload lock.
	requestCtx, cancel := context.WithTimeout(r.Context(), s.cfg.UploadRequestMaxDuration)
	defer cancel()
	releaseStream, ok := s.tryAcquireStream()
	if !ok {
		s.writeError(w, apierr.NewRetryAfter(503, "storage_unavailable", 1))
		return
	}
	defer releaseStream()

	burst, refill := s.rateProfile(auth)
	allowed, retryAfter, err := s.db.ReserveUploadBytes(requestCtx, auth.Principal, burst, refill, contentLength)
	if err != nil {
		s.writeError(w, s.mapStoreError(requestCtx, err))
		return
	}
	if !allowed {
		s.writeError(w, apierr.NewRetryAfter(429, "rate_limited", retryAfter))
		return
	}
	refund := func(bytesRead int64) {
		unread := contentLength - bytesRead
		if unread <= 0 {
			return
		}
		refundCtx, refundCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer refundCancel()
		_ = s.db.RefundUploadBytes(refundCtx, auth.Principal, unread)
	}

	lock, err := s.db.AcquireUploadLock(requestCtx, uploadID)
	if err != nil {
		refund(0)
		s.writeError(w, s.mapStoreError(requestCtx, err))
		return
	}
	defer func() { _ = lock.Release() }()
	holder, err := store.HolderFromLock(requestCtx, lock)
	if err != nil {
		refund(0)
		s.writeError(w, s.mapStoreError(requestCtx, err))
		return
	}
	token, rechecked, err := s.db.AcquireAppendLease(requestCtx, uploadID, holder, s.cfg.UploadLeaseTTL)
	if err != nil {
		refund(0)
		s.writeError(w, s.mapStoreError(requestCtx, err))
		return
	}
	if !s.bindingMatches(rechecked, auth) {
		_ = s.db.ReleaseUploadLease(context.Background(), uploadID, token, "append")
		refund(0)
		s.writeError(w, apierr.New(403, "binding_mismatch"))
		return
	}
	if offset > rechecked.BytesReceived {
		_ = s.db.ReleaseUploadLease(context.Background(), uploadID, token, "append")
		refund(0)
		s.writeError(w, &offsetMismatchError{offset: rechecked.BytesReceived})
		return
	}
	if offset < rechecked.BytesReceived {
		_ = s.db.ReleaseUploadLease(context.Background(), uploadID, token, "append")
		refund(0)
		// Replay raced with another committed append; retry metadata check.
		committed, lookupErr := s.db.GetUploadChunk(requestCtx, uploadID, offset)
		if lookupErr == nil && committed != nil && committed.Length == contentLength && committed.SHA256 == hashHeader {
			abs, pathErr := s.storage.AbsTmpPath(committed.FileName)
			if pathErr == nil && s.storage.Exists(abs) {
				s.writeJSON(w, http.StatusOK, responseFromSession(rechecked))
				return
			}
		}
		s.writeError(w, apierr.New(422, "chunk_hash_mismatch"))
		return
	}

	heartbeatCtx := startLeaseHeartbeat(requestCtx, lock, uploadID, token, s.cfg.UploadLeaseTTL)
	tempToken, err := randomToken()
	if err != nil {
		_ = s.db.ReleaseUploadLease(context.Background(), uploadID, token, "append")
		refund(0)
		s.writeError(w, err)
		return
	}
	tempRel, err := s.storage.UploadTempRel(uploadID, tempToken)
	if err != nil {
		_ = s.db.ReleaseUploadLease(context.Background(), uploadID, token, "append")
		refund(0)
		s.writeError(w, err)
		return
	}
	tempAbs, err := s.storage.AbsTmpPath(tempRel)
	if err != nil {
		_ = s.db.ReleaseUploadLease(context.Background(), uploadID, token, "append")
		refund(0)
		s.writeError(w, err)
		return
	}
	if err := os.MkdirAll(filepathDir(tempAbs), 0o770); err != nil {
		_ = s.db.ReleaseUploadLease(context.Background(), uploadID, token, "append")
		refund(0)
		s.writeError(w, s.mapStoreError(requestCtx, err))
		return
	}
	file, err := os.OpenFile(tempAbs, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o660)
	if err != nil {
		_ = s.db.ReleaseUploadLease(context.Background(), uploadID, token, "append")
		refund(0)
		s.writeError(w, s.mapStoreError(sansContentRead(requestCtx), err))
		return
	}

	digest := sha256.New()
	buffer := make([]byte, 64*1024)
	var readTotal int64
	var readErr error
	controller := http.NewResponseController(w)
	for readTotal < contentLength {
		remaining := contentLength - readTotal
		if remaining < int64(len(buffer)) {
			buffer = buffer[:remaining]
		}
		_ = controller.SetReadDeadline(time.Now().Add(s.cfg.UploadStallTimeout))
		read, readNErr := r.Body.Read(buffer)
		if read > 0 {
			if _, writeErr := file.Write(buffer[:read]); writeErr != nil {
				readErr = writeErr
				break
			}
			digest.Write(buffer[:read])
			readTotal += int64(read)
		}
		if readNErr != nil {
			if readNErr != io.EOF {
				readErr = readNErr
			}
			break
		}
		if heartbeatCtx.Err() != nil {
			readErr = heartbeatCtx.Err()
			break
		}
	}
	closeErr := file.Close()
	_ = controller.SetReadDeadline(time.Time{})
	attemptToken := tempToken
	committedRel, relErr := s.storage.UploadScratchRel(uploadID, attemptToken)
	cleanupTemp := func() {
		_ = os.Remove(tempAbs)
		if committedRel != "" {
			if abs, pathErr := s.storage.AbsTmpPath(committedRel); pathErr == nil {
				_ = s.storage.RemoveFileAndSync(abs)
			}
		}
	}
	if readErr != nil || closeErr != nil {
		cleanupTemp()
		_ = s.db.ReleaseUploadLease(context.Background(), uploadID, token, "append")
		refund(readTotal)
		if isBodyTimeout(readErr) {
			s.writeError(w, apierr.NewRetryAfter(503, "storage_unavailable", 1))
			return
		}
		if heartbeatCtx.Err() != nil {
			s.writeError(w, apierr.NewRetryAfter(503, "storage_unavailable", 1))
			return
		}
		s.writeError(w, s.mapStoreError(sansContentRead(requestCtx), readErr))
		return
	}
	if readTotal != contentLength {
		cleanupTemp()
		_ = s.db.ReleaseUploadLease(context.Background(), uploadID, token, "append")
		refund(readTotal)
		s.writeError(w, apierr.New(400, "validation_error"))
		return
	}
	if relErr != nil {
		cleanupTemp()
		_ = s.db.ReleaseUploadLease(context.Background(), uploadID, token, "append")
		refund(readTotal)
		s.writeError(w, relErr)
		return
	}
	actualHash := hex.EncodeToString(digest.Sum(nil))
	if actualHash != hashHeader {
		cleanupTemp()
		_ = s.db.ReleaseUploadLease(context.Background(), uploadID, token, "append")
		refund(readTotal)
		s.writeError(w, apierr.New(422, "chunk_hash_mismatch"))
		return
	}
	if err := s.storage.CommitScratchTemp(tempAbs, committedRel); err != nil {
		cleanupTemp()
		_ = s.db.ReleaseUploadLease(context.Background(), uploadID, token, "append")
		refund(readTotal)
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			s.writeError(w, apierr.NewRetryAfter(503, "storage_unavailable", 1))
			return
		}
		if os.IsNotExist(err) || errors.Is(err, os.ErrPermission) {
			s.writeError(w, apierr.NewRetryAfter(503, "storage_unavailable", 1))
			return
		}
		s.writeError(w, apierr.NewRetryAfter(503, "storage_unavailable", 1))
		return
	}
	if err := heartbeatCtx.Err(); err != nil {
		cleanupTemp()
		_ = s.db.ReleaseUploadLease(context.Background(), uploadID, token, "append")
		refund(0)
		s.writeError(w, apierr.NewRetryAfter(503, "storage_unavailable", 1))
		return
	}
	newOffset, err := s.db.RecordUploadChunk(heartbeatCtx, uploadID, token, offset, contentLength, actualHash, committedRel)
	if err != nil {
		cleanupTemp()
		_ = s.db.ReleaseUploadLease(context.Background(), uploadID, token, "append")
		refund(0)
		if errors.Is(err, store.ErrUploadChunkAlreadyCommitted) {
			latest, lookupErr := s.db.GetUploadSession(heartbeatCtx, uploadID)
			if lookupErr == nil && latest != nil {
				s.writeError(w, &offsetMismatchError{offset: latest.BytesReceived})
				return
			}
			s.writeError(w, apierr.New(409, "offset_mismatch"))
			return
		}
		s.writeError(w, s.mapStoreError(requestCtx, err))
		return
	}
	_ = s.db.ReleaseUploadLease(context.Background(), uploadID, token, "append")
	rechecked.BytesReceived = newOffset
	rechecked.Lapsed = false
	s.writeJSON(w, http.StatusOK, responseFromSession(rechecked))
}

func filepathDir(path string) string {
	index := strings.LastIndex(path, "/")
	if index <= 0 {
		return "."
	}
	return path[:index]
}

func isBodyTimeout(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "timeout") || strings.Contains(text, "deadline")
}

func sansContentRead(ctx context.Context) context.Context {
	if ctx.Err() == nil {
		return ctx
	}
	return context.Background()
}

func checkWritableState(session *store.UploadSession) error {
	if session.State == store.UploadActive && session.Lapsed {
		return apierr.New(409, "upload_expired")
	}
	switch session.State {
	case store.UploadActive:
		return nil
	case store.UploadFinishing:
		return apierr.New(409, "upload_finishing")
	case store.UploadCompleted, store.UploadFailed, store.UploadAborted, store.UploadExpired:
		return &stateError{status: http.StatusConflict, message: "upload_terminal", state: string(session.State)}
	default:
		return apierr.New(409, "upload_terminal")
	}
}

func (s *Service) handleComplete(w http.ResponseWriter, r *http.Request, uploadID string) {
	auth, err := s.authenticateScoped(r)
	if err != nil {
		s.writeError(w, err)
		return
	}
	session, err := s.loadBoundSession(r.Context(), auth, uploadID)
	if err != nil {
		s.writeError(w, err)
		return
	}
	if session.State == store.UploadCompleted && session.Lapsed {
		// completed rows ignore expiry.
	}
	switch session.State {
	case store.UploadCompleted:
		s.writeJSON(w, http.StatusOK, responseFromSession(session))
		return
	case store.UploadFinishing:
		w.Header().Set("Retry-After", "1")
		s.writeJSON(w, http.StatusAccepted, responseFromSession(session))
		return
	case store.UploadActive:
		if session.Lapsed {
			s.writeError(w, apierr.New(409, "upload_expired"))
			return
		}
	case store.UploadFailed, store.UploadAborted, store.UploadExpired:
		s.writeError(w, &stateError{status: http.StatusConflict, message: "upload_terminal", state: string(session.State)})
		return
	}

	eventCtx, cancel := context.WithTimeout(r.Context(), s.cfg.UploadRequestMaxDuration)
	defer cancel()
	lock, err := s.db.AcquireUploadLock(eventCtx, uploadID)
	if err != nil {
		s.writeError(w, s.mapStoreError(eventCtx, err))
		return
	}
	defer func() { _ = lock.Release() }()
	holder, err := store.HolderFromLock(eventCtx, lock)
	if err != nil {
		s.writeError(w, s.mapStoreError(eventCtx, err))
		return
	}
	updated, token, startErr := s.db.StartUploadFinishing(eventCtx, uploadID, holder)
	_ = token
	if startErr != nil {
		if errors.Is(startErr, store.ErrUploadFinishing) {
			latest, lookupErr := s.db.GetUploadSession(eventCtx, uploadID)
			if lookupErr != nil {
				s.writeError(w, lookupErr)
				return
			}
			if latest != nil {
				w.Header().Set("Retry-After", "1")
				s.writeJSON(w, http.StatusAccepted, responseFromSession(latest))
				return
			}
		}
		s.writeError(w, s.mapStoreError(eventCtx, startErr))
		return
	}
	s.wakeFinish()
	w.Header().Set("Retry-After", "1")
	s.writeJSON(w, http.StatusAccepted, responseFromSession(updated))
}

func (s *Service) rateProfile(auth *authInfo) (burst float64, refillPerSecond float64) {
	if auth.IsService {
		burstMB := float64(s.settings.Get("upload_service_rate_burst_mb"))
		rateMBMin := float64(s.settings.Get("upload_service_rate_mb_per_min"))
		return burstMB * 1024 * 1024, rateMBMin * 1024 * 1024 / 60
	}
	burstMB := float64(s.settings.Get("upload_rate_burst_mb"))
	rateMBMin := float64(s.settings.Get("upload_rate_mb_per_min"))
	return burstMB * 1024 * 1024, rateMBMin * 1024 * 1024 / 60
}

func (s *Service) wakeFinish() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}
