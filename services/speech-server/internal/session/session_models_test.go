//go:build cgo && nolibopusfile

package session

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcontract"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/models"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/phrases"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/protocol"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/recognizer"
)

// modelPaths skips unless the ASR model directory is configured.
func modelPaths(t *testing.T) models.Paths {
	t.Helper()
	asrDir := os.Getenv("SPEECH_ASR_MODEL_DIR")
	if asrDir == "" {
		t.Skip("SPEECH_ASR_MODEL_DIR is not set")
	}
	asrPaths, err := models.ValidateASR(asrDir)
	if err != nil {
		t.Fatalf("validate ASR model: %v", err)
	}
	return asrPaths
}

// modelEngine loads the shared sherpa engine for the configured model.
func modelEngine(t *testing.T, asrPaths models.Paths) *recognizer.Engine {
	t.Helper()
	engine, err := recognizer.New(recognizer.Config{
		ASR:              asrPaths,
		ModelThreads:     1,
		ASREndpointRule1: 2400 * time.Millisecond,
		ASREndpointRule2: 1200 * time.Millisecond,
		ASREndpointRule3: 20 * time.Second,
	})
	if err != nil {
		t.Fatalf("load recognizer: %v", err)
	}
	t.Cleanup(engine.Close)
	return engine
}

// readPacketStream reads the length-prefixed Opus packet fixture format.
func readPacketStream(t *testing.T, name string) [][]byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "audio", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	var packets [][]byte
	for offset := 0; offset < len(data); {
		if offset+2 > len(data) {
			t.Fatalf("fixture %s: truncated length at %d", name, offset)
		}
		size := int(binary.BigEndian.Uint16(data[offset:]))
		offset += 2
		if offset+size > len(data) {
			t.Fatalf("fixture %s: packet at %d exceeds the file", name, offset)
		}
		packets = append(packets, data[offset:offset+size])
		offset += size
	}
	if len(packets) == 0 {
		t.Fatalf("fixture %s has no packets", name)
	}
	return packets
}

// feedPackets submits every packet in order, retrying while the bounded queue is
// full. Callers consume events concurrently.
func feedPackets(t *testing.T, s *Session, packets [][]byte) {
	t.Helper()
	go func() {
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
				return
			}
		}
	}()
}

// modelSession wires a real engine into a session.
func modelSession(t *testing.T, engine *recognizer.Engine, profile *ProfileSnapshot, mode protocol.Mode, profileID string) *Session {
	t.Helper()
	policy := testSettings(t, nil)
	manager, err := NewManager(policy)
	if err != nil {
		t.Fatal(err)
	}
	grant := testGrant(authcontract.PurposeSTT, "", "jti-stt")
	grants := []*authcap.StreamGrant{grant}
	jtis := []string{grant.JTI}
	if profile != nil {
		interruptGrant := testGrant(authcontract.PurposeInterrupt, profileID, "jti-interrupt")
		grants = append(grants, interruptGrant)
		jtis = append(jtis, interruptGrant.JTI)
	}
	start := startMessage(mode, profileID)
	start.Codec = protocol.CodecOpus
	start.SampleRate = protocol.OpusSampleRate
	s, err := New(Options{
		ID:               "model-session",
		Subject:          grant.Subject,
		Grants:           grants,
		JTIs:             jtis,
		Registry:         authcap.NewRegistry(),
		Settings:         policy,
		Manager:          manager,
		Engine:           engine,
		InterruptProfile: profile,
		Start:            start,
	})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	return s
}

func TestModelBackedSTT(t *testing.T) {
	engine := modelEngine(t, modelPaths(t))
	s := modelSession(t, engine, nil, protocol.ModeSTT, "")
	// Emit every hypothesis so the partial path is exercised.
	s.partialInterval = 0
	startRun(t, s)
	expectReady(t, s, protocol.ModeSTT)

	feedPackets(t, s, readPacketStream(t, "asr_sentence_48k_mono_stream.opus"))

	partials := 0
	deadline := time.After(60 * time.Second)
	for {
		select {
		case event, ok := <-s.Events():
			if !ok {
				t.Fatal("session closed before a final event")
			}
			switch typed := event.(type) {
			case protocol.PartialEvent:
				partials++
				if typed.Text == "" {
					t.Fatal("empty partial was emitted")
				}
			case protocol.FinalEvent:
				if typed.Text == "" {
					t.Fatal("empty final was emitted")
				}
				if typed.AudioMs <= 0 {
					t.Fatalf("final audioMs = %d", typed.AudioMs)
				}
				if partials == 0 {
					t.Fatal("no partial was emitted before the final")
				}
				return
			case protocol.ErrorEvent:
				t.Fatalf("session error: %+v", typed)
			}
		case <-deadline:
			t.Fatal("timed out waiting for a final event")
		}
	}
}

func TestModelBackedInterrupt(t *testing.T) {
	engine := modelEngine(t, modelPaths(t))
	profile := &ProfileSnapshot{Profile: phrases.Profile{
		ID:      "test",
		Label:   "Test",
		Enabled: true,
		Phrases: []string{"stop"},
	}}
	if err := profile.Profile.Validate(); err != nil {
		t.Fatal(err)
	}

	s := modelSession(t, engine, profile, protocol.ModeInterrupt, "test")
	startRun(t, s)
	expectReady(t, s, protocol.ModeInterrupt)

	feedPackets(t, s, readPacketStream(t, "interrupt_stop_48k_mono_stream.opus"))

	deadline := time.After(60 * time.Second)
	for {
		select {
		case event, ok := <-s.Events():
			if !ok {
				t.Fatal("session closed before a phrase event")
			}
			switch typed := event.(type) {
			case protocol.PhraseEvent:
				if typed.Profile != "test" || typed.ID != "stop" || typed.Phrase != "stop" {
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
}
