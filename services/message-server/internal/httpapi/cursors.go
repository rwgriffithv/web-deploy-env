package httpapi

import (
	"errors"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/cursor"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"
)

func mapCursorDecodeError(err error) error {
	if errors.Is(err, cursor.ErrInvalid) {
		return apierr.New(400, "invalid_cursor")
	}
	return err
}

func (s *Server) encodeCreatedCursor(route string, position store.Cursor) (string, error) {
	return s.cursors.SealCreated(route, cursor.CreatedPosition{
		CreatedAt: position.CreatedAt,
		ID:        position.ID,
	})
}

func (s *Server) decodeCreatedCursor(route, raw string) (*store.Cursor, error) {
	position, err := s.cursors.OpenCreated(route, raw)
	if err != nil {
		return nil, mapCursorDecodeError(err)
	}
	return &store.Cursor{CreatedAt: position.CreatedAt, ID: position.ID}, nil
}

func (s *Server) encodeInboxCursor(seq int64) (string, error) {
	return s.cursors.SealInbox(seq)
}

func (s *Server) decodeInboxCursor(raw string) (*store.SeqCursor, error) {
	seq, err := s.cursors.OpenInbox(raw)
	if err != nil {
		return nil, mapCursorDecodeError(err)
	}
	return &store.SeqCursor{Seq: seq}, nil
}

func (s *Server) encodeSeqCursor(route string, seq int64) (string, error) {
	return s.cursors.SealSeq(route, seq)
}

func (s *Server) decodeSeqCursor(route, raw string) (*store.SeqCursor, error) {
	seq, err := s.cursors.OpenSeq(route, raw)
	if err != nil {
		return nil, mapCursorDecodeError(err)
	}
	return &store.SeqCursor{Seq: seq}, nil
}

func (s *Server) encodeAuthSubCursor(route, authSub string) (string, error) {
	return s.cursors.SealAuthSub(route, authSub)
}

func (s *Server) decodeAuthSubCursor(route, raw string) (string, error) {
	authSub, err := s.cursors.OpenAuthSub(route, raw)
	if err != nil {
		return "", mapCursorDecodeError(err)
	}
	return authSub, nil
}

func (s *Server) encodeOutboxCursor(route, messageID string, pos store.OutboxCursorPosition) (string, error) {
	return s.cursors.SealOutbox(route, messageID, pos.Seq)
}

func (s *Server) decodeOutboxCursor(route, messageID, raw string) (*store.OutboxCursorPosition, error) {
	if raw == "" {
		return nil, nil
	}
	seq, err := s.cursors.OpenOutbox(route, messageID, raw)
	if err != nil {
		return nil, mapCursorDecodeError(err)
	}
	return &store.OutboxCursorPosition{Seq: seq}, nil
}

func (s *Server) encodeFanoutCursor(pos store.FanoutJobCursor) (string, error) {
	return s.cursors.SealCreated(cursor.RouteAdminFanout, cursor.CreatedPosition{
		CreatedAt: pos.CreatedAt,
		ID:        pos.MessageID,
	})
}

func (s *Server) decodeFanoutCursor(raw string) (*store.FanoutJobCursor, error) {
	position, err := s.cursors.OpenCreated(cursor.RouteAdminFanout, raw)
	if err != nil {
		return nil, mapCursorDecodeError(err)
	}
	return &store.FanoutJobCursor{CreatedAt: position.CreatedAt, MessageID: position.ID}, nil
}

func (s *Server) encodeEmailJobsCursor(state string, position store.EmailJobCursor) (string, error) {
	return s.cursors.SealEmailJobs(state, cursor.UpdatedPosition{
		UpdatedAt: position.UpdatedAt,
		ID:        position.ID,
	})
}

func (s *Server) decodeEmailJobsCursor(state, raw string) (*store.EmailJobCursor, error) {
	position, err := s.cursors.OpenEmailJobs(state, raw)
	if err != nil {
		return nil, mapCursorDecodeError(err)
	}
	return &store.EmailJobCursor{UpdatedAt: position.UpdatedAt, ID: position.ID}, nil
}
