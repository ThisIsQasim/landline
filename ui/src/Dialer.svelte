<script>
  import Handset from "./Handset.svelte";
  import { call, startCall, hangup, sendKey, toggleRecord, canRecord, listening, takeOver } from "./lib/call.svelte.js";
  import { formatNumber } from "./lib/format.js";
  import { who, nameOf, dialNumber } from "./lib/contacts.svelte.js";
  import ContactPicker from "./ContactPicker.svelte";
  import AudioButton from "./AudioButton.svelte";
  import MuteButton from "./MuteButton.svelte";

  const keys = [
    ["1", ""], ["2", "ABC"], ["3", "DEF"],
    ["4", "GHI"], ["5", "JKL"], ["6", "MNO"],
    ["7", "PQRS"], ["8", "TUV"], ["9", "WXYZ"],
    ["*", ""], ["0", "+"], ["#", ""],
  ];

  let holdTimer = null;
  let held = false;
  let showKeys = $state(false);
  let picking = $state(false); // choosing a contact instead of typing

  function pick(number) {
    call.number = number;
    picking = false;
  }

  // Each call starts with the keypad hidden.
  $effect(() => {
    if (!call.active) showKeys = false;
  });

  // Listening in on the voice AI, the keypad belongs to it, not the page.
  $effect(() => {
    if (listening()) showKeys = false;
  });
  const voice = $derived(call.voice || "The voice AI");
  const agentNote = $derived({ ai: `${voice} is on this call`, screening: `${voice} is screening this call` });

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

  // The field shows the number grouped; typing in it keeps only what can be
  // dialled, with the cursor after the same digit as before.
  function typed(e) {
    const el = e.target;
    const before = el.value.slice(0, el.selectionStart).replace(/[^\d+*#]/g, "").length;
    call.number = el.value.replace(/[^\d+*#]/g, "");
    const shown = formatNumber(call.number);
    el.value = shown;
    let at = 0;
    for (let n = 0; at < shown.length && n < before; at++) if (shown[at] !== " ") n++;
    el.setSelectionRange(at, at);
  }

  // With the field empty, a number can be pasted in: as it would be
  // dialled, without its spaces, dashes or the +92 of a Pakistani number.
  const canPaste = !!navigator.clipboard?.readText;

  async function paste() {
    const text = await navigator.clipboard.readText().catch(() => "");
    const number = dialNumber(text.replace(/[^\d+]/g, "").replace(/(.)\+/g, "$1"));
    if (number) call.number = number;
  }

  function backspace() {
    call.number = call.number.slice(0, -1);
  }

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

  // Typing on a keyboard works like the keypad, unless another field has
  // the keys: digits, * # and + dial (or, on a call, send tones),
  // Backspace deletes, Enter calls and Escape clears.
  let pressed = $state("");
  let pressedTimer;

  function flash(d) {
    pressed = d;
    clearTimeout(pressedTimer);
    pressedTimer = setTimeout(() => (pressed = ""), 150);
  }

  function keyboard(e) {
    if (e.ctrlKey || e.metaKey || e.altKey || e.defaultPrevented || picking) return;
    const t = e.target;
    if (t.closest?.("input, textarea, select, [contenteditable]")) return;
    const k = e.key;
    if (call.active) {
      if (/^[0-9*#]$/.test(k) && call.connected) {
        e.preventDefault();
        showKeys = true;
        sendKey(k);
        flash(k);
      }
      return;
    }
    if (/^[0-9*#+]$/.test(k)) {
      e.preventDefault();
      call.number += k;
      flash(k === "+" ? "0" : k);
    } else if (k === "Backspace" && call.number) {
      e.preventDefault();
      backspace();
    } else if (k === "Enter" && call.number && !t.closest?.("button, a")) {
      e.preventDefault();
      startCall();
    } else if (k === "Escape" && call.number) {
      call.number = "";
    }
  }
</script>

<svelte:window onkeydown={keyboard} />

{#snippet keypad(disabled)}
  <div class="keypad">
    {#each keys as [d, letters] (d)}
      <button
        class="key"
        class:pressed={pressed === d}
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
    <Handset down />
  </button>
{/snippet}

{#if call.active}
  <div class="incall" class:connected={call.connected} class:keys={showKeys} class:typed={!!call.keys}>
    <div class="incall-head">
      <div class="avatar" class:pulse={!call.connected}>
        <Handset />
      </div>
      <div class="incall-number">{who(call.dialed)}</div>
      <div class="status" class:live={call.live} aria-live="polite">{call.status}{#if call.recording && call.connected}<span class="rec"><span class="sr-only">, </span>REC</span>{/if}</div>
      {#if listening()}<div class="agent-note" aria-live="polite">{agentNote[call.who]}</div>{/if}
    </div>

    {#if showKeys}
      <div class="sent-keys" aria-live="polite">{call.keys || " "}</div>
      {@render keypad(!call.connected)}
    {/if}

    <div class="incall-actions">
      <div class="action-row">
        <AudioButton />
        <button class="action" class:on={showKeys} aria-pressed={showKeys} disabled={listening()} onclick={() => (showKeys = !showKeys)}>
          <span class="action-icon">
            <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M6 3a2 2 0 1 0 0 4 2 2 0 0 0 0-4zm6 0a2 2 0 1 0 0 4 2 2 0 0 0 0-4zm6 0a2 2 0 1 0 0 4 2 2 0 0 0 0-4zM6 10a2 2 0 1 0 0 4 2 2 0 0 0 0-4zm6 0a2 2 0 1 0 0 4 2 2 0 0 0 0-4zm6 0a2 2 0 1 0 0 4 2 2 0 0 0 0-4zM12 17a2 2 0 1 0 0 4 2 2 0 0 0 0-4z"/></svg>
          </span>
          <span>Keypad</span>
        </button>
        {#if listening()}
          <button class="action take-over" onclick={takeOver}>
            <span class="action-icon">
              <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M12 14a3 3 0 0 0 3-3V5a3 3 0 0 0-6 0v6a3 3 0 0 0 3 3zm5.3-3a5.3 5.3 0 0 1-10.6 0H5a7 7 0 0 0 6 6.72V21h2v-3.28A7 7 0 0 0 19 11z"/></svg>
            </span>
            <span>Take over</span>
          </button>
        {:else}
          <MuteButton />
        {/if}
      </div>
      <div class="end-row">
        <button class="action record" class:on={call.recording} aria-pressed={call.recording} disabled={!canRecord()} onclick={toggleRecord}>
          <span class="action-icon">
            {#if call.recording}
              <svg viewBox="0 0 24 24" aria-hidden="true"><rect x="7" y="7" width="10" height="10" rx="1.5"/></svg>
            {:else}
              <svg viewBox="0 0 24 24" aria-hidden="true"><circle cx="12" cy="12" r="6"/></svg>
            {/if}
          </span>
          <span>{call.recording ? "Stop" : "Record"}</span>
        </button>
        <div class="action end">
          {@render hangupButton()}
          <span>End</span>
        </div>
        {#if showKeys}
          <button class="link hide-keys" onclick={() => (showKeys = false)}>Hide</button>
        {/if}
      </div>
    </div>

  </div>
{:else if picking}
  <ContactPicker onPick={pick} onClose={() => (picking = false)} />
{:else}
  <div class="dialer">
    <div class="status" class:named={!call.status && nameOf(call.number)} aria-live="polite">{call.status || nameOf(call.number)}</div>
    <div class="number-row">
      <button class="icon" aria-label="Contacts" title="Contacts" onclick={() => (picking = true)}>
        <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M12 12a4.5 4.5 0 1 0 0-9 4.5 4.5 0 0 0 0 9zm0 2c-4.4 0-8 2.2-8 5v2h16v-2c0-2.8-3.6-5-8-5z"/></svg>
      </button>
      <input
        id="number"
        class:long={call.number.length > 11}
        class:longer={call.number.length > 13}
        type="tel"
        inputmode="tel"
        autocomplete="tel"
        aria-label="Number"
        value={formatNumber(call.number)}
        oninput={typed}
        onkeydown={(e) => e.key === "Enter" && startCall()}
      />
      {#if !call.number}
        <button class="icon" class:hidden={!canPaste} aria-label="Paste a number" title="Paste" disabled={!canPaste} onclick={paste}>
          <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M19 3h-4.2a3 3 0 0 0-5.6 0H5a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h14a2 2 0 0 0 2-2V5a2 2 0 0 0-2-2zm-7-.5a1 1 0 1 1 0 2 1 1 0 0 1 0-2zM19 19H5V5h2v3h10V5h2z"/></svg>
        </button>
      {:else}
      <button
        class="icon"
        aria-label="Delete last digit"
        onpointerdown={startDeleting}
        onpointerup={stopDeleting}
        onpointerleave={stopDeleting}
        onpointercancel={stopDeleting}
        oncontextmenu={(e) => e.preventDefault()}
        onclick={(e) => e.detail === 0 && backspace()}
      >
        <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M21 5H8.5L2 12l6.5 7H21a1 1 0 0 0 1-1V6a1 1 0 0 0-1-1zm-3.3 9.3-1.4 1.4-2.3-2.3-2.3 2.3-1.4-1.4 2.3-2.3-2.3-2.3 1.4-1.4 2.3 2.3 2.3-2.3 1.4 1.4-2.3 2.3z"/></svg>
      </button>
      {/if}
    </div>
    {@render keypad(false)}
    <div class="call-buttons">
      <button class="round call" aria-label="Call" onclick={startCall}>
        <Handset />
      </button>
    </div>
  </div>
{/if}
