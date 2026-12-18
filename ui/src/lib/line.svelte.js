// The line, as the server reports it.
//   state: the call on the line: idle, ringing, voicemail (the voicemail
//     answered and the caller is on it), answered (by someone on the web),
//     or calling (placed from the web)
//   user: who answered or placed the call
//   talk: when the call was answered, in Unix ms; 0 before
//   mine: the call is this page's user's, which they can move here
//   who: for a call an assistant placed, who has it: ai (carrying out a
//     task) or screening, when joining listens in; waiting, for the user to
//     join; or you, a page
//   voice: what the voice AI on such a call goes by
//   sip: registered or down, or "" before the server has said
//   since: when sip last changed, in Unix ms
//   log: the newest call log entry's ID, changing as calls end
//   link: this page's stream from the server: connecting (not heard from
//     it yet), up, or down (lost, reconnecting)
//   started: when the server started, which changes with every deploy and
//     every change to its settings
export const line = $state({ id: "", state: "idle", number: "", user: "", talk: 0, mine: false, who: "", voice: "", sip: "", since: 0, log: 0, link: "connecting", started: "" });

// The server pings every 15 seconds; three missed pings mean the stream is
// dead even if the browser hasn't noticed (a sleeping laptop, a lost network).
const stale = 45000;
// A stream not heard from for longer than a ping and a bit may be dead.
const quiet = 17000;

let source = null;
let retry = null;
let watchdog = null;
let heart = null;
let beating = null; // the stream ID the heartbeats are for
let watching = false;
let lastHeard = 0;
let openedAt = 0;
let delay = 500; // before the next try after losing the stream: doubles up to 10s

// beat starts the heartbeats for a line stream, or stops them with null.
function beat(id) {
  if (!heart && id) {
    try {
      heart = new Worker("/heartbeat.js");
    } catch {
      return; // the server then counts the page until its stream closes
    }
    // The server dropped our stream (it thought we were gone): start over.
    heart.onmessage = (e) => {
      if (e.data !== beating) return; // an old stream, already replaced
      source?.close();
      source = null;
      watchLine();
    };
  }
  beating = id;
  heart?.postMessage(id);
}

function heard() {
  line.link = "up";
  lastHeard = Date.now();
  delay = 500;
  clearTimeout(watchdog);
  watchdog = setTimeout(reconnect, stale);
}

function lost() {
  line.link = "down";
  line.state = "idle";
}

function reconnect() {
  lost();
  beat(null);
  source?.close();
  source = null;
  clearTimeout(retry);
  retry = setTimeout(watchLine, delay);
  delay = Math.min(delay * 2, 10000);
}

// fresh opens a new stream now, in place of one that may have died while
// the page was asleep or in the background: a phone freezes an app it
// isn't showing, and its stream quietly dies. It runs whenever the app comes
// back: shown again, focused, resumed, or back online.
function fresh() {
  if (!watching || document.visibilityState !== "visible") return;
  if (source && Date.now() - Math.max(lastHeard, openedAt) < quiet) return;
  beat(null);
  source?.close();
  source = null;
  clearTimeout(watchdog);
  line.link = "connecting";
  delay = 500;
  watchLine();
}

if (typeof document !== "undefined") {
  document.addEventListener("visibilitychange", fresh);
  document.addEventListener("resume", fresh);
  for (const e of ["pageshow", "focus", "online"]) addEventListener(e, fresh);
}

export function watchLine() {
  watching = true;
  if (source) return;
  clearTimeout(retry);
  openedAt = Date.now();
  source = new EventSource("/api/line");
  source.onmessage = (e) => {
    heard();
    const s = JSON.parse(e.data);
    line.id = s.id || "";
    line.state = s.state;
    line.number = s.number || "";
    line.user = s.user || "";
    line.mine = !!s.mine;
    line.who = s.who || "";
    line.voice = s.voice || "";
    line.talk = s.talk || 0;
    line.sip = s.sip || "";
    line.since = s.since || 0;
    line.log = s.log || 0;
  };
  source.addEventListener("ping", heard);
  source.addEventListener("started", (e) => (line.started = e.data));
  source.addEventListener("id", (e) => {
    heard();
    beat(e.data);
  });
  source.onerror = () => {
    // The browser reconnects by itself after a dropped stream, but gives up
    // after an error response (a restart, a proxy error); start over then.
    clearTimeout(watchdog);
    if (source.readyState === EventSource.CLOSED) reconnect();
    else lost();
  };
}

export function stopWatching() {
  watching = false;
  clearTimeout(retry);
  clearTimeout(watchdog);
  beat(null);
  source?.close();
  source = null;
  line.state = "idle";
  line.link = "connecting";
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
