<script>
  import Handset from "./Handset.svelte";
  import { onMount, untrack } from "svelte";
  import { getJSON, SignedOut } from "./lib/api.js";
  import { line } from "./lib/line.svelte.js";
  import { post, refreshUnread } from "./lib/unread.svelte.js";
  import { callerName, dialable, duration, formatWhen, shortWhen } from "./lib/format.js";

  let { onCallBack, onSignedOut } = $props();

  let list = $state(null);
  let failed = $state(false);

  const results = {
    missed: "Missed call",
    message: "Left a message",
    "no message": "No message left",
    answered: "Outgoing call",
    "answered in": "Answered",
    cancelled: "Cancelled",
    "not answered": "Not answered",
  };

  function summary(c) {
    const key = c.result === "answered" && c.direction === "in" ? "answered in" : c.result;
    const parts = [results[key] || c.result];
    if (c.seconds > 0) parts.push(duration(c.seconds));
    if (c.detail) parts.push(c.detail);
    if (c.user) parts.push(c.user);
    return parts.join(" · ");
  }

  const page = 50; // as the server pages the log

  let more = $state(false); // there are older calls to fetch
  let fetchingMore = $state(false);
  let moreFailed = $state(false);

  // load fetches the newest page, or with a list already there, the calls
  // since its newest one.
  async function load() {
    try {
      if (list?.length) {
        const newer = await getJSON("/api/calls?after=" + list[0].id);
        // Another load may have added some of them meanwhile.
        const fresh = newer.filter((c) => c.id > list[0].id);
        if (fresh.length) list = [...fresh, ...list];
      } else {
        const first = await getJSON("/api/calls");
        list = first;
        more = first.length === page;
      }
      failed = false;
      // Looking at the list catches up on missed calls; ones new since
      // the last look stay marked while it\x27s open.
      if (list.length && document.visibilityState === "visible") {
        post("/api/calls/seen", { id: list[0].id }).then(refreshUnread, () => {});
      }
    } catch (e) {
      if (e instanceof SignedOut) onSignedOut();
      failed = list === null;
    }
  }

  // loadMore fetches the page before the oldest call shown.
  async function loadMore() {
    if (!more || fetchingMore || !list?.length) return;
    fetchingMore = true;
    moreFailed = false;
    try {
      const older = await getJSON("/api/calls?before=" + list[list.length - 1].id);
      list = [...list, ...older];
      more = older.length === page;
    } catch (e) {
      if (e instanceof SignedOut) onSignedOut();
      moreFailed = true;
    } finally {
      fetchingMore = false;
    }
  }

  // Older calls load as the end of the list comes near.
  let end = $state();
  // Watching again after each page: still in view then means more to load.
  $effect(() => {
    if (!end) return;
    list?.length;
    const seen = new IntersectionObserver((entries) => entries[0].isIntersecting && loadMore(), { rootMargin: "600px 0px" });
    seen.observe(end);
    return () => seen.disconnect();
  });

  onMount(() => {
    load();
    const refresh = () => document.visibilityState === "visible" && load();
    document.addEventListener("visibilitychange", refresh);
    return () => document.removeEventListener("visibilitychange", refresh);
  });

  // A call ended and went into the log: show it.
  let lastLog = line.log;
  $effect(() => {
    if (line.log === lastLog) return;
    lastLog = line.log;
    untrack(load);
  });
</script>

{#if failed}
  <p class="empty error">Couldn't load the call log.</p>
{:else if list && list.length === 0}
  <p class="empty">No calls yet.</p>
{:else if list}
  <ul class="list recents">
    {#each list as c (c.id)}
      <li class="recent" class:missed={c.result === "missed"} class:new={c.new}>
        <div class="dir" title={c.direction === "in" ? "Incoming" : "Outgoing"}>
          {#if c.direction === "in"}
            <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M19.3 3.3 7 15.6V9H5v10h10v-2H8.4L20.7 4.7z"/></svg>
          {:else}
            <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M9 3v2h8.6L4.3 18.3l1.4 1.4L19 6.4V15h2V3z"/></svg>
          {/if}
        </div>
        <div class="caller">{#if c.new}<span class="dot" title="New"><span class="sr-only">New: </span></span>{/if}{callerName(c.number)}</div>
        <time class="time" datetime={c.time} title={formatWhen(new Date(c.time))}>{shortWhen(new Date(c.time))}</time>
        <div class="when">{summary(c)}</div>
        {#if dialable.test(c.number)}
          <button class="callback" aria-label={"Call " + callerName(c.number)} onclick={() => onCallBack(c.number)}>
            <Handset />
          </button>
        {/if}
      </li>
    {/each}
  </ul>
  {#if more}
    <div class="more" bind:this={end}>
      {#if moreFailed}
        <span>Couldn't load older calls.</span>
        <button class="link" onclick={loadMore}>Try again</button>
      {:else}
        <span>Loading older calls…</span>
      {/if}
    </div>
  {/if}
{/if}
