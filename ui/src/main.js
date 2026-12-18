import { mount } from "svelte";
import App from "./App.svelte";
import "./app.css";

// Safari pinches to zoom whatever the viewport tag says; its gesture events
// are the way to stop it.
for (const type of ["gesturestart", "gesturechange", "gestureend"]) {
  document.addEventListener(type, (e) => e.preventDefault(), { passive: false });
}

mount(App, { target: document.getElementById("app") });
