<script>
  import { onMount, untrack } from "svelte";
  import { getJSON, SignedOut } from "./lib/api.js";
  import { line } from "./lib/line.svelte.js";
  import { post, refreshUnread } from "./lib/unread.svelte.js";
  import { duration, formatWhen } from "./lib/format.js";
  import { who } from "./lib/contacts.svelte.js";

  let { onSignedOut } = $props();

  let list = $state(null);
  let failed = $state(false);
  let playingId = $state(null);
  let paused = $state(true);
  let progress = $state(0);
  let player;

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
    if (player.duration) progress = player.currentTime / player.duration;
  }

  function ended() {
    playingId = null;
    progress = 0;
  }
</script>

<audio
  bind:this={player}
  bind:paused
  ontimeupdate={timeupdate}
  onended={ended}
  preload="none"
></audio>

{#if failed}
  <p class="empty error">Couldn't load messages.</p>
{:else if list && list.length === 0}
  <p class="empty">No messages yet.</p>
{:else if list}
  <ul class="list">
    {#each list as m (m.id)}
      {@const current = playingId === m.id}
      <li class="message" class:unheard={!m.heard}>
        <button
          class="play"
          aria-label={(current && !paused ? "Pause" : "Play") + " message from " + who(m.caller)}
          onclick={() => toggle(m)}
        >
          {#if current && !paused}
            <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M7 5h4v14H7zm6 0h4v14h-4z"/></svg>
          {:else}
            <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M8 5v14l11-7z"/></svg>
          {/if}
        </button>
        <div class="caller">{#if !m.heard}<span class="dot" title="Not played"><span class="sr-only">Not played: </span></span>{/if}{who(m.caller)}</div>
        <div class="length">{duration(m.seconds)}</div>
        <div class="when">{formatWhen(new Date(m.time))}</div>
        <button
          class="delete"
          aria-label={"Delete message from " + who(m.caller)}
          disabled={deleting === m.id}
          onclick={() => remove(m)}
        >
          <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M9 3h6l1 2h4v2H4V5h4zm-3 6h12l-1 12H7zm4 2v8h1.5v-8zm2.5 0v8H14v-8z"/></svg>
        </button>
        <div class="progress"><div style:width={(current ? progress * 100 : 0) + "%"}></div></div>
      </li>
    {/each}
  </ul>
{/if}
