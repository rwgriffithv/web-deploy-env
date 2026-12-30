package cursor

import (
	"errors"
	"strings"
	"testing"
)

func TestEmailJobsCursorRoundTripAndBindings(t *testing.T) {
	c := testCodec(t, testSecretA)
	other := testCodec(t, testSecretB)

	states := []string{"failed", "skipped", "pending", "sending", "sent", "all"}
	var first string
	for _, state := range states {
		sealed, err := c.SealEmailJobs(state, UpdatedPosition{UpdatedAt: 1800000000, ID: "job-1"})
		if err != nil {
			t.Fatalf("seal %s: %v", state, err)
		}
		got, err := c.OpenEmailJobs(state, sealed)
		if err != nil || got.UpdatedAt != 1800000000 || got.ID != "job-1" {
			t.Fatalf("open %s = %+v, %v", state, got, err)
		}
		if first == "" {
			first = sealed
		} else if sealed == first {
			t.Fatal("email cursor nonce reuse produced identical value")
		}
		for _, otherState := range states {
			if otherState == state {
				continue
			}
			if _, err := c.OpenEmailJobs(otherState, sealed); !errors.Is(err, ErrInvalid) {
				t.Fatalf("state confusion %s -> %s = %v, want ErrInvalid", state, otherState, err)
			}
		}
		if _, err := other.OpenEmailJobs(state, sealed); !errors.Is(err, ErrInvalid) {
			t.Fatalf("wrong key open %s = %v, want ErrInvalid", state, err)
		}
		// A route cursor cannot be replayed as an email cursor and vice versa.
		created, err := c.SealCreated(RouteGroups, CreatedPosition{CreatedAt: 1, ID: "g"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.OpenEmailJobs(state, created); !errors.Is(err, ErrInvalid) {
			t.Fatalf("cross-route replay = %v, want ErrInvalid", err)
		}
		if _, err := c.OpenCreated(RouteGroups, sealed); !errors.Is(err, ErrInvalid) {
			t.Fatalf("email cursor accepted as created route = %v", err)
		}
	}

	if _, err := c.SealEmailJobs("bogus", UpdatedPosition{UpdatedAt: 1, ID: "job-1"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bogus state seal = %v", err)
	}
	if _, err := c.SealEmailJobs("failed", UpdatedPosition{UpdatedAt: -1, ID: "job-1"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("negative updatedAt seal = %v", err)
	}
	for _, id := range []string{"", "   ", strings.Repeat("x", 129)} {
		if _, err := c.SealEmailJobs("failed", UpdatedPosition{UpdatedAt: 1, ID: id}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("bad id %q seal = %v", id, err)
		}
	}
	if _, err := c.OpenEmailJobs("bogus", first); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bogus state open = %v", err)
	}
	// Zero updated_at and a valid bounded ID are accepted.
	zero, err := c.SealEmailJobs("failed", UpdatedPosition{UpdatedAt: 0, ID: "job-0"})
	if err != nil {
		t.Fatalf("zero timestamp seal = %v", err)
	}
	got, err := c.OpenEmailJobs("failed", zero)
	if err != nil || got.UpdatedAt != 0 || got.ID != "job-0" {
		t.Fatalf("zero timestamp open = %+v, %v", got, err)
	}
}
