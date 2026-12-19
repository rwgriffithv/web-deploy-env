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

func strPtr(value string) *string { return &value }

func TestConversationRequestHashGoldenVectors(t *testing.T) {
	t.Run("group message with label", func(t *testing.T) {
		hash, err := ConversationRequestHash(ConversationHashPayload{
			Op: "group_message", GroupID: "g1", Label: strPtr("general"),
			Kind: "announcement", Subject: "Maintenance", Body: "Read-only for 30 minutes.",
			ForwardToEmail: false,
		})
		if err != nil {
			t.Fatal(err)
		}
		const want = "8718590f1a41320dc1c93860c85f32a7553b637e5032fef5daaa8f59d73a6fbb"
		if hash != want {
			t.Fatalf("hash = %s, want %s", hash, want)
		}
	})

	t.Run("group message with data and optionals", func(t *testing.T) {
		hash, err := ConversationRequestHash(ConversationHashPayload{
			Op: "group_message", GroupID: "g1",
			Kind: "demo_note", Subject: "Hi", Body: "Body",
			Data:      []byte(`{ "b": [1, true, null], "a": { "z": 100 } }`),
			ActionURL: "https://app.example/x", SourceRef: "ref-1", ForwardToEmail: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		const want = "adfc10b6391f1181895b38bc710cfe5ce2ef6463ac925355ad7f2d7766fb7bb3"
		if hash != want {
			t.Fatalf("hash = %s, want %s", hash, want)
		}
	})

	t.Run("thread create from root", func(t *testing.T) {
		hash, err := ConversationRequestHash(ConversationHashPayload{
			Op: "thread_create_root", RootMessageID: "m1", Label: strPtr("general"),
			Recipients: []string{"bob", "alice"},
			Kind:       "qa_reply", Subject: "Re: Topic", Body: "Reply body",
			Data: []byte(`{"x":1}`), ForwardToEmail: false,
		})
		if err != nil {
			t.Fatal(err)
		}
		const want = "50f4f96b8d64b08be29414c8071aac45a59df4f5e1c0ccd4ca164245cb1da8ef"
		if hash != want {
			t.Fatalf("hash = %s, want %s", hash, want)
		}
	})

	t.Run("standalone thread", func(t *testing.T) {
		hash, err := ConversationRequestHash(ConversationHashPayload{
			Op: "thread_create_standalone", Recipients: []string{"carol", "bob"},
			Kind: "demo_note", Subject: "Topic", Body: "Body", ForwardToEmail: false,
		})
		if err != nil {
			t.Fatal(err)
		}
		const want = "09b68a9f9d16352094089a25469a5ef619bf69f4ad737bcc745210e35dedf23a"
		if hash != want {
			t.Fatalf("hash = %s, want %s", hash, want)
		}
		// Recipient order is normalized.
		reordered, err := ConversationRequestHash(ConversationHashPayload{
			Op: "thread_create_standalone", Recipients: []string{"bob", "carol"},
			Kind: "demo_note", Subject: "Topic", Body: "Body", ForwardToEmail: false,
		})
		if err != nil || reordered != want {
			t.Fatalf("reordered hash = %s, %v", reordered, err)
		}
	})

	t.Run("thread reply omitted recipients and present recipients", func(t *testing.T) {
		omitted, err := ConversationRequestHash(ConversationHashPayload{
			Op: "thread_reply", ThreadID: "t1", ReplyToMessageID: strPtr("m1"),
			Kind: "demo_note", Subject: "Re: Topic", Body: "Specific reply",
			ActionURL: "https://app.example/y", ForwardToEmail: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		const wantOmitted = "8d750a6803bb2ecd18c805feac328a522855d343472006ea4bacafdd18def3a3"
		if omitted != wantOmitted {
			t.Fatalf("omitted hash = %s, want %s", omitted, wantOmitted)
		}
		supplied, err := ConversationRequestHash(ConversationHashPayload{
			Op: "thread_reply", ThreadID: "t1", Recipients: []string{"dave", "bob"},
			Kind: "qa_reply", Subject: "Re: Topic", Body: "Body", ForwardToEmail: false,
		})
		if err != nil {
			t.Fatal(err)
		}
		const wantSupplied = "3ceeef0d2e0bcbc73097f062c9c066563da9b9fe81a7c7c270d3c53c410def19"
		if supplied != wantSupplied {
			t.Fatalf("supplied hash = %s, want %s", supplied, wantSupplied)
		}
		if omitted == supplied {
			t.Fatal("omitted and supplied recipients hashed identically")
		}
		// Absent optional fields equal explicit empty/null/zero optional inputs.
		normalized, err := ConversationRequestHash(ConversationHashPayload{
			Op: "thread_reply", ThreadID: "t1", ReplyToMessageID: strPtr("m1"),
			Kind: "demo_note", Subject: "Re: Topic", Body: "Specific reply",
			Data: []byte(`null`), ActionURL: "https://app.example/y", ForwardToEmail: true,
		})
		if err != nil || normalized != omitted {
			t.Fatalf("normalized hash = %s, %v", normalized, err)
		}
	})

	t.Run("route discriminant and field rejection", func(t *testing.T) {
		base := ConversationHashPayload{
			Op: "group_message", GroupID: "g1", Kind: "notice", Subject: "Hi", Body: "Body",
		}
		groupHash, err := ConversationRequestHash(base)
		if err != nil {
			t.Fatal(err)
		}
		otherOp := ConversationHashPayload{
			Op: "thread_create_standalone", Recipients: []string{"alice"},
			Kind: "notice", Subject: "Hi", Body: "Body",
		}
		otherHash, err := ConversationRequestHash(otherOp)
		if err != nil {
			t.Fatal(err)
		}
		if groupHash == otherHash {
			t.Fatal("different operations hashed identically")
		}
		bad := []ConversationHashPayload{
			{Op: "unknown"},
			{Op: "group_message", Kind: "k"},
			{Op: "group_message", GroupID: "g", Recipients: []string{"alice"}, Kind: "k"},
			{Op: "group_message", GroupID: "g", ThreadID: "t", Kind: "k"},
			{Op: "thread_create_root", Kind: "k"},
			{Op: "thread_create_standalone", Kind: "k"},
			{Op: "thread_create_standalone", RootMessageID: "m", Recipients: []string{"a"}, Kind: "k"},
			{Op: "thread_reply", Kind: "k"},
			{Op: "thread_reply", ThreadID: "t", Label: strPtr("x"), Kind: "k"},
		}
		for _, payload := range bad {
			if _, err := ConversationRequestHash(payload); err == nil {
				t.Fatalf("invalid payload accepted: %+v", payload)
			}
		}
	})
}
