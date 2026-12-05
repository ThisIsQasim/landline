<script>
  // The phone handset, drawn in outline like the other icons; down is the
  // handset hung up, for ending a call.
  let { down = false } = $props();
</script>

<svg class="handset" viewBox="0 0 24 24" aria-hidden="true">
  <path
    d="M5 3h3.2l1.8 4.6-2.4 1.6a11.5 11.5 0 0 0 7.2 7.2l1.6-2.4L21 15.8V19a2 2 0 0 1-2.2 2A17.5 17.5 0 0 1 3 5.2 2 2 0 0 1 5 3z"
    transform={down ? "rotate(135 12 12)" : undefined}
  />
</svg>
