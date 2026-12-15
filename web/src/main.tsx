import { render } from "solid-js/web";
import { App } from "./App";
import { withBase } from "./base";
import "./styles.css";

if ("serviceWorker" in navigator) {
  window.addEventListener("load", () => {
    navigator.serviceWorker.register(withBase("/sw.js"), { scope: withBase("/") }).catch(() => {});
  });
}

const root = document.getElementById("root");
if (root) {
  render(() => <App />, root);
}
