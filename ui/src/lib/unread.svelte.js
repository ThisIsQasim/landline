import { getJSON } from "./api.js";

// What the signed-in person hasn't caught up on: messages they haven't
// played, and calls missed since they last looked at Recents.
export const unread = $state({ messages: 0, missed: 0 });

let asking = false;
let again = false;

// refreshUnread asks the server for the counts. Asked again while an answer
// is on its way, it asks once more after, as that answer may be from before.
export async function refreshUnread() {
  if (asking) {
    again = true;
    return;
  }
  asking = true;
  try {
    do {
      again = false;
      const n = await getJSON("/api/unread").catch(() => null);
      if (!n) break;
      unread.messages = n.messages;
      unread.missed = n.missed;
      // The installed app's icon shows the total too, where the system allows.
      const total = n.messages + n.missed;
      if (total) navigator.setAppBadge?.(total).catch(() => {});
      else navigator.clearAppBadge?.().catch(() => {});
    } while (again);
  } finally {
    asking = false;
  }
}

export function post(path, body) {
  return fetch(path, {
    method: "POST",
    headers: body ? { "Content-Type": "application/json" } : undefined,
    body: body ? JSON.stringify(body) : undefined,
  });
}

// badge is the count as a tab shows it.
export const badge = (n) => (n > 99 ? "99+" : String(n));
