// Package testdb provides ephemeral PostgreSQL schema isolation for tests.
// Tests that need PostgreSQL skip cleanly when TEST_DATABASE_URL is unset.
package testdb

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

var counter atomic.Uint64

// DSN creates a unique schema in TEST_DATABASE_URL and returns a DSN whose
// connections use that schema via search_path. The schema is dropped on cleanup.
func DSN(t testing.TB) string {
	t.Helper()
	raw := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if raw == "" {
		t.Skip("TEST_DATABASE_URL is not set; skipping PostgreSQL integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cfg, err := pgx.ParseConfig(raw)
	if err != nil {
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect TEST_DATABASE_URL: %v", err)
	}
	schema := fmt.Sprintf("test_%d_%d_%d", os.Getpid(), time.Now().UnixNano(), counter.Add(1))
	if _, err := conn.Exec(ctx, `CREATE SCHEMA "`+schema+`"`); err != nil {
		_ = conn.Close(ctx)
		t.Fatalf("create test schema: %v", err)
	}
	_ = conn.Close(ctx)
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer ccancel()
		ccfg, _ := pgx.ParseConfig(raw)
		c, cerr := pgx.ConnectConfig(cctx, ccfg)
		if cerr == nil {
			_, _ = c.Exec(cctx, `DROP SCHEMA IF EXISTS "`+schema+`" CASCADE`)
			_ = c.Close(cctx)
		}
	})
	sep := "?"
	if strings.Contains(raw, "?") {
		sep = "&"
	}
	return raw + sep + "search_path=" + url.QueryEscape(schema)
}
