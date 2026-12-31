package protocol

import (
	"strings"
	"testing"
)

func TestParseStart(t *testing.T) {
	tests := []struct {
		name    string
		frame   string
		mode    Mode
		profile string
		codec   Codec
		rate    int
		frameMs int
	}{
		{
			name:  "stt opus",
			frame: `{"v":1,"type":"start","mode":"stt","codec":"opus","sampleRate":48000,"frameMs":20}`,
			mode:  ModeSTT, codec: CodecOpus, rate: 48000, frameMs: 20,
		},
		{
			name:    "interrupt opus with profile",
			frame:   `{"v":1,"type":"start","mode":"interrupt","phraseProfile":"interrupt","codec":"opus","sampleRate":48000,"frameMs":60}`,
			mode:    ModeInterrupt,
			profile: "interrupt",
			codec:   CodecOpus,
			rate:    48000,
			frameMs: 60,
		},
		{
			name:    "phrases opus with profile",
			frame:   `{"v":1,"type":"start","mode":"phrases","phraseProfile":"commands","codec":"opus","sampleRate":48000,"frameMs":20}`,
			mode:    ModePhrases,
			profile: "commands",
			codec:   CodecOpus,
			rate:    48000,
			frameMs: 20,
		},
		{
			name:  "stt pcm16",
			frame: `{"v":1,"type":"start","mode":"stt","codec":"pcm16","sampleRate":16000,"frameMs":20}`,
			mode:  ModeSTT, codec: CodecPCM16, rate: 16000, frameMs: 20,
		},
		{
			name:  "stt null profile counts as absent",
			frame: `{"v":1,"type":"start","mode":"stt","phraseProfile":null,"codec":"opus","sampleRate":48000,"frameMs":20}`,
			mode:  ModeSTT, codec: CodecOpus, rate: 48000, frameMs: 20,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			message, err := ParseClientMessage([]byte(test.frame))
			if err != nil {
				t.Fatalf("ParseClientMessage: %v", err)
			}
			start, ok := message.(StartMessage)
			if !ok {
				t.Fatalf("got %T, want StartMessage", message)
			}
			if start.Mode != test.mode || start.Codec != test.codec || start.SampleRate != test.rate || start.FrameMs != test.frameMs {
				t.Fatalf("parsed %+v, want mode=%s codec=%s rate=%d frameMs=%d", start, test.mode, test.codec, test.rate, test.frameMs)
			}
			if profile, ok := start.PhraseProfileID(); profile != test.profile || ok != (test.profile != "") {
				t.Fatalf("profile = %q, %v; want %q", profile, ok, test.profile)
			}
		})
	}
}

func TestParseControls(t *testing.T) {
	mode, err := ParseClientMessage([]byte(`{"type":"mode","mode":"interrupt"}`))
	if err != nil {
		t.Fatalf("mode: %v", err)
	}
	if got := mode.(ModeMessage).Mode; got != ModeInterrupt {
		t.Fatalf("mode = %q, want interrupt", got)
	}

	phrases, err := ParseClientMessage([]byte(`{"type":"mode","mode":"phrases"}`))
	if err != nil {
		t.Fatalf("phrases mode: %v", err)
	}
	if got := phrases.(ModeMessage).Mode; got != ModePhrases {
		t.Fatalf("mode = %q, want phrases", got)
	}

	reset, err := ParseClientMessage([]byte(`{"type":"reset"}`))
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	if _, ok := reset.(ResetMessage); !ok {
		t.Fatalf("got %T, want ResetMessage", reset)
	}

	gap, err := ParseClientMessage([]byte(`{"type":"gap","droppedMs":120}`))
	if err != nil {
		t.Fatalf("gap: %v", err)
	}
	if got := gap.(GapMessage).DroppedMs; got != 120 {
		t.Fatalf("droppedMs = %d, want 120", got)
	}

	ping, err := ParseClientMessage([]byte(`{"type":"ping","id":42}`))
	if err != nil {
		t.Fatalf("ping: %v", err)
	}
	if id := ping.(PingMessage).ID; id == nil || *id != 42 {
		t.Fatalf("ping id = %v, want 42", id)
	}
}

func TestParseClientMessageRejectsInvalid(t *testing.T) {
	tests := []struct {
		name  string
		frame string
		code  ErrorCode
	}{
		{"empty", ``, ErrorCodeBadMessage},
		{"invalid json", `{"type":`, ErrorCodeBadMessage},
		{"not an object", `[]`, ErrorCodeBadMessage},
		{"unknown type", `{"type":"stop"}`, ErrorCodeBadMessage},
		{"missing type", `{"mode":"stt"}`, ErrorCodeBadMessage},
		{"start missing version", `{"type":"start","mode":"stt","codec":"opus","sampleRate":48000,"frameMs":20}`, ErrorCodeBadMessage},
		{"start bad version", `{"v":2,"type":"start","mode":"stt","codec":"opus","sampleRate":48000,"frameMs":20}`, ErrorCodeBadMessage},
		{"start invalid mode", `{"v":1,"type":"start","mode":"tts","codec":"opus","sampleRate":48000,"frameMs":20}`, ErrorCodeBadMessage},
		{"start missing mode", `{"v":1,"type":"start","codec":"opus","sampleRate":48000,"frameMs":20}`, ErrorCodeBadMessage},
		{"start unsupported codec", `{"v":1,"type":"start","mode":"stt","codec":"mp3","sampleRate":48000,"frameMs":20}`, ErrorCodeUnsupportedCodec},
		{"start missing codec", `{"v":1,"type":"start","mode":"stt","sampleRate":48000,"frameMs":20}`, ErrorCodeUnsupportedCodec},
		{"start opus wrong rate", `{"v":1,"type":"start","mode":"stt","codec":"opus","sampleRate":16000,"frameMs":20}`, ErrorCodeUnsupportedCodec},
		{"start pcm16 wrong rate", `{"v":1,"type":"start","mode":"stt","codec":"pcm16","sampleRate":48000,"frameMs":20}`, ErrorCodeUnsupportedCodec},
		{"start opus bad frame", `{"v":1,"type":"start","mode":"stt","codec":"opus","sampleRate":48000,"frameMs":30}`, ErrorCodeBadMessage},
		{"start pcm16 bad frame", `{"v":1,"type":"start","mode":"stt","codec":"pcm16","sampleRate":16000,"frameMs":40}`, ErrorCodeBadMessage},
		{"start extra field", `{"v":1,"type":"start","mode":"stt","codec":"opus","sampleRate":48000,"frameMs":20,"extra":true}`, ErrorCodeBadMessage},
		{"start empty profile", `{"v":1,"type":"start","mode":"stt","phraseProfile":"","codec":"opus","sampleRate":48000,"frameMs":20}`, ErrorCodeBadMessage},
		{"start uppercase profile", `{"v":1,"type":"start","mode":"interrupt","phraseProfile":"Interrupt","codec":"opus","sampleRate":48000,"frameMs":20}`, ErrorCodeBadMessage},
		{"mode invalid", `{"type":"mode","mode":"tts"}`, ErrorCodeBadMessage},
		{"mode missing", `{"type":"mode"}`, ErrorCodeBadMessage},
		{"reset extra field", `{"type":"reset","mode":"stt"}`, ErrorCodeBadMessage},
		{"gap zero", `{"type":"gap","droppedMs":0}`, ErrorCodeBadMessage},
		{"gap negative", `{"type":"gap","droppedMs":-1}`, ErrorCodeBadMessage},
		{"gap too large", `{"type":"gap","droppedMs":3600001}`, ErrorCodeBadMessage},
		{"ping missing id", `{"type":"ping"}`, ErrorCodeBadMessage},
		{"ping negative id", `{"type":"ping","id":-1}`, ErrorCodeBadMessage},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := ParseClientMessage([]byte(test.frame))
			if err == nil {
				t.Fatal("expected an error")
			}
			if got := ErrorCodeOf(err); got != test.code {
				t.Fatalf("error code = %q (%v), want %q", got, err, test.code)
			}
		})
	}
}

func TestParseClientMessageRejectsOversizedFrame(t *testing.T) {
	frame := `{"type":"reset"` + strings.Repeat(" ", MaxTextFrameBytes) + `}`
	_, err := ParseClientMessage([]byte(frame))
	if got := ErrorCodeOf(err); got != ErrorCodeFrameTooLarge {
		t.Fatalf("error code = %q (%v), want %q", got, err, ErrorCodeFrameTooLarge)
	}
}

func TestParseClientMessageRejectsInvalidUTF8(t *testing.T) {
	frame := append([]byte(`{"type":"reset"}`), 0xFF)
	_, err := ParseClientMessage(frame)
	if got := ErrorCodeOf(err); got != ErrorCodeBadMessage {
		t.Fatalf("error code = %q (%v), want %q", got, err, ErrorCodeBadMessage)
	}
}
