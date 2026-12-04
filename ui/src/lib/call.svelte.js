import { dialable, duration } from "./format.js";

// The single call this page can have. It lives outside the components so a
// call carries on when you switch tabs.
export const call = $state({
  number: "",            // the dialer's number field
  status: "Enter a number",
  live: false,           // status shows a running call
  active: false,         // a call is being set up or is in progress
  connected: false,
  elapsed: 0,            // seconds since connected
  dialed: "",            // the number this call is to
  phase: "",             // calling, ringing, connected
  muted: false,
  keys: "",              // digits sent during the call
});

let ws = null;
let ctx = null;
let stream = null;
let timer = null;
let started = 0;
let ended = false;
let wakeLock = null;
let ring = null;
let earlyMedia = false;

function setStatus(text, live = false) {
  call.status = text;
  call.live = live;
}

export function startCall() {
  if (call.active) return;
  const number = call.number.replace(/[\s()-]/g, "");
  if (!dialable.test(number)) {
    setStatus("Enter a valid number");
    return;
  }
  begin(number, { type: "dial", number }, "Calling…");
}

// Answers the incoming call, or takes it over from the voicemail.
export function answerCall(number) {
  if (call.active) return;
  begin(number, { type: "answer" }, "Connecting…");
}

async function begin(number, command, opening) {
  call.active = true;
  call.connected = false;
  call.elapsed = 0;
  call.dialed = number;
  call.phase = "calling";
  call.muted = false;
  call.keys = "";
  earlyMedia = false;
  ended = false;
  setStatus("Getting the microphone…");
  let capture, playback;
  try {
    stream = await navigator.mediaDevices.getUserMedia({
      audio: { echoCancellation: true, noiseSuppression: true, autoGainControl: true },
    });
    ctx = new AudioContext();
    await ctx.audioWorklet.addModule("/audio-worklet.js");
    capture = new AudioWorkletNode(ctx, "capture");
    playback = new AudioWorkletNode(ctx, "playback", { outputChannelCount: [1] });
    ctx.createMediaStreamSource(stream).connect(capture);
    playback.connect(ctx.destination);
  } catch (e) {
    cleanup();
    setStatus(e && e.name === "NotAllowedError" ? "Microphone access was blocked" : "Couldn't start audio");
    return;
  }

  ws = new WebSocket((location.protocol === "https:" ? "wss://" : "ws://") + location.host + "/api/call");
  ws.binaryType = "arraybuffer";
  const sock = ws;
  capture.port.onmessage = (e) => {
    if (call.connected && sock.readyState === WebSocket.OPEN) sock.send(e.data);
  };
  sock.onopen = () => {
    setStatus(opening);
    sock.send(JSON.stringify(command));
  };
  sock.onmessage = (e) => {
    if (typeof e.data !== "string") {
      earlyMedia = true;
      stopRingback(); // the network is sending its own tones or voice
      playback.port.postMessage(e.data, [e.data]);
      return;
    }
    const ev = JSON.parse(e.data);
    if (ev.type !== "state") return;
    if (ev.state === "ringing") {
      call.phase = "ringing";
      setStatus("Ringing…");
      // Play the network's own ringback or caller tune when it sends one;
      // generate a tone only when it rings without any audio.
      if (ev.detail === "early media") {
        earlyMedia = true;
        stopRingback();
      } else if (!earlyMedia) {
        startRingback();
      }
    }
    if (ev.state === "connected") connected();
    if (ev.state === "ended") finish(ev.detail);
  };
  sock.onclose = () => finish("Disconnected");
  keepAwake();
}

function connected() {
  stopRingback();
  call.connected = true;
  call.phase = "connected";
  started = Date.now();
  setStatus("0:00", true);
  timer = setInterval(() => {
    call.elapsed = (Date.now() - started) / 1000;
    setStatus(duration(call.elapsed), true);
  }, 1000);
}

export function hangup() {
  if (!call.active) return;
  if (ws && ws.readyState === WebSocket.OPEN) ws.send(JSON.stringify({ type: "hangup" }));
  else finish("hung up");
}

export function sendKey(d) {
  if (call.connected && ws && ws.readyState === WebSocket.OPEN) {
    ws.send(JSON.stringify({ type: "key", key: d }));
    call.keys += d;
  }
}

const reasons = {
  "hung up": "Call ended",
  "the other side hung up": "Call ended",
  cancelled: "Call cancelled",
};

function finish(detail) {
  if (!call.active || ended) return;
  ended = true;
  const length = call.connected ? duration((Date.now() - started) / 1000) : null;
  cleanup();
  let text = reasons[detail] || (detail ? detail[0].toUpperCase() + detail.slice(1) : "Call ended");
  if (length) text += " · " + length;
  setStatus(text);
}

function cleanup() {
  stopRingback();
  clearInterval(timer);
  timer = null;
  if (ws) {
    ws.onclose = null;
    if (ws.readyState <= WebSocket.OPEN) ws.close();
    ws = null;
  }
  if (stream) stream.getTracks().forEach((t) => t.stop());
  stream = null;
  if (ctx) ctx.close();
  ctx = null;
  if (wakeLock) wakeLock.release().catch(() => {});
  wakeLock = null;
  call.active = false;
  call.connected = false;
  call.phase = "";
  call.muted = false;
}

// Keep the screen on during a call where the browser allows it.
async function keepAwake() {
  try {
    wakeLock = await navigator.wakeLock?.request("screen");
  } catch {
    wakeLock = null;
  }
}

export function toggleMute() {
  if (!stream) return;
  call.muted = !call.muted;
  stream.getAudioTracks().forEach((t) => (t.enabled = !call.muted));
}

// Ringback for networks that ring without sending early media: Pakistan's
// tone, 400 Hz, one second on and two off.
function startRingback() {
  if (!ctx || ring) return;
  const osc = ctx.createOscillator();
  osc.frequency.value = 400;
  const gain = ctx.createGain();
  gain.gain.value = 0;
  osc.connect(gain).connect(ctx.destination);
  const t0 = ctx.currentTime + 0.05;
  for (let i = 0; i < 60; i++) { // three minutes
    const t = t0 + i * 3;
    gain.gain.setValueAtTime(0, t);
    gain.gain.linearRampToValueAtTime(0.12, t + 0.02);
    gain.gain.setValueAtTime(0.12, t + 0.98);
    gain.gain.linearRampToValueAtTime(0, t + 1);
  }
  osc.start();
  ring = { osc, gain };
}

function stopRingback() {
  if (!ring) return;
  try {
    ring.osc.stop();
  } catch {
    // already stopped
  }
  ring.osc.disconnect();
  ring.gain.disconnect();
  ring = null;
}
