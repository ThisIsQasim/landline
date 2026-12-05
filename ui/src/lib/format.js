export function callerName(c) {
  if (!c || c === "anonymous") return "Unknown caller";
  return formatNumber(c);
}

// Cities whose area codes have two digits. Other area codes, mobile
// networks (300) and toll-free numbers (800) have three.
const shortCodes = new Set(["21", "22", "41", "42", "51", "52", "55", "61", "71", "81", "91"]);

// A Pakistani number grouped the way phones show it: 0300 0000123,
// 042 55501111, 021 111 000 002, +92 300 0000123. It works on a number still
// being typed; anything else is left as it is.
export function formatNumber(n) {
  if (/^\+92\d+$/.test(n)) return "+92 " + group(n.slice(3));
  if (/^0\d+$/.test(n)) return "0" + group(n.slice(1));
  return n;
}

// Groups a national number without its leading 0.
function group(d) {
  const code = shortCodes.has(d.slice(0, 2)) ? 2 : 3;
  if (d.length <= code) return d;
  const rest = d.slice(code);
  // A UAN: 111 and six digits, in threes.
  if (rest.startsWith("111")) return d.slice(0, code) + " " + rest.match(/.{1,3}/g).join(" ");
  return d.slice(0, code) + " " + rest;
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

// When, as a call log shows it: the time today, then Yesterday, the weekday
// within a week, and the date before that.
export function shortWhen(d) {
  const day = (x) => new Date(x.getFullYear(), x.getMonth(), x.getDate());
  const days = Math.round((day(new Date()) - day(d)) / 86400000);
  if (days === 0) return d.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
  if (days === 1) return "Yesterday";
  if (days < 7) return d.toLocaleDateString([], { weekday: "long" });
  const sameYear = d.getFullYear() === new Date().getFullYear();
  return d.toLocaleDateString([], { day: "numeric", month: "short", year: sameYear ? undefined : "numeric" });
}
