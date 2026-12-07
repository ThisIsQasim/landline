<script>
  // A search over a list, above it, and its filters, which come up once the
  // search is tapped and stay until Cancel. filters are { id, label }; one
  // turned on turns off the ones in clashes[its id], which could never match
  // with it.
  let { query = $bindable(""), on = $bindable([]), filters, clashes = {}, label, aside, children } = $props();

  let field = $state();
  let searching = $state(false); // the filters are up

  function flip(id) {
    on = on.includes(id) ? on.filter((x) => x !== id) : [...on.filter((x) => !(clashes[id] || []).includes(x)), id];
  }

  function cancel() {
    query = "";
    on = [];
    searching = false;
    field.blur();
  }
</script>

<div class="search-area">
  <div class="search-row">
    <div class="search-field">
      <input
        bind:this={field}
        bind:value={query}
        class="search"
        type="search"
        placeholder="Search"
        aria-label={label}
        autocomplete="off"
        autocapitalize="off"
        spellcheck="false"
        enterkeyhint="search"
        onfocus={() => (searching = true)}
        onkeydown={(e) => e.key === "Enter" && field.blur()}
      />
      {#if searching}
        <button class="cancel" aria-label="Cancel search" onclick={cancel}>
          <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M7 7l10 10M17 7 7 17"/></svg>
        </button>
      {/if}
    </div>
    {@render aside?.()}
  </div>
  {#if searching}
    <div class="chips" role="group" aria-label="Filters">
      {#each filters as f (f.id)}
        <button class="chip" class:on={on.includes(f.id)} aria-pressed={on.includes(f.id)} onclick={() => flip(f.id)}>{f.label}</button>
      {/each}
    </div>
  {/if}
</div>
{@render children()}
