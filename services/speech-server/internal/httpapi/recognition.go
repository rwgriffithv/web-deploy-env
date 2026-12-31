package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcontract"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/phrases"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/protocol"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/session"
)

const (
	// recognitionHandshakeTimeout bounds the wait for the first client
	// message after the upgrade.
	recognitionHandshakeTimeout = 10 * time.Second
	// recognitionWriteTimeout bounds one server frame write.
	recognitionWriteTimeout = 10 * time.Second
	// recognitionPingInterval is the WebSocket control-ping cadence. It is
	// separate from the application ping/pong heartbeat. Cloudflare WARP
	// proxy mode closes idle connections after roughly 10 seconds, so the old
	// 30-second interval left an idle recognition socket dead.
	recognitionPingInterval = 5 * time.Second
	// recognitionPingTimeout bounds one WebSocket control ping. A half-open
	// socket is released within roughly 20 seconds (one interval plus the
	// timeout) of its last pong and well before the idle timeout.
	recognitionPingTimeout = 15 * time.Second
	// maxStreamCapabilities is the recognition endpoint's bearer cap: one
	// each of speech_stt, speech_interrupt, and speech_phrases.
	maxStreamCapabilities = 3
	// recognitionIDBytes is the random session identifier size.
	recognitionIDBytes = 16
)

// recognition serves GET /speech/recognition: it authenticates the capability
// subprotocols and origin, upgrades, validates the start message, and bridges
// the WebSocket to one session. Every failure after the upgrade is a
// structured protocol error event followed by a close, never an HTTP error.
func (s *Server) recognition(w http.ResponseWriter, r *http.Request) {
	if s.verifier == nil || s.engine == nil || s.manager == nil || s.registry == nil {
		s.writeJSON(w, http.StatusServiceUnavailable, errorResponse{Error: "recognition_unavailable"})
		return
	}
	if !s.originAllowed(r) {
		s.writeJSON(w, http.StatusForbidden, errorResponse{Error: "forbidden_origin"})
		return
	}
	tokens, err := streamTokens(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	grants, err := s.verifyStreamCapabilities(r.Context(), tokens)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	sessionID, err := newRecognitionID()
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols: []string{protocol.Subprotocol},
		// originAllowed already compared Origin exactly with the public
		// origin. Behind Caddy the request Host is the backend address, not
		// the public origin, so the library's host-based check cannot be used.
		InsecureSkipVerify: true,
		CompressionMode:    websocket.CompressionDisabled,
	})
	if err != nil {
		return // Accept already wrote the HTTP error.
	}
	defer func() { _ = conn.CloseNow() }()
	if !s.trackConn(conn) {
		return
	}
	defer s.untrackConn(conn)

	limit := s.settings.Int("max_frame_bytes")
	if limit < protocol.MaxTextFrameBytes {
		limit = protocol.MaxTextFrameBytes
	}
	// One byte above the largest validated frame lets the reader deliver an
	// oversized application frame to Submit, which rejects it with
	// frame_too_large, instead of the library dropping the connection with
	// StatusMessageTooBig before validation.
	conn.SetReadLimit(int64(limit + 1))

	s.serveRecognition(r.Context(), conn, grants, sessionID)
}

// originAllowed applies the exact public-origin check. Browsers always send
// Origin on a WebSocket handshake; an absent header is accepted for non-browser
// scripted clients. A present Origin must match exactly.
func (s *Server) originAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	return origin == "" || origin == s.cfg.PublicOrigin
}

// streamTokens parses the comma-separated subprotocol list. It requires
// speech.v1 and one to three bearer.<jwt> entries.
func streamTokens(r *http.Request) ([]string, error) {
	entries := splitSubprotocols(r.Header.Values("Sec-WebSocket-Protocol"))
	hasProtocol := false
	tokens := make([]string, 0, maxStreamCapabilities)
	for _, entry := range entries {
		switch {
		case entry == protocol.Subprotocol:
			hasProtocol = true
		case strings.HasPrefix(entry, protocol.BearerPrefix):
			token := strings.TrimSpace(strings.TrimPrefix(entry, protocol.BearerPrefix))
			if token == "" {
				return nil, newAPIError(http.StatusBadRequest, "invalid_subprotocol")
			}
			tokens = append(tokens, token)
		}
	}
	if !hasProtocol || len(tokens) == 0 || len(tokens) > maxStreamCapabilities {
		return nil, newAPIError(http.StatusBadRequest, "invalid_subprotocol")
	}
	return tokens, nil
}

// splitSubprotocols flattens repeated header lines and comma-separated entries.
func splitSubprotocols(values []string) []string {
	var entries []string
	for _, value := range values {
		for _, entry := range strings.Split(value, ",") {
			if entry = strings.TrimSpace(entry); entry != "" {
				entries = append(entries, entry)
			}
		}
	}
	return entries
}

// verifyStreamCapabilities verifies every bearer token and then the cross-grant
// rules. Verification failures map to the media-style HTTP contract:
// capability_required/invalid_capability are 401 and auth_unavailable is 503.
func (s *Server) verifyStreamCapabilities(ctx context.Context, tokens []string) ([]*authcap.StreamGrant, error) {
	grants := make([]*authcap.StreamGrant, 0, len(tokens))
	for _, token := range tokens {
		grant, err := s.verifier.VerifyStream(ctx, token)
		if err != nil {
			switch {
			case errors.Is(err, authcap.ErrUnavailable):
				return nil, newAPIError(http.StatusServiceUnavailable, "auth_unavailable")
			case errors.Is(err, authcap.ErrRequired):
				return nil, newAPIError(http.StatusUnauthorized, "capability_required")
			default:
				return nil, newAPIError(http.StatusUnauthorized, "invalid_capability")
			}
		}
		grants = append(grants, grant)
	}
	return validateStreamGrants(grants)
}

// validateStreamGrants rejects duplicate purposes or JTIs and grants that do
// not share one subject, client, and auth session. session.New rechecks these
// rules; failing here keeps the handshake a structured HTTP error.
func validateStreamGrants(grants []*authcap.StreamGrant) ([]*authcap.StreamGrant, error) {
	if len(grants) == 0 || len(grants) > maxStreamCapabilities {
		return nil, newAPIError(http.StatusBadRequest, "invalid_capability")
	}
	first := grants[0]
	purposes := make(map[string]struct{}, len(grants))
	jtis := make(map[string]struct{}, len(grants))
	for _, grant := range grants {
		if grant == nil || grant.JTI == "" {
			return nil, newAPIError(http.StatusBadRequest, "invalid_capability")
		}
		if _, duplicate := purposes[grant.Purpose]; duplicate {
			return nil, newAPIError(http.StatusBadRequest, "invalid_capability")
		}
		purposes[grant.Purpose] = struct{}{}
		if _, duplicate := jtis[grant.JTI]; duplicate {
			return nil, newAPIError(http.StatusBadRequest, "invalid_capability")
		}
		jtis[grant.JTI] = struct{}{}
		if grant.Subject != first.Subject || grant.ClientID != first.ClientID || grant.SessionID != first.SessionID {
			return nil, newAPIError(http.StatusBadRequest, "invalid_capability")
		}
	}
	return grants, nil
}

// resolveStreamProfiles pins one profile snapshot per presented phrase-bearing
// grant from that grant's claim. It returns the protocol error code and the
// failing purpose/profile ID when any snapshot cannot be used. Precedence is
// deterministic across all presented phrase-bearing grants: disabled wins over
// unknown/invalid, which wins over no_phrase_profile only when the deployment
// has no enabled profile at all.
func (s *Server) resolveStreamProfiles(grants []*authcap.StreamGrant) (
	interruptProfile, phrasesProfile *session.ProfileSnapshot,
	code protocol.ErrorCode,
	failurePurpose, failureProfile string,
) {
	var disabledPurpose, disabledProfile string
	var unknownPurpose, unknownProfile string
	unknown := false
	for _, grant := range grants {
		if grant.Purpose != authcontract.PurposeInterrupt && grant.Purpose != authcontract.PurposePhrases {
			continue
		}
		snapshot, ok := s.profiles.Snapshot(grant.PhraseProfile)
		if !ok {
			unknown = true
			if unknownPurpose == "" {
				unknownPurpose, unknownProfile = grant.Purpose, grant.PhraseProfile
			}
			continue
		}
		err := snapshot.Profile.ValidateForSession()
		if errors.Is(err, phrases.ErrProfileDisabled) {
			if disabledPurpose == "" {
				disabledPurpose, disabledProfile = grant.Purpose, grant.PhraseProfile
			}
			continue
		}
		if err != nil {
			unknown = true
			if unknownPurpose == "" {
				unknownPurpose, unknownProfile = grant.Purpose, grant.PhraseProfile
			}
			continue
		}
		if grant.Purpose == authcontract.PurposeInterrupt {
			interruptProfile = snapshot
		} else {
			phrasesProfile = snapshot
		}
	}
	if disabledPurpose != "" {
		return nil, nil, protocol.ErrorCodeProfileDisabled, disabledPurpose, disabledProfile
	}
	if unknown {
		if s.profiles.HasUsable() {
			return nil, nil, protocol.ErrorCodeUnknownPhraseProfile, unknownPurpose, unknownProfile
		}
		return nil, nil, protocol.ErrorCodeNoPhraseProfile, unknownPurpose, unknownProfile
	}
	return interruptProfile, phrasesProfile, "", "", ""
}

// profileID returns a snapshot's profile ID or the empty string.
func profileID(snapshot *session.ProfileSnapshot) string {
	if snapshot == nil {
		return ""
	}
	return snapshot.Profile.ID
}

// newRecognitionID returns a process-unique session identifier.
func newRecognitionID() (string, error) {
	raw := make([]byte, recognitionIDBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

// serveRecognition owns one upgraded connection: the start handshake, the
// session, and the reader/writer/ping bridge.
func (s *Server) serveRecognition(parent context.Context, conn *websocket.Conn, grants []*authcap.StreamGrant, sessionID string) {
	start, ok := readStart(parent, conn)
	if !ok {
		return
	}

	jtis := make([]string, 0, len(grants))
	for _, grant := range grants {
		jtis = append(jtis, grant.JTI)
	}
	// Resolve one pinned profile snapshot per presented phrase-bearing grant.
	// The handshake owns snapshot existence/enabled/validity errors; no partial
	// grant set is silently accepted.
	interruptProfile, phrasesProfile, profileCode, failurePurpose, failureProfile := s.resolveStreamProfiles(grants)
	if profileCode != "" {
		s.logger.Warn("recognition handshake profile error",
			"purpose", failurePurpose,
			"profile", failureProfile,
			"code", string(profileCode))
		writeProtocolError(parent, conn, profileCode)
		closeProtocolError(conn)
		return
	}

	sess, err := session.New(session.Options{
		ID:               sessionID,
		Subject:          grants[0].Subject,
		Grants:           grants,
		JTIs:             jtis,
		Registry:         s.registry,
		Claims:           s.claims,
		Settings:         s.settings,
		Engine:           s.engine,
		Manager:          s.manager,
		InterruptProfile: interruptProfile,
		PhrasesProfile:   phrasesProfile,
		Start:            start,
	})
	if err != nil {
		writeProtocolError(parent, conn, session.CodeOf(err))
		closeProtocolError(conn)
		return
	}

	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	// Server.Close cancels the base context so long-lived sessions do not pin
	// a draining process.
	stopBase := context.AfterFunc(s.baseCtx, cancel)
	defer stopBase()

	bridge := &recognitionBridge{
		conn:   conn,
		parent: parent,
		ctx:    ctx,
		cancel: cancel,
	}
	interruptProfileID := profileID(interruptProfile)
	phrasesProfileID := profileID(phrasesProfile)
	started := time.Now()
	s.logRecognitionOpen(sessionID, grants, start, interruptProfileID, phrasesProfileID)

	defer func() {
		cancel()
		sess.Close()
		bridge.wg.Wait()
		stats := sess.Stats()
		s.logRecognitionClose(sessionID, grants, start, interruptProfileID, phrasesProfileID, started, bridge, stats)
	}()

	go sess.Run(ctx)

	bridge.wg.Add(2)
	go bridge.writeEvents(sess)
	go bridge.ping()

	bridge.readInputs(sess)
	if bridge.errorCode() != "" {
		// readInputs (or the writer) already sent one structured error. Close
		// with a policy status; the deferred teardown releases the JTIs and
		// the manager slot through Session.Close.
		closeProtocolError(conn)
	}
}

// readStart reads and validates the first message. It returns false after
// sending a protocol error and closing, or when the client left first.
func readStart(ctx context.Context, conn *websocket.Conn) (protocol.StartMessage, bool) {
	readCtx, cancel := context.WithTimeout(ctx, recognitionHandshakeTimeout)
	typ, payload, err := conn.Read(readCtx)
	cancel()
	if err != nil {
		_ = conn.Close(websocket.StatusPolicyViolation, "start timeout")
		return protocol.StartMessage{}, false
	}
	if typ != websocket.MessageText {
		failProtocolHandshake(ctx, conn, protocol.ErrorCodeBadMessage)
		return protocol.StartMessage{}, false
	}
	message, err := protocol.ParseClientMessage(payload)
	if err != nil {
		failProtocolHandshake(ctx, conn, protocol.ErrorCodeOf(err))
		return protocol.StartMessage{}, false
	}
	start, ok := message.(protocol.StartMessage)
	if !ok {
		failProtocolHandshake(ctx, conn, protocol.ErrorCodeBadMessage)
		return protocol.StartMessage{}, false
	}
	return start, true
}

// failProtocolHandshake sends one structured error and closes.
func failProtocolHandshake(ctx context.Context, conn *websocket.Conn, code protocol.ErrorCode) {
	writeProtocolError(ctx, conn, code)
	closeProtocolError(conn)
}

// writeProtocolError sends one error event without internal detail.
func writeProtocolError(ctx context.Context, conn *websocket.Conn, code protocol.ErrorCode) {
	encoded, err := protocol.EncodeEvent(protocol.NewError(code, errorMessage(code)))
	if err != nil {
		return
	}
	writeCtx, cancel := context.WithTimeout(ctx, recognitionWriteTimeout)
	defer cancel()
	_ = conn.Write(writeCtx, websocket.MessageText, encoded)
}

// closeProtocolError closes with a policy status. The reason is fixed and
// never carries audio, transcript, token, or confirmation text.
func closeProtocolError(conn *websocket.Conn) {
	_ = conn.Close(websocket.StatusPolicyViolation, "protocol error")
}

// errorMessage returns a short client-facing message for a stable code. It
// never includes session internals, token claims, profile phrases, or text.
func errorMessage(code protocol.ErrorCode) string {
	switch code {
	case protocol.ErrorCodeBadMessage:
		return "the message could not be processed"
	case protocol.ErrorCodeUnsupportedCodec:
		return "the requested codec is not supported"
	case protocol.ErrorCodeModeNotAllowed:
		return "the requested mode is not authorized"
	case protocol.ErrorCodePurposeNotAllowed:
		return "the presented capability cannot be used here"
	case protocol.ErrorCodePhraseProfileRequired:
		return "phraseProfile is required"
	case protocol.ErrorCodePhraseProfileNotAllowed:
		return "phraseProfile is not allowed"
	case protocol.ErrorCodeNoPhraseProfile:
		return "no phrase profile is available"
	case protocol.ErrorCodeUnknownPhraseProfile:
		return "the phrase profile does not exist"
	case protocol.ErrorCodeProfileDisabled:
		return "the phrase profile is disabled"
	case protocol.ErrorCodeProfileMismatch:
		return "the phrase profile does not match the capability"
	case protocol.ErrorCodeCapabilityExpired:
		return "the capability expired"
	case protocol.ErrorCodeCapabilityInUse:
		return "the capability is in use"
	case protocol.ErrorCodeFrameTooLarge:
		return "the frame is too large"
	case protocol.ErrorCodeQueueOverflow:
		return "the session queue overflowed"
	case protocol.ErrorCodeIdleTimeout:
		return "the session was idle for too long"
	case protocol.ErrorCodeSessionLimit:
		return "the session limit was reached"
	case protocol.ErrorCodeDurationLimit:
		return "the session reached its maximum duration"
	case protocol.ErrorCodeRateLimited:
		return "the session exceeded a rate limit"
	default:
		return "the message could not be processed"
	}
}

// recognitionBridge owns the connection's concurrent writers and the
// non-sensitive accounting used by the open/close logs.
type recognitionBridge struct {
	conn   *websocket.Conn
	parent context.Context // request context, not canceled by cancel
	ctx    context.Context // session lifetime
	cancel context.CancelFunc

	bytesIn  atomic.Int64
	bytesOut atomic.Int64

	codeMu sync.Mutex
	code   protocol.ErrorCode

	writeMu sync.Mutex
	wg      sync.WaitGroup
}

// recordCode keeps the first stable error code for the close log.
func (b *recognitionBridge) recordCode(code protocol.ErrorCode) {
	if code == "" {
		return
	}
	b.codeMu.Lock()
	if b.code == "" {
		b.code = code
	}
	b.codeMu.Unlock()
}

// errorCode returns the recorded stable code, if any.
func (b *recognitionBridge) errorCode() protocol.ErrorCode {
	b.codeMu.Lock()
	defer b.codeMu.Unlock()
	return b.code
}

// writeEvent serializes one text frame with a bounded deadline.
func (b *recognitionBridge) writeEvent(ctx context.Context, event protocol.ServerEvent) error {
	encoded, err := protocol.EncodeEvent(event)
	if err != nil {
		return err
	}
	writeCtx, cancel := context.WithTimeout(ctx, recognitionWriteTimeout)
	defer cancel()
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	if err := b.conn.Write(writeCtx, websocket.MessageText, encoded); err != nil {
		return err
	}
	b.bytesOut.Add(int64(len(encoded)))
	return nil
}

// writeError sends one structured error event using the request context, so a
// canceled session context cannot suppress the final notice.
func (b *recognitionBridge) writeError(code protocol.ErrorCode) {
	b.recordCode(code)
	_ = b.writeEvent(b.parent, protocol.NewError(code, errorMessage(code)))
}

// writeEvents pumps session events to the socket. A write failure cancels and
// closes the session; a closed event channel cancels so the blocked reader
// returns.
func (b *recognitionBridge) writeEvents(sess *session.Session) {
	defer b.wg.Done()
	for event := range sess.Events() {
		if failure, ok := event.(protocol.ErrorEvent); ok {
			b.recordCode(failure.Code)
		}
		if err := b.writeEvent(b.ctx, event); err != nil {
			b.cancel()
			sess.Close()
			return
		}
	}
	b.cancel()
}

// ping sends the WebSocket control ping. It is not the application ping/pong.
func (b *recognitionBridge) ping() {
	defer b.wg.Done()
	ticker := time.NewTicker(recognitionPingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-b.ctx.Done():
			return
		case <-ticker.C:
			pingCtx, cancel := context.WithTimeout(b.ctx, recognitionPingTimeout)
			err := b.conn.Ping(pingCtx)
			cancel()
			if err != nil {
				b.cancel()
				return
			}
		}
	}
}

// readInputs reads frames until the client closes, the context is canceled, or
// a validation error is sent. Binary frames are audio; text frames are parsed
// controls.
func (b *recognitionBridge) readInputs(sess *session.Session) {
	for {
		typ, payload, err := b.conn.Read(b.ctx)
		if err != nil {
			return
		}
		b.bytesIn.Add(int64(len(payload)))
		var ok bool
		switch typ {
		case websocket.MessageBinary:
			ok = b.submit(sess, session.AudioInput(payload))
		case websocket.MessageText:
			ok = b.handleText(sess, payload)
		default:
			b.writeError(protocol.ErrorCodeBadMessage)
			return
		}
		if !ok {
			return
		}
	}
}

// handleText parses one control. A second start is a protocol error.
func (b *recognitionBridge) handleText(sess *session.Session, payload []byte) bool {
	message, err := protocol.ParseClientMessage(payload)
	if err != nil {
		b.writeError(protocol.ErrorCodeOf(err))
		return false
	}
	switch typed := message.(type) {
	case protocol.StartMessage:
		b.writeError(protocol.ErrorCodeBadMessage)
		return false
	case protocol.ModeMessage:
		return b.submit(sess, session.ModeInput(typed.Mode))
	case protocol.ResetMessage:
		return b.submit(sess, session.ResetInput())
	case protocol.GapMessage:
		return b.submit(sess, session.GapInput(typed.DroppedMs))
	case protocol.PingMessage:
		id := int64(0)
		if typed.ID != nil {
			id = *typed.ID
		}
		return b.submit(sess, session.PingInput(id))
	default:
		b.writeError(protocol.ErrorCodeBadMessage)
		return false
	}
}

// submit enqueues one input. ErrClosed exits quietly; any other failure sends
// its stable code (ErrQueueFull maps to queue_overflow through CodeOf).
func (b *recognitionBridge) submit(sess *session.Session, input session.Input) bool {
	err := sess.Submit(input)
	if err == nil {
		return true
	}
	if errors.Is(err, session.ErrClosed) {
		return false
	}
	b.writeError(session.CodeOf(err))
	return false
}

// logRecognitionOpen logs one open line per session. It never includes the
// subject, tokens, claims, audio, transcript, or phrase text.
func (s *Server) logRecognitionOpen(sessionID string, grants []*authcap.StreamGrant, start protocol.StartMessage, interruptProfileID, phrasesProfileID string) {
	args := []any{
		"session", sessionID,
		"modes", grantModes(grants),
		"codec", string(start.Codec),
	}
	if interruptProfileID != "" {
		args = append(args, "interrupt_profile", interruptProfileID)
	}
	if phrasesProfileID != "" {
		args = append(args, "phrases_profile", phrasesProfileID)
	}
	s.logger.Info("recognition session open", args...)
}

// logRecognitionClose logs one close line per session with duration, byte
// counts, and the stable error code when one occurred.
func (s *Server) logRecognitionClose(sessionID string, grants []*authcap.StreamGrant, start protocol.StartMessage, interruptProfileID, phrasesProfileID string, started time.Time, bridge *recognitionBridge, stats session.MonitorStats) {
	args := []any{
		"session", sessionID,
		"modes", grantModes(grants),
		"codec", string(start.Codec),
		"duration_ms", time.Since(started).Milliseconds(),
		"bytes_in", bridge.bytesIn.Load(),
		"bytes_out", bridge.bytesOut.Load(),
		"monitor_candidates", stats.Candidates,
		"confirm_accepted", stats.ConfirmAccepted,
		"confirm_rejected", stats.ConfirmRejected,
		"confirm_timeouts", stats.ConfirmTimeouts,
		"confirm_budget_suppressed", stats.ConfirmBudgetSuppressed,
		"monitor_decode_max_ms", stats.MaxDecodeMs,
	}
	if interruptProfileID != "" {
		args = append(args, "interrupt_profile", interruptProfileID)
	}
	if phrasesProfileID != "" {
		args = append(args, "phrases_profile", phrasesProfileID)
	}
	if code := bridge.errorCode(); code != "" {
		args = append(args, "code", string(code))
	}
	s.logger.Info("recognition session close", args...)
}

// grantModes returns the authorized recognition modes in canonical order.
func grantModes(grants []*authcap.StreamGrant) []string {
	var stt, interrupt, phrases bool
	for _, grant := range grants {
		switch grant.Purpose {
		case authcontract.PurposeSTT:
			stt = true
		case authcontract.PurposeInterrupt:
			interrupt = true
		case authcontract.PurposePhrases:
			phrases = true
		}
	}
	modes := make([]string, 0, 3)
	if stt {
		modes = append(modes, string(protocol.ModeSTT))
	}
	if interrupt {
		modes = append(modes, string(protocol.ModeInterrupt))
	}
	if phrases {
		modes = append(modes, string(protocol.ModePhrases))
	}
	return modes
}
