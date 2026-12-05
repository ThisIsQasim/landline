<script>
  import { onMount } from "svelte";
  import Business from "./Business.svelte";
  import { contacts, rankContacts, recentKeys } from "./lib/contacts.svelte.js";
  import { formatNumber } from "./lib/format.js";

  // The person's contacts, to search and pick one to call. The search sits
  // at the bottom, in reach of a thumb, and the list grows up from it: the
  // best match, or with nothing typed the latest caller, right above it.
  // onPick gets the number; onClose goes back to the keypad.
  let { onPick, onClose } = $props();

  let query = $state("");
  let recent = $state([]);
  let field;
  const shown = 200; // rows drawn at once: searching narrows a long list
  const found = $derived(rankContacts(query, recent));

  onMount(() => {
    field?.focus();
    recentKeys().then((k) => (recent = k));
    // A Home Screen app keeps its height when the keyboard opens, which would
    // hide the search behind it. The page is pinned to the part still visible
    // instead, so the search sits right on the keyboard, and the tabs step
    // aside while it's up. The keyboard is up when the visible part is well
    // short of the tallest it has been: the window's own height may shrink
    // with it.
    const root = document.documentElement;
    const vv = window.visualViewport;
    let tallest = window.innerHeight;
    const fit = () => {
      if (!vv) return;
      tallest = Math.max(tallest, vv.height);
      root.style.setProperty("--visible-height", vv.height + "px");
      root.style.setProperty("--visible-top", vv.offsetTop + "px");
      root.classList.toggle("keyboard", tallest - vv.height > 120);
    };
    root.classList.add("picking");
    fit();
    vv?.addEventListener("resize", fit);
    vv?.addEventListener("scroll", fit);
    return () => {
      vv?.removeEventListener("resize", fit);
      vv?.removeEventListener("scroll", fit);
      root.classList.remove("picking", "keyboard");
      root.style.removeProperty("--visible-height");
      root.style.removeProperty("--visible-top");
    };
  });

  function keys(e) {
    if (e.key === "Escape") {
      e.preventDefault();
      onClose();
    } else if (e.key === "Enter" && found.length) {
      e.preventDefault();
      onPick(found[0].number);
    }
  }
</script>

<div class="picker">
  {#if !contacts.list.length}
    <p class="empty picker-note">No contacts yet. Import them from the menu, or run the Landline Contacts Shortcut.</p>
  {:else if !found.length}
    <p class="empty picker-note">No contacts match.</p>
  {:else}
    <!-- Drawn bottom up: the first is nearest the search. -->
    <ul class="list contact-list">
      {#each found.slice(0, shown) as c (c.key)}
        <li>
          <button class="contact" onclick={() => onPick(c.number)}>
            <span class="contact-name">{c.name}{#if c.business}<Business />{/if}{#if c.org}<span class="contact-org">{" · " + c.org}</span>{/if}</span>
            <span class="contact-number">{#if c.label}<span class="contact-label">{c.label}</span>{/if}{formatNumber(c.number)}</span>
          </button>
        </li>
      {/each}
      {#if found.length > shown}
        <li class="hint more-contacts">{found.length - shown} more. Search to find them.</li>
      {/if}
    </ul>
  {/if}
  <div class="picker-search">
    <input
      bind:this={field}
      bind:value={query}
      class="search"
      type="search"
      placeholder="Search contacts"
      aria-label="Search contacts"
      autocomplete="off"
      autocapitalize="off"
      spellcheck="false"
      enterkeyhint="go"
      onkeydown={keys}
    />
    <button class="icon" aria-label="Back to the keypad" title="Keypad" onclick={onClose}>
      <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M19 6.4 17.6 5 12 10.6 6.4 5 5 6.4 10.6 12 5 17.6 6.4 19 12 13.4 17.6 19 19 17.6 13.4 12z"/></svg>
    </button>
  </div>
</div>
