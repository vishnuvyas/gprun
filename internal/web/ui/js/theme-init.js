// Classic (non-module) script, loaded blocking in <head> so the theme is set before first paint.
// CSP-safe: external file, no inline script. Keep in sync with js/theme.js (same storage key).
(function () {
  try {
    var pref = localStorage.getItem("gpurun.theme") || "system";
    var t = pref;
    if (pref === "system") {
      var mq = function (q) { return window.matchMedia && window.matchMedia(q).matches; };
      t = mq("(prefers-contrast: more)") ? "hc" : mq("(prefers-color-scheme: dark)") ? "dark" : "light";
    }
    document.documentElement.setAttribute("data-theme", t);
  } catch (e) { /* default light */ }
})();
