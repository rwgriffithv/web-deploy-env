package apierr

import "testing"

func TestRetryAfterErrors(t *testing.T) {
	if err := New(400, "bad_request"); err.Status != 400 || err.Message != "bad_request" || err.RetryAfter != 0 {
		t.Fatalf("New() = %+v", err)
	}
	cases := []struct {
		input int
		want  int
	}{
		{input: -5, want: 1},
		{input: 0, want: 1},
		{input: 1, want: 1},
		{input: 6, want: 6},
	}
	for _, tc := range cases {
		err := NewRetryAfter(429, "rate_limited", tc.input)
		if err.Status != 429 || err.Message != "rate_limited" || err.RetryAfter != tc.want {
			t.Fatalf("NewRetryAfter(..., %d) = %+v, want RetryAfter %d", tc.input, err, tc.want)
		}
	}
}
