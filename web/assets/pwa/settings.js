// The Settings tab: the theme, the notifications switch, and inside the
// Android app its version and updates (window.FridolinNotePin.updates()).

import { h, mount } from '../lib/dom.js';
import { pushButton } from './push.js';
import { THEMES, applyTheme, savedTheme } from './themes.js';
import { notePinApp, POLL_MS } from './notepin.js';

/** @import { NotePinApp } from './notepin.js' */

/**
 * What NotePinBridge.updates() answers.
 * @typedef {object} AppUpdates
 * @property {boolean} fridolin whether the build talks to Fridolin, which sends its updates
 * @property {string} version
 * @property {number} build
 * @property {number} available the build ready to install, 0 for none
 * @property {string} status the last update's progress, '' for none
 * @property {boolean} allowed whether Android lets the app install its updates
 */

/** The address of Settings' app updates section; the update banner opens it. */
export const UPDATES_HASH = '#settings/updates';

/**
 * The app's version and update; null in a browser, an app without them, or a build without Fridolin.
 * @param {NotePinApp | null} app
 * @returns {AppUpdates | null}
 */
function readUpdates(app) {
  try {
    const u = app && typeof app.updates === 'function' ? JSON.parse(app.updates()) : null;
    return u && u.fridolin ? u : null;
  } catch { return null; }
}

/**
 * The Settings tab in root; returns the function that leaves it.
 * @param {HTMLElement} root
 * @param {NotePinApp | null} [app]
 */
export function settingsView(root, app = notePinApp()) {
  const options = THEMES.map((t) => h('button.theme-opt', {
    type: 'button', role: 'radio', dataset: { theme: t.id },
    onclick: () => { applyTheme(t.id); mark(); },
  },
  h('div.swatches', { 'aria-hidden': 'true' }, t.swatch.map((c) => h('i', { style: { background: c } }))),
  h('strong', t.label), h('span.note', t.note)));
  const mark = () => {
    const on = savedTheme();
    for (const b of options) b.setAttribute('aria-checked', String(/** @type {HTMLElement} */ (b).dataset.theme === on));
  };
  mark();
  const push = pushButton();
  const updates = updatesCard(app);
  mount(root, h('section.view.settings', h('header.view-head', h('h1.view-title', 'Settings')),
    h('div.scroll', h('div.cards',
      h('div.card', h('h2.side-head', 'Theme'), h('div.themes', { role: 'radiogroup', 'aria-label': 'Theme' }, options)),
      push && h('div.card', h('h2.side-head', 'Notifications'), push),
      updates && updates.card))));
  if (updates && globalThis.location?.hash === UPDATES_HASH) updates.card.scrollIntoView();
  return updates ? updates.stop : () => {};
}

/**
 * The Android app's version and update, read again every POLL_MS while shown.
 * @param {NotePinApp | null} app
 */
function updatesCard(app) {
  if (!app || !readUpdates(app)) return null;
  const version = h('p.plain');
  const ready = h('p.plain');
  const status = h('p.muted', { role: 'status' });
  const allow = h('button.ghost', { type: 'button', onclick: () => app.act('allowUpdates', '') }, 'Allow app updates');
  const install = h('button.primary', { type: 'button', onclick: () => app.act('install', '') }, 'Install update');
  const card = h('div.card.np-updates', { id: 'updates' }, h('h2.side-head', 'App updates'), version, ready, status, allow, install);
  const refresh = () => {
    const u = readUpdates(app);
    if (!u) return;
    version.textContent = `This app: ${u.version} (build ${u.build})`;
    ready.textContent = u.available ? `New version available: build ${u.available}` : 'No new version waiting.';
    status.textContent = u.status;
    status.hidden = !u.status;
    allow.hidden = u.allowed;
    install.hidden = !u.available;
  };
  refresh();
  const timer = setInterval(refresh, POLL_MS);
  return { card, stop: () => clearInterval(timer) };
}

/**
 * The banner that says a new version of the Android app waits, in the page's theme, and opens
 * Settings at its updates; null in a browser.
 * @param {NotePinApp | null} [app]
 */
export function updateBanner(app = notePinApp()) {
  if (!app) return null;
  const banner = h('a.update-banner', { href: UPDATES_HASH, hidden: true }, 'New version available · open Settings to install');
  const refresh = () => { banner.hidden = !readUpdates(app)?.available; };
  refresh();
  setInterval(refresh, 15000); // the app fetches an update after it opens, so it shows soon after
  return banner;
}
