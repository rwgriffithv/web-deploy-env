package httpapi

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"testing"
)

func (e *testEnv) execSQL(t testing.TB, query string, args ...any) {
	t.Helper()
	db, err := sql.Open("pgx", e.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	// Test queries were written with SQLite-style ? placeholders; rewrite for PostgreSQL.
	out := query
	for i := 1; i <= len(args); i++ {
		out = strings.Replace(out, "?", "$"+strconv.Itoa(i), 1)
	}
	if _, err := db.Exec(out, args...); err != nil {
		t.Fatalf("exec %q: %v", out, err)
	}
}

func (e *testEnv) createUserAt(t testing.TB, username string, createdAt int64) string {
	t.Helper()
	sub := e.createUser(t, username, "password123")
	e.execSQL(t, `UPDATE users SET created_at = to_timestamp($1), updated_at = to_timestamp($2) WHERE sub = $3`,
		createdAt, createdAt, sub)
	return sub
}

func (e *testEnv) markUserDeletedAt(t testing.TB, sub string, deletedAt int64) {
	t.Helper()
	e.execSQL(t, `UPDATE users SET deleted_at = to_timestamp($1), is_active = false, updated_at = to_timestamp($2) WHERE sub = $3`,
		deletedAt, deletedAt, sub)
}

func mustEncodeUserCursor(t testing.TB, cursor userCursor) string {
	t.Helper()
	raw, err := encodeUserCursor(cursor)
	if err != nil {
		t.Fatalf("encode cursor %+v: %v", cursor, err)
	}
	return raw
}

func rawBase64URL(payload []byte) string {
	return base64.RawURLEncoding.EncodeToString(payload)
}

// nonCanonicalCursor returns a base64url string with non-zero trailing bits
// that decodes to the same bytes with a permissive decoder but must be rejected
// by strict validation.
func nonCanonicalCursor(t testing.TB, payload []byte) string {
	t.Helper()
	raw := base64.RawURLEncoding.EncodeToString(payload)
	padBits := len(raw)*6 - len(payload)*8
	if padBits <= 0 {
		t.Fatalf("payload %q has no base64 padding bits", payload)
	}
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	last := raw[len(raw)-1]
	index := strings.IndexByte(alphabet, last)
	if index < 0 {
		t.Fatal("last base64 character missing")
	}
	mutated := alphabet[index|1]
	return raw[:len(raw)-1] + string(mutated)
}

func listPageItems(t testing.TB, body map[string]any) []string {
	t.Helper()
	rawItems, ok := body["items"].([]any)
	if !ok {
		t.Fatalf("items = %v", body["items"])
	}
	subs := make([]string, len(rawItems))
	for i, raw := range rawItems {
		item, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("item %d = %v", i, raw)
		}
		sub, ok := item["sub"].(string)
		if !ok {
			t.Fatalf("item %d sub = %v", i, item["sub"])
		}
		subs[i] = sub
	}
	return subs
}

func TestListUsersCursorStrictQueryMatrix(t *testing.T) {
	env := newTestEnv(t)
	active := mustEncodeUserCursor(t, userCursor{Deleted: false, At: 100, Sub: "sub-visible"})
	deletedCursor := mustEncodeUserCursor(t, userCursor{Deleted: true, At: 100, Sub: "sub-visible"})
	activeJSON := []byte(`{"v":1,"deleted":false,"at":100,"sub":"sub-visible"}`)
	nonCanonical := nonCanonicalCursor(t, activeJSON)
	encodedActiveJSON := rawBase64URL(activeJSON)
	padded := encodedActiveJSON + "="
	extraField := rawBase64URL([]byte(`{"v":1,"deleted":false,"at":100,"sub":"sub-visible","x":1}`))
	duplicateField := rawBase64URL([]byte(`{"v":1,"v":1,"deleted":false,"at":100,"sub":"sub-visible"}`))
	missingField := rawBase64URL([]byte(`{"v":1,"deleted":false,"at":100}`))
	notObject := rawBase64URL([]byte(`[1,2,3]`))
	notJSON := rawBase64URL([]byte(`not-json`))
	wrongVersion := rawBase64URL([]byte(`{"v":2,"deleted":false,"at":100,"sub":"s"}`))
	wrongDeletedType := rawBase64URL([]byte(`{"v":1,"deleted":"false","at":100,"sub":"s"}`))
	nullDeleted := rawBase64URL([]byte(`{"v":1,"deleted":null,"at":100,"sub":"s"}`))
	zeroAt := rawBase64URL([]byte(`{"v":1,"deleted":false,"at":0,"sub":"s"}`))
	negativeAt := rawBase64URL([]byte(`{"v":1,"deleted":false,"at":-1,"sub":"s"}`))
	fractionalAt := rawBase64URL([]byte(`{"v":1,"deleted":false,"at":1.5,"sub":"s"}`))
	exponentAt := rawBase64URL([]byte(`{"v":1,"deleted":false,"at":1e2,"sub":"s"}`))
	stringAt := rawBase64URL([]byte(`{"v":1,"deleted":false,"at":"100","sub":"s"}`))
	emptySub := rawBase64URL([]byte(`{"v":1,"deleted":false,"at":100,"sub":""}`))
	spaceSub := rawBase64URL([]byte(`{"v":1,"deleted":false,"at":100,"sub":"sub visible"}`))
	controlSub := rawBase64URL([]byte(`{"v":1,"deleted":false,"at":100,"sub":"sub\u0001visible"}`))
	longSub := rawBase64URL([]byte(`{"v":1,"deleted":false,"at":100,"sub":"` + strings.Repeat("a", 129) + `"}`))
	oversized := strings.Repeat("A", maxUserCursorLength+1)

	cases := []struct {
		name   string
		query  string
		status int
		code   string
	}{
		{name: "duplicate limit", query: "limit=1&limit=2", status: 400, code: "invalid_request"},
		{name: "duplicate offset", query: "offset=0&offset=1", status: 400, code: "invalid_request"},
		{name: "duplicate q", query: "q=a&q=b", status: 400, code: "invalid_request"},
		{name: "duplicate empty q", query: "q=&q=", status: 400, code: "invalid_request"},
		{name: "duplicate username", query: "username=a&username=a", status: 400, code: "invalid_request"},
		{name: "duplicate deleted", query: "deleted=true&deleted=false", status: 400, code: "invalid_request"},
		{name: "duplicate cursor", query: "cursor=" + active + "&cursor=" + active, status: 400, code: "invalid_request"},
		{name: "cursor with offset zero", query: "cursor=" + active + "&offset=0", status: 400, code: "invalid_request"},
		{name: "cursor with empty offset", query: "cursor=" + active + "&offset=", status: 400, code: "invalid_request"},
		{name: "cursor with offset", query: "cursor=" + active + "&offset=5", status: 400, code: "invalid_request"},
		{name: "cursor with empty q", query: "cursor=" + active + "&q=", status: 400, code: "invalid_request"},
		{name: "cursor with q", query: "cursor=" + active + "&q=alice", status: 400, code: "invalid_request"},
		{name: "cursor with empty username", query: "cursor=" + active + "&username=", status: 400, code: "invalid_request"},
		{name: "cursor with username", query: "cursor=" + active + "&username=alice", status: 400, code: "invalid_request"},
		{name: "empty cursor", query: "cursor=", status: 400, code: "invalid_cursor"},
		{name: "malformed base64", query: "cursor=***", status: 400, code: "invalid_cursor"},
		{name: "padded base64", query: "cursor=" + url.QueryEscape(padded), status: 400, code: "invalid_cursor"},
		{name: "whitespace in cursor", query: "cursor=" + url.QueryEscape(" "+active), status: 400, code: "invalid_cursor"},
		{name: "newline in cursor", query: "cursor=" + url.QueryEscape(active+"\n"), status: 400, code: "invalid_cursor"},
		{name: "noncanonical trailing bits", query: "cursor=" + url.QueryEscape(nonCanonical), status: 400, code: "invalid_cursor"},
		{name: "not json", query: "cursor=" + notJSON, status: 400, code: "invalid_cursor"},
		{name: "not object", query: "cursor=" + notObject, status: 400, code: "invalid_cursor"},
		{name: "missing field", query: "cursor=" + missingField, status: 400, code: "invalid_cursor"},
		{name: "extra field", query: "cursor=" + extraField, status: 400, code: "invalid_cursor"},
		{name: "duplicate json field", query: "cursor=" + duplicateField, status: 400, code: "invalid_cursor"},
		{name: "wrong version", query: "cursor=" + wrongVersion, status: 400, code: "invalid_cursor"},
		{name: "wrong deleted type", query: "cursor=" + wrongDeletedType, status: 400, code: "invalid_cursor"},
		{name: "null deleted", query: "cursor=" + nullDeleted, status: 400, code: "invalid_cursor"},
		{name: "zero at", query: "cursor=" + zeroAt, status: 400, code: "invalid_cursor"},
		{name: "negative at", query: "cursor=" + negativeAt, status: 400, code: "invalid_cursor"},
		{name: "fractional at", query: "cursor=" + fractionalAt, status: 400, code: "invalid_cursor"},
		{name: "exponent at", query: "cursor=" + exponentAt, status: 400, code: "invalid_cursor"},
		{name: "string at", query: "cursor=" + stringAt, status: 400, code: "invalid_cursor"},
		{name: "empty sub", query: "cursor=" + emptySub, status: 400, code: "invalid_cursor"},
		{name: "space in sub", query: "cursor=" + spaceSub, status: 400, code: "invalid_cursor"},
		{name: "control in sub", query: "cursor=" + controlSub, status: 400, code: "invalid_cursor"},
		{name: "sub too long", query: "cursor=" + longSub, status: 400, code: "invalid_cursor"},
		{name: "oversized cursor", query: "cursor=" + oversized, status: 400, code: "invalid_cursor"},
		{name: "active cursor in deleted mode", query: "cursor=" + active + "&deleted=true", status: 400, code: "invalid_cursor"},
		{name: "deleted cursor in active mode", query: "cursor=" + deletedCursor, status: 400, code: "invalid_cursor"},
		{name: "valid active cursor", query: "cursor=" + active, status: 200},
		{name: "valid deleted cursor", query: "cursor=" + deletedCursor + "&deleted=true", status: 200},
		{name: "valid cursor with limit", query: "cursor=" + active + "&limit=1", status: 200},
		{name: "existing empty offset params", query: "offset=&limit=&q=&username=&deleted=", status: 200},
		{name: "existing offset params", query: "offset=0&limit=50&q=alice&username=alice&deleted=false", status: 200},
		{name: "exact max cursor length", query: "cursor=" + maxLengthUserCursor(t), status: 200},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, body := env.do(t, "GET", "/auth/api/v1/admin/users?"+tc.query, nil, serviceHeaders())
			if status != tc.status {
				t.Fatalf("status = %d %v, want %d", status, body, tc.status)
			}
			if tc.code != "" && body["error"] != tc.code {
				t.Fatalf("error = %v, want %s", body["error"], tc.code)
			}
			if tc.status == 200 && body["error"] != nil {
				t.Fatalf("unexpected error %v", body["error"])
			}
		})
	}
}

func maxLengthUserCursor(t testing.TB) string {
	t.Helper()
	base := `{"v":1,"deleted":false,"at":100,"sub":"sub-visible"`
	const targetBytes = maxUserCursorLength / 4 * 3
	if len(base)+1 > targetBytes {
		t.Fatal("base payload too long for max cursor fixture")
	}
	payload := base + strings.Repeat(" ", targetBytes-len(base)-1) + "}"
	if len(payload) != targetBytes {
		t.Fatalf("fixture length = %d, want %d", len(payload), targetBytes)
	}
	raw := base64.RawURLEncoding.EncodeToString([]byte(payload))
	if len(raw) != maxUserCursorLength {
		t.Fatalf("encoded fixture length = %d, want %d", len(raw), maxUserCursorLength)
	}
	if _, err := decodeUserCursor(raw, false); err != nil {
		t.Fatalf("max length cursor rejected: %v", err)
	}
	return raw
}

func TestUserCursorCodecStrictValidation(t *testing.T) {
	active, err := encodeUserCursor(userCursor{At: 123, Sub: "sub-1"})
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeUserCursor(active, false)
	if err != nil || decoded != (userCursor{At: 123, Sub: "sub-1"}) {
		t.Fatalf("decoded = %+v, %v", decoded, err)
	}
	deleted, err := encodeUserCursor(userCursor{Deleted: true, At: 456, Sub: "sub-2"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeUserCursor(deleted, false); err == nil {
		t.Fatal("deleted cursor accepted in active mode")
	}
	if _, err := decodeUserCursor(active, true); err == nil {
		t.Fatal("active cursor accepted in deleted mode")
	}

	multibyte := strings.Repeat("😀", 128)
	cursor, err := encodeUserCursor(userCursor{At: 100, Sub: multibyte})
	if err != nil {
		t.Fatalf("128-code-point multibyte sub rejected: %v", err)
	}
	if len(cursor) > maxUserCursorLength {
		t.Fatalf("encoded cursor length = %d, want <= %d", len(cursor), maxUserCursorLength)
	}
	if decoded, err := decodeUserCursor(cursor, false); err != nil || decoded.Sub != multibyte {
		t.Fatalf("multibyte decode = %+v, %v", decoded, err)
	}
	if _, err := encodeUserCursor(userCursor{At: 100, Sub: strings.Repeat("😀", 129)}); err == nil {
		t.Fatal("129-code-point sub encoded")
	}
	// A 128-character sub whose JSON escapes expand can exceed the encoded
	// cursor bound; generation must reject it instead of emitting an oversized
	// cursor.
	if encoded, err := encodeUserCursor(userCursor{At: 100, Sub: strings.Repeat("&", 128)}); err == nil {
		t.Fatalf("oversized generated cursor accepted (length %d)", len(encoded))
	}
	if _, err := encodeUserCursor(userCursor{At: 0, Sub: "sub"}); err == nil {
		t.Fatal("non-positive at encoded")
	}
	if _, err := encodeUserCursor(userCursor{At: 100, Sub: "sub with space"}); err == nil {
		t.Fatal("non-visible sub encoded")
	}
	if _, err := decodeUserCursor(active+strings.Repeat("A", maxUserCursorLength), false); err == nil {
		t.Fatal("oversized cursor decoded")
	}
	if _, err := decodeUserCursor(nonCanonicalCursor(t, []byte(`{"v":1,"deleted":false,"at":1,"sub":"s"}`)), false); err == nil {
		t.Fatal("non-canonical trailing bits decoded")
	}
}

func TestListUsersKeysetPaginationActiveAndDeleted(t *testing.T) {
	env := newTestEnv(t)
	created := map[string]int64{}
	names := []string{"alice", "bob", "carol", "dave", "erin"}
	times := []int64{100, 200, 200, 300, 300}
	for i, name := range names {
		sub := env.createUserAt(t, name, times[i])
		created[sub] = times[i]
	}
	type expected struct {
		sub string
		at  int64
	}
	ordered := make([]expected, 0, len(created))
	for sub, at := range created {
		ordered = append(ordered, expected{sub: sub, at: at})
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].at != ordered[j].at {
			return ordered[i].at > ordered[j].at
		}
		return ordered[i].sub > ordered[j].sub
	})
	want := make([]string, len(ordered))
	for i, item := range ordered {
		want[i] = item.sub
	}

	var got []string
	path := "/auth/api/v1/admin/users?limit=2"
	for page := 0; ; page++ {
		if page > 4 {
			t.Fatal("cursor pagination did not terminate")
		}
		status, body := env.do(t, "GET", path, nil, serviceHeaders())
		if status != 200 {
			t.Fatalf("page %d = %d %v", page, status, body)
		}
		if body["total"] != float64(5) || body["limit"] != float64(2) || body["offset"] != float64(0) {
			t.Fatalf("page %d metadata = %v", page, body)
		}
		subs := listPageItems(t, body)
		got = append(got, subs...)
		next, hasNext := body["nextCursor"].(string)
		if !hasNext {
			break
		}
		decoded, err := decodeUserCursor(next, false)
		if err != nil {
			t.Fatalf("nextCursor %q: %v", next, err)
		}
		last := subs[len(subs)-1]
		if decoded.Sub != last || decoded.At != created[last] || decoded.Deleted {
			t.Fatalf("nextCursor = %+v, want last row %s at %d", decoded, last, created[last])
		}
		path = "/auth/api/v1/admin/users?limit=2&cursor=" + url.QueryEscape(next)
	}
	if len(got) != len(want) {
		t.Fatalf("collected %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("collected %v, want %v", got, want)
		}
	}

	// Offset callers keep their existing slice semantics and response fields.
	status, body := env.do(t, "GET", "/auth/api/v1/admin/users?limit=2&offset=1", nil, serviceHeaders())
	if status != 200 || body["total"] != float64(5) || body["limit"] != float64(2) || body["offset"] != float64(1) {
		t.Fatalf("offset page = %d %v", status, body)
	}
	if subs := listPageItems(t, body); len(subs) != 2 || subs[0] != want[1] || subs[1] != want[2] {
		t.Fatalf("offset items = %v, want %v", subs, want[1:3])
	}
	status, body = env.do(t, "GET", "/auth/api/v1/admin/users?limit=100&offset=100", nil, serviceHeaders())
	if status != 200 || body["total"] != float64(5) || len(listPageItems(t, body)) != 0 {
		t.Fatalf("empty offset page = %d %v", status, body)
	}

	// Deleted listings order by deleted_at DESC, sub DESC with filter-only total.
	deletedEnv := newTestEnv(t)
	deletedAt := map[string]int64{}
	for i, name := range []string{"ivy", "jack", "kate"} {
		sub := deletedEnv.createUserAt(t, name, 1_000)
		at := []int64{100, 200, 200}[i]
		deletedEnv.markUserDeletedAt(t, sub, at)
		deletedAt[sub] = at
	}
	orderedDeleted := make([]expected, 0, len(deletedAt))
	for sub, at := range deletedAt {
		orderedDeleted = append(orderedDeleted, expected{sub: sub, at: at})
	}
	sort.Slice(orderedDeleted, func(i, j int) bool {
		if orderedDeleted[i].at != orderedDeleted[j].at {
			return orderedDeleted[i].at > orderedDeleted[j].at
		}
		return orderedDeleted[i].sub > orderedDeleted[j].sub
	})
	wantDeleted := []string{orderedDeleted[0].sub, orderedDeleted[1].sub, orderedDeleted[2].sub}
	gotDeleted := []string{}
	path = "/auth/api/v1/admin/users?deleted=true&limit=1"
	for page := 0; ; page++ {
		if page > 3 {
			t.Fatal("deleted cursor pagination did not terminate")
		}
		status, body := deletedEnv.do(t, "GET", path, nil, serviceHeaders())
		if status != 200 {
			t.Fatalf("deleted page %d = %d %v", page, status, body)
		}
		if body["total"] != float64(3) || body["offset"] != float64(0) {
			t.Fatalf("deleted page metadata = %v", body)
		}
		subs := listPageItems(t, body)
		gotDeleted = append(gotDeleted, subs...)
		next, hasNext := body["nextCursor"].(string)
		if !hasNext {
			break
		}
		decoded, err := decodeUserCursor(next, true)
		if err != nil {
			t.Fatalf("deleted nextCursor %q: %v", next, err)
		}
		last := subs[len(subs)-1]
		if decoded.Sub != last || decoded.At != deletedAt[last] || !decoded.Deleted {
			t.Fatalf("deleted nextCursor = %+v, want %s at %d", decoded, last, deletedAt[last])
		}
		path = "/auth/api/v1/admin/users?deleted=true&limit=1&cursor=" + url.QueryEscape(next)
	}
	if len(gotDeleted) != len(wantDeleted) {
		t.Fatalf("deleted items = %v, want %v", gotDeleted, wantDeleted)
	}
	for i := range wantDeleted {
		if gotDeleted[i] != wantDeleted[i] {
			t.Fatalf("deleted items = %v, want %v", gotDeleted, wantDeleted)
		}
	}
}

func TestListUsersCursorExactLimitAndEmptyPage(t *testing.T) {
	env := newTestEnv(t)
	first := env.createUserAt(t, "alice", 100)
	second := env.createUserAt(t, "bob", 200)

	status, body := env.do(t, "GET", "/auth/api/v1/admin/users?limit=2", nil, serviceHeaders())
	if status != 200 || body["total"] != float64(2) {
		t.Fatalf("exact limit page = %d %v", status, body)
	}
	if _, present := body["nextCursor"]; present {
		t.Fatalf("exact limit page must omit nextCursor: %v", body)
	}
	if subs := listPageItems(t, body); len(subs) != 2 || subs[0] != second || subs[1] != first {
		t.Fatalf("exact limit items = %v", subs)
	}

	status, body = env.do(t, "GET", "/auth/api/v1/admin/users?limit=1", nil, serviceHeaders())
	if status != 200 {
		t.Fatal(status, body)
	}
	next, ok := body["nextCursor"].(string)
	if !ok || next == "" {
		t.Fatalf("limit 1 with more rows missing nextCursor: %v", body)
	}
	status, body = env.do(t, "GET", "/auth/api/v1/admin/users?limit=1&cursor="+url.QueryEscape(next), nil, serviceHeaders())
	if status != 200 || body["offset"] != float64(0) || body["total"] != float64(2) {
		t.Fatalf("second page = %d %v", status, body)
	}
	if _, present := body["nextCursor"]; present {
		t.Fatalf("last page must omit nextCursor: %v", body)
	}
	if subs := listPageItems(t, body); len(subs) != 1 || subs[0] != first {
		t.Fatalf("second page items = %v", subs)
	}
}

func TestListUsersCursorChurnAndSnapshotCaveats(t *testing.T) {
	env := newTestEnv(t)
	newest := env.createUserAt(t, "newest", 300)
	middle := env.createUserAt(t, "middle", 200)
	oldest := env.createUserAt(t, "oldest", 100)
	restorable := env.createUserAt(t, "restorable", 250)
	env.markUserDeletedAt(t, restorable, 150)

	status, body := env.do(t, "GET", "/auth/api/v1/admin/users?limit=1", nil, serviceHeaders())
	if status != 200 {
		t.Fatal(status, body)
	}
	if subs := listPageItems(t, body); len(subs) != 1 || subs[0] != newest {
		t.Fatalf("page1 = %v", subs)
	}
	next := mustString(t, body, "nextCursor")

	// Newer inserts sort before the cursor and are excluded; a soft delete
	// disappears; restoring an old account sorts past the cursor and joins a
	// later page (documented active-scan snapshot caveat).
	later := env.createUserAt(t, "later", 400)
	env.markUserDeletedAt(t, env.createUserAt(t, "deleted-active", 150), 500)
	env.execSQL(t, `UPDATE users SET deleted_at = NULL, is_active = true WHERE sub = ?`, restorable)
	status, body = env.do(t, "GET",
		"/auth/api/v1/admin/users?limit=10&cursor="+url.QueryEscape(next), nil, serviceHeaders())
	if status != 200 {
		t.Fatal(status, body)
	}
	subs := listPageItems(t, body)
	if len(subs) != 3 || subs[0] != restorable || subs[1] != middle || subs[2] != oldest {
		t.Fatalf("churn page = %v, want [%s %s %s]", subs, restorable, middle, oldest)
	}
	for _, sub := range subs {
		if sub == later {
			t.Fatal("newer account appeared after the cursor")
		}
	}

	deletedEnv := newTestEnv(t)
	d1 := deletedEnv.createUserAt(t, "deleted-one", 1_000)
	d2 := deletedEnv.createUserAt(t, "deleted-two", 1_000)
	d3 := deletedEnv.createUserAt(t, "deleted-three", 1_000)
	deletedEnv.markUserDeletedAt(t, d1, 300)
	deletedEnv.markUserDeletedAt(t, d2, 200)
	deletedEnv.markUserDeletedAt(t, d3, 100)

	status, body = deletedEnv.do(t, "GET", "/auth/api/v1/admin/users?deleted=true&limit=1", nil, serviceHeaders())
	if status != 200 {
		t.Fatal(status, body)
	}
	if subs := listPageItems(t, body); len(subs) != 1 || subs[0] != d1 {
		t.Fatalf("deleted page1 = %v", subs)
	}
	next = mustString(t, body, "nextCursor")

	// deleted_at is mutable: a new deletion with a newer key sorts before the
	// cursor, and moving an unseen row's deleted_at past the cursor skips it.
	newDeleted := deletedEnv.createUserAt(t, "new-deleted", 2_000)
	deletedEnv.markUserDeletedAt(t, newDeleted, 400)
	deletedEnv.markUserDeletedAt(t, d3, 350)
	status, body = deletedEnv.do(t, "GET",
		"/auth/api/v1/admin/users?deleted=true&limit=10&cursor="+url.QueryEscape(next), nil, serviceHeaders())
	if status != 200 {
		t.Fatal(status, body)
	}
	if body["total"] != float64(4) {
		t.Fatalf("deleted filter-only total = %v, want 4", body["total"])
	}
	if subs := listPageItems(t, body); len(subs) != 1 || subs[0] != d2 {
		t.Fatalf("deleted mutable-key page = %v, want [%s]", subs, d2)
	}
}

func TestAdminUsersListCursorJSONFieldShape(t *testing.T) {
	env := newTestEnv(t)
	env.createUser(t, "alice", "password123")
	status, body := env.do(t, "GET", "/auth/api/v1/admin/users", nil, serviceHeaders())
	if status != 200 {
		t.Fatalf("list = %d %v", status, body)
	}
	if _, ok := body["nextCursor"]; ok {
		t.Fatalf("single-page response must omit nextCursor: %v", body)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "nextCursor") {
		t.Fatalf("nextCursor leaked into single-page JSON: %s", raw)
	}
}
