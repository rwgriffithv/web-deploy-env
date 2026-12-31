package uploads

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/ingest"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
)

const finishScanInterval = 500 * time.Millisecond

func (s *Service) finishLoop(ctx context.Context) {
	defer s.finishWG.Done()
	ticker := time.NewTicker(finishScanInterval)
	defer ticker.Stop()
	s.scanFinishing()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.scanFinishing()
		case <-s.wake:
			s.scanFinishing()
		}
	}
}

func (s *Service) scanFinishing() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sessions, err := s.db.ListLiveUploadSessions(ctx)
	if err != nil {
		s.logger.Warn("list finishing uploads failed", "err", err)
		return
	}
	limit := int64(s.settings.Get("upload_finish_concurrency"))
	if limit < 1 {
		limit = 1
	}
	if limit > 4 {
		limit = 4
	}
	for _, session := range sessions {
		if session.State != store.UploadFinishing {
			continue
		}
		if s.finishActive.Load() >= limit {
			return
		}
		s.inFlightMu.Lock()
		if s.inFlight[session.UploadID] {
			s.inFlightMu.Unlock()
			continue
		}
		// Reserve the slot and in-flight marker together.
		if s.finishActive.Load() >= limit {
			s.inFlightMu.Unlock()
			return
		}
		s.inFlight[session.UploadID] = true
		s.finishActive.Add(1)
		s.inFlightMu.Unlock()
		s.finishWG.Add(1)
		go func(uploadID string) {
			defer s.finishWG.Done()
			defer func() {
				s.inFlightMu.Lock()
				delete(s.inFlight, uploadID)
				s.inFlightMu.Unlock()
				s.finishActive.Add(-1)
			}()
			s.finishUpload(uploadID)
		}(session.UploadID)
	}
}

func (s *Service) finishUpload(uploadID string) {
	baseCtx, baseCancel := context.WithTimeout(context.Background(), s.cfg.UploadFinishMaxDuration)
	defer baseCancel()
	lock, err := s.db.AcquireUploadLock(baseCtx, uploadID)
	if err != nil {
		return
	}
	defer func() { _ = lock.Release() }()
	holder, err := store.HolderFromLock(baseCtx, lock)
	if err != nil {
		return
	}
	session, token, err := s.db.ClaimFinishLease(
		baseCtx, uploadID, holder, s.cfg.UploadLeaseTTL, s.cfg.UploadFinishMaxDuration,
	)
	if err != nil {
		if !errors.Is(err, store.ErrUploadLeaseHeld) && !errors.Is(err, store.ErrFinishBudgetExceeded) {
			s.logger.Warn("claim finish lease failed", "uploadId", uploadID, "err", err)
		}
		return
	}
	if session == nil || session.State != store.UploadFinishing || token == "" {
		return
	}
	heartbeatCtx := startLeaseHeartbeat(baseCtx, lock, uploadID, token, s.cfg.UploadLeaseTTL)

	assembledPath, assembleErr := s.assembleChunks(heartbeatCtx, session)
	var ingestErr error
	if assembleErr == nil {
		defer func() { _ = s.storage.RemoveTree(filepath.Dir(assembledPath)) }()
		allowed := []store.MediaKind{}
		if session.Kind != "" {
			allowed = append(allowed, session.Kind)
		}
		_, ingestErr = s.ingest.Ingest(heartbeatCtx, assembledPath, ingest.Options{
			OriginalName:     session.Filename,
			Visibility:       session.Visibility,
			AllowedKinds:     allowed,
			UploadSessionID:  uploadID,
			FinishClaimToken: token,
		})
		if ingestErr == nil {
			s.logger.Info("upload completed", "uploadId", uploadID)
			return
		}
	}
	finishErr := assembleErr
	if finishErr == nil {
		finishErr = ingestErr
	}
	if heartbeatCtx.Err() != nil || errors.Is(finishErr, context.Canceled) ||
		errors.Is(finishErr, context.DeadlineExceeded) || errors.Is(finishErr, store.ErrUploadLeaseLost) ||
		errors.Is(finishErr, store.ErrPendingPublicationConflict) {
		// Leave the lease to expire for a bounded retry/takeover.
		return
	}
	failCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, failErr := s.db.FailFinishingUpload(failCtx, uploadID, token, finishErr.Error()); failErr != nil {
		s.logger.Warn("record upload failure failed", "uploadId", uploadID, "err", failErr)
	}
	if apiErr := new(apierr.Error); errors.As(finishErr, &apiErr) && apiErr.Status < 500 {
		s.logger.Warn("upload finish rejected", "uploadId", uploadID, "err", finishErr)
	} else {
		var roleErr *store.QueueFullError
		if errors.As(finishErr, &roleErr) {
			s.logger.Warn("upload finish deferred by queue", "uploadId", uploadID, "role", roleErr.Role, "err", finishErr)
		} else {
			s.logger.Error("upload finish failed", "uploadId", uploadID, "err", finishErr)
		}
	}
}

func startLeaseHeartbeat(
	ctx context.Context,
	lock *store.HeldLock,
	uploadID, token string,
	ttl time.Duration,
) context.Context {
	if lock == nil || token == "" {
		return ctx
	}
	return lock.StartHeartbeat(ctx, func(attemptCtx context.Context, conn *pgx.Conn) error {
		return store.RenewUploadLeaseOnConn(attemptCtx, conn, uploadID, token, "finish", ttl)
	})
}

func (s *Service) assembleChunks(ctx context.Context, session *store.UploadSession) (string, error) {
	chunks, err := s.db.ListUploadChunks(ctx, session.UploadID)
	if err != nil {
		return "", err
	}
	token, err := randomToken()
	if err != nil {
		return "", err
	}
	workDir, err := s.storage.TokenWorkDir(token)
	if err != nil {
		return "", err
	}
	outputPath := filepath.Join(workDir, "source")
	output, err := os.OpenFile(outputPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		_ = s.storage.RemoveTree(workDir)
		return "", err
	}
	success := false
	defer func() {
		_ = output.Close()
		if !success {
			_ = s.storage.RemoveTree(workDir)
		}
	}()
	var expectedOffset int64
	for _, chunk := range chunks {
		if chunk.Offset != expectedOffset {
			return "", fmt.Errorf("upload chunk ledger gap at offset %d", expectedOffset)
		}
		absPath, err := s.storage.AbsTmpPath(chunk.FileName)
		if err != nil {
			return "", err
		}
		info, err := os.Stat(absPath)
		if err != nil || info.IsDir() || info.Size() != chunk.Length {
			if err == nil {
				err = errors.New("chunk size mismatch")
			}
			return "", fmt.Errorf("verify chunk %d: %w", chunk.Offset, err)
		}
		input, err := os.Open(absPath)
		if err != nil {
			return "", err
		}
		digest := sha256.New()
		written, copyErr := io.Copy(io.MultiWriter(output, digest), io.LimitReader(input, chunk.Length+1))
		closeErr := input.Close()
		if copyErr != nil {
			return "", copyErr
		}
		if closeErr != nil {
			return "", closeErr
		}
		if written != chunk.Length {
			return "", fmt.Errorf("chunk %d length mismatch", chunk.Offset)
		}
		if hex.EncodeToString(digest.Sum(nil)) != chunk.SHA256 {
			return "", fmt.Errorf("chunk %d hash mismatch", chunk.Offset)
		}
		expectedOffset += chunk.Length
	}
	if expectedOffset != session.DeclaredBytes || expectedOffset != session.BytesReceived {
		return "", fmt.Errorf("upload chunks total %d does not match declared %d", expectedOffset, session.DeclaredBytes)
	}
	if err := output.Close(); err != nil {
		return "", err
	}
	success = true
	return outputPath, nil
}

// SweepUploads expires lapsed sessions and removes terminal sessions/chunks
// after the retention/grace windows. It is invoked only by the maintenance
// leader.
func (s *Service) SweepUploads(ctx context.Context) (int, error) {
	if _, err := s.db.ExpireLapsedUploadSessions(ctx); err != nil {
		return 0, err
	}
	sessions, err := s.db.ListTerminalUploadSessionsForCleanup(ctx, 10*time.Minute)
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, session := range sessions {
		if ctx.Err() != nil {
			return removed, ctx.Err()
		}
		lock, err := s.db.AcquireUploadLock(ctx, session.UploadID)
		if err != nil {
			continue
		}
		chunks, clearErr := s.db.ClearUploadChunksUnderLease(ctx, session.UploadID)
		if clearErr == nil {
			for _, chunk := range chunks {
				if abs, pathErr := s.storage.AbsTmpPath(chunk.FileName); pathErr == nil {
					_ = s.storage.RemoveFileAndSync(abs)
				}
			}
			if dirRel, dirErr := s.storage.UploadScratchRel(session.UploadID, "cleanup-token"); dirErr == nil {
				if sessionDir, absErr := s.storage.AbsTmpPath(dirRel); absErr == nil {
					_ = s.storage.RemoveTree(strings.TrimSuffix(sessionDir, "/cleanup-token"))
				}
			}
			removed++
		}
		_ = lock.Release()
	}
	return removed, nil
}
