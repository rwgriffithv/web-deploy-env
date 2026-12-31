// Package testdb provides ephemeral PostgreSQL database isolation for tests.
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

// DSN creates a unique database in TEST_DATABASE_URL and returns a DSN that
// connects to it. Each database is dropped on cleanup. Database-level
// isolation keeps PostgreSQL advisory locks from colliding across parallel
// test packages.
func DSN(t testing.TB) string {
	t.Helper()
	raw := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if raw == "" {
		t.Skip("TEST_DATABASE_URL is not set; skipping PostgreSQL integration test")
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" {
		t.Fatalf("parse TEST_DATABASE_URL as a URL: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	adminCfg, err := pgx.ParseConfig(raw)
	if err != nil {
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	conn, err := pgx.ConnectConfig(ctx, adminCfg)
	if err != nil {
		t.Fatalf("connect TEST_DATABASE_URL: %v", err)
	}
	name := fmt.Sprintf("test_%d_%d_%d", os.Getpid(), time.Now().UnixNano(), counter.Add(1))
	if _, err := conn.Exec(ctx, `CREATE DATABASE "`+name+`"`); err != nil {
		_ = conn.Close(ctx)
		t.Fatalf("create test database: %v", err)
	}
	_ = conn.Close(ctx)
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer ccancel()
		ccfg, _ := pgx.ParseConfig(raw)
		c, cerr := pgx.ConnectConfig(cctx, ccfg)
		if cerr == nil {
			_, _ = c.Exec(cctx, `DROP DATABASE IF EXISTS "`+name+`" WITH (FORCE)`)
			_ = c.Close(cctx)
		}
	})
	testURL := *parsed
	testURL.Path = "/" + name
	query := testURL.Query()
	query.Del("search_path")
	testURL.RawQuery = query.Encode()
	return testURL.String()
}
