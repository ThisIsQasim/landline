<script>
  import { onMount } from "svelte";
  import { registerSW } from "virtual:pwa-register";
  import { getJSON, SignedOut } from "./lib/api.js";
  import { call, answerCall } from "./lib/call.svelte.js";
  import { line, watchLine, stopWatching, startRingtone, stopRingtone } from "./lib/line.svelte.js";
  import { callerName, since } from "./lib/format.js";
  import IncomingCall from "./IncomingCall.svelte";
  import Messages from "./Messages.svelte";
  import Recents from "./Recents.svelte";
  import Dialer from "./Dialer.svelte";

  let me = $state(null);
  let view = $state("loading"); // loading, signin, app
  let tab = $state("messages");
  let updateReady = $state(false);
  let updateSW;

  const tabs = [
    { id: "recents", label: "Recents" },
    { id: "dialer", label: "Call" },
    { id: "messages", label: "Messages" },
  ];

  function select(id) {
    tab = id;
    history.replaceState(null, "", "#" + id);
  }

  function signedOut() {
    stopWatching();
    me = null;
    view = "signin";
  }

  let menuOpen = $state(false);

  function closeMenu(e) {
    if (menuOpen && !e.target.closest(".who")) menuOpen = false;
  }

  async function signOut() {
    menuOpen = false;
    await fetch("/auth/logout", { method: "POST" });
    signedOut();
  }

  // An incoming call rings on this page unless it's already on a call.
  const ringing = $derived(view === "app" && line.state === "ringing" && !call.active);
  const onVoicemail = $derived(view === "app" && line.state === "voicemail" && !call.active);

  // Whether calls can work: this page reaches the server, and the server's
  // line is registered.
  const health = $derived(
    line.link === "down" ? "offline"
    : line.link === "connecting" ? "checking"
    : line.sip === "registered" ? "ready"
    : line.sip === "down" ? "down"
    : "checking"
  );
  const healthLabel = { ready: "Line ready", down: "Line down", offline: "Not connected", checking: "Checking line" };
  const healthDetail = $derived(
    health === "ready" ? `Registered since ${since(line.since)}`
    : health === "down" ? `Not registered since ${since(line.since)}`
    : health === "offline" ? "Can't reach the phone server"
    : "Waiting for the phone server"
  );

  $effect(() => {
    if (ringing) {
      startRingtone();
      document.title = "Incoming call · Phone";
    } else {
      stopRingtone();
      document.title = "Phone";
    }
  });

  function answer() {
    stopRingtone();
    select("dialer");
    answerCall(line.number);
  }

  function callBack(number) {
    if (call.active) return;
    call.number = number;
    select("dialer");
  }

  onMount(async () => {
    updateSW = registerSW({ onNeedRefresh: () => (updateReady = true) });
    try {
      me = await getJSON("/api/me");
    } catch (e) {
      view = "signin";
      return;
    }
    view = "app";
    watchLine();
    const wanted = location.hash.slice(1);
    select(tabs.some((t) => t.id === wanted) ? wanted : tabs[0].id);
  });
</script>

<svelte:window onclick={closeMenu} onkeydown={(e) => e.key === "Escape" && (menuOpen = false)} />

<header class="bar">
  <div class="brand">
    <h1>Phone</h1>
    {#if view === "app"}
      <span class="health {health}" role="status" title={healthDetail}>
        <span class="dot" aria-hidden="true"></span>{healthLabel[health]}
      </span>
    {/if}
  </div>
  {#if me}
    <div class="who">
      <button
        class="user"
        aria-haspopup="menu"
        aria-expanded={menuOpen}
        onclick={() => (menuOpen = !menuOpen)}
      >
        <span>{me.name}</span>
        <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M7 10l5 5 5-5z"/></svg>
      </button>
      {#if menuOpen}
        <div class="menu" role="menu">
          <button role="menuitem" onclick={signOut}>Sign out</button>
        </div>
      {/if}
    </div>
  {/if}
</header>

{#if ringing}
  <IncomingCall onAnswer={answer} />
{/if}

<main class:has-tabs={view === "app"}>
  {#if view === "signin"}
    <section class="center">
      <div class="card narrow">
        <h2>Sign in</h2>
        <p class="muted">Sign in to listen to your messages and make calls.</p>
        <a class="button primary" href="/auth/login">Sign in</a>
      </div>
    </section>
  {:else if view === "app"}
    {#if tab === "messages"}
      <Messages onSignedOut={signedOut} />
    {:else if tab === "recents"}
      <Recents onCallBack={callBack} onSignedOut={signedOut} />
    {:else if tab === "dialer"}
      <Dialer />
    {/if}
  {/if}
</main>

{#if view === "app"}
  <div class="dock">
    {#if health === "down"}
      <div class="banner problem">
        <span><strong>Line down</strong> since {since(line.since)}. Calls can't come in or go out.</span>
      </div>
    {:else if health === "offline"}
      <div class="banner problem offline">
        <span><strong>Can't reach the phone.</strong> Reconnecting…</span>
      </div>
    {/if}
    {#if updateReady}
      <div class="banner">
        <span>A new version is available.</span>
        <button class="link" onclick={() => updateSW(true)}>Reload</button>
      </div>
    {/if}
    {#if onVoicemail}
      <div class="banner onvoicemail">
        <span>{callerName(line.number)} is on the voicemail</span>
        <button class="link" onclick={answer}>Pick up</button>
      </div>
    {/if}
    {#if call.active && tab !== "dialer"}
      <button class="banner oncall" onclick={() => select("dialer")}>
        <span>{call.connected ? "On a call" : "Calling"} · {call.status}</span>
        <span>Return to call</span>
      </button>
    {/if}
    <nav class="tabs">
      {#each tabs as t (t.id)}
        <button class="tab" aria-current={tab === t.id ? "page" : undefined} onclick={() => select(t.id)}>
          {#if t.id === "messages"}
            <svg viewBox="0 0 24 24" aria-hidden="true" class="stroke"><circle cx="6.5" cy="12" r="3.5"/><circle cx="17.5" cy="12" r="3.5"/><path d="M6.5 15.5h11"/></svg>
          {:else if t.id === "recents"}
            <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M12 3a9 9 0 1 0 0 18 9 9 0 0 0 0-18zm0 2a7 7 0 1 1 0 14 7 7 0 0 1 0-14zm-1 2v5.4l4.2 2.5 1-1.7-3.2-1.9V7z"/></svg>
          {:else}
            <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M6 3a2 2 0 1 0 0 4 2 2 0 0 0 0-4zm6 0a2 2 0 1 0 0 4 2 2 0 0 0 0-4zm6 0a2 2 0 1 0 0 4 2 2 0 0 0 0-4zM6 10a2 2 0 1 0 0 4 2 2 0 0 0 0-4zm6 0a2 2 0 1 0 0 4 2 2 0 0 0 0-4zm6 0a2 2 0 1 0 0 4 2 2 0 0 0 0-4zM12 17a2 2 0 1 0 0 4 2 2 0 0 0 0-4z"/></svg>
          {/if}
          <span>{t.label}</span>
        </button>
      {/each}
    </nav>
  </div>
{/if}
