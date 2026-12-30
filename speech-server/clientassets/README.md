# Speech browser client

This directory owns the public `speech.v1` browser client. It is plain,
strict-mode IIFE JavaScript with no build step, embedded in the speech binary,
and served same-origin at `/speech/client/v1/`:

- `/speech/client/v1/speech-client.js` exposes `window.SpeechClient`.
- `/speech/client/v1/capture-worklet.js` is the same-origin capture worklet.

Consumers load those versioned routes through the reverse proxy. They do not
vendor, fork, or re-bundle a copy (see
[`go-standards.md`](../../../agent-dev-env/rules/go-standards.md#6-static-frontend-assets)
and [Browser Client Assets](../../docs/client-assets.md)).

## Caching

The route version (`v1`) names the client API, not the asset bytes. The server
sends `Cache-Control: public, no-cache` and a content-hash `ETag`, so browsers
and the edge revalidate and receive a `304` when the asset is unchanged. This
prevents a contract change from being masked by an immutable cached copy at the
old URL.

Consumers may add a deployment version query to bypass an older cached URL.
The server still sends `no-cache`, so changed speech bytes revalidate; the query
does not make the response immutable. The client propagates that `v` value to
the sibling `capture-worklet.js` URL.

## Codec policy

The client has one codec: **Opus**. Capture uses WebCodecs `AudioEncoder` at
48 kHz mono through an `AudioWorklet` frame source. Playback uses WebCodecs
`AudioDecoder` at 48 kHz mono and schedules decoded audio through an
`AudioContext`.

There is no PCM16 path, no browser `SpeechRecognition`/`speechSynthesis`
fallback, and no silent codec change. Before starting, the controller checks
`AudioEncoder.isConfigSupported` and `AudioDecoder.isConfigSupported` for Opus:

- If Opus capture is unsupported, STT, phrases, and interruption are disabled
  with separate `opus_capture_unsupported` notices (features `stt`, `phrases`,
  and `interrupt`).
- If Opus playback is unsupported, TTS is disabled with an
  `opus_playback_unsupported` notice.
- If nothing remains enabled, `start()` resolves with `speech: false` and no
  network, microphone, or audio resources are started.

## Controller

```js
const controller = window.SpeechClient.createSpeechController({
  capabilityUrl: "/api/speech/capability",
  capabilityHeaders: { "X-CSRF-Token": csrfToken }, // optional app headers
  workletUrl: "/speech/client/v1/capture-worklet.js", // optional; defaults to sibling
  stt: { enabled: true, onPartial, onFinal }, // raw speech.v1 text
  phrases: {
    enabled: true,        // default true when the block is present
    profile: "commands",  // required when enabled
    onPhrase,             // { profile, id, phrase }
  },
  interrupt: { profile: "interrupt", duringTts: true, onPhrase },
  tts: { enabled: true, interrupt: true, onError },
  onNotice(notice) {},
});

const status = await controller.start();
await controller.speak("Answer text.");
controller.stopSpeaking();
controller.stop();
```

- `stt`, `phrases`, `interrupt`, and `tts` are independent. An omitted block is
  disabled; a present block is enabled unless `enabled: false`. Unknown
  top-level keys are rejected, so a stale `kws` block fails loudly instead of
  silently disabling interruption.
- `phrases` rejects unknown nested fields. Its `profile` is required when
  enabled, follows the profile-ID grammar, and is the profile requested from
  the capability endpoint. There is no default profile and no silent disable.
  Passing an explicit `phrases` block with a missing or invalid profile is an
  `invalid_config` error.
- `start()` fetches capabilities with `POST capabilityUrl`, `credentials:
  "same-origin"`, and `cache: "no-store"`. When `phrases` is enabled and this is
  a recognition start or reconnect, it sends `{ "phrasesProfile": profile }` as
  JSON with `Content-Type: application/json`; otherwise it sends no body
  (including TTS-token-only refreshes). The body is driven by configured
  `phrases.enabled`, so a later recognition refresh can retry a profile that
  was unavailable. The response is validated strictly; malformed or
  inconsistent responses fail closed.
- `onPartial` and `onFinal` receive raw `speech.v1` text unchanged in both STT
  and phrases modes.
- `phrases.onPhrase` receives `{ profile, id, phrase }` for a detection-only
  match on finalized text in `phrases` mode. It never stops TTS or invokes the
  interrupt callback. `interrupt.onPhrase` receives `{ profile, id, phrase }`
  from a confirmed `speech_interrupt` detection while interrupting playback.
- `speak(text, { signal })` streams framed Opus from `/speech/synthesis` and
  resolves only after the `0x02` complete frame and playback drain. A `0x03`
  error frame, truncated stream, or decode/playback failure rejects. On
  failure `tts.onError` is called. Calling `speak` while another request is
  active interrupts the previous one.
- `stopSpeaking()` stops playback, aborts synthesis, and returns recognition to
  `phrases` when phrases is active, otherwise to `stt`. `stop()` aborts
  capture, the recognition WebSocket, and synthesis, clears selected phrases
  state and profiles, and does not clear application text.
- `status()` returns `{ started, stt, phrases, interrupt, tts, speech, mode,
  speaking, aec, profiles: { interrupt, phrases }, notices }`. `speech` is true
  when any recognition or TTS feature is available, and `mode` may be `stt`,
  `phrases`, `interrupt`, or `null`.

`capabilityUrl` responses must match the `speech.v1` capability shape:
`{ stt, interrupt?, phrases?, tts, modes }` with `expiresAt` in Unix seconds
and `modes` containing the granted recognition modes in canonical order
(`stt`, `interrupt`, `phrases` subset). A capability without its mode or a
mode without its capability is invalid. `interrupt.profile`, if configured,
must equal the minted `interrupt.phraseProfile`; otherwise interruption is
disabled with a `phrase_profile_mismatch` notice. For a requested phrases
profile:

- If `phrases` or its mode is absent, phrases is disabled for the current
  connection with a `phrase_profile_unavailable` notice. It is retryable on the
  next recognition capability refresh and never falls back to STT on the same
  connection.
- If the minted `phrases.phraseProfile` differs from the requested profile,
  phrases is disabled with `phrase_profile_mismatch` for the rest of the
  controller lifetime; fallback to STT uses a fresh capability fetch and
  connection, and repeated ready profile mismatches halt recognition rather
  than loop.

Interrupt and phrases profiles are independent and may differ on one
connection.

## Recognition behavior

- Capture requests `getUserMedia` with `echoCancellation: true`,
  `noiseSuppression: true`, `autoGainControl: true`, and `channelCount: 1`.
- The WebSocket carries `speech.v1` and at most two `bearer.` subprotocols:
  the baseline mode token plus the interrupt token only when interrupt mode is
  reachable. When phrases is active, its token is the baseline and the `stt`
  token is not presented even if STT callbacks are enabled; STT fallback
  happens only through a fresh capability fetch and new connection. A
  phrases-only baseline presents one token. The interrupt token is presented
  only when interrupt mode is reachable (TTS monitor-during-TTS with AEC
  available, or there is no STT/phrases baseline); an unusable interrupt token
  is not presented.
- `start.phraseProfile` is sent only for the active initial mode `interrupt` or
  `phrases`, taken from that mode's selected capability. It is omitted for
  `stt`, even when phrase-bearing tokens are presented. Mode switches rely on
  the server's per-purpose pinned snapshots and send only `{ type: "mode" }`.
- On every `ready`, `ready.mode` must match the requested start or mode-switch
  mode and appear in `ready.modes`, and `ready.phraseProfile` must match the
  selected capability for `ready.mode` (empty or omitted for `stt`). A mismatch
  closes the socket with a `phrase_profile_mismatch` notice, refetches
  capabilities, and retries once without the failing optional feature; it never
  switches modes on the same socket.
- Mode precedence: while TTS plays with interrupt active, monitor-during-TTS
  enabled, and AEC available, recognition switches to `interrupt`. Otherwise
  it uses `phrases` when phrases is active, then `stt` when STT is active, then
  `interrupt`. Confirmed interrupt phrase events stop playback and abort
  synthesis before invoking `onPhrase`; after drain the client returns to
  `phrases` when active, otherwise `stt`.
- Phrases-mode `phrase` events require a ready connection, active non-TTS
  playback state, and invoke only `phrases.onPhrase`. Half-duplex TTS
  suppression suppresses phrases callbacks as well as capture callbacks.
- Echo cancellation is the only echo defense. Confirmed interrupt phrase events
  are never filtered by the text being spoken, so a spoken `stop` or `cancel`
  interrupts playback even when the reply contains the same word.
- If `getSettings().echoCancellation` is not `true`, interruption is disabled
  with an `aec_unavailable` notice and recognition is half-duplex: capture
  frames and callbacks are suppressed while TTS plays.
- The client pings every 5 seconds, reconnects after two missed pongs, and
  fetches fresh capabilities on reconnect with the configured phrases profile
  (unless a terminal phrases mismatch is set). The short cadence keeps
  recognition sockets alive through Cloudflare WARP proxy mode's roughly
  10-second idle timeout. It retries `tts_busy` responses with bounded backoff.
  Pre-ready socket failures refetch and retry once without any capability the
  BFF now omits; repeated profile errors disable presented phrase-bearing
  features one at a time (a non-active token before the baseline) and halt
  recognition when no recognition mode remains while TTS stays usable.
  No transcript, synthesis text, or audio is persisted or logged.

## Notice codes

`onNotice` receives `{ code, feature, message }` (recognition server errors also
include `serverCode`). Feature values are `stt`, `phrases`, `interrupt`, `tts`,
`recognition`, or `speech`.

- `opus_capture_unsupported`, `opus_playback_unsupported`
- `capability_missing`, `phrase_profile_unavailable`, `phrase_profile_mismatch`
- `microphone_unavailable`, `capture_unavailable`, `capture_failed`,
  `capture_ended`
- `aec_unavailable`
- `recognition_disconnected`, `recognition_reconnected`, `recognition_error`

`phrase_profile_unavailable` is a current-connection phrases notice and is
retryable on the next recognition refresh; `phrase_profile_mismatch` for
phrases is terminal for that controller lifetime.

## Tests

Run the pure-helper and static-policy tests from the repository root:

```sh
node --test web-deploy-env/speech-server/clientassets/speech-client.test.js
```

The Go HTTP tests cover embedding, MIME types, revalidated caching, and the
public route under `internal/httpapi/client_assets_test.go`.
