package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/protocol"
)

// TestRunSessionAgainstFakeServer exercises the smoke client's ordered protocol
// flow without native models: start, ping, gap, STT, mode switch, interrupt, and
// reset.
func TestRunSessionAgainstFakeServer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(fakeRegistrationHandler(t)))
	defer server.Close()

	sttPackets := [][]byte{{1, 2, 3}, {4, 5}}
	interruptPackets := [][]byte{{6, 7}, {8, 9}}
	cfg := config{
		speechURL: server.URL,
		profile:   "interrupt",
		mode:      "both",
		gapMs:     120,
		timeout:   10 * time.Second,
	}
	result, err := runSession(context.Background(), cfg, 0, capabilityTokens{
		stt:       "stt-token",
		interrupt: "interrupt-token",
	}, sttPackets, interruptPackets)
	if err != nil {
		t.Fatal(err)
	}
	// Ready and pong can complete within the same millisecond on the fake
	// server; the gap wait crosses the fixture ticker and is nonzero.
	if result.GapReadyMs == 0 {
		t.Fatalf("missing early timing: %+v", result)
	}
	if result.Finals != 1 || result.Phrases != 1 {
		t.Fatalf("finals = %d, phrases = %d", result.Finals, result.Phrases)
	}
	if result.SwitchMs == 0 || result.SwitchBackMs == 0 {
		t.Fatalf("missing switch timings: %+v", result)
	}
	if result.BytesOut == 0 || result.BytesIn == 0 {
		t.Fatalf("bytes out = %d, in = %d", result.BytesOut, result.BytesIn)
	}
	if !result.passed("both") {
		t.Fatalf("result did not pass: %+v", result)
	}
}

func fakeRegistrationHandler(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			Subprotocols: []string{protocol.Subprotocol},
		})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()

		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()

		start := readStart(t, ctx, conn)
		if start.Mode != protocol.ModeSTT {
			t.Errorf("start mode = %q, want stt", start.Mode)
			return
		}
		if _, ok := start.PhraseProfileID(); ok {
			t.Errorf("stt start must not include a phrase profile")
			return
		}
		sendEvent(t, ctx, conn, protocol.NewReady("test", protocol.ModeSTT,
			[]protocol.Mode{protocol.ModeSTT, protocol.ModeInterrupt}, "",
			protocol.CodecOpus, protocol.OpusSampleRate))

		ping := readControl(t, ctx, conn)
		pingMessage, ok := ping.(protocol.PingMessage)
		if !ok || pingMessage.ID == nil {
			t.Errorf("expected a ping, got %T", ping)
			return
		}
		sendEvent(t, ctx, conn, protocol.NewPong(*pingMessage.ID, 1))

		readBinary(t, ctx, conn, 2)
		gap := readControl(t, ctx, conn)
		if _, ok := gap.(protocol.GapMessage); !ok {
			t.Errorf("expected a gap, got %T", gap)
			return
		}
		sendEvent(t, ctx, conn, protocol.NewReady("test", protocol.ModeSTT,
			[]protocol.Mode{protocol.ModeSTT, protocol.ModeInterrupt}, "",
			protocol.CodecOpus, protocol.OpusSampleRate))

		readBinary(t, ctx, conn, 2)
		sendEvent(t, ctx, conn, protocol.NewPartial("LIST FI", 1200))
		sendEvent(t, ctx, conn, protocol.NewFinal("LIST FILES", 1980))

		mode := readControl(t, ctx, conn)
		modeMessage, ok := mode.(protocol.ModeMessage)
		if !ok || modeMessage.Mode != protocol.ModeInterrupt {
			t.Errorf("expected interrupt mode, got %T", mode)
			return
		}
		sendEvent(t, ctx, conn, protocol.NewReady("test", protocol.ModeInterrupt,
			[]protocol.Mode{protocol.ModeSTT, protocol.ModeInterrupt}, "interrupt",
			protocol.CodecOpus, protocol.OpusSampleRate))

		readBinary(t, ctx, conn, 2)
		sendEvent(t, ctx, conn, protocol.NewPhrase("interrupt", "stop", "stop", 4300))

		mode = readControl(t, ctx, conn)
		modeMessage, ok = mode.(protocol.ModeMessage)
		if !ok || modeMessage.Mode != protocol.ModeSTT {
			t.Errorf("expected stt mode, got %T", mode)
			return
		}
		sendEvent(t, ctx, conn, protocol.NewReady("test", protocol.ModeSTT,
			[]protocol.Mode{protocol.ModeSTT, protocol.ModeInterrupt}, "",
			protocol.CodecOpus, protocol.OpusSampleRate))

		reset := readControl(t, ctx, conn)
		if _, ok := reset.(protocol.ResetMessage); !ok {
			t.Errorf("expected reset, got %T", reset)
			return
		}
		sendEvent(t, ctx, conn, protocol.NewReady("test", protocol.ModeSTT,
			[]protocol.Mode{protocol.ModeSTT, protocol.ModeInterrupt}, "",
			protocol.CodecOpus, protocol.OpusSampleRate))
		_, _, _ = conn.Read(ctx)
	}
}

func TestRunSessionInterruptStartIncludesProfile(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			Subprotocols: []string{protocol.Subprotocol},
		})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()

		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()

		start := readStart(t, ctx, conn)
		if start.Mode != protocol.ModeInterrupt {
			t.Errorf("start mode = %q, want interrupt", start.Mode)
			return
		}
		if profile, ok := start.PhraseProfileID(); !ok || profile != "interrupt" {
			t.Errorf("start phrase profile = %q (present %v), want interrupt", profile, ok)
			return
		}
		sendEvent(t, ctx, conn, protocol.NewReady("test", protocol.ModeInterrupt,
			[]protocol.Mode{protocol.ModeInterrupt}, "interrupt",
			protocol.CodecOpus, protocol.OpusSampleRate))

		ping := readControl(t, ctx, conn)
		pingMessage, ok := ping.(protocol.PingMessage)
		if !ok || pingMessage.ID == nil {
			t.Errorf("expected a ping, got %T", ping)
			return
		}
		sendEvent(t, ctx, conn, protocol.NewPong(*pingMessage.ID, 1))

		readBinary(t, ctx, conn, 2)
		sendEvent(t, ctx, conn, protocol.NewPhrase("interrupt", "stop", "stop", 4300))

		reset := readControl(t, ctx, conn)
		if _, ok := reset.(protocol.ResetMessage); !ok {
			t.Errorf("expected reset, got %T", reset)
			return
		}
		sendEvent(t, ctx, conn, protocol.NewReady("test", protocol.ModeInterrupt,
			[]protocol.Mode{protocol.ModeInterrupt}, "interrupt",
			protocol.CodecOpus, protocol.OpusSampleRate))
		_, _, _ = conn.Read(ctx)
	}))
	defer server.Close()

	interruptPackets := [][]byte{{6, 7}, {8, 9}}
	cfg := config{
		speechURL: server.URL,
		profile:   "interrupt",
		mode:      "interrupt",
		timeout:   10 * time.Second,
	}
	result, err := runSession(context.Background(), cfg, 0, capabilityTokens{
		interrupt: "interrupt-token",
	}, nil, interruptPackets)
	if err != nil {
		t.Fatal(err)
	}
	if result.Phrases != 1 || result.Finals != 0 {
		t.Fatalf("phrases = %d, finals = %d", result.Phrases, result.Finals)
	}
	if !result.passed("interrupt") {
		t.Fatalf("result did not pass: %+v", result)
	}
}

func readStart(t *testing.T, ctx context.Context, conn *websocket.Conn) protocol.StartMessage {
	t.Helper()
	typ, payload, err := conn.Read(ctx)
	if err != nil {
		t.Error(err)
		return protocol.StartMessage{}
	}
	if typ != websocket.MessageText {
		t.Errorf("start type = %v", typ)
		return protocol.StartMessage{}
	}
	message, err := protocol.ParseClientMessage(payload)
	if err != nil {
		t.Error(err)
		return protocol.StartMessage{}
	}
	start, ok := message.(protocol.StartMessage)
	if !ok {
		t.Errorf("message = %T, want start", message)
	}
	return start
}

func readControl(t *testing.T, ctx context.Context, conn *websocket.Conn) protocol.ClientMessage {
	t.Helper()
	typ, payload, err := conn.Read(ctx)
	if err != nil {
		t.Error(err)
		return nil
	}
	if typ != websocket.MessageText {
		t.Errorf("control type = %v", typ)
		return nil
	}
	message, err := protocol.ParseClientMessage(payload)
	if err != nil {
		t.Error(err)
		return nil
	}
	return message
}

func readBinary(t *testing.T, ctx context.Context, conn *websocket.Conn, count int) {
	t.Helper()
	for i := 0; i < count; i++ {
		typ, _, err := conn.Read(ctx)
		if err != nil {
			t.Error(err)
			return
		}
		if typ != websocket.MessageBinary {
			t.Errorf("frame type = %v, want binary", typ)
			return
		}
	}
}

func sendEvent(t *testing.T, ctx context.Context, conn *websocket.Conn, event protocol.ServerEvent) {
	t.Helper()
	payload, err := protocol.EncodeEvent(event)
	if err != nil {
		t.Error(err)
		return
	}
	if err := conn.Write(ctx, websocket.MessageText, payload); err != nil {
		t.Error(err)
	}
}
