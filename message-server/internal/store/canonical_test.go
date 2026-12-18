package store

import (
	"encoding/json"
	"testing"
)

func TestRequestHashGoldenVectors(t *testing.T) {
	t.Run("minimal vector", func(t *testing.T) {
		hash, err := RequestHash(CanonicalSendPayload{
			Recipients:     []string{"bob", "alice"},
			Kind:           "qa_reply",
			Subject:        "Your question was answered",
			Body:           "An admin replied.",
			ForwardToEmail: false,
		})
		if err != nil {
			t.Fatal(err)
		}
		const want = "18b521d6f338200e1634c5856d846737000aafd98a58d0f820ecfa717e56c513"
		if hash != want {
			t.Fatalf("hash = %s, want %s", hash, want)
		}
	})

	t.Run("equivalent payloads normalize ordering defaults and empty optionals", func(t *testing.T) {
		dataA := json.RawMessage(`{"b":{"z":1,"a":true},"a":1}`)
		dataB := json.RawMessage("{ \"a\" : 1 ,\n \"b\" : { \"a\" : true, \"z\" : 1 } }")
		hashA, err := RequestHash(CanonicalSendPayload{
			Recipients:     []string{"alice", "bob"},
			Kind:           "qa_reply",
			Subject:        "Hi",
			Body:           "Body",
			Data:           dataA,
			ActionURL:      "https://app.example/inbox",
			SourceRef:      "thread-42",
			ForwardToEmail: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		const want = "e2fc1ad89eda7198c7c673a42d4d16f45fa7383f7eab932166b2ebbc578b7d83"
		if hashA != want {
			t.Fatalf("hash = %s, want %s", hashA, want)
		}
		hashB, err := RequestHash(CanonicalSendPayload{
			Recipients:     []string{"bob", "alice"},
			Kind:           "qa_reply",
			Subject:        "Hi",
			Body:           "Body",
			Data:           dataB,
			ActionURL:      "https://app.example/inbox",
			SourceRef:      "thread-42",
			ForwardToEmail: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if hashA != hashB {
			t.Fatalf("equivalent payloads hashed differently: %s != %s", hashA, hashB)
		}

		noDefaults, err := RequestHash(CanonicalSendPayload{
			Recipients:     []string{"alice"},
			Kind:           "qa_reply",
			Subject:        "A",
			Body:           "B",
			Data:           json.RawMessage(`{ "x": 1 }`),
			ActionURL:      "",
			SourceRef:      "",
			ForwardToEmail: false,
		})
		if err != nil {
			t.Fatal(err)
		}
		explicitNull, err := RequestHash(CanonicalSendPayload{
			Recipients:     []string{"alice"},
			Kind:           "qa_reply",
			Subject:        "A",
			Body:           "B",
			Data:           json.RawMessage(`{"x":1}`),
			ForwardToEmail: false,
		})
		if err != nil {
			t.Fatal(err)
		}
		if noDefaults != explicitNull {
			t.Fatalf("empty/null defaults hashed differently: %s != %s", noDefaults, explicitNull)
		}
	})

	t.Run("non-equivalent payloads", func(t *testing.T) {
		base, err := RequestHash(CanonicalSendPayload{
			Recipients: []string{"alice"},
			Kind:       "qa_reply",
			Subject:    "A",
			Body:       "B",
			Data:       json.RawMessage(`{"x":1}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		const wantBase = "8b539f5f545b8068bb420539bdb5ed05a1997c0413f5ebbffcb06a4e046ab355"
		if base != wantBase {
			t.Fatalf("base hash = %s, want %s", base, wantBase)
		}
		cases := []struct {
			name    string
			payload CanonicalSendPayload
			want    string
		}{
			{
				name: "changed data number token",
				payload: CanonicalSendPayload{
					Recipients: []string{"alice"}, Kind: "qa_reply", Subject: "A", Body: "B",
					Data: json.RawMessage(`{"x":1.0}`),
				},
				want: "31a5bffa3b1cf8e59f4fcdbe69d00166bf9fa0137b4bf28f29f9f64523ef2dca",
			},
			{
				name: "whitespace in string",
				payload: CanonicalSendPayload{
					Recipients: []string{"alice"}, Kind: "qa_reply", Subject: "A ", Body: "B",
					Data: json.RawMessage(`{"x":1}`),
				},
				want: "1d094cdf6319fce01ce50faa3ed67a160ab55351e5c177625fa24197ec6413db",
			},
			{
				name: "duplicate recipient",
				payload: CanonicalSendPayload{
					Recipients: []string{"alice", "alice"}, Kind: "qa_reply", Subject: "A", Body: "B",
					Data: json.RawMessage(`{"x":1}`),
				},
				want: "0549ae2f9f1ecd6b3e51c69bcc38e055433067a7db32c4b801fe127aa75b0fe2",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				hash, err := RequestHash(tc.payload)
				if err != nil {
					t.Fatal(err)
				}
				if hash == base {
					t.Fatalf("%s hashed identically to base", tc.name)
				}
				if hash != tc.want {
					t.Fatalf("hash = %s, want %s", hash, tc.want)
				}
			})
		}
	})

	t.Run("unicode exact code points and HTML characters", func(t *testing.T) {
		a, err := RequestHash(CanonicalSendPayload{
			Recipients: []string{"u1"}, Kind: "k", Subject: "café", Body: "<tag>&",
		})
		if err != nil {
			t.Fatal(err)
		}
		b, err := RequestHash(CanonicalSendPayload{
			Recipients: []string{"u1"}, Kind: "k", Subject: "cafe\u0301", Body: "<tag>&",
		})
		if err != nil {
			t.Fatal(err)
		}
		if a == b {
			t.Fatal("composed and decomposed unicode must hash differently")
		}
		if _, err := RequestHash(CanonicalSendPayload{Data: json.RawMessage(`[1]`)}); err == nil {
			t.Fatal("non-object data must be rejected")
		}
	})
}

func TestCanonicalizeDataJSON(t *testing.T) {
	got, err := CanonicalizeDataJSON([]byte(`{ "b": [ true, null, "x" ], "a": { "z": -0, "y": 1e2 } }`))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"a":{"y":1e2,"z":-0},"b":[true,null,"x"]}`
	if string(got) != want {
		t.Fatalf("canonical = %s, want %s", got, want)
	}
	if empty, err := CanonicalizeDataJSON([]byte(" null ")); err != nil || empty != nil {
		t.Fatalf("null data = %q, %v", empty, err)
	}
	if _, err := CanonicalizeDataJSON([]byte(`"str"`)); err == nil {
		t.Fatal("non-object data accepted")
	}
	if _, err := CanonicalizeDataJSON([]byte(`{"a":1} {"b":2}`)); err == nil {
		t.Fatal("trailing data accepted")
	}
}
