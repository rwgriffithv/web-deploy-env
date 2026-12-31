package httpapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	authkitcontract "github.com/rwgriffithv/web-deploy-env/services/go-authkit/contract"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcontract"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/httpapi"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/profiles"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/store"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/testdb"
)

const (
	testToken    = "test-management-token"
	validProfile = `{"label":"Interrupt","enabled":true,"phrases":["stop","cancel"]}`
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
	return newTestAPIWithContract(t, cfg, synth, verifier, nil, logger)
}

func newTestAPIWithContract(
	t *testing.T,
	cfg config.Config,
	synth httpapi.Synthesizer,
	verifier *authcap.Verifier,
	contract *authkitcontract.Contract,
	logger *slog.Logger,
) *testAPI {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(context.Background(), store.Options{URL: testdb.DSN(t)})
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
	t.Cleanup(policy.Close)
	profileService, err := profiles.New(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := profileService.Load(ctx); err != nil {
		t.Fatal(err)
	}
	exposed := authcontract.ExposedContract(synth != nil)
	if contract != nil {
		exposed = *contract
	}
	server, err := httpapi.New(httpapi.Deps{
		Config:   cfg,
		Store:    db,
		Settings: policy,
		Profiles: profileService,
		Logger:   logger,
		Contract: exposed,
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
	if contract.Version != 1 || contract.Audience != "speech" || len(contract.Purposes) != 3 {
		t.Fatalf("contract = %+v", contract)
	}
	if contract.Purposes[0].Name != "speech_stt" || contract.Purposes[1].Name != "speech_interrupt" ||
		contract.Purposes[2].Name != "speech_phrases" {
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
	if body.Settings["interrupt_confirm_window_ms"] != 800.0 || body.Settings["interrupt_ring_buffer_ms"] != 2000.0 {
		t.Fatalf("settings = %v", body.Settings)
	}
	if len(body.Definitions) == 0 || body.Definitions[0].Key == "" {
		t.Fatalf("definitions = %+v", body.Definitions)
	}
}

// TestSettingsPatchLeavesProfilesAlone pins the ASR-only contract: no settings
// write recompiles, bumps, or otherwise mutates a stored phrase profile.
func TestSettingsPatchLeavesProfilesAlone(t *testing.T) {
	api := newTestAPI(t, testToken)
	recorder := api.do(t, http.MethodPut, "/speech/api/v1/phrase-profiles/interrupt", testToken, validProfile)
	if recorder.Code != http.StatusOK {
		t.Fatalf("put status = %d: %s", recorder.Code, recorder.Body)
	}
	before, _ := api.profiles.Snapshot("interrupt")
	if before == nil {
		t.Fatal("missing snapshot")
	}

	recorder = api.do(t, http.MethodPatch, "/speech/api/v1/settings", testToken, `{"interrupt_confirm_window_ms":1200}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("patch status = %d: %s", recorder.Code, recorder.Body)
	}
	if got := api.settings.Int("interrupt_confirm_window_ms"); got != 1200 {
		t.Fatalf("interrupt_confirm_window_ms = %d", got)
	}
	after, _ := api.profiles.Snapshot("interrupt")
	if after == nil || !slices.Equal(before.Profile.Phrases, after.Profile.Phrases) {
		t.Fatalf("profile changed: before=%+v after=%+v", before, after)
	}

	// A rejected patch changes nothing.
	recorder = api.do(t, http.MethodPatch, "/speech/api/v1/settings", testToken, `{"interrupt_confirm_window_ms":99}`)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("invalid patch status = %d", recorder.Code)
	}
	if got := api.settings.Int("interrupt_confirm_window_ms"); got != 1200 {
		t.Fatalf("interrupt_confirm_window_ms after invalid patch = %d", got)
	}
}

func TestSettingsPatchStrict(t *testing.T) {
	api := newTestAPI(t, testToken)
	for name, body := range map[string]string{
		"unknown key":   `{"nope":1}`,
		"wrong type":    `{"interrupt_confirm_window_ms":"high"}`,
		"trailing data": `{"interrupt_confirm_window_ms":900} {"interrupt_confirm_window_ms":1000}`,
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
	recorder := api.do(t, http.MethodPut, "/speech/api/v1/phrase-profiles/interrupt", testToken, validProfile)
	if recorder.Code != http.StatusOK {
		t.Fatalf("put status = %d: %s", recorder.Code, recorder.Body)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(recorder.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	want := []string{"id", "label", "enabled", "phrases"}
	if len(raw) != len(want) {
		t.Fatalf("profile keys = %v", raw)
	}
	for _, key := range want {
		if _, ok := raw[key]; !ok {
			t.Fatalf("missing %q in %v", key, raw)
		}
	}

	recorder = api.do(t, http.MethodGet, "/speech/api/v1/phrase-profiles", testToken, "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("list status = %d", recorder.Code)
	}
	list := decode[struct {
		Profiles []profiles.Profile `json:"profiles"`
	}](t, recorder)
	if len(list.Profiles) != 1 || list.Profiles[0].ID != "interrupt" {
		t.Fatalf("profiles = %+v", list.Profiles)
	}

	recorder = api.do(t, http.MethodGet, "/speech/api/v1/phrase-profiles/interrupt", testToken, "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("get status = %d", recorder.Code)
	}

	recorder = api.do(t, http.MethodDelete, "/speech/api/v1/phrase-profiles/interrupt", testToken, "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("delete status = %d", recorder.Code)
	}
	if body := decode[map[string]bool](t, recorder); !body["deleted"] {
		t.Fatalf("delete body = %v", body)
	}
	recorder = api.do(t, http.MethodGet, "/speech/api/v1/phrase-profiles/interrupt", testToken, "")
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("get after delete = %d", recorder.Code)
	}
	recorder = api.do(t, http.MethodDelete, "/speech/api/v1/phrase-profiles/interrupt", testToken, "")
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("second delete = %d", recorder.Code)
	}
}

func TestProfilePutStrictAndInvalid(t *testing.T) {
	api := newTestAPI(t, testToken)
	if recorder := api.do(t, http.MethodPut, "/speech/api/v1/phrase-profiles/interrupt", testToken, validProfile); recorder.Code != http.StatusOK {
		t.Fatalf("put status = %d", recorder.Code)
	}

	// Unknown fields are rejected, and the ID is path-only: a body id is an
	// unknown field.
	for name, body := range map[string]string{
		"unknown field": `{"label":"Interrupt","phrases":["stop"],"revision":9}`,
		"body id":       `{"id":"other","label":"Interrupt","phrases":["stop"]}`,
	} {
		recorder := api.do(t, http.MethodPut, "/speech/api/v1/phrase-profiles/interrupt", testToken, body)
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("%s status = %d", name, recorder.Code)
		}
	}

	// An enabled profile with invalid phrase grammar is rejected and leaves the
	// old profile in place.
	recorder := api.do(t, http.MethodPut, "/speech/api/v1/phrase-profiles/interrupt", testToken,
		`{"label":"Broken","phrases":["stop!"]}`)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("invalid phrase status = %d: %s", recorder.Code, recorder.Body)
	}
	if code := decode[map[string]string](t, recorder)["error"]; code != "invalid_phrase_profile" {
		t.Fatalf("error = %q", code)
	}
	recorder = api.do(t, http.MethodGet, "/speech/api/v1/phrase-profiles/interrupt", testToken, "")
	profile := decode[profiles.Profile](t, recorder)
	if profile.Label != "Interrupt" || len(profile.Phrases) != 2 {
		t.Fatalf("profile changed: %+v", profile)
	}

	// The same profile is storable when disabled, so an operator can always
	// turn off a profile that no longer validates.
	recorder = api.do(t, http.MethodPut, "/speech/api/v1/phrase-profiles/interrupt", testToken,
		`{"label":"Broken","enabled":false,"phrases":["stop!"]}`)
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
}

// TestLoadFailsClosedOnInvalidEnabledProfile pins startup behavior: an enabled
// stored profile that no longer validates fails the load with its ID and a
// stable reason, never the phrase text.
func TestLoadFailsClosedOnInvalidEnabledProfile(t *testing.T) {
	api := newTestAPI(t, testToken)
	if err := api.db.UpsertPhraseProfile(context.Background(), store.PhraseProfile{
		ID: "broken", Label: "Broken", Enabled: true, Phrases: []string{"stop!"},
	}); err != nil {
		t.Fatal(err)
	}
	err := api.profiles.Load(context.Background())
	var loadErr *profiles.LoadError
	if !errors.As(err, &loadErr) {
		t.Fatalf("Load() = %v, want *profiles.LoadError", err)
	}
	if loadErr.ID != "broken" || loadErr.Reason != "invalid_phrase_character" {
		t.Fatalf("LoadError = %+v", loadErr)
	}
	if strings.Contains(err.Error(), "stop!") {
		t.Fatalf("error leaked phrase text: %v", err)
	}
	// The failed load left no usable profile behind.
	if api.profiles.HasUsable() {
		t.Fatal("HasUsable() = true after failed load")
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
	// runtime dependencies; unavailable responses carry no retry hint.
	if recorder := api.do(t, http.MethodGet, "/speech/recognition", "", ""); recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("/speech/recognition = %d", recorder.Code)
	} else if got := recorder.Header().Get("Retry-After"); got != "" {
		t.Fatalf("recognition_unavailable Retry-After = %q, want absent", got)
	}
	if recorder := api.do(t, http.MethodGet, "/speech/synthesis", "", ""); recorder.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /speech/synthesis = %d", recorder.Code)
	}
	if recorder := api.do(t, http.MethodPost, "/speech/synthesis", "", `{"text":"hello"}`); recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("POST /speech/synthesis = %d", recorder.Code)
	} else if got := recorder.Header().Get("Retry-After"); got != "" {
		t.Fatalf("synthesis_unavailable Retry-After = %q, want absent", got)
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
	body := `{"label":"Interrupt","phrases":["stop"],"padding":"` +
		strings.Repeat("x", 70<<10) + `"}`
	recorder := api.do(t, http.MethodPut, "/speech/api/v1/phrase-profiles/interrupt", testToken, body)
	if recorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d", recorder.Code)
	}
}
