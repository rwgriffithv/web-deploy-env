package httpapi

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"net/http/httptest"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/maintenance"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/metrics"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
)

func marshalToObject(t testing.TB, payload any) map[string]json.RawMessage {
	t.Helper()
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal %T: %v", payload, err)
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &object); err != nil {
		t.Fatalf("unmarshal %T: %v", payload, err)
	}
	return object
}

func objectKeys(t testing.TB, object map[string]json.RawMessage) []string {
	t.Helper()
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func wantKeys(t testing.TB, label string, object map[string]json.RawMessage, want ...string) {
	t.Helper()
	expected := append([]string(nil), want...)
	sort.Strings(expected)
	if got := objectKeys(t, object); !reflect.DeepEqual(got, expected) {
		t.Fatalf("%s keys = [%s], want [%s]", label, strings.Join(got, " "), strings.Join(expected, " "))
	}
}

func TestMediaScalarResponseStructs(t *testing.T) {
	cases := []struct {
		name    string
		payload any
		keys    []string
	}{
		{"healthResponse", healthResponse{Status: "ok"}, []string{"status"}},
		{"errorResponse", errorResponse{Error: "internal_error"}, []string{"error"}},
		{"successResponse", successResponse{Success: true}, []string{"success"}},
		{"notFoundResponse", notFoundResponse{Message: "Route GET:/x not found", Error: "Not Found", StatusCode: 404},
			[]string{"message", "error", "statusCode"}},
		{"deleteMediaResponse", deleteMediaResponse{Success: true, Purged: true}, []string{"success", "purged"}},
		{"mediaListResponse", mediaListResponse{Items: []store.MediaRow{}, Limit: 50}, []string{"items", "limit", "offset"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			object := marshalToObject(t, tc.payload)
			wantKeys(t, tc.name, object, tc.keys...)
			for key, value := range object {
				switch key {
				case "success", "purged":
					if got := string(value); got != "true" {
						t.Fatalf("%s.%s = %s, want true", tc.name, key, got)
					}
				}
			}
		})
	}

	t.Run("deleteMediaResponse keeps purged false", func(t *testing.T) {
		object := marshalToObject(t, deleteMediaResponse{Success: true})
		wantKeys(t, "deleteMediaResponse", object, "success", "purged")
		if got := string(object["purged"]); got != "false" {
			t.Fatalf("purged = %s, want false", got)
		}
	})

	t.Run("mediaListResponse empty items stays an array", func(t *testing.T) {
		object := marshalToObject(t, mediaListResponse{Items: []store.MediaRow{}})
		if got := string(object["items"]); got != "[]" {
			t.Fatalf("items = %s, want []", got)
		}
	})
}

func TestMediaSettingsResponseStructs(t *testing.T) {
	plain := settings.Definition{Key: "rate_limit_public", Label: "Public", Default: 240, Min: 1, Max: 100000}
	withUnit := settings.Definition{Key: "max_upload_mb", Label: "Upload", Default: 100, Min: 1, Max: 1024, Unit: "MB"}

	t.Run("mediaSettingsResponse", func(t *testing.T) {
		object := marshalToObject(t, mediaSettingsResponse{
			Settings:    map[string]int{"rate_limit_public": 240},
			Definitions: []settings.Definition{plain, withUnit},
			Variants:    []config.VariantConfig{{Name: "thumb", Width: 320}},
		})
		wantKeys(t, "mediaSettingsResponse", object, "settings", "definitions", "variants")

		var definitions []json.RawMessage
		if err := json.Unmarshal(object["definitions"], &definitions); err != nil {
			t.Fatal(err)
		}
		wantKeys(t, "definitions[0]", decodeObjectRaw(t, definitions[0]),
			"key", "label", "default", "min", "max")
		wantKeys(t, "definitions[1]", decodeObjectRaw(t, definitions[1]),
			"key", "label", "default", "min", "max", "unit")

		var variants []json.RawMessage
		if err := json.Unmarshal(object["variants"], &variants); err != nil {
			t.Fatal(err)
		}
		wantKeys(t, "variants[0]", decodeObjectRaw(t, variants[0]), "name", "width")
	})

	t.Run("settingsUpdateResponse", func(t *testing.T) {
		object := marshalToObject(t, settingsUpdateResponse{Settings: map[string]int{"a": 1}})
		wantKeys(t, "settingsUpdateResponse", object, "settings")
	})

	t.Run("settings counts stay numbers", func(t *testing.T) {
		object := marshalToObject(t, settingsUpdateResponse{Settings: map[string]int{"a": 1}})
		var values map[string]json.RawMessage
		if err := json.Unmarshal(object["settings"], &values); err != nil {
			t.Fatal(err)
		}
		for key, value := range values {
			if got := rawKind(value); got != "number" {
				t.Fatalf("settings.%s kind = %s, want number", key, got)
			}
		}
	})
}

func TestMediaStatsResponseStruct(t *testing.T) {
	object := marshalToObject(t, mediaStatsResponse{
		UptimeSeconds: 1,
		Counters: metrics.CounterSnapshot{
			Requests: 1, RateLimited: 2, Overloaded: 3, UploadsCompleted: 4, Transforms: 5,
		},
		Storage: storageStats{
			Bytes: 1, Media: 2, Assets: 3,
			Derivatives: derivativeStorageStats{Pending: 4, Running: 5, Ready: 6, Failed: 7, Bytes: 8},
		},
		Settings:             map[string]int{"a": 1},
		Maintenance:          maintenance.Status{Runs: 1, Failures: 2, MissingFiles: 3},
		PendingFileDeletions: 1,
		References:           2,
		MissingFiles:         3,
	})
	wantKeys(t, "mediaStatsResponse", object,
		"uptimeSeconds", "counters", "storage", "settings", "maintenance",
		"pendingFileDeletions", "references", "missingFiles")
	wantKeys(t, "counters", decodeObjectRaw(t, object["counters"]),
		"requests", "rateLimited", "overloaded", "uploadsCompleted", "transforms")
	storageObject := decodeObjectRaw(t, object["storage"])
	wantKeys(t, "storage", storageObject, "bytes", "media", "assets", "derivatives")
	wantKeys(t, "storage.derivatives", decodeObjectRaw(t, storageObject["derivatives"]),
		"pending", "running", "ready", "failed", "bytes")
	wantKeys(t, "maintenance", decodeObjectRaw(t, object["maintenance"]),
		"lastRunAt", "lastSuccessAt", "runs", "failures", "missingFiles")
}

func TestMediaReferenceAndGCResponseStructs(t *testing.T) {
	t.Run("referenceResponse", func(t *testing.T) {
		object := marshalToObject(t, referenceResponse{
			Ref: &store.Reference{
				Namespace: "n", Key: "k", AssetID: "a",
				Payload: json.RawMessage(`{}`), Tags: []store.ReferenceTag{},
				CreatedAt: "c", UpdatedAt: "u",
			},
			Asset: &store.MediaRow{ID: "a", BlobID: "b", Size: 1, Kind: store.KindImage, Visibility: store.VisibilityPublic},
		})
		wantKeys(t, "referenceResponse", object, "ref", "asset")
		ref := decodeObjectRaw(t, object["ref"])
		wantKeys(t, "ref", ref,
			"namespace", "key", "assetId", "payload", "tags", "createdAt", "updatedAt")
		if got := string(ref["tags"]); got != "[]" {
			t.Fatalf("ref.tags = %s, want []", got)
		}
	})

	t.Run("referenceListResponse", func(t *testing.T) {
		object := marshalToObject(t, referenceListResponse{
			Items: []store.ReferenceAsset{{
				Ref: &store.Reference{
					Namespace: "n", Key: "k", AssetID: "a",
					Payload: json.RawMessage(`{}`), Tags: []store.ReferenceTag{},
				},
				Asset: &store.MediaRow{ID: "a", Kind: store.KindImage, Visibility: store.VisibilityPrivate},
			}},
			Total: 1, Limit: 50, Offset: 0,
		})
		wantKeys(t, "referenceListResponse", object, "items", "total", "limit", "offset")
		item := firstArrayObject(t, "referenceListResponse.items", object["items"])
		wantKeys(t, "referenceListResponse.items[0]", item, "ref", "asset")
	})

	t.Run("tagResponse", func(t *testing.T) {
		object := marshalToObject(t, store.Tag{
			ID: "id", Namespace: "n", Name: "Name",
			ReferenceCount: 2, CreatedAt: "c", UpdatedAt: "u",
		})
		wantKeys(t, "tag", object,
			"id", "namespace", "name", "referenceCount", "createdAt", "updatedAt")
	})

	t.Run("tagListResponse", func(t *testing.T) {
		object := marshalToObject(t, tagListResponse{
			Items: []store.Tag{}, Total: 0, Limit: 50, Offset: 0,
		})
		wantKeys(t, "tagListResponse", object, "items", "total", "limit", "offset")
		if got := string(object["items"]); got != "[]" {
			t.Fatalf("tagListResponse.items = %s, want []", got)
		}
	})

	t.Run("gcPartialResponse", func(t *testing.T) {
		object := marshalToObject(t, gcPartialResponse{
			Result: maintenance.GcResult{PurgedAssets: 1, RemovedSessions: 2},
			Errors: []string{"boom"},
		})
		wantKeys(t, "gcPartialResponse", object, "result", "errors")
		wantKeys(t, "result", decodeObjectRaw(t, object["result"]),
			"purgedAssets", "purgedBlobs", "removedFiles", "failedFiles",
			"removedOrphanFiles", "removedSessions", "removedUploads", "removedTmp",
			"missingFiles")
		if got := rawKind(object["errors"]); got != "array" {
			t.Fatalf("errors kind = %s, want array", got)
		}
	})

	t.Run("bare GcResult", func(t *testing.T) {
		object := marshalToObject(t, maintenance.GcResult{})
		wantKeys(t, "GcResult", object,
			"purgedAssets", "purgedBlobs", "removedFiles", "failedFiles",
			"removedOrphanFiles", "removedSessions", "removedUploads", "removedTmp",
			"missingFiles")
	})
}

func decodeObjectRaw(t testing.TB, raw json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatalf("decode object: %v (%s)", err, raw)
	}
	return object
}

func TestWriteJSONEncodesBeforeWritingStatus(t *testing.T) {
	var logs strings.Builder
	server := &Server{logger: slog.New(slog.NewTextHandler(&logs, nil))}
	t.Run("marshal failure becomes a 500 error body", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		server.writeJSON(recorder, 200, map[string]any{"bad": make(chan int)})
		if recorder.Code != 500 {
			t.Fatalf("status = %d, want 500", recorder.Code)
		}
		if body := recorder.Body.String(); body != `{"error":"internal_error"}` {
			t.Fatalf("body = %q", body)
		}
		if !strings.Contains(logs.String(), "encode response failed") {
			t.Fatalf("marshal failure was not logged: %q", logs.String())
		}
	})

	t.Run("successful payload keeps the requested status", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		server.writeJSON(recorder, 201, successResponse{Success: true})
		if recorder.Code != 201 {
			t.Fatalf("status = %d, want 201", recorder.Code)
		}
		if body := recorder.Body.String(); body != `{"success":true}` {
			t.Fatalf("body = %q", body)
		}
	})

	t.Run("nil payload writes the status with no body", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		server.writeJSON(recorder, 204, nil)
		if recorder.Code != 204 {
			t.Fatalf("status = %d, want 204", recorder.Code)
		}
		if recorder.Body.Len() != 0 {
			t.Fatalf("body = %q, want empty", recorder.Body.String())
		}
	})
}

// TestWriteJSONRejectsMapLiterals rejects new response map literals at the
// call site. Indirect maps (assigned to a local first) are covered by the
// contract tests and review; see docs/api-response-contracts.md.
func TestWriteJSONRejectsMapLiterals(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") ||
			strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, pos := range mapWriteJSONCalls(file) {
			t.Errorf("%s: writeJSON payload is a map literal; use a named response struct",
				fset.Position(pos))
		}
	}
}

// mapWriteJSONCalls returns the positions of writeJSON and s.writeJSON calls
// whose payload is a map composite literal. Both the free-function and method
// forms are matched so the guard survives transport refactors.
func mapWriteJSONCalls(file *ast.File) []token.Pos {
	var found []token.Pos
	ast.Inspect(file, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok || len(call.Args) != 3 {
			return true
		}
		switch fn := call.Fun.(type) {
		case *ast.Ident:
			if fn.Name != "writeJSON" {
				return true
			}
		case *ast.SelectorExpr:
			if fn.Sel.Name != "writeJSON" {
				return true
			}
		default:
			return true
		}
		lit, ok := call.Args[2].(*ast.CompositeLit)
		if !ok {
			return true
		}
		if _, isMap := lit.Type.(*ast.MapType); isMap {
			found = append(found, call.Pos())
		}
		return true
	})
	return found
}

func TestMapWriteJSONScanner(t *testing.T) {
	const src = `package p
func f() {
	s.writeJSON(w, 200, map[string]any{"ok": true})
	writeJSON(w, 201, successResponse{Success: true})
}`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(mapWriteJSONCalls(file)); got != 1 {
		t.Fatalf("map literal findings = %d, want 1", got)
	}
}
