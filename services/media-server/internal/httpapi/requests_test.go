package httpapi

import (
	"net/http"
	"testing"
)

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

func TestDecodeObjectRejectsTrailingValues(t *testing.T) {
	e := newEnv(t)
	response, payload := e.api(t, http.MethodPatch, "/media/api/v1/settings",
		[]byte(`{"rate_limit_public":120}{"rate_limit_public":1}`))
	if response.StatusCode != http.StatusBadRequest || decode(t, payload)["error"] != "invalid_json_body" {
		t.Fatalf("trailing JSON = %d %s", response.StatusCode, payload)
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
