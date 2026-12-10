package httpapi

import (
	"math"
	"testing"
)

func TestAsInteger(t *testing.T) {
	cases := []struct {
		name  string
		value any
		want  int64
		ok    bool
	}{
		{name: "integer", value: float64(42), want: 42, ok: true},
		{name: "negative integer", value: float64(-42), want: -42, ok: true},
		{name: "zero", value: float64(0), want: 0, ok: true},
		{name: "nil", value: nil},
		{name: "string", value: "42"},
		{name: "fraction", value: 1.5},
		{name: "NaN", value: math.NaN()},
		{name: "positive infinity", value: math.Inf(1)},
		{name: "negative infinity", value: math.Inf(-1)},
		{name: "huge positive", value: 1e300},
		{name: "huge negative", value: -1e300},
		{name: "int64 overflow boundary", value: float64(math.MaxInt64)},
		{name: "int64 minimum", value: float64(math.MinInt64), want: math.MinInt64, ok: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := asInteger(tc.value)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("asInteger(%v) = %d, %v; want %d, %v", tc.value, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestIntQuery(t *testing.T) {
	cases := []struct {
		name     string
		raw      string
		fallback int
		min      int
		max      int
		want     int
	}{
		{name: "absent falls back", raw: "", fallback: 50, min: 1, max: 200, want: 50},
		{name: "non-numeric falls back", raw: "abc", fallback: 50, min: 1, max: 200, want: 50},
		{name: "NaN falls back", raw: "NaN", fallback: 50, min: 1, max: 200, want: 50},
		{name: "positive infinity falls back", raw: "+Inf", fallback: 50, min: 1, max: 200, want: 50},
		{name: "negative infinity falls back", raw: "-Inf", fallback: 50, min: 1, max: 200, want: 50},
		{name: "fraction floors", raw: "99.9", fallback: 50, min: 1, max: 200, want: 99},
		{name: "zero clamps to minimum", raw: "0", fallback: 50, min: 1, max: 200, want: 1},
		{name: "negative clamps to minimum", raw: "-10", fallback: 50, min: 1, max: 200, want: 1},
		{name: "minimum is inclusive", raw: "1", fallback: 50, min: 1, max: 200, want: 1},
		{name: "maximum is inclusive", raw: "200", fallback: 50, min: 1, max: 200, want: 200},
		{name: "above maximum clamps", raw: "201", fallback: 50, min: 1, max: 200, want: 200},
		{name: "huge positive clamps before conversion", raw: "1e300", fallback: 50, min: 1, max: 200, want: 200},
		{name: "huge negative clamps before conversion", raw: "-1e300", fallback: 50, min: 1, max: 200, want: 1},
		{name: "pagination offset clamps portably", raw: "9223372036854775807", fallback: 0, min: 0, max: maxPaginateOffset, want: maxPaginateOffset},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := intQuery(tc.raw, tc.fallback, tc.min, tc.max); got != tc.want {
				t.Fatalf("intQuery(%q) = %d, want %d", tc.raw, got, tc.want)
			}
		})
	}
}
