package session

import (
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/protocol"
)

func TestManagerCapsAndRelease(t *testing.T) {
	policy := testSettings(t, map[string]string{
		"SPEECH_MAX_SESSIONS":             "2",
		"SPEECH_MAX_SESSIONS_PER_SUBJECT": "1",
	})
	manager, err := NewManager(policy)
	if err != nil {
		t.Fatal(err)
	}

	if err := manager.Acquire("user:a"); err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	if code := CodeOf(manager.Acquire("user:a")); code != protocol.ErrorCodeSessionLimit {
		t.Fatalf("second acquire for the same subject = %q, want session_limit", code)
	}
	if err := manager.Acquire("user:b"); err != nil {
		t.Fatalf("acquire another subject: %v", err)
	}
	if code := CodeOf(manager.Acquire("user:c")); code != protocol.ErrorCodeSessionLimit {
		t.Fatalf("global cap = %q, want session_limit", code)
	}

	manager.Release("user:a")
	total, bySubject := manager.active()
	if total != 1 || bySubject["user:a"] != 0 || bySubject["user:b"] != 1 {
		t.Fatalf("after release: total=%d bySubject=%v", total, bySubject)
	}
	if err := manager.Acquire("user:a"); err != nil {
		t.Fatalf("acquire after release: %v", err)
	}

	manager.Release("user:a")
	manager.Release("user:b")
	manager.Release("user:a") // no matching acquisition: must not go negative
	if total, _ := manager.active(); total != 0 {
		t.Fatalf("total = %d after releasing everything, want 0", total)
	}
}

func TestManagerRequiresSettingsAndSubject(t *testing.T) {
	if _, err := NewManager(nil); err == nil {
		t.Fatal("NewManager(nil) succeeded")
	}
	manager, err := NewManager(testSettings(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	if code := CodeOf(manager.Acquire("")); code != protocol.ErrorCodeBadMessage {
		t.Fatalf("empty subject = %q, want bad_message", code)
	}
}
