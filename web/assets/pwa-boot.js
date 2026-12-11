// Runs before the app's modules, as a classic script (modules cannot
// report that they failed to load): watches the boot, so the app never
// stays on its "Fridolin" boot screen. main.js takes the boot class off
// #app once it shows the shell or the sign-in form. Until then a module
// that fails to load (an error event on its <script>, which only a
// capturing listener sees), one that throws, a promise nobody catches, or
// TIMEOUT ms without a start means it never will: the app reloads once in
// this tab (a first load right after signing in elsewhere has hung where
// the second worked), then says why and offers a reload button.
(function () {
  // The saved theme, before the first paint (pwa/themes.js knows the ids; pwa.css ignores others).
  try {
    var theme = localStorage.getItem('fridolin.theme');
    if (theme && /^[a-z]+$/.test(theme)) document.documentElement.setAttribute('data-pwa-theme', theme);
  } catch (e) { /* storage blocked: the default theme */ }
  var TIMEOUT = 15000;
  var KEY = 'fridolinAppRetried';
  var done = false;
  var booting = function () {
    var app = document.getElementById('app');
    return !app || app.classList.contains('boot');
  };
  /** @param {string} why */
  var failed = function (why) {
    if (done || !booting()) return;
    done = true;
    var retried = false;
    try {
      retried = sessionStorage.getItem(KEY) === '1';
      if (!retried) sessionStorage.setItem(KEY, '1');
    } catch (e) { retried = true; /* storage blocked: no loop guard, so no reload */ }
    if (!retried) { location.reload(); return; }
    var app = document.getElementById('app');
    if (!app) return;
    var msg = document.createElement('p');
    msg.className = 'boot-error';
    msg.setAttribute('role', 'alert');
    msg.textContent = 'The app did not start: ' + why + '. Check that Tailscale is on, then reload.';
    var btn = document.createElement('button');
    btn.type = 'button';
    btn.className = 'primary';
    btn.textContent = 'Reload';
    btn.addEventListener('click', function () { location.reload(); });
    app.append(msg, btn);
  };
  window.addEventListener('error', function (e) {
    var el = /** @type {Element | null} */ (e.target);
    if (el && el.tagName === 'SCRIPT') failed('a part of it did not load');
    else if (e.error !== undefined) failed(String((e.error && e.error.message) || e.message || e.error));
  }, true);
  window.addEventListener('unhandledrejection', function (e) {
    var r = e.reason;
    failed(String((r && r.message) || r));
  });
  // From now, not from the load event: a module request that never ends
  // holds the load event back too. A boot that worked lets the next
  // failure in this tab reload again.
  setTimeout(function () {
    if (!booting()) { try { sessionStorage.removeItem(KEY); } catch (e) { /* storage blocked */ } }
    failed('it took too long to load');
  }, TIMEOUT);
})();
