import { dialable, duration } from "./format.js";
import { getMic, toSpeaker, listDevices, remember, devices } from "./devices.svelte.js";

// The single call this page can have. It lives outside the components so a
// call carries on when you switch tabs.
export const call = $state({
  number: "",            // the dialer's number field
  status: "",
  live: false,           // status shows a running call
  active: false,         // a call is being set up or is in progress
  connected: false,
  elapsed: 0,            // seconds since connected
  dialed: "",            // the number this call is to
  phase: "",             // calling, ringing, connected
  muted: false,
  keys: "",              // digits sent during the call
  via: "",               // the call's audio path: webrtc or websocket
  lastVia: "",           // the last call's
  route: "",             // over WebRTC: the server address in use
  rtt: 0,                // over WebRTC: round trip, ms
  prefer: localStorage.getItem("media") || "auto", // auto, webrtc or websocket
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
let pc = null;
let remote = null;
let stats = null;
let source = null; // the microphone, into the capture node
let captureNode = null;
// Where the call's sound goes. Safari and Firefox can't send a page's own
// audio to a chosen speaker, and Safari ignores the choice for WebRTC audio,
// so with a speaker chosen there all of it is mixed into one audio player
// that can be sent there: the relay.
const ctxSink = typeof AudioContext !== "undefined" && "setSinkId" in AudioContext.prototype;
let relay = null; // the player
let out = null; // the node the sound goes to: the relay's, or the speakers
let rtcSource = null; // WebRTC audio, into the relay
let playbackNode = null; // the network's audio over the WebSocket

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
  // Set up while the tap that started the call still counts: Safari wants
  // the speaker chosen during one.
  if (!ctxSink && devices.speaker && "setSinkId" in HTMLMediaElement.prototype) {
    relay = new Audio();
    relay.autoplay = true;
    toSpeaker(relay);
  }
  let capture, playback;
  try {
    stream = await getMic();
    listDevices(); // allowed now, the devices have names
    // Until the microphone is allowed, an iPhone app just opened doesn't let
    // the page reach the receiver, and the sound went to the default.
    if (relay && relay.sinkId !== devices.speaker) await toSpeaker(relay);
    ctx = new AudioContext();
    if (relay) {
      out = ctx.createMediaStreamDestination();
      relay.srcObject = out.stream;
      relay.play().catch(() => {});
    } else {
      out = ctx.destination;
      await toSpeaker(ctx);
    }
    await ctx.audioWorklet.addModule("/audio-worklet.js");
    capture = new AudioWorkletNode(ctx, "capture");
    playback = new AudioWorkletNode(ctx, "playback", { outputChannelCount: [1] });
    source = ctx.createMediaStreamSource(stream);
    source.connect(capture);
    captureNode = capture;
    playbackNode = playback;
    playback.connect(out);
  } catch (e) {
    cleanup();
    setStatus(e && e.name === "NotAllowedError" ? "Microphone access was blocked" : "Couldn't start audio");
    return;
  }

  const prefer = call.prefer;
  const offer = prefer === "websocket" ? "" : await offerRTC();
  if (ended || !call.active) return;
  if (prefer === "webrtc" && !offer) {
    cleanup();
    setStatus("This browser can't use WebRTC");
    return;
  }

  ws = new WebSocket((location.protocol === "https:" ? "wss://" : "ws://") + location.host + "/api/call");
  ws.binaryType = "arraybuffer";
  const sock = ws;
  capture.port.onmessage = (e) => {
    if (call.connected && call.via !== "webrtc" && sock.readyState === WebSocket.OPEN) sock.send(e.data);
  };
  sock.onopen = () => {
    setStatus(opening);
    if (prefer !== "webrtc") call.via = call.lastVia = "websocket";
    sock.send(JSON.stringify({ ...command, offer, media: prefer === "webrtc" ? "webrtc" : "" }));
  };
  sock.onmessage = (e) => {
    if (typeof e.data !== "string") {
      earlyMedia = true;
      stopRingback(); // the network is sending its own tones or voice
      playback.port.postMessage(e.data, [e.data]);
      return;
    }
    const ev = JSON.parse(e.data);
    if (ev.type === "rtc") {
      pc?.setRemoteDescription({ type: "answer", sdp: ev.sdp }).catch((e) => console.warn("WebRTC answer:", e));
      return;
    }
    if (ev.type === "media") {
      // Forced to WebRTC, a dropped link means waiting for it, not the WebSocket.
      call.via = ev.via === "websocket" && call.prefer === "webrtc" ? "" : ev.via;
      call.lastVia = ev.via;
      if (ev.via === "webrtc") watchStats();
      return;
    }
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

// offerRTC starts a WebRTC connection for the call's audio and returns its
// offer, or "" when the browser can't. The server answers over the WebSocket
// and says when the audio moves over; until then, and whenever the WebRTC
// path drops, the audio goes over the WebSocket.
async function offerRTC() {
  if (!window.RTCPeerConnection) return "";
  try {
    pc = new RTCPeerConnection();
    const t = pc.addTransceiver(stream.getAudioTracks()[0], { direction: "sendrecv" });
    // G.711 A-law, the line's own codec: the server passes it through.
    const pcma = RTCRtpReceiver.getCapabilities?.("audio")?.codecs.filter((c) => c.mimeType.toLowerCase() === "audio/pcma");
    if (pcma?.length && t.setCodecPreferences) t.setCodecPreferences(pcma);
    if (!relay) {
      // Made now, while the tap that started the call still allows playing.
      remote = new Audio();
      remote.autoplay = true;
      toSpeaker(remote);
    }
    // The relay may have come in since, when a speaker was picked.
    pc.ontrack = (e) => {
      const s = e.streams[0] || new MediaStream([e.track]);
      if (relay) {
        rtcSource?.disconnect();
        rtcSource = ctx.createMediaStreamSource(s);
        rtcSource.connect(out);
      } else if (remote) {
        remote.srcObject = s;
        remote.play().catch(() => {});
      }
    };
    await pc.setLocalDescription();
    await gathered(pc, 1500);
    return pc.localDescription.sdp;
  } catch {
    closeRTC();
    return "";
  }
}

// gathered waits until the browser has listed its addresses, or ms.
function gathered(pc, ms) {
  return new Promise((done) => {
    if (pc.iceGatheringState === "complete") return done();
    const t = setTimeout(done, ms);
    pc.addEventListener("icegatheringstatechange", () => {
      if (pc.iceGatheringState === "complete") {
        clearTimeout(t);
        done();
      }
    });
  });
}

// watchStats keeps the WebRTC path's address and round trip current.
function watchStats() {
  clearInterval(stats);
  const read = async () => {
    if (!pc || call.via !== "webrtc") return;
    const report = await pc.getStats();
    // The pair in use: Chrome names it on the transport, Firefox flags it.
    let pair = null;
    report.forEach((s) => {
      if (s.type === "transport" && s.selectedCandidatePairId) pair = report.get(s.selectedCandidatePairId);
      if (!pair && s.type === "candidate-pair" && s.selected) pair = s;
    });
    if (!pair) return;
    const r = report.get(pair.remoteCandidateId);
    if (r && /^[\d.]+$/.test(r.address || "")) call.route = r.address;
    if (pair.currentRoundTripTime !== undefined) call.rtt = Math.round(pair.currentRoundTripTime * 1000);
  };
  read();
  stats = setInterval(read, 2000);
}

function closeRTC() {
  clearInterval(stats);
  stats = null;
  rtcSource?.disconnect();
  rtcSource = null;
  if (pc) pc.close();
  pc = null;
  if (remote) remote.srcObject = null;
  remote = null;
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
  closeRTC();
  call.via = "";
  call.route = "";
  call.rtt = 0;
  clearInterval(timer);
  timer = null;
  if (ws) {
    ws.onclose = null;
    if (ws.readyState <= WebSocket.OPEN) ws.close();
    ws = null;
  }
  if (stream) stream.getTracks().forEach((t) => t.stop());
  stream = null;
  source = captureNode = playbackNode = null;
  if (relay) relay.srcObject = null;
  relay = out = null;
  devices.playing = null;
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
  osc.connect(gain).connect(out || ctx.destination);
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

// preferMedia sets how calls carry their audio, from the next call on: auto
// (WebRTC, falling back to the WebSocket), webrtc or websocket only.
export function preferMedia(p) {
  call.prefer = p;
  if (p === "auto") localStorage.removeItem("media");
  else localStorage.setItem("media", p);
}

// useMic picks the microphone, switching to it on a call.
export async function useMic(id) {
  remember("mic", id);
  if (!stream || !ctx || !captureNode) return;
  let next;
  try {
    next = await getMic();
  } catch {
    return; // keep the one in use
  }
  if (!ctx || !captureNode) {
    next.getTracks().forEach((t) => t.stop());
    return;
  }
  const track = next.getAudioTracks()[0];
  track.enabled = !call.muted;
  source?.disconnect();
  source = ctx.createMediaStreamSource(next);
  source.connect(captureNode);
  const sender = pc?.getSenders().find((s) => !s.track || s.track.kind === "audio");
  await sender?.replaceTrack(track).catch((e) => console.warn("switching microphone:", e));
  stream.getTracks().forEach((t) => t.stop());
  stream = next;
}

// toRelay moves a call that started on the default speaker over to the relay,
// so its sound can go to a speaker picked during it. Done in the tap that
// picked it, which Safari wants for playing.
function toRelay() {
  if (relay || ctxSink || !ctx || !("setSinkId" in HTMLMediaElement.prototype)) return;
  const dest = ctx.createMediaStreamDestination();
  relay = new Audio();
  relay.autoplay = true;
  relay.srcObject = dest.stream;
  for (const n of [playbackNode, ring?.gain]) {
    if (!n) continue;
    n.disconnect();
    n.connect(dest);
  }
  out = dest;
  if (remote?.srcObject) {
    rtcSource = ctx.createMediaStreamSource(remote.srcObject);
    rtcSource.connect(dest);
  }
  if (remote) {
    remote.pause();
    remote.srcObject = null;
    remote = null;
  }
  relay.play().catch(() => {});
}

// useSpeaker picks the speaker, switching to it on a call.
export function useSpeaker(id) {
  remember("speaker", id);
  toRelay();
  toSpeaker(ctx);
  toSpeaker(relay);
  toSpeaker(remote);
}
