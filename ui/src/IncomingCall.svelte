<script>
  import Handset from "./Handset.svelte";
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

<section class="incoming" aria-labelledby="incoming-number">
  <div class="incall-head">
    <div class="avatar pulse">
      <Handset />
    </div>
    <div class="incall-number" id="incoming-number">{callerName(line.number)}</div>
    <div class="status" role="alert">Incoming call</div>
  </div>
  <div class="incoming-actions">
    <div class="action">
      <button class="round hangup" aria-label="Decline, send to voicemail" disabled={sending} onclick={decline}>
        <Handset down />
      </button>
      <span>Decline</span>
    </div>
    <div class="action">
      <button class="round call" aria-label="Answer" onclick={onAnswer}>
        <Handset />
      </button>
      <span>Answer</span>
    </div>
  </div>
  <p class="hint">Declined calls go to voicemail.</p>
</section>
