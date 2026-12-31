package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/audio"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/tts"
)

const (
	// maxSynthesisChars is the absolute per-request character ceiling. The
	// live setting and the capability claim can only lower it.
	maxSynthesisChars = 4000
	// defaultSynthesisBodyBytes and defaultSynthesisTimeouts keep a
	// partially populated test configuration safe; production values come
	// from config.Load.
	defaultSynthesisBodyBytes = 32768
	defaultSynthesisTimeout   = 120 * time.Second
	defaultSynthesisWriteIdle = 30 * time.Second
	synthesisFrameAudio       = 0x01
	synthesisFrameComplete    = 0x02
	synthesisFrameError       = 0x03
	synthesisFrameHeaderBytes = 4
	maxSynthesisFramePayload  = 1<<24 - 1
	synthesisFrameDurationMs  = 20
	synthesisFailureCode      = "synthesis_failed"
)

// Synthesizer is the engine surface the synthesis handler needs. The
// production implementation is *tts.Engine; tests substitute a fake.
type Synthesizer interface {
	Synthesize(ctx context.Context, text string, speed float64, sink tts.Sink) error
}

// synthesisRequest is the strict request body. There is no voice or format
// selection: the deployment pins one voice and Opus is the only transport.
type synthesisRequest struct {
	Text string `json:"text"`
}

// synthesize serves POST /speech/synthesis. It verifies one speech_tts
// capability, admits the request into the single synthesis slot, and streams
// framed audio. Every failure before the headers is a JSON error; a failure
// after the headers is a typed error frame, never a completed stream.
func (s *Server) synthesize(w http.ResponseWriter, r *http.Request) {
	if s.tts == nil || s.verifier == nil {
		s.writeJSON(w, http.StatusServiceUnavailable, errorResponse{Error: "synthesis_unavailable"})
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" && origin != s.cfg.PublicOrigin {
		s.writeJSON(w, http.StatusForbidden, errorResponse{Error: "forbidden"})
		return
	}
	token, ok := bearerCredential(r)
	if !ok {
		s.writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "unauthorized"})
		return
	}
	grant, err := s.verifier.VerifySynthesis(r.Context(), token)
	if err != nil {
		if errors.Is(err, authcap.ErrUnavailable) {
			s.writeJSON(w, http.StatusServiceUnavailable, errorResponse{Error: "auth_unavailable"})
			return
		}
		s.writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "unauthorized"})
		return
	}
	// v1 accepts only session-minted capabilities for a signed-in user.
	if grant == nil || grant.JTI == "" || !grant.SessionMinted() ||
		!strings.HasPrefix(grant.Subject, "user:") {
		s.writeJSON(w, http.StatusForbidden, errorResponse{Error: "forbidden"})
		return
	}
	request, apiErr := s.parseSynthesisRequest(w, r, grant)
	if apiErr != nil {
		s.writeJSON(w, apiErr.Status, errorResponse{Error: apiErr.Code})
		return
	}

	if !s.synthesisGate.admit(r.Context()) {
		if r.Context().Err() != nil {
			return // client gone while queued; no response to write
		}
		w.Header().Set("Retry-After", "1")
		s.writeJSON(w, http.StatusServiceUnavailable, errorResponse{Error: "tts_busy"})
		return
	}
	defer s.synthesisGate.release()

	now := s.nowTime()
	expiresAt := time.Time{}
	if grant.ExpiresAt > 0 {
		expiresAt = time.Unix(grant.ExpiresAt, 0)
		if !now.Before(expiresAt) {
			s.writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "unauthorized"})
			return
		}
	}
	charged, chargeErr := s.store.ChargeSynthesis(r.Context(), grant.JTI, grant.Subject, grant.MaxRequests, expiresAt)
	if chargeErr != nil {
		s.writeJSON(w, http.StatusServiceUnavailable, errorResponse{Error: "database_unavailable"})
		return
	}
	switch charged.Code {
	case "rate_limited":
		retry := charged.RetryAfterSeconds
		if retry < 1 {
			retry = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		s.writeJSON(w, http.StatusTooManyRequests, errorResponse{Error: charged.Code})
		return
	case "tts_request_limit":
		s.writeJSON(w, http.StatusTooManyRequests, errorResponse{Error: charged.Code})
		return
	case "expired":
		s.writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "unauthorized"})
		return
	case "":
	default:
		s.writeJSON(w, http.StatusServiceUnavailable, errorResponse{Error: "database_unavailable"})
		return
	}
	_ = now

	timeout := s.cfg.TTSRequestTimeout
	if timeout <= 0 {
		timeout = defaultSynthesisTimeout
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	// Server.Close cancels the base context during shutdown so a long
	// synthesis does not pin the draining process.
	stopBase := context.AfterFunc(s.baseCtx, cancel)
	defer stopBase()

	contentType := "application/vnd.speech.opus-frames"
	sampleRate := audio.SynthesisOpusSampleRate
	header := w.Header()
	header.Set("Content-Type", contentType)
	header.Set("Cache-Control", "no-store")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("X-Speech-Sample-Rate", strconv.Itoa(sampleRate))
	header.Set("X-Speech-Channels", "1")
	header.Set("X-Speech-Frame-Ms", strconv.Itoa(synthesisFrameDurationMs))
	w.WriteHeader(http.StatusOK)

	writeIdle := s.cfg.TTSWriteIdleTimeout
	if writeIdle <= 0 {
		writeIdle = defaultSynthesisWriteIdle
	}
	writer := &synthesisWriter{
		w:          w,
		controller: http.NewResponseController(w),
		idle:       writeIdle,
	}
	chars := len([]rune(request.Text))
	started := time.Now()
	var (
		frames     int
		audioBytes int64
		writeErr   error
	)
	sink := func(payload []byte) error {
		if writeErr != nil {
			return writeErr
		}
		if err := writer.writeFrame(synthesisFrameAudio, payload); err != nil {
			writeErr = err
			return err
		}
		frames++
		audioBytes += int64(len(payload))
		return nil
	}
	synthErr := s.tts.Synthesize(ctx, request.Text, s.settings.Float("tts_speed"), sink)
	if writeErr != nil {
		// The client disconnected or stalled. That is not a server error and
		// is logged without the input text.
		s.logSynthesis(grant, chars, audioBytes, frames, started, "client_disconnected")
		return
	}
	if synthErr != nil {
		if errors.Is(synthErr, context.Canceled) && r.Context().Err() != nil {
			s.logSynthesis(grant, chars, audioBytes, frames, started, "client_cancelled")
			return
		}
		if errors.Is(synthErr, context.Canceled) && s.baseCtx.Err() != nil {
			s.logSynthesis(grant, chars, audioBytes, frames, started, "server_shutdown")
			return
		}
		payload, _ := json.Marshal(errorResponse{Error: synthesisFailureCode})
		_ = writer.writeFrame(synthesisFrameError, payload)
		s.logSynthesis(grant, chars, audioBytes, frames, started, synthesisFailureCode)
		return
	}
	if err := writer.writeFrame(synthesisFrameComplete, nil); err != nil {
		s.logSynthesis(grant, chars, audioBytes, frames, started, "client_disconnected")
		return
	}
	s.logSynthesis(grant, chars, audioBytes, frames, started, "")
}

// parseSynthesisRequest decodes and validates the bounded body. It never
// echoes the text in an error.
func (s *Server) parseSynthesisRequest(
	w http.ResponseWriter,
	r *http.Request,
	grant *authcap.SynthesisGrant,
) (synthesisRequest, *apiError) {
	var request synthesisRequest
	if r.Body == nil {
		return request, newAPIError(http.StatusBadRequest, "invalid_text")
	}
	bodyCap := s.cfg.TTSMaxBodyBytes
	if bodyCap <= 0 {
		bodyCap = defaultSynthesisBodyBytes
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, int64(bodyCap)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return request, newAPIError(http.StatusRequestEntityTooLarge, "too_large")
		}
		return request, newAPIError(http.StatusBadRequest, "invalid_text")
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return request, newAPIError(http.StatusRequestEntityTooLarge, "too_large")
		}
		return request, newAPIError(http.StatusBadRequest, "invalid_text")
	}
	request.Text = strings.TrimSpace(request.Text)
	if request.Text == "" {
		return request, newAPIError(http.StatusBadRequest, "invalid_text")
	}
	for _, char := range request.Text {
		if unicode.IsControl(char) || char == '\u2028' || char == '\u2029' {
			return request, newAPIError(http.StatusBadRequest, "invalid_text")
		}
	}
	limit := grant.MaxChars
	if live := s.settings.Int("tts_max_chars"); live < limit {
		limit = live
	}
	if limit > maxSynthesisChars {
		limit = maxSynthesisChars
	}
	if limit < 1 {
		limit = 1
	}
	if len([]rune(request.Text)) > limit {
		return request, newAPIError(http.StatusBadRequest, "too_large")
	}
	return request, nil
}

// synthesisWriter writes the type/length framed stream and bounds every write
// with the write-idle timeout.
type synthesisWriter struct {
	w          http.ResponseWriter
	controller *http.ResponseController
	idle       time.Duration
}

func (s *synthesisWriter) writeFrame(kind byte, payload []byte) error {
	if len(payload) > maxSynthesisFramePayload {
		return errors.New("synthesis frame is too large")
	}
	if s.idle > 0 {
		if err := s.controller.SetWriteDeadline(time.Now().Add(s.idle)); err != nil &&
			!errors.Is(err, http.ErrNotSupported) {
			return err
		}
	}
	frame := make([]byte, synthesisFrameHeaderBytes+len(payload))
	frame[0] = kind
	frame[1] = byte(len(payload) >> 16)
	frame[2] = byte(len(payload) >> 8)
	frame[3] = byte(len(payload))
	copy(frame[synthesisFrameHeaderBytes:], payload)
	if _, err := s.w.Write(frame); err != nil {
		return err
	}
	return s.controller.Flush()
}

// logSynthesis records one metadata-only line per admitted request. It never
// includes the input text, its length as content, audio bytes, or a hash.
func (s *Server) logSynthesis(
	grant *authcap.SynthesisGrant,
	chars int,
	audioBytes int64,
	frames int,
	started time.Time,
	code string,
) {
	args := []any{
		"jti", grant.JTI,
		"subject", grant.Subject,
		"chars", chars,
		"bytes", audioBytes,
		"frames", frames,
		"duration_ms", time.Since(started).Milliseconds(),
	}
	if code != "" {
		args = append(args, "code", code)
	}
	s.logger.Info("synthesis", args...)
}
