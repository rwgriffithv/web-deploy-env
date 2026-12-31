package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestEncodePartialAppliesHygieneOnly(t *testing.T) {
	event := NewPartial("  LIST\t FILES\u00a0NOW <b>  ", 1200)
	encoded, err := EncodeEvent(event)
	if err != nil {
		t.Fatalf("EncodeEvent: %v", err)
	}
	if strings.Contains(string(encoded), `\u003c`) {
		t.Fatalf("event HTML-escaped: %s", encoded)
	}
	var decoded struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		AudioMs int64  `json:"audioMs"`
	}
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshal %s: %v", encoded, err)
	}
	if decoded.Type != "partial" || decoded.Text != "LIST FILES NOW <b>" || decoded.AudioMs != 1200 {
		t.Fatalf("decoded %+v", decoded)
	}
}

func TestEncodeFinalAlwaysCarriesTextString(t *testing.T) {
	encoded, err := EncodeEvent(NewFinal("", 0))
	if err != nil {
		t.Fatalf("EncodeEvent: %v", err)
	}
	want := `{"type":"final","text":"","audioMs":0}`
	if string(encoded) != want {
		t.Fatalf("encoded = %s, want %s", encoded, want)
	}
}

func TestEncodeReadyOmitsAbsentProfile(t *testing.T) {
	encoded, err := EncodeEvent(NewReady("session-1", ModeSTT, []Mode{ModeSTT}, "", CodecOpus, 48000))
	if err != nil {
		t.Fatalf("EncodeEvent: %v", err)
	}
	if strings.Contains(string(encoded), "phraseProfile") {
		t.Fatalf("ready with no profile encoded %s", encoded)
	}

	encoded, err = EncodeEvent(NewReady("session-1", ModeInterrupt, []Mode{ModeSTT, ModeInterrupt}, "interrupt", CodecOpus, 48000))
	if err != nil {
		t.Fatalf("EncodeEvent: %v", err)
	}
	if !strings.Contains(string(encoded), `"phraseProfile":"interrupt"`) {
		t.Fatalf("ready with profile encoded %s", encoded)
	}

	encoded, err = EncodeEvent(NewReady("session-1", ModePhrases, []Mode{ModeSTT, ModeInterrupt, ModePhrases}, "commands", CodecOpus, 48000))
	if err != nil {
		t.Fatalf("EncodeEvent: %v", err)
	}
	if !strings.Contains(string(encoded), `"phraseProfile":"commands"`) {
		t.Fatalf("phrases ready with profile encoded %s", encoded)
	}
}

func TestEncodePhrasePongAndError(t *testing.T) {
	phrase, err := EncodeEvent(NewPhrase("interrupt", "stop", "stop", 4300))
	if err != nil {
		t.Fatalf("phrase: %v", err)
	}
	if want := `{"type":"phrase","profile":"interrupt","id":"stop","phrase":"stop","audioMs":4300}`; string(phrase) != want {
		t.Fatalf("phrase = %s, want %s", phrase, want)
	}

	pong, err := EncodeEvent(NewPong(42, 3))
	if err != nil {
		t.Fatalf("pong: %v", err)
	}
	if want := `{"type":"pong","id":42,"serverMs":3}`; string(pong) != want {
		t.Fatalf("pong = %s, want %s", pong, want)
	}

	failure, err := EncodeEvent(NewError(ErrorCodeUnknownPhraseProfile, "phrase profile not found"))
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	if want := `{"type":"error","code":"unknown_phrase_profile","message":"phrase profile not found"}`; string(failure) != want {
		t.Fatalf("error = %s, want %s", failure, want)
	}
}

func TestAllErrorCodesAreValidAndUnique(t *testing.T) {
	seen := make(map[ErrorCode]struct{})
	for _, code := range AllErrorCodes() {
		if !code.Valid() {
			t.Fatalf("code %q is not valid", code)
		}
		if _, duplicate := seen[code]; duplicate {
			t.Fatalf("duplicate code %q", code)
		}
		seen[code] = struct{}{}
	}
	if ErrorCode("not_a_code").Valid() {
		t.Fatal("unknown code reported valid")
	}
}
