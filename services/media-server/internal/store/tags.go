package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/textnorm"
)

const MaxReferenceTags = 32

var (
	ErrTagNotFound     = errors.New("tag not found")
	ErrTagNameConflict = errors.New("tag name conflict")
	ErrInvalidTagName  = errors.New("invalid tag name")
	ErrInvalidTagID    = errors.New("invalid tag id")
	ErrTooManyTags     = errors.New("too many tags")
)

// IsValidTagID reports whether value is a 64-character lowercase hex tag id.
func IsValidTagID(value string) bool {
	if len(value) != 64 {
		return false
	}
	for index := 0; index < len(value); index++ {
		ch := value[index]
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return false
		}
	}
	return true
}

func newTagID() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generate tag id: %w", err)
	}
	return hex.EncodeToString(raw), nil
}

func isUniqueConstraint(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "unique constraint")
}

const tagReferenceCountSQL = `(
	SELECT COUNT(*)
	FROM reference_tags rt
	JOIN asset_refs r ON r.namespace = rt.namespace AND r.ref_key = rt.ref_key
	JOIN assets a ON a.id = r.asset_id
	WHERE rt.namespace = t.namespace AND rt.tag_id = t.id
	  AND a.unreferenced_at IS NULL
	  AND EXISTS (SELECT 1 FROM asset_refs x WHERE x.asset_id = a.id)
)`

var tagColumns = `t.id, t.namespace, t.name, ` + tagReferenceCountSQL + `, ` +
	tsCol("t.created_at") + `, ` + tsCol("t.updated_at")

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func scanTag(row rowScanner) (*Tag, error) {
	var tag Tag
	if err := row.Scan(
		&tag.ID, &tag.Namespace, &tag.Name, &tag.ReferenceCount,
		&tag.CreatedAt, &tag.UpdatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &tag, nil
}

func getTagByID(ctx context.Context, q rowQuerier, id string) (*Tag, error) {
	return scanTag(q.QueryRowContext(ctx,
		`SELECT `+tagColumns+` FROM tags t WHERE t.id = $1`, id,
	))
}

// GetTag returns one tag with its current namespace-wide live reference count.
func (s *Store) GetTag(ctx context.Context, id string) (*Tag, error) {
	if !IsValidTagID(id) {
		return nil, ErrInvalidTagID
	}
	return getTagByID(ctx, s.db, id)
}

// ListTags returns namespace-scoped tags ordered by normalized name and id.
func (s *Store) ListTags(
	ctx context.Context,
	namespace, query string,
	limit, offset int,
) ([]Tag, int, error) {
	filter := ` WHERE t.namespace = $1`
	args := []any{namespace}
	if query != "" {
		args = append(args, query)
		filter += ` AND position($2 in t.normalized_name) > 0`
	}
	var total int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM tags t`+filter, args...,
	).Scan(&total); err != nil {
		return nil, 0, err
	}
	listArgs := make([]any, 0, len(args)+2)
	listArgs = append(listArgs, args...)
	listArgs = append(listArgs, limit, offset)
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+tagColumns+` FROM tags t`+filter+`
		 ORDER BY t.normalized_name ASC, t.id ASC LIMIT $`+itoa(len(listArgs)-1)+` OFFSET $`+itoa(len(listArgs)),
		listArgs...,
	)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	items := []Tag{}
	for rows.Next() {
		tag, err := scanTag(rows)
		if err != nil {
			return nil, 0, err
		}
		items = append(items, *tag)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

func ensureTagTx(
	ctx context.Context,
	tx *sql.Tx,
	namespace, display, normalized string,
) (string, bool, error) {
	var existing string
	err := tx.QueryRowContext(ctx,
		`SELECT id FROM tags WHERE namespace = $1 AND normalized_name = $2`,
		namespace, normalized,
	).Scan(&existing)
	if err == nil {
		return existing, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}
	for attempt := 0; attempt < 5; attempt++ {
		id, idErr := newTagID()
		if idErr != nil {
			return "", false, idErr
		}
		var insertedID string
		insertErr := tx.QueryRowContext(ctx,
			`INSERT INTO tags (id, namespace, name, normalized_name)
			 VALUES ($1, $2, $3, $4)
			 ON CONFLICT (namespace, normalized_name) DO NOTHING
			 RETURNING id`,
			id, namespace, display, normalized,
		).Scan(&insertedID)
		if insertErr == nil {
			return insertedID, true, nil
		}
		if !errors.Is(insertErr, sql.ErrNoRows) {
			if !isUniqueConstraint(insertErr) {
				return "", false, insertErr
			}
		}
		var conflict string
		if checkErr := tx.QueryRowContext(ctx,
			`SELECT id FROM tags WHERE namespace = $1 AND normalized_name = $2`,
			namespace, normalized,
		).Scan(&conflict); checkErr == nil {
			return conflict, false, nil
		} else if !errors.Is(checkErr, sql.ErrNoRows) {
			return "", false, checkErr
		}
	}
	return "", false, errors.New("allocate tag id: exhausted retries")
}

// EnsureTag returns the namespace-scoped tag matching rawName's normalized
// name, creating it with a stable random id when absent.
func (s *Store) EnsureTag(ctx context.Context, namespace, rawName string) (*Tag, bool, error) {
	display, normalized, err := textnorm.NormalizeTagName(rawName)
	if err != nil {
		return nil, false, ErrInvalidTagName
	}
	var tag *Tag
	var created bool
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		id, inserted, err := ensureTagTx(ctx, tx, namespace, display, normalized)
		if err != nil {
			return err
		}
		created = inserted
		tag, err = getTagByID(ctx, tx, id)
		if err != nil {
			return err
		}
		if tag == nil {
			return ErrTagNotFound
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return tag, created, nil
}

// RenameTag changes a tag's display name while preserving its id and
// memberships.
func (s *Store) RenameTag(ctx context.Context, id, rawName string) (*Tag, error) {
	if !IsValidTagID(id) {
		return nil, ErrInvalidTagID
	}
	var renamed *Tag
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		current, err := getTagByID(ctx, tx, id)
		if err != nil {
			return err
		}
		if current == nil {
			return ErrTagNotFound
		}
		display, normalized, err := textnorm.NormalizeTagName(rawName)
		if err != nil {
			return ErrInvalidTagName
		}
		var currentNormalized string
		if err := tx.QueryRowContext(ctx,
			`SELECT normalized_name FROM tags WHERE id = $1 FOR UPDATE`, id,
		).Scan(&currentNormalized); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrTagNotFound
			}
			return err
		}
		if normalized != currentNormalized {
			var other string
			err := tx.QueryRowContext(ctx,
				`SELECT id FROM tags WHERE namespace = $1 AND normalized_name = $2 AND id <> $3`,
				current.Namespace, normalized, id,
			).Scan(&other)
			if err == nil {
				return ErrTagNameConflict
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if current.Name != display || currentNormalized != normalized {
			if _, err := tx.ExecContext(ctx,
				`UPDATE tags
				 SET name = $1, normalized_name = $2, updated_at = now()
				 WHERE id = $3`,
				display, normalized, id,
			); err != nil {
				if isUniqueConstraint(err) {
					return ErrTagNameConflict
				}
				return err
			}
		}
		renamed, err = getTagByID(ctx, tx, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return renamed, nil
}

// DeleteTag deletes a tag definition and cascades membership rows.
func (s *Store) DeleteTag(ctx context.Context, id string) (bool, error) {
	if !IsValidTagID(id) {
		return false, ErrInvalidTagID
	}
	removed := false
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `DELETE FROM tags WHERE id = $1`, id)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		removed = count > 0
		return nil
	})
	return removed, err
}
