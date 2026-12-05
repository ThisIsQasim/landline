<script>
  import Handset from "./Handset.svelte";
  import Business from "./Business.svelte";
  import CopyButton from "./CopyButton.svelte";
  import { onMount, untrack } from "svelte";
  import { getJSON, SignedOut } from "./lib/api.js";
  import { line } from "./lib/line.svelte.js";
  import { post, refreshUnread } from "./lib/unread.svelte.js";
  import { who, contactOf, numbersOf } from "./lib/contacts.svelte.js";
  import { dialable, duration, formatNumber, formatWhen } from "./lib/format.js";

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

  function parts(c) {
    const key = c.result === "answered" && c.direction === "in" ? "answered in" : c.result;
    const p = [results[key] || c.result];
    if (c.seconds > 0) p.push(duration(c.seconds));
    if (c.detail) p.push(c.detail);
    if (c.user) p.push(c.user);
    return p;
  }

  const summary = (c) => parts(c).join(" · ");

  // What an earlier call in a row had that the row's own call didn't: its
  // length, say, or who made it.
  function differs(e, c) {
    const same = new Set(parts(c));
    return parts(e).filter((p) => !same.has(p)).join(" · ");
  }

  // The row opened to show its details, by its group's id: one at a time.
  let open = $state(null);

  function toggle(g) {
    open = open === g.id ? null : g.id;
  }

  const timeOf = (d) => d.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });

  // A day's heading: Today, Yesterday, a weekday this week, else the date.
  function dayLabel(d) {
    const day = (x) => new Date(x.getFullYear(), x.getMonth(), x.getDate());
    const days = Math.round((day(new Date()) - day(d)) / 86400000);
    if (days === 0) return "Today";
    if (days === 1) return "Yesterday";
    if (days < 7) return d.toLocaleDateString([], { weekday: "long" });
    const thisYear = d.getFullYear() === new Date().getFullYear();
    return d.toLocaleDateString([], { weekday: "short", day: "numeric", month: "long", year: thisYear ? undefined : "numeric" });
  }

  const missed = (c) => c.result === "missed";

  // The calls by day, and within a day, calls one after another with the
  // same number, direction and missedness make one row. A group's id is
  // its oldest call's, which stays put as newer calls arrive.
  const byDay = $derived.by(() => {
    const out = [];
    for (const c of list || []) {
      const d = new Date(c.time);
      let day = out[out.length - 1];
      if (!day || day.key !== d.toDateString()) out.push((day = { key: d.toDateString(), label: dayLabel(d), groups: [] }));
      const g = day.groups[day.groups.length - 1];
      const first = g?.calls[0];
      if (first && first.number === c.number && first.direction === c.direction && missed(first) === missed(c)) {
        g.calls.push(c);
        g.id = c.id;
      } else {
        day.groups.push({ id: c.id, calls: [c] });
      }
    }
    return out;
  });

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
      // the last look stay marked while it's open.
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

{#snippet arrow(c)}
  {#if c.direction === "in"}
    <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M19.3 3.3 7 15.6V9H5v10h10v-2H8.4L20.7 4.7z"/></svg>
  {:else}
    <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M9 3v2h8.6L4.3 18.3l1.4 1.4L19 6.4V15h2V3z"/></svg>
  {/if}
{/snippet}

{#if failed}
  <p class="empty error">Couldn't load the call log.</p>
{:else if list && list.length === 0}
  <p class="empty">No calls yet.</p>
{:else if list}
  <ul class="list recents">
    {#each byDay as day (day.key)}
      <li class="day">{day.label}</li>
      {#each day.groups as g (g.id)}
      {@const c = g.calls[0]}
      {@const saved = contactOf(c.number)}
      {@const opens = !!saved || dialable.test(c.number) || g.calls.length > 1}
      <!-- svelte-ignore a11y_no_noninteractive_element_interactions -->
      <li
        class="recent"
        class:missed={missed(c)}
        class:new={g.calls.some((x) => x.new)}
        class:open={open === g.id}
        class:static={!opens}
        aria-expanded={opens ? open === g.id : undefined}
        onclick={() => opens && toggle(g)}
        onkeydown={(e) => opens && (e.key === "Enter" || e.key === " ") && e.target === e.currentTarget && (e.preventDefault(), toggle(g))}
        tabindex={opens ? 0 : undefined}
      >
        <div class="dir" title={c.direction === "in" ? "Incoming" : "Outgoing"}>{@render arrow(c)}</div>
        <div class="caller">{#if g.calls.some((x) => x.new)}<span class="dot" title="New"><span class="sr-only">New: </span></span>{/if}{who(c.number)}{#if saved?.business}<Business />{/if}{#if g.calls.length > 1}<span class="times">{" (" + g.calls.length + ")"}</span>{/if}{#if open === g.id && !saved && dialable.test(c.number)}<CopyButton number={c.number} />{/if}{#if saved?.org}<span class="org"><span class="sep">{" · "}</span>{saved.org}</span>{/if}</div>
        <time class="time" datetime={c.time} title={formatWhen(new Date(c.time))}>{timeOf(new Date(c.time))}</time>
        <div class="when">{summary(c)}</div>
        {#if dialable.test(c.number)}
          <button class="callback" aria-label={"Call " + who(c.number)} onclick={(e) => (e.stopPropagation(), onCallBack(c.number))}>
            <Handset />
          </button>
        {/if}
        {#if open === g.id}
          {@const numbers = saved ? numbersOf(saved) : []}
          <div class="details" class:unlabelled={!numbers.some((n) => n.label)}>
            {#each numbers as n (n.key)}
              <div class="number-line">
                <span class="label">{n.label}</span>
                <button class="saved-number" aria-label={"Call " + (n.label ? n.label + " " : "") + formatNumber(n.number)} onclick={(e) => (e.stopPropagation(), onCallBack(n.number))}>
                  {formatNumber(n.number)}
                </button>
                <CopyButton number={n.number} />
                <span class="this">{numbers.length > 1 && n.key === saved?.key ? "this call" : ""}</span>
              </div>
            {/each}
            {#if g.calls.length > 1}
              <div class="earlier">
                Also at
                {#each g.calls.slice(1) as e, i (e.id)}{i ? ", " : " "}<time datetime={e.time} title={formatWhen(new Date(e.time))}>{timeOf(new Date(e.time))}</time>{#if differs(e, c)}{" (" + differs(e, c) + ")"}{/if}{/each}
              </div>
            {/if}
          </div>
        {/if}
      </li>
      {/each}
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
