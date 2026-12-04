"use strict";

// Converts between the browser's audio rate and the call's 8 kHz 16-bit PCM,
// in 20 ms frames of 160 samples.

const RATE = 8000;
const FRAME = 160;

// capture: microphone -> 8 kHz frames, posted to the page as ArrayBuffers.
class Capture extends AudioWorkletProcessor {
  constructor() {
    super();
    this.step = sampleRate / RATE; // input samples per output sample
    this.pos = 0;                  // position of the next output sample
    this.carry = new Float32Array(0);
    this.frame = new Int16Array(FRAME);
    this.n = 0;
  }

  process(inputs) {
    const input = inputs[0] && inputs[0][0];
    if (!input) return true;
    const buf = new Float32Array(this.carry.length + input.length);
    buf.set(this.carry);
    buf.set(input, this.carry.length);
    const half = this.step / 2;
    while (this.pos + half < buf.length) {
      // Average the input around the output position: a simple low-pass
      // filter that keeps the decimation from aliasing.
      const from = Math.max(0, Math.floor(this.pos - half));
      const to = Math.min(buf.length, Math.ceil(this.pos + half));
      let sum = 0;
      for (let i = from; i < to; i++) sum += buf[i];
      const v = Math.max(-1, Math.min(1, sum / Math.max(1, to - from)));
      this.frame[this.n++] = v < 0 ? v * 0x8000 : v * 0x7fff;
      if (this.n === FRAME) {
        this.port.postMessage(this.frame.buffer, [this.frame.buffer]);
        this.frame = new Int16Array(FRAME);
        this.n = 0;
      }
      this.pos += this.step;
    }
    const keep = Math.max(0, Math.floor(this.pos - half));
    this.carry = buf.slice(keep);
    this.pos -= keep;
    return true;
  }
}

// playback: 8 kHz frames from the page -> speaker, with a small jitter buffer.
class Playback extends AudioWorkletProcessor {
  constructor() {
    super();
    this.step = RATE / sampleRate; // input samples per output sample
    this.ring = new Float32Array(RATE * 2); // 2 s
    this.read = 0;
    this.write = 0;
    this.pos = 0;
    this.buffering = true;
    this.port.onmessage = (e) => {
      const pcm = new Int16Array(e.data);
      for (let i = 0; i < pcm.length; i++) {
        this.ring[this.write % this.ring.length] = pcm[i] / 0x8000;
        this.write++;
      }
      // If we fell far behind, skip ahead rather than keep a long delay.
      if (this.write - this.read > RATE / 2) this.read = this.write - RATE / 10;
    };
  }

  process(_, outputs) {
    const out = outputs[0][0];
    const avail = () => this.write - this.read;
    if (this.buffering && avail() >= RATE * 0.06) this.buffering = false;
    for (let i = 0; i < out.length; i++) {
      if (this.buffering || avail() < 2) {
        this.buffering = true;
        out[i] = 0;
        continue;
      }
      const a = this.ring[this.read % this.ring.length];
      const b = this.ring[(this.read + 1) % this.ring.length];
      out[i] = a + (b - a) * this.pos;
      this.pos += this.step;
      while (this.pos >= 1) {
        this.pos -= 1;
        this.read++;
      }
    }
    return true;
  }
}

registerProcessor("capture", Capture);
registerProcessor("playback", Playback);
