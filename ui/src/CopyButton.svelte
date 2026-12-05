<script>
  import { formatNumber } from "./lib/format.js";

  // A button copying a number, which shows a tick for a moment once done.
  let { number } = $props();
  let copied = $state(false);
  let timer;

  async function copy(e) {
    e.stopPropagation();
    await navigator.clipboard.writeText(number).catch(() => {});
    copied = true;
    clearTimeout(timer);
    timer = setTimeout(() => (copied = false), 1500);
  }
</script>

{#if navigator.clipboard?.writeText}
  <button class="icon copy" aria-label={"Copy " + formatNumber(number)} title="Copy" onclick={copy}>
    {#if copied}
      <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M9 16.2 4.8 12l-1.4 1.4L9 19 21 7l-1.4-1.4z"/></svg>
    {:else}
      <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M16 1H4a2 2 0 0 0-2 2v14h2V3h12zm3 4H8a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h11a2 2 0 0 0 2-2V7a2 2 0 0 0-2-2zm0 16H8V7h11z"/></svg>
    {/if}
  </button>
{:else}
  <span></span>
{/if}
