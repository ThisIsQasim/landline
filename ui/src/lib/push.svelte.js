import { getJSON } from "./api.js";

// Notifications on this device: off, on, failed (turning them on), or why
// they can't be had.
//   unsupported: the browser has no push
//   install:     an iPhone or iPad, where only the Home Screen app gets them
//   blocked:     the person said no; only the browser's settings undo that
export const push = $state({ state: "off", busy: false });

const ios = /iPad|iPhone|iPod/.test(navigator.userAgent) || (navigator.platform === "MacIntel" && navigator.maxTouchPoints > 1);
const standalone = matchMedia("(display-mode: standalone)").matches || navigator.standalone === true;

function supported() {
  return "serviceWorker" in navigator && "PushManager" in window && "Notification" in window;
}

const json = (method, body) =>
  fetch("/api/push", { method, headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) });

const sameKey = (sub, key) => {
  const k = sub.options?.applicationServerKey;
  return !k || btoa(String.fromCharCode(...new Uint8Array(k))).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "") === key;
};

function keyBytes(key) {
  const s = atob(key.replace(/-/g, "+").replace(/_/g, "/"));
  return Uint8Array.from(s, (c) => c.charCodeAt(0));
}

async function subscribe(reg) {
  const { key } = await getJSON("/api/push");
  let sub = await reg.pushManager.getSubscription();
  if (sub && !sameKey(sub, key)) {
    await sub.unsubscribe();
    sub = null;
  }
  sub ||= await reg.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: keyBytes(key) });
  const r = await json("POST", sub.toJSON());
  if (!r.ok) throw new Error("subscribe: " + r.status);
}

// checkPush finds out where this device stands, and renews its subscription
// with the server: that keeps it with whoever is signed in, and brings it
// back if the server lost it.
export async function checkPush() {
  if (!supported()) {
    push.state = ios && !standalone ? "install" : "unsupported";
    return;
  }
  if (Notification.permission === "denied") {
    push.state = "blocked";
    return;
  }
  const reg = await navigator.serviceWorker.ready;
  const sub = await reg.pushManager.getSubscription();
  if (!sub || Notification.permission !== "granted") {
    push.state = "off";
    return;
  }
  push.state = "on";
  await subscribe(reg).catch(() => {});
}

// setPush turns notifications on or off for this device. Turning them on
// asks for permission, so it must come from a tap.
export async function setPush(on) {
  if (push.busy) return;
  push.busy = true;
  // Safari asks only if this happens straight from the tap, before any wait.
  const asking = on ? Notification.requestPermission() : null;
  try {
    const reg = await navigator.serviceWorker.ready;
    if (on) {
      const p = await asking;
      if (p !== "granted") {
        push.state = p === "denied" ? "blocked" : "off";
        return;
      }
      await subscribe(reg);
      push.state = "on";
    } else {
      await stopPush(reg);
    }
  } catch (e) {
    console.warn("notifications:", e);
    if (on) {
      // Half on is no use: a subscription the server doesn't have gets nothing.
      await (await navigator.serviceWorker.getRegistration())?.pushManager.getSubscription().then((s) => s?.unsubscribe()).catch(() => {});
      push.state = "failed";
    } else {
      await checkPush().catch(() => {});
    }
  } finally {
    push.busy = false;
  }
}

// stopPush stops notifications on this device, as on signing out.
export async function stopPush(reg) {
  reg ||= await navigator.serviceWorker?.getRegistration();
  const sub = await reg?.pushManager?.getSubscription();
  if (sub) {
    await json("DELETE", { endpoint: sub.endpoint }).catch(() => {});
    await sub.unsubscribe();
  }
  if (push.state === "on") push.state = "off";
}

// clearNotifications takes this app's notifications away once the person is
// looking at it.
export async function clearNotifications() {
  const reg = await navigator.serviceWorker?.getRegistration();
  for (const n of (await reg?.getNotifications()) || []) n.close();
}
