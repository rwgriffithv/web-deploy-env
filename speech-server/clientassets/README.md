# Speech browser client

This directory owns the public `speech.v1` browser client. It is plain,
strict-mode IIFE JavaScript with no build step, embedded in the speech binary,
and served same-origin at `/speech/client/v1/`:

- `/speech/client/v1/speech-client.js` exposes `window.SpeechClient`.
- `/speech/client/v1/capture-worklet.js` is the same-origin capture worklet.

Consumers load those versioned routes through the reverse proxy. They do not
vendor, fork, or re-bundle a copy (see `rules/client-assets.md`).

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

- If Opus capture is unsupported, STT and interruption are disabled with
  `opus_capture_unsupported` notices.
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
  interrupt: { profile: "interrupt", duringTts: true, onPhrase },
  tts: { enabled: true, interrupt: true, onError },
  onNotice(notice) {},
});

const status = await controller.start();
await controller.speak("Answer text.");
controller.stopSpeaking();
controller.stop();
```

- `stt`, `interrupt`, and `tts` are independent. An omitted block is disabled;
  a present block is enabled unless `enabled: false`. Unknown top-level keys
  are rejected, so a stale `kws` block fails loudly instead of silently
  disabling interruption.
- `start()` fetches capabilities with `POST capabilityUrl`, `credentials:
  "same-origin"`, and `cache: "no-store"`. The response is validated strictly;
  malformed or inconsistent responses fail closed.
- `onPartial` and `onFinal` receive raw `speech.v1` text unchanged.
- `onPhrase` receives `{ profile, id, phrase }` from a confirmed
  `speech_interrupt` detection.
- `speak(text, { signal })` streams framed Opus from `/speech/synthesis` and
  resolves only after the `0x02` complete frame and playback drain. A `0x03`
  error frame, truncated stream, or decode/playback failure rejects. On
  failure `tts.onError` is called. Calling `speak` while another request is
  active interrupts the previous one.
- `stopSpeaking()` stops playback, aborts synthesis, and returns recognition to
  STT. `stop()` aborts capture, the recognition WebSocket, and synthesis; it
  does not clear application text.
- `status()` returns `{ started, stt, interrupt, tts, speech, mode, speaking,
  aec, notices }`.

`capabilityUrl` responses must match the `speech.v1` capability shape:
`{ stt, interrupt, tts, modes }` with `expiresAt` in Unix seconds.
`interrupt.profile`, if configured, must equal the minted `phraseProfile`;
otherwise interruption is disabled with a `phrase_profile_mismatch` notice.

## Recognition behavior

- Capture requests `getUserMedia` with `echoCancellation: true`,
  `noiseSuppression: true`, `autoGainControl: true`, and `channelCount: 1`.
- The WebSocket carries `speech.v1` and one or two `bearer.` subprotocols.
  `start` includes `phraseProfile` whenever a `speech_interrupt` capability is
  presented, even when the initial mode is STT.
- While TTS plays, the client switches to `interrupt` and suppresses STT when
  interruption and AEC are available. Confirmed phrase events can interrupt
  playback when `tts.interrupt` is enabled; the client stops playback and
  aborts synthesis before invoking `onPhrase`. After drain it returns to STT.
- Echo cancellation is the only echo defense. Confirmed phrase events are
  never filtered by the text being spoken, so a spoken `stop` or `cancel`
  interrupts playback even when the reply contains the same word.
- If `getSettings().echoCancellation` is not `true`, interruption is disabled
  with an `aec_unavailable` notice and recognition is half-duplex: capture
  frames and callbacks are suppressed while TTS plays.
- The client pings every 5 seconds, reconnects after two missed pongs, and
  fetches fresh capabilities on reconnect. The short cadence keeps recognition
  sockets alive through Cloudflare WARP proxy mode's roughly 10-second idle
  timeout. It retries `tts_busy` responses with bounded backoff. No transcript,
  synthesis text, or audio is persisted or logged.

## Notice codes

`onNotice` receives `{ code, feature, message }` (recognition server errors also
include `serverCode`). Feature values are `stt`, `interrupt`, `tts`,
`recognition`, or `speech`.

- `opus_capture_unsupported`, `opus_playback_unsupported`
- `capability_missing`, `phrase_profile_mismatch`
- `microphone_unavailable`, `capture_unavailable`, `capture_failed`,
  `capture_ended`
- `aec_unavailable`
- `recognition_disconnected`, `recognition_reconnected`, `recognition_error`

## Tests

Run the pure-helper and static-policy tests from the repository root:

```sh
node --test web-deploy-env/speech-server/clientassets/speech-client.test.js
```

The Go HTTP tests cover embedding, MIME types, immutable caching, and the
public route under `internal/httpapi/client_assets_test.go`.
