import { h } from "../dom.js";
import { login } from "../api.js";

export function mountLogin(main, setup) {
  setup({ title: "Log in", skips: [] });
  const err = h("div", { role: "alert" });
  const input = h("input", { type: "password", id: "token", autocomplete: "current-password", required: true, spellcheck: "false" });
  const form = h("form", { class: "login-form" },
    h("div", { class: "field" }, h("label", { for: "token" }, "Access token (view role)"), input),
    h("div", {}, h("button", { type: "submit", class: "primary" }, "Log in")), err);
  form.addEventListener("submit", async (e) => {
    e.preventDefault(); err.replaceChildren();
    try { await login(input.value); input.value = ""; try { sessionStorage.setItem("gpurun.loggedin", "1"); } catch { /* ignore */ } location.hash = "#/"; location.reload(); }
    catch (ex) { err.replaceChildren(h("p", { class: "error-note" }, ex.message)); input.focus(); }
  });
  main.append(h("h1", { tabindex: "-1", id: "page-title" }, "Log in"), h("p", {}, "This server requires a token. The token is sent once to create a session cookie; it is never stored in the page or the URL."), form);
}
