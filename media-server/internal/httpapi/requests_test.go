package httpapi

import (
	"net/http"
	"testing"
)

func TestSignBodyValidation(t *testing.T) {
	e := newEnv(t)
	asset := uploadAsset(t, e, "doc.pdf")
	e.referenceAsset(t, asset)
	path := "/media/api/v1/media/" + asset + "/sign"

	for _, body := range [][]byte{nil, []byte(`[]`), []byte(`{"file":1}`), []byte(`{"file":null}`)} {
		response, payload := e.api(t, http.MethodPost, path, body)
		if response.StatusCode != http.StatusBadRequest || decode(t, payload)["error"] != "file_required" {
			t.Fatalf("sign body %q = %d %s, want 400 file_required", body, response.StatusCode, payload)
		}
	}

	response, payload := e.api(t, http.MethodPost, path, []byte(`{"file":"original.pdf","ttl":null}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("sign with null ttl = %d %s", response.StatusCode, payload)
	}
	if got := decode(t, payload)["ttl"]; got != float64(600) {
		t.Fatalf("null ttl = %v, want the 600s default", got)
	}

	// Numeric strings and unparseable values keep the historical coercion:
	// numeric strings are accepted, anything else falls back to the default.
	response, payload = e.api(t, http.MethodPost, path, []byte(`{"file":"original.pdf","ttl":"300"}`))
	if response.StatusCode != http.StatusOK || decode(t, payload)["ttl"] != float64(300) {
		t.Fatalf("quoted ttl = %d %s", response.StatusCode, payload)
	}
	response, payload = e.api(t, http.MethodPost, path, []byte(`{"file":"original.pdf","ttl":"abc"}`))
	if response.StatusCode != http.StatusOK || decode(t, payload)["ttl"] != float64(600) {
		t.Fatalf("invalid ttl = %d %s", response.StatusCode, payload)
	}
}

func TestUploadGrantBodyFallbacks(t *testing.T) {
	e := newEnv(t)
	const maxBytes = 1024 * 1024

	for _, body := range [][]byte{nil, []byte(`[]`), []byte(`null`)} {
		response, payload := e.api(t, http.MethodPost, "/media/api/v1/upload-grants", body)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("grant body %q = %d %s", body, response.StatusCode, payload)
		}
		if got := decode(t, payload)["maxBytes"]; got != float64(maxBytes) {
			t.Fatalf("grant body %q maxBytes = %v, want %d", body, got, maxBytes)
		}
	}

	cases := []struct {
		name string
		body string
		want float64
	}{
		{name: "numeric string", body: `{"maxBytes":"500000"}`, want: 500000},
		{name: "zero falls back", body: `{"maxBytes":0}`, want: maxBytes},
		{name: "unparseable falls back", body: `{"maxBytes":"abc"}`, want: maxBytes},
		{name: "null falls back", body: `{"maxBytes":null}`, want: maxBytes},
		{name: "above cap clamps", body: `{"maxBytes":999999999}`, want: maxBytes},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response, payload := e.api(t, http.MethodPost, "/media/api/v1/upload-grants", []byte(tc.body))
			if response.StatusCode != http.StatusOK {
				t.Fatalf("grant = %d %s", response.StatusCode, payload)
			}
			if got := decode(t, payload)["maxBytes"]; got != tc.want {
				t.Fatalf("maxBytes = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestReferenceRequestFields(t *testing.T) {
	e := newEnv(t)
	asset := uploadAsset(t, e, "doc.pdf")

	response, payload := e.api(t, http.MethodPut, "/media/api/v1/refs/app/key", []byte(`{"assetId":1}`))
	if response.StatusCode != http.StatusBadRequest || decode(t, payload)["error"] != "invalid_asset_id" {
		t.Fatalf("numeric assetId = %d %s", response.StatusCode, payload)
	}

	response, payload = e.api(t, http.MethodPut, "/media/api/v1/refs/app/key",
		[]byte(`{"assetId":"`+asset+`","payload":null}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("null payload = %d %s", response.StatusCode, payload)
	}
	stored := decode(t, payload)["ref"].(map[string]any)["payload"].(map[string]any)
	if len(stored) != 0 {
		t.Fatalf("null payload stored as %v, want {}", stored)
	}
}

func TestSettingsPatchValidation(t *testing.T) {
	e := newEnv(t)
	for _, body := range [][]byte{nil, []byte(`[]`), []byte(`null`)} {
		response, payload := e.api(t, http.MethodPatch, "/media/api/v1/settings", body)
		if response.StatusCode != http.StatusBadRequest || decode(t, payload)["error"] != "no_settings_provided" {
			t.Fatalf("settings body %q = %d %s", body, response.StatusCode, payload)
		}
	}

	response, payload := e.api(t, http.MethodPatch, "/media/api/v1/settings", []byte(`{"rate_limit_public":"120"}`))
	if response.StatusCode != http.StatusOK || decode(t, payload)["settings"].(map[string]any)["rate_limit_public"] != float64(120) {
		t.Fatalf("numeric string setting = %d %s", response.StatusCode, payload)
	}

	response, payload = e.api(t, http.MethodPatch, "/media/api/v1/settings", []byte(`{"rate_limit_public":"abc"}`))
	if response.StatusCode != http.StatusBadRequest || decode(t, payload)["error"] != "invalid_setting: rate_limit_public (1-100000)" {
		t.Fatalf("invalid setting = %d %s", response.StatusCode, payload)
	}

	response, payload = e.api(t, http.MethodPatch, "/media/api/v1/settings", []byte(`{"nope":1}`))
	if response.StatusCode != http.StatusBadRequest || decode(t, payload)["error"] != "unknown_setting: nope" {
		t.Fatalf("unknown setting = %d %s", response.StatusCode, payload)
	}
}
