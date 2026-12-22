// SPDX-License-Identifier: AGPL-3.0-or-later
/* Resolves the theme before first paint so the page never flashes the wrong
   one. Loaded synchronously in <head> on purpose: a deferred script would run
   after the first paint and the flash is exactly what we are avoiding.
   The server has already applied the visitor's cookie or a configured dark or
   light; only "auto" is left to the system preference. */
(function () {
  var root = document.documentElement;
  if (!root.hasAttribute("data-theme-auto")) return;
  root.dataset.theme = window.matchMedia("(prefers-color-scheme: light)").matches ? "light" : "dark";
})();
