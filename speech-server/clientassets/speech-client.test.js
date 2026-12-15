'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

const SpeechClient = require('./speech-client.js');
const helpers = SpeechClient.__test;

function validCapabilities() {
  return {
    stt: { token: 'stt-token', expiresAt: 1760000000, maxSessionSeconds: 600 },
    interrupt: {
      token: 'interrupt-token',
      expiresAt: 1760000000,
      phraseProfile: 'interrupt',
      maxSessionSeconds: 600
    },
    tts: { token: 'tts-token', expiresAt: 1760000000, maxChars: 1000, maxRequests: 100 },
    modes: ['stt', 'interrupt']
  };
}

function frame(kind, payload) {
  const body = payload || new Uint8Array(0);
  const out = new Uint8Array(4 + body.length);
  out[0] = kind;
  out[1] = (body.length >> 16) & 0xff;
  out[2] = (body.length >> 8) & 0xff;
  out[3] = body.length & 0xff;
  out.set(body, 4);
  return out;
}

function concat(parts) {
  const total = parts.reduce((sum, part) => sum + part.length, 0);
  const out = new Uint8Array(total);
  let offset = 0;
  for (const part of parts) {
    out.set(part, offset);
    offset += part.length;
  }
  return out;
}

test('normalizeConfig requires a capabilityUrl and validates callbacks', () => {
  assert.throws(() => helpers.normalizeConfig({}), /capabilityUrl/);
  assert.throws(
    () => helpers.normalizeConfig({ capabilityUrl: '/api/speech/capability', stt: { onFinal: 'nope' } }),
    /onFinal/
  );
  assert.throws(
    () => helpers.normalizeConfig({ capabilityUrl: '/api/speech/capability', interrupt: { profile: 'Bad Profile' } }),
    /profile/
  );
  // The pre-cutover client config key must fail loudly instead of silently
  // disabling interruption.
  assert.throws(
    () => helpers.normalizeConfig({ capabilityUrl: '/api/speech/capability', kws: { profile: 'interrupt' } }),
    /unknown field/
  );
  const config = helpers.normalizeConfig({
    capabilityUrl: '/api/speech/capability',
    capabilityHeaders: { 'X-CSRF-Token': 'csrf' },
    stt: { enabled: true },
    interrupt: { profile: 'interrupt' },
    tts: { enabled: true }
  });
  assert.equal(config.stt.enabled, true);
  assert.equal(config.interrupt.enabled, true);
  assert.equal(config.interrupt.duringTts, true);
  assert.equal(config.tts.interrupt, true);
  assert.equal(config.capabilityHeaders['X-CSRF-Token'], 'csrf');
});

test('parseCapabilityResponse accepts the contract and read-aloud TTS-only shape', () => {
  const parsed = helpers.parseCapabilityResponse(validCapabilities());
  assert.deepEqual(parsed.modes, ['stt', 'interrupt']);
  assert.equal(parsed.interrupt.phraseProfile, 'interrupt');
  assert.equal(parsed.tts.maxChars, 1000);

  const ttsOnly = helpers.parseCapabilityResponse({
    tts: { token: 'tts', expiresAt: 1760000000, maxChars: 1000, maxRequests: 100 },
    modes: []
  });
  assert.equal(ttsOnly.stt, undefined);
  assert.deepEqual(ttsOnly.modes, []);
  assert.equal(ttsOnly.tts.token, 'tts');
});

test('parseCapabilityResponse fails closed on malformed or inconsistent responses', () => {
  const cases = [
    null,
    [],
    {},
    { modes: ['stt', 'interrupt'] },
    { stt: { token: 't', expiresAt: 1, maxSessionSeconds: 1 }, modes: [] },
    { modes: ['stt'] },
    { ...validCapabilities(), extra: true },
    { ...validCapabilities(), tts: { token: 't', expiresAt: 1, maxChars: 0, maxRequests: 1 } },
    { ...validCapabilities(), interrupt: { token: 't', expiresAt: 1, phraseProfile: 'BAD', maxSessionSeconds: 1 } },
    { ...validCapabilities(), modes: ['stt', 'stt', 'interrupt'] },
    { tts: { token: 't', expiresAt: 1, maxChars: 1, maxRequests: 1 }, modes: ['interrupt'] }
  ];
  for (const value of cases) {
    assert.throws(() => helpers.parseCapabilityResponse(value), (error) => {
      assert.equal(error.code, 'invalid_capability_response');
      return true;
    });
  }
});

test('decideFeatureSupport disables only the features lacking Opus support', () => {
  const all = { stt: true, interrupt: true, tts: true };
  const captureOnly = helpers.decideFeatureSupport(all, { capture: true, playback: false });
  assert.deepEqual({ stt: captureOnly.stt, interrupt: captureOnly.interrupt, tts: captureOnly.tts }, { stt: true, interrupt: true, tts: false });
  assert.equal(captureOnly.notices.length, 1);
  assert.equal(captureOnly.notices[0].code, 'opus_playback_unsupported');
  assert.equal(captureOnly.notices[0].feature, 'tts');

  const playbackOnly = helpers.decideFeatureSupport(all, { capture: false, playback: true });
  assert.deepEqual({ stt: playbackOnly.stt, interrupt: playbackOnly.interrupt, tts: playbackOnly.tts }, { stt: false, interrupt: false, tts: true });
  assert.deepEqual(playbackOnly.notices.map((n) => n.code), ['opus_capture_unsupported', 'opus_capture_unsupported']);
  assert.deepEqual(playbackOnly.notices.map((n) => n.feature), ['stt', 'interrupt']);

  const none = helpers.decideFeatureSupport(all, { capture: false, playback: false });
  assert.deepEqual({ stt: none.stt, interrupt: none.interrupt, tts: none.tts }, { stt: false, interrupt: false, tts: false });
  assert.equal(none.notices.length, 3);
});

test('applyCapabilities intersects configuration, minted capabilities, and profile', () => {
  const config = helpers.normalizeConfig({
    capabilityUrl: '/api/speech/capability',
    stt: {},
    interrupt: { profile: 'interrupt' },
    tts: {}
  });
  const parsed = helpers.parseCapabilityResponse(validCapabilities());
  const applied = helpers.applyCapabilities({ stt: true, interrupt: true, tts: true }, config, parsed);
  assert.equal(applied.stt, true);
  assert.equal(applied.interrupt, true);
  assert.equal(applied.tts, true);
  assert.equal(applied.phraseProfile, 'interrupt');
  assert.equal(applied.notices.length, 0);

  const wrongProfile = helpers.normalizeConfig({
    capabilityUrl: '/api/speech/capability',
    stt: {},
    interrupt: { profile: 'media' }
  });
  const mismatched = helpers.applyCapabilities({ stt: true, interrupt: true, tts: false }, wrongProfile, parsed);
  assert.equal(mismatched.interrupt, false);
  assert.equal(mismatched.notices[0].code, 'phrase_profile_mismatch');

  const missing = helpers.applyCapabilities({ stt: true, interrupt: true, tts: true }, config, { modes: [] });
  assert.deepEqual(missing.notices.map((n) => n.code), ['capability_missing', 'capability_missing', 'capability_missing']);
  assert.equal(missing.stt || missing.interrupt || missing.tts, false);
});

test('buildRecognitionUrl maps same-origin http(s) to ws(s)', () => {
  assert.equal(helpers.buildRecognitionUrl('https://dev.example/terminal'), 'wss://dev.example/speech/recognition');
  assert.equal(helpers.buildRecognitionUrl('http://localhost:8080/x'), 'ws://localhost:8080/speech/recognition');
  assert.throws(() => helpers.buildRecognitionUrl('file:///tmp/x'), /http or https/);
  assert.throws(() => helpers.buildRecognitionUrl(''), /page URL/);
});

test('resolveWorkletUrl keeps the client cache-busting version', () => {
  assert.equal(
    helpers.resolveWorkletUrl(
      '',
      'https://dev.example/terminal',
      'https://dev.example/speech/client/v1/speech-client.js?v=abc123'
    ),
    'https://dev.example/speech/client/v1/capture-worklet.js?v=abc123'
  );
  assert.equal(
    helpers.resolveWorkletUrl(
      '',
      'https://dev.example/terminal',
      'https://dev.example/speech/client/v1/speech-client.js'
    ),
    'https://dev.example/speech/client/v1/capture-worklet.js'
  );
  assert.equal(
    helpers.resolveWorkletUrl('/custom/worklet.js', 'https://dev.example/terminal', 'https://dev.example/x.js?v=abc'),
    'https://dev.example/custom/worklet.js'
  );
});

test('synthesis parser handles split and coalesced frames', () => {
  const parser = helpers.createSynthesisParser();
  const audio = new Uint8Array([1, 2, 3]);
  const stream = concat([
    frame(0x01, audio),
    frame(0x01, new Uint8Array([4])),
    frame(0x02)
  ]);
  const first = parser.push(stream.subarray(0, 7));
  assert.equal(first.length, 1);
  assert.equal(first[0].type, 'audio');
  assert.deepEqual(Array.from(first[0].payload), [1, 2, 3]);
  const rest = parser.push(stream.subarray(7));
  assert.deepEqual(rest.map((f) => f.type), ['audio', 'complete']);
  parser.finish();
});

test('synthesis parser rejects truncation, bad frames, and trailing data', () => {
  const truncated = helpers.createSynthesisParser();
  truncated.push(frame(0x01, new Uint8Array([7])).subarray(0, 3));
  assert.throws(() => truncated.finish(), (error) => error.code === 'truncated_stream');

  const noComplete = helpers.createSynthesisParser();
  noComplete.push(frame(0x01, new Uint8Array([7])));
  assert.throws(() => noComplete.finish(), (error) => error.code === 'truncated_stream');

  const unknown = helpers.createSynthesisParser();
  assert.throws(() => unknown.push(frame(0x09)), (error) => error.code === 'invalid_synthesis_frame');

  const completePayload = helpers.createSynthesisParser();
  assert.throws(() => completePayload.push(frame(0x02, new Uint8Array([1]))), (error) => error.code === 'invalid_synthesis_frame');

  const emptyAudio = helpers.createSynthesisParser();
  assert.throws(() => emptyAudio.push(frame(0x01)), (error) => error.code === 'invalid_synthesis_frame');

  const trailing = helpers.createSynthesisParser();
  assert.throws(
    () => trailing.push(concat([frame(0x02), frame(0x01, new Uint8Array([1]))])),
    (error) => error.code === 'invalid_synthesis_frame'
  );
});

test('error frames surface their stable code', () => {
  const parser = helpers.createSynthesisParser();
  const frames = parser.push(frame(0x03, new TextEncoder().encode('{"error":"synthesis_failed"}')));
  assert.equal(frames[0].type, 'error');
  assert.equal(JSON.parse(new TextDecoder().decode(frames[0].payload)).error, 'synthesis_failed');
});

test('phrase events are not filtered by the text being spoken', async () => {
  const phrases = [];
  const env = installFakeEnvironment({
    fetch: async (call) => {
      if (call === 1) {
        const caps = validCapabilities();
        const farFuture = Math.floor(Date.now() / 1000) + 3600;
        caps.stt.expiresAt = farFuture;
        caps.interrupt.expiresAt = farFuture;
        caps.tts.expiresAt = farFuture;
        return { ok: true, status: 200, json: async () => caps };
      }
      const stream = concat([frame(0x01, new Uint8Array([1, 2, 3])), frame(0x02)]);
      let sent = false;
      return {
        ok: true,
        status: 200,
        headers: {
          get(name) {
            if (name === 'Content-Type') return 'application/vnd.speech.opus-frames';
            if (name === 'X-Speech-Sample-Rate') return '48000';
            return null;
          }
        },
        body: {
          getReader() {
            return {
              async read() {
                if (sent) return { done: true };
                sent = true;
                return { done: false, value: stream };
              },
              async cancel() {}
            };
          }
        }
      };
    }
  });
  const controller = SpeechClient.createSpeechController({
    capabilityUrl: '/api/speech/capability',
    stt: { enabled: true },
    interrupt: { profile: 'interrupt', onPhrase: (phrase) => phrases.push(phrase) },
    tts: { enabled: true, interrupt: true }
  });
  try {
    const started = controller.start();
    await env.settle();
    const socket = env.websockets[0];
    socket.emitOpen();
    socket.emitMessage({ type: 'ready', mode: 'stt' });
    assert.equal((await started).started, true);

    const speaking = controller.speak('Please stop the music.');
    speaking.catch(() => {});
    await env.settle();
    socket.emitMessage({ type: 'ready', mode: 'interrupt' });
    await env.settle();

    socket.emitMessage({ type: 'phrase', profile: 'interrupt', id: 'stop', phrase: 'stop' });
    await env.settle();

    assert.deepEqual(phrases, [{ profile: 'interrupt', id: 'stop', phrase: 'stop' }]);
    await assert.rejects(speaking, (error) => error.code === 'interrupted');
  } finally {
    controller.stop();
    env.restore();
  }
});

function loadWorklet(sampleRate) {
  const frames = [];
  let Processor = null;
  const sandbox = {
    sampleRate,
    AudioWorkletProcessor: class {
      constructor() {
        this.port = { postMessage: (frame) => frames.push(frame) };
      }
    },
    registerProcessor: (name, processor) => {
      assert.equal(name, 'speech-capture');
      Processor = processor;
    }
  };
  vm.runInNewContext(fs.readFileSync(path.join(__dirname, 'capture-worklet.js'), 'utf8'), sandbox);
  assert.ok(Processor);
  return {
    frames,
    processor: new Processor({ processorOptions: { frameSamples: 960, targetRate: 48000 } })
  };
}

test('capture worklet frames 960 samples at 48 kHz from native and 44.1 kHz input', () => {
  for (const sampleRate of [48000, 44100]) {
    const { frames, processor } = loadWorklet(sampleRate);
    const input = new Float32Array(128).fill(0.5);
    let fed = 0;
    while (fed < sampleRate) {
      processor.process([[input]]);
      fed += input.length;
    }
    assert.ok(frames.length > 0, `no frames at ${sampleRate}`);
    assert.equal(frames[0].length, 960);
    assert.equal(frames[0][0], 0.5);
    const emitted = frames.length * 960 + processor.filled;
    assert.ok(
      Math.abs(emitted - 48000) < 200,
      `emitted ${emitted} samples for one second at ${sampleRate}`
    );
  }
});

test('client uses one Opus codec and no browser speech fallback', () => {
  const clientSource = fs.readFileSync(path.join(__dirname, 'speech-client.js'), 'utf8');
  const workletSource = fs.readFileSync(path.join(__dirname, 'capture-worklet.js'), 'utf8');
  for (const source of [clientSource, workletSource]) {
    assert.doesNotMatch(source, /SpeechRecognition/);
    assert.doesNotMatch(source, /speechSynthesis/);
    assert.doesNotMatch(source, /codec\s*:\s*['"]pcm16['"]/i);
    assert.doesNotMatch(source, /sampleRate\s*:\s*16000/);
  }
  assert.match(clientSource, /codec: 'opus'/);
  assert.match(clientSource, /AudioEncoder/);
  assert.match(clientSource, /AudioDecoder/);
  assert.match(clientSource, /\/speech\/client\/v1\//);
  assert.match(workletSource, /registerProcessor\('speech-capture'/);
  assert.deepEqual(helpers.captureEncoderConfig().opus, { frameDuration: 20000 });
  assert.deepEqual(helpers.decoderConfig(), { codec: 'opus', sampleRate: 48000, numberOfChannels: 1 });
});

test('unsupported Opus disables all speech with notices and no fallback', async () => {
  const notices = [];
  const controller = SpeechClient.createSpeechController({
    capabilityUrl: '/api/speech/capability',
    stt: { enabled: true },
    interrupt: { profile: 'interrupt' },
    tts: { enabled: true },
    onNotice: (notice) => notices.push(notice)
  });
  const status = await controller.start();
  assert.equal(status.started, false);
  assert.equal(status.speech, false);
  assert.equal(status.stt, false);
  assert.equal(status.interrupt, false);
  assert.equal(status.tts, false);
  assert.deepEqual(notices.map((n) => n.code).sort(), [
    'opus_capture_unsupported',
    'opus_capture_unsupported',
    'opus_playback_unsupported'
  ]);
  controller.stop();
});

test('stop during start lets the next start use a fresh attempt', async () => {
  const globalObject = globalThis;
  const names = ['AudioContext', 'AudioEncoder', 'AudioData', 'AudioWorkletNode', 'navigator'];
  const saved = {};
  for (const name of names) {
    saved[name] = Object.getOwnPropertyDescriptor(globalObject, name);
  }
  const gates = [];
  globalObject.AudioContext = function () {};
  globalObject.AudioData = function () {};
  globalObject.AudioWorkletNode = function () {};
  globalObject.AudioEncoder = function () {};
  globalObject.AudioEncoder.isConfigSupported = () => {
    const gate = {};
    gate.promise = new Promise((resolve, reject) => {
      gate.resolve = resolve;
      gate.reject = reject;
    });
    gates.push(gate);
    return gate.promise;
  };
  Object.defineProperty(globalObject, 'navigator', {
    value: { mediaDevices: { getUserMedia() {} } },
    configurable: true,
    writable: true
  });

  const controller = SpeechClient.createSpeechController({
    capabilityUrl: '/api/speech/capability',
    stt: { enabled: true }
  });
  try {
    const first = controller.start();
    controller.stop();
    const second = controller.start();
    assert.notEqual(first, second, 'stop must not leave the aborted start reused');
    assert.equal(gates.length, 2);

    gates[1].resolve({ supported: false });
    const status = await second;
    assert.equal(status.speech, false);

    gates[0].resolve({ supported: false });
    await assert.rejects(first, (error) => error.code === 'aborted');
  } finally {
    controller.stop();
    for (const name of names) {
      const descriptor = saved[name];
      if (descriptor) {
        Object.defineProperty(globalObject, name, descriptor);
      } else {
        delete globalObject[name];
      }
    }
  }
});

test('stop and restart ignore late events from the previous connection and capture', async () => {
  const env = installFakeEnvironment();
  const notices = [];
  const finals = [];
  const phrases = [];
  const controller = SpeechClient.createSpeechController({
    capabilityUrl: '/api/speech/capability',
    stt: { enabled: true, onFinal: (text) => finals.push(text) },
    interrupt: { profile: 'interrupt', onPhrase: (phrase) => phrases.push(phrase) },
    onNotice: (notice) => notices.push(notice)
  });
  try {
    let started = controller.start();
    await env.settle();
    assert.equal(env.websockets.length, 1);
    const oldSocket = env.websockets[0];
    const oldMessage = oldSocket.handlers.message;
    const oldClose = oldSocket.handlers.close;
    const oldEncoder = env.encoders[0];
    const oldTrack = env.tracks[0];
    const oldEnded = oldTrack.handlers.ended[0];
    oldSocket.emitOpen();
    oldSocket.emitMessage({ type: 'ready', mode: 'stt' });
    assert.equal((await started).started, true);
    assert.equal(typeof oldMessage, 'function');
    assert.equal(typeof oldClose, 'function');
    assert.equal(typeof oldEnded, 'function');

    controller.stop();
    started = controller.start();
    await env.settle();
    assert.equal(env.websockets.length, 2);
    const newSocket = env.websockets[1];
    newSocket.emitOpen();
    newSocket.emitMessage({ type: 'ready', mode: 'stt' });
    assert.equal((await started).started, true);
    const binaryBefore = newSocket.sent.filter((data) => data instanceof Uint8Array).length;

    // Each callback below belongs to the stopped lifecycle. A late delivery
    // must not fire callbacks, halt the new capture, or send old audio.
    oldMessage({ data: JSON.stringify({ type: 'final', text: 'stale final' }) });
    oldMessage({ data: JSON.stringify({ type: 'phrase', profile: 'interrupt', id: 'stop' }) });
    oldClose({});
    oldEnded();
    oldEncoder.handlers.output({
      byteLength: 5,
      duration: 20000,
      copyTo(target) {
        target.set([1, 2, 3, 4, 5]);
      }
    });

    assert.deepEqual(finals, []);
    assert.deepEqual(phrases, []);
    assert.equal(newSocket.sent.filter((data) => data instanceof Uint8Array).length, binaryBefore);
    assert.equal(notices.some((notice) => notice.code === 'capture_ended'), false);
    assert.equal(controller.status().started, true);
    assert.equal(controller.status().stt, true);
    assert.equal(env.pending(500), 0);
  } finally {
    controller.stop();
    env.restore();
  }
});

test('a reconnect started before stop cannot mutate the next session', async () => {
  const capabilityResponse = () => ({
    ok: true,
    status: 200,
    json: async () => validCapabilities()
  });
  let reconnectResolve = null;
  let fetchCalls = 0;
  const env = installFakeEnvironment({
    fetch: () => {
      fetchCalls += 1;
      if (fetchCalls === 2) {
        return new Promise((resolve) => {
          reconnectResolve = () => resolve(capabilityResponse());
        });
      }
      return Promise.resolve(capabilityResponse());
    }
  });
  const notices = [];
  const controller = SpeechClient.createSpeechController({
    capabilityUrl: '/api/speech/capability',
    stt: { enabled: true },
    onNotice: (notice) => notices.push(notice)
  });
  try {
    let started = controller.start();
    await env.settle();
    const oldSocket = env.websockets[0];
    oldSocket.emitOpen();
    oldSocket.emitMessage({ type: 'ready', mode: 'stt' });
    assert.equal((await started).started, true);

    oldSocket.emitClose();
    assert.equal(env.pending(500), 1);
    env.flush(500);
    await env.settle();
    assert.equal(fetchCalls, 2);
    assert.equal(typeof reconnectResolve, 'function');

    controller.stop();
    started = controller.start();
    await env.settle();
    assert.equal(env.websockets.length, 2);
    const newSocket = env.websockets[1];
    newSocket.emitOpen();
    newSocket.emitMessage({ type: 'ready', mode: 'stt' });
    assert.equal((await started).started, true);

    reconnectResolve();
    await env.settle();
    assert.equal(env.websockets.length, 2, 'the stale reconnect must not open another socket');
    assert.equal(controller.status().started, true);
    assert.equal(controller.status().stt, true);
    assert.equal(controller.status().mode, 'stt');
    assert.equal(notices.some((notice) => notice.code === 'recognition_reconnected'), false);
    assert.equal(env.pending(500), 0);
  } finally {
    controller.stop();
    env.restore();
  }
});

function installFakeEnvironment(options) {
  const settings = options || {};
  const globalObject = globalThis;
  const names = [
    'AudioContext',
    'AudioEncoder',
    'AudioDecoder',
    'AudioData',
    'EncodedAudioChunk',
    'AudioWorkletNode',
    'WebSocket',
    'fetch',
    'setTimeout',
    'clearTimeout',
    'location',
    'navigator'
  ];
  const saved = {};
  for (const name of names) {
    saved[name] = Object.getOwnPropertyDescriptor(globalObject, name);
  }
  const originalSetImmediate = globalObject.setImmediate;
  const timers = new Map();
  let timerId = 0;
  const websockets = [];
  const encoders = [];
  const tracks = [];
  let fetchCalls = 0;

  class FakeWebSocket {
    constructor(url, protocols) {
      this.url = url;
      this.protocols = protocols;
      this.readyState = 0;
      this.protocol = '';
      this.binaryType = '';
      this.sent = [];
      this.handlers = { open: null, message: null, error: null, close: null };
      websockets.push(this);
    }
    set onopen(handler) { this.handlers.open = handler; }
    get onopen() { return this.handlers.open; }
    set onmessage(handler) { this.handlers.message = handler; }
    get onmessage() { return this.handlers.message; }
    set onerror(handler) { this.handlers.error = handler; }
    get onerror() { return this.handlers.error; }
    set onclose(handler) { this.handlers.close = handler; }
    get onclose() { return this.handlers.close; }
    send(data) { this.sent.push(data); }
    close() {
      this.readyState = 3;
      if (this.handlers.close) {
        this.handlers.close({});
      }
    }
    emitOpen() {
      this.readyState = 1;
      this.protocol = 'speech.v1';
      if (this.handlers.open) {
        this.handlers.open();
      }
    }
    emitMessage(message) {
      if (this.handlers.message) {
        this.handlers.message({ data: JSON.stringify(message) });
      }
    }
    emitClose() {
      if (this.handlers.close) {
        this.handlers.close({});
      }
    }
  }

  class FakeAudioEncoder {
    static isConfigSupported() {
      return Promise.resolve({ supported: true });
    }
    constructor(handlers) {
      this.handlers = handlers || {};
      this.state = 'unconfigured';
      this.encodeQueueSize = 0;
      encoders.push(this);
    }
    configure() {
      this.state = 'configured';
    }
    encode() {}
    close() {
      this.state = 'closed';
    }
  }

  function FakeAudioContext() {
    this.state = 'running';
    this.currentTime = 0;
    this.sampleRate = 48000;
    this.destination = {};
    this.audioWorklet = { addModule: () => Promise.resolve() };
    this.resume = () => Promise.resolve();
    this.close = () => { this.state = 'closed'; };
    this.createMediaStreamSource = () => ({ connect() {}, disconnect() {} });
    this.createGain = () => ({ gain: { value: 1 }, connect() {}, disconnect() {} });
    this.createBuffer = (channels, length) => ({
      getChannelData: () => new Float32Array(length)
    });
    this.createBufferSource = () => ({
      buffer: null,
      onended: null,
      connect() {},
      disconnect() {},
      start() {},
      stop() {}
    });
  }

  function FakeAudioWorkletNode() {
    this.port = { onmessage: null };
    this.connect = () => {};
    this.disconnect = () => {};
  }

  function FakeAudioData() {}

  class FakeEncodedAudioChunk {
    constructor(init) {
      this.type = init.type;
      this.timestamp = init.timestamp;
      this.duration = init.duration;
      this.data = init.data;
    }
  }

  class FakeAudioDecoder {
    static isConfigSupported() {
      return Promise.resolve({ supported: true });
    }
    constructor(handlers) {
      this.handlers = handlers || {};
      this.state = 'unconfigured';
    }
    configure() {
      this.state = 'configured';
    }
    decode() {
      if (this.handlers.output) {
        this.handlers.output({
          numberOfChannels: 1,
          numberOfFrames: 960,
          copyTo(target) { target.fill(0.1); },
          close() {}
        });
      }
    }
    async flush() {}
    close() {
      this.state = 'closed';
    }
  }

  function makeTrack() {
    const track = {
      handlers: {},
      getSettings: () => ({ echoCancellation: true }),
      addEventListener(type, handler) {
        (track.handlers[type] = track.handlers[type] || []).push(handler);
      },
      stop() {
        track.stopped = true;
      }
    };
    tracks.push(track);
    return track;
  }

  function fakeFetch() {
    fetchCalls += 1;
    const implementation = settings.fetch || (() => Promise.resolve({
      ok: true,
      status: 200,
      json: async () => validCapabilities()
    }));
    return implementation(fetchCalls);
  }

  globalObject.AudioContext = FakeAudioContext;
  globalObject.AudioEncoder = FakeAudioEncoder;
  globalObject.AudioDecoder = FakeAudioDecoder;
  globalObject.AudioData = FakeAudioData;
  globalObject.EncodedAudioChunk = FakeEncodedAudioChunk;
  globalObject.AudioWorkletNode = FakeAudioWorkletNode;
  globalObject.WebSocket = FakeWebSocket;
  globalObject.fetch = fakeFetch;
  globalObject.setTimeout = (callback, delay) => {
    timerId += 1;
    timers.set(timerId, { callback, delay });
    return timerId;
  };
  globalObject.clearTimeout = (id) => {
    timers.delete(id);
  };
  Object.defineProperty(globalObject, 'location', {
    value: { href: 'https://dev.example/terminal' },
    configurable: true,
    writable: true
  });
  Object.defineProperty(globalObject, 'navigator', {
    value: { mediaDevices: { getUserMedia: async () => {
      const track = makeTrack();
      return {
        getTracks: () => [track],
        getAudioTracks: () => [track]
      };
    } } },
    configurable: true,
    writable: true
  });

  return {
    websockets,
    encoders,
    tracks,
    get fetchCalls() { return fetchCalls; },
    settle() {
      return new Promise((resolve) => originalSetImmediate(resolve));
    },
    pending(delay) {
      return [...timers.values()].filter((timer) => timer.delay === delay).length;
    },
    flush(delay) {
      for (const [id, timer] of [...timers]) {
        if (timer.delay !== delay) {
          continue;
        }
        timers.delete(id);
        timer.callback();
      }
    },
    restore() {
      timers.clear();
      for (const name of names) {
        const descriptor = saved[name];
        if (descriptor) {
          Object.defineProperty(globalObject, name, descriptor);
        } else {
          delete globalObject[name];
        }
      }
    }
  };
}
