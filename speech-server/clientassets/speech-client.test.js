'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

const SpeechClient = require('./speech-client.js');
const helpers = SpeechClient.__test;

const FUTURE = 4102444800;

function sttCapability(token) {
  return { token: token || 'stt-token', expiresAt: FUTURE, maxSessionSeconds: 600 };
}

function phraseCapability(token, profile) {
  return { token, expiresAt: FUTURE, phraseProfile: profile, maxSessionSeconds: 600 };
}

function ttsCapability(token) {
  return { token: token || 'tts-token', expiresAt: FUTURE, maxChars: 1000, maxRequests: 100 };
}

function makeCapabilities(options) {
  const o = options || {};
  const result = { modes: [] };
  if (o.stt !== false) {
    result.stt = Object.assign(sttCapability(o.sttToken), o.sttOptions || {});
    result.modes.push('stt');
  }
  if (o.interrupt !== false) {
    result.interrupt = Object.assign(
      phraseCapability(o.interruptToken || 'interrupt-token', o.interruptProfile || 'interrupt'),
      o.interruptOptions || {}
    );
    result.modes.push('interrupt');
  }
  if (o.phrases) {
    result.phrases = Object.assign(
      phraseCapability(o.phrasesToken || 'phrases-token', o.phrasesProfile || 'commands'),
      o.phrasesOptions || {}
    );
    result.modes.push('phrases');
  }
  if (o.tts !== false) {
    result.tts = Object.assign(ttsCapability(o.ttsToken), o.ttsOptions || {});
  }
  return result;
}

function validCapabilities() {
  return makeCapabilities();
}

function jsonResponse(payload) {
  return {
    ok: true,
    status: 200,
    json: async () => payload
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

function synthesisResponse(withAudio) {
  const stream = withAudio
    ? concat([frame(0x01, new Uint8Array([1, 2, 3])), frame(0x02)])
    : frame(0x02);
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

function sentControls(socket) {
  return socket.sent
    .filter((data) => typeof data === 'string')
    .map((data) => JSON.parse(data));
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
  assert.throws(
    () => helpers.normalizeConfig({ capabilityUrl: '/api/speech/capability', kws: { profile: 'interrupt' } }),
    /unknown field/
  );

  // The new phrases block is strict: profile is required while enabled, there
  // is no default, and nested fields are validated.
  assert.throws(
    () => helpers.normalizeConfig({ capabilityUrl: '/api/speech/capability', phrases: {} }),
    (error) => error.code === 'invalid_config' && /required/.test(error.message)
  );
  assert.throws(
    () => helpers.normalizeConfig({ capabilityUrl: '/api/speech/capability', phrases: { profile: 'Bad Profile' } }),
    (error) => error.code === 'invalid_config' && /invalid/.test(error.message)
  );
  assert.throws(
    () => helpers.normalizeConfig({ capabilityUrl: '/api/speech/capability', phrases: { profile: '' } }),
    (error) => error.code === 'invalid_config'
  );
  assert.throws(
    () => helpers.normalizeConfig({ capabilityUrl: '/api/speech/capability', phrases: { profile: 'commands', extra: true } }),
    (error) => error.code === 'invalid_config' && /unknown field/.test(error.message)
  );
  assert.throws(
    () => helpers.normalizeConfig({ capabilityUrl: '/api/speech/capability', phrases: { profile: 'commands', onPhrase: 'no' } }),
    (error) => error.code === 'invalid_config'
  );
  assert.throws(
    () => helpers.normalizeConfig({ capabilityUrl: '/api/speech/capability', phrases: { profile: 'commands', enabled: true, onPhrase() {} } , stt: { onPartial: 1 } }),
    (error) => error.code === 'invalid_config'
  );

  const config = helpers.normalizeConfig({
    capabilityUrl: '/api/speech/capability',
    capabilityHeaders: { 'X-CSRF-Token': 'csrf' },
    stt: { enabled: true },
    interrupt: { profile: 'interrupt' },
    phrases: { profile: 'commands', onPhrase() {} },
    tts: { enabled: true }
  });
  assert.equal(config.stt.enabled, true);
  assert.equal(config.interrupt.enabled, true);
  assert.equal(config.interrupt.duringTts, true);
  assert.equal(config.phrases.enabled, true);
  assert.equal(config.phrases.profile, 'commands');
  assert.equal(config.tts.enabled, true);
  assert.equal(config.tts.interrupt, true);
  assert.equal(config.capabilityHeaders['X-CSRF-Token'], 'csrf');

  const disabled = helpers.normalizeConfig({
    capabilityUrl: '/api/speech/capability',
    phrases: { enabled: false }
  });
  assert.equal(disabled.phrases.enabled, false);
  assert.equal(disabled.phrases.profile, '');
});

test('parseCapabilityResponse accepts the contract and read-aloud TTS-only shape', () => {
  const parsed = helpers.parseCapabilityResponse(validCapabilities());
  assert.deepEqual(parsed.modes, ['stt', 'interrupt']);
  assert.equal(parsed.interrupt.phraseProfile, 'interrupt');
  assert.equal(parsed.tts.maxChars, 1000);
  assert.equal(parsed.phrases, undefined);

  const withPhrases = helpers.parseCapabilityResponse(makeCapabilities({
    phrases: true,
    phrasesProfile: 'commands',
    interruptProfile: 'interrupt'
  }));
  assert.deepEqual(withPhrases.modes, ['stt', 'interrupt', 'phrases']);
  assert.equal(withPhrases.phrases.phraseProfile, 'commands');
  assert.equal(withPhrases.interrupt.phraseProfile, 'interrupt');
  assert.equal(withPhrases.phrases.token, 'phrases-token');

  const ttsOnly = helpers.parseCapabilityResponse({
    tts: { token: 'tts', expiresAt: 1760000000, maxChars: 1000, maxRequests: 100 },
    modes: []
  });
  assert.equal(ttsOnly.stt, undefined);
  assert.deepEqual(ttsOnly.modes, []);
  assert.equal(ttsOnly.tts.token, 'tts');
});

test('parseCapabilityResponse fails closed on malformed or inconsistent responses', () => {
  const withPhrases = () => makeCapabilities({ phrases: true });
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
    { tts: { token: 't', expiresAt: 1, maxChars: 1, maxRequests: 1 }, modes: ['interrupt'] },
    // Phrases field/mode consistency fails in both directions.
    { ...validCapabilities(), phrases: phraseCapability('pt', 'commands') },
    { ...validCapabilities(), modes: ['stt', 'interrupt', 'phrases'] },
    { ...withPhrases(), modes: ['stt', 'interrupt'] },
    { ...withPhrases(), modes: ['stt', 'interrupt', 'phrases', 'phrases'] },
    { ...withPhrases(), phrases: { token: 'pt', expiresAt: FUTURE, phraseProfile: 'BAD', maxSessionSeconds: 600 } },
    { ...withPhrases(), phrases: { token: '', expiresAt: FUTURE, phraseProfile: 'commands', maxSessionSeconds: 600 } },
    { ...withPhrases(), phrases: { token: 'pt', expiresAt: FUTURE, phraseProfile: 'commands', maxSessionSeconds: 600, extra: 1 } }
  ];
  for (const value of cases) {
    assert.throws(() => helpers.parseCapabilityResponse(value), (error) => {
      assert.equal(error.code, 'invalid_capability_response');
      return true;
    });
  }
});

test('decideFeatureSupport disables only the features lacking Opus support', () => {
  const all = { stt: true, phrases: true, interrupt: true, tts: true };
  assert.equal(helpers.hasRecognition({}), false);
  assert.equal(helpers.hasRecognition({ tts: true }), false);
  assert.equal(helpers.hasRecognition({ stt: true }), true);
  assert.equal(helpers.hasRecognition({ phrases: true }), true);
  assert.equal(helpers.hasRecognition({ interrupt: true }), true);

  const captureOnly = helpers.decideFeatureSupport(all, { capture: true, playback: false });
  assert.deepEqual(
    { stt: captureOnly.stt, phrases: captureOnly.phrases, interrupt: captureOnly.interrupt, tts: captureOnly.tts },
    { stt: true, phrases: true, interrupt: true, tts: false }
  );
  assert.equal(captureOnly.notices.length, 1);
  assert.equal(captureOnly.notices[0].code, 'opus_playback_unsupported');
  assert.equal(captureOnly.notices[0].feature, 'tts');

  const playbackOnly = helpers.decideFeatureSupport(all, { capture: false, playback: true });
  assert.deepEqual(
    { stt: playbackOnly.stt, phrases: playbackOnly.phrases, interrupt: playbackOnly.interrupt, tts: playbackOnly.tts },
    { stt: false, phrases: false, interrupt: false, tts: true }
  );
  assert.deepEqual(
    playbackOnly.notices.map((n) => n.code),
    ['opus_capture_unsupported', 'opus_capture_unsupported', 'opus_capture_unsupported']
  );
  assert.deepEqual(playbackOnly.notices.map((n) => n.feature), ['stt', 'phrases', 'interrupt']);

  const none = helpers.decideFeatureSupport(all, { capture: false, playback: false });
  assert.deepEqual(
    { stt: none.stt, phrases: none.phrases, interrupt: none.interrupt, tts: none.tts },
    { stt: false, phrases: false, interrupt: false, tts: false }
  );
  assert.equal(none.notices.length, 4);
});

test('applyCapabilities intersects configuration, minted capabilities, and profiles independently', () => {
  const config = helpers.normalizeConfig({
    capabilityUrl: '/api/speech/capability',
    stt: {},
    interrupt: { profile: 'interrupt' },
    phrases: { profile: 'commands' },
    tts: {}
  });
  const parsed = helpers.parseCapabilityResponse(makeCapabilities({
    phrases: true,
    phrasesProfile: 'commands',
    interruptProfile: 'interrupt'
  }));
  const applied = helpers.applyCapabilities(
    { stt: true, phrases: true, interrupt: true, tts: true },
    config,
    parsed
  );
  assert.equal(applied.stt, true);
  assert.equal(applied.phrases, true);
  assert.equal(applied.interrupt, true);
  assert.equal(applied.tts, true);
  assert.equal(applied.phrasesMismatch, false);
  assert.equal(applied.phrasesCapability.phraseProfile, 'commands');
  assert.equal(applied.interruptCapability.phraseProfile, 'interrupt');
  assert.equal(applied.notices.length, 0);

  // Disabled phrases is never selected even when a capability is present.
  const phrasesDisabled = helpers.applyCapabilities(
    { stt: true, phrases: false, interrupt: false, tts: false },
    config,
    parsed
  );
  assert.equal(phrasesDisabled.phrases, false);
  assert.equal(phrasesDisabled.phrasesCapability, null);
  assert.equal(phrasesDisabled.notices.length, 0);

  // Missing requested phrases capability is a per-feature unavailable notice.
  const missingPhrases = helpers.parseCapabilityResponse(makeCapabilities({
    interrupt: true,
    tts: true
  }));
  const unavailable = helpers.applyCapabilities(
    { stt: true, phrases: true, interrupt: true, tts: true },
    config,
    missingPhrases
  );
  assert.equal(unavailable.phrases, false);
  assert.equal(unavailable.stt, true);
  assert.equal(unavailable.interrupt, true);
  assert.equal(unavailable.tts, true);
  assert.equal(unavailable.notices.length, 1);
  assert.equal(unavailable.notices[0].code, 'phrase_profile_unavailable');
  assert.equal(unavailable.notices[0].feature, 'phrases');

  // A different minted phrases profile does not affect interrupt.
  const otherPhrases = helpers.parseCapabilityResponse(makeCapabilities({
    phrases: true,
    phrasesProfile: 'media',
    interruptProfile: 'interrupt'
  }));
  const mismatched = helpers.applyCapabilities(
    { stt: true, phrases: true, interrupt: true, tts: false },
    config,
    otherPhrases
  );
  assert.equal(mismatched.phrases, false);
  assert.equal(mismatched.phrasesMismatch, true);
  assert.equal(mismatched.interrupt, true);
  assert.equal(mismatched.notices.length, 1);
  assert.equal(mismatched.notices[0].code, 'phrase_profile_mismatch');
  assert.equal(mismatched.notices[0].feature, 'phrases');

  // An interrupt mismatch does not disable phrases.
  const wrongInterruptConfig = helpers.normalizeConfig({
    capabilityUrl: '/api/speech/capability',
    stt: {},
    interrupt: { profile: 'media' },
    phrases: { profile: 'commands' },
    tts: {}
  });
  const interruptMismatched = helpers.applyCapabilities(
    { stt: true, phrases: true, interrupt: true, tts: false },
    wrongInterruptConfig,
    parsed
  );
  assert.equal(interruptMismatched.phrases, true);
  assert.equal(interruptMismatched.interrupt, false);
  assert.equal(interruptMismatched.notices.length, 1);
  assert.equal(interruptMismatched.notices[0].code, 'phrase_profile_mismatch');
  assert.equal(interruptMismatched.notices[0].feature, 'interrupt');

  // Missing everything reports each configured feature independently.
  const missing = helpers.applyCapabilities(
    { stt: true, phrases: true, interrupt: true, tts: true },
    config,
    { modes: [] }
  );
  assert.deepEqual(
    missing.notices.map((n) => n.code),
    ['capability_missing', 'phrase_profile_unavailable', 'capability_missing', 'capability_missing']
  );
  assert.equal(missing.stt || missing.phrases || missing.interrupt || missing.tts, false);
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
    fetch: (call) => {
      if (call === 1) {
        return Promise.resolve(jsonResponse(validCapabilities()));
      }
      return Promise.resolve(synthesisResponse(true));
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
    assert.deepEqual(socket.protocols, ['speech.v1', 'bearer.stt-token', 'bearer.interrupt-token']);
    socket.emitOpen();
    const startControls = sentControls(socket);
    assert.equal(startControls.length, 1);
    assert.equal(startControls[0].type, 'start');
    assert.equal(startControls[0].mode, 'stt');
    assert.equal(Object.prototype.hasOwnProperty.call(startControls[0], 'phraseProfile'), false);
    socket.emitMessage({ type: 'ready', mode: 'stt', modes: ['stt', 'interrupt'] });
    assert.equal((await started).started, true);

    const speaking = controller.speak('Please stop the music.');
    speaking.catch(() => {});
    await env.settle();
    const modeControls = sentControls(socket).filter((control) => control.type === 'mode');
    assert.deepEqual(modeControls, [{ type: 'mode', mode: 'interrupt' }]);
    socket.emitMessage({
      type: 'ready',
      mode: 'interrupt',
      modes: ['stt', 'interrupt'],
      phraseProfile: 'interrupt'
    });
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
    phrases: { profile: 'commands' },
    interrupt: { profile: 'interrupt' },
    tts: { enabled: true },
    onNotice: (notice) => notices.push(notice)
  });
  const status = await controller.start();
  assert.equal(status.started, false);
  assert.equal(status.speech, false);
  assert.equal(status.stt, false);
  assert.equal(status.phrases, false);
  assert.equal(status.interrupt, false);
  assert.equal(status.tts, false);
  assert.deepEqual(notices.map((n) => n.code).sort(), [
    'opus_capture_unsupported',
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
    oldSocket.emitMessage({ type: 'ready', mode: 'stt', modes: ['stt'] });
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
    newSocket.emitMessage({ type: 'ready', mode: 'stt', modes: ['stt'] });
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
  const capabilityResponse = () => jsonResponse(validCapabilities());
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
    oldSocket.emitMessage({ type: 'ready', mode: 'stt', modes: ['stt'] });
    assert.equal((await started).started, true);

    oldSocket.readyState = 3;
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
    newSocket.emitMessage({ type: 'ready', mode: 'stt', modes: ['stt'] });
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

test('capability requests send the configured phrases profile and a later refresh re-enables phrases', async () => {
  let capabilityCalls = 0;
  const env = installFakeEnvironment({
    fetch: () => {
      capabilityCalls += 1;
      if (capabilityCalls === 1) {
        return Promise.resolve(jsonResponse(makeCapabilities({
          stt: true,
          interrupt: false,
          tts: false,
          phrases: false
        })));
      }
      return Promise.resolve(jsonResponse(makeCapabilities({
        stt: true,
        interrupt: false,
        tts: false,
        phrases: true,
        phrasesProfile: 'commands'
      })));
    }
  });
  const notices = [];
  const finals = [];
  const phrases = [];
  const controller = SpeechClient.createSpeechController({
    capabilityUrl: '/api/speech/capability',
    stt: { enabled: true, onFinal: (text) => finals.push(text) },
    phrases: { profile: 'commands', onPhrase: (phrase) => phrases.push(phrase) },
    onNotice: (notice) => notices.push(notice)
  });
  try {
    const started = controller.start();
    await env.settle();
    assert.equal(env.websockets.length, 1);
    assert.equal(env.fetchRequests.length, 1);
    const firstRequest = env.fetchRequests[0];
    assert.equal(firstRequest.url, '/api/speech/capability');
    assert.equal(firstRequest.options.method, 'POST');
    assert.equal(firstRequest.options.credentials, 'same-origin');
    assert.equal(firstRequest.options.cache, 'no-store');
    assert.equal(firstRequest.options.headers.Accept, 'application/json');
    assert.equal(firstRequest.options.headers['Content-Type'], 'application/json');
    assert.deepEqual(JSON.parse(firstRequest.options.body), { phrasesProfile: 'commands' });

    const firstSocket = env.websockets[0];
    assert.deepEqual(firstSocket.protocols, ['speech.v1', 'bearer.stt-token']);
    firstSocket.emitOpen();
    const firstStart = sentControls(firstSocket)[0];
    assert.equal(firstStart.mode, 'stt');
    assert.equal(Object.prototype.hasOwnProperty.call(firstStart, 'phraseProfile'), false);
    firstSocket.emitMessage({ type: 'ready', mode: 'stt', modes: ['stt'] });
    const initialStatus = await started;
    assert.equal(initialStatus.started, true);
    assert.equal(initialStatus.stt, true);
    assert.equal(initialStatus.phrases, false);
    assert.equal(initialStatus.speech, true);
    assert.equal(initialStatus.profiles.phrases, null);
    assert.deepEqual(initialStatus.notices.map((n) => n.code), ['phrase_profile_unavailable']);

    firstSocket.readyState = 3;
    firstSocket.emitClose();
    assert.equal(env.pending(500), 1);
    env.flush(500);
    await env.settle();
    assert.equal(env.websockets.length, 2);
    assert.equal(env.fetchRequests.length, 2);
    const secondRequest = env.fetchRequests[1];
    assert.equal(secondRequest.options.headers['Content-Type'], 'application/json');
    assert.deepEqual(JSON.parse(secondRequest.options.body), { phrasesProfile: 'commands' });

    const secondSocket = env.websockets[1];
    assert.deepEqual(secondSocket.protocols, ['speech.v1', 'bearer.phrases-token']);
    secondSocket.emitOpen();
    const secondStart = sentControls(secondSocket)[0];
    assert.equal(secondStart.mode, 'phrases');
    assert.equal(secondStart.phraseProfile, 'commands');
    secondSocket.emitMessage({
      type: 'ready',
      mode: 'phrases',
      modes: ['phrases'],
      phraseProfile: 'commands'
    });
    await env.settle();
    const status = controller.status();
    assert.equal(status.started, true);
    assert.equal(status.stt, true);
    assert.equal(status.phrases, true);
    assert.equal(status.speech, true);
    assert.equal(status.mode, 'phrases');
    assert.equal(status.profiles.phrases, 'commands');
    assert.equal(status.profiles.interrupt, null);

    secondSocket.emitMessage({ type: 'final', text: 'hello there' });
    secondSocket.emitMessage({
      type: 'phrase',
      profile: 'commands',
      id: 'next-step',
      phrase: 'next step'
    });
    await env.settle();
    assert.deepEqual(finals, ['hello there']);
    assert.deepEqual(phrases, [{ profile: 'commands', id: 'next-step', phrase: 'next step' }]);
  } finally {
    controller.stop();
    env.restore();
  }
});

test('disabled phrases sends no request body and ignores any minted phrases capability', async () => {
  const env = installFakeEnvironment({
    fetch: () => Promise.resolve(jsonResponse(makeCapabilities({
      stt: true,
      interrupt: false,
      tts: false,
      phrases: true,
      phrasesProfile: 'commands'
    })))
  });
  const controller = SpeechClient.createSpeechController({
    capabilityUrl: '/api/speech/capability',
    stt: { enabled: true },
    phrases: { enabled: false, profile: 'commands' }
  });
  try {
    const started = controller.start();
    await env.settle();
    const request = env.fetchRequests[0];
    assert.equal(request.url, '/api/speech/capability');
    assert.equal(request.options.body, undefined);
    assert.equal(request.options.headers['Content-Type'], undefined);
    assert.equal(request.options.headers.Accept, 'application/json');

    const socket = env.websockets[0];
    assert.deepEqual(socket.protocols, ['speech.v1', 'bearer.stt-token']);
    socket.emitOpen();
    const start = sentControls(socket)[0];
    assert.equal(start.mode, 'stt');
    assert.equal(Object.prototype.hasOwnProperty.call(start, 'phraseProfile'), false);
    socket.emitMessage({ type: 'ready', mode: 'stt', modes: ['stt'] });
    const status = await started;
    assert.equal(status.started, true);
    assert.equal(status.stt, true);
    assert.equal(status.phrases, false);
    assert.equal(status.speech, true);
    assert.deepEqual(status.notices, []);
  } finally {
    controller.stop();
    env.restore();
  }
});

test('TTS-only capability refresh sends no phrases body and merges only TTS', async () => {
  let capabilityCalls = 0;
  const env = installFakeEnvironment({
    fetch: (call, options, url) => {
      if (url === '/speech/synthesis') {
        return Promise.resolve(synthesisResponse(false));
      }
      capabilityCalls += 1;
      if (capabilityCalls === 1) {
        const caps = makeCapabilities({
          stt: true,
          interrupt: false,
          phrases: true,
          phrasesProfile: 'commands',
          tts: true
        });
        caps.tts.expiresAt = Math.floor(Date.now() / 1000) - 10;
        return Promise.resolve(jsonResponse(caps));
      }
      return Promise.resolve(jsonResponse(makeCapabilities({
        stt: false,
        interrupt: false,
        phrases: false,
        tts: true,
        ttsToken: 'tts-new'
      })));
    }
  });
  const controller = SpeechClient.createSpeechController({
    capabilityUrl: '/api/speech/capability',
    stt: { enabled: true },
    phrases: { profile: 'commands' },
    tts: { enabled: true }
  });
  try {
    const started = controller.start();
    await env.settle();
    const socket = env.websockets[0];
    socket.emitOpen();
    socket.emitMessage({
      type: 'ready',
      mode: 'phrases',
      modes: ['phrases'],
      phraseProfile: 'commands'
    });
    assert.equal((await started).started, true);
    assert.equal(env.fetchRequests[0].options.headers['Content-Type'], 'application/json');
    assert.deepEqual(JSON.parse(env.fetchRequests[0].options.body), { phrasesProfile: 'commands' });

    await controller.speak('Hello there');
    const capabilityRequests = env.fetchRequests.filter((request) => request.url === '/api/speech/capability');
    assert.equal(capabilityRequests.length, 2);
    const refresh = capabilityRequests[1];
    assert.equal(refresh.options.body, undefined);
    assert.equal(refresh.options.headers['Content-Type'], undefined);
    const synthesis = env.fetchRequests.find((request) => request.url === '/speech/synthesis');
    assert.equal(synthesis.options.headers.Authorization, 'Bearer tts-new');
    assert.equal(JSON.parse(synthesis.options.body).text, 'Hello there');

    const status = controller.status();
    assert.equal(status.phrases, true);
    assert.equal(status.stt, true);
    assert.equal(status.tts, true);
    assert.equal(status.mode, 'phrases');
    assert.equal(status.speaking, false);
    assert.equal(status.profiles.phrases, 'commands');
    assert.deepEqual(status.notices, []);
  } finally {
    controller.stop();
    env.restore();
  }
});

test('speak removes its listener from a caller abort signal after playback', async () => {
  const env = installFakeEnvironment({
    fetch: (call, options, url) => {
      if (url === '/speech/synthesis') {
        return Promise.resolve(synthesisResponse(false));
      }
      return Promise.resolve(jsonResponse(makeCapabilities({
        stt: false,
        interrupt: false,
        tts: true
      })));
    }
  });
  const controller = SpeechClient.createSpeechController({
    capabilityUrl: '/api/speech/capability',
    tts: { enabled: true }
  });
  const listeners = new Set();
  const signal = {
    aborted: false,
    addEventListener(type, handler) {
      if (type === 'abort') listeners.add(handler);
    },
    removeEventListener(type, handler) {
      if (type === 'abort') listeners.delete(handler);
    }
  };
  try {
    await controller.start();
    await controller.speak('Hello there', { signal });
    assert.equal(listeners.size, 0);
  } finally {
    controller.stop();
    env.restore();
  }
});

test('phrases baseline routes text and phrase events, switches to interrupt for TTS, and returns to phrases', async () => {
  const env = installFakeEnvironment({
    fetch: (call, options, url) => {
      if (url === '/speech/synthesis') {
        return Promise.resolve(synthesisResponse(true));
      }
      return Promise.resolve(jsonResponse(makeCapabilities({
        stt: true,
        interrupt: true,
        interruptProfile: 'interrupt',
        phrases: true,
        phrasesProfile: 'commands',
        tts: true
      })));
    }
  });
  const partials = [];
  const finals = [];
  const phraseEvents = [];
  const interruptEvents = [];
  const controller = SpeechClient.createSpeechController({
    capabilityUrl: '/api/speech/capability',
    stt: {
      enabled: true,
      onPartial: (text) => partials.push(text),
      onFinal: (text) => finals.push(text)
    },
    phrases: { profile: 'commands', onPhrase: (event) => phraseEvents.push(event) },
    interrupt: { profile: 'interrupt', onPhrase: (event) => interruptEvents.push(event) },
    tts: { enabled: true }
  });
  try {
    const started = controller.start();
    await env.settle();
    const socket = env.websockets[0];
    assert.deepEqual(socket.protocols, ['speech.v1', 'bearer.phrases-token', 'bearer.interrupt-token']);
    socket.emitOpen();
    const start = sentControls(socket)[0];
    assert.equal(start.mode, 'phrases');
    assert.equal(start.phraseProfile, 'commands');
    socket.emitMessage({
      type: 'ready',
      mode: 'phrases',
      modes: ['interrupt', 'phrases'],
      phraseProfile: 'commands'
    });
    const initial = await started;
    assert.equal(initial.started, true);
    assert.equal(initial.stt, true);
    assert.equal(initial.phrases, true);
    assert.equal(initial.interrupt, true);
    assert.equal(initial.tts, true);
    assert.equal(initial.mode, 'phrases');
    assert.deepEqual(initial.profiles, { interrupt: 'interrupt', phrases: 'commands' });

    socket.emitMessage({ type: 'partial', text: 'next' });
    socket.emitMessage({ type: 'final', text: 'next step' });
    socket.emitMessage({ type: 'phrase', profile: 'commands', id: 'next-step', phrase: 'next step' });
    await env.settle();
    assert.deepEqual(partials, ['next']);
    assert.deepEqual(finals, ['next step']);
    assert.deepEqual(phraseEvents, [{ profile: 'commands', id: 'next-step', phrase: 'next step' }]);
    assert.deepEqual(interruptEvents, []);

    const speaking = controller.speak('Please stop the music.');
    speaking.catch(() => {});
    await env.settle();
    assert.deepEqual(
      sentControls(socket).filter((control) => control.type === 'mode'),
      [{ type: 'mode', mode: 'interrupt' }]
    );
    socket.emitMessage({
      type: 'ready',
      mode: 'interrupt',
      modes: ['interrupt', 'phrases'],
      phraseProfile: 'interrupt'
    });
    await env.settle();
    assert.equal(controller.status().mode, 'interrupt');
    assert.equal(controller.status().speaking, true);

    socket.emitMessage({ type: 'phrase', profile: 'interrupt', id: 'stop', phrase: 'stop' });
    await env.settle();
    assert.deepEqual(interruptEvents, [{ profile: 'interrupt', id: 'stop', phrase: 'stop' }]);
    assert.equal(phraseEvents.length, 1);
    await assert.rejects(speaking, (error) => error.code === 'interrupted');

    const modeControls = sentControls(socket).filter((control) => control.type === 'mode');
    assert.deepEqual(modeControls[modeControls.length - 1], { type: 'mode', mode: 'phrases' });
    socket.emitMessage({
      type: 'ready',
      mode: 'phrases',
      modes: ['interrupt', 'phrases'],
      phraseProfile: 'commands'
    });
    await env.settle();
    assert.equal(controller.status().mode, 'phrases');
    assert.equal(controller.status().speaking, false);

    socket.emitMessage({ type: 'final', text: 'again' });
    socket.emitMessage({ type: 'phrase', profile: 'commands', id: 'again', phrase: 'again' });
    await env.settle();
    assert.deepEqual(finals, ['next step', 'again']);
    assert.deepEqual(phraseEvents[1], { profile: 'commands', id: 'again', phrase: 'again' });
  } finally {
    controller.stop();
    env.restore();
  }
});

test('phrases-only lifecycle ignores text callbacks and resets status on stop', async () => {
  const env = installFakeEnvironment({
    fetch: () => Promise.resolve(jsonResponse(makeCapabilities({
      stt: false,
      interrupt: false,
      tts: false,
      phrases: true,
      phrasesProfile: 'commands'
    })))
  });
  const partials = [];
  const finals = [];
  const phraseEvents = [];
  const controller = SpeechClient.createSpeechController({
    capabilityUrl: '/api/speech/capability',
    stt: {
      enabled: false,
      onPartial: (text) => partials.push(text),
      onFinal: (text) => finals.push(text)
    },
    phrases: { profile: 'commands', onPhrase: (event) => phraseEvents.push(event) }
  });
  try {
    const started = controller.start();
    await env.settle();
    const socket = env.websockets[0];
    assert.deepEqual(socket.protocols, ['speech.v1', 'bearer.phrases-token']);
    socket.emitOpen();
    const start = sentControls(socket)[0];
    assert.equal(start.mode, 'phrases');
    assert.equal(start.phraseProfile, 'commands');
    socket.emitMessage({
      type: 'ready',
      mode: 'phrases',
      modes: ['phrases'],
      phraseProfile: 'commands'
    });
    const status = await started;
    assert.equal(status.started, true);
    assert.equal(status.phrases, true);
    assert.equal(status.stt, false);
    assert.equal(status.interrupt, false);
    assert.equal(status.tts, false);
    assert.equal(status.speech, true);
    assert.equal(status.mode, 'phrases');
    assert.deepEqual(status.profiles, { interrupt: null, phrases: 'commands' });

    socket.emitMessage({ type: 'partial', text: 'hello' });
    socket.emitMessage({ type: 'final', text: 'hello' });
    socket.emitMessage({ type: 'phrase', profile: 'commands', id: 'hello', phrase: 'hello' });
    await env.settle();
    assert.deepEqual(partials, []);
    assert.deepEqual(finals, []);
    assert.deepEqual(phraseEvents, [{ profile: 'commands', id: 'hello', phrase: 'hello' }]);

    controller.stop();
    const stopped = controller.status();
    assert.equal(stopped.started, false);
    assert.equal(stopped.phrases, false);
    assert.equal(stopped.speech, false);
    assert.equal(stopped.mode, null);
    assert.deepEqual(stopped.profiles, { interrupt: null, phrases: null });
    socket.emitMessage({ type: 'phrase', profile: 'commands', id: 'late', phrase: 'late' });
    await env.settle();
    assert.equal(phraseEvents.length, 1);
  } finally {
    controller.stop();
    env.restore();
  }
});

test('a minted phrases profile mismatch is terminal for the controller lifetime', async () => {
  let capabilityCalls = 0;
  const env = installFakeEnvironment({
    fetch: () => {
      capabilityCalls += 1;
      const profile = capabilityCalls === 1 ? 'other' : 'commands';
      return Promise.resolve(jsonResponse(makeCapabilities({
        stt: true,
        interrupt: true,
        interruptProfile: 'interrupt',
        phrases: true,
        phrasesProfile: profile,
        tts: true
      })));
    }
  });
  const notices = [];
  const controller = SpeechClient.createSpeechController({
    capabilityUrl: '/api/speech/capability',
    stt: { enabled: true },
    phrases: { profile: 'commands' },
    interrupt: { profile: 'interrupt' },
    tts: { enabled: true },
    onNotice: (notice) => notices.push(notice)
  });
  try {
    const started = controller.start();
    await env.settle();
    const firstRequest = env.fetchRequests[0];
    assert.deepEqual(JSON.parse(firstRequest.options.body), { phrasesProfile: 'commands' });
    const socket = env.websockets[0];
    assert.deepEqual(socket.protocols, ['speech.v1', 'bearer.stt-token', 'bearer.interrupt-token']);
    socket.emitOpen();
    const start = sentControls(socket)[0];
    assert.equal(start.mode, 'stt');
    assert.equal(Object.prototype.hasOwnProperty.call(start, 'phraseProfile'), false);
    socket.emitMessage({ type: 'ready', mode: 'stt', modes: ['stt', 'interrupt'] });
    const status = await started;
    assert.equal(status.phrases, false);
    assert.equal(status.stt, true);
    assert.equal(status.interrupt, true);
    assert.equal(status.tts, true);
    assert.deepEqual(status.profiles, { interrupt: 'interrupt', phrases: null });
    assert.deepEqual(notices.map((n) => [n.code, n.feature]), [['phrase_profile_mismatch', 'phrases']]);

    controller.stop();
    const restarted = controller.start();
    await env.settle();
    assert.equal(env.fetchRequests.length, 2);
    const secondRequest = env.fetchRequests[1];
    assert.equal(secondRequest.options.body, undefined);
    assert.equal(secondRequest.options.headers['Content-Type'], undefined);
    const secondSocket = env.websockets[1];
    assert.deepEqual(secondSocket.protocols, ['speech.v1', 'bearer.stt-token', 'bearer.interrupt-token']);
    secondSocket.emitOpen();
    const secondStart = sentControls(secondSocket)[0];
    assert.equal(secondStart.mode, 'stt');
    assert.equal(Object.prototype.hasOwnProperty.call(secondStart, 'phraseProfile'), false);
    secondSocket.emitMessage({ type: 'ready', mode: 'stt', modes: ['stt', 'interrupt'] });
    const restartedStatus = await restarted;
    assert.equal(restartedStatus.started, true);
    assert.equal(restartedStatus.stt, true);
    assert.equal(restartedStatus.phrases, false);
    assert.equal(restartedStatus.profiles.phrases, null);
    assert.deepEqual(restartedStatus.notices, []);
  } finally {
    controller.stop();
    env.restore();
  }
});

test('a ready profile mismatch closes the socket and falls back to STT on a fresh connection', async () => {
  let capabilityCalls = 0;
  const env = installFakeEnvironment({
    fetch: () => {
      capabilityCalls += 1;
      if (capabilityCalls === 1) {
        return Promise.resolve(jsonResponse(makeCapabilities({
          stt: true,
          interrupt: false,
          tts: false,
          phrases: true,
          phrasesProfile: 'commands'
        })));
      }
      return Promise.resolve(jsonResponse(makeCapabilities({
        stt: true,
        interrupt: false,
        tts: false,
        phrases: false
      })));
    }
  });
  const notices = [];
  const controller = SpeechClient.createSpeechController({
    capabilityUrl: '/api/speech/capability',
    stt: { enabled: true },
    phrases: { profile: 'commands' },
    onNotice: (notice) => notices.push(notice)
  });
  try {
    let resolved = false;
    const started = controller.start().then((status) => {
      resolved = true;
      return status;
    });
    await env.settle();
    const firstSocket = env.websockets[0];
    assert.deepEqual(firstSocket.protocols, ['speech.v1', 'bearer.phrases-token']);
    firstSocket.emitOpen();
    assert.equal(sentControls(firstSocket)[0].mode, 'phrases');
    firstSocket.emitMessage({
      type: 'ready',
      mode: 'phrases',
      modes: ['phrases'],
      phraseProfile: 'wrong'
    });
    await env.settle();
    assert.equal(resolved, false, 'start must not resolve until a valid ready arrives');
    assert.equal(firstSocket.readyState, 3);
    assert.deepEqual(
      sentControls(firstSocket).filter((control) => control.type === 'mode'),
      []
    );
    assert.equal(env.websockets.length, 2);
    assert.equal(env.fetchRequests.length, 2);
    const refresh = env.fetchRequests[1];
    assert.equal(refresh.options.body, undefined);
    assert.equal(refresh.options.headers['Content-Type'], undefined);

    const secondSocket = env.websockets[1];
    assert.deepEqual(secondSocket.protocols, ['speech.v1', 'bearer.stt-token']);
    secondSocket.emitOpen();
    const secondStart = sentControls(secondSocket)[0];
    assert.equal(secondStart.mode, 'stt');
    assert.equal(Object.prototype.hasOwnProperty.call(secondStart, 'phraseProfile'), false);
    secondSocket.emitMessage({ type: 'ready', mode: 'stt', modes: ['stt'] });
    const status = await started;
    assert.equal(resolved, true);
    assert.equal(status.started, true);
    assert.equal(status.stt, true);
    assert.equal(status.phrases, false);
    assert.equal(status.speech, true);
    assert.equal(status.mode, 'stt');
    assert.deepEqual(status.profiles, { interrupt: null, phrases: null });
    assert.deepEqual(notices.map((n) => [n.code, n.feature]), [['phrase_profile_mismatch', 'phrases']]);
  } finally {
    controller.stop();
    env.restore();
  }
});

test('ready validation rejects a non-empty stt profile', async () => {
  const env = installFakeEnvironment({
    fetch: () => Promise.resolve(jsonResponse(makeCapabilities({
      stt: true,
      interrupt: false,
      tts: false
    })))
  });
  const notices = [];
  const controller = SpeechClient.createSpeechController({
    capabilityUrl: '/api/speech/capability',
    stt: { enabled: true },
    onNotice: (notice) => notices.push(notice)
  });
  try {
    const started = controller.start();
    await env.settle();
    const socket = env.websockets[0];
    socket.emitOpen();
    assert.equal(sentControls(socket)[0].mode, 'stt');
    socket.emitMessage({
      type: 'ready',
      mode: 'stt',
      modes: ['stt'],
      phraseProfile: 'interrupt'
    });
    await env.settle();
    assert.equal(socket.readyState, 3);
    const status = await started;
    assert.equal(status.started, false);
    assert.equal(status.stt, false);
    assert.equal(status.speech, false);
    assert.equal(env.websockets.length, 1);
    assert.deepEqual(notices.map((n) => [n.code, n.feature]), [['phrase_profile_mismatch', 'stt']]);
  } finally {
    controller.stop();
    env.restore();
  }
});

test('ready validation rejects a mode missing from ready.modes', async () => {
  let capabilityCalls = 0;
  const env = installFakeEnvironment({
    fetch: () => {
      capabilityCalls += 1;
      if (capabilityCalls === 1) {
        return Promise.resolve(jsonResponse(makeCapabilities({
          stt: true,
          interrupt: false,
          tts: false,
          phrases: true,
          phrasesProfile: 'commands'
        })));
      }
      return Promise.resolve(jsonResponse(makeCapabilities({
        stt: true,
        interrupt: false,
        tts: false
      })));
    }
  });
  const notices = [];
  const controller = SpeechClient.createSpeechController({
    capabilityUrl: '/api/speech/capability',
    stt: { enabled: true },
    phrases: { profile: 'commands' },
    onNotice: (notice) => notices.push(notice)
  });
  try {
    const started = controller.start();
    await env.settle();
    const firstSocket = env.websockets[0];
    firstSocket.emitOpen();
    firstSocket.emitMessage({
      type: 'ready',
      mode: 'phrases',
      modes: ['stt'],
      phraseProfile: 'commands'
    });
    await env.settle();
    assert.equal(firstSocket.readyState, 3);
    assert.equal(env.websockets.length, 2);
    const secondSocket = env.websockets[1];
    assert.deepEqual(secondSocket.protocols, ['speech.v1', 'bearer.stt-token']);
    secondSocket.emitOpen();
    assert.equal(sentControls(secondSocket)[0].mode, 'stt');
    secondSocket.emitMessage({ type: 'ready', mode: 'stt', modes: ['stt'] });
    const status = await started;
    assert.equal(status.started, true);
    assert.equal(status.stt, true);
    assert.equal(status.phrases, false);
    assert.equal(status.mode, 'stt');
    assert.deepEqual(notices.map((n) => [n.code, n.feature]), [['phrase_profile_mismatch', 'phrases']]);
  } finally {
    controller.stop();
    env.restore();
  }
});

test('ready validation rejects a modes-valid event for a different mode than requested', async () => {
  const env = installFakeEnvironment({
    fetch: (call, options, url) => {
      if (url === '/speech/synthesis') {
        return Promise.resolve(synthesisResponse(false));
      }
      return Promise.resolve(jsonResponse(makeCapabilities({
        stt: true,
        interrupt: true,
        interruptProfile: 'interrupt',
        phrases: true,
        phrasesProfile: 'commands',
        tts: true
      })));
    }
  });
  const notices = [];
  const controller = SpeechClient.createSpeechController({
    capabilityUrl: '/api/speech/capability',
    stt: { enabled: true },
    phrases: { profile: 'commands' },
    interrupt: { profile: 'interrupt' },
    tts: { enabled: true },
    onNotice: (notice) => notices.push(notice)
  });
  try {
    const started = controller.start();
    await env.settle();
    const firstSocket = env.websockets[0];
    firstSocket.emitOpen();
    assert.equal(sentControls(firstSocket)[0].mode, 'phrases');
    firstSocket.emitMessage({
      type: 'ready',
      mode: 'interrupt',
      modes: ['phrases', 'interrupt'],
      phraseProfile: 'interrupt'
    });
    await env.settle();
    assert.equal(firstSocket.readyState, 3);
    assert.equal(env.websockets.length, 2);
    const refresh = env.fetchRequests[1];
    assert.equal(refresh.options.body, undefined);
    assert.equal(refresh.options.headers['Content-Type'], undefined);
    const secondSocket = env.websockets[1];
    assert.deepEqual(secondSocket.protocols, ['speech.v1', 'bearer.stt-token', 'bearer.interrupt-token']);
    secondSocket.emitOpen();
    const secondStart = sentControls(secondSocket)[0];
    assert.equal(secondStart.mode, 'stt');
    assert.equal(Object.prototype.hasOwnProperty.call(secondStart, 'phraseProfile'), false);
    secondSocket.emitMessage({ type: 'ready', mode: 'stt', modes: ['stt', 'interrupt'] });
    const status = await started;
    assert.equal(status.started, true);
    assert.equal(status.stt, true);
    assert.equal(status.phrases, false);
    assert.equal(status.interrupt, true);
    assert.equal(status.mode, 'stt');
    assert.equal(
      status.notices.some((n) => n.code === 'phrase_profile_mismatch' && n.feature === 'phrases'),
      true
    );
  } finally {
    controller.stop();
    env.restore();
  }
});

test('a pre-ready failure refreshes capabilities and drops omitted phrases before retrying', async () => {
  let capabilityCalls = 0;
  const env = installFakeEnvironment({
    fetch: () => {
      capabilityCalls += 1;
      if (capabilityCalls === 1) {
        return Promise.resolve(jsonResponse(makeCapabilities({
          stt: true,
          interrupt: false,
          phrases: true,
          phrasesProfile: 'commands',
          tts: true
        })));
      }
      return Promise.resolve(jsonResponse(makeCapabilities({
        stt: true,
        interrupt: false,
        phrases: false,
        tts: true
      })));
    }
  });
  const notices = [];
  const controller = SpeechClient.createSpeechController({
    capabilityUrl: '/api/speech/capability',
    stt: { enabled: true },
    phrases: { profile: 'commands' },
    tts: { enabled: true },
    onNotice: (notice) => notices.push(notice)
  });
  try {
    const started = controller.start();
    await env.settle();
    const firstSocket = env.websockets[0];
    assert.deepEqual(firstSocket.protocols, ['speech.v1', 'bearer.phrases-token']);
    firstSocket.emitOpen();
    assert.equal(sentControls(firstSocket)[0].mode, 'phrases');
    firstSocket.emitMessage({ type: 'error', code: 'profile_disabled', message: 'Profile is disabled.' });
    firstSocket.readyState = 3;
    firstSocket.emitClose();
    await env.settle();
    assert.equal(firstSocket.readyState, 3);
    assert.equal(env.websockets.length, 2);
    assert.equal(env.fetchRequests.length, 2);
    const refresh = env.fetchRequests[1];
    assert.deepEqual(JSON.parse(refresh.options.body), { phrasesProfile: 'commands' });

    const secondSocket = env.websockets[1];
    assert.deepEqual(secondSocket.protocols, ['speech.v1', 'bearer.stt-token']);
    secondSocket.emitOpen();
    const secondStart = sentControls(secondSocket)[0];
    assert.equal(secondStart.mode, 'stt');
    assert.equal(Object.prototype.hasOwnProperty.call(secondStart, 'phraseProfile'), false);
    secondSocket.emitMessage({ type: 'ready', mode: 'stt', modes: ['stt'] });
    const status = await started;
    assert.equal(status.started, true);
    assert.equal(status.stt, true);
    assert.equal(status.phrases, false);
    assert.equal(status.tts, true);
    assert.equal(status.mode, 'stt');
    assert.equal(status.notices.some((n) => n.code === 'phrase_profile_unavailable' && n.feature === 'phrases'), true);
    assert.equal(status.notices.some((n) => n.code === 'recognition_unavailable'), true);
  } finally {
    controller.stop();
    env.restore();
  }
});

test('repeated pre-ready profile errors disable phrases and retry once more', async () => {
  const env = installFakeEnvironment({
    fetch: () => Promise.resolve(jsonResponse(makeCapabilities({
      stt: true,
      interrupt: false,
      tts: false,
      phrases: true,
      phrasesProfile: 'commands'
    })))
  });
  const notices = [];
  const controller = SpeechClient.createSpeechController({
    capabilityUrl: '/api/speech/capability',
    stt: { enabled: true },
    phrases: { profile: 'commands' },
    onNotice: (notice) => notices.push(notice)
  });
  try {
    const started = controller.start();
    await env.settle();
    const firstSocket = env.websockets[0];
    firstSocket.emitOpen();
    assert.equal(sentControls(firstSocket)[0].mode, 'phrases');
    firstSocket.emitMessage({ type: 'error', code: 'profile_disabled', message: 'Disabled.' });
    firstSocket.readyState = 3;
    firstSocket.emitClose();
    await env.settle();
    assert.equal(env.websockets.length, 2);
    const secondSocket = env.websockets[1];
    secondSocket.emitOpen();
    assert.equal(sentControls(secondSocket)[0].mode, 'phrases');
    secondSocket.emitMessage({ type: 'error', code: 'profile_disabled', message: 'Disabled.' });
    secondSocket.readyState = 3;
    secondSocket.emitClose();
    await env.settle();
    assert.equal(env.websockets.length, 3);
    const thirdSocket = env.websockets[2];
    assert.deepEqual(thirdSocket.protocols, ['speech.v1', 'bearer.stt-token']);
    thirdSocket.emitOpen();
    const thirdStart = sentControls(thirdSocket)[0];
    assert.equal(thirdStart.mode, 'stt');
    assert.equal(Object.prototype.hasOwnProperty.call(thirdStart, 'phraseProfile'), false);
    thirdSocket.emitMessage({ type: 'ready', mode: 'stt', modes: ['stt'] });
    const status = await started;
    assert.equal(status.started, true);
    assert.equal(status.stt, true);
    assert.equal(status.phrases, false);
    assert.equal(status.mode, 'stt');
    assert.equal(status.notices.some((n) => n.code === 'phrase_profile_mismatch'), false);
    assert.equal(status.notices.some((n) => n.code === 'recognition_unavailable'), true);
    assert.equal(env.fetchRequests.length, 3);
    for (const request of env.fetchRequests) {
      assert.deepEqual(JSON.parse(request.options.body), { phrasesProfile: 'commands' });
    }
    assert.equal(env.pending(500), 0);
  } finally {
    controller.stop();
    env.restore();
  }
});

test('a pre-ready profile error drops the non-baseline interrupt token before phrases', async () => {
  const env = installFakeEnvironment({
    fetch: () => Promise.resolve(jsonResponse(makeCapabilities({
      stt: true,
      interrupt: true,
      interruptProfile: 'interrupt',
      phrases: true,
      phrasesProfile: 'commands',
      tts: true
    })))
  });
  const notices = [];
  const controller = SpeechClient.createSpeechController({
    capabilityUrl: '/api/speech/capability',
    stt: { enabled: true },
    phrases: { profile: 'commands' },
    interrupt: { profile: 'interrupt' },
    tts: { enabled: true },
    onNotice: (notice) => notices.push(notice)
  });
  try {
    const started = controller.start();
    await env.settle();
    const firstSocket = env.websockets[0];
    assert.deepEqual(firstSocket.protocols, ['speech.v1', 'bearer.phrases-token', 'bearer.interrupt-token']);
    firstSocket.emitOpen();
    assert.equal(sentControls(firstSocket)[0].mode, 'phrases');
    firstSocket.emitMessage({ type: 'error', code: 'profile_disabled', message: 'Disabled.' });
    firstSocket.readyState = 3;
    firstSocket.emitClose();
    await env.settle();
    assert.equal(env.websockets.length, 2);
    const secondSocket = env.websockets[1];
    assert.deepEqual(secondSocket.protocols, ['speech.v1', 'bearer.phrases-token', 'bearer.interrupt-token']);
    secondSocket.emitOpen();
    assert.equal(sentControls(secondSocket)[0].mode, 'phrases');
    secondSocket.emitMessage({ type: 'error', code: 'profile_disabled', message: 'Disabled.' });
    secondSocket.readyState = 3;
    secondSocket.emitClose();
    await env.settle();
    assert.equal(env.websockets.length, 3);
    assert.equal(env.fetchRequests.length, 3);
    const thirdSocket = env.websockets[2];
    assert.deepEqual(thirdSocket.protocols, ['speech.v1', 'bearer.phrases-token']);
    thirdSocket.emitOpen();
    const thirdStart = sentControls(thirdSocket)[0];
    assert.equal(thirdStart.mode, 'phrases');
    assert.equal(thirdStart.phraseProfile, 'commands');
    thirdSocket.emitMessage({
      type: 'ready',
      mode: 'phrases',
      modes: ['phrases'],
      phraseProfile: 'commands'
    });
    const status = await started;
    assert.equal(status.started, true);
    assert.equal(status.stt, true);
    assert.equal(status.phrases, true);
    assert.equal(status.interrupt, false);
    assert.equal(status.tts, true);
    assert.equal(status.mode, 'phrases');
    assert.equal(status.notices.some((n) => n.code === 'phrase_profile_mismatch'), false);
    assert.equal(status.notices.some((n) => n.code === 'recognition_unavailable'), true);
    assert.equal(env.pending(500), 0);
  } finally {
    controller.stop();
    env.restore();
  }
});

test('a pre-ready profile error during TTS drops interrupt before the phrases baseline', async () => {
  const env = installFakeEnvironment({
    fetch: (call, options, url) => {
      if (url === '/speech/synthesis') {
        return Promise.resolve(synthesisResponse(true));
      }
      return Promise.resolve(jsonResponse(makeCapabilities({
        stt: true,
        interrupt: true,
        interruptProfile: 'interrupt',
        phrases: true,
        phrasesProfile: 'commands',
        tts: true
      })));
    }
  });
  const notices = [];
  const controller = SpeechClient.createSpeechController({
    capabilityUrl: '/api/speech/capability',
    stt: { enabled: true },
    phrases: { profile: 'commands' },
    interrupt: { profile: 'interrupt' },
    tts: { enabled: true },
    onNotice: (notice) => notices.push(notice)
  });
  try {
    const started = controller.start();
    await env.settle();
    const firstSocket = env.websockets[0];
    firstSocket.emitOpen();
    firstSocket.emitMessage({
      type: 'ready',
      mode: 'phrases',
      modes: ['interrupt', 'phrases'],
      phraseProfile: 'commands'
    });
    assert.equal((await started).mode, 'phrases');

    const speaking = controller.speak('Reading aloud while the connection drops.');
    speaking.catch(() => {});
    await env.settle();
    firstSocket.emitMessage({
      type: 'ready',
      mode: 'interrupt',
      modes: ['interrupt', 'phrases'],
      phraseProfile: 'interrupt'
    });
    await env.settle();
    assert.equal(controller.status().mode, 'interrupt');

    firstSocket.readyState = 3;
    firstSocket.emitClose();
    assert.equal(env.pending(500), 1);
    env.flush(500);
    await env.settle();
    assert.equal(env.websockets.length, 2);
    const secondSocket = env.websockets[1];
    assert.deepEqual(secondSocket.protocols, ['speech.v1', 'bearer.phrases-token', 'bearer.interrupt-token']);
    secondSocket.emitOpen();
    const secondStart = sentControls(secondSocket)[0];
    assert.equal(secondStart.mode, 'interrupt');
    assert.equal(secondStart.phraseProfile, 'interrupt');
    secondSocket.emitMessage({ type: 'error', code: 'profile_disabled', message: 'Disabled.' });
    secondSocket.readyState = 3;
    secondSocket.emitClose();
    await env.settle();
    assert.equal(env.websockets.length, 3);
    const thirdSocket = env.websockets[2];
    assert.deepEqual(thirdSocket.protocols, ['speech.v1', 'bearer.phrases-token', 'bearer.interrupt-token']);
    thirdSocket.emitOpen();
    const thirdStart = sentControls(thirdSocket)[0];
    assert.equal(thirdStart.mode, 'interrupt');
    assert.equal(thirdStart.phraseProfile, 'interrupt');
    thirdSocket.emitMessage({ type: 'error', code: 'profile_disabled', message: 'Disabled.' });
    thirdSocket.readyState = 3;
    thirdSocket.emitClose();
    await env.settle();
    assert.equal(env.websockets.length, 4);
    const fourthSocket = env.websockets[3];
    assert.deepEqual(fourthSocket.protocols, ['speech.v1', 'bearer.phrases-token']);
    fourthSocket.emitOpen();
    const fourthStart = sentControls(fourthSocket)[0];
    assert.equal(fourthStart.mode, 'phrases');
    assert.equal(fourthStart.phraseProfile, 'commands');
    fourthSocket.emitMessage({
      type: 'ready',
      mode: 'phrases',
      modes: ['phrases'],
      phraseProfile: 'commands'
    });
    await env.settle();
    const status = controller.status();
    assert.equal(status.started, true);
    assert.equal(status.stt, true);
    assert.equal(status.phrases, true);
    assert.equal(status.interrupt, false);
    assert.equal(status.tts, true);
    assert.equal(status.mode, 'phrases');
    assert.equal(status.notices.some((n) => n.code === 'phrase_profile_mismatch'), false);
    assert.equal(status.notices.some((n) => n.code === 'recognition_unavailable'), true);

    controller.stopSpeaking();
    await env.settle();
    await assert.rejects(speaking, (error) => error.code === 'interrupted');
    assert.equal(env.pending(500), 0);
  } finally {
    controller.stop();
    env.restore();
  }
});

test('a phrases-only pre-ready failure halts recognition while TTS remains usable', async () => {
  let capabilityCalls = 0;
  const env = installFakeEnvironment({
    fetch: (call, options, url) => {
      if (url === '/speech/synthesis') {
        return Promise.resolve(synthesisResponse(false));
      }
      capabilityCalls += 1;
      if (capabilityCalls === 1) {
        return Promise.resolve(jsonResponse(makeCapabilities({
          stt: false,
          interrupt: false,
          tts: true,
          phrases: true,
          phrasesProfile: 'commands'
        })));
      }
      return Promise.resolve(jsonResponse(makeCapabilities({
        stt: false,
        interrupt: false,
        tts: true,
        phrases: false
      })));
    }
  });
  const notices = [];
  const controller = SpeechClient.createSpeechController({
    capabilityUrl: '/api/speech/capability',
    phrases: { profile: 'commands' },
    tts: { enabled: true },
    onNotice: (notice) => notices.push(notice)
  });
  try {
    const started = controller.start();
    await env.settle();
    const socket = env.websockets[0];
    assert.deepEqual(socket.protocols, ['speech.v1', 'bearer.phrases-token']);
    socket.emitOpen();
    socket.emitMessage({ type: 'error', code: 'profile_disabled', message: 'Disabled.' });
    socket.readyState = 3;
    socket.emitClose();
    const status = await started;
    assert.equal(env.websockets.length, 1);
    assert.equal(status.started, true);
    assert.equal(status.phrases, false);
    assert.equal(status.tts, true);
    assert.equal(status.speech, true);
    assert.equal(status.mode, null);
    assert.equal(status.notices.some((n) => n.code === 'phrase_profile_unavailable' && n.feature === 'phrases'), true);
    assert.equal(status.notices.some((n) => n.code === 'recognition_unavailable'), true);
    assert.equal(env.pending(500), 0);

    await controller.speak('TTS still works.');
    const synthesis = env.fetchRequests.find((request) => request.url === '/speech/synthesis');
    assert.ok(synthesis);
    assert.equal(synthesis.options.headers.Authorization, 'Bearer tts-token');
    assert.equal(controller.status().speaking, false);
  } finally {
    controller.stop();
    env.restore();
  }
});

test('unavailable AEC omits an unreachable interrupt token and still connects', async () => {
  const env = installFakeEnvironment({
    echoCancellation: false,
    fetch: () => Promise.resolve(jsonResponse(makeCapabilities({
      stt: true,
      interrupt: true,
      interruptProfile: 'interrupt',
      tts: true
    })))
  });
  const notices = [];
  const controller = SpeechClient.createSpeechController({
    capabilityUrl: '/api/speech/capability',
    stt: { enabled: true },
    interrupt: { profile: 'interrupt' },
    tts: { enabled: true },
    onNotice: (notice) => notices.push(notice)
  });
  try {
    const started = controller.start();
    await env.settle();
    const socket = env.websockets[0];
    assert.deepEqual(socket.protocols, ['speech.v1', 'bearer.stt-token']);
    socket.emitOpen();
    const start = sentControls(socket)[0];
    assert.equal(start.mode, 'stt');
    assert.equal(Object.prototype.hasOwnProperty.call(start, 'phraseProfile'), false);
    socket.emitMessage({ type: 'ready', mode: 'stt', modes: ['stt'] });
    const status = await started;
    assert.equal(status.started, true);
    assert.equal(status.stt, true);
    assert.equal(status.interrupt, true);
    assert.equal(status.tts, true);
    assert.equal(status.mode, 'stt');
    assert.equal(
      status.notices.some((n) => n.code === 'aec_unavailable' && n.feature === 'interrupt'),
      true
    );
    assert.ok(notices.some((n) => n.code === 'aec_unavailable'));
  } finally {
    controller.stop();
    env.restore();
  }
});

test('reconnect while TTS is active presents interrupt, then returns to phrases', async () => {
  const env = installFakeEnvironment({
    fetch: (call, options, url) => {
      if (url === '/speech/synthesis') {
        return Promise.resolve(synthesisResponse(true));
      }
      return Promise.resolve(jsonResponse(makeCapabilities({
        stt: true,
        interrupt: true,
        interruptProfile: 'interrupt',
        phrases: true,
        phrasesProfile: 'commands',
        tts: true
      })));
    }
  });
  const notices = [];
  const finals = [];
  const phraseEvents = [];
  const controller = SpeechClient.createSpeechController({
    capabilityUrl: '/api/speech/capability',
    stt: { enabled: true, onFinal: (text) => finals.push(text) },
    phrases: { profile: 'commands', onPhrase: (event) => phraseEvents.push(event) },
    interrupt: { profile: 'interrupt' },
    tts: { enabled: true },
    onNotice: (notice) => notices.push(notice)
  });
  try {
    const started = controller.start();
    await env.settle();
    const firstSocket = env.websockets[0];
    assert.deepEqual(firstSocket.protocols, ['speech.v1', 'bearer.phrases-token', 'bearer.interrupt-token']);
    firstSocket.emitOpen();
    assert.equal(sentControls(firstSocket)[0].mode, 'phrases');
    firstSocket.emitMessage({
      type: 'ready',
      mode: 'phrases',
      modes: ['interrupt', 'phrases'],
      phraseProfile: 'commands'
    });
    assert.equal((await started).mode, 'phrases');

    const speaking = controller.speak('Please read this slowly.');
    speaking.catch(() => {});
    await env.settle();
    firstSocket.emitMessage({
      type: 'ready',
      mode: 'interrupt',
      modes: ['interrupt', 'phrases'],
      phraseProfile: 'interrupt'
    });
    await env.settle();
    assert.equal(controller.status().mode, 'interrupt');
    assert.equal(controller.status().speaking, true);

    firstSocket.readyState = 3;
    firstSocket.emitClose();
    assert.equal(env.pending(500), 1);
    env.flush(500);
    await env.settle();
    assert.equal(env.websockets.length, 2);
    assert.equal(env.fetchRequests.filter((r) => r.url === '/api/speech/capability').length, 2);
    assert.deepEqual(
      JSON.parse(env.fetchRequests.filter((r) => r.url === '/api/speech/capability')[1].options.body),
      { phrasesProfile: 'commands' }
    );
    const secondSocket = env.websockets[1];
    assert.deepEqual(secondSocket.protocols, ['speech.v1', 'bearer.phrases-token', 'bearer.interrupt-token']);
    secondSocket.emitOpen();
    const secondStart = sentControls(secondSocket)[0];
    assert.equal(secondStart.mode, 'interrupt');
    assert.equal(secondStart.phraseProfile, 'interrupt');
    secondSocket.emitMessage({
      type: 'ready',
      mode: 'interrupt',
      modes: ['interrupt', 'phrases'],
      phraseProfile: 'interrupt'
    });
    await env.settle();
    assert.equal(controller.status().mode, 'interrupt');
    assert.equal(controller.status().speaking, true);
    assert.equal(controller.status().profiles.phrases, 'commands');
    assert.equal(controller.status().profiles.interrupt, 'interrupt');
    assert.equal(notices.some((n) => n.code === 'recognition_disconnected'), true);
    assert.equal(notices.some((n) => n.code === 'recognition_reconnected'), true);

    controller.stopSpeaking();
    await env.settle();
    await assert.rejects(speaking, (error) => error.code === 'interrupted');
    const modeControls = sentControls(secondSocket).filter((control) => control.type === 'mode');
    assert.deepEqual(modeControls[modeControls.length - 1], { type: 'mode', mode: 'phrases' });
    secondSocket.emitMessage({
      type: 'ready',
      mode: 'phrases',
      modes: ['interrupt', 'phrases'],
      phraseProfile: 'commands'
    });
    await env.settle();
    assert.equal(controller.status().mode, 'phrases');
    assert.equal(controller.status().speaking, false);

    secondSocket.emitMessage({ type: 'final', text: 'after speaking' });
    secondSocket.emitMessage({ type: 'phrase', profile: 'commands', id: 'after', phrase: 'after' });
    await env.settle();
    assert.deepEqual(finals, ['after speaking']);
    assert.deepEqual(phraseEvents, [{ profile: 'commands', id: 'after', phrase: 'after' }]);
  } finally {
    controller.stop();
    env.restore();
  }
});

test('an invalid ready during a mode switch recovers on a fresh connection', async () => {
  const env = installFakeEnvironment({
    fetch: (call, options, url) => {
      if (url === '/speech/synthesis') {
        return Promise.resolve(synthesisResponse(true));
      }
      return Promise.resolve(jsonResponse(makeCapabilities({
        stt: true,
        interrupt: true,
        interruptProfile: 'interrupt',
        phrases: true,
        phrasesProfile: 'commands',
        tts: true
      })));
    }
  });
  const notices = [];
  const controller = SpeechClient.createSpeechController({
    capabilityUrl: '/api/speech/capability',
    stt: { enabled: true },
    phrases: { profile: 'commands' },
    interrupt: { profile: 'interrupt' },
    tts: { enabled: true },
    onNotice: (notice) => notices.push(notice)
  });
  try {
    const started = controller.start();
    await env.settle();
    const firstSocket = env.websockets[0];
    firstSocket.emitOpen();
    firstSocket.emitMessage({
      type: 'ready',
      mode: 'phrases',
      modes: ['interrupt', 'phrases'],
      phraseProfile: 'commands'
    });
    assert.equal((await started).mode, 'phrases');

    const speaking = controller.speak('Mode switch test.');
    speaking.catch(() => {});
    await env.settle();
    firstSocket.emitMessage({
      type: 'ready',
      mode: 'interrupt',
      modes: ['interrupt', 'phrases'],
      phraseProfile: 'wrong'
    });
    await env.settle();
    assert.equal(firstSocket.readyState, 3);
    assert.equal(env.websockets.length, 2);
    assert.deepEqual(
      sentControls(firstSocket).filter((control) => control.type === 'mode'),
      [{ type: 'mode', mode: 'interrupt' }]
    );
    assert.equal(env.fetchRequests.filter((r) => r.url === '/api/speech/capability').length, 2);
    const refresh = env.fetchRequests.filter((r) => r.url === '/api/speech/capability')[1];
    assert.deepEqual(JSON.parse(refresh.options.body), { phrasesProfile: 'commands' });

    const secondSocket = env.websockets[1];
    assert.deepEqual(secondSocket.protocols, ['speech.v1', 'bearer.phrases-token']);
    secondSocket.emitOpen();
    const secondStart = sentControls(secondSocket)[0];
    assert.equal(secondStart.mode, 'phrases');
    assert.equal(secondStart.phraseProfile, 'commands');
    secondSocket.emitMessage({
      type: 'ready',
      mode: 'phrases',
      modes: ['phrases'],
      phraseProfile: 'commands'
    });
    await env.settle();
    const status = controller.status();
    assert.equal(status.mode, 'phrases');
    assert.equal(status.phrases, true);
    assert.equal(status.interrupt, false);
    assert.equal(status.stt, true);
    assert.equal(status.tts, true);
    assert.equal(status.speaking, true);
    assert.equal(status.notices.some((n) => n.code === 'phrase_profile_mismatch' && n.feature === 'interrupt'), true);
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
    'setInterval',
    'clearInterval',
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
  const fetchRequests = [];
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
      this.readyState = 3;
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
      getSettings: () => ({ echoCancellation: settings.echoCancellation !== false }),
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

  function fakeFetch(url, requestOptions) {
    fetchCalls += 1;
    const call = fetchCalls;
    fetchRequests.push({ call, url, options: requestOptions || {} });
    const implementation = settings.fetch || (() => Promise.resolve(jsonResponse(makeCapabilities())));
    return implementation(call, requestOptions || {}, url);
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
  globalObject.setInterval = (callback, delay) => {
    timerId += 1;
    timers.set(timerId, { callback, delay });
    return timerId;
  };
  globalObject.clearInterval = (id) => {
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
    fetchRequests,
    get fetchCalls() { return fetchCalls; },
    async settle() {
      for (let i = 0; i < 3; i += 1) {
        await new Promise((resolve) => originalSetImmediate(resolve));
      }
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

test('phrases callbacks and text are suppressed during TTS without interruption support', async () => {
  const env = installFakeEnvironment({
    fetch: (call, options, url) => {
      if (url === '/speech/synthesis') {
        return Promise.resolve(synthesisResponse(true));
      }
      return Promise.resolve(jsonResponse(makeCapabilities({
        stt: true,
        interrupt: false,
        phrases: true,
        phrasesProfile: 'commands',
        tts: true
      })));
    }
  });
  const finals = [];
  const phraseEvents = [];
  const controller = SpeechClient.createSpeechController({
    capabilityUrl: '/api/speech/capability',
    stt: { enabled: true, onFinal: (text) => finals.push(text) },
    phrases: { profile: 'commands', onPhrase: (event) => phraseEvents.push(event) },
    tts: { enabled: true }
  });
  try {
    const started = controller.start();
    await env.settle();
    const socket = env.websockets[0];
    assert.deepEqual(socket.protocols, ['speech.v1', 'bearer.phrases-token']);
    socket.emitOpen();
    socket.emitMessage({
      type: 'ready',
      mode: 'phrases',
      modes: ['phrases'],
      phraseProfile: 'commands'
    });
    assert.equal((await started).mode, 'phrases');

    const speaking = controller.speak('Reading aloud.');
    speaking.catch(() => {});
    await env.settle();
    assert.equal(controller.status().speaking, true);
    assert.equal(controller.status().mode, 'phrases');

    socket.emitMessage({ type: 'partial', text: 'ignored' });
    socket.emitMessage({ type: 'final', text: 'ignored' });
    socket.emitMessage({ type: 'phrase', profile: 'commands', id: 'ignored', phrase: 'ignored' });
    await env.settle();
    assert.deepEqual(finals, []);
    assert.deepEqual(phraseEvents, []);

    controller.stopSpeaking();
    await env.settle();
    await assert.rejects(speaking, (error) => error.code === 'interrupted');
    socket.emitMessage({ type: 'final', text: 'resumed' });
    socket.emitMessage({ type: 'phrase', profile: 'commands', id: 'resumed', phrase: 'resumed' });
    await env.settle();
    assert.deepEqual(finals, ['resumed']);
    assert.deepEqual(phraseEvents, [{ profile: 'commands', id: 'resumed', phrase: 'resumed' }]);
  } finally {
    controller.stop();
    env.restore();
  }
});

test('a repeated ready mismatch halts recognition while TTS remains usable', async () => {
  let capabilityCalls = 0;
  const env = installFakeEnvironment({
    fetch: (call, options, url) => {
      if (url === '/speech/synthesis') {
        return Promise.resolve(synthesisResponse(false));
      }
      capabilityCalls += 1;
      if (capabilityCalls === 1) {
        return Promise.resolve(jsonResponse(makeCapabilities({
          stt: true,
          interrupt: false,
          phrases: true,
          phrasesProfile: 'commands',
          tts: true
        })));
      }
      return Promise.resolve(jsonResponse(makeCapabilities({
        stt: true,
        interrupt: false,
        phrases: false,
        tts: true
      })));
    }
  });
  const notices = [];
  const controller = SpeechClient.createSpeechController({
    capabilityUrl: '/api/speech/capability',
    stt: { enabled: true },
    phrases: { profile: 'commands' },
    tts: { enabled: true },
    onNotice: (notice) => notices.push(notice)
  });
  try {
    const started = controller.start();
    await env.settle();
    const firstSocket = env.websockets[0];
    firstSocket.emitOpen();
    firstSocket.emitMessage({
      type: 'ready',
      mode: 'phrases',
      modes: ['phrases'],
      phraseProfile: 'wrong'
    });
    await env.settle();
    assert.equal(env.websockets.length, 2);
    const secondSocket = env.websockets[1];
    assert.deepEqual(secondSocket.protocols, ['speech.v1', 'bearer.stt-token']);
    secondSocket.emitOpen();
    assert.equal(sentControls(secondSocket)[0].mode, 'stt');
    secondSocket.emitMessage({
      type: 'ready',
      mode: 'stt',
      modes: ['stt'],
      phraseProfile: 'not-allowed'
    });
    const status = await started;
    assert.equal(env.websockets.length, 2);
    assert.equal(status.started, true);
    assert.equal(status.stt, false);
    assert.equal(status.phrases, false);
    assert.equal(status.tts, true);
    assert.equal(status.speech, true);
    assert.equal(status.mode, null);
    assert.equal(notices.filter((n) => n.code === 'phrase_profile_mismatch').length, 2);
    assert.equal(notices.some((n) => n.code === 'recognition_unavailable' && n.feature === 'recognition'), true);
    assert.equal(env.pending(500), 0);

    await controller.speak('Still usable.');
    const synthesis = env.fetchRequests.find((request) => request.url === '/speech/synthesis');
    assert.ok(synthesis);
    assert.equal(controller.status().speaking, false);
  } finally {
    controller.stop();
    env.restore();
  }
});
