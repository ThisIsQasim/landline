"use strict";

// Tells the server this page is still here, so calls ring it. A worker
// keeps its timers running when the browser throttles a background page's;
// a page that's frozen or asleep stops beating, and the server stops
// counting it after 30 seconds.
//
// The page posts its line stream's ID to start, or null to stop. The worker
// posts the ID back when the server no longer knows that stream.

let timer = null;

onmessage = (e) => {
  clearInterval(timer);
  timer = null;
  const id = e.data;
  if (!id) return;
  const beat = async () => {
    try {
      const r = await fetch("/api/line/alive?id=" + encodeURIComponent(id), { method: "POST" });
      if (r.status === 404) postMessage(id);
    } catch {
      // offline: the page's own watchdog notices
    }
  };
  beat();
  timer = setInterval(beat, 10000);
};
