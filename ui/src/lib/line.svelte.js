// The incoming call, as the server reports it: idle, ringing, voicemail (the
// voicemail answered and the caller is on it), or answered (by someone on
// the web).
export const line = $state({ id: "", state: "idle", number: "", user: "" });

let source = null;
let retry = null;

export function watchLine() {
  if (source) return;
  source = new EventSource("/api/line");
  source.onmessage = (e) => {
    const s = JSON.parse(e.data);
    line.id = s.id || "";
    line.state = s.state;
    line.number = s.number || "";
    line.user = s.user || "";
  };
  source.onerror = () => {
    // The browser reconnects by itself after a dropped stream, but gives up
    // after an error response (a restart, a proxy error); start over then.
    line.state = "idle";
    if (source.readyState === EventSource.CLOSED) {
      source = null;
      clearTimeout(retry);
      retry = setTimeout(watchLine, 5000);
    }
  };
}

export function stopWatching() {
  clearTimeout(retry);
  source?.close();
  source = null;
  line.state = "idle";
}

// Has the voicemail answer the ringing call now.
export function sendToVoicemail() {
  return fetch("/api/line/voicemail", { method: "POST" });
}

// A ringtone: two short bursts every three seconds, while the page is
// allowed to play sound (browsers block it before the first tap).
let ring = null;

export function startRingtone() {
  if (ring) return;
  let ctx;
  try {
    ctx = new AudioContext();
  } catch {
    return;
  }
  ctx.resume().catch(() => {});
  const gain = ctx.createGain();
  gain.gain.value = 0;
  gain.connect(ctx.destination);
  const oscs = [440, 480].map((f) => {
    const o = ctx.createOscillator();
    o.frequency.value = f;
    o.connect(gain);
    o.start();
    return o;
  });
  const t0 = ctx.currentTime + 0.05;
  for (let i = 0; i < 20; i++) { // a minute
    for (const start of [0, 0.6]) {
      const t = t0 + i * 3 + start;
      gain.gain.setValueAtTime(0, t);
      gain.gain.linearRampToValueAtTime(0.1, t + 0.02);
      gain.gain.setValueAtTime(0.1, t + 0.38);
      gain.gain.linearRampToValueAtTime(0, t + 0.4);
    }
  }
  navigator.vibrate?.([400, 200, 400, 2000, 400, 200, 400, 2000, 400, 200, 400]);
  ring = { ctx, oscs };
}

export function stopRingtone() {
  if (!ring) return;
  ring.oscs.forEach((o) => o.stop());
  ring.ctx.close();
  ring = null;
  navigator.vibrate?.(0);
}
