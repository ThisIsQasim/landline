<script>
  import Handset from "./Handset.svelte";
  import { call, useSpeaker } from "./lib/call.svelte.js";
  import { devices, canPickSpeaker } from "./lib/devices.svelte.js";

  // What a speaker is, by its name: the phone's receiver, its loudspeaker, a
  // Bluetooth device or something else.
  function kind(d) {
    const l = d?.label || "";
    if (/receiver|earpiece/i.test(l)) return "receiver";
    if (/bluetooth|airpods|buds|beats|hands-free/i.test(l)) return "bluetooth";
    if (/speaker/i.test(l)) return "speaker";
    return "other";
  }
  const names = { receiver: "Receiver", speaker: "Speaker", bluetooth: "" };

  // Where the sound is going now.
  const id = $derived(call.active && devices.playing !== null ? devices.playing : devices.speaker);
  const current = $derived(devices.speakers.find((d) => d.id === id));
  const now = $derived(current ? kind(current) : "other");
  const label = $derived(current ? names[now] || current.label : "Audio");

  // Just the receiver and the loudspeaker: a tap flips between them.
  const receiver = $derived(devices.speakers.find((d) => kind(d) === "receiver"));
  const speaker = $derived(devices.speakers.find((d) => kind(d) === "speaker"));
  const flips = $derived(devices.speakers.length === 2 && receiver && speaker && (now === "receiver" || now === "speaker"));

  let open = $state(false);
  let box;
  let list = $state();

  // The list grows up from its bottom edge: no taller than the room above it,
  // scrolling past that.
  $effect(() => {
    if (list) list.style.maxHeight = Math.max(120, list.getBoundingClientRect().bottom - 8) + "px";
  });

  function tap() {
    if (flips) useSpeaker(now === "receiver" ? speaker.id : receiver.id);
    else open = !open;
  }

  function choose(d) {
    useSpeaker(d.id);
    open = false;
  }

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

{#snippet icon(k)}
  {#if k === "receiver"}
    <Handset />
  {:else if k === "bluetooth"}
    <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M17.7 7.7 12 2h-1v7.6L6.4 5 5 6.4l5.6 5.6L5 17.6 6.4 19l4.6-4.6V22h1l5.7-5.7-4.3-4.3zM13 5.8l1.9 1.9L13 9.6zm1.9 10.5L13 18.2v-3.8z"/></svg>
  {:else}
    <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M3 9v6h4l5 5V4L7 9zm13.5 3A4.5 4.5 0 0 0 14 8v8a4.5 4.5 0 0 0 2.5-4zM14 3.2v2.1a7 7 0 0 1 0 13.4v2.1a9 9 0 0 0 0-17.6z"/></svg>
  {/if}
{/snippet}

{#if canPickSpeaker && devices.speakers.length}
  <div class="audio" bind:this={box}>
    <button
      class="action"
      class:on={now === "speaker"}
      aria-haspopup={flips ? undefined : "menu"}
      aria-expanded={flips ? undefined : open}
      aria-label={"Audio: " + label}
      onclick={tap}
    >
      <span class="action-icon">{@render icon(now)}</span>
      <span>{label}</span>
    </button>
    {#if open}
      <div class="audio-list" role="menu" bind:this={list}>
        {#each devices.speakers as d (d.id)}
          <button role="menuitemradio" aria-checked={d.id === id} onclick={() => choose(d)}>
            <span class="audio-kind">{@render icon(kind(d))}</span>
            <span class="audio-name">{d.label}</span>
            {#if d.id === id}<svg class="tick" viewBox="0 0 24 24" aria-hidden="true"><path d="M9 16.2 4.8 12l-1.4 1.4L9 19 21 7l-1.4-1.4z"/></svg>{/if}
          </button>
        {/each}
      </div>
    {/if}
  </div>
{/if}
