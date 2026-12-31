# Browser Client Assets

Which services in this toolkit ship browser JavaScript, and the test to apply
before adding more. The general ownership, security, and serving rules are
owned by `agent-dev-env/rules/go.md` §6; this document records the
per-service decision and does not restate those rules.

## Decision

| Service | Browser client | Reason |
|---|---|---|
| speech | Yes | The browser must speak the stateful `speech.v1` protocol: a binary WebSocket, framed Opus over HTTP streaming, WebCodecs, and an AudioWorklet. No maintained ecosystem client covers it, and every consumer would otherwise reimplement capture, playback, reconnect, and capability handling. |
| media | No | Browser delivery is native `<img>`, `<video>`, and `<audio>` against manifest URLs and capability URLs. Resumable uploads use the app-owned first-party chunk uploader over the documented create/chunk/status/complete/delete API; capability minting belongs to the app BFF; the management API is backend-only. |
| auth | No | Auth is a backend-only identity service. Browsers never call it: the app's BFF owns the session cookie, login, logout, and capability minting. Server consumers use the Go client in `go-authkit`. |
| message | No | Message is a backend-only JSON API for inbox/outbox, opaque envelopes, durable groups/threads, notification preferences, and admin settings. It holds no content key, has no browser-native protocol to own, and the parent app owns the browser E2EE/managed codecs; the parent app provides `/messages` and `/admin/messages` and calls the service server-side with short-lived capabilities or the service token. |

The speech client is embedded in the speech binary and served same-origin from
`/speech/client/v1/`. Its source, caching contract, and codec policy are in
[`services/speech-server/clientassets/README.md`](../services/speech-server/clientassets/README.md).
Route exposure for every service is owned by the
[Service Exposure Model](service-exposure.md).

## The test for a new browser client

Ask: **would every browser consumer have to reimplement a service-specific
wire protocol, with no maintained library to use instead?**

- If yes, a narrow service-owned client may be justified - one surface, no
  routing or client-side domain state, and never authorization, validation, or
  secret handling in the browser.
- If the need is a REST call, use the HTTP contract.
- If it is media playback, use the native media element.
- If it is a standard protocol, use the official client; for the media
  chunk upload contract the parent app owns the first-party uploader because
  no external client implements the capability-binding and async-finish
  contract.
- If it is application UI - routing, components, or domain state - build it in
  TypeScript in the application.
- If it is server-to-server, publish a Go client (auth consumers use
  `go-authkit`).

A service that does ship one follows `go.md` §6: the owning service
embeds it, serves it same-origin from a versioned public route, and consumers
load that route rather than vendoring a copy.
