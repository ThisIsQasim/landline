<script>
  // The phone handset; down is the handset hung up, for ending a call.
  let { down = false } = $props();
</script>

<svg class="handset" viewBox="0 0 24 24" aria-hidden="true">
  <path
    d="M5 3h3.2l1.6 4.2-2 1.4a12.6 12.6 0 0 0 7.6 7.6l1.4-2L21 15.8V19a2 2 0 0 1-2.2 2A17.5 17.5 0 0 1 3 5.2 2 2 0 0 1 5 3z"
    transform={down ? "rotate(135 12 12)" : undefined}
  />
</svg>
