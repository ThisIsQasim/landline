<script>
  import { line, sendToVoicemail } from "./lib/line.svelte.js";
  import { callerName } from "./lib/format.js";

  let { onAnswer } = $props();
  let sending = $state(false);

  async function decline() {
    sending = true;
    try {
      await sendToVoicemail();
    } finally {
      sending = false;
    }
  }
</script>

<div class="incoming" role="alertdialog" aria-labelledby="incoming-number" aria-describedby="incoming-label">
  <div class="incall-head">
    <div class="avatar pulse">
      <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M6.6 10.8a15.1 15.1 0 0 0 6.6 6.6l2.2-2.2a1 1 0 0 1 1-.25 11.4 11.4 0 0 0 3.6.57 1 1 0 0 1 1 1V20a1 1 0 0 1-1 1A17 17 0 0 1 3 4a1 1 0 0 1 1-1h3.5a1 1 0 0 1 1 1c0 1.25.2 2.45.57 3.57a1 1 0 0 1-.25 1z"/></svg>
    </div>
    <div class="incall-number" id="incoming-number">{callerName(line.number)}</div>
    <div class="status" id="incoming-label">Incoming call</div>
  </div>
  <div class="incoming-actions">
    <div class="action">
      <button class="round hangup" aria-label="Decline, send to voicemail" disabled={sending} onclick={decline}>
        <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M12 9c-1.6 0-3.15.25-4.6.72v3.1c0 .4-.23.74-.56.9-.98.49-1.87 1.12-2.66 1.85a1 1 0 0 1-1.41-.02L.29 13.07a1 1 0 0 1 0-1.41C3.34 8.77 7.46 7 12 7s8.66 1.77 11.71 4.66a1 1 0 0 1 0 1.41l-2.48 2.48a1 1 0 0 1-1.41.02 11.3 11.3 0 0 0-2.66-1.85 1 1 0 0 1-.56-.9v-3.1C15.15 9.25 13.6 9 12 9z"/></svg>
      </button>
      <span>Decline</span>
    </div>
    <div class="action">
      <button class="round call" aria-label="Answer" onclick={onAnswer}>
        <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M6.6 10.8a15.1 15.1 0 0 0 6.6 6.6l2.2-2.2a1 1 0 0 1 1-.25 11.4 11.4 0 0 0 3.6.57 1 1 0 0 1 1 1V20a1 1 0 0 1-1 1A17 17 0 0 1 3 4a1 1 0 0 1 1-1h3.5a1 1 0 0 1 1 1c0 1.25.2 2.45.57 3.57a1 1 0 0 1-.25 1z"/></svg>
      </button>
      <span>Answer</span>
    </div>
  </div>
  <p class="hint">Declined calls go to voicemail.</p>
</div>
