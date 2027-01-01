# Speech Server

`services/speech-server/` is the shared, self-hosted speech service for web projects in
this toolkit. It provides streaming speech-to-text (STT), detection-only phrase
matches on finalized text, and ASR-based interrupt phrase detection; the
release image adds Piper/VITS text-to-speech (TTS). Its recognition, synthesis,
and client-asset routes are edge-public through Caddy (recognition and
synthesis capability-gated; assets anonymous), while its management API and
readiness endpoint are backend-only. Caddy is the only ingress, no host port is
published, and the browser never receives the management token.

The service is generic per deployment. It has no public multi-tenant API, no
per-user data store, and no speech processor from a third party. English is the
only supported language.

## Exposure

**Classes:** `edge-capability` for `/speech/recognition` and
`/speech/synthesis`; `edge-anonymous` for the versioned, revalidated
`/speech/client/v1/*` assets; `backend-only` for `/speech/api/*` and
`/speech/healthz`. See the
[Service Exposure Model](service-exposure.md).

Browser audio needs a direct WebSocket/streaming path: proxying every audio
frame through the app would add a media proxy, latency, and scaling work. The
service therefore verifies short-lived, session-bound capabilities itself and
serves its versioned browser client from the same service. Management and
health stay internal. The trade-off is an edge-public WebSocket/POST and asset
surface; origin checks, capability TTL/scope, size/duration/rate limits, no
content retention, and hidden management paths bound it. This is a generic,
single-deployment service, not a multi-tenant public API.

## Routes

| Route | Purpose | Exposure |
|---|---|---|
| `GET /speech/recognition` | WebSocket recognition session (`stt`, `phrases`, or `interrupt`) | `edge-capability` (edge-public, capability-gated) |
| `POST /speech/synthesis` | Streaming TTS (release image) | `edge-capability` (edge-public, capability-gated) |
| `/speech/client/v1/*` | Shared browser client assets | `edge-anonymous` (edge-public, revalidated assets) |
| `/speech/api/*` | Management API | `backend-only` (hidden by Caddy) |
| `/speech/healthz` | Readiness | `backend-only` (hidden by Caddy) |

Caddy forwards `/speech/*` to `speech:${SPEECH_PORT}` with streaming
flushing and gzip disabled. No host port is published; the port default is owned
by [`deploy/compose/.env.example`](../deploy/compose/.env.example).

### Protection route classes

Speech uses the PostgreSQL-shared protection state described in
[Service Protection](service-protection.md#shared-postgresql-protection-state) for class-prefixed
per-IP flood buckets on the three edge route families:

| Class | Routes |
|---|---|
| `assets` | `/speech/client/v1/*` |
| `recognition` | `/speech/recognition` |
| `synthesis` | `/speech/synthesis` |
| Exempt | `/speech/healthz` and backend-only `/speech/api/*` |

Buckets include the route class and resolved client IP so one class does not
consume another. Every HTTP admission attempt consumes its class bucket before
handler work, including requests later refused by origin, capability, or body
checks. Over-limit requests receive `429 {"error":"rate_limited"}` with
`Cache-Control: no-store`, a computed whole-second ceiling `Retry-After` with a
minimum of one second, and no `RateLimit-*` quota headers. Limits, window, and tracked
entry bound are live settings owned by
[`services/speech-server/internal/settings/definitions.go`](../services/speech-server/internal/settings/definitions.go),
env seed names by
[`services/speech-server/internal/config/config.go`](../services/speech-server/internal/config/config.go),
and first-boot examples by
[`deploy/compose/.env.speech.example`](../deploy/compose/.env.speech.example).

Recognition is a WebSocket upgrade route. An over-limit `GET
/speech/recognition` is rejected with the HTTP 429 JSON response before
upgrade; after a successful upgrade the per-IP bucket no longer applies and
the existing origin, capability, session, and mode-switch limits govern. No
new post-upgrade rate-limit protocol message exists.

Client IP resolution follows [client-ip.md](client-ip.md): the socket peer wins
unless it is private, loopback, or link-local unicast, in which case a validated
`CF-Connecting-IP` is used. `X-Client-IP`, `X-Forwarded-For`, and values from a
public peer are never trusted (`services/speech-server/internal/httpapi/client_ip.go`).

## Capability contract

Auth owns identities and signing keys; this service verifies auth-issued
capabilities through the shared [`services/go-authkit/verifier`](go-authkit.md)
pipeline. Speech owns only its purpose allowlists, grant extraction, and route
error mappings. The contract is code-owned
([`services/speech-server/internal/authcontract`](../services/speech-server/internal/authcontract/contract.go)),
versioned `1` with audience `speech`, and registered in auth by the consuming
application's one-shot seed. Startup computes one exposed contract value after TTS
engine loading and passes that same value to the verifier and HTTP server; the
verifier audience is the explicit `SPEECH_AUTH_AUDIENCE` setting.

| Purpose | Use | Claims |
|---|---|---|
| `speech_stt` | One recognition session in `stt` mode | `max_session_seconds` |
| `speech_interrupt` | One recognition session in `interrupt` mode | `phrase_profile`, `max_session_seconds` |
| `speech_phrases` | One recognition session in `phrases` mode (STT text plus detection-only matches) | `phrase_profile`, `max_session_seconds` |
| `speech_tts` | Bounded text synthesis (release) | `max_chars`, `max_requests` |

All purposes use audience `speech`, a default TTL of 600 seconds, a maximum TTL
of 3600 seconds, `revocable: false`, `requireIntrospection: false`, and a
120-mints-per-minute bound. A recognition-only process without the TTS engine
exposes and verifies only `speech_stt`, `speech_interrupt`, and
`speech_phrases`; its verifier rejects `speech_tts` at verification rather than
merely disabling the synthesis route. The release image exposes all four and
retains the fatal TTS model-load failure (no degraded runtime mode).

Recognition capabilities are session-minted: they must carry a non-empty `sid`
and a `user:` subject. Service-minted capabilities (empty `sid`, `client:`
subject) are rejected in v1. `speech_tts` is also session-minted and is
presented as an HTTP bearer token, independent of any recognition connection.
The browser presents one to three recognition capabilities in the WebSocket
subprotocol (the shared client presents at most two):

```text
Sec-WebSocket-Protocol: speech.v1, bearer.<speech_stt-jwt>, bearer.<speech_interrupt-jwt>, bearer.<speech_phrases-jwt>
```

Different `phrase_profile` claims on the interrupt and phrases capabilities are
valid on one connection; each purpose pins its own profile snapshot.

The server echoes only `speech.v1`. Capabilities are reusable while active but
not concurrently: the server atomically claims every presented JTI and its
global/per-subject session cap in PostgreSQL (`capability_claims`,
`session_cap_global`, `session_cap_subjects`) and returns `capability_in_use`
if another live lease holds one. Claims carry a database-time lease renewed by
heartbeat; release on close, idle timeout, or duration expiry, and expired
leases are reclaimed under the row lock. Reconnect-after-close is allowed
until expiry. A process restart does not clear durable claims or session caps;
an abandoned lease becomes reclaimable after its lease expiry.

The handshake fails before the upgrade with a JSON error: an over-limit
pre-upgrade request is `429 rate_limited` (checked before origin and capability
validation); a missing `speech.v1` or bearer entry is `400
invalid_subprotocol`; an invalid, expired, duplicated, or wrong-purpose
capability is `401 invalid_capability` (or `400 invalid_capability` for
duplicate purposes/JTIs or grants that do not share one subject, client, and
auth session); unreachable auth is `503 auth_unavailable`; a mismatched origin
is `403 forbidden_origin`; and a server without its recognition dependencies is
`503 recognition_unavailable`. Unavailable and permanent errors carry no
`Retry-After`. Unsupported methods return `405 method_not_allowed`. `Origin`,
when present, must exactly equal `PUBLIC_ORIGIN`; an absent header is accepted
for non-browser scripted clients (browsers always send one).

The session cap is
`min(presented max_session_seconds, token expiries, settings.max_session_seconds)`.

## Browser client

The speech image owns the shared browser client and serves it from the
versioned public route. Consumers load it through the same-origin reverse
proxy; they do not vendor, fork, or re-bundle it.

| Asset | Purpose |
|---|---|
| `/speech/client/v1/speech-client.js` | Strict-mode IIFE exposing `window.SpeechClient` |
| `/speech/client/v1/capture-worklet.js` | 48 kHz capture/resample worklet loaded by the client |

Both are embedded in the binary, served with JavaScript MIME types,
`Cache-Control: public, no-cache`, a content-hash `ETag`,
`X-Content-Type-Options: nosniff`, and `Content-Security-Policy:
default-src 'none'`. The route version names the client API, not the asset
bytes, so an asset change must not be cached immutably. The ETag makes an
unchanged asset a cheap `304`. Consumers may add a deployment version query to
bypass an older cached URL; the server still sends `no-cache`, so changed bytes
revalidate. The shared client propagates that `v` query to the capture worklet.
No authentication or CORS headers are added; the browser loads them from the
deployment's own origin.

`SpeechClient.createSpeechController(options)` accepts a capability endpoint
and independent `stt`, `phrases`, `interrupt`, and `tts` blocks:

```js
const controller = window.SpeechClient.createSpeechController({
  capabilityUrl: "/api/speech/capability",
  capabilityHeaders: { "X-CSRF-Token": csrf }, // optional
  stt: { enabled: true, onPartial, onFinal },
  phrases: { enabled: true, profile: "commands", onPhrase },
  interrupt: { profile: "interrupt", duringTts: true, onPhrase },
  tts: { enabled: true, interrupt: true, onError },
  onNotice(notice) {}
});
await controller.start();
await controller.speak("Answer text.");
controller.stopSpeaking();
controller.stop();
```

- `start()` fetches `{ stt, interrupt?, phrases?, tts, modes }` from the
  capability endpoint and validates it strictly. Missing capabilities disable
  the affected feature with a `capability_missing` notice; a phrase-profile
  mismatch disables interruption or phrases (`phrase_profile_mismatch`). A
  requested phrases capability that is absent disables phrases for that
  connection with `phrase_profile_unavailable` and is retryable on the next
  recognition refresh.
- The `phrases` block requires `profile` when enabled and rejects unknown nested
  fields. On a recognition start or reconnect the client sends
  `{ "phrasesProfile": profile }` as JSON with `Content-Type:
  application/json`; a TTS-token-only refresh sends no body and merges only TTS.
  There is no default phrases profile.
- The client has one codec: Opus. Capture uses WebCodecs `AudioEncoder` at
  48 kHz through the AudioWorklet; playback uses `AudioDecoder` and an
  `AudioContext`. There is no PCM16 path, no browser
  `SpeechRecognition`/`speechSynthesis` fallback, and no silent codec change.
- Before starting an enabled feature the controller checks WebCodecs Opus
  support. Unsupported capture disables STT, phrases, and interruption with
  separate notices; unsupported playback disables TTS. If nothing remains
  enabled, `start()` resolves with `speech: false` and starts no microphone,
  socket, or audio resource.
- `onPartial`/`onFinal` receive raw `speech.v1` text unchanged; `onPhrase`
  receives `{ profile, id, phrase }`. Phrases-mode matches invoke only
  `phrases.onPhrase`; interrupt-mode confirmed phrases stop playback and invoke
  only `interrupt.onPhrase`. `speak()` resolves after the `0x02` complete frame
  and playback drain; `0x03`, truncated streams, and decode failures reject.
  `stopSpeaking()` aborts synthesis and returns recognition to `phrases` when
  phrases is active, otherwise STT.
- While TTS plays, the client switches to interrupt mode and suppresses STT and
  phrases callbacks when interruption and echo cancellation are available. If
  AEC is unavailable or reports false, interruption is disabled with an
  `aec_unavailable` notice and recognition is half-duplex. Echo cancellation is
  the only echo defense; confirmed interrupt phrase events are never filtered by
  the text being spoken, so a genuine `stop` or `cancel` interrupts even when the
  reply says the same word. After TTS stops the client returns to `phrases` when
  phrases is active, otherwise STT.
- The WebSocket presents at most two bearer subprotocols: the baseline mode
  token (`phrases` when phrases is active, otherwise `stt`) plus the interrupt
  token only when interrupt mode is reachable. `start.phraseProfile` is sent
  only for active `interrupt` or `phrases`, never for `stt`. The client
  validates every `ready` event's mode and active profile and recovers from
  profile mismatches on a fresh capability fetch/connection.
- Capabilities are fetched with `POST`, `credentials: "same-origin"`, and
  `cache: "no-store"`. The client never receives an auth session token or the
  speech management token.

The full controller, notice, and test contract is in
[`clientassets/README.md`](../services/speech-server/clientassets/README.md).

## Recognition protocol (v1)

### Handshake and start

The first client message must be `start`:

```json
{"v":1,"type":"start","mode":"stt","codec":"opus","sampleRate":48000,"frameMs":20}
{"v":1,"type":"start","mode":"interrupt","phraseProfile":"interrupt","codec":"opus","sampleRate":48000,"frameMs":20}
{"v":1,"type":"start","mode":"phrases","phraseProfile":"commands","codec":"opus","sampleRate":48000,"frameMs":20}
```

- `mode` is `stt`, `interrupt`, or `phrases`; one mode is active at a time.
- A mode requires its matching grant: `phrases` requires `speech_phrases` and is
  self-contained (normal STT text plus phrase matches), not an implicit grant of
  `stt` mode. `ready.modes` lists only the granted modes in canonical order
  `["stt","interrupt","phrases"]` subset.
- `phraseProfile` is required for active `interrupt` (it must equal the
  `speech_interrupt` grant's `phrase_profile`) and for active `phrases` (it must
  equal the `speech_phrases` grant's `phrase_profile`). JSON `null` counts as
  absent. It must be absent/null for active `stt`, even when phrase-bearing
  grants are presented for later mode switches. Missing required profile →
  `phrase_profile_required`; different value → `profile_mismatch`; valid value
  with `stt` → `phrase_profile_not_allowed`; malformed profile pattern →
  `bad_message`. A mode without its grant → `mode_not_allowed` (the grant
  check precedes the profile rules).
- The handshake resolves one pinned profile snapshot per presented
  phrase-bearing grant from that grant's claim and owns snapshot
  existence/enabled/validity errors (`profile_disabled`, then
  `unknown_phrase_profile` when any usable profile exists, otherwise
  `no_phrase_profile`). No partial grant set is accepted. Start validation does
  not re-own snapshot errors.
- `codec` is `opus` or `pcm16`. Opus accepts 48 kHz mono packets from 10 to
  120 ms. PCM16 accepts exactly 20 ms frames (640 bytes) at 16 kHz mono.
- `frameMs` is advisory for the client encoder.

The server replies with `ready`:

```json
{"type":"ready","session":"...","mode":"interrupt","modes":["stt","interrupt","phrases"],"phraseProfile":"interrupt","codec":"opus","sampleRate":48000}
{"type":"ready","session":"...","mode":"phrases","modes":["stt","interrupt","phrases"],"phraseProfile":"commands","codec":"opus","sampleRate":48000}
```

`ready.phraseProfile` is the active mode's pinned profile, omitted in `stt`
mode. `ready.mode` is always one of `ready.modes`. A mode without its
capability is rejected. A mode switch destroys the old engine stream before
creating the new one, uses the target mode's already-pinned snapshot, and
reports the target profile; audio is never decoded by both streams. Different
interrupt and phrases profiles may be pinned on one connection.

### Controls

| Message | Meaning |
|---|---|
| `{"type":"mode","mode":"stt"}` | Switch mode; the old stream is destroyed and `ready` is sent |
| `{"type":"reset"}` | Start a new empty STT segment; no `final` is emitted |
| `{"type":"gap","droppedMs":120}` | The client dropped audio; reset the active stream, reply `ready`, continue |
| `{"type":"ping","id":42}` | Application heartbeat; server replies `pong` with `serverMs` |

The server sends a WebSocket ping every 5 seconds. The idle timer resets on
any client text or binary frame, including `ping`. A half-open session is
released within roughly 20 seconds (one interval plus the 15-second ping
timeout) by the ping-death path, before the idle timeout. The 5-second cadence
also keeps the socket alive through Cloudflare WARP proxy mode, which closes
idle connections after roughly 10 seconds.

### Events

```json
{"type":"partial","text":"LIST FI","audioMs":1200}
{"type":"final","text":"LIST FILES","audioMs":1980}
{"type":"phrase","profile":"interrupt","id":"stop","phrase":"stop","audioMs":4300}
{"type":"phrase","profile":"commands","id":"next_step","phrase":"next step","audioMs":1980}
{"type":"pong","id":42,"serverMs":3}
{"type":"error","code":"unknown_phrase_profile","message":"..."}
```

`phrase` is detection-only and carries the profile ID, token-safe phrase ID,
and configured phrase; it never carries replacement text, an action, or a
formatting rule. Its meaning depends on the active mode:

- In `interrupt` mode it is emitted only after an audio-based ASR confirmation
  (and may stop TTS/app playback).
- In `phrases` mode it is a finalized-text profile match with no confirmation
  decode. After each non-empty `final`, the pinned phrases profile is evaluated
  in configured list order and at most one `phrase` event is emitted for the
  first match, **after** its `final`, with `audioMs` equal to the preceding
  final's `audioMs`. Raw final text is unchanged. There is no matching on
  partials, empty finals, discarded hypotheses, or across final segments.

The `phrase` wire shape is shared, but consumers select callbacks per mode;
phrases-mode matches never stop TTS or invoke the interrupt callback. The app
maps the ID to behavior.

Stable error codes: `bad_message`, `unsupported_codec`, `mode_not_allowed`,
`purpose_not_allowed`, `phrase_profile_required`,
`phrase_profile_not_allowed`, `no_phrase_profile`, `unknown_phrase_profile`,
`profile_disabled`, `profile_mismatch`, `capability_expired`,
`capability_in_use`, `frame_too_large`, `queue_overflow`, `idle_timeout`,
`session_limit`, `duration_limit`, and `rate_limited`. Error messages never
echo audio, transcripts, tokens, or TTS input text.

After the upgrade, a protocol or session failure sends a final `error` event
with a stable code and then closes with policy-violation status. The close
reason never contains audio, transcript, token, or confirmation text. A client
close is normal and releases the claimed JTIs and the session slot.

### STT text contract

`partial` and `final` always carry a plain UTF-8 JSON string. The server applies
transport hygiene only: trim outer whitespace, collapse internal Unicode
whitespace runs to one ASCII space, and emit no tabs, newlines, or control
characters. It preserves the engine's letters and punctuation, performs no ITN
or replacement, and never HTML-escapes or emits markup.

`partial` is a replaceable snapshot of the active segment; it may grow, shrink,
or change. `final` is emitted once for a non-empty endpointed segment, may
differ from the last `partial`, and is the only text suitable for app
formatting or insertion. `reset`, `gap`, a mode switch, and close discard the
pending hypothesis without a `final`.

The pinned ASR model's output is uppercase without sentence punctuation.
Clients must not assume casing or punctuation. Spoken punctuation, editing
commands, and replacements are app policy, not server behavior.

## Phrase profiles

A profile is a named, enabled set of plain phrases used by `interrupt`
(confirmed playback interruption) and `phrases` (detection on finalized text):

```json
{
  "id": "interrupt",
  "label": "Interrupt",
  "enabled": true,
  "phrases": ["stop", "cancel"]
}
```

- `phrases` are 1–32 entries, at most 64 characters each after normalization.
  Each entry is one ordered, adjacent phrase; a multi-word phrase is never
  split. Hyphens are separators,
  typographic apostrophes are canonicalized to ASCII, whitespace runs collapse
  to one space, and configuration must be ASCII letters, digits, spaces, and
  apostrophes. Duplicate normalized phrases and duplicate phrase IDs are
  rejected.
- The phrase ID is the lowercased normalized phrase with runs of other
  characters replaced by `_` (for example `next song` → `next_song`).
- Detection is OR over the ordered list: any configured phrase can interrupt,
  and there is no AND mode or logic setting. The first configured match wins;
  list order is the operator's only precedence control.
- Matching is whole-word and consecutive. `stopwatch` does not match `stop`,
  and `stop the music` does not match `stop music`.

Profiles are stored in PostgreSQL. At startup every enabled profile is validated;
an invalid enabled profile fails startup closed and logs only the profile ID and
a stable reason, never phrase text. Invalid disabled profiles remain storable
but cannot serve a session. A profile update applies only to new sessions;
existing sessions keep their pinned profile snapshots.

The handshake resolves and pins one profile snapshot per presented
phrase-bearing grant, from that grant's `phrase_profile` claim. The interrupt
and phrases snapshots may use different profiles on one connection. Changing a
pinned profile requires a new capability and a new session. The app owns any
active interrupt profile selection and sends a request-scoped phrases profile
through its capability BFF; the speech service itself has no app-wide active
profile selection.

Profile creation follows the
[standardized first-boot seeding contract](#standardized-first-boot-seeding):
only an explicit non-empty speech-service seed creates an initial profile, and
the management API is authoritative after the one-time seed gate. A consuming
application normally creates profiles through its own admin/management surface;
a stack may instead opt in to a default profile by setting the speech-service
seed variables explicitly.

### Interrupt confirmation

Every interrupt candidate is confirmed through the ASR; there is no
immediate-emit or `confirm: none` path. Each hit captures a pre-hit ring buffer
plus a bounded post-hit window (up to 800 ms, ending after 300 ms of silence),
then resets the monitor stream and runs one short ASR decode. The transcript is
case-folded, hyphens are treated as separators, and the selected phrase must
appear as a whole-word consecutive sequence. Confirmation is fail-closed on
timeout, ASR error, or a mismatch, and a per-session budget suppresses repeated
hits. The confirmation transcript is never logged, stored, or sent.

### Phrases matching

`phrases` mode uses the normal STT partial/final path and does not read or
write the interrupt ring, confirmation window, budget, decode goroutines, or
monitor counters/settings. Each finalized non-empty segment is matched against
the pinned phrases profile in configured list order using the same whole-word,
consecutive, case-folded semantics. The first configured match wins and is
emitted once after `final` with the profile ID, token-safe phrase ID, normalized
phrase, and that final's `audioMs`. Raw final text is never altered or stripped.
This is detection-only: no partial matching, confirmation decode, cross-segment
matching, replacement, action mapping, or command grammar is provided.

## Management API

All management endpoints require `Authorization: Bearer $SPEECH_API_TOKEN`
(constant-time compare). If the token is unset, they return 503. Management
and synthesis HTTP bearer credentials use shared `services/go-authkit/httpauth` parsing:
one `Authorization` field value, ASCII SP/HTAB OWS, case-insensitive `Bearer`
scheme, and a visible-ASCII credential; malformed or missing credentials map
to each route's existing `401 unauthorized` response. WebSocket `bearer.<jwt>`
subprotocol parsing remains speech-owned. See [go-authkit.md](go-authkit.md).

| Method | Path |
|---|---|
| `GET` | `/speech/api/v1/capability-contract` |
| `GET`, `PATCH` | `/speech/api/v1/settings` |
| `GET` | `/speech/api/v1/phrase-profiles` |
| `GET`, `PUT`, `DELETE` | `/speech/api/v1/phrase-profiles/{id}` |

Settings are typed (`int`/`float`) with code-defined ranges and defaults.
Unknown keys, non-numeric or wrong-typed values, fractional values for `int`
settings, out-of-range values, and cross-field violations return `400` and
apply nothing. JSON numbers and numeric strings are accepted. The response
includes effective `settings` and `definitions`.

The management API is for backend administration only. There is no admin UI in
the speech service, and the browser never receives the token.

## Synthesis (release image)

The release image loads a single English Piper/VITS voice and exposes
`POST /speech/synthesis` with a `speech_tts` capability. A build without the
TTS engine (management-only tests) returns `503 synthesis_unavailable` and
omits `speech_tts` from the contract. The release voice is
`vits-piper-en_US-ljspeech-medium` (22,050 Hz mono; MIT voice distribution,
public-domain LJSpeech dataset), pinned in `models.lock` and warmed up at
startup. A model load or warm-up failure is fatal to startup. An existing
`.env.speech` that names a non-current voice id must update or remove that
line, because `bootstrap.sh` never rewrites an existing env file.

### TTS limits (release image)

- Request text is UTF-8, trimmed, and rejected if empty, over the effective
  character limit, or contains NUL/control characters. The per-request limit is
  `min(claim.max_chars, settings.tts_max_chars)`; the absolute ceiling is 4000
  characters.
- The request body is capped by `SPEECH_TTS_MAX_BODY_BYTES`. A `speech_tts`
  capability also carries a `max_requests` lease budget. The server clamps the
  effective per-JTI budget on every request to
  `min(claim.max_requests, live settings.tts_max_requests)`; lowering the live
  ceiling clamps an existing token's remaining budget on its next request, and
  raising it allows up to the new ceiling subject to prior admitted use.
  Budgets and subject-rate windows are stored in PostgreSQL
  (`rate_limit_buckets`) from token expiry/window time and are shared across
  replicas; they persist across process restart until expiry and cleanup.
- Per-subject aggregate TTS request rate is a fixed-window limit from the live
  `tts_requests_per_minute_per_subject` setting, independent of JTI. There is no
  separate per-JTI rate window; the per-JTI lease budget and per-subject rate
  cover distinct concerns.
- `store.ChargeSynthesis` checks the per-subject window and per-JTI budget in
  one PostgreSQL transaction against database time and increments both only
  when both pass; any rejection consumes neither. It runs only after origin,
  authentication, body validation, and synthesis capacity admission, so
  IP/origin/auth/body/busy rejections consume neither the subject rate nor the
  JTI budget. Expired bucket rows are removed by the bounded leader cleanup.
- Synthesis concurrency is one (`SPEECH_TTS_MAX_CONCURRENCY=1`) with a bounded
  wait queue (`SPEECH_TTS_QUEUE_DEPTH`) per process; this admission slot is a
  pod-local capacity gate and therefore scales with the rendered replica count.
  A request that finds the queue full returns `503 {"error":"tts_busy"}` with
  `Retry-After: 1`. The generation
  timeout is 120 seconds after admission, and a stalled client is aborted by a
  30-second write-idle timeout.
- The response streams framed Opus (20 ms, 48 kHz mono, 24 kbps, complexity 5,
  voice signal). Opus is the only synthesis transport; there is no PCM16
  fallback. Each frame has a one-byte type, a three-byte big-endian length, and
  a payload; `0x02` is the required success sentinel and `0x03` is an error
  frame.
- There is no cache, ETag, pre-synthesis, or browser `speechSynthesis` fallback.
  Input text and audio are never logged or persisted; errors carry a stable
  code and never echo the text.
- Pre-header synthesis errors use `invalid_text`, `too_large`, `unauthorized`,
  `forbidden`, `tts_busy`, `tts_request_limit`, and `rate_limited` (plus
  `auth_unavailable` when the verifier is down, and `synthesis_unavailable`
  when the engine is absent). `429 rate_limited` includes the computed
  whole-second reset delay rounded up with a minimum of one second (for either
  an edge per-IP bucket or the per-subject window); `429 tts_request_limit` is
  terminal for that JTI and carries no `Retry-After`; `503 tts_busy` carries
  `Retry-After: 1`; permanent/unavailable errors carry no `Retry-After`. A
  failure after the headers is a `0x03` frame with `synthesis_failed`; a client
  abort is not an error.
- The values above are live runtime settings whose keys, defaults, and ranges
  are owned by
  [`services/speech-server/internal/settings/definitions.go`](../services/speech-server/internal/settings/definitions.go),
  env seed names by
  [`services/speech-server/internal/config/config.go`](../services/speech-server/internal/config/config.go),
  and first-boot examples by
  [`deploy/compose/.env.speech.example`](../deploy/compose/.env.speech.example).
  The one-time seed gate applies: an existing database ignores new env seeds
  and uses current definitions' defaults in memory until the operator PATCHes
  values; fresh databases receive env seeds.

## Verification gates

| Gate | Requirement |
|---|---|
| G1 | Recognition core host smoke passes; STT/interrupt latency and resource limits are acceptable; no persistence verified. |
| G2 | TTS model/license is approved; the complete release image passes TTS and resource smoke: time-to-first-audio, full playback, cancellation, and four separate recognition sessions plus TTS within the accepted profile. “Concurrent recognition” means separate sessions; one connection has only one active mode/ASR stream at a time. G2 covers Opus-only synthesis, including backup/restore and post-restore synthesis on the rebuilt image; recognition's separate PCM16 input fallback is unchanged. |
| G3 | Shared browser-client integration passes on Android Chrome and desktop Chrome; AEC/interrupt behavior is accepted. |
| G4 | App integration (demo/admin UI, capability BFF, active interrupt profile, request-scoped phrases profile) passes host verification. The consuming app owns the G4 checklist. |

## Configuration and data

Speech uses a three-layer configuration and seeding model. Each value has one
owner and one layer:

| Layer | Owner and mechanism | Speech service | Consuming application |
| --- | --- | --- | --- |
| Process/deployment config | Service env files and deployment wiring; validated by each consuming process | `.env` supplies `SPEECH_PORT` and `SPEECH_API_TOKEN`; Compose supplies shared `PUBLIC_ORIGIN`, backend auth URL, and `DATABASE_URL`; `.env.speech` supplies model paths, auth/JWKS, pool/timing bounds, logging, and runtime-only tuning | Own deployment config supplies `SPEECH_SERVICE_URL` and server-only `SPEECH_API_TOKEN` |
| First-boot seeds | Explicit env values read once on a fresh database; no implicit defaults | `.env.speech` holds optional first-boot settings seeds (`SPEECH_*` keys documented in [`deploy/compose/.env.speech.example`](../deploy/compose/.env.speech.example)) and the optional phrase-profile seed (`SPEECH_INTERRUPT_SEED_PROFILE_ID`, `SPEECH_INTERRUPT_SEED_PROFILE_LABEL`, `SPEECH_INTERRUPT_SEED_PHRASES`) | May define its own optional first-boot seeds for app-owned state, including an absent-only initial active interrupt profile selection and app-owned profile creation/verification through the management API; the speech service never reads app-owned selection |
| Live/admin config | Service database and management APIs; no runtime env fallback | `/speech/api/v1/settings` and `/speech/api/v1/phrase-profiles` own live settings and profile definitions | Own admin/configuration surface owns its active interrupt selection; phrase-detection profiles are requested per capability and have no app-wide selection |

`.env.speech` is loaded only by the speech container; Compose does not forward
its pool/timing bounds or seed values from `.env`. Optional logging uses the
shared `LOG_LEVEL` convention (see [Service Logging](service-logging.md)).
Management, asset, and health requests have no access log; recognition and
synthesis emit only metadata-only session and outcome events.

### Standardized first-boot seeding

Every speech seed follows this contract:

1. **Explicit opt-in only.** Unset or empty seed values skip that seed; the
   service never invents a default profile or setting from an absent variable.
   `SPEECH_INTERRUPT_SEED_PHRASES` must be explicitly non-empty to seed a
   profile. Settings without a seed use the current definitions' defaults
   (written by the fresh seed; deleted rows fall back to definition defaults in
   memory).
2. **Validate before commit.** The owning service validates seed values through
   its normal config/grammar path. An explicitly invalid seed fails startup
   closed and writes nothing; seed validation never falls back to a known value.
   Enabled stored profiles are validated on every startup.
3. **One-time seed gate.** A fresh database writes settings, the optional
   phrase profile, and `schema_meta.seeded_at` in one transaction under the
   startup advisory lock. Once `seeded_at` is set, env seeds are ignored: rows
   edited or deleted through the management API stay that way and are never
   overwritten or resurrected by a restart or env edit.
4. **Dependencies seed first.** The speech service self-seeds its settings and
   optional profile during startup before `/speech/healthz` is ready. A
   consuming application's one-shot seed should run after speech is healthy and
   owns any app-side profile creation or validation through the management API
   before writing its own state; the speech service never writes app-owned
   selection. Consumers fail closed on invalid, missing, or disabled references
   according to their own contract.
5. **Database authoritative thereafter.** Live changed settings, profile
   definitions, and any consuming application's active interrupt selection go
   through their owning management/admin APIs. Changing `.env*.` files after
   first boot does not rewrite stored rows; applying a new seed shape requires
   an explicit reset, not runtime migration or compatibility logic.
6. **Empty is valid.** A fresh deployment with no profile seed is healthy:
   dictation and TTS work, phrase detection is disabled until a profile is
   selected, and interrupt is omitted until a profile exists and the consumer
   selects or configures it.

### Parallel deployment patterns

The same layers apply whether profiles are managed by the service directly or
through a consuming application; only the seed values and owning admin surface
differ:

| Aspect | Service-managed profiles | Application-managed profiles |
| --- | --- | --- |
| Phrase-profile seed | The deployment may explicitly set `SPEECH_INTERRUPT_SEED_PROFILE_ID`, `SPEECH_INTERRUPT_SEED_PROFILE_LABEL`, and a non-empty `SPEECH_INTERRUPT_SEED_PHRASES` to create one initial profile on first boot. Leaving them unset ships no profile. | Leave the speech-service profile seed variables unset/commented; the consuming application creates profiles through its own admin/management surface. A stack that needs a default profile may still opt in explicitly with the same `SPEECH_INTERRUPT_SEED_*` variables for its own use. |
| Settings seeds | Optional explicit first-boot `SPEECH_*` values in `.env.speech`; live changes go through the token-guarded management API. | Same speech-service settings contract; the consuming application exposes whatever admin controls it chooses on top. |
| Active interrupt selection | The service itself has no app-wide active-profile selection; a direct consumer mints the profile claim per capability/session. | Owned by the consuming application's own config/admin layer, including any absent-only first-boot default/selection behavior and app-owned profile creation or verification through the management API. The speech service never reads that selection. |
| Phrase-detection profiles | Request-scoped `phrasesProfile` capability per feature; no app-wide selection or seed. | Request-scoped `phrasesProfile` capability per feature; no app-wide selection or seed. |

The PostgreSQL logical database `speech` (role `speech_app`) stores settings,
phrase profiles, current-shape schema/seed-gate state, and durable protection
coordination rows: `rate_limit_buckets`, `capability_claims`,
`session_cap_global`, and `session_cap_subjects`. It contains no audio,
transcripts, TTS input text, or user records. These coordination rows persist
across restart and are shared across replicas. There is no
`SPEECH_DATA_DIR`/`SPEECH_DB_PATH` or SQLite file; startup initializes the
current schema under an advisory lock.
See the [repository README](../README.md) for runtime permissions and
[backup-restore.md](backup-restore.md) for PostgreSQL backup/restore.

Models are baked into the image at build time from pinned URLs and SHA-256
values in `models.lock`. The image fetches ASR and TTS; the running service
never downloads models.

| Role | Model | Archive SHA-256 |
|---|---|---|
| ASR | `sherpa-onnx-streaming-zipformer-en-2023-06-21` | `455f40e556aa2b20ac9d3bffd603b58002075c1193b4070938540c11efe0a4da` |
| TTS | `vits-piper-en_US-ljspeech-medium` | `3dfb4b759d8be032a4903a9538d128b0fda2a06ab1de6cbc2d93a97e2dd83dba` |

`services/speech-server/scripts/fetch-models.sh` verifies each archive before extraction
and reuses a matching `.archive.sha256` marker. `internal/models` validates the
required files; profiles are compiled from plain phrases without a model.
Licenses and notices are in `services/speech-server/models/`.

## Health and limits

`GET /speech/healthz` returns `200 ok` when the database answers. It is
unauthenticated but reachable only on the backend network; the container
healthcheck uses it. Enabled phrase profiles are validated at startup: an
invalid enabled profile stops the service instead of degrading health, and the
log contains only the profile ID and reason.

Global and per-subject session limits, session duration, frame size, queued
audio, idle timeout, mode-switch rate, interrupt confirmation timing/budget,
synthesis gates, and edge per-IP limits are typed settings with first-boot env
seeds. The value tables are owned by
[`services/speech-server/internal/settings/definitions.go`](../services/speech-server/internal/settings/definitions.go)
and first-boot examples by
[`deploy/compose/.env.speech.example`](../deploy/compose/.env.speech.example). The event
channel is bounded; a full queue closes with `queue_overflow` rather than
growing without limit. One reader parses frames and pushes ordered events; one
decoder consumes them, so mode changes and audio stay ordered.

The Compose template owns speech's resource-cap expressions and defaults, and
`deploy/compose/.env.example` documents the optional `SPEECH_MEM_LIMIT`/`SPEECH_CPUS`
interpolation keys for per-host tuning; see
[Service Protection](service-protection.md) and retune only with fresh
host-smoke evidence.

## Host smoke (G1)

Rerun these checks on the target host after any recognition, model, or
deployment change. The smoke client
is a backend-tooling command, not part of the release image. It mints fresh
capabilities per session, streams the checked-in Opus fixtures, exercises mode
switches and `gap`, and never prints transcript text or tokens.

Build it from this repository:

```bash
cd web-deploy-env/services/speech-server
GOWORK=off go build -o /tmp/speech-smoke ./cmd/smoke
```

Run the build in the devcontainer or another environment with the pinned Go
toolchain; the target host itself only needs Docker and the built binary. On a
Docker-only host, build the static client with the toolkit dev base instead:

```bash
docker run --rm \
  -e GOWORK=off -e CGO_ENABLED=0 -e GOFLAGS=-mod=readonly \
  -v "$PWD/..:/src:ro" \
  -v /tmp:/out \
  -w /src/speech-server \
  "${IMAGE_REGISTRY:-local}/web-deploy-dev-base:latest" \
  go build -o /out/speech-smoke ./cmd/smoke
```

Run the client in a one-off container attached to both the backend and frontend
networks, so it can mint capabilities from `auth`, reach `speech`, and connect
through Caddy/Cloudflare. Load the first-party account credentials from
`.env.seed`: the auth service matches usernames only (not email addresses), and
the seed job enforces the configured admin password on each deploy.

```bash
cd ../..   # project root
# The toolkit loader handles quoting and does not override values already set
# in the shell. AUTH_CLIENT_ID lives in .env.app; the admin credentials live in
# .env.seed.
# shellcheck disable=SC1091
source ./web-deploy-env/scripts/lib/env.sh
load_env .env
load_env .env.app
load_env .env.seed
# Optional service ports default as documented in deploy/compose/.env.example; export
# the deployment's effective AUTH_PORT and SPEECH_PORT if .env leaves them unset.
export SPEECH_SMOKE_IDENTIFIER="${ADMIN_USERNAME:?ADMIN_USERNAME is missing from .env.seed}"
export SPEECH_SMOKE_PASSWORD="${ADMIN_PASSWORD:?ADMIN_PASSWORD is missing from .env.seed}"

docker run --rm \
  --network "${DEPLOYMENT_NAME}_backend" \
  --network "${DEPLOYMENT_NAME}_frontend" \
  --env-file .env \
  -e SPEECH_SMOKE_IDENTIFIER -e SPEECH_SMOKE_PASSWORD \
  -v /tmp/speech-smoke:/smoke:ro \
  -v "$PWD/web-deploy-env/services/speech-server/testdata:/fixtures:ro" \
  "${IMAGE_REGISTRY:-local}/web-deploy-go-base:latest" /smoke \
  -auth-url "http://auth:${AUTH_PORT}" \
  -client-id "${AUTH_CLIENT_ID:-app}" \
  -speech-url "wss://${DOMAIN}" \
  -origin "https://${DOMAIN}" \
  -stt-fixture /fixtures/audio/asr_sentence_48k_mono_stream.opus \
  -interrupt-fixture /fixtures/audio/interrupt_stop_48k_mono_stream.opus \
  -profile "${SPEECH_INTERRUPT_PROFILE:-interrupt}" \
  -sessions 1
```

The `-profile` value must name an existing enabled profile. Fresh
speech-service deployments seed no profile by default, so create the profile
through the management API, a consuming application's seed/admin surface, or an
explicit speech-service first-boot opt-in before running this command; the
placeholder `interrupt` profile is not created implicitly by the speech
service.

A pass prints one `session` line and `PASS`. Add `-json` for a machine-readable
summary. The same command with `-sessions 4` is the four-session load check.
With `SPEECH_API_TOKEN` from `.env`, the client temporarily raises
`max_sessions`/`max_sessions_per_subject` through the management API and
restores them afterwards; without a token, adjust those settings first because
the default per-subject cap is 2.

Useful variants:

- Direct backend check (bypass Caddy):
  `-speech-url ws://speech:${SPEECH_PORT} -origin ""`.
- Caddy routing check from the backend network:
  `-speech-url ws://caddy:80 -host "${DOMAIN}" -origin "https://${DOMAIN}"`.
- Cloudflare idle check: add `-hold 10m -timeout 15m`. The client requests a
  capability lifetime covering the hold plus processing (bounded by the auth
  purpose's 3600-second maximum), sends an application `ping` every 5 seconds,
  and awaits `pong`. Restart the tunnel during the hold to confirm the edge
  recovers, then rerun the command for a fresh session.

### Health, route, and hidden-path checks

```bash
docker compose exec -T caddy sh -c 'wget -qO- "http://speech:${SPEECH_PORT}/speech/healthz"'
# {"status":"ok"}

curl -sS -o /dev/null -w '%{http_code}\n' "https://${DOMAIN}/speech/healthz"      # 404
curl -sS "https://${DOMAIN}/speech/healthz"                                       # not found
curl -sS -o /dev/null -w '%{http_code}\n' "https://${DOMAIN}/speech/api/v1/settings" # 404
```

The recognition route reaches the speech service (not the app or Caddy's
fallback) when an unauthenticated handshake returns the speech service's
`401 invalid_capability`:

```bash
curl -sS -o /dev/null -w '%{http_code}\n' \
  -H 'Connection: Upgrade' -H 'Upgrade: websocket' \
  -H 'Sec-WebSocket-Version: 13' \
  -H 'Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==' \
  -H 'Sec-WebSocket-Protocol: speech.v1, bearer.invalid' \
  -H "Origin: https://${DOMAIN}" \
  "https://${DOMAIN}/speech/recognition"
# 401
```

The smoke client's `PASS` through `wss://${DOMAIN}` is the real upgrade check.

### Resource and no-persistence checks

Record CPU, memory, and network before and during the four-session run:

```bash
speech_container="$(docker compose ps -q speech)"
docker stats --no-stream --format \
  '{{.Name}} cpu={{.CPUPerc}} mem={{.MemUsage}} net={{.NetIO}}' \
  "$speech_container"
# while the four-session client runs, sample every 5 s:
for _ in $(seq 1 6); do
  docker stats --no-stream --format \
    '{{.Name}} cpu={{.CPUPerc}} mem={{.MemUsage}} net={{.NetIO}}' \
    "$speech_container"
  sleep 5
done
```

The accepted profile is the deployment's effective speech `mem_limit`/`cpus`
cap from the Compose template (or its `.env` override); record the peak and
compare it with G1. The smoke client's `bytesOut`/`bytesIn` supply the
per-session bandwidth baseline.

The speech service has no persistent filesystem directory (models are baked in
the image); logs must contain no transcript, phrase, confirmation text, or
token:

```bash
docker compose logs --no-color speech | grep -E 'LIST FILES|LIST FI|STOP|CANCEL|LIGHT UP'
docker compose logs --no-color speech | grep -E 'eyJ|bearer\.'
# both greps must print nothing
```

Run the documented online backup/restore procedure and verify the speech
logical database via PostgreSQL (`psql "$SPEECH_DATABASE_URL" -c '\dt'`); the
full procedure is in [Backup and restore](backup-restore.md).

## Host smoke (G2)

G2 passes only if every row passes on the target host. Build and deploy from
the deployment root, then record the output with the release evidence.

| # | Check | Pass condition |
|---|---|---|
| 1 | `docker compose build speech` and `docker compose up -d` | The build fetches the TTS archive and its SHA matches; the image contains `models/tts`, `NOTICE-tts.txt`, `LICENSE-MIT-PIPER.txt`, `LICENSE-GPL-3.0.txt`, `MODEL_CARD`, and both piper `.so` files; all services are healthy. |
| 2 | `GET /speech/healthz` on the backend network | `{"status":"ok"}`; TTS is loaded before readiness; a restart becomes healthy within the 90 s start period. |
| 3 | Mint `speech_tts` through the app seed and call `POST /speech/synthesis` with a short sentence | `200`, `application/vnd.speech.opus-frames`, `Cache-Control: no-store`, 20 ms frames, terminal `0x02`, first audio <= 3 s, audible playback. |
| 4 | 1000- and 4000-character requests | Generation completes within 120 s; full playback matches the decoded duration; the last frame is not truncated; the operator listens to the 1000-character case. |
| 5 | Cancel mid-stream, then retry | The server stops generation, no text appears in logs, no partial file exists, and the retry succeeds. |
| 6 | Three concurrent requests, then a fourth; exceed the per-subject rate | First admitted, second and third queued, fourth `tts_busy` with `Retry-After: 1`; the subject rate returns `429 rate_limited` with computed `Retry-After`; no overlapping synthesis. |
| 7 | Four separate recognition sessions plus a 1000-character TTS request | All sessions stay open with no close error codes; CPU and memory stay within the effective speech `cpus`/`mem_limit` caps; TTS and recognition remain responsive. |
| 8 | Stream through Caddy and Cloudflare | First audio is not buffered until completion; compression is off for `/speech/*`; `no-store` survives the edge. |
| 9 | No filesystem persistence | No speech data volume exists; no audio, transcript, or TTS text is persisted or logged. |
| 10 | Backup/restore and redeploy | The config DB integrity check passes; contracts remain compatible; TTS health and a post-restore synthesis succeed. |
| 11 | License inspection | `models.lock` matches the image; no lessac/Blizzard asset is present; notices and the model card are present. |

If the host cannot complete a legal 4000-character request inside 120 s, lower
`tts_max_chars` or raise the timeout with operator approval. Do not remove TTS
or add a cache. "Concurrent recognition" means separate sessions; one connection
has only one active mode/ASR stream at a time.

## Security boundaries

- Management and health are backend-only; recognition and synthesis are
  edge-public and capability-gated, and the client assets are edge-public and
  anonymous. Caddy is the only ingress and hides management and health paths.
  See the [Service Exposure Model](service-exposure.md).
- `Origin`, when present on the recognition handshake, must exactly equal
  `PUBLIC_ORIGIN`; an absent origin is accepted for non-browser scripted
  clients (browsers always send one). On synthesis, a present `Origin` must
  match; a missing origin is accepted for direct backend callers.
- Capabilities are bearer tokens for a trusted same-origin browser. Apps mint
  them through an authenticated server BFF endpoint with session, Origin, and
  CSRF checks; the browser never receives the auth session token or the speech
  management token.
  The service prevents concurrent JTI use but does not revoke already-minted
  capabilities on logout; short TTLs, TLS, origin checks, and per-JTI limits
  bound exposure.
- **Trust boundary:** one deployment is one trust domain. Speech remains a
  generic single-deployment service with no public multi-tenant API and no
  per-user store; that single-tenant boundary is the deployment boundary, not
  isolation between mutually untrusted apps co-hosted in one deployment. Use
  separate deployments for that; see [Deployment Identity](deployment-identity.md).
- `CF-Connecting-IP` is used only for edge per-IP flood buckets, resolved as
  documented in [client-ip.md](client-ip.md). It is never used for identity;
  capability/session claims remain the authorization authority. Client-supplied
  identity headers are never trusted.
- No audio, transcript, detected phrase, confirmation text, or TTS input text is
  written to disk or logs.

## Related documents

- [Deployment README](../README.md) — service topology, env ownership, backup.
- [Service Protection](service-protection.md) — protection layers,
  PostgreSQL-shared state, pod-local capacity gates, and operator checks.
- [Service Exposure Model](service-exposure.md) — edge-public,
  capability-gated, and backend-only classes and rationale.
- [Deploy script](deploy-script.md) — seed and health stages.
- [Auth server](auth-server.md) — capability/JWKS model.
- [Browser client](../services/speech-server/clientassets/README.md) — controller
  API, notices, Opus policy, and tests.
