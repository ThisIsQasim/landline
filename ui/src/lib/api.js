// getJSON fetches an API path; a 401 means the session has ended.
export class SignedOut extends Error {}

export async function getJSON(path) {
  const res = await fetch(path, { cache: "no-store" });
  if (res.status === 401) throw new SignedOut();
  if (!res.ok) throw new Error(path + ": " + res.status);
  return res.json();
}
