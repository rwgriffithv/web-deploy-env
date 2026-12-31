class SpeechCaptureProcessor extends AudioWorkletProcessor {
  constructor(options) {
    super();
    const opts = (options && options.processorOptions) || {};
    this.frameSamples = opts.frameSamples || 960;
    this.targetRate = opts.targetRate || 48000;
    this.step = sampleRate / this.targetRate;
    this.pending = new Float32Array(0);
    this.position = 0;
    this.frame = new Float32Array(this.frameSamples);
    this.filled = 0;
  }

  process(inputs) {
    const channel = inputs[0] && inputs[0][0];
    if (!channel || channel.length === 0) {
      return true;
    }

    const merged = new Float32Array(this.pending.length + channel.length);
    merged.set(this.pending);
    merged.set(channel, this.pending.length);

    let position = this.position;
    while (position + 1 < merged.length) {
      const index = Math.floor(position);
      const fraction = position - index;
      const sample = merged[index] + (merged[index + 1] - merged[index]) * fraction;
      this.frame[this.filled] = sample;
      this.filled += 1;
      if (this.filled === this.frameSamples) {
        this.port.postMessage(this.frame.slice(0));
        this.filled = 0;
      }
      position += this.step;
    }

    const keep = Math.min(Math.floor(position), merged.length);
    this.pending = merged.slice(keep);
    this.position = position - keep;
    return true;
  }
}

registerProcessor('speech-capture', SpeechCaptureProcessor);
