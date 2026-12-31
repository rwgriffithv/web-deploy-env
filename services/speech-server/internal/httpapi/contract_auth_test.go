package httpapi_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	authkitcontract "github.com/rwgriffithv/web-deploy-env/services/go-authkit/contract"
	authkitjwt "github.com/rwgriffithv/web-deploy-env/services/go-authkit/jwt"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcaptest"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcontract"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/config"
)

func newContractVerifier(
	t *testing.T,
	harness *authcaptest.Harness,
	contract authkitcontract.Contract,
	audience string,
) *authcap.Verifier {
	t.Helper()
	verifier, err := authcap.New(authcap.Options{
		Contract:       contract,
		AuthServiceURL: harness.Server.URL,
		JWKSURL:        harness.Server.URL + "/auth/api/v1/jwks.json",
		Audience:       audience,
		ClockSkew:      60 * time.Second,
		HTTPClient:     harness.Server.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return verifier
}

func synthesisConfig() config.Config {
	return config.Config{
		APIToken:            testToken,
		SettingsSeeds:       map[string]string{},
		TTSMaxBodyBytes:     32768,
		TTSRequestTimeout:   5 * time.Second,
		TTSWriteIdleTimeout: time.Second,
	}
}

func assertContractPurposes(t *testing.T, api *testAPI, want ...string) {
	t.Helper()
	recorder := api.do(t, http.MethodGet, "/speech/api/v1/capability-contract", testToken, "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("contract status = %d: %s", recorder.Code, recorder.Body)
	}
	contract := decode[contractWire](t, recorder)
	if contract.Version != authcontract.Version || contract.Audience != authcontract.Audience {
		t.Fatalf("contract = %+v", contract)
	}
	if len(contract.Purposes) != len(want) {
		t.Fatalf("purposes = %+v, want %v", contract.Purposes, want)
	}
	for i, name := range want {
		if contract.Purposes[i].Name != name {
			t.Fatalf("purpose %d = %q, want %q", i, contract.Purposes[i].Name, name)
		}
	}
}

func TestContractEndpointMatchesVerifierMode(t *testing.T) {
	recognition := authcontract.RecognitionContract()
	release := authcontract.ReleaseContract()
	recognitionPurposes := []string{
		authcontract.PurposeSTT,
		authcontract.PurposeInterrupt,
		authcontract.PurposePhrases,
	}
	releasePurposes := append(append([]string(nil), recognitionPurposes...), authcontract.PurposeTTS)

	t.Run("recognition contract with engine present", func(t *testing.T) {
		harness := authcaptest.New(t)
		verifier := newContractVerifier(t, harness, recognition, authcontract.Audience)
		synth := &fakeSynthesizer{audioFrames: 1}
		api := newTestAPIWithContract(t, synthesisConfig(), synth, verifier, &recognition, nil)
		assertContractPurposes(t, api, recognitionPurposes...)

		tts := ttsToken(harness, 100, 1)
		recorder := doSynthesis(t, api, tts, "", `{"text":"hello"}`)
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("synthesis status = %d: %s", recorder.Code, recorder.Body)
		}
		if body := decode[map[string]string](t, recorder); body["error"] != "unauthorized" {
			t.Fatalf("body = %v", body)
		}
		if calls, _, _ := synth.snapshot(); calls != 0 {
			t.Fatalf("synthesizer called %d times", calls)
		}
		if _, err := verifier.VerifySynthesis(context.Background(), tts); err != authcap.ErrInvalid {
			t.Fatalf("recognition verifier VerifySynthesis = %v, want invalid", err)
		}
		stt := harness.Sign(authcontract.PurposeSTT, map[string]any{"max_session_seconds": float64(600)}, nil)
		if _, err := verifier.VerifyStream(context.Background(), stt); err != nil {
			t.Fatalf("recognition verifier rejected stream capability: %v", err)
		}
	})

	t.Run("recognition contract without engine", func(t *testing.T) {
		harness := authcaptest.New(t)
		verifier := newContractVerifier(t, harness, recognition, authcontract.Audience)
		api := newTestAPIWithContract(t, synthesisConfig(), nil, verifier, &recognition, nil)
		assertContractPurposes(t, api, recognitionPurposes...)

		recorder := doSynthesis(t, api, ttsToken(harness, 100, 1), "", `{"text":"hello"}`)
		if recorder.Code != http.StatusServiceUnavailable {
			t.Fatalf("synthesis status = %d: %s", recorder.Code, recorder.Body)
		}
		if body := decode[map[string]string](t, recorder); body["error"] != "synthesis_unavailable" {
			t.Fatalf("body = %v", body)
		}
	})

	t.Run("release contract without engine", func(t *testing.T) {
		harness := authcaptest.New(t)
		api := newTestAPIWithContract(t, synthesisConfig(), nil, harness.Verifier, &release, nil)
		assertContractPurposes(t, api, releasePurposes...)

		recorder := doSynthesis(t, api, ttsToken(harness, 100, 1), "", `{"text":"hello"}`)
		if recorder.Code != http.StatusServiceUnavailable {
			t.Fatalf("synthesis status = %d: %s", recorder.Code, recorder.Body)
		}
		if body := decode[map[string]string](t, recorder); body["error"] != "synthesis_unavailable" {
			t.Fatalf("body = %v", body)
		}
		tts := ttsToken(harness, 100, 1)
		if _, err := harness.Verifier.VerifySynthesis(context.Background(), tts); err != nil {
			t.Fatalf("release verifier rejected speech_tts: %v", err)
		}
	})

	t.Run("release contract with engine", func(t *testing.T) {
		harness := authcaptest.New(t)
		api := newSynthesisAPI(t, harness, &fakeSynthesizer{audioFrames: 1}, config.Config{})
		assertContractPurposes(t, api, releasePurposes...)
	})
}

func TestSynthesisUsesConfiguredAudience(t *testing.T) {
	harness := authcaptest.New(t)
	const customAudience = "speech-custom"
	verifier := newContractVerifier(t, harness, authcontract.ReleaseContract(), customAudience)
	synth := &fakeSynthesizer{audioFrames: 1}
	release := authcontract.ReleaseContract()
	api := newTestAPIWithContract(t, synthesisConfig(), synth, verifier, &release, nil)

	customToken := harness.Sign(authcontract.PurposeTTS, map[string]any{
		"max_chars": float64(100), "max_requests": float64(1),
	}, func(c *authkitjwt.Claims) { c.Audience = customAudience })
	if recorder := doSynthesis(t, api, customToken, "", `{"text":"hello"}`); recorder.Code != http.StatusOK {
		t.Fatalf("custom-audience synthesis status = %d: %s", recorder.Code, recorder.Body)
	}
	defaultToken := ttsToken(harness, 100, 1)
	recorder := doSynthesis(t, api, defaultToken, "", `{"text":"hello"}`)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("wrong-audience synthesis status = %d: %s", recorder.Code, recorder.Body)
	}
	if calls, _, _ := synth.snapshot(); calls != 1 {
		t.Fatalf("synthesizer calls = %d, want 1", calls)
	}
}

func requestWithHeaderValues(
	t *testing.T,
	api *testAPI,
	method, path string,
	values []string,
	body string,
) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	for _, value := range values {
		request.Header.Add("Authorization", value)
	}
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	recorder := httptest.NewRecorder()
	api.server.Handler().ServeHTTP(recorder, request)
	return recorder
}

func TestManagementBearerDelegatesSharedParsing(t *testing.T) {
	api := newTestAPI(t, testToken)
	for name, values := range map[string][]string{
		"exact":          {"Bearer " + testToken},
		"lowercase":      {"bearer " + testToken},
		"uppercase":      {"BEARER " + testToken},
		"tab separator":  {"Bearer\t" + testToken},
		"outer OWS":      {" \tBearer   " + testToken + "\t "},
		"missing":        nil,
		"empty header":   {""},
		"scheme only":    {"Bearer"},
		"empty token":    {"Bearer "},
		"wrong scheme":   {"Basic " + testToken},
		"extra field":    {"Bearer " + testToken + " extra"},
		"non-ASCII":      {"Bearer " + testToken + "\u00a0"},
		"duplicate":      {"Bearer " + testToken, "Bearer " + testToken},
		"wrong password": {"Bearer not-the-token"},
	} {
		t.Run(name, func(t *testing.T) {
			recorder := requestWithHeaderValues(t, api, http.MethodGet, "/speech/api/v1/settings", values, "")
			want := http.StatusUnauthorized
			switch name {
			case "exact", "lowercase", "uppercase", "tab separator", "outer OWS":
				want = http.StatusOK
			}
			if recorder.Code != want {
				t.Fatalf("status = %d, want %d: %s", recorder.Code, want, recorder.Body)
			}
			if want == http.StatusUnauthorized {
				if body := decode[map[string]string](t, recorder); body["error"] != "unauthorized" {
					t.Fatalf("body = %v", body)
				}
			}
		})
	}
}

func TestSynthesisBearerDelegatesSharedParsing(t *testing.T) {
	cases := []struct {
		name   string
		values func(token string) []string
		want   int
	}{
		{name: "exact", values: func(token string) []string { return []string{"Bearer " + token} }, want: http.StatusOK},
		{name: "lowercase", values: func(token string) []string { return []string{"bearer " + token} }, want: http.StatusOK},
		{name: "tab separator", values: func(token string) []string { return []string{"Bearer\t" + token} }, want: http.StatusOK},
		{name: "outer OWS", values: func(token string) []string { return []string{"\tBearer  " + token + "  "} }, want: http.StatusOK},
		{name: "missing", values: func(string) []string { return nil }, want: http.StatusUnauthorized},
		{name: "wrong scheme", values: func(token string) []string { return []string{"Basic " + token} }, want: http.StatusUnauthorized},
		{name: "extra field", values: func(token string) []string { return []string{"Bearer " + token + " extra"} }, want: http.StatusUnauthorized},
		{name: "duplicate", values: func(token string) []string { return []string{"Bearer " + token, "Bearer " + token} }, want: http.StatusUnauthorized},
		{name: "non-ASCII", values: func(token string) []string { return []string{"Bearer " + token + "\u00a0"} }, want: http.StatusUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			harness := authcaptest.New(t)
			synth := &fakeSynthesizer{audioFrames: 1}
			api := newSynthesisAPI(t, harness, synth, config.Config{})
			token := ttsToken(harness, 100, 1)
			recorder := requestWithHeaderValues(t, api, http.MethodPost, "/speech/synthesis", tc.values(token), `{"text":"hello"}`)
			if recorder.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", recorder.Code, tc.want, recorder.Body)
			}
			if tc.want == http.StatusUnauthorized {
				if body := decode[map[string]string](t, recorder); body["error"] != "unauthorized" {
					t.Fatalf("body = %v", body)
				}
				if calls, _, _ := synth.snapshot(); calls != 0 {
					t.Fatalf("synthesizer called %d times", calls)
				}
			}
		})
	}
}

func TestSynthesisAuthUnavailable(t *testing.T) {
	harness := authcaptest.New(t)
	synth := &fakeSynthesizer{audioFrames: 1}
	api := newSynthesisAPI(t, harness, synth, config.Config{})
	token := ttsToken(harness, 100, 1)
	harness.Server.Close()
	recorder := doSynthesis(t, api, token, "", `{"text":"hello"}`)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d: %s", recorder.Code, recorder.Body)
	}
	if body := decode[map[string]string](t, recorder); body["error"] != "auth_unavailable" {
		t.Fatalf("body = %v", body)
	}
	if got := recorder.Header().Get("Retry-After"); got != "" {
		t.Fatalf("Retry-After = %q, want absent", got)
	}
	if calls, _, _ := synth.snapshot(); calls != 0 {
		t.Fatalf("synthesizer called %d times", calls)
	}
}
