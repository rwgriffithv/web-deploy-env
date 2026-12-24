/*
 * speech.v1 shared browser client.
 *
 * Plain strict-mode IIFE with no build step. The speech service owns this
 * source, embeds it, and serves it at /speech/client/v1/. Consumers load that
 * versioned route; they do not vendor or re-bundle a copy.
 *
 * One codec: Opus. Capture uses AudioEncoder at 48 kHz mono; playback uses
 * AudioDecoder at 48 kHz mono. There is no PCM16 path and no browser speech
 * fallback. When required WebCodecs Opus support is unavailable, the affected
 * speech feature is disabled with a notice.
 */
(function (global) {
  'use strict';

  var CURRENT_SCRIPT_SRC = '';
  if (typeof document !== 'undefined' && document.currentScript && document.currentScript.src) {
    CURRENT_SCRIPT_SRC = document.currentScript.src;
  }

  var PROTOCOL_VERSION = 1;
  var OPUS_SAMPLE_RATE = 48000;
  var CAPTURE_FRAME_SAMPLES = 960;
  var CAPTURE_FRAME_MS = 20;
  var CAPTURE_BITRATE = 24000;
  var SYNTHESIS_CONTENT_TYPE = 'application/vnd.speech.opus-frames';
  var SYNTHESIS_FRAME_BYTES = 4;
  var SYNTHESIS_MAX_FRAME_BYTES = 16 * 1024 * 1024 - 1;
  var MAX_WS_BUFFERED_BYTES = 64 * 1024;
  var MAX_ENCODER_QUEUE = 8;
  var MAX_GAP_DROPPED_MS = 3600 * 1000;
  // Keep the application heartbeat below short proxy idle timers. Cloudflare
  // WARP proxy mode closes an idle connection after roughly 10 seconds.
  var PING_INTERVAL_MS = 5000;
  var MAX_MISSED_PONGS = 2;
  var RECONNECT_BASE_MS = 500;
  var RECONNECT_MAX_MS = 10000;
  var START_TIMEOUT_MS = 15000;
  var PLAYBACK_JITTER_SECONDS = 0.05;
  var TTS_BUSY_RETRIES = 2;
  var TTS_BUSY_DELAY_MS = 750;
  var MAX_TTS_ERROR_BODY_BYTES = 64 * 1024;
  var PHRASE_PROFILE_PATTERN = /^[a-z][a-z0-9_-]{0,31}$/;
  var DEFAULT_WORKLET_URL = '/speech/client/v1/capture-worklet.js';

  function speechError(code, message, extra) {
    var error = new Error(message || code);
    error.code = code;
    error.name = code === 'aborted' || code === 'interrupted' ? 'AbortError' : 'SpeechClientError';
    if (extra) {
      Object.keys(extra).forEach(function (key) {
        error[key] = extra[key];
      });
    }
    return error;
  }

  function isObject(value) {
    return value !== null && typeof value === 'object' && !Array.isArray(value);
  }

  function isPositiveNumber(value) {
    return typeof value === 'number' && isFinite(value) && value > 0;
  }

  function isPositiveInteger(value) {
    return typeof value === 'number' && isFinite(value) && value > 0 && Math.floor(value) === value;
  }

  function assertKnownKeys(value, allowed, where) {
    Object.keys(value).forEach(function (key) {
      if (allowed.indexOf(key) === -1) {
        throw speechError('invalid_capability_response', where + ' has an unknown field.');
      }
    });
  }

  function invoke(callback, value) {
    if (typeof callback !== 'function') {
      return;
    }
    try {
      callback(value);
    } catch (error) {
      // Application callbacks must not tear down the transport state machine.
    }
  }

  // Recognition features share capture, connection, and reconnect lifecycle.
  // Phrases is a recognition feature even though it can work without stt.
  function hasRecognition(flags) {
    return !!(flags && (flags.stt || flags.phrases || flags.interrupt));
  }

  function parseCapabilityResponse(raw) {
    if (!isObject(raw)) {
      throw speechError('invalid_capability_response', 'Capability response must be an object.');
    }
    assertKnownKeys(raw, ['stt', 'interrupt', 'phrases', 'tts', 'modes'], 'Capability response');
    if (!Array.isArray(raw.modes)) {
      throw speechError('invalid_capability_response', 'Capability response modes must be an array.');
    }
    var modes = [];
    raw.modes.forEach(function (mode) {
      if (mode !== 'stt' && mode !== 'interrupt' && mode !== 'phrases') {
        throw speechError('invalid_capability_response', 'Capability response has an invalid mode.');
      }
      if (modes.indexOf(mode) !== -1) {
        throw speechError('invalid_capability_response', 'Capability response repeats a mode.');
      }
      modes.push(mode);
    });

    var parsed = { modes: modes };
    if (raw.stt !== undefined) {
      if (!isObject(raw.stt)) {
        throw speechError('invalid_capability_response', 'Capability response stt must be an object.');
      }
      assertKnownKeys(raw.stt, ['token', 'expiresAt', 'maxSessionSeconds'], 'Capability response stt');
      if (typeof raw.stt.token !== 'string' || raw.stt.token === '' ||
          !isPositiveNumber(raw.stt.expiresAt) || !isPositiveNumber(raw.stt.maxSessionSeconds)) {
        throw speechError('invalid_capability_response', 'Capability response stt is invalid.');
      }
      parsed.stt = {
        token: raw.stt.token,
        expiresAt: raw.stt.expiresAt,
        maxSessionSeconds: raw.stt.maxSessionSeconds
      };
    }
    if (raw.interrupt !== undefined) {
      if (!isObject(raw.interrupt)) {
        throw speechError('invalid_capability_response', 'Capability response interrupt must be an object.');
      }
      assertKnownKeys(raw.interrupt, ['token', 'expiresAt', 'phraseProfile', 'maxSessionSeconds'], 'Capability response interrupt');
      if (typeof raw.interrupt.token !== 'string' || raw.interrupt.token === '' ||
          !isPositiveNumber(raw.interrupt.expiresAt) || !isPositiveNumber(raw.interrupt.maxSessionSeconds) ||
          typeof raw.interrupt.phraseProfile !== 'string' ||
          !PHRASE_PROFILE_PATTERN.test(raw.interrupt.phraseProfile)) {
        throw speechError('invalid_capability_response', 'Capability response interrupt is invalid.');
      }
      parsed.interrupt = {
        token: raw.interrupt.token,
        expiresAt: raw.interrupt.expiresAt,
        phraseProfile: raw.interrupt.phraseProfile,
        maxSessionSeconds: raw.interrupt.maxSessionSeconds
      };
    }
    if (raw.phrases !== undefined) {
      if (!isObject(raw.phrases)) {
        throw speechError('invalid_capability_response', 'Capability response phrases must be an object.');
      }
      assertKnownKeys(raw.phrases, ['token', 'expiresAt', 'phraseProfile', 'maxSessionSeconds'], 'Capability response phrases');
      if (typeof raw.phrases.token !== 'string' || raw.phrases.token === '' ||
          !isPositiveNumber(raw.phrases.expiresAt) || !isPositiveNumber(raw.phrases.maxSessionSeconds) ||
          typeof raw.phrases.phraseProfile !== 'string' ||
          !PHRASE_PROFILE_PATTERN.test(raw.phrases.phraseProfile)) {
        throw speechError('invalid_capability_response', 'Capability response phrases is invalid.');
      }
      parsed.phrases = {
        token: raw.phrases.token,
        expiresAt: raw.phrases.expiresAt,
        phraseProfile: raw.phrases.phraseProfile,
        maxSessionSeconds: raw.phrases.maxSessionSeconds
      };
    }
    if (raw.tts !== undefined) {
      if (!isObject(raw.tts)) {
        throw speechError('invalid_capability_response', 'Capability response tts must be an object.');
      }
      assertKnownKeys(raw.tts, ['token', 'expiresAt', 'maxChars', 'maxRequests'], 'Capability response tts');
      if (typeof raw.tts.token !== 'string' || raw.tts.token === '' ||
          !isPositiveNumber(raw.tts.expiresAt) ||
          !isPositiveInteger(raw.tts.maxChars) || !isPositiveInteger(raw.tts.maxRequests)) {
        throw speechError('invalid_capability_response', 'Capability response tts is invalid.');
      }
      parsed.tts = {
        token: raw.tts.token,
        expiresAt: raw.tts.expiresAt,
        maxChars: raw.tts.maxChars,
        maxRequests: raw.tts.maxRequests
      };
    }

    // The modes array is authoritative: a recognition capability without its
    // mode, or a mode without its capability, is drift and fails closed.
    if (!!parsed.stt !== (modes.indexOf('stt') !== -1) ||
        !!parsed.interrupt !== (modes.indexOf('interrupt') !== -1) ||
        !!parsed.phrases !== (modes.indexOf('phrases') !== -1)) {
      throw speechError('invalid_capability_response', 'Capability response modes do not match its capabilities.');
    }
    return parsed;
  }

  function decideFeatureSupport(enabled, support) {
    var result = {
      stt: !!enabled.stt,
      phrases: !!enabled.phrases,
      interrupt: !!enabled.interrupt,
      tts: !!enabled.tts,
      notices: []
    };
    if (!support.capture) {
      if (result.stt) {
        result.stt = false;
        result.notices.push({
          code: 'opus_capture_unsupported',
          feature: 'stt',
          message: 'Speech recognition requires Opus audio capture, which this browser does not support.'
        });
      }
      if (result.phrases) {
        result.phrases = false;
        result.notices.push({
          code: 'opus_capture_unsupported',
          feature: 'phrases',
          message: 'Phrase matching requires Opus audio capture, which this browser does not support.'
        });
      }
      if (result.interrupt) {
        result.interrupt = false;
        result.notices.push({
          code: 'opus_capture_unsupported',
          feature: 'interrupt',
          message: 'Interruption requires Opus audio capture, which this browser does not support.'
        });
      }
    }
    if (!support.playback && result.tts) {
      result.tts = false;
      result.notices.push({
        code: 'opus_playback_unsupported',
        feature: 'tts',
        message: 'Reading replies requires Opus playback, which this browser does not support.'
      });
    }
    return result;
  }

  function applyCapabilities(enabled, config, capabilities) {
    var result = {
      stt: false,
      phrases: false,
      interrupt: false,
      tts: false,
      sttCapability: null,
      phrasesCapability: null,
      interruptCapability: null,
      ttsCapability: null,
      phrasesMismatch: false,
      notices: []
    };
    if (enabled.stt) {
      if (capabilities.stt && capabilities.modes.indexOf('stt') !== -1) {
        result.stt = true;
        result.sttCapability = capabilities.stt;
      } else {
        result.notices.push({
          code: 'capability_missing',
          feature: 'stt',
          message: 'Speech recognition is not available for this deployment.'
        });
      }
    }
    if (enabled.phrases) {
      if (!capabilities.phrases || capabilities.modes.indexOf('phrases') === -1) {
        result.notices.push({
          code: 'phrase_profile_unavailable',
          feature: 'phrases',
          message: 'Phrase matching is not available for this deployment.'
        });
      } else if (capabilities.phrases.phraseProfile !== config.phrases.profile) {
        result.phrasesMismatch = true;
        result.notices.push({
          code: 'phrase_profile_mismatch',
          feature: 'phrases',
          message: 'Phrase matching was disabled because the requested profile does not match the deployment.'
        });
      } else {
        result.phrases = true;
        result.phrasesCapability = capabilities.phrases;
      }
    }
    if (enabled.interrupt) {
      if (!capabilities.interrupt || capabilities.modes.indexOf('interrupt') === -1) {
        result.notices.push({
          code: 'capability_missing',
          feature: 'interrupt',
          message: 'Interruption is not available for this deployment.'
        });
      } else if (config.interrupt.profile && config.interrupt.profile !== capabilities.interrupt.phraseProfile) {
        result.notices.push({
          code: 'phrase_profile_mismatch',
          feature: 'interrupt',
          message: 'Interruption was disabled because the configured profile does not match the deployment.'
        });
      } else {
        result.interrupt = true;
        result.interruptCapability = capabilities.interrupt;
      }
    }
    if (enabled.tts) {
      if (capabilities.tts) {
        result.tts = true;
        result.ttsCapability = capabilities.tts;
      } else {
        result.notices.push({
          code: 'capability_missing',
          feature: 'tts',
          message: 'Reading replies is not available for this deployment.'
        });
      }
    }
    return result;
  }

  function normalizeConfig(options) {
    if (!isObject(options)) {
      throw speechError('invalid_config', 'Speech controller options must be an object.');
    }
    Object.keys(options).forEach(function (key) {
      if (['capabilityUrl', 'capabilityHeaders', 'workletUrl', 'onNotice', 'stt', 'interrupt', 'phrases', 'tts'].indexOf(key) === -1) {
        throw speechError('invalid_config', 'Speech controller options contain an unknown field.');
      }
    });
    if (typeof options.capabilityUrl !== 'string' || options.capabilityUrl === '') {
      throw speechError('invalid_config', 'Speech controller requires a capabilityUrl.');
    }
    var config = {
      capabilityUrl: options.capabilityUrl,
      capabilityHeaders: {},
      workletUrl: typeof options.workletUrl === 'string' ? options.workletUrl : '',
      onNotice: options.onNotice,
      stt: { enabled: false, onPartial: null, onFinal: null },
      interrupt: { enabled: false, profile: '', duringTts: true, onPhrase: null },
      phrases: { enabled: false, profile: '', onPhrase: null },
      tts: { enabled: false, interrupt: true, onError: null }
    };
    if (options.capabilityHeaders !== undefined) {
      if (!isObject(options.capabilityHeaders)) {
        throw speechError('invalid_config', 'capabilityHeaders must be an object.');
      }
      Object.keys(options.capabilityHeaders).forEach(function (name) {
        if (typeof options.capabilityHeaders[name] !== 'string') {
          throw speechError('invalid_config', 'capabilityHeaders values must be strings.');
        }
        config.capabilityHeaders[name] = options.capabilityHeaders[name];
      });
    }
    if (options.onNotice !== undefined && typeof options.onNotice !== 'function') {
      throw speechError('invalid_config', 'onNotice must be a function.');
    }
    if (options.stt !== undefined) {
      if (!isObject(options.stt)) {
        throw speechError('invalid_config', 'stt must be an object.');
      }
      if (options.stt.onPartial !== undefined && typeof options.stt.onPartial !== 'function') {
        throw speechError('invalid_config', 'stt.onPartial must be a function.');
      }
      if (options.stt.onFinal !== undefined && typeof options.stt.onFinal !== 'function') {
        throw speechError('invalid_config', 'stt.onFinal must be a function.');
      }
      config.stt.enabled = options.stt.enabled !== false;
      config.stt.onPartial = options.stt.onPartial || null;
      config.stt.onFinal = options.stt.onFinal || null;
    }
    if (options.interrupt !== undefined) {
      if (!isObject(options.interrupt)) {
        throw speechError('invalid_config', 'interrupt must be an object.');
      }
      if (options.interrupt.profile !== undefined &&
          (typeof options.interrupt.profile !== 'string' || !PHRASE_PROFILE_PATTERN.test(options.interrupt.profile))) {
        throw speechError('invalid_config', 'interrupt.profile is invalid.');
      }
      if (options.interrupt.onPhrase !== undefined && typeof options.interrupt.onPhrase !== 'function') {
        throw speechError('invalid_config', 'interrupt.onPhrase must be a function.');
      }
      config.interrupt.enabled = options.interrupt.enabled !== false;
      config.interrupt.profile = options.interrupt.profile || '';
      config.interrupt.duringTts = options.interrupt.duringTts !== false;
      config.interrupt.onPhrase = options.interrupt.onPhrase || null;
    }
    if (options.phrases !== undefined) {
      if (!isObject(options.phrases)) {
        throw speechError('invalid_config', 'phrases must be an object.');
      }
      Object.keys(options.phrases).forEach(function (key) {
        if (['enabled', 'profile', 'onPhrase'].indexOf(key) === -1) {
          throw speechError('invalid_config', 'phrases contains an unknown field.');
        }
      });
      if (options.phrases.onPhrase !== undefined && typeof options.phrases.onPhrase !== 'function') {
        throw speechError('invalid_config', 'phrases.onPhrase must be a function.');
      }
      if (options.phrases.profile !== undefined &&
          (typeof options.phrases.profile !== 'string' || !PHRASE_PROFILE_PATTERN.test(options.phrases.profile))) {
        throw speechError('invalid_config', 'phrases.profile is invalid.');
      }
      var phrasesEnabled = options.phrases.enabled !== false;
      if (phrasesEnabled && typeof options.phrases.profile !== 'string') {
        throw speechError('invalid_config', 'phrases.profile is required when phrases is enabled.');
      }
      config.phrases.enabled = phrasesEnabled;
      config.phrases.profile = options.phrases.profile || '';
      config.phrases.onPhrase = options.phrases.onPhrase || null;
    }
    if (options.tts !== undefined) {
      if (!isObject(options.tts)) {
        throw speechError('invalid_config', 'tts must be an object.');
      }
      if (options.tts.onError !== undefined && typeof options.tts.onError !== 'function') {
        throw speechError('invalid_config', 'tts.onError must be a function.');
      }
      config.tts.enabled = options.tts.enabled !== false;
      config.tts.interrupt = options.tts.interrupt !== false;
      config.tts.onError = options.tts.onError || null;
    }
    return config;
  }

  function buildRecognitionUrl(locationHref) {
    if (typeof locationHref !== 'string' || locationHref === '') {
      throw speechError('invalid_location', 'Speech recognition requires a page URL.');
    }
    var url = new URL('/speech/recognition', locationHref);
    if (url.protocol === 'https:') {
      url.protocol = 'wss:';
    } else if (url.protocol === 'http:') {
      url.protocol = 'ws:';
    } else {
      throw speechError('invalid_location', 'Speech recognition requires an http or https page.');
    }
    return url.toString();
  }

  function resolveWorkletUrl(override, locationHref, scriptSrc) {
    if (override) {
      return new URL(override, locationHref || 'https://localhost/').toString();
    }
    var source = scriptSrc === undefined ? CURRENT_SCRIPT_SRC : scriptSrc;
    if (source) {
      var scriptUrl = new URL(source);
      var workletUrl = new URL('capture-worklet.js', scriptUrl);
      // The consumer's cache-busting version belongs to the whole client asset
      // set, not just the bootstrap script.
      var version = scriptUrl.searchParams.get('v');
      if (version) {
        workletUrl.searchParams.set('v', version);
      }
      return workletUrl.toString();
    }
    return DEFAULT_WORKLET_URL;
  }

  function captureEncoderConfig() {
    return {
      codec: 'opus',
      sampleRate: OPUS_SAMPLE_RATE,
      numberOfChannels: 1,
      bitrate: CAPTURE_BITRATE,
      opus: { frameDuration: CAPTURE_FRAME_MS * 1000 }
    };
  }

  function decoderConfig() {
    return { codec: 'opus', sampleRate: OPUS_SAMPLE_RATE, numberOfChannels: 1 };
  }

  async function detectCaptureSupport(env) {
    if (typeof env.AudioContext !== 'function' && typeof env.webkitAudioContext !== 'function') {
      return false;
    }
    if (typeof env.AudioEncoder !== 'function' || typeof env.AudioData !== 'function' ||
        typeof env.AudioWorkletNode !== 'function') {
      return false;
    }
    if (!env.navigator || !env.navigator.mediaDevices ||
        typeof env.navigator.mediaDevices.getUserMedia !== 'function') {
      return false;
    }
    if (typeof env.AudioEncoder.isConfigSupported !== 'function') {
      return false;
    }
    try {
      var supported = await env.AudioEncoder.isConfigSupported(captureEncoderConfig());
      return !!(supported && supported.supported);
    } catch (error) {
      return false;
    }
  }

  async function detectPlaybackSupport(env) {
    if (typeof env.AudioContext !== 'function' && typeof env.webkitAudioContext !== 'function') {
      return false;
    }
    if (typeof env.AudioDecoder !== 'function' || typeof env.AudioData !== 'function' ||
        typeof env.EncodedAudioChunk !== 'function') {
      return false;
    }
    if (typeof env.AudioDecoder.isConfigSupported !== 'function') {
      return false;
    }
    try {
      var supported = await env.AudioDecoder.isConfigSupported(decoderConfig());
      return !!(supported && supported.supported);
    } catch (error) {
      return false;
    }
  }

  function createSynthesisParser() {
    var buffer = new Uint8Array(0);
    var complete = false;

    function append(chunk) {
      if (!(chunk instanceof Uint8Array)) {
        chunk = new Uint8Array(chunk);
      }
      if (chunk.length === 0) {
        return;
      }
      var merged = new Uint8Array(buffer.length + chunk.length);
      merged.set(buffer, 0);
      merged.set(chunk, buffer.length);
      buffer = merged;
    }

    function push(chunk) {
      append(chunk);
      var frames = [];
      while (buffer.length >= SYNTHESIS_FRAME_BYTES) {
        if (complete) {
          throw speechError('invalid_synthesis_frame', 'Synthesis stream continued after its complete frame.');
        }
        var kind = buffer[0];
        var length = (buffer[1] << 16) | (buffer[2] << 8) | buffer[3];
        if (length > SYNTHESIS_MAX_FRAME_BYTES) {
          throw speechError('invalid_synthesis_frame', 'Synthesis frame is too large.');
        }
        if (buffer.length < SYNTHESIS_FRAME_BYTES + length) {
          break;
        }
        var payload = buffer.slice(SYNTHESIS_FRAME_BYTES, SYNTHESIS_FRAME_BYTES + length);
        buffer = buffer.slice(SYNTHESIS_FRAME_BYTES + length);
        if (kind === 0x01) {
          if (length === 0) {
            throw speechError('invalid_synthesis_frame', 'Synthesis audio frame is empty.');
          }
          frames.push({ type: 'audio', payload: payload });
        } else if (kind === 0x02) {
          if (length !== 0) {
            throw speechError('invalid_synthesis_frame', 'Synthesis complete frame has a payload.');
          }
          complete = true;
          frames.push({ type: 'complete', payload: payload });
        } else if (kind === 0x03) {
          frames.push({ type: 'error', payload: payload });
        } else {
          throw speechError('invalid_synthesis_frame', 'Synthesis frame type is invalid.');
        }
      }
      return frames;
    }

    function finish() {
      if (buffer.length !== 0) {
        throw speechError('truncated_stream', 'Synthesis stream ended inside a frame.');
      }
      if (!complete) {
        throw speechError('truncated_stream', 'Synthesis stream ended before its complete frame.');
      }
    }

    return { push: push, finish: finish };
  }

  function createSpeechController(options) {
    var config = normalizeConfig(options);
    var lifecycle = 0;
    var starting = null;
    var started = false;
    var feature = { stt: false, phrases: false, interrupt: false, tts: false };
    var selected = { stt: null, phrases: null, interrupt: null, tts: null };
    var gatedFeatures = { stt: false, phrases: false, interrupt: false, tts: false };
    var notices = [];
    var aecOk = false;
    var monitorDuringTts = false;
    // A minted or ready profile mismatch disables phrases for the rest of this
    // controller instance. Recreating the controller (or reloading the page)
    // resets it; stop/start does not silently re-request a mismatched profile.
    var phrasesMismatchTerminal = false;

    var audioCtx = null;
    var mediaStream = null;
    var micSource = null;
    var captureNode = null;
    var silentGain = null;
    var micTrack = null;
    var encoder = null;
    var encoderFailed = false;
    var sampleClockUs = 0;
    var droppedMs = 0;

    var recognition = {
      connection: null,
      reconnectTimer: 0,
      reconnectAttempt: 0,
      halted: false,
      disconnectNotice: false
    };

    var ttsActive = false;
    var activePlayback = null;

    function emitNotice(notice) {
      notices.push(notice);
      invoke(config.onNotice, notice);
    }

    function newRecoveryState() {
      return {
        preReadyAttempts: 0,
        readyMismatchAttempts: 0,
        suppressed: { stt: false, phrases: false, interrupt: false }
      };
    }

    function effectiveEnabled(suppressed) {
      var blocked = suppressed || { stt: false, phrases: false, interrupt: false };
      return {
        stt: gatedFeatures.stt && !blocked.stt,
        phrases: gatedFeatures.phrases && !phrasesMismatchTerminal && !blocked.phrases,
        interrupt: gatedFeatures.interrupt && !blocked.interrupt,
        tts: gatedFeatures.tts
      };
    }

    function applyFetchedCapabilities(enabled, capabilities) {
      var applied = applyCapabilities(enabled, config, capabilities);
      if (applied.phrasesMismatch) {
        phrasesMismatchTerminal = true;
      }
      applied.notices.forEach(emitNotice);
      feature = {
        stt: applied.stt,
        phrases: applied.phrases,
        interrupt: applied.interrupt,
        tts: applied.tts
      };
      selected = {
        stt: applied.sttCapability,
        phrases: applied.phrasesCapability,
        interrupt: applied.interruptCapability,
        tts: applied.ttsCapability
      };
      monitorDuringTts = aecOk && feature.interrupt && config.interrupt.duringTts;
      return applied;
    }

    function stopRecognitionState() {
      feature.stt = false;
      feature.phrases = false;
      feature.interrupt = false;
      selected.stt = null;
      selected.phrases = null;
      selected.interrupt = null;
      monitorDuringTts = false;
      stopCapture();
      recognition.halted = true;
      started = feature.tts;
    }

    function disableRecognition(code, message) {
      if (!hasRecognition(feature)) {
        return;
      }
      var hasTts = feature.tts;
      feature.stt = false;
      feature.phrases = false;
      feature.interrupt = false;
      selected.stt = null;
      selected.phrases = null;
      selected.interrupt = null;
      monitorDuringTts = false;
      recognition.halted = true;
      stopCapture();
      if (hasTts) {
        started = true;
        emitNotice({ code: code, feature: 'recognition', message: message });
      } else {
        started = false;
        emitNotice({ code: code, feature: 'speech', message: message });
      }
    }

    function getAudioContext() {
      if (audioCtx && audioCtx.state !== 'closed') {
        return audioCtx;
      }
      var Ctor = global.AudioContext || global.webkitAudioContext;
      if (typeof Ctor !== 'function') {
        throw speechError('audio_unavailable', 'Web Audio is not available.');
      }
      try {
        audioCtx = new Ctor({ latencyHint: 'interactive', sampleRate: OPUS_SAMPLE_RATE });
      } catch (error) {
        audioCtx = new Ctor({ latencyHint: 'interactive' });
      }
      return audioCtx;
    }

    async function ensureAudioRunning() {
      var ctx = getAudioContext();
      if (ctx.state === 'suspended' && typeof ctx.resume === 'function') {
        try {
          await ctx.resume();
        } catch (error) {
          // Playback or capture will surface its own failure.
        }
      }
      return ctx;
    }

    function computeDesiredMode() {
      if (!hasRecognition(feature)) {
        return null;
      }
      if (ttsActive && monitorDuringTts && feature.interrupt) {
        return 'interrupt';
      }
      if (feature.phrases) {
        return 'phrases';
      }
      if (feature.stt) {
        return 'stt';
      }
      if (feature.interrupt) {
        return 'interrupt';
      }
      return null;
    }

    function interruptReachable() {
      if (!feature.interrupt || !selected.interrupt) {
        return false;
      }
      if (!feature.phrases && !feature.stt) {
        return true;
      }
      return !!(feature.tts && monitorDuringTts);
    }

    function shouldSendAudio() {
      return started && !encoderFailed && !(ttsActive && !monitorDuringTts) &&
        recognition.connection !== null && recognition.connection.ready &&
        !recognition.connection.switching &&
        recognition.connection.ws.readyState === 1;
    }

    function sendControl(connection, message) {
      if (!connection || connection.ws.readyState !== 1) {
        return;
      }
      try {
        connection.ws.send(JSON.stringify(message));
      } catch (error) {
        // The close handler drives reconnection.
      }
    }

    function syncMode() {
      var desired = computeDesiredMode();
      var connection = recognition.connection;
      if (!desired || !connection || connection.ws.readyState !== 1 ||
          !connection.ready || connection.switching) {
        return;
      }
      if (connection.mode === desired) {
        return;
      }
      connection.switching = true;
      connection.expectedMode = desired;
      sendControl(connection, { type: 'mode', mode: desired });
    }

    function startPing(connection) {
      if (connection.pingTimer) {
        return;
      }
      connection.pingTimer = global.setInterval(function () {
        if (recognition.connection !== connection || connection.ws.readyState !== 1) {
          return;
        }
        if (connection.awaitingPongId !== null) {
          connection.missedPongs += 1;
          if (connection.missedPongs >= MAX_MISSED_PONGS) {
            try {
              connection.ws.close(4000, 'pong timeout');
            } catch (error) {
              handleSocketClose(connection);
            }
            return;
          }
        }
        connection.pingSequence += 1;
        connection.awaitingPongId = connection.pingSequence;
        sendControl(connection, { type: 'ping', id: connection.pingSequence });
      }, PING_INTERVAL_MS);
    }

    function stopPing(connection) {
      if (connection && connection.pingTimer) {
        global.clearInterval(connection.pingTimer);
        connection.pingTimer = 0;
      }
    }

    function handleEncodedChunk(chunk) {
      if (!started || !shouldSendAudio() || chunk.byteLength === 0) {
        return;
      }
      var connection = recognition.connection;
      var durationMs = chunk.duration && chunk.duration > 0
        ? Math.max(1, Math.round(chunk.duration / 1000))
        : CAPTURE_FRAME_MS;
      if (connection.ws.bufferedAmount > MAX_WS_BUFFERED_BYTES) {
        droppedMs = Math.min(MAX_GAP_DROPPED_MS, droppedMs + durationMs);
        return;
      }
      if (droppedMs > 0) {
        var dropped = Math.min(droppedMs, MAX_GAP_DROPPED_MS);
        droppedMs = 0;
        sendControl(connection, { type: 'gap', droppedMs: dropped });
      }
      try {
        var bytes = new Uint8Array(chunk.byteLength);
        chunk.copyTo(bytes);
        connection.ws.send(bytes);
      } catch (error) {
        // A send failure is followed by close; reconnection owns recovery.
      }
    }

    function handleEncoderError() {
      if (encoderFailed) {
        return;
      }
      encoderFailed = true;
      emitNotice({
        code: 'capture_failed',
        feature: 'recognition',
        message: 'Speech capture failed; dictation is unavailable.'
      });
      recognition.halted = true;
      if (recognition.connection) {
        try {
          recognition.connection.ws.close(1011, 'capture failed');
        } catch (error) {
          handleSocketClose(recognition.connection);
        }
      }
    }

    function handleCaptureFrame(samples) {
      if (!started || encoderFailed || !(samples instanceof Float32Array) ||
          samples.length !== CAPTURE_FRAME_SAMPLES || !shouldSendAudio()) {
        return;
      }
      if (!encoder || encoder.state !== 'configured') {
        return;
      }
      if (encoder.encodeQueueSize > MAX_ENCODER_QUEUE) {
        droppedMs = Math.min(MAX_GAP_DROPPED_MS, droppedMs + CAPTURE_FRAME_MS);
        return;
      }
      var timestamp = sampleClockUs;
      sampleClockUs += Math.round(samples.length * 1000000 / OPUS_SAMPLE_RATE);
      var audioData;
      try {
        audioData = new global.AudioData({
          format: 'f32-planar',
          sampleRate: OPUS_SAMPLE_RATE,
          numberOfFrames: samples.length,
          numberOfChannels: 1,
          timestamp: timestamp,
          data: samples
        });
        encoder.encode(audioData);
      } catch (error) {
        handleEncoderError();
      } finally {
        if (audioData) {
          try {
            audioData.close();
          } catch (error) {
            // Already closed or unsupported; encoder failure owns the state.
          }
        }
      }
    }

    async function startCapture(gen) {
      var stream;
      try {
        stream = await global.navigator.mediaDevices.getUserMedia({
          audio: {
            echoCancellation: true,
            noiseSuppression: true,
            autoGainControl: true,
            channelCount: 1
          },
          video: false
        });
      } catch (error) {
        throw speechError('microphone_unavailable', 'Microphone access is unavailable.');
      }
      if (gen !== lifecycle) {
        stream.getTracks().forEach(function (track) { track.stop(); });
        throw speechError('aborted', 'Speech start was cancelled.');
      }
      mediaStream = stream;
      micTrack = stream.getAudioTracks()[0];
      if (!micTrack) {
        throw speechError('microphone_unavailable', 'No microphone track is available.');
      }
      var settings = typeof micTrack.getSettings === 'function' ? micTrack.getSettings() : {};
      aecOk = !!(settings && settings.echoCancellation === true);
      if (!aecOk && feature.interrupt && feature.tts) {
        emitNotice({
          code: 'aec_unavailable',
          feature: 'interrupt',
          message: 'Interruption is disabled because echo cancellation is unavailable; dictation remains half-duplex.'
        });
      }
      monitorDuringTts = aecOk && feature.interrupt && config.interrupt.duringTts;

      var track = micTrack;
      track.addEventListener('ended', function () {
        if (gen !== lifecycle || micTrack !== track) {
          return;
        }
        emitNotice({
          code: 'capture_ended',
          feature: 'recognition',
          message: 'The microphone stopped; speech recognition is unavailable.'
        });
        recognition.halted = true;
        stopCapture();
        if (recognition.connection) {
          try {
            recognition.connection.ws.close(1000, 'capture ended');
          } catch (error) {
            handleSocketClose(recognition.connection);
          }
        }
      });

      var ctx = await ensureAudioRunning();
      if (gen !== lifecycle) {
        throw speechError('aborted', 'Speech start was cancelled.');
      }
      try {
        await ctx.audioWorklet.addModule(resolveWorkletUrl(config.workletUrl, global.location && global.location.href));
      } catch (error) {
        throw speechError('capture_unavailable', 'Speech capture could not be started.');
      }
      if (gen !== lifecycle) {
        throw speechError('aborted', 'Speech start was cancelled.');
      }
      micSource = ctx.createMediaStreamSource(stream);
      var node = new global.AudioWorkletNode(ctx, 'speech-capture', {
        numberOfInputs: 1,
        numberOfOutputs: 1,
        outputChannelCount: [1],
        channelCount: 1,
        channelCountMode: 'explicit',
        processorOptions: {
          frameSamples: CAPTURE_FRAME_SAMPLES,
          targetRate: OPUS_SAMPLE_RATE
        }
      });
      captureNode = node;
      node.port.onmessage = function (event) {
        if (gen !== lifecycle || captureNode !== node) {
          return;
        }
        handleCaptureFrame(event.data);
      };
      silentGain = ctx.createGain();
      silentGain.gain.value = 0;
      micSource.connect(captureNode);
      captureNode.connect(silentGain);
      silentGain.connect(ctx.destination);
      var currentEncoder = null;
      currentEncoder = new global.AudioEncoder({
        output: function (chunk) {
          if (gen !== lifecycle || encoder !== currentEncoder) {
            return;
          }
          handleEncodedChunk(chunk);
        },
        error: function () {
          if (gen !== lifecycle || encoder !== currentEncoder) {
            return;
          }
          handleEncoderError();
        }
      });
      encoder = currentEncoder;
      encoder.configure(captureEncoderConfig());
      sampleClockUs = 0;
      droppedMs = 0;
      encoderFailed = false;
    }

    function stopCapture() {
      if (captureNode) {
        try {
          captureNode.port.onmessage = null;
          captureNode.disconnect();
        } catch (error) {
          // Already disconnected.
        }
      }
      if (micSource) {
        try { micSource.disconnect(); } catch (error) { /* already disconnected */ }
      }
      if (silentGain) {
        try { silentGain.disconnect(); } catch (error) { /* already disconnected */ }
      }
      if (encoder) {
        try {
          if (encoder.state !== 'closed') {
            encoder.close();
          }
        } catch (error) {
          // Already closed.
        }
      }
      if (mediaStream) {
        mediaStream.getTracks().forEach(function (track) { track.stop(); });
      }
      captureNode = null;
      micSource = null;
      silentGain = null;
      micTrack = null;
      mediaStream = null;
      encoder = null;
    }

    function featureForMode(mode) {
      if (mode === 'stt' || mode === 'phrases' || mode === 'interrupt') {
        return mode;
      }
      return null;
    }

    function validateReadyEvent(connection, event) {
      var mode = featureForMode(event.mode);
      var expected = featureForMode(connection.expectedMode);
      var failureFeature = mode || expected || featureForMode(connection.startMode) || null;
      if (!mode) {
        return { mode: event.mode, feature: failureFeature, message: 'Ready event has an invalid mode.' };
      }
      if (expected && mode !== expected) {
        return { mode: mode, feature: expected, message: 'Ready mode does not match the requested mode.' };
      }
      if (!Array.isArray(event.modes) || event.modes.indexOf(mode) === -1) {
        return { mode: mode, feature: failureFeature, message: 'Ready mode is not listed in its modes.' };
      }
      var capability = connection.capabilities[mode];
      if (!capability) {
        return { mode: mode, feature: failureFeature, message: 'Ready mode was not presented on this connection.' };
      }
      var profile = event.phraseProfile;
      if (mode === 'stt') {
        if (profile !== undefined && profile !== '') {
          return { mode: mode, feature: failureFeature, message: 'Stt ready must not carry a phrase profile.' };
        }
      } else if (typeof profile !== 'string' || profile !== capability.phraseProfile) {
        return { mode: mode, feature: failureFeature, message: 'Ready phrase profile does not match the selected capability.' };
      }
      return null;
    }

    function detachConnection(connection) {
      if (connection.closed) {
        return false;
      }
      connection.closed = true;
      stopPing(connection);
      if (connection.startTimer) {
        global.clearTimeout(connection.startTimer);
        connection.startTimer = 0;
      }
      if (recognition.connection === connection) {
        recognition.connection = null;
      }
      var ws = connection.ws;
      ws.onopen = null;
      ws.onmessage = null;
      ws.onerror = null;
      ws.onclose = null;
      try {
        ws.close(4000, 'connection reset');
      } catch (error) {
        // Already closed.
      }
      return true;
    }

    function failReady(connection, failure) {
      if (connection.closed) {
        return;
      }
      var reject = connection.rejectReady;
      var wasEstablished = connection.established;
      connection.resolveReady = null;
      connection.rejectReady = null;
      detachConnection(connection);
      if (reject) {
        reject(speechError('ready_rejected', 'Speech recognition returned an invalid ready event.', {
          readyFailure: failure
        }));
        return;
      }
      if (wasEstablished) {
        var gen = lifecycle;
        recoverEstablishedConnection(gen, failure).catch(function (error) {
          if (gen !== lifecycle || (error && error.code === 'aborted')) {
            return;
          }
          disableRecognition('recognition_unavailable', 'Speech recognition could not recover from a profile mismatch.');
        });
      }
    }

    function handleServerMessage(connection, raw) {
      if (connection.closed || recognition.connection !== connection) {
        return;
      }
      if (typeof raw !== 'string') {
        return;
      }
      var event;
      try {
        event = JSON.parse(raw);
      } catch (error) {
        return;
      }
      if (!isObject(event) || typeof event.type !== 'string') {
        return;
      }
      if (event.type === 'ready') {
        var readyFailure = validateReadyEvent(connection, event);
        if (readyFailure) {
          failReady(connection, readyFailure);
          return;
        }
        connection.mode = event.mode;
        connection.ready = true;
        connection.switching = false;
        connection.established = true;
        if (connection.startTimer) {
          global.clearTimeout(connection.startTimer);
          connection.startTimer = 0;
        }
        if (connection.resolveReady) {
          connection.resolveReady();
          connection.resolveReady = null;
          connection.rejectReady = null;
        }
        startPing(connection);
        syncMode();
        return;
      }
      if (event.type === 'partial') {
        if (feature.stt && (connection.mode === 'stt' || connection.mode === 'phrases') &&
            connection.ready && !ttsActive && typeof event.text === 'string') {
          invoke(config.stt.onPartial, event.text);
        }
        return;
      }
      if (event.type === 'final') {
        if (feature.stt && (connection.mode === 'stt' || connection.mode === 'phrases') &&
            connection.ready && !ttsActive && typeof event.text === 'string') {
          invoke(config.stt.onFinal, event.text);
        }
        return;
      }
      if (event.type === 'phrase') {
        if (!connection.ready) {
          return;
        }
        if (connection.mode === 'phrases') {
          if (ttsActive) {
            return;
          }
          if (typeof event.profile !== 'string' || typeof event.id !== 'string') {
            return;
          }
          invoke(config.phrases.onPhrase, {
            profile: event.profile,
            id: event.id,
            phrase: typeof event.phrase === 'string' ? event.phrase : ''
          });
          return;
        }
        if (connection.mode !== 'interrupt') {
          return;
        }
        if (ttsActive && !monitorDuringTts) {
          return;
        }
        if (typeof event.profile !== 'string' || typeof event.id !== 'string') {
          return;
        }
        if (ttsActive && monitorDuringTts && config.tts.interrupt) {
          stopSpeaking('interrupted');
        }
        invoke(config.interrupt.onPhrase, {
          profile: event.profile,
          id: event.id,
          phrase: typeof event.phrase === 'string' ? event.phrase : ''
        });
        return;
      }
      if (event.type === 'pong') {
        if (event.id === connection.awaitingPongId) {
          connection.awaitingPongId = null;
          connection.missedPongs = 0;
        }
        return;
      }
      if (event.type === 'error') {
        var serverCode = typeof event.code === 'string' ? event.code : 'unknown';
        if (!connection.established) {
          connection.preReadyErrorCode = serverCode;
        }
        emitNotice({
          code: 'recognition_error',
          feature: 'recognition',
          serverCode: serverCode,
          message: typeof event.message === 'string' && event.message !== ''
            ? event.message
            : 'Speech recognition reported an error.'
        });
      }
    }

    function handleSocketClose(connection) {
      if (connection.closed) {
        return;
      }
      connection.closed = true;
      stopPing(connection);
      if (connection.startTimer) {
        global.clearTimeout(connection.startTimer);
        connection.startTimer = 0;
      }
      if (connection.rejectReady) {
        var rejectReady = connection.rejectReady;
        connection.rejectReady = null;
        connection.resolveReady = null;
        rejectReady(speechError('recognition_unavailable', 'Speech recognition connection closed before it was ready.', {
          serverCode: connection.preReadyErrorCode || '',
          startMode: connection.startMode,
          presentedModes: Object.keys(connection.capabilities)
        }));
      }
      var wasCurrent = recognition.connection === connection;
      if (wasCurrent) {
        recognition.connection = null;
      }
      if (wasCurrent && connection.established && started && !recognition.halted) {
        scheduleReconnect();
      }
    }

    async function fetchCapabilities(gen, requestPhrases) {
      var headers = { Accept: 'application/json' };
      Object.keys(config.capabilityHeaders).forEach(function (name) {
        headers[name] = config.capabilityHeaders[name];
      });
      var options = {
        method: 'POST',
        credentials: 'same-origin',
        cache: 'no-store',
        headers: headers
      };
      if (requestPhrases && config.phrases.enabled && !phrasesMismatchTerminal) {
        headers['Content-Type'] = 'application/json';
        options.body = JSON.stringify({ phrasesProfile: config.phrases.profile });
      }
      var response;
      try {
        response = await global.fetch(config.capabilityUrl, options);
      } catch (error) {
        throw speechError('capability_unavailable', 'Speech capabilities could not be fetched.');
      }
      if (gen !== lifecycle) {
        throw speechError('aborted', 'Speech start was cancelled.');
      }
      if (!response.ok) {
        throw speechError('capability_unavailable', 'Speech capabilities could not be fetched.', {
          status: response.status
        });
      }
      var payload;
      try {
        payload = await response.json();
      } catch (error) {
        throw speechError('invalid_capability_response', 'Speech capability response is not valid JSON.');
      }
      if (gen !== lifecycle) {
        throw speechError('aborted', 'Speech start was cancelled.');
      }
      return parseCapabilityResponse(payload);
    }

    function presentedCapabilityPlan() {
      var plan = {};
      var baselinePhrases = !!(feature.phrases && selected.phrases);
      var baselineStt = !feature.phrases && !!(feature.stt && selected.stt);
      if (baselinePhrases) {
        plan.phrases = selected.phrases;
      } else if (baselineStt) {
        plan.stt = selected.stt;
      }
      if (interruptReachable()) {
        plan.interrupt = selected.interrupt;
      }
      return plan;
    }

    function connectRecognition(gen) {
      return new Promise(function (resolve, reject) {
        if (gen !== lifecycle) {
          reject(speechError('aborted', 'Speech start was cancelled.'));
          return;
        }
        var plan = presentedCapabilityPlan();
        var protocols = ['speech.v1'];
        if (plan.phrases) {
          protocols.push('bearer.' + plan.phrases.token);
        } else if (plan.stt) {
          protocols.push('bearer.' + plan.stt.token);
        }
        if (plan.interrupt) {
          protocols.push('bearer.' + plan.interrupt.token);
        }
        var desired = computeDesiredMode();
        if (!desired || !plan[desired]) {
          reject(speechError('recognition_unavailable', 'No recognition mode is enabled.'));
          return;
        }
        var ws;
        try {
          ws = new global.WebSocket(buildRecognitionUrl(global.location.href), protocols);
        } catch (error) {
          reject(speechError('recognition_unavailable', 'Speech recognition could not connect.'));
          return;
        }
        var connection = {
          ws: ws,
          established: false,
          ready: false,
          switching: false,
          mode: null,
          startMode: desired,
          expectedMode: desired,
          capabilities: plan,
          pingTimer: 0,
          pingSequence: 0,
          awaitingPongId: null,
          missedPongs: 0,
          closed: false,
          startTimer: 0,
          preReadyErrorCode: '',
          resolveReady: resolve,
          rejectReady: reject
        };
        recognition.connection = connection;
        ws.binaryType = 'arraybuffer';
        connection.startTimer = global.setTimeout(function () {
          if (connection.closed || gen !== lifecycle) {
            return;
          }
          if (!connection.established) {
            try { ws.close(4000, 'start timeout'); } catch (error) { handleSocketClose(connection); }
            handleSocketClose(connection);
          }
        }, START_TIMEOUT_MS);
        ws.onopen = function () {
          if (gen !== lifecycle || connection.closed || recognition.connection !== connection) {
            try { ws.close(1000, 'stale'); } catch (error) { /* already closed */ }
            return;
          }
          if (ws.protocol !== 'speech.v1') {
            try { ws.close(4000, 'subprotocol mismatch'); } catch (error) { handleSocketClose(connection); }
            handleSocketClose(connection);
            return;
          }
          var start = {
            type: 'start',
            v: PROTOCOL_VERSION,
            mode: desired,
            codec: 'opus',
            sampleRate: OPUS_SAMPLE_RATE,
            frameMs: CAPTURE_FRAME_MS
          };
          if (desired === 'interrupt' || desired === 'phrases') {
            start.phraseProfile = plan[desired].phraseProfile;
          }
          sendControl(connection, start);
        };
        ws.onmessage = function (event) {
          if (gen !== lifecycle || connection.closed || recognition.connection !== connection) {
            return;
          }
          handleServerMessage(connection, event.data);
        };
        ws.onerror = function () {};
        ws.onclose = function () {
          handleSocketClose(connection);
        };
      });
    }

    function isProfileErrorCode(code) {
      return code === 'phrase_profile_required' ||
        code === 'phrase_profile_not_allowed' ||
        code === 'unknown_phrase_profile' ||
        code === 'profile_disabled' ||
        code === 'no_phrase_profile' ||
        code === 'profile_mismatch';
    }

    function preReadyProfileCandidates(error) {
      var presented = error && Array.isArray(error.presentedModes) ? error.presentedModes : [];
      var candidates = [];
      presented.forEach(function (mode) {
        if ((mode === 'phrases' || mode === 'interrupt') && candidates.indexOf(mode) === -1) {
          candidates.push(mode);
        }
      });
      var startMode = error ? featureForMode(error.startMode) : null;
      var serverCode = error && error.serverCode ? error.serverCode : '';
      // Start-validation profile errors concern the active start mode;
      // handshake snapshot errors can belong to either presented
      // phrase-bearing capability.
      if (serverCode === 'phrase_profile_required' ||
          serverCode === 'phrase_profile_not_allowed' ||
          serverCode === 'profile_mismatch') {
        return startMode && candidates.indexOf(startMode) !== -1 ? [startMode] : [];
      }
      // Handshake snapshot errors do not identify the failing purpose. Try the
      // non-baseline interrupt token before the baseline phrases token so a bad
      // interrupt profile does not suppress healthy phrases recognition, even
      // when TTS temporarily makes interrupt the active start mode.
      var ordered = [];
      if (candidates.indexOf('interrupt') !== -1) ordered.push('interrupt');
      if (candidates.indexOf('phrases') !== -1) ordered.push('phrases');
      return ordered;
    }

    function handleRecoveryRefreshError(gen, error) {
      if (gen !== lifecycle || (error && error.code === 'aborted')) {
        throw speechError('aborted', 'Speech start was cancelled.');
      }
      emitNotice({
        code: error && error.code ? error.code : 'capability_unavailable',
        feature: 'recognition',
        message: 'Speech capabilities could not be refreshed.'
      });
      if (!hasRecognition(feature)) {
        stopRecognitionState();
        return 'halted';
      }
      return 'backoff';
    }

    async function refreshForRecovery(gen, recovery) {
      var capabilities = await fetchCapabilities(gen, true);
      if (gen !== lifecycle) {
        throw speechError('aborted', 'Speech start was cancelled.');
      }
      applyFetchedCapabilities(effectiveEnabled(recovery ? recovery.suppressed : null), capabilities);
      if (!hasRecognition(feature)) {
        stopRecognitionState();
        return false;
      }
      return true;
    }

    async function prepareReadyMismatchRetry(gen, failure, recovery) {
      var failingFeature = failure && failure.feature ? failure.feature : null;
      emitNotice({
        code: 'phrase_profile_mismatch',
        feature: failingFeature || 'recognition',
        message: (failure && failure.message) || 'Speech recognition reported a mismatched phrase profile.'
      });
      if (failingFeature === 'phrases') {
        phrasesMismatchTerminal = true;
      }
      if (recovery.readyMismatchAttempts >= 1) {
        disableRecognition('recognition_unavailable', 'Speech recognition was halted because the profile mismatch repeated.');
        return 'halted';
      }
      recovery.readyMismatchAttempts += 1;
      if (failingFeature && Object.prototype.hasOwnProperty.call(recovery.suppressed, failingFeature)) {
        recovery.suppressed[failingFeature] = true;
      }
      var ok;
      try {
        ok = await refreshForRecovery(gen, recovery);
      } catch (error) {
        return handleRecoveryRefreshError(gen, error);
      }
      if (gen !== lifecycle) {
        throw speechError('aborted', 'Speech start was cancelled.');
      }
      if (!ok) {
        return 'halted';
      }
      return 'retry';
    }

    async function handlePreReadyFailure(gen, error, recovery) {
      if (gen !== lifecycle) {
        throw speechError('aborted', 'Speech start was cancelled.');
      }
      var serverCode = error && error.serverCode ? error.serverCode : '';
      emitNotice({
        code: 'recognition_unavailable',
        feature: 'recognition',
        message: 'Speech recognition could not connect.'
      });
      var ok;
      if (recovery.preReadyAttempts === 0) {
        recovery.preReadyAttempts = 1;
        try {
          ok = await refreshForRecovery(gen, recovery);
        } catch (refreshError) {
          return handleRecoveryRefreshError(gen, refreshError);
        }
        if (gen !== lifecycle) {
          throw speechError('aborted', 'Speech start was cancelled.');
        }
        return ok ? 'retry' : 'halted';
      }
      if (isProfileErrorCode(serverCode)) {
        var candidates = preReadyProfileCandidates(error);
        var failingFeature = null;
        for (var i = 0; i < candidates.length; i += 1) {
          if (!recovery.suppressed[candidates[i]]) {
            failingFeature = candidates[i];
            break;
          }
        }
        if (failingFeature) {
          recovery.preReadyAttempts = 2;
          recovery.suppressed[failingFeature] = true;
          if (failingFeature === 'phrases' && serverCode === 'profile_mismatch') {
            phrasesMismatchTerminal = true;
          }
          try {
            ok = await refreshForRecovery(gen, recovery);
          } catch (refreshError) {
            return handleRecoveryRefreshError(gen, refreshError);
          }
          if (gen !== lifecycle) {
            throw speechError('aborted', 'Speech start was cancelled.');
          }
          return ok ? 'retry' : 'halted';
        }
      }
      if (!hasRecognition(feature)) {
        stopRecognitionState();
        return 'halted';
      }
      return 'backoff';
    }

    async function connectWithRecovery(gen, recovery) {
      for (;;) {
        if (gen !== lifecycle) {
          throw speechError('aborted', 'Speech start was cancelled.');
        }
        if (!hasRecognition(feature)) {
          return 'halted';
        }
        try {
          await connectRecognition(gen);
          if (gen !== lifecycle) {
            throw speechError('aborted', 'Speech start was cancelled.');
          }
          return 'connected';
        } catch (error) {
          if (gen !== lifecycle || (error && error.code === 'aborted')) {
            throw speechError('aborted', 'Speech start was cancelled.');
          }
          if (error && error.readyFailure) {
            var readyOutcome = await prepareReadyMismatchRetry(gen, error.readyFailure, recovery);
            if (readyOutcome === 'retry') {
              continue;
            }
            return readyOutcome;
          }
          var preReadyOutcome = await handlePreReadyFailure(gen, error, recovery);
          if (preReadyOutcome === 'retry') {
            continue;
          }
          return preReadyOutcome;
        }
      }
    }

    async function recoverEstablishedConnection(gen, failure) {
      var recovery = newRecoveryState();
      var outcome = await prepareReadyMismatchRetry(gen, failure, recovery);
      if (gen !== lifecycle) {
        throw speechError('aborted', 'Speech start was cancelled.');
      }
      if (outcome === 'retry') {
        outcome = await connectWithRecovery(gen, recovery);
      }
      if (gen !== lifecycle) {
        throw speechError('aborted', 'Speech start was cancelled.');
      }
      if (outcome === 'connected') {
        recognition.reconnectAttempt = 0;
        return;
      }
      if (outcome === 'backoff' && hasRecognition(feature)) {
        scheduleReconnect(false);
      }
    }

    function scheduleReconnect(immediate) {
      if (!started || recognition.halted || recognition.reconnectTimer || !hasRecognition(feature)) {
        return;
      }
      var gen = lifecycle;
      if (!recognition.disconnectNotice) {
        recognition.disconnectNotice = true;
        emitNotice({
          code: 'recognition_disconnected',
          feature: 'recognition',
          message: 'Speech recognition connection was lost; reconnecting.'
        });
      }
      var delay = immediate ? 0 : Math.min(RECONNECT_MAX_MS, RECONNECT_BASE_MS * Math.pow(2, recognition.reconnectAttempt));
      recognition.reconnectAttempt += 1;
      recognition.reconnectTimer = global.setTimeout(async function () {
        if (gen !== lifecycle) {
          return;
        }
        recognition.reconnectTimer = 0;
        if (!started || recognition.halted || !hasRecognition(feature)) {
          return;
        }
        var capabilities;
        try {
          capabilities = await fetchCapabilities(gen, true);
        } catch (error) {
          if (gen !== lifecycle || (error && error.code === 'aborted')) {
            return;
          }
          emitNotice({
            code: error && error.code ? error.code : 'capability_unavailable',
            feature: 'recognition',
            message: 'Speech capabilities could not be refreshed.'
          });
          if (hasRecognition(feature)) {
            scheduleReconnect(false);
          }
          return;
        }
        if (gen !== lifecycle) {
          return;
        }
        applyFetchedCapabilities(effectiveEnabled(null), capabilities);
        if (!hasRecognition(feature)) {
          stopRecognitionState();
          return;
        }
        var recovery = newRecoveryState();
        var outcome;
        try {
          outcome = await connectWithRecovery(gen, recovery);
        } catch (error) {
          if (gen !== lifecycle || (error && error.code === 'aborted')) {
            return;
          }
          emitNotice({
            code: 'recognition_unavailable',
            feature: 'recognition',
            message: 'Speech recognition could not reconnect.'
          });
          if (hasRecognition(feature)) {
            scheduleReconnect(false);
          }
          return;
        }
        if (gen !== lifecycle) {
          return;
        }
        if (outcome === 'connected') {
          recognition.reconnectAttempt = 0;
          if (recognition.disconnectNotice) {
            recognition.disconnectNotice = false;
            emitNotice({
              code: 'recognition_reconnected',
              feature: 'recognition',
              message: 'Speech recognition reconnected.'
            });
          }
        } else if (outcome === 'backoff' && hasRecognition(feature)) {
          scheduleReconnect(false);
        }
      }, delay);
    }

    function startTtsMode() {
      ttsActive = true;
      monitorDuringTts = aecOk && feature.interrupt && config.interrupt.duringTts;
      syncMode();
    }

    function endTtsMode() {
      if (!ttsActive) {
        return;
      }
      ttsActive = false;
      syncMode();
    }

    function stopPlaybackSources(playback) {
      if (!playback) {
        return;
      }
      playback.sources.forEach(function (source) {
        try { source.stop(); } catch (error) { /* already stopped */ }
        try { source.disconnect(); } catch (error) { /* already disconnected */ }
      });
      playback.sources.clear();
      if (playback.reader) {
        var reader = playback.reader;
        playback.reader = null;
        try { reader.cancel().catch(function () {}); } catch (error) { /* already closed */ }
      }
      if (playback.decoder) {
        try {
          if (playback.decoder.state !== 'closed') {
            playback.decoder.close();
          }
        } catch (error) {
          // Already closed.
        }
      }
    }

    function stopSpeaking(reason) {
      var playback = activePlayback;
      if (!playback) {
        return;
      }
      activePlayback = null;
      playback.aborted = true;
      playback.abortController.abort();
      stopPlaybackSources(playback);
      endTtsMode();
      var error = speechError(reason || 'interrupted', 'Speech playback was interrupted.');
      if (playback.reject) {
        playback.reject(error);
        playback.reject = null;
        playback.resolve = null;
      }
    }

    function waitForAbort(signal) {
      return new Promise(function (resolve, reject) {
        if (signal.aborted) {
          reject(speechError('aborted', 'Speech playback was aborted.'));
          return;
        }
        signal.addEventListener('abort', function () {
          reject(speechError('aborted', 'Speech playback was aborted.'));
        }, { once: true });
      });
    }

    function delay(ms, signal) {
      return new Promise(function (resolve, reject) {
        var timer = global.setTimeout(resolve, ms);
        signal.addEventListener('abort', function () {
          global.clearTimeout(timer);
          reject(speechError('aborted', 'Speech playback was aborted.'));
        }, { once: true });
      });
    }

    function parseErrorPayload(payload) {
      try {
        var decoded = JSON.parse(new TextDecoder().decode(payload));
        if (isObject(decoded) && typeof decoded.error === 'string' && decoded.error !== '') {
          return decoded.error;
        }
      } catch (error) {
        // Fall through to the generic code.
      }
      return 'synthesis_failed';
    }

    async function readTtsError(response) {
      try {
        var body = '';
        if (response.body && typeof response.body.getReader === 'function') {
          var reader = response.body.getReader();
          var decoder = new TextDecoder();
          var total = 0;
          for (;;) {
            var read = await reader.read();
            if (read.done) {
              break;
            }
            total += read.value.length;
            if (total > MAX_TTS_ERROR_BODY_BYTES) {
              try { reader.cancel().catch(function () {}); } catch (error) { /* already closed */ }
              break;
            }
            body += decoder.decode(read.value, { stream: true });
          }
          body += decoder.decode();
        }
        var decoded = JSON.parse(body);
        if (isObject(decoded) && typeof decoded.error === 'string' && decoded.error !== '') {
          return decoded.error;
        }
      } catch (error) {
        // The status code is enough when the body is not the JSON contract.
      }
      return 'synthesis_http_error';
    }

    async function fetchSynthesis(text, signal, gen) {
      var attempt = 0;
      for (;;) {
        if (gen !== lifecycle) {
          throw speechError('aborted', 'Speech playback was aborted.');
        }
        if (selected.tts.expiresAt <= Date.now() / 1000) {
          var refreshed = await fetchCapabilities(gen, false);
          if (gen !== lifecycle) {
            throw speechError('aborted', 'Speech playback was aborted.');
          }
          if (refreshed.tts) {
            selected.tts = refreshed.tts;
          }
        }
        var response;
        try {
          response = await global.fetch('/speech/synthesis', {
            method: 'POST',
            credentials: 'same-origin',
            cache: 'no-store',
            headers: {
              Authorization: 'Bearer ' + selected.tts.token,
              'Content-Type': 'application/json',
              Accept: SYNTHESIS_CONTENT_TYPE
            },
            body: JSON.stringify({ text: text }),
            signal: signal
          });
        } catch (error) {
          if (signal.aborted || gen !== lifecycle) {
            throw speechError('aborted', 'Speech playback was aborted.');
          }
          throw speechError('synthesis_unavailable', 'Speech synthesis could not be reached.');
        }
        if (gen !== lifecycle) {
          throw speechError('aborted', 'Speech playback was aborted.');
        }
        if (response.ok) {
          var contentType = response.headers.get('Content-Type') || '';
          if (contentType.indexOf(SYNTHESIS_CONTENT_TYPE) !== 0) {
            throw speechError('invalid_synthesis_response', 'Speech synthesis returned an unexpected content type.');
          }
          var rate = response.headers.get('X-Speech-Sample-Rate');
          if (rate !== null && rate !== String(OPUS_SAMPLE_RATE)) {
            throw speechError('unsupported_codec', 'Speech synthesis returned an unsupported sample rate.');
          }
          return response;
        }
        var code = await readTtsError(response);
        if (response.status === 503 && code === 'tts_busy' && attempt < TTS_BUSY_RETRIES) {
          attempt += 1;
          await delay(TTS_BUSY_DELAY_MS * attempt, signal);
          continue;
        }
        throw speechError(code, 'Speech synthesis failed.', { status: response.status });
      }
    }

    async function speak(text, options) {
      if (!started || !feature.tts || !selected.tts) {
        throw speechError('tts_unavailable', 'Speech synthesis is not available.');
      }
      var gen = lifecycle;
      if (typeof text !== 'string' || text.trim() === '') {
        throw speechError('invalid_text', 'Speech synthesis text is empty.');
      }
      if (Array.from(text).length > selected.tts.maxChars) {
        throw speechError('too_large', 'Speech synthesis text exceeds the character limit.');
      }
      var signal = options && options.signal ? options.signal : null;
      if (signal && signal.aborted) {
        throw speechError('aborted', 'Speech playback was aborted.');
      }
      if (activePlayback) {
        stopSpeaking('interrupted');
      }
      await ensureAudioRunning();
      if (gen !== lifecycle || !started || !feature.tts || !selected.tts) {
        throw speechError('aborted', 'Speech playback was aborted.');
      }
      var ctx = audioCtx;
      var playback = {
        aborted: false,
        abortController: new global.AbortController(),
        decoder: null,
        reader: null,
        sources: new Set(),
        nextStart: 0,
        complete: false,
        decodeDone: false,
        resolve: null,
        reject: null
      };
      activePlayback = playback;
      var stopOnExternalAbort = function () {
        if (activePlayback === playback) {
          stopSpeaking('aborted');
        }
      };
      if (signal) {
        signal.addEventListener('abort', stopOnExternalAbort, { once: true });
      }
      var stopForward = function () {
        playback.abortController.abort();
      };
      if (signal) {
        signal.addEventListener('abort', stopForward, { once: true });
      }
      var aborted = waitForAbort(playback.abortController.signal);
      aborted.catch(function () {});
      var result = new Promise(function (resolve, reject) {
        playback.resolve = resolve;
        playback.reject = reject;
      });
      result.catch(function () {});
      startTtsMode();
      try {
        var response = await Promise.race([
          fetchSynthesis(text, playback.abortController.signal, gen),
          aborted
        ]);
        playback.decoder = new global.AudioDecoder({
          output: function (audioData) {
            try {
              if (playback.aborted || activePlayback !== playback) {
                return;
              }
              if (audioData.numberOfChannels !== 1) {
                throw speechError('invalid_synthesis_audio', 'Synthesis audio is not mono.');
              }
              var samples = new Float32Array(audioData.numberOfFrames);
              audioData.copyTo(samples, { planeIndex: 0, format: 'f32-planar' });
              var buffer = ctx.createBuffer(1, samples.length, OPUS_SAMPLE_RATE);
              buffer.getChannelData(0).set(samples);
              var source = ctx.createBufferSource();
              source.buffer = buffer;
              source.connect(ctx.destination);
              var startAt = Math.max(ctx.currentTime + PLAYBACK_JITTER_SECONDS, playback.nextStart);
              playback.nextStart = startAt + samples.length / OPUS_SAMPLE_RATE;
              playback.sources.add(source);
              source.onended = function () {
                if (playback.aborted || activePlayback !== playback) {
                  return;
                }
                playback.sources.delete(source);
                try { source.disconnect(); } catch (error) { /* already disconnected */ }
                if (playback.decodeDone && playback.sources.size === 0) {
                  playback.resolve && playback.resolve();
                }
              };
              source.start(startAt);
            } catch (error) {
              if (!playback.aborted && activePlayback === playback && playback.reject) {
                playback.reject(error);
              }
            } finally {
              try { audioData.close(); } catch (error) { /* already closed */ }
            }
          },
          error: function () {
            if (!playback.aborted && activePlayback === playback && playback.reject) {
              playback.reject(speechError('synthesis_decode_failed', 'Synthesis audio could not be decoded.'));
            }
          }
        });
        playback.decoder.configure(decoderConfig());
        var reader = response.body.getReader();
        playback.reader = reader;
        var parser = createSynthesisParser();
        var timestamp = 0;
        var pendingDecode = Promise.resolve();
        var decode = function (payload) {
          return pendingDecode.then(function () {
            if (playback.aborted) {
              throw speechError('aborted', 'Speech playback was aborted.');
            }
            var chunk = new global.EncodedAudioChunk({
              type: 'key',
              timestamp: timestamp,
              duration: CAPTURE_FRAME_MS * 1000,
              data: payload
            });
            timestamp += CAPTURE_FRAME_MS * 1000;
            playback.decoder.decode(chunk);
          });
        };
        for (;;) {
          var read = await Promise.race([reader.read(), aborted]);
          if (read.done) {
            break;
          }
          var frames = parser.push(read.value);
          for (var i = 0; i < frames.length; i += 1) {
            if (frames[i].type === 'audio') {
              pendingDecode = decode(frames[i].payload);
            } else if (frames[i].type === 'error') {
              var code = parseErrorPayload(frames[i].payload);
              throw speechError(code, 'Speech synthesis failed.');
            } else if (frames[i].type === 'complete') {
              playback.complete = true;
              break;
            }
          }
          if (playback.complete) {
            break;
          }
        }
        await pendingDecode;
        if (!playback.complete) {
          parser.finish();
          throw speechError('truncated_stream', 'Synthesis stream ended before its complete frame.');
        }
        playback.reader = null;
        try { await reader.cancel(); } catch (error) { /* stream already closed */ }
        await playback.decoder.flush();
        playback.decodeDone = true;
        if (playback.sources.size === 0) {
          playback.resolve && playback.resolve();
        }
        await result;
      } catch (error) {
        if (activePlayback === playback) {
          stopPlaybackSources(playback);
        }
        if (error && (error.code === 'aborted' || error.code === 'interrupted')) {
          throw error;
        }
        if (activePlayback === playback) {
          invoke(config.tts.onError, error);
        }
        throw error;
      } finally {
        if (signal) {
          signal.removeEventListener('abort', stopForward);
          signal.removeEventListener('abort', stopOnExternalAbort);
        }
        if (activePlayback === playback) {
          activePlayback = null;
          stopPlaybackSources(playback);
          endTtsMode();
        }
      }
    }

    function cleanupAll() {
      if (recognition.connection) {
        var connection = recognition.connection;
        recognition.connection = null;
        connection.closed = true;
        stopPing(connection);
        if (connection.startTimer) {
          global.clearTimeout(connection.startTimer);
          connection.startTimer = 0;
        }
        if (connection.rejectReady) {
          connection.rejectReady(speechError('aborted', 'Speech start was cancelled.'));
          connection.resolveReady = null;
          connection.rejectReady = null;
        }
        connection.ws.onopen = null;
        connection.ws.onmessage = null;
        connection.ws.onerror = null;
        connection.ws.onclose = null;
        try {
          connection.ws.close(1000, 'stopped');
        } catch (error) {
          // Already closed.
        }
      }
      if (recognition.reconnectTimer) {
        global.clearTimeout(recognition.reconnectTimer);
        recognition.reconnectTimer = 0;
      }
      if (activePlayback) {
        var playback = activePlayback;
        activePlayback = null;
        playback.aborted = true;
        playback.abortController.abort();
        stopPlaybackSources(playback);
        if (playback.reject) {
          playback.reject(speechError('aborted', 'Speech playback was aborted.'));
          playback.reject = null;
          playback.resolve = null;
        }
      }
      stopCapture();
      if (audioCtx) {
        try { audioCtx.close(); } catch (error) { /* already closed */ }
        audioCtx = null;
      }
      ttsActive = false;
      monitorDuringTts = false;
      encoderFailed = false;
      droppedMs = 0;
      sampleClockUs = 0;
      recognition.halted = false;
      recognition.disconnectNotice = false;
      recognition.reconnectAttempt = 0;
      notices = [];
      selected = { stt: null, phrases: null, interrupt: null, tts: null };
      gatedFeatures = { stt: false, phrases: false, interrupt: false, tts: false };
      aecOk = false;
    }

    function status() {
      return {
        started: started,
        stt: feature.stt,
        phrases: feature.phrases,
        interrupt: feature.interrupt,
        tts: feature.tts,
        speech: hasRecognition(feature) || feature.tts,
        mode: recognition.connection ? recognition.connection.mode : null,
        speaking: ttsActive,
        aec: aecOk,
        profiles: {
          interrupt: selected.interrupt ? selected.interrupt.phraseProfile : null,
          phrases: selected.phrases ? selected.phrases.phraseProfile : null
        },
        notices: notices.slice()
      };
    }

    async function startInternal() {
      var gen = ++lifecycle;
      started = false;
      feature = { stt: false, phrases: false, interrupt: false, tts: false };
      selected = { stt: null, phrases: null, interrupt: null, tts: null };
      gatedFeatures = { stt: false, phrases: false, interrupt: false, tts: false };
      var configured = {
        stt: config.stt.enabled,
        phrases: config.phrases.enabled && !phrasesMismatchTerminal,
        interrupt: config.interrupt.enabled,
        tts: config.tts.enabled
      };
      var captureSupported = false;
      if (hasRecognition(configured)) {
        captureSupported = await detectCaptureSupport(global);
      }
      if (gen !== lifecycle) {
        throw speechError('aborted', 'Speech start was cancelled.');
      }
      var playbackSupported = false;
      if (configured.tts) {
        playbackSupported = await detectPlaybackSupport(global);
      }
      if (gen !== lifecycle) {
        throw speechError('aborted', 'Speech start was cancelled.');
      }
      var gated = decideFeatureSupport(configured, {
        capture: captureSupported,
        playback: playbackSupported
      });
      gated.notices.forEach(emitNotice);
      if (!hasRecognition(gated) && !gated.tts) {
        return status();
      }
      gatedFeatures = {
        stt: gated.stt,
        phrases: gated.phrases,
        interrupt: gated.interrupt,
        tts: gated.tts
      };
      var capabilities = await fetchCapabilities(gen, true);
      if (gen !== lifecycle) {
        throw speechError('aborted', 'Speech start was cancelled.');
      }
      applyFetchedCapabilities(effectiveEnabled(null), capabilities);
      if (!hasRecognition(feature) && !feature.tts) {
        return status();
      }
      started = true;
      if (hasRecognition(feature)) {
        try {
          await startCapture(gen);
        } catch (error) {
          if (gen !== lifecycle) {
            throw speechError('aborted', 'Speech start was cancelled.');
          }
          if (error.code === 'aborted') {
            throw error;
          }
          var message = error.code === 'microphone_unavailable'
            ? 'Microphone access is unavailable; dictation is disabled.'
            : 'Speech capture could not be started; dictation is disabled.';
          feature.stt = false;
          feature.phrases = false;
          feature.interrupt = false;
          selected.stt = null;
          selected.phrases = null;
          selected.interrupt = null;
          stopCapture();
          emitNotice({
            code: error.code === 'microphone_unavailable' ? 'microphone_unavailable' : 'capture_unavailable',
            feature: 'recognition',
            message: message
          });
        }
      }
      if (gen !== lifecycle) {
        throw speechError('aborted', 'Speech start was cancelled.');
      }
      if (hasRecognition(feature)) {
        monitorDuringTts = aecOk && feature.interrupt && config.interrupt.duringTts;
        var outcome = await connectWithRecovery(gen, newRecoveryState());
        if (gen !== lifecycle) {
          throw speechError('aborted', 'Speech start was cancelled.');
        }
        if (outcome === 'backoff' && hasRecognition(feature)) {
          scheduleReconnect(false);
        }
      }
      if (!hasRecognition(feature) && !feature.tts) {
        started = false;
        stopCapture();
      }
      return status();
    }

    function start() {
      if (starting) {
        return starting;
      }
      if (started) {
        return Promise.resolve(status());
      }
      cleanupAll();
      // A stop() while startInternal is still awaiting must not make the next
      // start() reuse the aborted promise. Keep the finally scoped to this
      // attempt so it cannot clear a newer in-flight start.
      var attempt = startInternal().finally(function () {
        if (starting === attempt) {
          starting = null;
        }
      });
      starting = attempt;
      return starting;
    }

    function stop() {
      lifecycle += 1;
      started = false;
      starting = null;
      cleanupAll();
      feature = { stt: false, phrases: false, interrupt: false, tts: false };
    }

    return {
      start: start,
      stop: stop,
      speak: speak,
      stopSpeaking: function () { stopSpeaking('interrupted'); },
      status: status
    };
  }

  var SpeechClient = {
    version: '1',
    createSpeechController: createSpeechController,
    __test: {
      createSynthesisParser: createSynthesisParser,
      parseCapabilityResponse: parseCapabilityResponse,
      decideFeatureSupport: decideFeatureSupport,
      applyCapabilities: applyCapabilities,
      hasRecognition: hasRecognition,
      buildRecognitionUrl: buildRecognitionUrl,
      resolveWorkletUrl: resolveWorkletUrl,
      normalizeConfig: normalizeConfig,
      captureEncoderConfig: captureEncoderConfig,
      decoderConfig: decoderConfig
    }
  };

  global.SpeechClient = SpeechClient;
  if (typeof module === 'object' && module && module.exports) {
    module.exports = SpeechClient;
  }
})(typeof globalThis !== 'undefined' ? globalThis : this);
