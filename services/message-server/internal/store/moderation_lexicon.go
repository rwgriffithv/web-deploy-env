package store

import (
	"context"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/moderation"
)

func (s *Store) initModeration(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO moderation_lexicon (id, revision, updated_at, updated_by)
		 VALUES (1, 1, to_timestamp(0), 'system:initial')
		 ON CONFLICT (id) DO NOTHING`,
	); err != nil {
		return err
	}
	lexicon, err := s.loadModerationLexicon(ctx)
	if err != nil {
		return err
	}
	s.lexicon.Store(lexicon)
	return nil
}

func (s *Store) loadModerationLexicon(ctx context.Context) (*moderation.Lexicon, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT raw_term FROM moderation_terms ORDER BY term ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	terms := []string{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		terms = append(terms, raw)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	lexicon, err := moderation.Compile(terms)
	if err != nil {
		return nil, ErrInvalidLexicon
	}
	return lexicon, nil
}

func (s *Store) currentLexicon() *moderation.Lexicon {
	return s.lexicon.Load()
}

// GetLexicon returns the stored lexicon metadata and raw terms.
func (s *Store) GetLexicon(ctx context.Context) (*ModerationLexicon, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var (
		meta      ModerationLexicon
		updatedAt time.Time
	)
	if err := tx.QueryRowContext(ctx,
		`SELECT revision, updated_at, updated_by FROM moderation_lexicon WHERE id = 1`,
	).Scan(&meta.Revision, &updatedAt, &meta.UpdatedBy); err != nil {
		return nil, err
	}
	meta.UpdatedAt = updatedAt.Unix()
	rows, err := tx.QueryContext(ctx,
		`SELECT raw_term FROM moderation_terms ORDER BY term ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	meta.Terms = []string{}
	for rows.Next() {
		var term string
		if err := rows.Scan(&term); err != nil {
			return nil, err
		}
		meta.Terms = append(meta.Terms, term)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &meta, nil
}

// ReplaceLexicon validates and compiles the full replacement before a CAS
// transaction updates lexical rows and appends one audit event, then swaps
// the live matcher.
func (s *Store) ReplaceLexicon(ctx context.Context, expectedRevision int, terms []string, actor string, now int64) (*ModerationLexicon, error) {
	if !validModerationActor(actor) {
		return nil, ErrInvalidRequest
	}
	if expectedRevision < 1 {
		return nil, ErrInvalidLexicon
	}
	compiled, err := moderation.Compile(terms)
	if err != nil {
		return nil, ErrInvalidLexicon
	}
	if now == 0 {
		now = nowUnix()
	}
	entries := compiled.Entries()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var current int
	if err := tx.QueryRowContext(ctx,
		`SELECT revision FROM moderation_lexicon WHERE id = 1`,
	).Scan(&current); err != nil {
		return nil, err
	}
	if current != expectedRevision {
		return nil, ErrLexiconConflict
	}
	revision := current + 1
	if _, err := tx.ExecContext(ctx,
		`UPDATE moderation_lexicon SET revision = $1, updated_at = $2, updated_by = $3 WHERE id = 1`,
		revision, unixTimestamp(now), actor,
	); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM moderation_terms`); err != nil {
		return nil, err
	}
	statement, err := tx.PrepareContext(ctx,
		`INSERT INTO moderation_terms (term, raw_term) VALUES ($1, $2)`)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if _, err := statement.ExecContext(ctx, entry.Normalized, entry.Raw); err != nil {
			_ = statement.Close()
			return nil, err
		}
	}
	if err := statement.Close(); err != nil {
		return nil, err
	}
	detail := "revision=" + itoa(revision) + " terms=" + itoa(len(entries))
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO moderation_events (kind, auth_sub, actor, detail, created_at)
		 VALUES ($1, NULL, $2, $3, $4)`,
		ModerationEventLexiconReplaced, actor, detail, unixTimestamp(now),
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.lexicon.Store(compiled)
	apiTerms := make([]string, 0, len(entries))
	for _, entry := range entries {
		apiTerms = append(apiTerms, entry.Raw)
	}
	return &ModerationLexicon{
		Revision: revision, UpdatedAt: now, UpdatedBy: actor, Terms: apiTerms,
	}, nil
}
