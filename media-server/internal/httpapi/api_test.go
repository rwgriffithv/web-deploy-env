package httpapi

import (
	"math"
	"testing"
)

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

func TestParseTTL(t *testing.T) {
	cases := []struct {
		name     string
		value    any
		fallback int
		want     int
	}{
		{name: "missing falls back", value: nil, fallback: 600, want: 600},
		{name: "non-numeric falls back", value: "abc", fallback: 600, want: 600},
		{name: "NaN falls back", value: math.NaN(), fallback: 600, want: 600},
		{name: "positive infinity falls back", value: math.Inf(1), fallback: 600, want: 600},
		{name: "negative infinity falls back", value: math.Inf(-1), fallback: 600, want: 600},
		{name: "zero falls back", value: float64(0), fallback: 600, want: 600},
		{name: "negative falls back", value: float64(-5), fallback: 600, want: 600},
		{name: "below minimum clamps", value: float64(30), fallback: 600, want: 60},
		{name: "fraction below minimum clamps", value: 59.9, fallback: 600, want: 60},
		{name: "minimum is inclusive", value: float64(60), fallback: 600, want: 60},
		{name: "fraction floors", value: 600.9, fallback: 900, want: 600},
		{name: "maximum is inclusive", value: float64(3600), fallback: 600, want: 3600},
		{name: "above maximum clamps", value: float64(3601), fallback: 600, want: 3600},
		{name: "huge positive clamps before conversion", value: float64(1e300), fallback: 600, want: 3600},
		{name: "string parses", value: "900", fallback: 600, want: 900},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseTTL(tc.value, tc.fallback); got != tc.want {
				t.Fatalf("parseTTL(%v) = %d, want %d", tc.value, got, tc.want)
			}
		})
	}
}
