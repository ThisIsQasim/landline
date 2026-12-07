<script>
  import { call, toggleMute, useMic } from "./lib/call.svelte.js";
  import { devices } from "./lib/devices.svelte.js";

  // Mute; held, it lists the microphones to switch to.
  const holdFor = 500; // ms

  let open = $state(false);
  let box;
  let list = $state();
  let timer = null;
  let held = false; // the press opened the list, so its click doesn't mute

  const choices = $derived([{ id: "", label: "Default" }, ...devices.mics]);

  function down(e) {
    if (e.button !== 0 || !devices.mics.length) return;
    held = false;
    timer = setTimeout(() => {
      held = true;
      open = true;
      navigator.vibrate?.(10);
    }, holdFor);
  }

  function up() {
    clearTimeout(timer);
  }

  function tap() {
    if (held) {
      held = false;
      return;
    }
    toggleMute();
  }

  function choose(d) {
    useMic(d.id);
    open = false;
  }

  // The list grows up from its bottom edge, no taller than the room above it,
  // and moves left as far as it must to stay on the screen.
  $effect(() => {
    if (!list) return;
    list.style.maxHeight = Math.max(120, list.getBoundingClientRect().bottom - 8) + "px";
    const over = list.getBoundingClientRect().right - (innerWidth - 12);
    if (over > 0) list.style.left = -over + "px";
  });

  // A tap anywhere else, or Escape, closes the list.
  $effect(() => {
    if (!open) return;
    const away = (e) => !box.contains(e.target) && (open = false);
    const esc = (e) => e.key === "Escape" && (open = false);
    document.addEventListener("pointerdown", away);
    document.addEventListener("keydown", esc);
    return () => {
      document.removeEventListener("pointerdown", away);
      document.removeEventListener("keydown", esc);
    };
  });
</script>

<div class="audio" bind:this={box}>
  <button
    class="action"
    class:on={call.muted}
    aria-pressed={call.muted}
    aria-haspopup={devices.mics.length ? "menu" : undefined}
    aria-expanded={devices.mics.length ? open : undefined}
    title={devices.mics.length ? "Hold to choose the microphone" : undefined}
    onclick={tap}
    onpointerdown={down}
    onpointerup={up}
    onpointerleave={up}
    onpointercancel={up}
    oncontextmenu={(e) => devices.mics.length && e.preventDefault()}
  >
    <span class="action-icon">
      {#if call.muted}
        <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M19 11h-1.7c0 .74-.16 1.43-.43 2.05l1.23 1.23c.56-.98.9-2.09.9-3.28zm-4 .17V5a3 3 0 0 0-5.98-.36zM4.27 3 3 4.27l6 6V11a3 3 0 0 0 4.18 2.75l1.66 1.66A5.2 5.2 0 0 1 12 16.3 5.3 5.3 0 0 1 6.7 11H5a7 7 0 0 0 6 6.72V21h2v-3.28a6.9 6.9 0 0 0 2.54-.9L19.73 21 21 19.73z"/></svg>
      {:else}
        <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M12 14a3 3 0 0 0 3-3V5a3 3 0 0 0-6 0v6a3 3 0 0 0 3 3zm5.3-3a5.3 5.3 0 0 1-10.6 0H5a7 7 0 0 0 6 6.72V21h2v-3.28A7 7 0 0 0 19 11z"/></svg>
      {/if}
    </span>
    <span>{call.muted ? "Unmute" : "Mute"}</span>
  </button>
  {#if open}
    <div class="audio-list" role="menu" aria-label="Microphone" bind:this={list}>
      {#each choices as d (d.id)}
        <button role="menuitemradio" aria-checked={d.id === devices.mic} onclick={() => choose(d)}>
          <span class="audio-kind">
            <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M12 14a3 3 0 0 0 3-3V5a3 3 0 0 0-6 0v6a3 3 0 0 0 3 3zm5.3-3a5.3 5.3 0 0 1-10.6 0H5a7 7 0 0 0 6 6.72V21h2v-3.28A7 7 0 0 0 19 11z"/></svg>
          </span>
          <span class="audio-name">{d.label}</span>
          {#if d.id === devices.mic}<svg class="tick" viewBox="0 0 24 24" aria-hidden="true"><path d="M9 16.2 4.8 12l-1.4 1.4L9 19 21 7l-1.4-1.4z"/></svg>{/if}
        </button>
      {/each}
    </div>
  {/if}
</div>
