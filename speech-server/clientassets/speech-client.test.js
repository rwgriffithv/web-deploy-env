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
    kws: {
      token: 'kws-token',
      expiresAt: 1760000000,
      keywordProfile: 'interrupt',
      maxSessionSeconds: 600
    },
    tts: { token: 'tts-token', expiresAt: 1760000000, maxChars: 1000, maxRequests: 100 },
    modes: ['stt', 'kws']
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
    () => helpers.normalizeConfig({ capabilityUrl: '/api/speech/capability', kws: { profile: 'Bad Profile' } }),
    /profile/
  );
  const config = helpers.normalizeConfig({
    capabilityUrl: '/api/speech/capability',
    capabilityHeaders: { 'X-CSRF-Token': 'csrf' },
    stt: { enabled: true },
    kws: { profile: 'interrupt' },
    tts: { enabled: true }
  });
  assert.equal(config.stt.enabled, true);
  assert.equal(config.kws.enabled, true);
  assert.equal(config.kws.duringTts, true);
  assert.equal(config.tts.interrupt, true);
  assert.equal(config.capabilityHeaders['X-CSRF-Token'], 'csrf');
});

test('parseCapabilityResponse accepts the contract and read-aloud TTS-only shape', () => {
  const parsed = helpers.parseCapabilityResponse(validCapabilities());
  assert.deepEqual(parsed.modes, ['stt', 'kws']);
  assert.equal(parsed.kws.keywordProfile, 'interrupt');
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
    { modes: ['stt', 'kws'] },
    { stt: { token: 't', expiresAt: 1, maxSessionSeconds: 1 }, modes: [] },
    { modes: ['stt'] },
    { ...validCapabilities(), extra: true },
    { ...validCapabilities(), tts: { token: 't', expiresAt: 1, maxChars: 0, maxRequests: 1 } },
    { ...validCapabilities(), kws: { token: 't', expiresAt: 1, keywordProfile: 'BAD', maxSessionSeconds: 1 } },
    { ...validCapabilities(), modes: ['stt', 'stt', 'kws'] },
    { tts: { token: 't', expiresAt: 1, maxChars: 1, maxRequests: 1 }, modes: ['kws'] }
  ];
  for (const value of cases) {
    assert.throws(() => helpers.parseCapabilityResponse(value), (error) => {
      assert.equal(error.code, 'invalid_capability_response');
      return true;
    });
  }
});

test('decideFeatureSupport disables only the features lacking Opus support', () => {
  const all = { stt: true, kws: true, tts: true };
  const captureOnly = helpers.decideFeatureSupport(all, { capture: true, playback: false });
  assert.deepEqual({ stt: captureOnly.stt, kws: captureOnly.kws, tts: captureOnly.tts }, { stt: true, kws: true, tts: false });
  assert.equal(captureOnly.notices.length, 1);
  assert.equal(captureOnly.notices[0].code, 'opus_playback_unsupported');
  assert.equal(captureOnly.notices[0].feature, 'tts');

  const playbackOnly = helpers.decideFeatureSupport(all, { capture: false, playback: true });
  assert.deepEqual({ stt: playbackOnly.stt, kws: playbackOnly.kws, tts: playbackOnly.tts }, { stt: false, kws: false, tts: true });
  assert.deepEqual(playbackOnly.notices.map((n) => n.code), ['opus_capture_unsupported', 'opus_capture_unsupported']);
  assert.deepEqual(playbackOnly.notices.map((n) => n.feature), ['stt', 'kws']);

  const none = helpers.decideFeatureSupport(all, { capture: false, playback: false });
  assert.deepEqual({ stt: none.stt, kws: none.kws, tts: none.tts }, { stt: false, kws: false, tts: false });
  assert.equal(none.notices.length, 3);
});

test('applyCapabilities intersects configuration, minted capabilities, and profile', () => {
  const config = helpers.normalizeConfig({
    capabilityUrl: '/api/speech/capability',
    stt: {},
    kws: { profile: 'interrupt' },
    tts: {}
  });
  const parsed = helpers.parseCapabilityResponse(validCapabilities());
  const applied = helpers.applyCapabilities({ stt: true, kws: true, tts: true }, config, parsed);
  assert.equal(applied.stt, true);
  assert.equal(applied.kws, true);
  assert.equal(applied.tts, true);
  assert.equal(applied.keywordProfile, 'interrupt');
  assert.equal(applied.notices.length, 0);

  const wrongProfile = helpers.normalizeConfig({
    capabilityUrl: '/api/speech/capability',
    stt: {},
    kws: { profile: 'media' }
  });
  const mismatched = helpers.applyCapabilities({ stt: true, kws: true, tts: false }, wrongProfile, parsed);
  assert.equal(mismatched.kws, false);
  assert.equal(mismatched.notices[0].code, 'keyword_profile_mismatch');

  const missing = helpers.applyCapabilities({ stt: true, kws: true, tts: true }, config, { modes: [] });
  assert.deepEqual(missing.notices.map((n) => n.code), ['capability_missing', 'capability_missing', 'capability_missing']);
  assert.equal(missing.stt || missing.kws || missing.tts, false);
});

test('buildRecognitionUrl maps same-origin http(s) to ws(s)', () => {
  assert.equal(helpers.buildRecognitionUrl('https://dev.example/terminal'), 'wss://dev.example/speech/recognition');
  assert.equal(helpers.buildRecognitionUrl('http://localhost:8080/x'), 'ws://localhost:8080/speech/recognition');
  assert.throws(() => helpers.buildRecognitionUrl('file:///tmp/x'), /http or https/);
  assert.throws(() => helpers.buildRecognitionUrl(''), /page URL/);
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

test('spoken-window echo guard matches only words in the spoken text', () => {
  assert.equal(helpers.matchesSpokenText('stop', 'stop', 'Please stop the music.'), true);
  assert.equal(helpers.matchesSpokenText('cancel', 'cancel', 'Please stop the music.'), false);
  assert.equal(helpers.matchesSpokenText('stop', 'stop the music', 'Please stop the music.'), true);
  assert.equal(helpers.matchesSpokenText('stop', 'stop', 'Stopwatch is ready.'), false);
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
    kws: { profile: 'interrupt' },
    tts: { enabled: true },
    onNotice: (notice) => notices.push(notice)
  });
  const status = await controller.start();
  assert.equal(status.started, false);
  assert.equal(status.speech, false);
  assert.equal(status.stt, false);
  assert.equal(status.kws, false);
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
    const gate = Promise.withResolvers();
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
