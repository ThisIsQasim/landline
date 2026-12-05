export function callerName(c) {
  if (!c || c === "anonymous") return "Unknown caller";
  return c;
}

export function duration(s) {
  s = Math.max(0, Math.round(s));
  return Math.floor(s / 60) + ":" + String(s % 60).padStart(2, "0");
}

export function formatWhen(d) {
  const today = new Date();
  const yesterday = new Date(today);
  yesterday.setDate(today.getDate() - 1);
  const time = d.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
  if (d.toDateString() === today.toDateString()) return "Today, " + time;
  if (d.toDateString() === yesterday.toDateString()) return "Yesterday, " + time;
  const sameYear = d.getFullYear() === today.getFullYear();
  return d.toLocaleDateString([], { day: "numeric", month: "short", year: sameYear ? undefined : "numeric" }) + ", " + time;
}

export const dialable = /^\+?\d{3,20}$/;

// A moment, as briefly as is clear: the time today, else the day and time.
export function since(ms) {
  const d = new Date(ms);
  if (d.toDateString() === new Date().toDateString()) {
    return d.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
  }
  return formatWhen(d);
}
