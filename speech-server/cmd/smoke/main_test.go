package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/protocol"
)

func fixtureBuffer(packets ...[]byte) []byte {
	var buffer bytes.Buffer
	for _, packet := range packets {
		var length [2]byte
		binary.BigEndian.PutUint16(length[:], uint16(len(packet)))
		buffer.Write(length[:])
		buffer.Write(packet)
	}
	return buffer.Bytes()
}

func TestParsePackets(t *testing.T) {
	payload := fixtureBuffer([]byte{1, 2, 3}, []byte{4, 5})
	packets, err := parsePackets(payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(packets) != 2 {
		t.Fatalf("packets = %d, want 2", len(packets))
	}
	if !bytes.Equal(packets[0], []byte{1, 2, 3}) || !bytes.Equal(packets[1], []byte{4, 5}) {
		t.Fatalf("packets = %v", packets)
	}
}

func TestParsePacketsRejectsMalformed(t *testing.T) {
	cases := map[string][]byte{
		"truncated length":  {0},
		"empty packet":      fixtureBuffer([]byte{}),
		"truncated payload": {0, 0, 3, 1},
		"no packets":        {},
	}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := parsePackets(payload); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestEndpoint(t *testing.T) {
	cases := map[string]string{
		"ws://speech:8083":                      "ws://speech:8083/speech/recognition",
		"ws://speech:8083/":                     "ws://speech:8083/speech/recognition",
		"wss://example.test/speech/recognition": "wss://example.test/speech/recognition",
		"not a url":                             "not a url",
	}
	for input, want := range cases {
		if got := endpoint(input); got != want {
			t.Errorf("endpoint(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestParseFlags(t *testing.T) {
	env := func(values map[string]string) func(string) (string, bool) {
		return func(name string) (string, bool) {
			value, ok := values[name]
			return value, ok
		}
	}
	t.Run("explicit tokens for one session", func(t *testing.T) {
		cfg, err := parseFlags([]string{"-stt-token", "a", "-mode", "stt"}, env(nil))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.mode != "stt" {
			t.Fatalf("mode = %q", cfg.mode)
		}
	})
	t.Run("explicit tokens reject multiple sessions", func(t *testing.T) {
		if _, err := parseFlags([]string{"-stt-token", "a", "-mode", "stt", "-sessions", "2"}, env(nil)); err == nil {
			t.Fatal("expected an error")
		}
	})
	t.Run("accepts a hold within the capability lifetime", func(t *testing.T) {
		if _, err := parseFlags([]string{"-stt-token", "a", "-mode", "stt", "-hold", maxHold.String()}, env(nil)); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("rejects a hold beyond the capability lifetime", func(t *testing.T) {
		if _, err := parseFlags([]string{"-stt-token", "a", "-mode", "stt", "-hold", (maxHold + time.Second).String()}, env(nil)); err == nil {
			t.Fatal("expected an error")
		}
	})
	t.Run("requires credentials", func(t *testing.T) {
		if _, err := parseFlags(nil, env(nil)); err == nil {
			t.Fatal("expected an error")
		}
	})
	t.Run("reads environment", func(t *testing.T) {
		cfg, err := parseFlags([]string{"-mode", "stt"}, env(map[string]string{
			"SPEECH_SMOKE_IDENTIFIER": "operator@example.test",
			"SPEECH_SMOKE_PASSWORD":   "secret",
			"SPEECH_KWS_PROFILE":      "media",
		}))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.identifier != "operator@example.test" || cfg.profile != "media" {
			t.Fatalf("config = %+v", cfg)
		}
	})
}

func TestSessionResultPassed(t *testing.T) {
	result := sessionResult{ReadyMs: 1, Finals: 1, Keywords: 1}
	if !result.passed("both") {
		t.Fatal("both modes should pass")
	}
	if result.passed("stt") != true {
		t.Fatal("stt should pass with a final")
	}
	result.Finals = 0
	if result.passed("stt") {
		t.Fatal("stt without a final must fail")
	}
	if !result.passed("kws") {
		t.Fatal("kws should pass with a keyword")
	}
	result.Errors = 1
	if result.passed("kws") {
		t.Fatal("a session error must fail")
	}
}

func TestEnvOrEmptyIsUnset(t *testing.T) {
	lookup := func(name string) (string, bool) {
		switch name {
		case "SET":
			return "value", true
		case "EMPTY":
			return "  ", true
		default:
			return "", false
		}
	}
	if got := envOr(lookup, "SET", "fallback"); got != "value" {
		t.Fatalf("set = %q, want value", got)
	}
	if got := envOr(lookup, "EMPTY", "fallback"); got != "fallback" {
		t.Fatalf("empty = %q, want fallback", got)
	}
	if got := envOr(lookup, "MISSING", "fallback"); got != "fallback" {
		t.Fatalf("missing = %q, want fallback", got)
	}
}

func TestIntSetting(t *testing.T) {
	value, ok := intSetting(map[string]any{"max_sessions": float64(4)}, "max_sessions")
	if !ok || value != 4 {
		t.Fatalf("value = %d, ok = %v", value, ok)
	}
	if _, ok := intSetting(map[string]any{}, "max_sessions"); ok {
		t.Fatal("missing setting must not be ok")
	}
}

func TestCapabilitySeconds(t *testing.T) {
	if got := capabilitySeconds(0); got != defaultCapabilitySec {
		t.Fatalf("no hold = %d, want %d", got, defaultCapabilitySec)
	}
	if got := capabilitySeconds(10 * time.Minute); got != 720 {
		t.Fatalf("10m hold = %d, want 720", got)
	}
	if got := capabilitySeconds(2 * time.Hour); got != maxCapabilitySec {
		t.Fatalf("2h hold = %d, want %d", got, maxCapabilitySec)
	}
}

func TestCheckedInFixturesParse(t *testing.T) {
	for _, name := range []string{
		"asr_sentence_48k_mono_stream.opus",
		"kws_stop_48k_mono_stream.opus",
		"kws_light_up_48k_mono_stream.opus",
	} {
		packets, err := readFixture("../../testdata/audio/"+name, true)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(packets) == 0 {
			t.Fatalf("%s: no packets", name)
		}
		for index, packet := range packets {
			if len(packet) == 0 {
				t.Fatalf("%s: packet %d is empty", name, index)
			}
			if len(packet) > 1275 {
				t.Fatalf("%s: packet %d is %d bytes, above the 120 ms Opus ceiling", name, index, len(packet))
			}
		}
	}
}

func TestPostReportsAuthErrorCode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("{\"error\":\"invalid_credentials\"}\n"))
	}))
	defer server.Close()

	a := &authenticator{client: server.Client(), authURL: server.URL}
	err := a.post(context.Background(), server.URL, "", []byte(`{}`), &struct{}{})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "HTTP 401") || !strings.Contains(err.Error(), "invalid_credentials") {
		t.Fatalf("err = %v, want HTTP 401 with the auth error code", err)
	}
	if strings.Contains(err.Error(), "\n") {
		t.Fatalf("err = %q, want a single flattened line", err)
	}
}

func TestSendErrorIncludesServerCode(t *testing.T) {
	queue := newEventQueue()
	queue.push(serverEvent{Type: protocol.TypeError, Code: string(protocol.ErrorCodeQueueOverflow)})
	err := sendError("send STT fixture", errors.New("use of closed network connection"), queue)
	if !strings.Contains(err.Error(), "send STT fixture") || !strings.Contains(err.Error(), "queue_overflow") {
		t.Fatalf("err = %v, want operation and server code", err)
	}

	bare := sendError("send STT fixture", errors.New("closed"), newEventQueue())
	if strings.Contains(bare.Error(), "server code") {
		t.Fatalf("err = %v, want no server code", bare)
	}
}

func TestEventLatencyUsesArrivalTime(t *testing.T) {
	start := time.Now()
	event := serverEvent{At: start.Add(150 * time.Millisecond)}
	if got := eventLatency(event, start); got != 150 {
		t.Fatalf("latency = %d, want 150", got)
	}
	if got := eventLatency(serverEvent{}, start); got < 0 {
		t.Fatalf("fallback latency = %d, want non-negative", got)
	}
}
