import { getJSON } from "./api.js";
import { callerName } from "./format.js";

// The signed-in person's own contacts, which give callers their names.
export const contacts = $state({
  names: {}, // number key → name
  byKey: {}, // number key → the contact in list
  list: [], // { name, number, key, label, org, business }, by name; org is "" for a business
  count: 0,
  shortcut: { connected: false, synced: 0 },
  loaded: false,
});

// numberKey is a number as contacts are matched by, the same as the
// server's: Pakistani numbers as national digits without the 0, others with
// + and their country code.
export function numberKey(s) {
  s = String(s || "").trim().replace(/^tel:/, "");
  const plus = s.startsWith("+");
  const d = s.replace(/\D/g, "");
  if (!d) return "";
  if (plus) return d.startsWith("92") ? d.slice(2) : "+" + d;
  if (d.startsWith("0092")) return d.slice(4);
  if (d.startsWith("00")) return "+" + d.slice(2);
  if (d.startsWith("0")) return d.slice(1);
  if (d.length === 12 && d.startsWith("92")) return d.slice(2);
  return d;
}

// savedKey is the key a number is saved under in the contacts, "" when it
// isn't. A local number called without its area code matches a contact
// saved with one.
function savedKey(number) {
  const key = numberKey(number);
  if (!key) return "";
  const names = contacts.names;
  if (names[key]) return key;
  if (key.length < 6 || key.length > 8 || key[0] === "+") return "";
  for (const k in names) {
    const extra = k.length - key.length;
    if ((extra === 2 || extra === 3) && k.endsWith(key)) return k;
  }
  return "";
}

// nameOf is the person's name for a number, "" without one.
export function nameOf(number) {
  return contacts.names[savedKey(number)] || "";
}

// contactOf is the contact a number is saved as: { name, number, key, label,
// org }, or null.
export function contactOf(number) {
  return contacts.byKey[savedKey(number)] || null;
}

// numbersOf gives all the numbers saved for a contact: those with the same
// name and company.
export function numbersOf(c) {
  return contacts.list.filter((o) => o.name === c.name && o.org === c.org);
}

// who is how a caller shows: their name, else their number.
export function who(number) {
  return nameOf(number) || callerName(number);
}

export async function loadContacts() {
  const v = await getJSON("/api/contacts");
  const names = {};
  const byKey = {};
  const list = [];
  for (const c of v.contacts) {
    const k = numberKey(c.number);
    if (!k || k in names) continue;
    names[k] = c.name;
    // A company's own card is named after it: a business, whose company
    // shows once, as its name.
    const business = !!c.org && c.org.toLowerCase() === c.name.toLowerCase();
    byKey[k] = { name: c.name, number: dialNumber(c.number), key: k, label: c.label || "", org: business ? "" : c.org || "", business };
    list.push(byKey[k]);
  }
  list.sort((a, b) => a.name.localeCompare(b.name, undefined, { sensitivity: "base" }));
  contacts.names = names;
  contacts.byKey = byKey;
  contacts.list = list;
  contacts.count = Object.keys(names).length;
  contacts.shortcut = v.shortcut;
  contacts.loaded = true;
}

export function forgetContacts() {
  contacts.names = {};
  contacts.byKey = {};
  contacts.list = [];
  contacts.count = 0;
  contacts.shortcut = { connected: false, synced: 0 };
  contacts.loaded = false;
}

const send = (method, path, body, type) =>
  fetch(path, { method, body, headers: type ? { "Content-Type": type } : {} });

// importContacts replaces the person's contacts with a vCard file's.
export async function importContacts(file) {
  const r = await send("POST", "/api/contacts", file, "text/vcard");
  if (!r.ok) throw new Error(r.status === 400 ? "No contacts with phone numbers in that file." : "Couldn't import them.");
  await loadContacts();
  return (await r.json()).saved;
}

export async function clearContacts() {
  await send("DELETE", "/api/contacts");
  await loadContacts();
}

export async function disconnectShortcut() {
  await send("DELETE", "/api/contacts/shortcut");
  await loadContacts();
}

// dialNumber is a contact's number as the dialer takes it: digits, with
// Pakistani numbers in their national form (0300…) and others with their +.
export function dialNumber(s) {
  s = String(s || "").trim().replace(/^tel:/, "");
  const d = s.replace(/\D/g, "");
  if (s.startsWith("+")) return d.startsWith("92") ? "0" + d.slice(2) : "+" + d;
  if (d.startsWith("0092")) return "0" + d.slice(4);
  return d;
}

// Letters without their accents, for searching names.
const plain = (s) => s.normalize("NFD").replace(/[̀-ͯ]/g, "").toLowerCase();

// scorer gives how well a contact matches a search, already plain and
// trimmed: 0 is best, -1 is no match. A name that starts with what was typed
// beats one with a later word starting with it, which beats one that only
// contains it, then the company matching, then the number's label; digits
// match numbers the same way.
function scorer(q) {
  const digits = q.replace(/[\s()+-]/g, "");
  if (/^\d+$/.test(digits)) {
    const d = digits.replace(/^0+/, "");
    return (c) => (c.key.startsWith(d) || c.number.startsWith(digits) ? 0 : c.key.includes(d) || c.number.includes(digits) ? 1 : -1);
  }
  const words = q.split(/\s+/);
  const byWords = (s, split) => s.startsWith(q) || words.every((w) => s.split(split).some((p) => p.startsWith(w)));
  return (c) => {
    const full = plain(c.name);
    if (full.startsWith(q)) return 0;
    if (words.every((w) => full.split(/[\s\-.,()'"]+/).some((p) => p.startsWith(w)))) return 1;
    if (full.includes(q)) return 2;
    // The company: below anyone whose own name matches.
    const org = plain(c.org);
    if (org && byWords(org, /[\s\-.,()'"]+/)) return 3;
    // Then the number's label: "work", "home".
    const label = plain(c.label);
    if (label && byWords(label, /\s+/)) return 4;
    return -1;
  };
}

// matchesSearch says whether a search matches a call or message's number:
// the contact saved for it, by the same rules as the contact search, or the
// number's digits; names, such as who took a call, match by their words.
export function matchesSearch(query, number, names = []) {
  const q = plain(query.trim());
  if (!q) return true;
  const key = numberKey(number);
  const c = contactOf(number) || { name: "", org: "", label: "", key, number: String(number || "") };
  if (scorer(q)(c) >= 0) return true;
  const words = q.split(/\s+/);
  return names.some((n) => n && words.every((w) => plain(n).split(/\s+/).some((p) => p.startsWith(w))));
}

// rankContacts gives the contacts a search matches, best first, as scorer
// ranks them.
// Among equals, and with nothing typed, the people in recent calls come
// first, latest first, then everyone by name. recent is number keys, latest
// first.
export function rankContacts(query, recent = []) {
  const order = new Map(recent.map((k, i) => [k, i]));
  const latest = (a, b) =>
    (order.get(a.key) ?? Infinity) - (order.get(b.key) ?? Infinity) ||
    a.name.localeCompare(b.name, undefined, { sensitivity: "base" });
  const q = plain(query.trim());
  if (!q) return [...contacts.list].sort(latest);
  const score = scorer(q);
  const scored = [];
  for (const c of contacts.list) {
    const s = score(c);
    if (s >= 0) scored.push([s, c]);
  }
  return scored.sort((a, b) => a[0] - b[0] || latest(a[1], b[1])).map(([, c]) => c);
}

// recentKeys gives the number keys of the latest calls, latest first.
export async function recentKeys() {
  const calls = await getJSON("/api/calls").catch(() => []);
  return [...new Set(calls.map((c) => numberKey(c.number)).filter(Boolean))];
}
