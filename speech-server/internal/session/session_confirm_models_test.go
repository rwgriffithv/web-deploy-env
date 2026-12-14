//go:build cgo && nolibopusfile

package session

import (
	"errors"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/keywords"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/models"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/protocol"
)

// modelConfirmProfile compiles one confirmation profile against the pinned KWS
// tokenizer.
func modelConfirmProfile(t *testing.T, kwsPaths models.Paths, match keywords.MatchMode, phrase string) *ProfileSnapshot {
	t.Helper()
	compiler, err := keywords.NewCompiler(kwsPaths.Files["bpe.model"], kwsPaths.Files["tokens.txt"])
	if err != nil {
		t.Fatalf("load keyword compiler: %v", err)
	}
	profile := keywords.Profile{
		ID:       "confirm",
		Label:    "Confirm",
		Purpose:  "command",
		Match:    match,
		Confirm:  keywords.ConfirmASR,
		Enabled:  true,
		Keywords: []string{phrase},
	}
	buffer, err := compiler.Compile(profile, 3.0, 0.1)
	if err != nil {
		t.Fatalf("compile profile: %v", err)
	}
	return &ProfileSnapshot{Profile: profile, Buffer: buffer}
}

// feedPacketsSync submits every packet in order, waiting while the bounded
// queue is full. KWS confirmation emits at most one event, so the event queue
// cannot fill while the caller is not reading.
func feedPacketsSync(t *testing.T, s *Session, packets [][]byte) {
	t.Helper()
	for _, packet := range packets {
		for {
			err := s.Submit(AudioInput(packet))
			if err == nil {
				break
			}
			if errors.Is(err, ErrQueueFull) {
				time.Sleep(time.Millisecond)
				continue
			}
			t.Fatalf("submit packet: %v", err)
		}
	}
}

// TestModelBackedConfirmation covers the fixture scenarios with the pinned
// models: standalone accepts only a bare phrase, contains accepts the phrase
// inside a sentence.
func TestModelBackedConfirmation(t *testing.T) {
	kwsPaths, asrPaths := modelPaths(t)
	engine := modelEngine(t, kwsPaths, asrPaths)

	cases := []struct {
		name    string
		fixture string
		match   keywords.MatchMode
		phrase  string
		want    string
	}{
		{
			name:    "stop standalone",
			fixture: "kws_stop_48k_mono_stream.opus",
			match:   keywords.MatchStandalone,
			phrase:  "stop",
			want:    "stop",
		},
		{
			name:    "stop music standalone",
			fixture: "kws_stop_music_48k_mono_stream.opus",
			match:   keywords.MatchStandalone,
			phrase:  "stop",
			want:    "",
		},
		{
			name:    "stop music contains",
			fixture: "kws_stop_music_48k_mono_stream.opus",
			match:   keywords.MatchContains,
			phrase:  "stop",
			want:    "stop",
		},
		{
			name:    "cancel music contains",
			fixture: "kws_cancel_music_48k_mono_stream.opus",
			match:   keywords.MatchContains,
			phrase:  "cancel",
			want:    "cancel",
		},
		{
			name:    "cancel music standalone",
			fixture: "kws_cancel_music_48k_mono_stream.opus",
			match:   keywords.MatchStandalone,
			phrase:  "cancel",
			want:    "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			profile := modelConfirmProfile(t, kwsPaths, tc.match, tc.phrase)
			s := modelSession(t, engine, profile, protocol.ModeKWS, "confirm")
			startRun(t, s)
			expectReady(t, s, protocol.ModeKWS)
			feedPacketsSync(t, s, readPacketStream(t, tc.fixture))

			if tc.want == "" {
				// The trailing fixture silence closes the window; the decode
				// must finish without emitting.
				expectNoKeyword(t, s, 5*time.Second)
				if err := s.Submit(PingInput(1)); err != nil {
					t.Fatalf("session closed after a rejected confirmation: %v", err)
				}
				if pong, ok := nextEvent(t, s).(protocol.PongEvent); !ok || pong.ID != 1 {
					t.Fatalf("event = %+v, want pong 1", pong)
				}
				return
			}

			deadline := time.After(60 * time.Second)
			for {
				select {
				case event, ok := <-s.Events():
					if !ok {
						t.Fatal("session closed before a keyword event")
					}
					switch typed := event.(type) {
					case protocol.KeywordEvent:
						if typed.Profile != "confirm" || typed.ID != keywords.KeywordID(tc.want) || typed.Phrase != tc.want {
							t.Fatalf("keyword = %+v", typed)
						}
						if typed.AudioMs <= 0 {
							t.Fatalf("keyword audioMs = %d", typed.AudioMs)
						}
						return
					case protocol.ErrorEvent:
						t.Fatalf("session error: %+v", typed)
					}
				case <-deadline:
					t.Fatal("timed out waiting for a keyword event")
				}
			}
		})
	}
}
