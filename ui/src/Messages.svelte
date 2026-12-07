<script>
  import { onMount, untrack } from "svelte";
  import { getJSON, SignedOut } from "./lib/api.js";
  import { line } from "./lib/line.svelte.js";
  import { post, refreshUnread } from "./lib/unread.svelte.js";
  import { dialable, duration, formatNumber, formatWhen } from "./lib/format.js";
  import { who, contactOf, matchesSearch } from "./lib/contacts.svelte.js";
  import Search from "./Search.svelte";
  import Business from "./Business.svelte";
  import CopyButton from "./CopyButton.svelte";
  import Handset from "./Handset.svelte";

  let { onCallBack, onSignedOut } = $props();

  // The message opened to seek in it and see where it came from: one at a
  // time.
  let open = $state(null);
  let at = $state(0); // seconds into the message playing

  // seek moves to a point in a message, starting it if it isn't playing.
  function seek(m, e) {
    const t = Number(e.currentTarget.value);
    if (playingId !== m.id) toggle(m);
    player.currentTime = t;
    at = t;
  }

  let list = $state(null);
  let failed = $state(false);
  let playingId = $state(null);
  let paused = $state(true);
  let progress = $state(0);
  let player;

  // The search and the filters on: a message shows when it matches them all.
  let query = $state("");
  let on = $state([]);
  const filters = [
    { id: "unheard", label: "Unheard" },
    { id: "known", label: "Known" },
    { id: "unknown", label: "Unknown" },
    { id: "business", label: "Corporates" },
  ];
  const clashes = { known: ["unknown"], unknown: ["known", "business"], business: ["unknown"] };
  const tests = {
    unheard: (m) => !m.heard,
    known: (m) => !!contactOf(m.caller),
    unknown: (m) => !contactOf(m.caller),
    business: (m) => !!contactOf(m.caller)?.business,
  };
  const filtering = $derived(!!query.trim() || on.length > 0);
  const shown = $derived((list || []).filter((m) => on.every((f) => tests[f](m)) && matchesSearch(query, m.caller)));

  async function load() {
    try {
      list = await getJSON("/api/messages");
      failed = false;
    } catch (e) {
      if (e instanceof SignedOut) onSignedOut();
      failed = list === null;
    }
  }

  onMount(() => {
    load();
    const refresh = () => document.visibilityState === "visible" && load();
    document.addEventListener("visibilitychange", refresh);
    return () => {
      document.removeEventListener("visibilitychange", refresh);
      player?.pause();
    };
  });

  // A call ended and went into the log, maybe leaving a message: show it.
  let lastLog = line.log;
  $effect(() => {
    if (line.log === lastLog) return;
    lastLog = line.log;
    untrack(load);
  });

  function toggle(m) {
    if (playingId === m.id) {
      if (player.paused) player.play();
      else player.pause();
      return;
    }
    playingId = m.id;
    progress = 0;
    at = 0;
    if (!m.heard) {
      m.heard = true;
      post("/api/messages/" + encodeURIComponent(m.id) + "/heard").then(refreshUnread, () => {});
    }
    player.src = "/api/messages/" + encodeURIComponent(m.id);
    player.play();
    if ("mediaSession" in navigator) {
      navigator.mediaSession.metadata = new MediaMetadata({
        title: "Message from " + who(m.caller),
        artist: formatWhen(new Date(m.time)),
      });
    }
  }

  let deleting = $state(null);

  async function remove(m) {
    if (!confirm("Delete the message from " + who(m.caller) + "?")) return;
    deleting = m.id;
    try {
      const res = await fetch("/api/messages/" + encodeURIComponent(m.id), { method: "DELETE" });
      if (res.status === 401) return onSignedOut();
      if (!res.ok && res.status !== 404) throw new Error(res.status);
      if (playingId === m.id) {
        player.pause();
        player.removeAttribute("src");
        playingId = null;
        progress = 0;
      }
      list = list.filter((x) => x.id !== m.id);
      refreshUnread();
    } catch {
      alert("Couldn't delete the message. Please try again.");
    } finally {
      deleting = null;
    }
  }

  function timeupdate() {
    at = player.currentTime;
    if (player.duration) progress = player.currentTime / player.duration;
  }

  function ended() {
    playingId = null;
    progress = 0;
    at = 0;
  }
</script>

<audio
  bind:this={player}
  bind:paused
  ontimeupdate={timeupdate}
  onended={ended}
  preload="none"
></audio>

{#snippet deleteButton(m)}
  <button
    class="delete"
    aria-label={"Delete message from " + who(m.caller)}
    disabled={deleting === m.id}
    onclick={(e) => (e.stopPropagation(), remove(m))}
  >
    <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M9 3h6l1 2h4v2H4V5h4zm-3 6h12l-1 12H7zm4 2v8h1.5v-8zm2.5 0v8H14v-8z"/></svg>
  </button>
{/snippet}

{#snippet callButton(m, number)}
  <button
    class="callback"
    aria-label={"Call " + who(m.caller)}
    title="Call"
    onclick={(e) => (e.stopPropagation(), onCallBack(number))}
  >
    <Handset />
  </button>
{/snippet}

{#if failed}
  <p class="empty error">Couldn't load messages.</p>
{:else if list && list.length === 0}
  <p class="empty">No messages yet.</p>
{:else if list}
  <Search bind:query bind:on {filters} {clashes} label="Search messages">
  {#if filtering && !shown.length}
    <p class="empty">No messages match.</p>
  {/if}
  <ul class="list">
    {#each shown as m (m.id)}
      {@const current = playingId === m.id}
      {@const saved = contactOf(m.caller)}
      {@const unsaved = !saved && dialable.test(m.caller)}
      <!-- svelte-ignore a11y_no_noninteractive_element_interactions -->
      <li
        class="message"
        class:unheard={!m.heard}
        class:open={open === m.id}
        aria-expanded={open === m.id}
        onclick={() => (open = open === m.id ? null : m.id)}
        onkeydown={(e) => (e.key === "Enter" || e.key === " ") && e.target === e.currentTarget && (e.preventDefault(), (open = open === m.id ? null : m.id))}
        tabindex="0"
      >
        <button
          class="play"
          class:playing={current && !paused}
          aria-label={(current && !paused ? "Pause" : "Play") + " message from " + who(m.caller)}
          onclick={(e) => (e.stopPropagation(), toggle(m))}
        >
          {#if current && !paused}
            <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M7 5h4v14H7zm6 0h4v14h-4z"/></svg>
          {:else}
            <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M8 5v14l11-7z"/></svg>
          {/if}
        </button>
        <div class="caller">
          {#if !m.heard}<span class="dot" title="Not played"><span class="sr-only">Not played: </span></span>{/if}{who(m.caller)}{#if saved?.business}<Business />{/if}{#if open === m.id && unsaved}<CopyButton number={m.caller} />{/if}{#if saved?.org}<span class="org"><span class="sep">{" · "}</span>{saved.org}</span>{/if}
        </div>
        <div class="length">{duration(m.seconds)}</div>
        <div class="when">{formatWhen(new Date(m.time))}</div>
        {#if open !== m.id}{@render deleteButton(m)}{:else if saved || unsaved}{@render callButton(m, saved ? saved.number : m.caller)}{/if}
        {#if open === m.id}
          <div class="details">
            <div class="seek">
              <input
                class="scrub"
                style:--p={((current ? at : 0) / m.seconds) * 100 + "%"}
                type="range"
                min="0"
                max={m.seconds}
                step="0.1"
                value={current ? at : 0}
                aria-label="Position in the message"
                onclick={(e) => e.stopPropagation()}
                oninput={(e) => seek(m, e)}
              />
              <span class="at">-{duration(Math.ceil(Math.max(0, m.seconds - (current ? at : 0))))}</span>
              {@render deleteButton(m)}
            </div>
            {#if saved}
              <div class="from">
                  {#if saved.label}<span class="label">{saved.label}</span>{/if}
                  <span class="number">{formatNumber(saved.number)}</span>
                <CopyButton number={saved.number} />
              </div>
            {/if}
          </div>
        {:else}
          <div class="progress"><div style:width={(current ? progress * 100 : 0) + "%"}></div></div>
        {/if}
      </li>
    {/each}
  </ul>
  </Search>
{/if}
