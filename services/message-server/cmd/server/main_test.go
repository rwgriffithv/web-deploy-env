package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

type fakeDatabaseCloser struct {
	called bool
	err    error
}

func (f *fakeDatabaseCloser) CloseDB() error {
	f.called = true
	return f.err
}

func TestFinishDatabaseShutdown(t *testing.T) {
	t.Run("maintenance failure skips close and returns nonzero", func(t *testing.T) {
		var logs bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logs, nil))
		database := &fakeDatabaseCloser{}
		if code := finishDatabaseShutdown(database, context.DeadlineExceeded, logger); code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if database.called {
			t.Fatal("CloseDB was called after maintenance shutdown failure")
		}
		if text := logs.String(); !strings.Contains(text, "maintenance shutdown failed") ||
			!strings.Contains(text, "context deadline exceeded") {
			t.Fatalf("shutdown log = %s", text)
		}
	})

	t.Run("close failure returns nonzero", func(t *testing.T) {
		var logs bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logs, nil))
		database := &fakeDatabaseCloser{err: errors.New("close failed")}
		if code := finishDatabaseShutdown(database, nil, logger); code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if !database.called {
			t.Fatal("CloseDB was not called")
		}
		if text := logs.String(); !strings.Contains(text, "close database failed") {
			t.Fatalf("close log = %s", text)
		}
	})

	t.Run("success closes database", func(t *testing.T) {
		var logs bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logs, nil))
		database := &fakeDatabaseCloser{}
		if code := finishDatabaseShutdown(database, nil, logger); code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if !database.called {
			t.Fatal("CloseDB was not called")
		}
		if logs.Len() != 0 {
			t.Fatalf("unexpected logs = %s", logs.String())
		}
	})
}
