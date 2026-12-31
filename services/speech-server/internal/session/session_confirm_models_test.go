//go:build cgo && nolibopusfile

package session

import (
	"errors"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/phrases"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/protocol"
)

// modelConfirmProfile builds one valid phrase profile.
func modelConfirmProfile(t *testing.T, phrase string) *ProfileSnapshot {
	t.Helper()
	profile := phrases.Profile{
		ID:      "confirm",
		Label:   "Confirm",
		Enabled: true,
		Phrases: []string{phrase},
	}
	if err := profile.Validate(); err != nil {
		t.Fatalf("validate profile: %v", err)
	}
	return &ProfileSnapshot{Profile: profile}
}

// feedPacketsSync submits every packet in order, waiting while the bounded
// queue is full. Confirmation emits at most one event, so the event queue cannot
// fill while the caller is not reading.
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
// model: confirmation always uses whole-word contains against the selected
// phrase.
func TestModelBackedConfirmation(t *testing.T) {
	engine := modelEngine(t, modelPaths(t))

	cases := []struct {
		name    string
		fixture string
		phrase  string
		want    string
	}{
		{
			name:    "stop",
			fixture: "interrupt_stop_48k_mono_stream.opus",
			phrase:  "stop",
			want:    "stop",
		},
		{
			name:    "stop inside a sentence",
			fixture: "interrupt_stop_music_48k_mono_stream.opus",
			phrase:  "stop",
			want:    "stop",
		},
		{
			name:    "cancel inside a sentence",
			fixture: "interrupt_cancel_music_48k_mono_stream.opus",
			phrase:  "cancel",
			want:    "cancel",
		},
		{
			name:    "absent phrase",
			fixture: "interrupt_stop_music_48k_mono_stream.opus",
			phrase:  "cancel",
			want:    "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			profile := modelConfirmProfile(t, tc.phrase)
			s := modelSession(t, engine, profile, protocol.ModeInterrupt, "confirm")
			startRun(t, s)
			expectReady(t, s, protocol.ModeInterrupt)
			feedPacketsSync(t, s, readPacketStream(t, tc.fixture))

			if tc.want == "" {
				// The trailing fixture silence closes the window; the decode
				// must finish without emitting.
				expectNoPhrase(t, s, 5*time.Second)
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
						t.Fatal("session closed before a phrase event")
					}
					switch typed := event.(type) {
					case protocol.PhraseEvent:
						if typed.Profile != "confirm" || typed.ID != phrases.PhraseID(tc.want) || typed.Phrase != tc.want {
							t.Fatalf("phrase = %+v", typed)
						}
						if typed.AudioMs <= 0 {
							t.Fatalf("phrase audioMs = %d", typed.AudioMs)
						}
						return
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
