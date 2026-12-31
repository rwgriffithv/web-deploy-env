//go:build cgo && nolibopusfile

package session

import (
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/phrases"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/protocol"
)

// TestModelBackedASRMonitor exercises the experimental interrupt detector with
// the real ASR model and the checked-in Opus fixtures.
func TestModelBackedASRMonitor(t *testing.T) {
	asrPaths := modelPaths(t)
	engine := modelEngine(t, asrPaths)
	profile := testProfile(t, "monitor", "stop", "cancel")

	cases := []struct {
		fixture string
		want    string
	}{
		{"interrupt_stop_48k_mono_stream.opus", "stop"},
		{"interrupt_stop_music_48k_mono_stream.opus", "stop"},
		{"interrupt_cancel_music_48k_mono_stream.opus", "cancel"},
		{"asr_sentence_48k_mono_stream.opus", ""},
	}
	for _, tc := range cases {
		t.Run(tc.fixture, func(t *testing.T) {
			s := modelSession(t, engine, profile, protocol.ModeInterrupt, "monitor")
			startRun(t, s)
			expectReady(t, s, protocol.ModeInterrupt)
			feedPacketsSync(t, s, readPacketStream(t, tc.fixture))

			if tc.want == "" {
				expectNoPhrase(t, s, 5*time.Second)
				if err := s.Submit(PingInput(1)); err != nil {
					t.Fatalf("session closed after a rejected monitor window: %v", err)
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
						t.Fatal("session closed before a phrase event")
					}
					switch typed := event.(type) {
					case protocol.PhraseEvent:
						if typed.ID != phrases.PhraseID(tc.want) || typed.Phrase != tc.want {
							t.Fatalf("phrase = %+v, want %q", typed, tc.want)
						}
						if typed.AudioMs <= 0 {
							t.Fatalf("phrase audioMs = %d", typed.AudioMs)
						}
						return
					case protocol.PartialEvent, protocol.FinalEvent:
						t.Fatalf("ASR monitor emitted STT event: %+v", typed)
					case protocol.ErrorEvent:
						t.Fatalf("session error: %+v", typed)
					}
				case <-deadline:
					t.Fatal("timed out waiting for a phrase event")
				}
			}
		})
	}
}
