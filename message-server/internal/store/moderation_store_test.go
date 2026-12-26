package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/message-server/internal/moderation"
)

func TestStoreLexiconReplaceCASAndPersist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db", "message.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	ctx := context.Background()
	now := int64(1000)

	initial, err := s.GetLexicon(ctx)
	if err != nil {
		t.Fatalf("initial lexicon: %v", err)
	}
	if initial.Revision != 1 || len(initial.Terms) != 0 {
		t.Fatalf("initial lexicon = %+v", initial)
	}

	terms := []moderation.Term{{Term: "forbiddenword", Action: moderation.ActionBlock}}
	replaced, err := s.ReplaceLexicon(ctx, initial.Revision, terms, "admin:lexicon", now)
	if err != nil {
		t.Fatalf("replace lexicon: %v", err)
	}
	if replaced.Revision != 2 || len(replaced.Terms) != 1 || replaced.Terms[0].Term != "forbiddenword" {
		t.Fatalf("replaced lexicon = %+v", replaced)
	}
	live := s.currentLexicon()
	if live == nil || live.Entries()[0].Action != moderation.ActionBlock {
		t.Fatalf("live matcher not swapped: %+v", live)
	}

	// Stale expected revision conflicts and leaves state unchanged.
	_, err = s.ReplaceLexicon(ctx, initial.Revision, []moderation.Term{{Term: "other", Action: moderation.ActionWarn}}, "admin:lexicon", now)
	if !errors.Is(err, ErrLexiconConflict) {
		t.Fatalf("stale replace err = %v, want lexicon_conflict", err)
	}
	after, err := s.GetLexicon(ctx)
	if err != nil {
		t.Fatalf("get lexicon: %v", err)
	}
	if after.Revision != 2 || len(after.Terms) != 1 || after.Terms[0].Term != "forbiddenword" {
		t.Fatalf("lexicon changed after conflict: %+v", after)
	}

	// Invalid terms fail compilation without touching stored state.
	_, err = s.ReplaceLexicon(ctx, 2, []moderation.Term{{Term: "", Action: moderation.ActionWarn}}, "admin:lexicon", now)
	if !errors.Is(err, ErrInvalidLexicon) {
		t.Fatalf("invalid term err = %v, want invalid_lexicon", err)
	}
	_, err = s.ReplaceLexicon(ctx, 2, []moderation.Term{{Term: "x", Action: "nope"}}, "admin:lexicon", now)
	if !errors.Is(err, ErrInvalidLexicon) {
		t.Fatalf("invalid action err = %v, want invalid_lexicon", err)
	}
	after, err = s.GetLexicon(ctx)
	if err != nil {
		t.Fatalf("get lexicon: %v", err)
	}
	if after.Revision != 2 || len(after.Terms) != 1 {
		t.Fatalf("lexicon changed after invalid replace: %+v", after)
	}

	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	persisted, err := reopened.GetLexicon(ctx)
	if err != nil {
		t.Fatalf("persisted lexicon: %v", err)
	}
	if persisted.Revision != 2 || len(persisted.Terms) != 1 || persisted.Terms[0].Term != "forbiddenword" {
		t.Fatalf("persisted lexicon = %+v", persisted)
	}
}

func TestRunGCPrunesModerationHistoryPreservesActiveState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db", "message.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	ctx := context.Background()
	now := int64(1000)
	defer func() { _ = s.Close() }()

	// An acked warning and an old lexicon event are past the cutoff.
	if _, err := s.CreateManualWarning(ctx, "alice", "old reason", "admin:mod", now); err != nil {
		t.Fatalf("create manual warning: %v", err)
	}
	warnings, err := s.ListUserWarnings(ctx, "alice")
	if err != nil {
		t.Fatalf("list warnings: %v", err)
	}
	if len(warnings) != 1 {
		t.Fatalf("expected one warning, got %d", len(warnings))
	}
	if err := s.AcknowledgeWarning(ctx, "alice", warnings[0].ID, now); err != nil {
		t.Fatalf("ack warning: %v", err)
	}
	lexicon, err := s.ReplaceLexicon(ctx, 1, []moderation.Term{{Term: "oldterm", Action: moderation.ActionBlock}}, "admin:lexicon", now)
	if err != nil {
		t.Fatalf("replace lexicon: %v", err)
	}
	_ = lexicon

	// An active (unacknowledged) warning and an active ban must survive.
	active, err := s.CreateManualWarning(ctx, "alice", "active reason", "admin:mod", now)
	if err != nil {
		t.Fatalf("create active warning: %v", err)
	}
	reason := "still banned"
	ban, err := s.BanUser(ctx, "alice", 1000000, &reason, "admin:ban", now)
	if err != nil {
		t.Fatalf("ban user: %v", err)
	}
	_ = ban

	gcNow := now + 2*86400
	result, err := s.RunGC(ctx, GcPolicy{ModerationHistoryRetentionDays: 1}, gcNow)
	if err != nil {
		t.Fatalf("run gc: %v", err)
	}
	if result.ModerationWarningsPurged != 1 || result.ModerationEventsPurged < 1 {
		t.Fatalf("gc moderation purges = warnings %d events %d, want warnings 1 events >=1: %+v",
			result.ModerationWarningsPurged, result.ModerationEventsPurged, result)
	}
	remainingEvents, _, err := s.ListModerationEvents(ctx, 100, nil)
	if err != nil {
		t.Fatalf("list events after gc: %v", err)
	}
	if len(remainingEvents) != 0 {
		t.Fatalf("expected all old events pruned, got %d: %+v", len(remainingEvents), remainingEvents)
	}

	remaining, err := s.ListUserWarnings(ctx, "alice")
	if err != nil {
		t.Fatalf("list warnings after gc: %v", err)
	}
	if len(remaining) != 1 || remaining[0].ID != active.ID {
		t.Fatalf("active warning not preserved: %+v", remaining)
	}
	banAfter, err := s.GetActiveBan(ctx, "alice", gcNow)
	if err != nil {
		t.Fatalf("active ban: %v", err)
	}
	if banAfter == nil || banAfter.Reason == nil || *banAfter.Reason != reason {
		t.Fatalf("active ban not preserved: %+v", banAfter)
	}
	lex, err := s.GetLexicon(ctx)
	if err != nil {
		t.Fatalf("lexicon after gc: %v", err)
	}
	if len(lex.Terms) != 1 || lex.Terms[0].Term != "oldterm" {
		t.Fatalf("lexicon not preserved: %+v", lex)
	}
}
