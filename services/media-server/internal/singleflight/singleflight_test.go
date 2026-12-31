package singleflight

import (
	"errors"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
)

func TestRunsOneTaskAtATime(t *testing.T) {
	flight := &Flight{}
	gate := make(chan struct{})
	firstDone := make(chan string, 1)
	go func() {
		value, err := Run(flight, func() (string, error) {
			<-gate
			return "first", nil
		})
		if err != nil {
			firstDone <- "error: " + err.Error()
			return
		}
		firstDone <- value
	}()

	// Wait until the first run holds the lock.
	for {
		flight.mu.Lock()
		running := flight.running
		flight.mu.Unlock()
		if running {
			break
		}
	}
	_, err := Run(flight, func() (string, error) { return "second", nil })
	var apiErr *apierr.Error
	if !errors.As(err, &apiErr) || apiErr.Status != 409 {
		t.Fatalf("concurrent run should fail with 409, got %v", err)
	}

	close(gate)
	if value := <-firstDone; value != "first" {
		t.Fatalf("first = %q", value)
	}
	value, err := Run(flight, func() (string, error) { return "third", nil })
	if err != nil || value != "third" {
		t.Fatalf("third = %q, %v", value, err)
	}
}

func TestReleasesAfterFailure(t *testing.T) {
	flight := &Flight{}
	boom := errors.New("boom")
	if _, err := Run(flight, func() (string, error) { return "", boom }); !errors.Is(err, boom) {
		t.Fatalf("unexpected error: %v", err)
	}
	value, err := Run(flight, func() (string, error) { return "ok", nil })
	if err != nil || value != "ok" {
		t.Fatalf("after failure: %q, %v", value, err)
	}
}
