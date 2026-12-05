// The microphone and speaker calls use, chosen in the menu and remembered on
// this device. "" is the system's default.
export const devices = $state({
  mics: [],      // { id, label }
  speakers: [],
  mic: localStorage.getItem("mic") || "",
  speaker: localStorage.getItem("speaker") || "",
  named: false,  // the browser gives the devices' names: only once the microphone is allowed
  playing: null, // on a call, the speaker its sound actually goes to
});

// Browsers that can send sound to a chosen speaker. iPhones can't: there
// the sound follows the phone's own choice.
export const canPickSpeaker = typeof HTMLMediaElement !== "undefined" && "setSinkId" in HTMLMediaElement.prototype;

// The browsers' own stand-ins for the default, which "" already covers.
const standIn = (id) => id === "default" || id === "communications" || id === "";

export async function listDevices() {
  const all = (await navigator.mediaDevices?.enumerateDevices().catch(() => [])) || [];
  const pick = (kind) =>
    all.filter((d) => d.kind === kind && !standIn(d.deviceId)).map((d, i) => ({ id: d.deviceId, label: d.label || `${kind === "audioinput" ? "Microphone" : "Speaker"} ${i + 1}` }));
  devices.named = all.some((d) => d.label);
  devices.mics = pick("audioinput");
  devices.speakers = canPickSpeaker ? pick("audiooutput") : [];
}

if (typeof navigator !== "undefined" && navigator.mediaDevices) {
  navigator.mediaDevices.addEventListener?.("devicechange", () => listDevices());
}

// nameDevices asks for the microphone once, so the browser names the devices.
export async function nameDevices() {
  try {
    const s = await navigator.mediaDevices.getUserMedia({ audio: true });
    s.getTracks().forEach((t) => t.stop());
  } catch {
    // refused: the list stays unnamed
  }
  await listDevices();
}

export function remember(kind, id) {
  devices[kind] = id;
  if (id) localStorage.setItem(kind, id);
  else localStorage.removeItem(kind);
}

// getMic opens the chosen microphone, or the default one if it's gone.
export async function getMic() {
  const audio = { echoCancellation: true, noiseSuppression: true, autoGainControl: true };
  if (devices.mic) {
    try {
      return await navigator.mediaDevices.getUserMedia({ audio: { ...audio, deviceId: { exact: devices.mic } } });
    } catch (e) {
      if (e?.name !== "OverconstrainedError" && e?.name !== "NotFoundError") throw e;
    }
  }
  return navigator.mediaDevices.getUserMedia({ audio });
}

// toSpeaker sends an audio element's or context's sound to the chosen speaker,
// or the default one if that can't be had, and notes which it went to.
export async function toSpeaker(out) {
  if (!out?.setSinkId) return;
  try {
    await out.setSinkId(devices.speaker);
  } catch {
    await out.setSinkId("").catch(() => {});
  }
  devices.playing = out.sinkId ?? "";
}
