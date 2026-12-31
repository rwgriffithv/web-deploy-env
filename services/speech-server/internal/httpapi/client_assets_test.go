package httpapi_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/clientassets"
)

func TestClientAssets(t *testing.T) {
	api := newTestAPI(t, testToken)
	for name, marker := range map[string]string{
		"speech-client.js":   "createSpeechController",
		"capture-worklet.js": "registerProcessor('speech-capture'",
	} {
		t.Run(name, func(t *testing.T) {
			recorder := api.do(t, http.MethodGet, "/speech/client/v1/"+name, "", "")
			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", recorder.Code, recorder.Body)
			}
			if got := recorder.Header().Get("Content-Type"); got != "text/javascript; charset=utf-8" {
				t.Fatalf("Content-Type = %q", got)
			}
			if got := recorder.Header().Get("Cache-Control"); got != "public, no-cache" {
				t.Fatalf("Cache-Control = %q", got)
			}
			if got := recorder.Header().Get("ETag"); got == "" {
				t.Fatal("missing ETag")
			}
			if got := recorder.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Fatalf("X-Content-Type-Options = %q", got)
			}
			if got := recorder.Header().Get("Content-Security-Policy"); got != "default-src 'none'" {
				t.Fatalf("Content-Security-Policy = %q", got)
			}
			if got := recorder.Header().Get("Access-Control-Allow-Origin"); got != "" {
				t.Fatalf("CORS header = %q", got)
			}
			if !strings.Contains(recorder.Body.String(), marker) {
				t.Fatalf("body does not contain %q", marker)
			}
		})
	}
}

func TestClientAssetHead(t *testing.T) {
	api := newTestAPI(t, testToken)
	recorder := api.do(t, http.MethodHead, "/speech/client/v1/speech-client.js", "", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	if recorder.Body.Len() != 0 {
		t.Fatalf("HEAD body length = %d", recorder.Body.Len())
	}
	if recorder.Header().Get("Content-Length") == "" {
		t.Fatal("missing Content-Length")
	}
}

func TestClientAssetRevalidation(t *testing.T) {
	api := newTestAPI(t, testToken)
	path := "/speech/client/v1/speech-client.js"
	first := api.do(t, http.MethodGet, path, "", "")
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag")
	}

	request := httptest.NewRequest(http.MethodGet, path, nil)
	request.Header.Set("If-None-Match", etag)
	recorder := httptest.NewRecorder()
	api.server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusNotModified {
		t.Fatalf("conditional status = %d, want %d", recorder.Code, http.StatusNotModified)
	}
	if recorder.Body.Len() != 0 {
		t.Fatalf("conditional body length = %d", recorder.Body.Len())
	}
	if got := recorder.Header().Get("Cache-Control"); got != "public, no-cache" {
		t.Fatalf("Cache-Control = %q", got)
	}
}

func TestClientAssetClosedAllowlist(t *testing.T) {
	api := newTestAPI(t, testToken)
	for _, path := range []string{
		"/speech/client/v1/",
		"/speech/client/v1/README.md",
		"/speech/client/v1/speech-client.test.js",
		"/speech/client/v1/nope.js",
	} {
		recorder := api.do(t, http.MethodGet, path, "", "")
		if recorder.Code != http.StatusNotFound {
			t.Fatalf("%s status = %d", path, recorder.Code)
		}
	}
	recorder := api.do(t, http.MethodPost, "/speech/client/v1/speech-client.js", "", "")
	if recorder.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d", recorder.Code)
	}
	if allow := recorder.Header().Get("Allow"); !strings.Contains(allow, http.MethodGet) {
		t.Fatalf("Allow = %q", allow)
	}
}

func TestClientAssetsAreOpusOnly(t *testing.T) {
	for _, name := range []string{"speech-client.js", "capture-worklet.js"} {
		data, err := clientassets.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		source := string(data)
		for _, forbidden := range []string{"SpeechRecognition", "speechSynthesis"} {
			if strings.Contains(source, forbidden) {
				t.Fatalf("%s contains browser speech API %s", name, forbidden)
			}
		}
		if strings.Contains(source, "codec: 'pcm16'") || strings.Contains(source, `codec: "pcm16"`) {
			t.Fatalf("%s contains a PCM16 client path", name)
		}
	}
	client, err := clientassets.ReadFile("speech-client.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{"AudioEncoder", "AudioDecoder", "codec: 'opus'", "/speech/client/v1/"} {
		if !strings.Contains(string(client), required) {
			t.Fatalf("speech-client.js missing %q", required)
		}
	}
}
