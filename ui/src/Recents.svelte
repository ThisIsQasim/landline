<script>
  import { onMount } from "svelte";
  import { getJSON, SignedOut } from "./lib/api.js";
  import { callerName, dialable, duration, formatWhen } from "./lib/format.js";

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
    const parts = [formatWhen(new Date(c.time)), results[key] || c.result];
    if (c.seconds > 0) parts.push(duration(c.seconds));
    if (c.detail) parts.push(c.detail);
    if (c.user) parts.push(c.user);
    return parts.join(" · ");
  }

  async function load() {
    try {
      list = await getJSON("/api/calls");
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
    return () => document.removeEventListener("visibilitychange", refresh);
  });
</script>

{#if failed}
  <p class="empty error">Couldn't load the call log.</p>
{:else if list && list.length === 0}
  <p class="empty">No calls yet.</p>
{:else if list}
  <ul class="list recents">
    {#each list as c, i (i)}
      <li class="recent" class:missed={c.result === "missed"}>
        <div class="dir" title={c.direction === "in" ? "Incoming" : "Outgoing"}>
          {#if c.direction === "in"}
            <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M19.3 3.3 7 15.6V9H5v10h10v-2H8.4L20.7 4.7z"/></svg>
          {:else}
            <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M9 3v2h8.6L4.3 18.3l1.4 1.4L19 6.4V15h2V3z"/></svg>
          {/if}
        </div>
        <div class="caller">{callerName(c.number)}</div>
        <div class="when">{summary(c)}</div>
        {#if dialable.test(c.number)}
          <button class="callback" aria-label={"Call " + c.number} onclick={() => onCallBack(c.number)}>
            <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M6.6 10.8a15.1 15.1 0 0 0 6.6 6.6l2.2-2.2a1 1 0 0 1 1-.25 11.4 11.4 0 0 0 3.6.57 1 1 0 0 1 1 1V20a1 1 0 0 1-1 1A17 17 0 0 1 3 4a1 1 0 0 1 1-1h3.5a1 1 0 0 1 1 1c0 1.25.2 2.45.57 3.57a1 1 0 0 1-.25 1z"/></svg>
          </button>
        {/if}
      </li>
    {/each}
  </ul>
{/if}
