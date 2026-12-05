/// <reference lib="webworker" />
import { precacheAndRoute, cleanupOutdatedCaches, createHandlerBoundToURL } from "workbox-precaching";
import { NavigationRoute, registerRoute } from "workbox-routing";
import { callerName, duration } from "./lib/format.js";

// The app's files are kept for offline use; sign-in and the API always go to
// the network, so nothing private is cached.
precacheAndRoute(self.__WB_MANIFEST);
cleanupOutdatedCaches();
registerRoute(new NavigationRoute(createHandlerBoundToURL("/index.html"), { denylist: [/^\/auth\//, /^\/api\//, /^\/contacts\//] }));

// A new version takes over when the page says there's no call to cut off.
self.addEventListener("message", (e) => {
  if (e.data?.type === "SKIP_WAITING") self.skipWaiting();
});

// What each kind of notification says, and where tapping it goes.
function words(n) {
  const who = n.name || callerName(n.number);
  switch (n.kind) {
    case "ring":
      return { title: who, body: "Incoming call", tab: "dialer" };
    case "message":
      return { title: who, body: n.seconds ? `New message, ${duration(n.seconds)}` : "New message", tab: "messages" };
    case "answered":
      return { title: who, body: n.user ? `Answered by ${n.user}` : "Answered", tab: "recents" };
    default:
      return { title: who, body: "Missed call", tab: "recents" };
  }
}

// Every push shows a notification: browsers expect one each time, and Safari
// stops delivering to a page that skips them. A call keeps one notification,
// its tag, which each push about it replaces.
self.addEventListener("push", (e) => {
  let n = {};
  try {
    n = e.data.json();
  } catch {}
  const w = words(n);
  e.waitUntil(
    (async () => {
      const pages = await self.clients.matchAll({ type: "window" });
      const looking = pages.some((c) => c.visibilityState === "visible");
      if (typeof n.unread === "number") {
        await (n.unread ? self.navigator.setAppBadge?.(n.unread) : self.navigator.clearAppBadge?.())?.catch(() => {});
      }
      await self.registration.showNotification(w.title, {
        body: w.body,
        tag: n.tag || n.kind,
        data: { tab: w.tab },
        icon: "/icon-192.png",
        // An open page rings by itself, and an answered call needs no sound.
        silent: n.kind === "answered" || (n.kind === "ring" && looking),
        renotify: n.kind !== "answered",
        requireInteraction: n.kind === "ring",
      });
      // An answered call has nothing left to act on.
      if (n.kind === "answered") {
        for (const old of await self.registration.getNotifications({ tag: n.tag })) old.close();
      }
    })()
  );
});

// Tapping a notification opens the app at the right tab: the one already
// open if there is one.
self.addEventListener("notificationclick", (e) => {
  e.notification.close();
  const tab = e.notification.data?.tab || "messages";
  e.waitUntil(
    (async () => {
      const pages = await self.clients.matchAll({ type: "window", includeUncontrolled: true });
      const page = pages.find((c) => new URL(c.url).origin === self.location.origin);
      if (page) {
        page.postMessage({ type: "open", tab });
        return page.focus();
      }
      return self.clients.openWindow("/#" + tab);
    })()
  );
});

// The push service replaced this device's subscription: tell the server.
self.addEventListener("pushsubscriptionchange", (e) => {
  e.waitUntil(
    (async () => {
      const old = e.oldSubscription;
      const sub = e.newSubscription || (await self.registration.pushManager.subscribe(old.options));
      if (old) await fetch("/api/push", { method: "DELETE", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ endpoint: old.endpoint }) });
      await fetch("/api/push", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(sub) });
    })()
  );
});
