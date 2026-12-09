// The Fridolin app's entry point (docs/APP.md): signing in, the shell
// (bottom tabs on a phone, three panes on a wide screen), the service
// worker that makes it installable, and the tab the address names.

import { signIn, on as onApi, errorStatus } from '../app/api.js';
import { credentialFromHash } from '../app/router.js';
import { pausePollsWhen, resumePolls, retryPolls } from '../app/poll.js';
import { resource } from '../app/resources.js';
import { h, mount } from '../lib/dom.js';
import { errorMessage } from '../lib/errors.js';
import { tabOf, TABS } from './model.js';
import { chatView } from './chat.js';
import { runsView, liveRuns } from './runs.js';
import { questionsView, liveQuestions } from './questions.js';
import { enablePush } from './push.js';

/** @import { Tab } from './model.js' */

const LABELS = { chat: 'Chat', runs: 'Runs', questions: 'Questions' };
const ICONS = { chat: '💬', runs: '⏱', questions: '❓' };
const VIEWS = { chat: chatView, runs: runsView, questions: questionsView };

const root = /** @type {HTMLElement} */ (document.getElementById('app'));

/** The open-question count each tab button shows. */
const badges = TABS.map(() => h('span.badge', { hidden: true }));

/**
 * A tab's link, for the bottom bar or the side.
 * @param {Tab} tab
 * @param {number} i
 */
function tabLink(tab, i) {
  return h('a.tab', { href: `#${tab}`, dataset: { tab } },
    h('span.tab-icon', { 'aria-hidden': 'true' }, ICONS[tab]), h('span.tab-label', LABELS[tab]),
    tab === 'questions' ? badges[i] : null);
}

function shell() {
  const main = h('main.pane-main', { id: 'main', tabindex: '-1' });
  const side = h('nav.pane-left', { 'aria-label': 'Fridolin' },
    h('div.brand', h('span.brand-mark', { 'aria-hidden': 'true' }), h('span', 'Fridolin')),
    h('div.side-tabs', TABS.map((t, i) => tabLink(t, i))),
    h('h2.side-head', 'Conversations'),
    h('a.convo', { href: '#chat' }, h('span.convo-dot', { 'aria-hidden': 'true' }), h('span', 'Personal'), h('span.convo-sub', 'your DM')),
    h('button.push-btn', { type: 'button', onclick: (/** @type {Event} */ e) => turnOnPush(/** @type {HTMLButtonElement} */ (e.currentTarget)) }, '🔔 Notify me of questions'));
  const live = h('aside.pane-right', { 'aria-label': 'Live' }, h('h2.side-head', 'Live'), liveRuns(), liveQuestions(setBadge));
  const bar = h('nav.tabbar', { 'aria-label': 'Tabs' }, TABS.map((t, i) => tabLink(t, i)));
  mount(root, h('div.app', side, main, live), bar);
  root.classList.remove('boot');

  /** @type {(() => void) | null} */
  let stop = null;
  const show = () => {
    const tab = tabOf(location.hash);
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
 * Shows n open questions on the Questions tab and the app's icon.
 * @param {number} n
 */
function setBadge(n) {
  for (const b of badges) {
    b.textContent = String(n);
    b.hidden = n === 0;
  }
  try {
    if (n) navigator.setAppBadge?.(n); else navigator.clearAppBadge?.();
  } catch { /* not supported */ }
}

/** @param {HTMLButtonElement} btn */
async function turnOnPush(btn) {
  btn.disabled = true;
  try {
    btn.textContent = await enablePush();
  } catch (e) {
    btn.textContent = errorMessage(e);
    btn.disabled = false;
  }
}

/**
 * The sign-in screen: a link from `fridolin open --tailnet` or `!dashboard`
 * signs in by itself; otherwise the dashboard token, pasted.
 * @param {string} reason
 */
function connect(reason) {
  const input = h('input.field', { type: 'password', autocomplete: 'current-password', placeholder: 'Dashboard token', 'aria-label': 'Dashboard token' });
  const msg = h('p.muted', reason);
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
  h('p.muted', 'Send !dashboard to Fridolin in WhatsApp and open the link it sends, or paste the dashboard token.'),
  input, h('button.primary', { type: 'submit' }, 'Sign in'));
  mount(root, form);
  root.classList.remove('boot');
}

let started = false;
async function start() {
  try {
    await resource('/api/app/questions').refresh();
  } catch (e) {
    if (errorStatus(e) === 401) return connect('Sign in to talk to Fridolin.');
  }
  if (started) return retryPolls();
  started = true;
  shell();
}

async function boot() {
  pausePollsWhen(() => document.hidden);
  document.addEventListener('visibilitychange', () => { if (!document.hidden) resumePolls(); });
  onApi('unauthorized', () => connect('Your sign-in ended. Sign in again.'));
  const cred = credentialFromHash(location.hash);
  if (cred) {
    window.history.replaceState(null, '', location.pathname + '#chat');
    try { await signIn(cred); } catch (e) { return connect(errorMessage(e)); }
  }
  if ('serviceWorker' in navigator) navigator.serviceWorker.register('/app/sw.js', { scope: '/app/' }).catch(() => {});
  await start();
}

boot();
