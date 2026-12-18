<script>
  import Handset from "./Handset.svelte";
  import Business from "./Business.svelte";
  import CopyButton from "./CopyButton.svelte";
  import Search from "./Search.svelte";
  import { onMount, untrack } from "svelte";
  import { getJSON, SignedOut } from "./lib/api.js";
  import { line } from "./lib/line.svelte.js";
  import { post, refreshUnread } from "./lib/unread.svelte.js";
  import { who, contactOf, numbersOf, matchesSearch } from "./lib/contacts.svelte.js";
  import { dialable, duration, formatNumber, formatWhen } from "./lib/format.js";

  let { onCallBack, onSignedOut, me = "", aside, transcribe = 0, transcriber = "" } = $props();
  // transcribe: the longest audio that can be transcribed, in seconds; transcriber: what transcribes it, by name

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

  // parts says what happened on a call; a closed row (short) leaves out who
  // took it when that was the person signed in.
  function parts(c, short = false) {
    const key = c.result === "answered" && c.direction === "in" ? "answered in" : c.result;
    const p = [results[key] || c.result];
    if (c.seconds > 0) p.push(duration(c.seconds));
    if (c.detail) p.push(c.detail);
    if (c.user && !(short && c.user === me)) p.push(c.user);
    if (c.voice) p.push(c.voice);
    return p;
  }

  const summary = (c, short) => parts(c, short).join(" · ");

  // What an earlier call in a row had that the row's own call didn't: its
  // length, say, or who made it.
  function differs(e, c) {
    const same = new Set(parts(c));
    return parts(e).filter((p) => !same.has(p)).join(" · ");
  }

  // What a call has to play: the message it left, or the recordings made of
  // it, a segment each. { kind, name, seconds, at }
  const tracksOf = (c) =>
    c.message ? [{ kind: "message", name: c.message, seconds: c.messageSeconds }] : (c.recordings || []).map((r) => ({ kind: "recording", ...r }));

  // A row opens when it has more to show: the contact, a number to copy,
  // earlier calls, a message, a recording or what the voice AI did.
  const opensOf = (g) =>
    !!contactOf(g.calls[0].number) || dialable.test(g.calls[0].number) || g.calls.length > 1 || tracksOf(g.calls[0]).length > 0 || !!g.calls[0].transcript;

  // The row opened to show its details, by its group's id: one at a time.
  let open = $state(null);

  function toggle(g) {
    open = open === g.id ? null : g.id;
    // What the voice AI did may have been saved after the list was fetched.
    if (open === g.id && g.calls[0].transcript) loadTranscript(g.calls[0]);
    if (playing && open !== playing.call) stop(); // what plays, plays only in its open row
  }

  // A call's message or recordings, played in its row.
  let player;
  let playing = $state(null); // what's loaded, and its call's id: { call, name }
  let paused = $state(true);
  let at = $state(0); // seconds into it
  let deleting = $state(null); // what's being deleted, by name

  const isPlaying = (c, r) => playing?.call === c.id && playing.name === r.name;

  function play(c, r) {
    if (isPlaying(c, r)) {
      if (player.paused) player.play();
      else player.pause();
      return;
    }
    playing = { call: c.id, name: r.name };
    at = 0;
    player.src = r.kind === "message" ? "/api/messages/" + encodeURIComponent(r.name) : "/api/calls/" + c.id + "/recordings/" + encodeURIComponent(r.name);
    player.play();
    // Playing a message is hearing it.
    if (r.kind === "message" && c.unheard) {
      c.unheard = false;
      post("/api/messages/" + encodeURIComponent(r.name) + "/heard").then(refreshUnread, () => {});
    }
    if ("mediaSession" in navigator) {
      navigator.mediaSession.metadata = new MediaMetadata({
        title: (r.kind === "message" ? "Message from " : "Call with ") + who(c.number),
        artist: formatWhen(new Date(c.time)),
      });
    }
  }

  // listen opens a call's row and plays its message or first recording.
  function listen(g, c) {
    if (open !== g.id) toggle(g);
    play(c, tracksOf(c)[0]);
  }

  // seek moves to a point in a track, starting it if it isn't playing.
  function seek(c, r, e) {
    const t = Number(e.currentTarget.value);
    if (!isPlaying(c, r)) play(c, r);
    player.currentTime = t;
    at = t;
  }

  function stop() {
    player.pause();
    player.removeAttribute("src");
    playing = null;
    at = 0;
  }

  // nameOf says what a track is, for its buttons and the question before
  // deleting it.
  const nameOf = (c, r) =>
    r.kind === "message" ? "the message" : c.recordings.length > 1 ? "the recording from " + duration(r.at) : "the recording";

  // trackWhat names a track in a question: the recording of the call with Sara.
  const trackWhat = (c, r) =>
    (r.kind === "message" ? "the message from " : (c.recordings.length > 1 ? "this recording" : "the recording") + " of the call with ") + who(c.number);

  async function remove(c, r) {
    if (!confirm("Delete " + trackWhat(c, r) + "?")) return;
    deleting = r.name;
    try {
      const url = r.kind === "message" ? "/api/messages/" + encodeURIComponent(r.name) : "/api/calls/" + c.id + "/recordings/" + encodeURIComponent(r.name);
      const res = await fetch(url, { method: "DELETE" });
      if (res.status === 401) return onSignedOut();
      if (!res.ok && res.status !== 404) throw new Error(res.status);
      if (isPlaying(c, r)) stop();
      if (r.kind === "message") {
        const was = c.unheard;
        c.message = "";
        c.unheard = false;
        if (was) refreshUnread();
      } else {
        c.recordings = c.recordings.filter((x) => x.name !== r.name);
      }
      if (open === c.id && !opensOf({ calls: [c] })) open = null;
    } catch {
      alert("Couldn't delete " + nameOf(c, r) + ". Please try again.");
    } finally {
      deleting = null;
    }
  }

  // A track as a file, for the share sheet or a download: named for the
  // call, e.g. "Message from Sara Khan 2026-12-18 1405.wav".
  const files = new Map(); // fetched, by track name
  let sharing = $state(null); // the track being fetched to share, by name

  function fileName(c, r) {
    const d = new Date(new Date(c.time).getTime() + (r.at || 0) * 1000);
    const pad = (n) => String(n).padStart(2, "0");
    const when = `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}${pad(d.getMinutes())}`;
    const part = c.recordings?.length > 1 ? " part " + (c.recordings.findIndex((x) => x.name === r.name) + 1) : "";
    const name = (r.kind === "message" ? "Message from " : "Call with ") + who(c.number) + " " + when + part;
    return name.replace(/[\\/:*?"<>|]/g, "-") + ".wav";
  }

  async function share(c, r) {
    let file = files.get(r.name);
    if (!file) {
      sharing = r.name;
      try {
        const res = await fetch(r.kind === "message" ? "/api/messages/" + encodeURIComponent(r.name) : "/api/calls/" + c.id + "/recordings/" + encodeURIComponent(r.name));
        if (res.status === 401) return onSignedOut();
        if (!res.ok) throw new Error(res.status);
        file = new File([await res.blob()], fileName(c, r), { type: "audio/wav" });
        files.set(r.name, file);
      } catch {
        alert("Couldn't get " + nameOf(c, r) + ". Please try again.");
        return;
      } finally {
        sharing = null;
      }
    }
    if (navigator.canShare?.({ files: [file] })) {
      try {
        await navigator.share({ files: [file] });
      } catch (e) {
        // Safari may refuse a share that came after a wait: the file is
        // here now, so the next tap shares it at once.
        if (e.name === "NotAllowedError") alert("The file is ready. Tap share again to send it.");
      }
      return;
    }
    const a = document.createElement("a");
    a.href = URL.createObjectURL(file);
    a.download = file.name;
    a.click();
    setTimeout(() => URL.revokeObjectURL(a.href), 60000);
  }

  // What the voice AI did on a call, fetched when it's first shown.
  let transcripts = $state({}); // by call id: { task, outcome, lines } or "failed"
  let shownTranscript = $state(null); // the call whose transcript is open

  function toggleTranscript(c) {
    shownTranscript = shownTranscript === c.id ? null : c.id;
    if (shownTranscript === c.id && (!transcripts[c.id] || transcripts[c.id] === "failed")) loadTranscript(c);
  }

  async function loadTranscript(c) {
    try {
      const t = await getJSON("/api/calls/" + c.id + "/transcript");
      transcripts[c.id] = t;
      c.outcome = t.outcome;
    } catch (e) {
      if (e instanceof SignedOut) return onSignedOut();
      if (!transcripts[c.id]) transcripts[c.id] = "failed";
    }
  }

  // Who said a line: the voice AI, or the person called.
  const speaker = (c, l) => (l.speaker === "you" ? c.voice || "Voice AI" : contactOf(c.number)?.name || "Them");

  // Transcripts of recordings and messages, made when asked for: by track
  // name, its lines, "working", or what went wrong.
  let trackTexts = $state({});
  let shownTrack = $state(null); // the track whose transcript is open, by name
  const trackURL = (c, r) => (r.kind === "message" ? "/api/messages/" + encodeURIComponent(r.name) : "/api/calls/" + c.id + "/recordings/" + encodeURIComponent(r.name));
  const transcribed = (c, r) => (r.kind === "message" ? !!c.messageTranscribed : !!c.recordings?.find((x) => x.name === r.name)?.transcribed);

  async function transcribeTrack(c, r) {
    const made = transcribed(c, r);
    const ask = transcriber ? "Send " + trackWhat(c, r) + " to " + transcriber + " to transcribe?" : "Transcribe " + trackWhat(c, r) + "?";
    if (!made && !confirm(ask)) return;
    if (made && shownTrack === r.name) return (shownTrack = null);
    if (made && Array.isArray(trackTexts[r.name])) return (shownTrack = r.name);
    if (!made) trackTexts[r.name] = "working";
    shownTrack = r.name;
    try {
      const res = made ? await fetch(trackURL(c, r) + "/transcript", { cache: "no-store" }) : await post(trackURL(c, r) + "/transcript");
      if (res.status === 401) return onSignedOut();
      if (!res.ok) {
        trackTexts[r.name] =
          res.status === 413 ? "It's too long to transcribe."
          : res.status === 503 && !made ? (transcriber || "The transcriber") + " is busy right now. Try again in a few minutes."
          : made ? "Couldn't load the transcript." : "Couldn't transcribe it. Try again later.";
        return;
      }
      trackTexts[r.name] = (await res.json()).lines;
      if (r.kind === "message") c.messageTranscribed = true;
      else c.recordings.find((x) => x.name === r.name).transcribed = true;
    } catch {
      trackTexts[r.name] = made ? "Couldn't load the transcript." : "Couldn't transcribe it. Try again later.";
    }
  }

  // Who said a line of a recording: the person on our line, or the other.
  const trackSpeaker = (c, l) => (l.speaker === "us" ? c.user || "You" : contactOf(c.number)?.name || "Them");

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

  // The search and the filters on: a call shows when it matches them all.
  let query = $state("");
  let on = $state([]);
  // The voice AIs that have been on calls in the log, each a filter: the
  // server's list, and any in calls loaded since.
  let logVoices = $state([]);
  const voices = $derived([...new Set([...logVoices, ...(list || []).map((c) => c.voice).filter(Boolean)])].sort());
  const voiceIds = $derived(voices.map((v) => "voice:" + v));
  const filters = $derived([
    { id: "missed", label: "Missed" },
    { id: "voicemail", label: "Voicemail" },
    { id: "unheard", label: "Unheard" },
    { id: "recorded", label: "Recorded" },
    { id: "transcript", label: "Transcribed" },
    { id: "in", label: "Incoming" },
    { id: "out", label: "Outgoing" },
    { id: "mine", label: "Mine" },
    ...voices.map((v) => ({ id: "voice:" + v, label: v })),
    { id: "hand_over", label: "Hand over" },
    { id: "screened_hand_over", label: "Screened" },
    { id: "known", label: "Known" },
    { id: "unknown", label: "Unknown" },
    { id: "business", label: "Corporates" },
  ]);
  // Missed calls and messages have no one of ours on them, and come in;
  // calls that left a message weren't recorded. An assistant's calls go out,
  // each placed in one mode: hand_over has no voice AI on it, and a call has
  // one voice AI at most. Any call but a missed one can have a transcript.
  const clashes = $derived.by(() => {
    const assistant = [...voiceIds, "hand_over", "screened_hand_over"];
    const incoming = ["missed", "voicemail", "unheard", "in"];
    return {
      missed: ["voicemail", "unheard", "out", "mine", "transcript", ...assistant],
      voicemail: ["missed", "out", "mine", "recorded", ...assistant],
      unheard: ["missed", "out", "mine", "recorded", ...assistant],
      recorded: ["voicemail", "unheard"],
      in: ["out", ...assistant],
      out: ["in", "missed", "voicemail", "unheard"],
      mine: ["missed", "voicemail", "unheard"],
      ...Object.fromEntries(voiceIds.map((v) => [v, [...incoming, "hand_over", ...voiceIds.filter((o) => o !== v)]])),
      hand_over: [...incoming, ...voiceIds, "screened_hand_over"],
      screened_hand_over: [...incoming, "hand_over"],
      transcript: ["missed"],
      known: ["unknown"],
      unknown: ["known", "business"],
      business: ["unknown"],
    };
  });
  const tests = {
    missed,
    voicemail: (c) => c.result === "message",
    unheard: (c) => !!c.unheard,
    recorded: (c) => !!c.recordings?.length,
    transcript: (c) => !!c.transcript || !!c.messageTranscribed || !!c.recordings?.some((r) => r.transcribed),
    in: (c) => c.direction === "in",
    out: (c) => c.direction === "out",
    mine: (c) => !!me && c.user === me,
    hand_over: (c) => c.agent === "hand_over",
    screened_hand_over: (c) => c.agent === "screened_hand_over",
    known: (c) => !!contactOf(c.number),
    unknown: (c) => !contactOf(c.number),
    business: (c) => !!contactOf(c.number)?.business,
  };
  const test = (f) => (f.startsWith("voice:") ? (c) => c.voice === f.slice(6) : tests[f]);
  const filtering = $derived(!!query.trim() || on.length > 0);
  const shown = $derived(filtering ? (list || []).filter((c) => on.every((f) => test(f)(c)) && matchesSearch(query, c.number, [c.user])) : list || []);

  // The calls by day, and within a day, calls one after another with the
  // same number, direction and missedness make one row, unless one has a
  // message, recording or transcript to show. A group's id is its
  // oldest call's, which stays put as newer calls arrive.
  const byDay = $derived.by(() => {
    const out = [];
    for (const c of shown) {
      const d = new Date(c.time);
      let day = out[out.length - 1];
      if (!day || day.key !== d.toDateString()) out.push((day = { key: d.toDateString(), label: dayLabel(d), groups: [] }));
      const g = day.groups[day.groups.length - 1];
      const first = g?.calls[0];
      if (first && first.number === c.number && first.direction === c.direction && missed(first) === missed(c) && !tracksOf(first).length && !tracksOf(c).length && !first.transcript && !c.transcript) {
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
        getJSON("/api/calls/voices").then((v) => (logVoices = v), () => {});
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
    return () => {
      document.removeEventListener("visibilitychange", refresh);
      player?.pause();
    };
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

<audio bind:this={player} bind:paused ontimeupdate={() => (at = player.currentTime)} onended={stop} preload="none"></audio>

{#if failed}
  <p class="empty error">Couldn't load the call log.</p>
{:else if list && list.length === 0}
  <p class="empty">No calls yet.</p>
{:else if list}
  <Search bind:query bind:on {filters} {clashes} {aside} label="Search calls">
  {#if filtering && !shown.length && !more}
    <p class="empty">No calls match.</p>
  {/if}
  <ul class="list recents">
    {#each byDay as day (day.key)}
      <li class="day">{day.label}</li>
      {#each day.groups as g (g.id)}
      {@const c = g.calls[0]}
      {@const saved = contactOf(c.number)}
      {@const opens = opensOf(g)}
      {@const tracks = tracksOf(c)}
      {@const fresh = g.calls.some((x) => x.new || x.unheard)}
      <!-- svelte-ignore a11y_no_noninteractive_element_interactions -->
      <li
        class="recent"
        class:missed={missed(c)}
        class:new={fresh}
        class:open={open === g.id}
        class:static={!opens}
        aria-expanded={opens ? open === g.id : undefined}
        onclick={() => opens && toggle(g)}
        onkeydown={(e) => opens && (e.key === "Enter" || e.key === " ") && e.target === e.currentTarget && (e.preventDefault(), toggle(g))}
        tabindex={opens ? 0 : undefined}
      >
        <div class="dir" title={c.direction === "in" ? "Incoming" : "Outgoing"}>{@render arrow(c)}</div>
        <div class="caller">{#if fresh}<span class="dot" title="New"><span class="sr-only">New: </span></span>{/if}{who(c.number)}{#if saved?.business}<Business />{/if}{#if g.calls.length > 1}<span class="times">{" (" + g.calls.length + ")"}</span>{/if}{#if open === g.id && !saved && dialable.test(c.number)}<CopyButton number={c.number} />{/if}{#if saved?.org}<span class="org"><span class="sep">{" · "}</span>{saved.org}</span>{/if}</div>
        <time class="time" datetime={c.time} title={formatWhen(new Date(c.time))}>{timeOf(new Date(c.time))}</time>
        <div class="when">{#if tracks.length && open !== g.id}{@const [first, ...more] = parts(c, true)}{@const rest = c.seconds > 0 ? more.slice(1) : more}{first + " · "}<button class="durplay" aria-label={"Play " + nameOf(c, tracks[0]) + (tracks[0].kind === "message" ? " from " : " of the call with ") + who(c.number)} onclick={(e) => (e.stopPropagation(), listen(g, c))}><svg viewBox="8 5 11 14" aria-hidden="true"><path d="M8 5v14l11-7z"/></svg>{duration(c.seconds > 0 ? c.seconds : tracks[0].seconds)}</button>{rest.map((p) => " · " + p).join("")}{:else}{summary(c, open !== g.id)}{/if}</div>
        {#if dialable.test(c.number)}
          <button class="callback" aria-label={"Call " + who(c.number)} onclick={(e) => (e.stopPropagation(), onCallBack(c.number))}>
            <Handset />
          </button>
        {/if}
        {#if open === g.id}
          {@const numbers = saved ? numbersOf(saved) : []}
          <div class="details" class:unlabelled={!numbers.some((n) => n.label)}>
            {#each tracks as r (r.name)}
              {@const current = isPlaying(c, r)}
              {@const name = nameOf(c, r)}
              <div class="player">
                {#if tracks.length > 1}<span class="from-at">at {duration(r.at)}</span>{/if}
                <button
                  class="play"
                  class:playing={current && !paused}
                  aria-label={(current && !paused ? "Pause " : "Play ") + name}
                  onclick={(e) => (e.stopPropagation(), play(c, r))}
                >
                  {#if current && !paused}
                    <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M7 5h4v14H7zm6 0h4v14h-4z"/></svg>
                  {:else}
                    <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M8 5v14l11-7z"/></svg>
                  {/if}
                </button>
                <input
                  class="scrub"
                  style:--p={((current ? at : 0) / r.seconds) * 100 + "%"}
                  type="range"
                  min="0"
                  max={r.seconds}
                  step="0.1"
                  value={current ? at : 0}
                  aria-label={"Position in " + name}
                  onclick={(e) => e.stopPropagation()}
                  oninput={(e) => seek(c, r, e)}
                />
                <span class="at">-{duration(Math.ceil(Math.max(0, r.seconds - (current ? at : 0))))}</span>
                {#if !c.transcript && ((transcribe && !(r.seconds > transcribe)) || transcribed(c, r))}
                  {@const showing = shownTrack === r.name}
                  {@const working = trackTexts[r.name] === "working"}
                  {@const made = transcribed(c, r)}
                  <!-- One button through every state, so focus stays on it. -->
                  <button
                    class="transcript"
                    class:on={made && showing}
                    disabled={working}
                    aria-label={working ? "Transcribing " + name : made ? (showing ? "Hide" : "Show") + " transcript of " + name : "Transcribe " + name}
                    aria-expanded={made && !working ? showing : undefined}
                    onclick={(e) => (e.stopPropagation(), transcribeTrack(c, r))}
                  >
                    {#if working}
                      <svg class="spin" viewBox="0 0 24 24" aria-hidden="true">{#each [0, 1, 2, 3, 4, 5, 6, 7] as i (i)}<path d="M12 4v3.5" transform="rotate({i * 45} 12 12)" opacity={0.25 + i * 0.1}/>{/each}</svg>
                    {:else if made}
                      <svg viewBox="0 0 24 24" aria-hidden="true"><path class="bubble" d="M5 4h14a2 2 0 0 1 2 2v9a2 2 0 0 1-2 2h-8l-5 4v-4H5a2 2 0 0 1-2-2V6a2 2 0 0 1 2-2z"/><path class="text" d="M7.5 9h9M7.5 12.5h6"/></svg>
                    {:else}
                      <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M5 4h14a2 2 0 0 1 2 2v9a2 2 0 0 1-2 2h-8l-5 4v-4H5a2 2 0 0 1-2-2V6a2 2 0 0 1 2-2z"/><path d="M12 7.5v6M9 10.5h6"/></svg>
                    {/if}
                  </button>
                {/if}
                <button
                  class="share"
                  aria-label={"Share " + name}
                  aria-busy={sharing === r.name}
                  disabled={sharing === r.name}
                  onclick={(e) => (e.stopPropagation(), share(c, r))}
                >
                  <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M12 2.6 7.3 7.3l1.4 1.4L11 6.4V15h2V6.4l2.3 2.3 1.4-1.4zM5 10v10.5c0 .8.7 1.5 1.5 1.5h11c.8 0 1.5-.7 1.5-1.5V10h-3.5v2H17v8H7v-8h2.5v-2z"/></svg>
                </button>
                <button
                  class="delete"
                  aria-label={"Delete " + name}
                  disabled={deleting === r.name}
                  onclick={(e) => (e.stopPropagation(), remove(c, r))}
                >
                  <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M9 3h6l1 2h4v2H4V5h4zm-3 6h12l-1 12H7zm4 2v8h1.5v-8zm2.5 0v8H14v-8z"/></svg>
                </button>
              </div>
              {#if shownTrack === r.name && trackTexts[r.name] !== "working"}
                {@const t = trackTexts[r.name]}
                <div class="ai">
                  {#if !t}
                    <p class="task">Loading…</p>
                  {:else if typeof t === "string"}
                    <p class="task">{t}</p>
                  {:else if t.length}
                    <ul class="lines">
                      {#each t as l, i (i)}
                        <li dir="auto"><span class="who" dir="auto">{trackSpeaker(c, l)}</span><p>{l.text}</p></li>
                      {/each}
                    </ul>
                  {:else}
                    <p class="task">Nothing was said.</p>
                  {/if}
                </div>
              {/if}
            {/each}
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
            {#if c.transcript}
              {@const t = transcripts[c.id]}
              {@const showing = shownTranscript === c.id}
              <div class="ai">
                {#if c.outcome}<p class="outcome"><b>Outcome:</b> <bdi>{c.outcome}</bdi></p>{/if}
                <button class="toggle" aria-expanded={showing} onclick={(e) => (e.stopPropagation(), toggleTranscript(c))}>
                  {showing ? "Hide transcript" : "Show transcript"}
                </button>
                {#if showing}
                  {#if !t}
                    <p class="task">Loading…</p>
                  {:else if t === "failed"}
                    <p class="task">Couldn't load the transcript.</p>
                  {:else if t}
                    {#if t.task}<p class="task">Task: <bdi>{t.task}</bdi></p>{/if}
                    {#if t.lines.length}
                      <ul class="lines">
                        {#each t.lines as l, i (i)}
                          <li dir="auto"><span class="who" dir="auto">{speaker(c, l)}</span><p>{l.text}</p></li>
                        {/each}
                      </ul>
                    {:else}
                      <p class="task">Nothing was said.</p>
                    {/if}
                  {/if}
                {/if}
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
        <span>{filtering ? "Searching older calls…" : "Loading older calls…"}</span>
      {/if}
    </div>
  {/if}
  </Search>
{/if}
