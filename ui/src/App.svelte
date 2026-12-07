<script>
  import { onMount, untrack } from "svelte";
  import { registerSW } from "virtual:pwa-register";
  import { getJSON, SignedOut } from "./lib/api.js";
  import { call, answerCall, rejoinCall, preferMedia, useMic, useSpeaker } from "./lib/call.svelte.js";
  import { devices, canPickSpeaker, listDevices, nameDevices } from "./lib/devices.svelte.js";
  import { line, watchLine, stopWatching, startRingtone, stopRingtone } from "./lib/line.svelte.js";
  import { since, duration } from "./lib/format.js";
  import { contacts, who, loadContacts, forgetContacts, importContacts, clearContacts, disconnectShortcut } from "./lib/contacts.svelte.js";
  import { unread, refreshUnread, badge } from "./lib/unread.svelte.js";
  import { push, checkPush, setPush, stopPush, clearNotifications } from "./lib/push.svelte.js";
  import IncomingCall from "./IncomingCall.svelte";
  import Messages from "./Messages.svelte";
  import Recents from "./Recents.svelte";
  import Dialer from "./Dialer.svelte";

  let me = $state(null);
  let view = $state("loading"); // loading, signin, app
  let tab = $state("messages");
  let updateReady = $state(false);
  let updateSW;
  let wide = $state(false); // room for all three at once: columns instead of tabs
  let dockHeight = $state(0); // the tabs and any banners over them, which the page keeps clear of
  let barHeight = $state(0); // the line's status at the top, which the page starts below
  $effect(() => document.documentElement.style.setProperty("--bar", me && barHeight ? barHeight + "px" : "0px"));

  // On a call through the phone's receiver, holding it to your ear turns it
  // sideways: the screen then goes black, which an OLED screen shows as off,
  // and touches do nothing, so a cheek can't hang up. A double tap or turning
  // it upright brings the call back.
  let landscape = $state(false);
  let woken = $state(false);
  // On a call, the speaker its sound goes to, which may not be the one chosen.
  const speaker = $derived(call.active && devices.playing !== null ? devices.playing : devices.speaker);
  const earpiece = $derived(/receiver|earpiece/i.test(devices.speakers.find((d) => d.id === speaker)?.label || ""));
  const atEar = $derived(call.active && earpiece && landscape && !woken);
  $effect(() => {
    if (!landscape || !call.active) woken = false;
  });
  let lastTap = 0;
  function tapBlank() {
    const now = Date.now();
    if (now - lastTap < 400) woken = true;
    lastTap = now;
  }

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
    forgetContacts();
    unread.messages = unread.missed = 0;
    navigator.clearAppBadge?.().catch(() => {});
    me = null;
    view = "signin";
  }

  let menuOpen = $state(false);

  function closeMenu(e) {
    if (menuOpen && !e.target.closest(".who")) menuOpen = false;
  }

  async function signOut() {
    menuOpen = false;
    await stopPush().catch(() => {});
    await fetch("/auth/logout", { method: "POST" });
    signedOut();
  }

  // An incoming call rings on this page unless it's already on a call.
  const ringing = $derived(view === "app" && line.state === "ringing" && !call.active);
  const onVoicemail = $derived(view === "app" && line.state === "voicemail" && !call.active);
  // Someone, on another page, is on a call, which ties the line up.
  const inUse = $derived(view === "app" && call.checked && !call.active && (line.state === "answered" || line.state === "calling"));
  // "On a call · Ann · 4:12", or "Calling · Ann" until it's answered.
  const inUseText = $derived(
    [line.talk ? "On a call" : "Calling", line.number && who(line.number), line.talk && duration(Math.max(0, now - line.talk) / 1000)]
      .filter(Boolean)
      .join(" · "),
  );
  let now = $state(Date.now());
  $effect(() => {
    if (!inUse || !line.talk) return;
    now = Date.now();
    const t = setInterval(() => (now = Date.now()), 1000);
    return () => clearInterval(t);
  });

  // The page never reloads on a call, or while it may still find one of its
  // own to take up again; nor while one is ringing.
  const canReload = $derived(view === "signin" || (view === "app" && call.checked && !call.active && !ringing));
  let reloadWanted = $state(false);
  $effect(() => {
    if (reloadWanted && canReload) location.reload();
  });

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
    : health === "offline" ? "Can't reach the server"
    : "Waiting for the server"
  );

  const lineLabel = { ready: "Ready", down: "Down", offline: "Unknown", checking: "Checking" };
  const cornerLabel = { ready: "Connected", down: "Line down", offline: "Offline", checking: "Connecting" };
  const linkLabel = { up: "Connected", down: "Reconnecting", connecting: "Connecting" };
  const media = [
    { id: "auto", label: "Auto" },
    { id: "webrtc", label: "WebRTC" },
    { id: "websocket", label: "WebSocket" },
  ];
  const mediaNote = {
    auto: "WebRTC, falling back to the WebSocket.",
    webrtc: "Silent if WebRTC can't connect.",
    websocket: "Always through the web server.",
  };
  const pushNote = {
    on: "Calls and messages on this device.",
    off: "Get calls and messages on this device.",
    failed: "Couldn't turn them on. Try again.",
    blocked: "Blocked. Allow them in the browser's settings.",
    install: "Add Landline to your Home Screen to get them.",
    unsupported: "This browser can't show them.",
  };
  const viaLabel = { webrtc: "WebRTC", websocket: "WebSocket" };
  // Whether the WebRTC path goes over the home network or the internet.
  const place = (ip) => (/^(10\.|192\.168\.|172\.(1[6-9]|2\d|3[01])\.)/.test(ip) ? "home network" : "internet");
  const audioLabel = $derived(
    !call.active ? (viaLabel[call.lastVia] || "None yet")
    : call.via === "webrtc" ? ["WebRTC", call.route && place(call.route), call.rtt && `${call.rtt} ms`].filter(Boolean).join(" · ")
    : call.via === "websocket" ? "WebSocket"
    : "Connecting WebRTC…"
  );

  $effect(() => {
    if (ringing) {
      startRingtone();
      document.title = "Incoming call · Landline";
    } else {
      stopRingtone();
      document.title = "Landline";
    }
  });

  // Contacts, from a vCard file or the Shortcut.
  let contactsNote = $state("");
  let importing = $state(false);
  const contactsStatus = $derived(
    contacts.shortcut.connected
      ? (contacts.shortcut.synced ? `Sent by your Shortcut, last at ${since(contacts.shortcut.synced)}.` : "Shortcut connected. Nothing sent yet.")
      : contacts.count ? "Imported from a vCard file."
      : "Import a vCard file, or run the Landline Contacts Shortcut."
  );
  async function importFile(e) {
    const file = e.currentTarget.files?.[0];
    e.currentTarget.value = "";
    if (!file) return;
    importing = true;
    try {
      const n = await importContacts(file);
      contactsNote = `Imported ${n} ${n === 1 ? "number" : "numbers"}.`;
    } catch (err) {
      contactsNote = err.message;
    } finally {
      importing = false;
    }
  }
  async function removeContacts() {
    if (!confirm("Remove your contacts from Landline?" + (contacts.shortcut.connected ? " Your Shortcut will send them again next time it runs." : ""))) return;
    await clearContacts().catch(() => {});
    contactsNote = "";
  }

  // Registering the line again from the menu.
  let reg = $state(""); // "", working, done or failed
  const regLabel = { "": "Register again", working: "Registering…", done: "Registered", failed: "Couldn't register" };
  let regReset;
  async function reregister() {
    reg = "working";
    clearTimeout(regReset);
    try {
      const r = await fetch("/api/line/register", { method: "POST" });
      reg = r.ok && (await r.json()).registered ? "done" : "failed";
    } catch {
      reg = "failed";
    }
    regReset = setTimeout(() => (reg = ""), 4000);
  }

  // The counts on the tabs: checked on opening, when a call goes into the
  // log, and on coming back to the page.
  const counts = $derived({ messages: unread.messages, recents: unread.missed });
  const countLabel = { messages: "not played", recents: "missed" };
  $effect(() => {
    line.log;
    if (view === "app") untrack(refreshUnread);
  });

  // A new version loads by itself, once there's no call to cut off.
  $effect(() => {
    if (updateReady && canReload) updateSW(true);
  });

  // A deploy or a change to the server's settings restarts it, and the line
  // stream reconnects to the new run. The page then reloads, once there's no
  // call to cut off: into a new version if there is one. (Browsers look for
  // a new version only when a page loads, and a Home Screen app is mostly
  // resumed rather than loaded.)
  let swReg = null;
  let seenStart = "";
  let restarted = $state(false);
  $effect(() => {
    const s = line.started;
    if (!s || s === seenStart) return;
    if (seenStart) restarted = true;
    seenStart = s;
  });
  $effect(() => {
    if (restarted && canReload) untrack(reloadForServer);
  });

  async function reloadForServer() {
    restarted = false;
    await swReg?.update().catch(() => {});
    // A new version on its way reloads the page itself once it's ready.
    if (swReg?.installing || swReg?.waiting) return;
    reloadWanted = true;
  }

  function answer() {
    stopRingtone();
    select("dialer");
    answerCall(line.number);
  }

  // Brings the user's call over from their other device.
  function moveHere() {
    rejoinCall(true);
    select("dialer");
  }

  function callBack(number) {
    if (call.active) return;
    call.number = number;
    select("dialer");
  }

  onMount(async () => {
    updateSW = registerSW({
      onNeedRefresh: () => (updateReady = true),
      // Another page put the new version in: this one loads it when it can.
      onNeedReload: () => (reloadWanted = true),
      onRegisteredSW: (_url, reg) => (swReg = reg),
    });
    const mq = matchMedia("(min-width: 1100px)");
    wide = mq.matches;
    mq.addEventListener("change", (e) => (wide = e.matches));
    const turned = matchMedia("(orientation: landscape)");
    landscape = turned.matches;
    turned.addEventListener("change", (e) => (landscape = e.matches));
    try {
      me = await getJSON("/api/me");
    } catch (e) {
      view = "signin";
      return;
    }
    view = "app";
    watchLine();
    // A call this browser had before the page reloaded carries on here.
    rejoinCall().then(() => call.active && select("dialer"));
    checkPush().catch(() => {});
    loadContacts().catch(() => {});
    clearNotifications().catch(() => {});
    document.addEventListener("visibilitychange", () => {
      if (view !== "app" || document.visibilityState !== "visible") return;
      refreshUnread();
      clearNotifications().catch(() => {});
      loadContacts().catch(() => {});
    });
    // A tapped notification opens its tab here.
    navigator.serviceWorker?.addEventListener("message", (e) => {
      if (e.data?.type === "open" && tabs.some((t) => t.id === e.data.tab)) select(e.data.tab);
    });
    const wanted = location.hash.slice(1);
    select(tabs.some((t) => t.id === wanted) ? wanted : tabs[0].id);
  });
</script>

<svelte:window onclick={closeMenu} onkeydown={(e) => e.key === "Escape" && (menuOpen = false)} />

<h1 class="sr-only">Landline</h1>

{#if me}
  <header class="bar" bind:offsetHeight={barHeight}>
    <div class="who">
      <button
        class="user"
        aria-haspopup="dialog"
        aria-expanded={menuOpen}
        title={view === "app" ? `${healthLabel[health]}: ${healthDetail}` : undefined}
        onclick={() => {
          menuOpen = !menuOpen;
          if (menuOpen) listDevices();
        }}
      >
        {#if view === "app"}
          <span class="light {health}" aria-hidden="true"></span>
          <span>{cornerLabel[health]}</span>
        {:else}
          <span>{me.name}</span>
        {/if}
      </button>
      {#if menuOpen}
        <div class="menu" role="dialog" aria-label="Account and connection">
          <p class="menu-name">{me.name}</p>
          {#if view === "app"}
            <dl class="conn">
              <dt>Line</dt>
              <dd>
                <span class="state {health}">{lineLabel[health]}</span>
                {#if line.since && (health === "ready" || health === "down")}<small>since {since(line.since)}</small>{/if}
                <button class="link refresh" class:failed={reg === "failed"} onclick={reregister} disabled={reg === "working"}>{regLabel[reg]}</button>
              </dd>
              <dt>Server</dt>
              <dd>{linkLabel[line.link]}</dd>
              <dt>{call.active ? "Call audio" : "Last call"}</dt>
              <dd>{audioLabel}</dd>
            </dl>
            <div class="notify">
              <label>
                <span>Notifications</span>
                <input
                  type="checkbox"
                  role="switch"
                  checked={push.state === "on"}
                  disabled={push.busy || ["blocked", "install", "unsupported"].includes(push.state)}
                  onchange={async (e) => {
                    const el = e.currentTarget;
                    await setPush(el.checked);
                    el.checked = push.state === "on";
                  }}
                />
              </label>
              <small>{pushNote[push.state]}</small>
            </div>
            <div class="contacts">
              <div class="contacts-head">
                <span>Contacts</span>
                <span class="muted">{contacts.count || "None"}</span>
              </div>
              <small>{contactsNote || contactsStatus}</small>
              <div class="contacts-actions">
                <label class="link" class:busy={importing}>
                  {importing ? "Importing…" : "Import file"}
                  <input type="file" accept=".vcf,text/vcard,text/x-vcard" class="sr-only" disabled={importing} onchange={importFile} />
                </label>
                {#if contacts.shortcut.connected}
                  <button class="link" onclick={() => disconnectShortcut().catch(() => {})}>Disconnect</button>
                {/if}
                {#if contacts.count}
                  <button class="link danger" onclick={removeContacts}>Remove</button>
                {/if}
              </div>
            </div>
            <fieldset class="seg">
              <legend>Connection</legend>
              <div class="seg-track">
                {#each media as m (m.id)}
                  <label>
                    <input type="radio" name="media" value={m.id} checked={call.prefer === m.id} onchange={() => preferMedia(m.id)} />
                    <span>{m.label}</span>
                  </label>
                {/each}
              </div>
              <small>{mediaNote[call.prefer]}</small>
            </fieldset>
            <div class="audio">
              <label>
                <span>Microphone</span>
                <select value={devices.mic} onchange={(e) => useMic(e.currentTarget.value)}>
                  <option value="">Default</option>
                  {#each devices.mics as d (d.id)}<option value={d.id}>{d.label}</option>{/each}
                </select>
              </label>
              {#if canPickSpeaker && devices.speakers.length}
                <label>
                  <span>Speaker</span>
                  <select value={speaker} onchange={(e) => useSpeaker(e.currentTarget.value)}>
                    <option value="">Default</option>
                    {#each devices.speakers as d (d.id)}<option value={d.id}>{d.label}</option>{/each}
                  </select>
                </label>
              {/if}
              {#if !devices.named}
                <small>Allow the microphone to choose from your devices. <button class="link" onclick={nameDevices}>Allow</button></small>
              {/if}
            </div>
          {/if}
          <button class="signout" onclick={signOut}>Sign out</button>
        </div>
      {/if}
    </div>
  </header>
{/if}

{#if view === "app" && wide}
  <!-- A big screen has room for everything at once. -->
  <main class="columns">
    <section class="col" aria-labelledby="col-recents">
      <h2 id="col-recents" class="col-title">Recents{#if counts.recents}<span class="count">{badge(counts.recents)}<span class="sr-only"> missed</span></span>{/if}</h2>
      <Recents onCallBack={callBack} onSignedOut={signedOut} me={me?.name} />
    </section>
    <section class="col fill" aria-labelledby="col-call">
      <h2 id="col-call" class="col-title">Call</h2>
      {#if ringing}
        <IncomingCall onAnswer={answer} />
      {:else}
        <Dialer />
      {/if}
    </section>
    <section class="col" aria-labelledby="col-messages">
      <h2 id="col-messages" class="col-title">Messages{#if counts.messages}<span class="count">{badge(counts.messages)}<span class="sr-only"> not played</span></span>{/if}</h2>
      <Messages onCallBack={callBack} onSignedOut={signedOut} />
    </section>
  </main>
{:else}
  <main class:has-tabs={view === "app"} class:fill={view === "app" && (tab === "dialer" || ringing)} style:--dock={dockHeight ? dockHeight + "px" : null}>
    {#if view === "signin"}
      <section class="center">
        <div class="card narrow">
          <h2>Sign in</h2>
          <p class="muted">Sign in to listen to your messages and make calls.</p>
          <a class="button primary" href="/auth/login">Sign in</a>
        </div>
      </section>
    {:else if view === "app"}
      {#if ringing}
        <IncomingCall onAnswer={answer} />
      {:else if tab === "messages"}
        <Messages onCallBack={callBack} onSignedOut={signedOut} />
      {:else if tab === "recents"}
        <Recents onCallBack={callBack} onSignedOut={signedOut} me={me?.name} />
      {:else if tab === "dialer"}
        <Dialer />
      {/if}
    {/if}
  </main>
{/if}

{#if view === "app" && (!wide || health === "down" || health === "offline" || onVoicemail || inUse)}
  <div class="dock" bind:offsetHeight={dockHeight}>
    {#if health === "down"}
      <div class="banner problem">
        <span><strong>Line down</strong> since {since(line.since)}. Calls can't come in or go out.</span>
      </div>
    {:else if health === "offline"}
      <div class="banner problem offline">
        <span><strong>Can't reach the server.</strong> Reconnecting…</span>
      </div>
    {/if}
    {#if onVoicemail}
      <div class="banner onvoicemail">
        <span>{who(line.number)} is on the voicemail</span>
        <button class="link" onclick={answer}>Pick up</button>
      </div>
    {/if}
    {#if inUse && line.mine}
      <button class="banner oncall" onclick={moveHere}>
        <span>{inUseText}</span>
        <span>Move here</span>
      </button>
    {:else if inUse}
      <div class="banner" role="status">
        <span>{line.user || "Someone"} is {inUseText[0].toLowerCase() + inUseText.slice(1)}</span>
      </div>
    {/if}
    {#if !wide}
      {#if call.active && tab !== "dialer"}
        <button class="banner oncall" onclick={() => select("dialer")}>
          <span>{call.connected ? "On a call" : "Calling"} · {call.status}</span>
          <span>Return to call</span>
        </button>
      {/if}
      <nav class="tabs">
        {#each tabs as t (t.id)}
          <button class="tab" aria-current={tab === t.id ? "page" : undefined} onclick={() => select(t.id)}>
            <span class="icon">
              {#if t.id === "messages"}
                <svg viewBox="0 0 24 24" aria-hidden="true" class="stroke"><circle cx="6.5" cy="12" r="3.5"/><circle cx="17.5" cy="12" r="3.5"/><path d="M6.5 15.5h11"/></svg>
              {:else if t.id === "recents"}
                <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M12 3a9 9 0 1 0 0 18 9 9 0 0 0 0-18zm0 2a7 7 0 1 1 0 14 7 7 0 0 1 0-14zm-1 2v5.4l4.2 2.5 1-1.7-3.2-1.9V7z"/></svg>
              {:else}
                <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M6 3a2 2 0 1 0 0 4 2 2 0 0 0 0-4zm6 0a2 2 0 1 0 0 4 2 2 0 0 0 0-4zm6 0a2 2 0 1 0 0 4 2 2 0 0 0 0-4zM6 10a2 2 0 1 0 0 4 2 2 0 0 0 0-4zm6 0a2 2 0 1 0 0 4 2 2 0 0 0 0-4zm6 0a2 2 0 1 0 0 4 2 2 0 0 0 0-4zM12 17a2 2 0 1 0 0 4 2 2 0 0 0 0-4z"/></svg>
              {/if}
              {#if counts[t.id]}<span class="badge" aria-hidden="true">{badge(counts[t.id])}</span>{/if}
            </span>
            <span>{t.label}{#if counts[t.id]}<span class="sr-only">, {counts[t.id]} {countLabel[t.id]}</span>{/if}</span>
          </button>
        {/each}
      </nav>
    {/if}
  </div>
{/if}

{#if atEar}
  <!-- svelte-ignore a11y_no_static_element_interactions -->
  <div class="at-ear" aria-label="Call screen off. Double-tap to show it." onpointerup={tapBlank} oncontextmenu={(e) => e.preventDefault()}></div>
{/if}
