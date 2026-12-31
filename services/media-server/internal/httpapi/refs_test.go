package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func uploadAsset(t *testing.T, e *env, filename string) string {
	t.Helper()
	response, payload := e.upload(t, samplePDF, "application/pdf", filename, "public", "")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("upload = %d %s", response.StatusCode, payload)
	}
	return decode(t, payload)["id"].(string)
}

func TestReferenceAPIStoresGenericPayload(t *testing.T) {
	e := newEnv(t)
	first := uploadAsset(t, e, "first.pdf")
	second := uploadAsset(t, e, "second.pdf")

	payload := map[string]any{"file": "lg.webp", "kind": "image", "mime": "image/png", "custom": []any{"a", 1}}
	response, body := e.putReference(t, "web-starter-app", "home_background", first, payload)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("put = %d %s", response.StatusCode, body)
	}
	created := decode(t, body)
	ref := created["ref"].(map[string]any)
	if ref["namespace"] != "web-starter-app" || ref["key"] != "home_background" || ref["assetId"] != first {
		t.Fatalf("ref = %v", ref)
	}
	storedPayload, ok := ref["payload"].(map[string]any)
	if !ok || storedPayload["file"] != "lg.webp" || storedPayload["custom"].([]any)[1] != float64(1) {
		t.Fatalf("payload was not preserved opaquely: %v", ref["payload"])
	}
	if created["asset"].(map[string]any)["referenced"] != true {
		t.Fatalf("asset = %v", created["asset"])
	}

	response, body = e.api(t, http.MethodGet, "/media/api/v1/refs/web-starter-app/home_background", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("get = %d %s", response.StatusCode, body)
	}
	if got := decode(t, body)["ref"].(map[string]any)["assetId"]; got != first {
		t.Fatalf("get asset = %v", got)
	}

	// Moving the reference unreferences the previous asset.
	response, body = e.putReference(t, "web-starter-app", "home_background", second, map[string]any{"file": "x.webp"})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("replace = %d %s", response.StatusCode, body)
	}
	firstAsset := decode(t, mustGetMedia(t, e, first))
	if firstAsset["referenced"] != false || firstAsset["unreferencedAt"] == nil {
		t.Fatalf("old asset should be unreferenced: %v", firstAsset)
	}
	secondAsset := decode(t, mustGetMedia(t, e, second))
	if secondAsset["referenced"] != true {
		t.Fatalf("new asset should be referenced: %v", secondAsset)
	}
}

func mustGetMedia(t *testing.T, e *env, id string) []byte {
	t.Helper()
	response, body := e.api(t, http.MethodGet, "/media/api/v1/media/"+id, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("get media = %d %s", response.StatusCode, body)
	}
	return body
}

func TestReferenceReplacementKeepsSharedAssetLive(t *testing.T) {
	e := newEnv(t)
	first := uploadAsset(t, e, "first.pdf")
	second := uploadAsset(t, e, "second.pdf")
	e.referenceAs(t, "header", first)
	e.referenceAs(t, "footer", first)

	// Move header away; footer still references the first asset.
	response, body := e.putReference(t, "test", "header", second, map[string]any{"file": "original.pdf"})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("replace = %d %s", response.StatusCode, body)
	}
	asset := decode(t, mustGetMedia(t, e, first))
	if asset["referenced"] != true {
		t.Fatalf("shared asset must stay referenced: %v", asset)
	}

	response, body = e.api(t, http.MethodDelete, "/media/api/v1/refs/test/footer", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("delete = %d %s", response.StatusCode, body)
	}
	asset = decode(t, mustGetMedia(t, e, first))
	if asset["referenced"] != false {
		t.Fatalf("asset should be unreferenced after the last delete: %v", asset)
	}
}

func TestReferenceDeleteIsIdempotent(t *testing.T) {
	e := newEnv(t)
	asset := uploadAsset(t, e, "doc.pdf")
	e.referenceAsset(t, asset)
	e.deleteReference(t, "test", "background")
	// A missing reference is still success.
	e.deleteReference(t, "test", "background")
	response, body := e.api(t, http.MethodGet, "/media/api/v1/refs/test/background", nil)
	if response.StatusCode != http.StatusNotFound || decode(t, body)["error"] != "reference_not_found" {
		t.Fatalf("missing ref = %d %s", response.StatusCode, body)
	}
}

func TestReferenceValidation(t *testing.T) {
	e := newEnv(t)
	asset := uploadAsset(t, e, "doc.pdf")

	cases := []struct {
		name   string
		method string
		path   string
		body   []byte
		status int
		error  string
	}{
		{
			name: "invalid namespace", method: http.MethodPut,
			path: "/media/api/v1/refs/Bad%20Namespace/key", body: []byte(`{"assetId":"` + asset + `"}`),
			status: http.StatusBadRequest, error: "invalid_namespace",
		},
		{
			name: "invalid key", method: http.MethodPut,
			path: "/media/api/v1/refs/app/bad%20key", body: []byte(`{"assetId":"` + asset + `"}`),
			status: http.StatusBadRequest, error: "invalid_ref_key",
		},
		{
			name: "invalid asset", method: http.MethodPut,
			path: "/media/api/v1/refs/app/key", body: []byte(`{"assetId":"nope"}`),
			status: http.StatusBadRequest, error: "invalid_asset_id",
		},
		{
			name: "missing asset", method: http.MethodPut,
			path: "/media/api/v1/refs/app/key", body: []byte(`{"assetId":"` + strings.Repeat("d", 64) + `"}`),
			status: http.StatusNotFound, error: "asset_not_found",
		},
		{
			name: "invalid body", method: http.MethodPut,
			path: "/media/api/v1/refs/app/key", body: []byte(`[]`),
			status: http.StatusBadRequest, error: "invalid_reference_body",
		},
		{
			name: "oversized payload", method: http.MethodPut,
			path: "/media/api/v1/refs/app/key",
			body: func() []byte {
				encoded, _ := json.Marshal(map[string]any{
					"assetId": asset,
					"payload": strings.Repeat("x", 5000),
				})
				return encoded
			}(),
			status: http.StatusRequestEntityTooLarge, error: "payload_too_large",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response, body := e.api(t, tc.method, tc.path, tc.body)
			if response.StatusCode != tc.status {
				t.Fatalf("status = %d %s", response.StatusCode, body)
			}
			if got := decode(t, body)["error"]; got != tc.error {
				t.Fatalf("error = %v, want %s", got, tc.error)
			}
		})
	}
}

func TestReferenceDefaultsToEmptyPayload(t *testing.T) {
	e := newEnv(t)
	asset := uploadAsset(t, e, "doc.pdf")
	response, body := e.api(t, http.MethodPut, "/media/api/v1/refs/app/key", []byte(`{"assetId":"`+asset+`"}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("put = %d %s", response.StatusCode, body)
	}
	payload := decode(t, body)["ref"].(map[string]any)["payload"].(map[string]any)
	if len(payload) != 0 {
		t.Fatalf("default payload = %v", payload)
	}
}

func TestReferenceListingUsesExactPrefix(t *testing.T) {
	e := newEnv(t)
	first := uploadAsset(t, e, "first.pdf")
	second := uploadAsset(t, e, "second.pdf")
	e.referenceAs(t, "library:first", first)
	e.referenceAs(t, "library:second", second)
	e.referenceAs(t, "background", first)
	e.referenceAs(t, "library_other", second)

	response, payload := e.api(t, http.MethodGet, "/media/api/v1/refs?namespace=test&prefix=library:", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("list = %d %s", response.StatusCode, payload)
	}
	body := decode(t, payload)
	items := body["items"].([]any)
	if body["total"] != float64(2) || len(items) != 2 {
		t.Fatalf("items = %v total = %v", items, body["total"])
	}
	if items[0].(map[string]any)["ref"].(map[string]any)["key"] != "library:first" ||
		items[1].(map[string]any)["ref"].(map[string]any)["key"] != "library:second" {
		t.Fatalf("items not ordered by key: %v", items)
	}
	if items[0].(map[string]any)["asset"].(map[string]any)["id"] != first {
		t.Fatalf("asset shape = %v", items[0])
	}

	response, payload = e.api(t, http.MethodGet, "/media/api/v1/refs?namespace=test&prefix=library:&limit=1&offset=1", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("paged list = %d %s", response.StatusCode, payload)
	}
	paged := decode(t, payload)
	if paged["total"] != float64(2) || paged["limit"] != float64(1) ||
		paged["offset"] != float64(1) || len(paged["items"].([]any)) != 1 {
		t.Fatalf("paged = %v", paged)
	}

	// An absent prefix lists the whole namespace. Prefix matching is exact:
	// the underscore in library_other is not a LIKE wildcard.
	response, payload = e.api(t, http.MethodGet, "/media/api/v1/refs?namespace=test&prefix=library_", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("underscore prefix = %d %s", response.StatusCode, payload)
	}
	if got := len(decode(t, payload)["items"].([]any)); got != 1 {
		t.Fatalf("underscore prefix items = %d, want 1", got)
	}

	for _, path := range []string{
		"/media/api/v1/refs",
		"/media/api/v1/refs?namespace=Bad",
		"/media/api/v1/refs?namespace=test&prefix=bad%20prefix",
	} {
		response, payload = e.api(t, http.MethodGet, path, nil)
		if response.StatusCode != http.StatusBadRequest {
			t.Fatalf("invalid list %q = %d %s", path, response.StatusCode, payload)
		}
	}
}
