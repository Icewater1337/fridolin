// The Fridolin app's entry point (docs/APP.md): signing in, the shell
// (bottom tabs on a phone, three panes on a wide screen), the service
// worker that makes it installable, and the tab the address names.

import { signIn, on as onApi, errorStatus } from '../app/api.js';
import { credentialFromHash } from '../app/router.js';
import { pausePollsWhen, resumePolls, retryPolls } from '../app/poll.js';
import { resource } from '../app/resources.js';
import { h, mount } from '../lib/dom.js';
import { errorMessage } from '../lib/errors.js';
import { tabOf, TABS, NOTEPIN, inAndroidApp, PLAUD_LINK } from './model.js';
import { chatView } from './chat.js';
import { runsView, liveRuns } from './runs.js';
import { questionsView, liveQuestions } from './questions.js';
import { updatesView, followUnread } from './updates.js';
import { pushButton } from './push.js';
import { settingsView, updateBanner } from './settings.js';
import { notepinView, notePinApp } from './notepin.js';
import { applyTheme, savedTheme } from './themes.js';

/** @import { Tab } from './model.js' */

const LABELS = { chat: 'Chat', updates: 'Updates', runs: 'Runs', questions: 'Questions', settings: 'Settings', notepin: 'NotePin' };
const ICONS = { chat: '💬', updates: '🔔', runs: '⏱', questions: '❓', settings: '⚙', notepin: '🎙' };
const VIEWS = { chat: chatView, updates: updatesView, runs: runsView, questions: questionsView, settings: settingsView, notepin: notepinView };

/** @type {readonly Tab[]} the tabs this page shows: NotePin too inside an Android app that has it */
const tabs = notePinApp() ? [...TABS, NOTEPIN] : TABS;

applyTheme(savedTheme(), { save: false }); // the meta tags; pwa-boot.js set the page's theme before it painted

const root = /** @type {HTMLElement} */ (document.getElementById('app'));

/** The count each tab button shows: open questions, unread updates. */
const badges = tabs.map(() => h('span.badge', { hidden: true }));
/** What each badge counts, by tab. */
const counts = { questions: 0, updates: 0 };

/**
 * A tab's link, for the bottom bar or the side.
 * @param {Tab} tab
 * @param {number} i
 */
function tabLink(tab, i) {
  return h('a.tab', { href: `#${tab}`, dataset: { tab } },
    h('span.tab-icon', { 'aria-hidden': 'true' }, ICONS[tab]), h('span.tab-label', LABELS[tab]),
    tab === 'questions' || tab === 'updates' ? badges[i] : null);
}

/** The native NotePin screen, for an Android app from before the NotePin tab. */
function plaudLink() {
  if (!inAndroidApp() || notePinApp()) return null;
  return h('a.tab', { href: PLAUD_LINK }, h('span.tab-icon', { 'aria-hidden': 'true' }, '🎙'), h('span.tab-label', 'NotePin'));
}

/** @type {Node[] | null} the shell's nodes, kept while the sign-in form replaces them */
let shellNodes = null;

function shell() {
  const main = h('main.pane-main', { id: 'main', tabindex: '-1' });
  const side = h('nav.pane-left', { 'aria-label': 'Fridolin' },
    h('div.brand', h('span.brand-mark', { 'aria-hidden': 'true' }), h('span', 'Fridolin')),
    h('div.side-tabs', tabs.map((t, i) => tabLink(t, i)), plaudLink()),
    h('h2.side-head', 'Conversations'),
    h('a.convo', { href: '#chat' }, h('span.convo-dot', { 'aria-hidden': 'true' }), h('span', 'Personal'), h('span.convo-sub', 'your DM')),
    pushButton());
  const live = h('aside.pane-right', { 'aria-label': 'Live' }, h('h2.side-head', 'Live'), liveRuns(), liveQuestions((n) => setBadge('questions', n)));
  followUnread((n) => setBadge('updates', n));
  const bar = h('nav.tabbar', { 'aria-label': 'Tabs' }, tabs.map((t, i) => tabLink(t, i)), plaudLink());
  shellNodes = [updateBanner(), h('div.app', side, main, live), bar].filter((n) => n !== null);
  mount(root, ...shellNodes);
  root.classList.remove('boot');

  /** @type {(() => void) | null} */
  let stop = null;
  const show = () => {
    const tab = tabOf(location.hash, tabs);
    for (const a of root.querySelectorAll('a.tab')) {
      const on = /** @type {HTMLElement} */ (a).dataset.tab === tab;
      a.classList.toggle('on', on);
      if (on) a.setAttribute('aria-current', 'page'); else a.removeAttribute('aria-current');
    }
    if (stop) stop();
    mount(main);
    stop = VIEWS[tab](main);
    document.title = `${LABELS[tab]} · Fridolin`;
  };
  window.addEventListener('hashchange', show);
  show();
}

/**
 * Shows n on tab's badge, and what waits in all on the app's icon.
 * @param {'questions' | 'updates'} tab
 * @param {number} n
 */
function setBadge(tab, n) {
  counts[tab] = n;
  tabs.forEach((t, i) => {
    if (t !== tab) return;
    badges[i].textContent = String(n);
    badges[i].hidden = n === 0;
  });
  const all = counts.questions + counts.updates;
  try {
    if (all) navigator.setAppBadge?.(all); else navigator.clearAppBadge?.();
  } catch { /* not supported */ }
}

/**
 * The sign-in screen: a link from `fridolin open --tailnet` or `!dashboard`
 * signs in by itself; otherwise the dashboard token, pasted.
 * @param {string} reason
 */
function connect(reason) {
  // One form while signed out: a later 401 keeps the typed token and the error shown.
  if (signedOut) return;
  signedOut = true;
  const input = h('input.field', { type: 'password', autocomplete: 'current-password', placeholder: 'Dashboard token', 'aria-label': 'Dashboard token' });
  const msg = h('p.muted', loginError || reason);
  loginError = '';
  const form = h('form.connect', {
    onsubmit: async (/** @type {Event} */ e) => {
      e.preventDefault();
      try {
        await signIn({ token: input.value.trim() });
        start();
      } catch (err) {
        msg.textContent = errorMessage(err);
      }
    },
  }, h('div.brand.big', h('span.brand-mark', { 'aria-hidden': 'true' }), h('span', 'Fridolin')), msg,
  h('p.muted', inAndroidApp()
    ? 'Send !dashboard to Fridolin in WhatsApp and share the link it sends to this app (Share → Fridolin), or paste the dashboard token.'
    : 'Send !dashboard to Fridolin in WhatsApp and open the link it sends, or paste the dashboard token.'),
  input, h('button.primary', { type: 'submit' }, 'Sign in'));
  mount(root, form);
  root.classList.remove('boot');
}

// Signed out: the sign-in form is up and every poll waits behind it.
let signedOut = false;
// Why a sign-in link's code failed; the form shows it if the session is gone too.
let loginError = '';

/**
 * Trades a link's credential for a session, the one place that does. A code that
 * fails (it is used already) leaves the session the app may still hold to the
 * caller's start(), which shows the form only if that answers 401.
 * @param {Parameters<typeof signIn>[0]} cred
 */
async function redeem(cred) {
  window.history.replaceState(null, '', location.pathname + '#chat');
  try { await signIn(cred); } catch (e) { loginError = errorMessage(e); }
}

async function start() {
  signedOut = false;
  try {
    await resource('/api/app/questions').refresh();
  } catch (e) {
    if (errorStatus(e) === 401) return connect('Sign in to talk to Fridolin.');
  }
  loginError = '';
  if (signedOut) return; // a 401 on the way brought the form back
  if (!shellNodes) return shell();
  // Signed in again: the same shell and views come back, and their polls go on.
  if (shellNodes[0].parentNode !== root) mount(root, ...shellNodes);
  resumePolls();
  retryPolls();
}

async function boot() {
  pausePollsWhen(() => document.hidden || signedOut);
  document.addEventListener('visibilitychange', () => { if (!document.hidden) resumePolls(); });
  onApi('unauthorized', () => connect('Your sign-in ended. Sign in again.'));
  // A link shared to the app after it started changes only the fragment (#1011).
  window.addEventListener('hashchange', async () => {
    const c = credentialFromHash(location.hash);
    if (c) { await redeem(c); start(); }
  });
  const cred = credentialFromHash(location.hash);
  if (cred) await redeem(cred);
  if ('serviceWorker' in navigator) navigator.serviceWorker.register('/app/sw.js', { scope: '/app/' }).catch(() => {});
  await start();
}

// Whatever boot throws ends on the sign-in form with the reason, never on
// the boot screen (pwa-boot.js watches what this cannot catch).
boot().catch((e) => connect(errorMessage(e)));
