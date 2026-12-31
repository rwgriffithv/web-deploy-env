// Command smoke is the Phase 1 host smoke client for the speech server. It
// mints short-lived speech capabilities from the auth service, connects one or
// more recognition sessions, streams the checked-in Opus fixtures, and reports
// timings without logging transcripts or tokens.
//
// The command is a host-tooling artifact: it is not built into the release
// image. Run it from the speech-server module (or build the binary and mount
// the fixtures) against a deployment whose backend network is reachable.
package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/protocol"
)

const (
	defaultSpeechURL = "ws://speech:8083"
	defaultAuthURL   = "http://auth:8082"
	defaultAPIURL    = "http://speech:8083"
	defaultProfile   = "interrupt"

	defaultCapabilitySec = 600
	maxCapabilitySec     = 3600
	// capabilityProcessingSec leaves room for recognition and mode switches
	// inside the capability lifetime.
	capabilityProcessingSec = 120
	maxHold                 = time.Duration(maxCapabilitySec-capabilityProcessingSec) * time.Second

	fixtureFrameInterval = 20 * time.Millisecond
	waitReadyTimeout     = 15 * time.Second
	waitFinalTimeout     = 30 * time.Second
	waitPhraseTimeout    = 30 * time.Second
	waitPongTimeout      = 10 * time.Second
	writeTimeout         = 10 * time.Second
	defaultHTTPTimeout   = 15 * time.Second
	maxFixtureBodyBytes  = 64 << 20
)

type config struct {
	authURL          string
	speechURL        string
	host             string
	origin           string
	apiURL           string
	apiToken         string
	clientID         string
	identifier       string
	password         string
	sessionToken     string
	sttToken         string
	interruptToken   string
	profile          string
	sessions         int
	mode             string
	sttFixture       string
	interruptFixture string
	gapMs            int
	hold             time.Duration
	timeout          time.Duration
	jsonOutput       bool
}

func main() {
	if err := run(os.Args[1:], os.LookupEnv); err != nil {
		fmt.Fprintln(os.Stderr, "smoke:", err)
		os.Exit(1)
	}
}

func run(args []string, lookupEnv func(string) (string, bool)) error {
	cfg, err := parseFlags(args, lookupEnv)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), cfg.timeout)
	defer cancel()

	fmt.Printf("speech smoke: sessions=%d mode=%s endpoint=%s\n", cfg.sessions, cfg.mode, endpoint(cfg.speechURL))

	restore := patchLimits(ctx, cfg)
	defer restore()

	auth, err := newAuthenticator(ctx, cfg)
	if err != nil {
		return err
	}

	sttPackets, err := readFixture(cfg.sttFixture, needsSTT(cfg.mode))
	if err != nil {
		return err
	}
	interruptPackets, err := readFixture(cfg.interruptFixture, needsInterrupt(cfg.mode))
	if err != nil {
		return err
	}

	results := make([]sessionResult, cfg.sessions)
	errs := make([]error, cfg.sessions)
	var wg sync.WaitGroup
	for i := 0; i < cfg.sessions; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			tokens, tokenErr := auth.tokensForSession(ctx)
			if tokenErr != nil {
				errs[index] = tokenErr
				return
			}
			result, runErr := runSession(ctx, cfg, index, tokens, sttPackets, interruptPackets)
			results[index] = result
			errs[index] = runErr
		}(i)
	}
	wg.Wait()

	failed := false
	for i, err := range errs {
		if err != nil {
			fmt.Printf("session %d: FAIL after ready=%dms pong=%dms gap=%dms bytes_out=%d: %v\n",
				i+1, results[i].ReadyMs, results[i].PongMs, results[i].GapReadyMs, results[i].BytesOut, err)
			failed = true
			continue
		}
		printResult(i+1, results[i])
		if !results[i].passed(cfg.mode) {
			failed = true
		}
	}
	if cfg.jsonOutput {
		summary := struct {
			Sessions []sessionResult `json:"sessions"`
			Passed   bool            `json:"passed"`
		}{Sessions: results, Passed: !failed}
		encoded, encodeErr := json.Marshal(summary)
		if encodeErr != nil {
			return encodeErr
		}
		fmt.Println(string(encoded))
	}
	if failed {
		return errors.New("one or more smoke sessions failed")
	}
	fmt.Println("PASS")
	return nil
}

func parseFlags(args []string, lookupEnv func(string) (string, bool)) (config, error) {
	cfg := config{
		authURL:          envOr(lookupEnv, "SPEECH_SMOKE_AUTH_URL", defaultAuthURL),
		speechURL:        envOr(lookupEnv, "SPEECH_SMOKE_SPEECH_URL", defaultSpeechURL),
		host:             envOr(lookupEnv, "SPEECH_SMOKE_HOST", ""),
		origin:           envOr(lookupEnv, "SPEECH_SMOKE_ORIGIN", ""),
		apiURL:           envOr(lookupEnv, "SPEECH_SMOKE_API_URL", defaultAPIURL),
		apiToken:         envOr(lookupEnv, "SPEECH_API_TOKEN", ""),
		clientID:         envOr(lookupEnv, "SPEECH_SMOKE_CLIENT_ID", "app"),
		identifier:       envOr(lookupEnv, "SPEECH_SMOKE_IDENTIFIER", ""),
		password:         envOr(lookupEnv, "SPEECH_SMOKE_PASSWORD", ""),
		sessionToken:     envOr(lookupEnv, "SPEECH_SMOKE_SESSION_TOKEN", ""),
		sttToken:         envOr(lookupEnv, "SPEECH_SMOKE_STT_TOKEN", ""),
		interruptToken:   envOr(lookupEnv, "SPEECH_SMOKE_INTERRUPT_TOKEN", ""),
		profile:          envOr(lookupEnv, "SPEECH_INTERRUPT_PROFILE", defaultProfile),
		sessions:         1,
		mode:             "both",
		sttFixture:       "testdata/audio/asr_sentence_48k_mono_stream.opus",
		interruptFixture: "testdata/audio/interrupt_stop_48k_mono_stream.opus",
		gapMs:            120,
		timeout:          5 * time.Minute,
	}

	fs := flag.NewFlagSet("smoke", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&cfg.authURL, "auth-url", cfg.authURL, "auth service base URL (empty when only explicit tokens are used)")
	fs.StringVar(&cfg.speechURL, "speech-url", cfg.speechURL, "speech base URL or full /speech/recognition URL")
	fs.StringVar(&cfg.host, "host", cfg.host, "optional Host header override for a Caddy route check")
	fs.StringVar(&cfg.origin, "origin", cfg.origin, "optional Origin header (must equal PUBLIC_ORIGIN when set)")
	fs.StringVar(&cfg.apiURL, "api-url", cfg.apiURL, "speech management API base URL for a temporary session-limit override")
	fs.StringVar(&cfg.apiToken, "api-token", cfg.apiToken, "speech management API token")
	fs.StringVar(&cfg.clientID, "client-id", cfg.clientID, "first-party auth client id used for login")
	fs.StringVar(&cfg.identifier, "identifier", cfg.identifier, "auth login username (the auth service does not match email addresses)")
	fs.StringVar(&cfg.password, "password", cfg.password, "auth login password")
	fs.StringVar(&cfg.sessionToken, "session-token", cfg.sessionToken, "existing auth session token (skips login)")
	fs.StringVar(&cfg.sttToken, "stt-token", cfg.sttToken, "explicit speech_stt capability (single session only)")
	fs.StringVar(&cfg.interruptToken, "interrupt-token", cfg.interruptToken, "explicit speech_interrupt capability (single session only)")
	fs.StringVar(&cfg.profile, "profile", cfg.profile, "phrase profile id for the speech_interrupt claim")
	fs.IntVar(&cfg.sessions, "sessions", cfg.sessions, "concurrent recognition sessions (1-16)")
	fs.StringVar(&cfg.mode, "mode", cfg.mode, "stt, interrupt, or both")
	fs.StringVar(&cfg.sttFixture, "stt-fixture", cfg.sttFixture, "length-prefixed Opus stream fixture for STT")
	fs.StringVar(&cfg.interruptFixture, "interrupt-fixture", cfg.interruptFixture, "length-prefixed Opus stream fixture for interrupt")
	fs.IntVar(&cfg.gapMs, "gap-ms", cfg.gapMs, "dropped-audio report sent during the STT phase")
	fs.DurationVar(&cfg.hold, "hold", 0, "after recognition, hold the session open with an application ping every 5s (for Cloudflare and WARP idle checks; max 58m)")
	fs.DurationVar(&cfg.timeout, "timeout", cfg.timeout, "overall smoke timeout")
	fs.BoolVar(&cfg.jsonOutput, "json", cfg.jsonOutput, "emit a JSON summary after the human-readable lines")
	fs.Usage = func() {}
	if err := fs.Parse(args); err != nil {
		return config{}, err
	}
	if fs.NArg() != 0 {
		return config{}, fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if cfg.sessions < 1 || cfg.sessions > 16 {
		return config{}, fmt.Errorf("sessions must be between 1 and 16")
	}
	switch cfg.mode {
	case "stt", "interrupt", "both":
	default:
		return config{}, fmt.Errorf("mode must be stt, interrupt, or both")
	}
	if needsInterrupt(cfg.mode) && strings.TrimSpace(cfg.profile) == "" {
		return config{}, fmt.Errorf("a phrase profile is required for interrupt mode")
	}
	if cfg.gapMs < 1 || cfg.gapMs > protocol.MaxGapDroppedMs {
		return config{}, fmt.Errorf("gap-ms must be between 1 and %d", protocol.MaxGapDroppedMs)
	}
	if cfg.timeout <= 0 {
		return config{}, fmt.Errorf("timeout must be positive")
	}
	if cfg.hold < 0 {
		return config{}, fmt.Errorf("hold must not be negative")
	}
	if cfg.hold > maxHold {
		return config{}, fmt.Errorf("hold must be at most %s so the capability lifetime covers processing", maxHold)
	}
	explicit := cfg.sttToken != "" || cfg.interruptToken != ""
	if explicit && cfg.sessions > 1 {
		return config{}, fmt.Errorf("explicit capability tokens are single-session; use auth credentials for multiple sessions")
	}
	if !explicit && cfg.sessionToken == "" && (cfg.identifier == "" || cfg.password == "") {
		return config{}, fmt.Errorf("provide a session token, explicit capabilities, or auth identifier/password")
	}
	return cfg, nil
}

func needsSTT(mode string) bool       { return mode == "stt" || mode == "both" }
func needsInterrupt(mode string) bool { return mode == "interrupt" || mode == "both" }

// capabilitySeconds gives a session enough lifetime for the recognition run
// plus an optional idle hold. The auth purpose caps TTL at maxCapabilitySec.
func capabilitySeconds(hold time.Duration) int {
	seconds := defaultCapabilitySec
	if hold > 0 {
		needed := int(hold.Seconds()) + capabilityProcessingSec
		if needed > seconds {
			seconds = needed
		}
	}
	if seconds > maxCapabilitySec {
		seconds = maxCapabilitySec
	}
	return seconds
}

func envOr(lookupEnv func(string) (string, bool), name, fallback string) string {
	// Empty values are unset, matching the deployment env convention.
	if value, ok := lookupEnv(name); ok && strings.TrimSpace(value) != "" {
		return value
	}
	return fallback
}

func endpoint(base string) string {
	parsed, err := url.Parse(base)
	if err != nil || parsed.Scheme == "" {
		return base
	}
	if parsed.Path == "" || parsed.Path == "/" {
		parsed.Path = "/speech/recognition"
	}
	return parsed.String()
}

// authenticator owns the auth session and mints a fresh pair of capability
// tokens per recognition session. A fresh JTI per session is required because
// the active-session registry rejects concurrent use of one capability.
type authenticator struct {
	client       *http.Client
	authURL      string
	sessionToken string
	seconds      int
	cfg          config
}

func newAuthenticator(ctx context.Context, cfg config) (*authenticator, error) {
	a := &authenticator{
		client:       &http.Client{Timeout: defaultHTTPTimeout},
		authURL:      strings.TrimRight(cfg.authURL, "/"),
		sessionToken: cfg.sessionToken,
		seconds:      capabilitySeconds(cfg.hold),
		cfg:          cfg,
	}
	if cfg.sttToken != "" || cfg.interruptToken != "" {
		if needsSTT(cfg.mode) && cfg.sttToken == "" {
			return nil, errors.New("stt-token is required for stt mode")
		}
		if needsInterrupt(cfg.mode) && cfg.interruptToken == "" {
			return nil, errors.New("interrupt-token is required for interrupt mode")
		}
		return a, nil
	}
	if a.sessionToken != "" {
		return a, nil
	}
	token, err := a.login(ctx)
	if err != nil {
		return nil, err
	}
	a.sessionToken = token
	return a, nil
}

func (a *authenticator) tokensForSession(ctx context.Context) (capabilityTokens, error) {
	var tokens capabilityTokens
	if needsSTT(a.cfg.mode) {
		if a.cfg.sttToken != "" {
			tokens.stt = a.cfg.sttToken
		} else {
			token, err := a.mint(ctx, "speech_stt", map[string]any{
				"max_session_seconds": a.seconds,
			})
			if err != nil {
				return capabilityTokens{}, err
			}
			tokens.stt = token
		}
	}
	if needsInterrupt(a.cfg.mode) {
		if a.cfg.interruptToken != "" {
			tokens.interrupt = a.cfg.interruptToken
		} else {
			token, err := a.mint(ctx, "speech_interrupt", map[string]any{
				"phrase_profile":      a.cfg.profile,
				"max_session_seconds": a.seconds,
			})
			if err != nil {
				return capabilityTokens{}, err
			}
			tokens.interrupt = token
		}
	}
	return tokens, nil
}

func (a *authenticator) login(ctx context.Context) (string, error) {
	body, err := json.Marshal(map[string]string{
		"identifier": a.cfg.identifier,
		"password":   a.cfg.password,
		"clientId":   a.cfg.clientID,
	})
	if err != nil {
		return "", err
	}
	var response struct {
		SessionToken string `json:"sessionToken"`
	}
	if err := a.post(ctx, a.authURL+"/auth/api/v1/sessions", "", body, &response); err != nil {
		return "", fmt.Errorf("auth login: %w", err)
	}
	if response.SessionToken == "" {
		return "", errors.New("auth login returned no session token")
	}
	return response.SessionToken, nil
}

func (a *authenticator) mint(ctx context.Context, purpose string, claims map[string]any) (string, error) {
	body, err := json.Marshal(struct {
		Purpose    string         `json:"purpose"`
		Claims     map[string]any `json:"claims"`
		TTLSeconds int            `json:"ttlSeconds"`
	}{Purpose: purpose, Claims: claims, TTLSeconds: a.seconds})
	if err != nil {
		return "", err
	}
	var response struct {
		Token string `json:"token"`
	}
	if err := a.post(ctx, a.authURL+"/auth/api/v1/capabilities", a.sessionToken, body, &response); err != nil {
		return "", fmt.Errorf("mint %s: %w", purpose, err)
	}
	if response.Token == "" {
		return "", fmt.Errorf("mint %s returned no token", purpose)
	}
	return response.Token, nil
}

func (a *authenticator) post(ctx context.Context, endpoint, bearer string, body []byte, out any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(body)))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	if bearer != "" {
		request.Header.Set("Authorization", "Bearer "+bearer)
	}
	response, err := a.client.Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		// Auth failures are only useful if the operator sees the service's
		// error code (invalid_credentials, invalid_client, rate_limited, ...).
		// Bound and flatten the body so a proxy error page cannot flood the
		// terminal or break the one-line summary.
		detail, _ := io.ReadAll(io.LimitReader(response.Body, 512))
		if message := strings.Join(strings.Fields(string(detail)), " "); message != "" {
			return fmt.Errorf("HTTP %d: %s", response.StatusCode, message)
		}
		return fmt.Errorf("HTTP %d", response.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

type capabilityTokens struct {
	stt       string
	interrupt string
}

type sessionResult struct {
	Session      int   `json:"session"`
	ReadyMs      int64 `json:"readyMs"`
	GapReadyMs   int64 `json:"gapReadyMs,omitempty"`
	FirstTextMs  int64 `json:"firstTextMs,omitempty"`
	FinalMs      int64 `json:"finalMs,omitempty"`
	PhraseMs     int64 `json:"phraseMs,omitempty"`
	PongMs       int64 `json:"pongMs,omitempty"`
	SwitchMs     int64 `json:"switchMs,omitempty"`
	SwitchBackMs int64 `json:"switchBackMs,omitempty"`
	HoldPings    int   `json:"holdPings,omitempty"`
	BytesOut     int64 `json:"bytesOut"`
	BytesIn      int64 `json:"bytesIn"`
	Partials     int   `json:"partials"`
	Finals       int   `json:"finals"`
	Phrases      int   `json:"phrases"`
	Errors       int   `json:"errors"`
}

func (r sessionResult) passed(mode string) bool {
	// A nil session error already implies the ready event arrived. ReadyMs is
	// informational and can legitimately be 0 ms against a local server.
	if r.Errors != 0 {
		return false
	}
	if needsSTT(mode) && r.Finals == 0 {
		return false
	}
	if needsInterrupt(mode) && r.Phrases == 0 {
		return false
	}
	return true
}

type serverEvent struct {
	Type          protocol.MessageType `json:"type"`
	Code          string               `json:"code"`
	Mode          protocol.Mode        `json:"mode"`
	PhraseProfile string               `json:"phraseProfile,omitempty"`
	// At records when the event arrived so latency is measured from the audio
	// that produced it, not from when the client happened to read the queue.
	At time.Time `json:"-"`
	// Text is intentionally absent: the smoke client never retains or prints
	// transcript text.
}

type eventQueue struct {
	mu        sync.Mutex
	events    []serverEvent
	notify    chan struct{}
	done      chan struct{}
	closed    bool
	lastError string
}

func newEventQueue() *eventQueue {
	return &eventQueue{notify: make(chan struct{}, 1), done: make(chan struct{})}
}

func (q *eventQueue) push(event serverEvent) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.events = append(q.events, event)
	if event.Type == protocol.TypeError {
		q.lastError = event.Code
	}
	q.mu.Unlock()
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

// lastErrorCode returns the most recent structured server error, if the read
// goroutine has already delivered it. A write can fail because the server sent
// an error and closed; including the code makes that failure self-explanatory.
func (q *eventQueue) lastErrorCode() string {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.lastError
}

func (q *eventQueue) close() {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		close(q.done)
	}
	q.mu.Unlock()
}

func (q *eventQueue) wait(ctx context.Context, want protocol.MessageType, timeout time.Duration) (serverEvent, error) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		q.mu.Lock()
		for i, event := range q.events {
			if event.Type == protocol.TypeError {
				q.events = append(q.events[:i], q.events[i+1:]...)
				q.mu.Unlock()
				return event, fmt.Errorf("server error: %s", event.Code)
			}
			if event.Type == want {
				q.events = append(q.events[:i], q.events[i+1:]...)
				q.mu.Unlock()
				return event, nil
			}
		}
		closed := q.closed
		q.mu.Unlock()
		if closed {
			return serverEvent{}, fmt.Errorf("connection closed before %s", want)
		}
		select {
		case <-ctx.Done():
			return serverEvent{}, ctx.Err()
		case <-deadline.C:
			return serverEvent{}, fmt.Errorf("timed out waiting for %s", want)
		case <-q.notify:
		case <-q.done:
		}
	}
}

func runSession(ctx context.Context, cfg config, index int, tokens capabilityTokens, sttPackets, interruptPackets [][]byte) (result sessionResult, err error) {
	result = sessionResult{Session: index + 1}
	started := time.Now()

	header := http.Header{}
	if cfg.origin != "" {
		header.Set("Origin", cfg.origin)
	}
	protocols := []string{protocol.Subprotocol}
	if tokens.stt != "" {
		protocols = append(protocols, protocol.BearerPrefix+tokens.stt)
	}
	if tokens.interrupt != "" {
		protocols = append(protocols, protocol.BearerPrefix+tokens.interrupt)
	}
	dialCtx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	conn, response, err := websocket.Dial(dialCtx, endpoint(cfg.speechURL), &websocket.DialOptions{
		Subprotocols: protocols,
		HTTPHeader:   header,
		Host:         cfg.host,
	})
	if err != nil {
		code := ""
		if response != nil {
			code = responseError(response.Body)
		}
		if code != "" {
			return result, fmt.Errorf("dial: HTTP %d %s", response.StatusCode, code)
		}
		return result, fmt.Errorf("dial: %w", err)
	}
	defer func() { _ = conn.CloseNow() }()
	if conn.Subprotocol() != protocol.Subprotocol {
		return result, fmt.Errorf("server selected subprotocol %q", conn.Subprotocol())
	}

	queue := newEventQueue()
	var bytesIn, bytesOut atomic.Int64
	// Populate byte counters on every return path, not only on success, so a
	// failed session still reports how far it got.
	defer func() {
		result.BytesOut = bytesOut.Load()
		result.BytesIn = bytesIn.Load()
	}()
	go readEvents(ctx, conn, queue, &bytesIn)

	initialMode := protocol.ModeSTT
	if cfg.mode == "interrupt" {
		initialMode = protocol.ModeInterrupt
	}
	profile := cfg.profile
	start := protocol.StartMessage{
		Type:       protocol.TypeStart,
		Version:    protocol.Version,
		Mode:       initialMode,
		Codec:      protocol.CodecOpus,
		SampleRate: protocol.OpusSampleRate,
		FrameMs:    20,
	}
	if initialMode != protocol.ModeSTT {
		start.PhraseProfile = &profile
	}
	if err := writeJSON(ctx, conn, start, &bytesOut); err != nil {
		return result, fmt.Errorf("send start: %w", err)
	}
	if _, err := queue.wait(ctx, protocol.TypeReady, waitReadyTimeout); err != nil {
		return result, err
	}
	result.ReadyMs = elapsedMs(started)

	pingID := int64(1)
	if err := writeJSON(ctx, conn, protocol.PingMessage{Type: protocol.TypePing, ID: &pingID}, &bytesOut); err != nil {
		return result, fmt.Errorf("send ping: %w", err)
	}
	if _, err := queue.wait(ctx, protocol.TypePong, waitPongTimeout); err != nil {
		return result, err
	}
	result.PongMs = elapsedMs(started)

	if needsSTT(cfg.mode) {
		prefix := len(sttPackets)
		if prefix > 10 {
			prefix = 10
		}
		if err := sendPackets(ctx, conn, sttPackets[:prefix], &bytesOut); err != nil {
			return result, sendError("send STT prefix", err, queue)
		}
		if err := writeJSON(ctx, conn, protocol.GapMessage{Type: protocol.TypeGap, DroppedMs: cfg.gapMs}, &bytesOut); err != nil {
			return result, sendError("send gap", err, queue)
		}
		if _, err := queue.wait(ctx, protocol.TypeReady, waitReadyTimeout); err != nil {
			return result, err
		}
		result.GapReadyMs = elapsedMs(started)

		audioStart := time.Now()
		if err := sendPackets(ctx, conn, sttPackets, &bytesOut); err != nil {
			return result, sendError("send STT fixture", err, queue)
		}
		if event, err := queue.wait(ctx, protocol.TypePartial, waitFinalTimeout); err == nil {
			result.FirstTextMs = eventLatency(event, audioStart)
			result.Partials++
		}
		event, err := queue.wait(ctx, protocol.TypeFinal, waitFinalTimeout)
		if err != nil {
			return result, err
		}
		result.FinalMs = eventLatency(event, audioStart)
		result.Finals++
	}

	if cfg.mode == "both" {
		if err := writeJSON(ctx, conn, protocol.ModeMessage{Type: protocol.TypeMode, Mode: protocol.ModeInterrupt}, &bytesOut); err != nil {
			return result, fmt.Errorf("switch to interrupt: %w", err)
		}
		if _, err := queue.wait(ctx, protocol.TypeReady, waitReadyTimeout); err != nil {
			return result, err
		}
		result.SwitchMs = elapsedMs(started)
	}

	if needsInterrupt(cfg.mode) {
		phraseStart := time.Now()
		if err := sendPackets(ctx, conn, interruptPackets, &bytesOut); err != nil {
			return result, sendError("send interrupt fixture", err, queue)
		}
		event, err := queue.wait(ctx, protocol.TypePhrase, waitPhraseTimeout)
		if err != nil {
			return result, err
		}
		result.PhraseMs = eventLatency(event, phraseStart)
		result.Phrases++
	}

	if cfg.mode == "both" {
		if err := writeJSON(ctx, conn, protocol.ModeMessage{Type: protocol.TypeMode, Mode: protocol.ModeSTT}, &bytesOut); err != nil {
			return result, fmt.Errorf("switch back to stt: %w", err)
		}
		if _, err := queue.wait(ctx, protocol.TypeReady, waitReadyTimeout); err != nil {
			return result, err
		}
		result.SwitchBackMs = elapsedMs(started)
	}

	if err := writeJSON(ctx, conn, protocol.ResetMessage{Type: protocol.TypeReset}, &bytesOut); err != nil {
		return result, fmt.Errorf("send reset: %w", err)
	}
	if _, err := queue.wait(ctx, protocol.TypeReady, waitReadyTimeout); err != nil {
		return result, err
	}

	if cfg.hold > 0 {
		holdDeadline := time.Now().Add(cfg.hold)
		for time.Now().Before(holdDeadline) {
			pingID++
			if err := writeJSON(ctx, conn, protocol.PingMessage{Type: protocol.TypePing, ID: &pingID}, &bytesOut); err != nil {
				return result, fmt.Errorf("hold ping: %w", err)
			}
			if _, err := queue.wait(ctx, protocol.TypePong, waitPongTimeout); err != nil {
				return result, fmt.Errorf("hold ping: %w", err)
			}
			result.HoldPings++
			sleep := 5 * time.Second
			if remaining := time.Until(holdDeadline); remaining < sleep {
				sleep = remaining
			}
			if sleep > 0 {
				timer := time.NewTimer(sleep)
				select {
				case <-ctx.Done():
					timer.Stop()
					return result, ctx.Err()
				case <-timer.C:
				}
			}
		}
	}

	result.Errors = 0
	_ = conn.Close(websocket.StatusNormalClosure, "smoke complete")
	return result, nil
}

func readEvents(ctx context.Context, conn *websocket.Conn, queue *eventQueue, bytesIn *atomic.Int64) {
	defer queue.close()
	for {
		typ, payload, err := conn.Read(ctx)
		if err != nil {
			return
		}
		bytesIn.Add(int64(len(payload)))
		if typ != websocket.MessageText {
			continue
		}
		var event serverEvent
		if err := json.Unmarshal(payload, &event); err != nil {
			continue
		}
		event.At = time.Now()
		queue.push(event)
	}
}

func writeJSON(ctx context.Context, conn *websocket.Conn, message any, bytesOut *atomic.Int64) error {
	payload, err := json.Marshal(message)
	if err != nil {
		return err
	}
	writeCtx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	if err := conn.Write(writeCtx, websocket.MessageText, payload); err != nil {
		return err
	}
	bytesOut.Add(int64(len(payload)))
	return nil
}

// sendError adds the server's structured error code when one arrived before
// the write failed, so a queue_overflow close is not reported as a bare
// "use of closed network connection".
func sendError(operation string, err error, queue *eventQueue) error {
	if code := queue.lastErrorCode(); code != "" {
		return fmt.Errorf("%s: %w (server code %s)", operation, err, code)
	}
	return fmt.Errorf("%s: %w", operation, err)
}

func sendPackets(ctx context.Context, conn *websocket.Conn, packets [][]byte, bytesOut *atomic.Int64) error {
	ticker := time.NewTicker(fixtureFrameInterval)
	defer ticker.Stop()
	for _, packet := range packets {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		writeCtx, cancel := context.WithTimeout(ctx, writeTimeout)
		err := conn.Write(writeCtx, websocket.MessageBinary, packet)
		cancel()
		if err != nil {
			return err
		}
		bytesOut.Add(int64(len(packet)))
	}
	return nil
}

func readFixture(path string, required bool) ([][]byte, error) {
	if !required {
		return nil, nil
	}
	if path == "" {
		return nil, errors.New("fixture path is empty")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open fixture %s: %w", path, err)
	}
	defer func() { _ = file.Close() }()
	payload, err := io.ReadAll(io.LimitReader(file, maxFixtureBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read fixture %s: %w", path, err)
	}
	if len(payload) > maxFixtureBodyBytes {
		return nil, fmt.Errorf("fixture %s is too large", path)
	}
	packets, err := parsePackets(payload)
	if err != nil {
		return nil, fmt.Errorf("parse fixture %s: %w", path, err)
	}
	return packets, nil
}

// parsePackets decodes the checked-in length-prefixed Opus fixture container:
// uint16 big-endian packet length followed by one raw Opus packet.
func parsePackets(payload []byte) ([][]byte, error) {
	var packets [][]byte
	for offset := 0; offset < len(payload); {
		if offset+2 > len(payload) {
			return nil, errors.New("truncated packet length")
		}
		length := int(binary.BigEndian.Uint16(payload[offset : offset+2]))
		offset += 2
		if length == 0 {
			return nil, errors.New("empty packet")
		}
		if offset+length > len(payload) {
			return nil, errors.New("truncated packet payload")
		}
		packets = append(packets, payload[offset:offset+length])
		offset += length
	}
	if len(packets) == 0 {
		return nil, errors.New("fixture contains no packets")
	}
	return packets, nil
}

func responseError(body io.ReadCloser) string {
	if body == nil {
		return ""
	}
	defer func() { _ = body.Close() }()
	var payload struct {
		Error string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(body, 2048)).Decode(&payload); err != nil {
		return ""
	}
	return payload.Error
}

func elapsedMs(start time.Time) int64 {
	return time.Since(start).Milliseconds()
}

// eventLatency measures a recognition event from the audio that produced it.
// Falls back to the read time for events without an arrival timestamp.
func eventLatency(event serverEvent, start time.Time) int64 {
	if event.At.IsZero() {
		return elapsedMs(start)
	}
	return event.At.Sub(start).Milliseconds()
}

func printResult(index int, result sessionResult) {
	fmt.Printf("session %d: ready=%dms pong=%dms", index, result.ReadyMs, result.PongMs)
	if result.GapReadyMs > 0 {
		fmt.Printf(" gap=%dms", result.GapReadyMs)
	}
	if result.Partials > 0 {
		fmt.Printf(" firstPartial=%dms", result.FirstTextMs)
	}
	if result.Finals > 0 {
		fmt.Printf(" final=%dms", result.FinalMs)
	}
	if result.SwitchMs > 0 {
		fmt.Printf(" interruptReady=%dms", result.SwitchMs)
	}
	if result.Phrases > 0 {
		fmt.Printf(" phrase=%dms", result.PhraseMs)
	}
	if result.SwitchBackMs > 0 {
		fmt.Printf(" sttReady=%dms", result.SwitchBackMs)
	}
	if result.HoldPings > 0 {
		fmt.Printf(" holdPings=%d", result.HoldPings)
	}
	fmt.Printf(" bytesOut=%d bytesIn=%d partials=%d finals=%d phrases=%d\n",
		result.BytesOut, result.BytesIn, result.Partials, result.Finals, result.Phrases)
}

type limitRestore func()

func patchLimits(ctx context.Context, cfg config) limitRestore {
	noop := func() {}
	if cfg.sessions <= 2 || cfg.apiToken == "" {
		if cfg.sessions > 2 {
			fmt.Fprintln(os.Stderr, "smoke: warning: sessions > 2 without -api-token; max_sessions_per_subject may reject sessions")
		}
		return noop
	}
	current, err := getSettings(ctx, cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "smoke: warning: read settings for session-limit override: %v\n", err)
		return noop
	}
	previous := map[string]int{}
	patch := map[string]int{}
	for _, key := range []string{"max_sessions", "max_sessions_per_subject"} {
		value, ok := intSetting(current, key)
		if !ok {
			continue
		}
		previous[key] = value
		if value < cfg.sessions {
			patch[key] = cfg.sessions
		}
	}
	if len(patch) == 0 {
		return noop
	}
	if err := patchSettings(ctx, cfg, patch); err != nil {
		fmt.Fprintf(os.Stderr, "smoke: warning: temporary session-limit override: %v\n", err)
		return noop
	}
	fmt.Fprintf(os.Stderr, "smoke: temporarily raised session limits: %v\n", patch)
	return func() {
		if err := patchSettings(context.Background(), cfg, previous); err != nil {
			fmt.Fprintf(os.Stderr, "smoke: warning: restore session limits: %v\n", err)
		}
	}
}

func getSettings(ctx context.Context, cfg config) (map[string]any, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimRight(cfg.apiURL, "/")+"/speech/api/v1/settings", nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+cfg.apiToken)
	response, err := (&http.Client{Timeout: defaultHTTPTimeout}).Do(request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", response.StatusCode)
	}
	var payload struct {
		Settings map[string]any `json:"settings"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&payload); err != nil {
		return nil, err
	}
	return payload.Settings, nil
}

func patchSettings(ctx context.Context, cfg config, patch map[string]int) error {
	body, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPatch,
		strings.TrimRight(cfg.apiURL, "/")+"/speech/api/v1/settings", strings.NewReader(string(body)))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+cfg.apiToken)
	response, err := (&http.Client{Timeout: defaultHTTPTimeout}).Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", response.StatusCode)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	return nil
}

func intSetting(settings map[string]any, key string) (int, bool) {
	value, ok := settings[key]
	if !ok {
		return 0, false
	}
	switch typed := value.(type) {
	case float64:
		return int(typed), true
	case int:
		return typed, true
	case json.Number:
		parsed, err := typed.Int64()
		return int(parsed), err == nil
	default:
		return 0, false
	}
}
