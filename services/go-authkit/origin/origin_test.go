package origin

import "testing"

func TestNormalize(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"HTTPS://Example.TEST/", "https://example.test"},
		{" https://example.test:443 ", "https://example.test"},
		{"http://example.test:80", "http://example.test"},
		{"https://example.test:8443", "https://example.test:8443"},
		{"http://[::1]:80", "http://[::1]"},
	}
	for _, tc := range cases {
		got, err := Normalize(tc.raw)
		if err != nil {
			t.Fatalf("Normalize(%q): %v", tc.raw, err)
		}
		if got != tc.want {
			t.Fatalf("Normalize(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestNormalizeRejectsInvalid(t *testing.T) {
	for _, raw := range []string{
		"", "   ", "example.test", "ftp://example.test",
		"https://example.test/path", "https://example.test?query",
		"https://example.test#fragment", "https://user:pass@example.test",
		"https://example.test/?query", "https:///missing-host",
	} {
		if _, err := Normalize(raw); err == nil {
			t.Fatalf("Normalize(%q) unexpectedly succeeded", raw)
		}
	}
}
