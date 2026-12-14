package httpapi_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/httpapi"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/keywords"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/profiles"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/store"
)

const (
	testToken    = "test-management-token"
	fixtureDir   = "../../testdata/kws"
	validProfile = `{"label":"Interrupt","purpose":"interrupt","match":"standalone","confirm":"asr","enabled":true,"keywords":["stop","cancel"]}`
)

type contractWire struct {
	Version  int    `json:"version"`
	Audience string `json:"audience"`
	Purposes []struct {
		Name string `json:"name"`
	} `json:"purposes"`
}

type testAPI struct {
	server   *httpapi.Server
	db       *store.Store
	settings *settings.Store
	profiles *profiles.Service
}

func newTestAPI(t *testing.T, apiToken string) *testAPI {
	t.Helper()
	return newTestAPIWith(t, config.Config{
		APIToken:      apiToken,
		SettingsSeeds: map[string]string{},
	}, nil, nil)
}

// newTestAPIWith builds a management-only or synthesis-enabled server. The
// synthesizer and verifier are optional so most tests stay engine-free.
func newTestAPIWith(t *testing.T, cfg config.Config, synth httpapi.Synthesizer, verifier *authcap.Verifier) *testAPI {
	t.Helper()
	return newTestAPIWithLogger(t, cfg, synth, verifier, nil)
}

func newTestAPIWithLogger(
	t *testing.T,
	cfg config.Config,
	synth httpapi.Synthesizer,
	verifier *authcap.Verifier,
	logger *slog.Logger,
) *testAPI {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "db", "speech.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if cfg.SettingsSeeds == nil {
		cfg.SettingsSeeds = map[string]string{}
	}
	policy, err := settings.New(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	compiler, err := keywords.NewCompiler(
		filepath.Join(fixtureDir, "bpe.model"),
		filepath.Join(fixtureDir, "tokens.txt"),
	)
	if err != nil {
		t.Fatal(err)
	}
	profileService, err := profiles.New(db, compiler)
	if err != nil {
		t.Fatal(err)
	}
	if err := profileService.Load(ctx, policy.Float("kws_score"), policy.Float("kws_threshold")); err != nil {
		t.Fatal(err)
	}
	server, err := httpapi.New(httpapi.Deps{
		Config:   cfg,
		Store:    db,
		Settings: policy,
		Profiles: profileService,
		Logger:   logger,
		Verifier: verifier,
		TTS:      synth,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &testAPI{server: server, db: db, settings: policy, profiles: profileService}
}

func (a *testAPI) do(t *testing.T, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	recorder := httptest.NewRecorder()
	a.server.Handler().ServeHTTP(recorder, request)
	return recorder
}

func decode[T any](t *testing.T, recorder *httptest.ResponseRecorder) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(recorder.Body.Bytes(), &value); err != nil {
		t.Fatalf("decode %q: %v", recorder.Body.String(), err)
	}
	return value
}

func TestManagementAuth(t *testing.T) {
	t.Run("token unset", func(t *testing.T) {
		api := newTestAPI(t, "")
		recorder := api.do(t, http.MethodGet, "/speech/api/v1/capability-contract", "", "")
		if recorder.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d", recorder.Code)
		}
		if body := decode[map[string]string](t, recorder); body["error"] != "api_token_not_configured" {
			t.Fatalf("body = %v", body)
		}
	})
	t.Run("missing and wrong", func(t *testing.T) {
		api := newTestAPI(t, testToken)
		for name, token := range map[string]string{"missing": "", "wrong": "nope"} {
			recorder := api.do(t, http.MethodGet, "/speech/api/v1/settings", token, "")
			if recorder.Code != http.StatusUnauthorized {
				t.Fatalf("%s status = %d", name, recorder.Code)
			}
		}
	})
	t.Run("ok", func(t *testing.T) {
		api := newTestAPI(t, testToken)
		recorder := api.do(t, http.MethodGet, "/speech/api/v1/settings", testToken, "")
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", recorder.Code, recorder.Body)
		}
	})
}

func TestCapabilityContract(t *testing.T) {
	api := newTestAPI(t, testToken)
	recorder := api.do(t, http.MethodGet, "/speech/api/v1/capability-contract", testToken, "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	contract := decode[contractWire](t, recorder)
	if contract.Version != 1 || contract.Audience != "speech" || len(contract.Purposes) != 2 {
		t.Fatalf("contract = %+v", contract)
	}
	if contract.Purposes[0].Name != "speech_stt" || contract.Purposes[1].Name != "speech_kws" {
		t.Fatalf("purposes = %+v", contract.Purposes)
	}
}

func TestSettingsGet(t *testing.T) {
	api := newTestAPI(t, testToken)
	recorder := api.do(t, http.MethodGet, "/speech/api/v1/settings", testToken, "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	body := decode[struct {
		Settings    map[string]any `json:"settings"`
		Definitions []struct {
			Key string `json:"key"`
		} `json:"definitions"`
	}](t, recorder)
	if body.Settings["kws_score"] != 3.0 || body.Settings["kws_threshold"] != 0.1 {
		t.Fatalf("settings = %v", body.Settings)
	}
	if len(body.Definitions) == 0 || body.Definitions[0].Key == "" {
		t.Fatalf("definitions = %+v", body.Definitions)
	}
}

func TestSettingsPatchRecompilesProfiles(t *testing.T) {
	api := newTestAPI(t, testToken)
	recorder := api.do(t, http.MethodPut, "/speech/api/v1/keyword-profiles/interrupt", testToken, validProfile)
	if recorder.Code != http.StatusOK {
		t.Fatalf("put status = %d: %s", recorder.Code, recorder.Body)
	}
	snapshot, _ := api.profiles.Snapshot("interrupt")
	before := snapshot.Buffer.Revision()

	recorder = api.do(t, http.MethodPatch, "/speech/api/v1/settings", testToken, `{"kws_score":4.5}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("patch status = %d: %s", recorder.Code, recorder.Body)
	}
	if got := api.settings.Float("kws_score"); got != 4.5 {
		t.Fatalf("kws_score = %v", got)
	}
	after, _ := api.profiles.Snapshot("interrupt")
	if after.Buffer.Revision() != before+1 {
		t.Fatalf("buffer revision = %d, want %d", after.Buffer.Revision(), before+1)
	}
	stored, err := api.db.KeywordProfile(context.Background(), "interrupt")
	if err != nil || stored == nil {
		t.Fatal(err)
	}
	if stored.Revision != 2 {
		t.Fatalf("stored revision = %d", stored.Revision)
	}
	afterRevision := after.Buffer.Revision()

	// A setting that does not change the compiled keyword lines leaves the
	// compile buffers and their revisions alone.
	recorder = api.do(t, http.MethodPatch, "/speech/api/v1/settings", testToken, `{"max_sessions":8}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("unrelated patch status = %d: %s", recorder.Code, recorder.Body)
	}
	if got := api.settings.Int("max_sessions"); got != 8 {
		t.Fatalf("max_sessions = %d", got)
	}
	unchanged, _ := api.profiles.Snapshot("interrupt")
	if unchanged.Buffer.Revision() != afterRevision {
		t.Fatalf("unrelated patch bumped buffer revision to %d", unchanged.Buffer.Revision())
	}

	// A threshold change recompiles and bumps both counters.
	recorder = api.do(t, http.MethodPatch, "/speech/api/v1/settings", testToken, `{"kws_threshold":0.2}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("threshold patch status = %d: %s", recorder.Code, recorder.Body)
	}
	thresholded, _ := api.profiles.Snapshot("interrupt")
	if thresholded.Buffer.Revision() != afterRevision+1 {
		t.Fatalf("threshold buffer revision = %d, want %d", thresholded.Buffer.Revision(), afterRevision+1)
	}
	stored, err = api.db.KeywordProfile(context.Background(), "interrupt")
	if err != nil || stored == nil {
		t.Fatal(err)
	}
	if stored.Revision != 3 {
		t.Fatalf("stored revision after threshold = %d", stored.Revision)
	}

	// A rejected patch changes nothing.
	recorder = api.do(t, http.MethodPatch, "/speech/api/v1/settings", testToken, `{"kws_score":99}`)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("invalid patch status = %d", recorder.Code)
	}
	if got := api.settings.Float("kws_score"); got != 4.5 {
		t.Fatalf("kws_score after invalid patch = %v", got)
	}
}

func TestSettingsPatchStrict(t *testing.T) {
	api := newTestAPI(t, testToken)
	for name, body := range map[string]string{
		"unknown key":   `{"nope":1}`,
		"wrong type":    `{"kws_score":"high"}`,
		"trailing data": `{"kws_score":4} {"kws_score":5}`,
		"not an object": `[]`,
		"empty":         ``,
		"cross field":   `{"max_sessions":1,"max_sessions_per_subject":4}`,
	} {
		t.Run(name, func(t *testing.T) {
			recorder := api.do(t, http.MethodPatch, "/speech/api/v1/settings", testToken, body)
			if recorder.Code != http.StatusBadRequest {
				t.Fatalf("status = %d: %s", recorder.Code, recorder.Body)
			}
		})
	}
}

func TestProfileCRUDWireShape(t *testing.T) {
	api := newTestAPI(t, testToken)
	recorder := api.do(t, http.MethodPut, "/speech/api/v1/keyword-profiles/interrupt", testToken, validProfile)
	if recorder.Code != http.StatusOK {
		t.Fatalf("put status = %d: %s", recorder.Code, recorder.Body)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(recorder.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	want := []string{"id", "label", "purpose", "match", "confirm", "enabled", "keywords"}
	if len(raw) != len(want) {
		t.Fatalf("profile keys = %v", raw)
	}
	for _, key := range want {
		if _, ok := raw[key]; !ok {
			t.Fatalf("missing %q in %v", key, raw)
		}
	}
	for _, forbidden := range []string{"revision", "updated_at", "compiled", "tokens"} {
		if _, ok := raw[forbidden]; ok {
			t.Fatalf("leaked %q", forbidden)
		}
	}

	recorder = api.do(t, http.MethodGet, "/speech/api/v1/keyword-profiles", testToken, "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("list status = %d", recorder.Code)
	}
	list := decode[struct {
		Profiles []profiles.Profile `json:"profiles"`
	}](t, recorder)
	if len(list.Profiles) != 1 || list.Profiles[0].ID != "interrupt" {
		t.Fatalf("profiles = %+v", list.Profiles)
	}

	recorder = api.do(t, http.MethodGet, "/speech/api/v1/keyword-profiles/interrupt", testToken, "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("get status = %d", recorder.Code)
	}

	recorder = api.do(t, http.MethodDelete, "/speech/api/v1/keyword-profiles/interrupt", testToken, "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("delete status = %d", recorder.Code)
	}
	if body := decode[map[string]bool](t, recorder); !body["deleted"] {
		t.Fatalf("delete body = %v", body)
	}
	recorder = api.do(t, http.MethodGet, "/speech/api/v1/keyword-profiles/interrupt", testToken, "")
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("get after delete = %d", recorder.Code)
	}
	recorder = api.do(t, http.MethodDelete, "/speech/api/v1/keyword-profiles/interrupt", testToken, "")
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("second delete = %d", recorder.Code)
	}
}

func TestProfilePutStrictAndInvalid(t *testing.T) {
	api := newTestAPI(t, testToken)
	if recorder := api.do(t, http.MethodPut, "/speech/api/v1/keyword-profiles/interrupt", testToken, validProfile); recorder.Code != http.StatusOK {
		t.Fatalf("put status = %d", recorder.Code)
	}

	// Unknown fields are rejected.
	recorder := api.do(t, http.MethodPut, "/speech/api/v1/keyword-profiles/interrupt", testToken,
		`{"label":"Interrupt","purpose":"interrupt","keywords":["stop"],"revision":9}`)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("unknown field status = %d", recorder.Code)
	}

	// An enabled profile that does not tokenize is rejected and leaves the old
	// profile in place.
	recorder = api.do(t, http.MethodPut, "/speech/api/v1/keyword-profiles/interrupt", testToken,
		`{"label":"Broken","purpose":"interrupt","keywords":["stop 1"]}`)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("invalid token status = %d: %s", recorder.Code, recorder.Body)
	}
	recorder = api.do(t, http.MethodGet, "/speech/api/v1/keyword-profiles/interrupt", testToken, "")
	profile := decode[profiles.Profile](t, recorder)
	if profile.Label != "Interrupt" || len(profile.Keywords) != 2 {
		t.Fatalf("profile changed: %+v", profile)
	}

	// The same profile is storable when disabled, so an operator can always
	// turn off a profile that no longer compiles.
	recorder = api.do(t, http.MethodPut, "/speech/api/v1/keyword-profiles/interrupt", testToken,
		`{"label":"Broken","purpose":"interrupt","enabled":false,"keywords":["stop 1"]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("disabled put status = %d: %s", recorder.Code, recorder.Body)
	}
	profile = decode[profiles.Profile](t, recorder)
	if profile.Enabled {
		t.Fatalf("profile = %+v", profile)
	}
}

func TestHealth(t *testing.T) {
	api := newTestAPI(t, testToken)
	recorder := api.do(t, http.MethodGet, "/speech/healthz", "", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	if body := decode[map[string]string](t, recorder); body["status"] != "ok" {
		t.Fatalf("body = %v", body)
	}

	// A stored profile that no longer compiles degrades readiness.
	if _, err := api.db.UpsertKeywordProfile(context.Background(), store.KeywordProfile{
		ID: "broken", Label: "Broken", Purpose: "command",
		Match: "standalone", Confirm: "none", Enabled: true,
		Keywords: []string{"stop 1"}, Revision: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := api.profiles.Load(context.Background(), api.settings.Float("kws_score"), api.settings.Float("kws_threshold")); err != nil {
		t.Fatal(err)
	}
	recorder = api.do(t, http.MethodGet, "/speech/healthz", "", "")
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("degraded status = %d", recorder.Code)
	}
	body := decode[struct {
		Status  string `json:"status"`
		Reason  string `json:"reason"`
		Profile string `json:"profile"`
	}](t, recorder)
	if body.Status != "degraded" || body.Reason != "kws_profile_invalid" || body.Profile != "broken" {
		t.Fatalf("body = %+v", body)
	}
}

func TestNotFoundAndMethodNotAllowed(t *testing.T) {
	api := newTestAPI(t, testToken)
	recorder := api.do(t, http.MethodGet, "/speech/api/v1/nope", testToken, "")
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("unknown path = %d", recorder.Code)
	}
	if body := decode[map[string]string](t, recorder); body["error"] != "not_found" {
		t.Fatalf("body = %v", body)
	}

	recorder = api.do(t, http.MethodPost, "/speech/api/v1/settings", testToken, `{}`)
	if recorder.Code != http.StatusMethodNotAllowed {
		t.Fatalf("wrong method = %d", recorder.Code)
	}
	if body := decode[map[string]string](t, recorder); body["error"] != "method_not_allowed" {
		t.Fatalf("body = %v", body)
	}
	if allow := recorder.Header().Get("Allow"); allow == "" {
		t.Fatal("missing Allow header")
	}

	// Recognition and synthesis are wired but unavailable without their
	// runtime dependencies.
	if recorder := api.do(t, http.MethodGet, "/speech/recognition", "", ""); recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("/speech/recognition = %d", recorder.Code)
	}
	if recorder := api.do(t, http.MethodGet, "/speech/synthesis", "", ""); recorder.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /speech/synthesis = %d", recorder.Code)
	}
	if recorder := api.do(t, http.MethodPost, "/speech/synthesis", "", `{"text":"hello"}`); recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("POST /speech/synthesis = %d", recorder.Code)
	}
}

func TestNoStoreAndNoCORS(t *testing.T) {
	api := newTestAPI(t, testToken)
	for _, path := range []string{"/speech/healthz", "/speech/api/v1/settings"} {
		token := ""
		if strings.HasPrefix(path, "/speech/api/") {
			token = testToken
		}
		recorder := api.do(t, http.MethodGet, path, token, "")
		if got := recorder.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("%s Cache-Control = %q", path, got)
		}
		if got := recorder.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("%s CORS header = %q", path, got)
		}
	}
}

func TestPayloadTooLarge(t *testing.T) {
	api := newTestAPI(t, testToken)
	body := `{"label":"Interrupt","purpose":"interrupt","keywords":["stop"],"padding":"` +
		strings.Repeat("x", 70<<10) + `"}`
	recorder := api.do(t, http.MethodPut, "/speech/api/v1/keyword-profiles/interrupt", testToken, body)
	if recorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d", recorder.Code)
	}
}
