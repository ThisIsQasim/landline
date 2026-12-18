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
  import Recents from "./Recents.svelte";
  import Dialer from "./Dialer.svelte";

  let me = $state(null);
  let view = $state("loading"); // loading, signin, app
  let tab = $state("recents");
  let updateReady = $state(false);
  let updateStale = $state(false); // another page already put the new version in
  let updateSW;
  let refreshing = false; // the refresh bar was tapped: reload once the new version takes over
  const updateBar = $derived((updateReady || updateStale) && canReload);
  let wide = $state(false); // room for the phone beside a page: no tabs
  let page = $state("recents"); // the page beside the phone, on a big screen
  let dockHeight = $state(0); // the tabs and any banners over them, which the page keeps clear of
  let barHeight = $state(0); // the strip over the top, which the page starts below
  $effect(() => document.documentElement.style.setProperty("--bar", view === "app" && barHeight ? barHeight + "px" : "0px"));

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

  // Preferences, on the phone's tabs, is you: a profile icon and your first name.
  const firstName = $derived(me?.name.trim().split(/\s+/)[0] || "");

  const tabs = [
    { id: "recents", label: "Recents" },
    { id: "dialer", label: "Call" },
    { id: "preferences", label: "Preferences" },
  ];

  function select(id) {
    tab = id;
    if (id !== "dialer") page = id;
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

  async function signOut() {
    await stopPush().catch(() => {});
    await fetch("/auth/logout", { method: "POST" });
    signedOut();
  }

  // An incoming call rings on this page unless it's already on a call.
  const ringing = $derived(view === "app" && line.state === "ringing" && !call.active);
  const onVoicemail = $derived(view === "app" && line.state === "voicemail" && !call.active);
  // Someone, on another page, is on a call, which ties the line up.
  const inUse = $derived(view === "app" && call.checked && !call.active && (line.state === "answered" || line.state === "calling"));
  // "On a call · Ann · 4:12", or "Calling · Ann" until it's answered;
  // "Picked up · Ann" when it's waiting for the user to join.
  const inUseText = $derived(
    [line.talk ? (line.who === "waiting" ? "Picked up" : "On a call") : "Calling", line.number && who(line.number), line.talk && duration(Math.max(0, now - line.talk) / 1000)]
      .filter(Boolean)
      .join(" · "),
  );
  // The user's own call that the voice AI has: joining it listens in.
  const aiHas = $derived(line.who === "ai" || line.who === "screening");
  const joinLabel = $derived(aiHas ? "Listen in" : line.who === "waiting" ? "Join" : "Move here");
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
  const lineLabel = { ready: "Ready", down: "Down", offline: "Unknown", checking: "Checking" };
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

  // Registering the line again from Preferences.
  let reg = $state(""); // "", working, done or failed
  const regNote = { working: "Registering…", done: "Registered", failed: "Couldn't register" };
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
  // Recents counts missed calls since it was last looked at, and messages
  // not yet played.
  const counts = $derived({ recents: unread.missed + unread.messages });
  const countLabel = { recents: "new" };
  // Preferences lists the microphones and speakers when it shows.
  $effect(() => {
    if (view === "app" && ((wide ? page : tab) === "preferences")) untrack(listDevices);
  });
  $effect(() => {
    line.log;
    if (view === "app") untrack(refreshUnread);
  });

  function refresh() {
    refreshing = true;
    if (updateReady) updateSW(true);
    else location.reload();
  }

  // A new version waits behind the refresh bar. On the sign-in page, where
  // there is no bar, it loads by itself.
  $effect(() => {
    if (updateReady && view === "signin") updateSW(true);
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
    // A new version on its way shows the refresh bar once it's ready.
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
      onNeedReload: () => (refreshing ? location.reload() : (updateStale = true)),
      onRegisteredSW: (_url, reg) => (swReg = reg),
    });
    const mq = matchMedia("(min-width: 900px)");
    wide = mq.matches;
    mq.addEventListener("change", (e) => (wide = e.matches));
    const turned = matchMedia("(orientation: landscape)");
    landscape = turned.matches;
    turned.addEventListener("change", (e) => (landscape = e.matches));
    document.addEventListener("visibilitychange", () => {
      if (!me || document.visibilityState !== "visible") return;
      refreshUnread();
      clearNotifications().catch(() => {});
      loadContacts().catch(() => {});
    });
    // A tapped notification opens its tab here.
    navigator.serviceWorker?.addEventListener("message", (e) => {
      if (e.data?.type === "open" && tabs.some((t) => t.id === e.data.tab)) select(e.data.tab);
    });
    loadMe();
  });

  // Who's signed in. Only the server saying the session has ended shows the
  // sign-in page: anything else (no network, the server down or restarting)
  // shows the dial pad, with the line's banner saying what's wrong, and asks
  // again until the server answers.
  let meRetry;
  async function loadMe() {
    clearTimeout(meRetry);
    try {
      me = await getJSON("/api/me");
    } catch (e) {
      if (e instanceof SignedOut) return signedOut();
      if (view !== "app") {
        view = "app";
        watchLine();
        select("dialer");
      }
      meRetry = setTimeout(loadMe, 5000);
      return;
    }
    const opening = view !== "app";
    view = "app";
    if (opening) {
      watchLine();
      const wanted = location.hash.slice(1);
      select(tabs.some((t) => t.id === wanted) ? wanted : tabs[0].id);
    }
    // A call this browser had before the page reloaded carries on here.
    rejoinCall().then(() => call.active && select("dialer"));
    checkPush().catch(() => {});
    loadContacts().catch(() => {});
    clearNotifications().catch(() => {});
  }
</script>

<svelte:window
  onkeydown={(e) => {
    // Escape closes Preferences on a big screen, unless the dial pad has a
    // number for it to clear, or a field has it.
    if (e.key !== "Escape" || !wide || page !== "preferences" || call.number) return;
    if (e.target.closest?.("input, select, textarea")) return;
    select("recents");
  }}
/>

<h1 class="sr-only">Landline</h1>

{#snippet preferences()}
  <div class="prefs">
    {#if wide}
      <!-- On the phone, Preferences' tab already shows your name. Here: back to
           Recents, with its count, and your name across from it. -->
      <div class="me">
        <button class="to-recents" onclick={() => select("recents")}>
          <svg class="chevron" viewBox="0 0 24 24" aria-hidden="true"><path d="M15 5l-7 7 7 7"/></svg>
          <span class="tab-like">
            <span class="icon">
              {@render tabIcon("recents")}
              {#if counts.recents}<span class="badge" aria-hidden="true">{badge(counts.recents)}</span>{/if}
            </span>
            <span>Recents{#if counts.recents}<span class="sr-only">, {counts.recents} {countLabel.recents}</span>{/if}</span>
          </span>
        </button>
        <p class="me-name">{me?.name}</p>
      </div>
    {/if}
    <section class="group" aria-labelledby="prefs-line">
      <h2 id="prefs-line">Line</h2>
      <div class="rows">
        <div class="row">
          <span><span class="dot {health}" aria-hidden="true"></span>{lineLabel[health]}</span>
          {#if line.since && (health === "ready" || health === "down")}<span class="value">since {since(line.since)}</span>{/if}
        </div>
        <button class="row action" onclick={reregister} disabled={reg === "working"}>
          <span>Register again</span>
          {#if reg}<span class="value" class:failed={reg === "failed"}>{regNote[reg]}</span>{/if}
        </button>
        <div class="row"><span>Server</span><span class="value">{linkLabel[line.link]}</span></div>
        <button class="row action" onclick={() => location.reload()}>Reload</button>
      </div>
    </section>
    {#if me?.models}
      <section class="group" aria-labelledby="prefs-models">
        <h2 id="prefs-models">{me.models.by}</h2>
        <div class="rows">
          {#if me.models.voice}<div class="row"><span>Voice AI</span><span class="value model" title={me.models.voice}>{me.models.voice}</span></div>{/if}
          {#if me.models.transcription}<div class="row"><span>Transcription</span><span class="value model" title={me.models.transcription}>{me.models.transcription}</span></div>{/if}
        </div>
      </section>
    {/if}
    <section class="group" aria-labelledby="prefs-device">
      <h2 id="prefs-device">This device</h2>
      <div class="rows">
        <label class="row">
          <span class="stack"><span>Notifications</span><small>{pushNote[push.state]}</small></span>
          <input
            class="switch"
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
        <label class="row">
          <span>Microphone</span>
          <select value={devices.mic} onchange={(e) => useMic(e.currentTarget.value)}>
            <option value="">Default</option>
            {#each devices.mics as d (d.id)}<option value={d.id}>{d.label}</option>{/each}
          </select>
        </label>
        {#if canPickSpeaker && devices.speakers.length}
          <label class="row">
            <span>Speaker</span>
            <select value={speaker} onchange={(e) => useSpeaker(e.currentTarget.value)}>
              <option value="">Default</option>
              {#each devices.speakers as d (d.id)}<option value={d.id}>{d.label}</option>{/each}
            </select>
          </label>
        {/if}
        {#if !devices.named}
          <div class="row note">
            <small>Allow the microphone to choose from your devices.</small>
            <button class="link" onclick={nameDevices}>Allow</button>
          </div>
        {/if}
        <fieldset class="row seg">
          <legend><span>Connection</span><small>{mediaNote[call.prefer]}</small></legend>
          <div class="seg-track">
            {#each media as m (m.id)}
              <label>
                <input type="radio" name="media" value={m.id} checked={call.prefer === m.id} onchange={() => preferMedia(m.id)} />
                <span>{m.label}</span>
              </label>
            {/each}
          </div>
        </fieldset>
        <div class="row"><span>{call.active ? "Call audio" : "Last call"}</span><span class="value">{audioLabel}</span></div>
      </div>
    </section>
    <section class="group" aria-labelledby="prefs-contacts">
      <h2 id="prefs-contacts">Contacts</h2>
      <div class="rows">
        <div class="row">
          <span class="stack"><span>{contacts.count ? `${contacts.count} ${contacts.count === 1 ? "contact" : "contacts"}` : "No contacts"}</span><small>{contactsNote || contactsStatus}</small></span>
        </div>
        <label class="row action" class:busy={importing}>
          {importing ? "Importing…" : "Import file"}
          <input type="file" accept=".vcf,text/vcard,text/x-vcard" class="sr-only" disabled={importing} onchange={importFile} />
        </label>
        {#if contacts.shortcut.connected}
          <button class="row action" onclick={() => disconnectShortcut().catch(() => {})}>Disconnect Shortcut</button>
        {/if}
        {#if contacts.count}
          <button class="row action danger" onclick={removeContacts}>Remove contacts</button>
        {/if}
      </div>
    </section>
    <div class="group">
      <div class="rows">
        <button class="row action danger center" onclick={signOut}>Sign out</button>
      </div>
    </div>
  </div>
{/snippet}

{#snippet tabIcon(id)}
  {#if id === "preferences"}
    <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M12 2a10 10 0 1 0 0 20 10 10 0 0 0 0-20zm0 4a3.5 3.5 0 1 1 0 7 3.5 3.5 0 0 1 0-7zm0 14a8 8 0 0 1-6.1-2.9 10 10 0 0 1 12.2 0A8 8 0 0 1 12 20z"/></svg>
  {:else if id === "recents"}
    <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M12 3a9 9 0 1 0 0 18 9 9 0 0 0 0-18zm0 2a7 7 0 1 1 0 14 7 7 0 0 1 0-14zm-1 2v5.4l4.2 2.5 1-1.7-3.2-1.9V7z"/></svg>
  {:else}
    <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M6 3a2 2 0 1 0 0 4 2 2 0 0 0 0-4zm6 0a2 2 0 1 0 0 4 2 2 0 0 0 0-4zm6 0a2 2 0 1 0 0 4 2 2 0 0 0 0-4zM6 10a2 2 0 1 0 0 4 2 2 0 0 0 0-4zm6 0a2 2 0 1 0 0 4 2 2 0 0 0 0-4zm6 0a2 2 0 1 0 0 4 2 2 0 0 0 0-4zM12 17a2 2 0 1 0 0 4 2 2 0 0 0 0-4z"/></svg>
  {/if}
{/snippet}

{#snippet account()}
  <!-- Like the phone's Preferences tab, and the way back to Recents across
       from it: the profile icon over your first name. -->
  <button class="account" aria-label="Preferences" title="Preferences" onclick={() => select("preferences")}>
    <span class="tab-like">
      <span class="icon">{@render tabIcon("preferences")}</span>
      <span class="name">{firstName || "Preferences"}</span>
    </span>
  </button>
{/snippet}

{#snippet tabButtons(list, current)}
  {#each list as t (t.id)}
    <button class="tab" aria-current={current === t.id ? "page" : undefined} aria-label={t.id === "preferences" ? "Preferences" : undefined} onclick={() => select(t.id)}>
      <span class="icon">
        {@render tabIcon(t.id)}
        {#if counts[t.id]}<span class="badge" aria-hidden="true">{badge(counts[t.id])}</span>{/if}
      </span>
      <span>{t.id === "preferences" ? firstName || t.label : t.label}{#if counts[t.id]}<span class="sr-only">, {counts[t.id]} {countLabel[t.id]}</span>{/if}</span>
    </button>
  {/each}
{/snippet}

<!-- What's wrong with the line, or who else is using it. -->
{#snippet banners()}
  {#if updateBar}
    <div class="banner update" role="status">
      <span>A new version is ready.</span>
      <button class="link" onclick={refresh}>Refresh</button>
    </div>
  {/if}
  {#if health === "down"}
    <div class="banner problem">
      <span><strong>Line down</strong> since {since(line.since)}. Calls can't come in or go out.</span>
    </div>
  {:else if health === "offline"}
    <div class="banner problem offline">
      <span><strong>Can't reach the server.</strong> Reconnecting…</span>
      <button class="link" onclick={() => location.reload()}>Reload</button>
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
      <span>{aiHas && line.voice ? line.voice + " · " : ""}{inUseText}</span>
      <span>{joinLabel}</span>
    </button>
  {:else if inUse}
    <div class="banner" role="status">
      <span>{line.user || "Someone"} is {inUseText[0].toLowerCase() + inUseText.slice(1)}</span>
    </div>
  {/if}
{/snippet}

{#if view === "app"}
  <!-- Fixed over the top, so the status bar takes its colour. -->
  <div class="bar" bind:offsetHeight={barHeight}></div>
{/if}

{#if view === "app" && wide}
  <!-- A big screen: the page, and the phone always in view beside it. -->
  <div class="desk">
    <main class="page">
      {#if updateBar || health === "down" || health === "offline" || onVoicemail || inUse}
        <div class="banners">{@render banners()}</div>
      {/if}
      {#if page === "preferences"}
        {@render preferences()}
      {:else}
        <Recents onCallBack={callBack} onSignedOut={signedOut} me={me?.name} aside={account} transcribe={me?.transcribe} transcriber={me?.transcriber} />
      {/if}
    </main>
    <section class="phone fill" aria-label="Phone">
      {#if ringing}
        <IncomingCall onAnswer={answer} />
      {:else}
        <Dialer />
      {/if}
    </section>
  </div>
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
      {:else if tab === "preferences"}
        {@render preferences()}
      {:else if tab === "recents"}
        <Recents onCallBack={callBack} onSignedOut={signedOut} me={me?.name} transcribe={me?.transcribe} transcriber={me?.transcriber} />
      {:else if tab === "dialer"}
        <Dialer />
      {/if}
    {/if}
  </main>
{/if}

{#if view === "app" && !wide}
  <div class="dock" bind:offsetHeight={dockHeight}>
    {@render banners()}
    {#if call.active && tab !== "dialer"}
      <button class="banner oncall" onclick={() => select("dialer")}>
        <span>{call.connected ? "On a call" : "Calling"} · {call.status}</span>
        <span>Return to call</span>
      </button>
    {/if}
    <nav class="tabs">{@render tabButtons(tabs, tab)}</nav>
  </div>
{/if}

{#if atEar}
  <!-- svelte-ignore a11y_no_static_element_interactions -->
  <div class="at-ear" aria-label="Call screen off. Double-tap to show it." onpointerup={tapBlank} oncontextmenu={(e) => e.preventDefault()}></div>
{/if}
