package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProbe(t *testing.T) {
	tests := map[string]struct {
		status int
		want   int
	}{
		"ready":    {status: http.StatusOK, want: 0},
		"degraded": {status: http.StatusServiceUnavailable, want: 1},
		"error":    {status: http.StatusInternalServerError, want: 1},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(test.status)
			}))
			defer server.Close()
			if got := probe(server.URL); got != test.want {
				t.Fatalf("probe = %d, want %d", got, test.want)
			}
		})
	}
}

func TestProbeUnreachable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := server.URL
	server.Close()
	if got := probe(url); got != 1 {
		t.Fatalf("probe = %d, want 1", got)
	}
}
