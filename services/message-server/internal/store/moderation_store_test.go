package store

import (
	"context"
	"errors"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/testdb"
)

func TestStoreLexiconReplaceCASAndPersist(t *testing.T) {
	dsn := testdb.DSN(t)
	s, err := Open(context.Background(), Options{DatabaseURL: dsn})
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

	terms := []string{"forbiddenword"}
	replaced, err := s.ReplaceLexicon(ctx, initial.Revision, terms, "admin:lexicon", now)
	if err != nil {
		t.Fatalf("replace lexicon: %v", err)
	}
	if replaced.Revision != 2 || len(replaced.Terms) != 1 || replaced.Terms[0] != "forbiddenword" {
		t.Fatalf("replaced lexicon = %+v", replaced)
	}
	live := s.currentLexicon()
	if live == nil || len(live.Entries()) != 1 || live.Entries()[0].Normalized != "forbiddenword" {
		t.Fatalf("live matcher not swapped: %+v", live)
	}

	// Stale expected revision conflicts and leaves state unchanged.
	_, err = s.ReplaceLexicon(ctx, initial.Revision, []string{"other"}, "admin:lexicon", now)
	if !errors.Is(err, ErrLexiconConflict) {
		t.Fatalf("stale replace err = %v, want lexicon_conflict", err)
	}
	after, err := s.GetLexicon(ctx)
	if err != nil {
		t.Fatalf("get lexicon: %v", err)
	}
	if after.Revision != 2 || len(after.Terms) != 1 || after.Terms[0] != "forbiddenword" {
		t.Fatalf("lexicon changed after conflict: %+v", after)
	}

	// Invalid terms fail compilation without touching stored state.
	_, err = s.ReplaceLexicon(ctx, 2, []string{""}, "admin:lexicon", now)
	if !errors.Is(err, ErrInvalidLexicon) {
		t.Fatalf("invalid term err = %v, want invalid_lexicon", err)
	}
	_, err = s.ReplaceLexicon(ctx, 2, []string{"x", " x "}, "admin:lexicon", now)
	if !errors.Is(err, ErrInvalidLexicon) {
		t.Fatalf("duplicate term err = %v, want invalid_lexicon", err)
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
	reopened, err := Open(context.Background(), Options{DatabaseURL: dsn})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	persisted, err := reopened.GetLexicon(ctx)
	if err != nil {
		t.Fatalf("persisted lexicon: %v", err)
	}
	if persisted.Revision != 2 || len(persisted.Terms) != 1 || persisted.Terms[0] != "forbiddenword" {
		t.Fatalf("persisted lexicon = %+v", persisted)
	}
}

func TestRunGCPrunesModerationHistoryPreservesActiveState(t *testing.T) {
	s, err := Open(context.Background(), Options{DatabaseURL: testdb.DSN(t)})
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
	lexicon, err := s.ReplaceLexicon(ctx, 1, []string{"oldterm"}, "admin:lexicon", now)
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
	result := runGCOnce(t, s, GcPolicy{ModerationHistoryRetentionDays: 1}, gcNow).Result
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
	if len(lex.Terms) != 1 || lex.Terms[0] != "oldterm" {
		t.Fatalf("lexicon not preserved: %+v", lex)
	}
}

func TestModerationDirectoryFiltersSortsPaginationAndTimestamps(t *testing.T) {
	s, err := Open(context.Background(), Options{DatabaseURL: testdb.DSN(t)})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	queryNow := int64(5000)

	// alice: acknowledged warning at 1000, active warning at 3000, active ban
	// issued at 4000 until 6000.
	aliceWarn1, err := s.CreateManualWarning(ctx, "alice", "first", "admin:mod", 1000)
	if err != nil {
		t.Fatalf("alice warn1: %v", err)
	}
	if err := s.AcknowledgeWarning(ctx, "alice", aliceWarn1.ID, 2000); err != nil {
		t.Fatalf("alice ack: %v", err)
	}
	if _, err := s.CreateManualWarning(ctx, "alice", "second", "admin:mod", 3000); err != nil {
		t.Fatalf("alice warn2: %v", err)
	}
	if _, err := s.BanUser(ctx, "alice", 2000, nil, "admin:mod", 4000); err != nil {
		t.Fatalf("alice ban: %v", err)
	}
	// bob: one unacknowledged warning at 2000, no ban.
	if _, err := s.CreateManualWarning(ctx, "bob", "bob warning", "admin:mod", 2000); err != nil {
		t.Fatalf("bob warn: %v", err)
	}
	// erin: warning at 1000 and an expired ban issued at 2000 (until 3000).
	if _, err := s.CreateManualWarning(ctx, "erin", "erin warning", "admin:mod", 1000); err != nil {
		t.Fatalf("erin warn: %v", err)
	}
	if _, err := s.BanUser(ctx, "erin", 1000, nil, "admin:mod", 2000); err != nil {
		t.Fatalf("erin ban: %v", err)
	}
	// zoe: warning at 1000 and an active ban issued at 3000 until 8000.
	if _, err := s.CreateManualWarning(ctx, "zoe", "zoe warning", "admin:mod", 1000); err != nil {
		t.Fatalf("zoe warn: %v", err)
	}
	if _, err := s.BanUser(ctx, "zoe", 5000, nil, "admin:mod", 3000); err != nil {
		t.Fatalf("zoe ban: %v", err)
	}
	// grace: warning at 1000; ban issued at 2000 was lifted at 4000, so only
	// the retained ban_issued event remains for lastBannedAt.
	if _, err := s.CreateManualWarning(ctx, "grace", "grace warning", "admin:mod", 1000); err != nil {
		t.Fatalf("grace warn: %v", err)
	}
	if _, err := s.BanUser(ctx, "grace", 5000, nil, "admin:mod", 2000); err != nil {
		t.Fatalf("grace ban: %v", err)
	}
	if err := s.UnbanUser(ctx, "grace", "admin:mod", 4000); err != nil {
		t.Fatalf("grace unban: %v", err)
	}
	// heidi: warning at 1000 acknowledged at 2000 (zero unacknowledged, still
	// in the base population because the warning is not revoked).
	heidiWarn, err := s.CreateManualWarning(ctx, "heidi", "heidi warning", "admin:mod", 1000)
	if err != nil {
		t.Fatalf("heidi warn: %v", err)
	}
	if err := s.AcknowledgeWarning(ctx, "heidi", heidiWarn.ID, 2000); err != nil {
		t.Fatalf("heidi ack: %v", err)
	}
	// dave: revoked-only warning, not in the base population.
	daveWarn, err := s.CreateManualWarning(ctx, "dave", "revoked warning", "admin:mod", 1000)
	if err != nil {
		t.Fatalf("dave warn: %v", err)
	}
	if _, err := s.RevokeWarning(ctx, "dave", daveWarn.ID, "admin:mod", 2000); err != nil {
		t.Fatalf("dave revoke: %v", err)
	}
	// carol: expired ban only, not in the base population.
	if _, err := s.BanUser(ctx, "carol", 1000, nil, "admin:mod", 2000); err != nil {
		t.Fatalf("carol ban: %v", err)
	}
	// ivan: one revoked and one active warning; totalWarnings counts all
	// retained rows while unacknowledgedWarnings counts active only.
	ivanRevoked, err := s.CreateManualWarning(ctx, "ivan", "revoked", "admin:mod", 1000)
	if err != nil {
		t.Fatalf("ivan revoked warning: %v", err)
	}
	if _, err := s.RevokeWarning(ctx, "ivan", ivanRevoked.ID, "admin:mod", 2000); err != nil {
		t.Fatalf("ivan revoke: %v", err)
	}
	if _, err := s.CreateManualWarning(ctx, "ivan", "active", "admin:mod", 1500); err != nil {
		t.Fatalf("ivan active warning: %v", err)
	}

	baseQuery := ModerationDirectoryQuery{Limit: 20}
	page, err := s.ModerationDirectory(ctx, baseQuery, queryNow)
	if err != nil {
		t.Fatalf("base directory: %v", err)
	}
	if page.Total != 7 || page.Limit != 20 || page.Offset != 0 || len(page.Users) != 7 {
		t.Fatalf("base directory page = %+v", page)
	}
	gotSubs := make([]string, 0, len(page.Users))
	bySub := map[string]ModerationDirectoryUser{}
	for _, user := range page.Users {
		gotSubs = append(gotSubs, user.AuthSub)
		bySub[user.AuthSub] = user
	}
	wantOrder := []string{"alice", "bob", "ivan", "erin", "grace", "heidi", "zoe"}
	if len(gotSubs) != len(wantOrder) {
		t.Fatalf("base users = %v", gotSubs)
	}
	for i := range wantOrder {
		if gotSubs[i] != wantOrder[i] {
			t.Fatalf("default sort users = %v, want %v", gotSubs, wantOrder)
		}
	}
	for _, excluded := range []string{"carol", "dave"} {
		if _, present := bySub[excluded]; present {
			t.Fatalf("%s should be outside base population: %+v", excluded, bySub[excluded])
		}
	}

	alice := bySub["alice"]
	if alice.TotalWarnings != 2 || alice.UnacknowledgedWarnings != 1 ||
		alice.LastWarningAt == nil || *alice.LastWarningAt != 3000 ||
		alice.LastBannedAt == nil || *alice.LastBannedAt != 4000 {
		t.Fatalf("alice directory row = %+v", alice)
	}
	if alice.ActiveBan == nil || alice.ActiveBan.BannedUntil != 6000 ||
		alice.ActiveBan.IssuedBy != "admin:mod" || alice.ActiveBan.IssuedAt != 4000 {
		t.Fatalf("alice active ban = %+v", alice.ActiveBan)
	}
	bob := bySub["bob"]
	if bob.TotalWarnings != 1 || bob.UnacknowledgedWarnings != 1 ||
		bob.LastWarningAt == nil || *bob.LastWarningAt != 2000 ||
		bob.LastBannedAt != nil || bob.ActiveBan != nil {
		t.Fatalf("bob directory row = %+v", bob)
	}
	erin := bySub["erin"]
	if erin.ActiveBan != nil || erin.LastBannedAt == nil || *erin.LastBannedAt != 2000 {
		t.Fatalf("erin directory row = %+v", erin)
	}
	grace := bySub["grace"]
	if grace.ActiveBan != nil || grace.LastBannedAt == nil || *grace.LastBannedAt != 2000 {
		t.Fatalf("grace directory row = %+v", grace)
	}
	heidi := bySub["heidi"]
	if heidi.TotalWarnings != 1 || heidi.UnacknowledgedWarnings != 0 {
		t.Fatalf("heidi directory row = %+v", heidi)
	}
	ivan := bySub["ivan"]
	if ivan.TotalWarnings != 2 || ivan.UnacknowledgedWarnings != 1 ||
		ivan.LastWarningAt == nil || *ivan.LastWarningAt != 1500 {
		t.Fatalf("ivan directory row = %+v", ivan)
	}

	// Filters.
	filterCases := []struct {
		name     string
		query    ModerationDirectoryQuery
		wantSubs []string
	}{
		{"ban active", ModerationDirectoryQuery{BanStatus: "active", Limit: 20}, []string{"alice", "zoe"}},
		{"ban none", ModerationDirectoryQuery{BanStatus: "none", Limit: 20}, []string{"bob", "ivan", "erin", "grace", "heidi"}},
		{"warning active", ModerationDirectoryQuery{WarningStatus: "active", Limit: 20}, []string{"alice", "bob", "ivan", "erin", "grace", "zoe"}},
		{"warning none", ModerationDirectoryQuery{WarningStatus: "none", Limit: 20}, []string{"heidi"}},
		{"min warnings 2", ModerationDirectoryQuery{MinWarnings: 2, Limit: 20}, []string{"alice", "ivan"}},
		{"combined", ModerationDirectoryQuery{BanStatus: "active", WarningStatus: "active", MinWarnings: 2, Limit: 20}, []string{"alice"}},
	}
	for _, tc := range filterCases {
		got, err := s.ModerationDirectory(ctx, tc.query, queryNow)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		subs := make([]string, 0, len(got.Users))
		for _, user := range got.Users {
			subs = append(subs, user.AuthSub)
		}
		if len(subs) != len(tc.wantSubs) {
			t.Fatalf("%s subs = %v, want %v", tc.name, subs, tc.wantSubs)
		}
		for i := range tc.wantSubs {
			if subs[i] != tc.wantSubs[i] {
				t.Fatalf("%s subs = %v, want %v", tc.name, subs, tc.wantSubs)
			}
		}
		if got.Total != len(tc.wantSubs) {
			t.Fatalf("%s total = %d, want %d", tc.name, got.Total, len(tc.wantSubs))
		}
	}

	// Sorts with nulls last and auth_sub tie-break.
	sortCases := []struct {
		name      string
		sort      string
		direction string
		wantSubs  []string
	}{
		{"last warning asc", "last_warning", "asc", []string{"erin", "grace", "heidi", "zoe", "ivan", "bob", "alice"}},
		{"last warning desc", "last_warning", "desc", []string{"alice", "bob", "ivan", "erin", "grace", "heidi", "zoe"}},
		{"total warnings asc", "total_warnings", "asc", []string{"bob", "erin", "grace", "heidi", "zoe", "alice", "ivan"}},
		{"total warnings desc", "total_warnings", "desc", []string{"alice", "ivan", "bob", "erin", "grace", "heidi", "zoe"}},
		{"unacknowledged asc", "unacknowledged_warnings", "asc", []string{"heidi", "alice", "bob", "erin", "grace", "ivan", "zoe"}},
		{"unacknowledged desc", "unacknowledged_warnings", "desc", []string{"alice", "bob", "erin", "grace", "ivan", "zoe", "heidi"}},
		{"last ban asc", "last_ban", "asc", []string{"erin", "grace", "zoe", "alice", "bob", "heidi", "ivan"}},
		{"last ban desc", "last_ban", "desc", []string{"alice", "zoe", "erin", "grace", "bob", "heidi", "ivan"}},
		{"ban expiry asc", "ban_expiry", "asc", []string{"alice", "zoe", "bob", "erin", "grace", "heidi", "ivan"}},
		{"ban expiry desc", "ban_expiry", "desc", []string{"zoe", "alice", "bob", "erin", "grace", "heidi", "ivan"}},
	}
	for _, tc := range sortCases {
		got, err := s.ModerationDirectory(ctx, ModerationDirectoryQuery{
			Limit: 20, Sort: tc.sort, Direction: tc.direction,
		}, queryNow)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		subs := make([]string, 0, len(got.Users))
		for _, user := range got.Users {
			subs = append(subs, user.AuthSub)
		}
		if len(subs) != len(tc.wantSubs) {
			t.Fatalf("%s subs = %v, want %v", tc.name, subs, tc.wantSubs)
		}
		for i := range tc.wantSubs {
			if subs[i] != tc.wantSubs[i] {
				t.Fatalf("%s subs = %v, want %v", tc.name, subs, tc.wantSubs)
			}
		}
	}

	// Pagination and authSubs semantics.
	page1, err := s.ModerationDirectory(ctx, ModerationDirectoryQuery{Limit: 2}, queryNow)
	if err != nil || page1.Total != 7 || len(page1.Users) != 2 {
		t.Fatalf("page1 = %+v, %v", page1, err)
	}
	page2, err := s.ModerationDirectory(ctx, ModerationDirectoryQuery{Limit: 2, Offset: 2}, queryNow)
	if err != nil || page2.Total != 7 || len(page2.Users) != 2 {
		t.Fatalf("page2 = %+v, %v", page2, err)
	}
	if page1.Users[0].AuthSub != "alice" || page1.Users[1].AuthSub != "bob" ||
		page2.Users[0].AuthSub != "ivan" || page2.Users[1].AuthSub != "erin" {
		t.Fatalf("pagination mismatch: %+v / %+v", page1, page2)
	}
	beyond, err := s.ModerationDirectory(ctx, ModerationDirectoryQuery{Limit: 2, Offset: 20}, queryNow)
	if err != nil || beyond.Total != 7 || len(beyond.Users) != 0 || beyond.Offset != 20 {
		t.Fatalf("beyond page = %+v, %v", beyond, err)
	}
	emptySubs, err := s.ModerationDirectory(ctx, ModerationDirectoryQuery{AuthSubs: []string{}, Limit: 20, Offset: 3}, queryNow)
	if err != nil || emptySubs.Total != 0 || len(emptySubs.Users) != 0 || emptySubs.Offset != 3 {
		t.Fatalf("empty authSubs = %+v, %v", emptySubs, err)
	}
	filtered, err := s.ModerationDirectory(ctx, ModerationDirectoryQuery{
		AuthSubs: []string{"bob", "alice", "missing"}, Limit: 20,
	}, queryNow)
	if err != nil || filtered.Total != 2 || len(filtered.Users) != 2 ||
		filtered.Users[0].AuthSub != "alice" || filtered.Users[1].AuthSub != "bob" {
		t.Fatalf("authSubs filter = %+v, %v", filtered, err)
	}

	// Validation fails closed.
	badQueries := []ModerationDirectoryQuery{
		{AuthSubs: []string{"bad sub"}, Limit: 20},
		{AuthSubs: []string{"alice", "alice"}, Limit: 20},
		{Limit: 0},
		{Limit: 101},
		{Limit: 20, Offset: -1},
		{Limit: 20, Offset: 1000001},
		{Limit: 20, MinWarnings: -1},
		{Limit: 20, MinWarnings: 1000001},
		{Limit: 20, BanStatus: "expired"},
		{Limit: 20, WarningStatus: "revoked"},
		{Limit: 20, Sort: "lexicon"},
		{Limit: 20, Direction: "sideways"},
	}
	for _, query := range badQueries {
		if _, err := s.ModerationDirectory(ctx, query, queryNow); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("invalid directory query %+v err = %v", query, err)
		}
	}
	tooMany := make([]string, MaxAdminWarningList+1)
	for i := range tooMany {
		tooMany[i] = "user-" + string(rune('a'+i%26)) + "-" + itoa(i)
	}
	if _, err := s.ModerationDirectory(ctx, ModerationDirectoryQuery{AuthSubs: tooMany, Limit: 20}, queryNow); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("too many authSubs err = %v", err)
	}
}
