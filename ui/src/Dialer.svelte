<script>
  import { call, startCall, hangup, sendKey, toggleMute } from "./lib/call.svelte.js";
  import { callerName } from "./lib/format.js";

  const keys = [
    ["1", ""], ["2", "ABC"], ["3", "DEF"],
    ["4", "GHI"], ["5", "JKL"], ["6", "MNO"],
    ["7", "PQRS"], ["8", "TUV"], ["9", "WXYZ"],
    ["*", ""], ["0", "+"], ["#", ""],
  ];

  let holdTimer = null;
  let held = false;
  let showKeys = $state(false);

  // Each call starts with the keypad hidden.
  $effect(() => {
    if (!call.active) showKeys = false;
  });

  function press(d) {
    if (held) {
      held = false;
      return;
    }
    if (call.active) sendKey(d);
    else call.number += d;
  }

  // Holding 0 types a +.
  function down(d) {
    if (d !== "0" || call.active) return;
    holdTimer = setTimeout(() => {
      held = true;
      call.number += "+";
    }, 600);
  }

  function up() {
    clearTimeout(holdTimer);
  }

  function backspace() {
    call.number = call.number.slice(0, -1);
  }
</script>

  // Holding the delete button keeps deleting, faster after a moment.
  let repeat = null;

  function startDeleting(e) {
    if (e.button !== 0) return;
    backspace();
    let wait = 450;
    const next = () => {
      backspace();
      wait = Math.max(50, wait * 0.8);
      if (call.number) repeat = setTimeout(next, wait);
    };
    repeat = setTimeout(next, wait);
  }

  function stopDeleting() {
    clearTimeout(repeat);
  }

{#snippet keypad(disabled)}
  <div class="keypad">
    {#each keys as [d, letters] (d)}
      <button
        class="key"
        {disabled}
        onclick={() => press(d)}
        onpointerdown={() => down(d)}
        onpointerup={up}
        onpointerleave={up}
      >
        <b>{d}</b><small>{letters}</small>
      </button>
    {/each}
  </div>
{/snippet}

{#snippet hangupButton()}
  <button class="round hangup" aria-label="Hang up" onclick={hangup}>
    <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M12 9c-1.6 0-3.15.25-4.6.72v3.1c0 .4-.23.74-.56.9-.98.49-1.87 1.12-2.66 1.85a1 1 0 0 1-1.41-.02L.29 13.07a1 1 0 0 1 0-1.41C3.34 8.77 7.46 7 12 7s8.66 1.77 11.71 4.66a1 1 0 0 1 0 1.41l-2.48 2.48a1 1 0 0 1-1.41.02 11.3 11.3 0 0 0-2.66-1.85 1 1 0 0 1-.56-.9v-3.1C15.15 9.25 13.6 9 12 9z"/></svg>
  </button>
{/snippet}

{#if call.active}
  <div class="incall" class:connected={call.connected} class:keys={showKeys}>
    <div class="incall-head">
      <div class="avatar" class:pulse={!call.connected}>
        <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M6.6 10.8a15.1 15.1 0 0 0 6.6 6.6l2.2-2.2a1 1 0 0 1 1-.25 11.4 11.4 0 0 0 3.6.57 1 1 0 0 1 1 1V20a1 1 0 0 1-1 1A17 17 0 0 1 3 4a1 1 0 0 1 1-1h3.5a1 1 0 0 1 1 1c0 1.25.2 2.45.57 3.57a1 1 0 0 1-.25 1z"/></svg>
      </div>
      <div class="incall-number">{callerName(call.dialed)}</div>
      <div class="status" class:live={call.live} aria-live="polite">{call.status}</div>
    </div>

    {#if showKeys}
      <div class="sent-keys" aria-live="polite">{call.keys || " "}</div>
      {@render keypad(!call.connected)}
    {/if}

    <div class="incall-actions">
      <button class="action" class:on={call.muted} aria-pressed={call.muted} onclick={toggleMute}>
        <span class="action-icon">
          {#if call.muted}
            <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M19 11h-1.7c0 .74-.16 1.43-.43 2.05l1.23 1.23c.56-.98.9-2.09.9-3.28zm-4 .17V5a3 3 0 0 0-5.98-.36zM4.27 3 3 4.27l6 6V11a3 3 0 0 0 4.18 2.75l1.66 1.66A5.2 5.2 0 0 1 12 16.3 5.3 5.3 0 0 1 6.7 11H5a7 7 0 0 0 6 6.72V21h2v-3.28a6.9 6.9 0 0 0 2.54-.9L19.73 21 21 19.73z"/></svg>
          {:else}
            <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M12 14a3 3 0 0 0 3-3V5a3 3 0 0 0-6 0v6a3 3 0 0 0 3 3zm5.3-3a5.3 5.3 0 0 1-10.6 0H5a7 7 0 0 0 6 6.72V21h2v-3.28A7 7 0 0 0 19 11z"/></svg>
          {/if}
        </span>
        <span>{call.muted ? "Unmute" : "Mute"}</span>
      </button>
      <div class="action">
        {@render hangupButton()}
        <span>End</span>
      </div>
      <button class="action" class:on={showKeys} aria-pressed={showKeys} onclick={() => (showKeys = !showKeys)}>
        <span class="action-icon">
          <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M6 3a2 2 0 1 0 0 4 2 2 0 0 0 0-4zm6 0a2 2 0 1 0 0 4 2 2 0 0 0 0-4zm6 0a2 2 0 1 0 0 4 2 2 0 0 0 0-4zM6 10a2 2 0 1 0 0 4 2 2 0 0 0 0-4zm6 0a2 2 0 1 0 0 4 2 2 0 0 0 0-4zm6 0a2 2 0 1 0 0 4 2 2 0 0 0 0-4zM12 17a2 2 0 1 0 0 4 2 2 0 0 0 0-4z"/></svg>
        </span>
        <span>Keypad</span>
      </button>
    </div>

  </div>
{:else}
  <div class="dialer">
    <div class="status" aria-live="polite">{call.status}</div>
    <div class="number-row">
      <input
        id="number"
        type="tel"
        inputmode="tel"
        autocomplete="tel"
        placeholder="Number"
        aria-label="Number"
        bind:value={call.number}
        onkeydown={(e) => e.key === "Enter" && startCall()}
      />
      <button
        class="icon"
        aria-label="Delete last digit"
        disabled={!call.number}
        onpointerdown={startDeleting}
        onpointerup={stopDeleting}
        onpointerleave={stopDeleting}
        onpointercancel={stopDeleting}
        oncontextmenu={(e) => e.preventDefault()}
        onclick={(e) => e.detail === 0 && backspace()}
      >
        <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M21 5H8.5L2 12l6.5 7H21a1 1 0 0 0 1-1V6a1 1 0 0 0-1-1zm-3.3 9.3-1.4 1.4-2.3-2.3-2.3 2.3-1.4-1.4 2.3-2.3-2.3-2.3 1.4-1.4 2.3 2.3 2.3-2.3 1.4 1.4-2.3 2.3z"/></svg>
      </button>
    </div>
    {@render keypad(false)}
    <div class="call-buttons">
      <button class="round call" aria-label="Call" onclick={startCall}>
        <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M6.6 10.8a15.1 15.1 0 0 0 6.6 6.6l2.2-2.2a1 1 0 0 1 1-.25 11.4 11.4 0 0 0 3.6.57 1 1 0 0 1 1 1V20a1 1 0 0 1-1 1A17 17 0 0 1 3 4a1 1 0 0 1 1-1h3.5a1 1 0 0 1 1 1c0 1.25.2 2.45.57 3.57a1 1 0 0 1-.25 1z"/></svg>
      </button>
    </div>
    <p class="hint">Headphones avoid echo on calls.</p>
  </div>
{/if}
