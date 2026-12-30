// The Updates tab: what runs and the bridge told the owner without being
// asked (scheduled agents' reports, FrIDE's news, node agents, brains'
// progress pings, housekeeping, alerts), newest first, in place of
// WhatsApp messages. Opening the tab marks them read.

import { post } from '../app/api.js';
import { resource } from '../app/resources.js';
import { h, mount, reconcile } from '../lib/dom.js';
import { relTime } from '../lib/format.js';
import { runLinks } from './model.js';
import { pushButton } from './push.js';

/** @import { AppUpdate, AppUpdates, AppQuestions } from '../../types/api.js' */

const updates = () => resource('/api/app/updates');

const KIND_ICONS = /** @type {Record<string, string>} */ ({
  agent: '⏱', fride: '🛠', 'node-agent': '🖥', housekeeping: '🧹', disk: '💽', brain: '🧠', bridge: '⚙',
});

/**
 * One update: where it came from, when, its text and what it links to.
 * @param {AppUpdate} u
 */
function updateCard(u) {
  const links = [
    ...(u.link ? [{ label: u.link === '#runs' ? 'Runs' : 'Open', href: u.link }] : []),
    ...runLinks(u.text).filter((l) => l.href),
  ];
  return h(`article.card.update.kind-${u.kind}${u.alert ? '.alert' : ''}${u.read ? '' : '.unread'}`,
    h('header.ask-head',
      h('span.chip', `${KIND_ICONS[u.kind] || '•'} ${u.source || u.kind}`),
      u.alert ? h('span.chip.risk-irreversible', 'alert') : null,
      h('time.when', { datetime: u.at }, relTime(u.at))),
    h('p.update-text', u.text),
    links.length ? h('p.update-links', links.map((l) => h('a', { href: l.href, ...(l.href.startsWith('#') ? {} : { target: '_blank', rel: 'noopener' }) }, l.label))) : null);
}

/**
 * The Updates tab in root; returns the function that leaves it.
 * @param {HTMLElement} root
 */
export function updatesView(root) {
  const list = h('div.cards');
  // A push opens this tab, also for a question: say when some wait.
  const asks = h('a.card.asks-waiting', { href: '#questions', hidden: true });
  const unfollowAsks = resource('/api/app/questions').follow((/** @type {AppQuestions} */ q) => {
    const n = q.open.length;
    asks.hidden = n === 0;
    asks.textContent = n === 1 ? '❓ A question waits for you →' : `❓ ${n} questions wait for you →`;
  }, 15000);
  const r = updates();
  let readUpto = 0;
  const unfollow = r.follow((/** @type {AppUpdates} */ u) => {
    const items = u.items || [];
    reconcile(list, items, (x) => `${x.id}|${x.read}`, updateCard);
    if (!items.length) mount(list, h('div.card.empty', h('p', 'No updates yet.'), h('p.muted', 'Reports of scheduled agents, FrIDE and other runs land here instead of WhatsApp.')));
    // Seen here: read, once per newest id.
    const newest = items.length ? items[0].id : 0;
    if (u.unread && newest > readUpto) {
      readUpto = newest;
      post('/api/app/updates/read', { upto: newest }).then(() => r.refresh(), () => { readUpto = 0; });
    }
  }, 10000);
  mount(root, h('section.view.updates', h('header.view-head', h('h1.view-title', 'Updates'), pushButton()),
    h('div.scroll', asks, list)));
  return () => { unfollow(); unfollowAsks(); };
}

/**
 * Keeps the Updates tab's badge: how many updates are unread.
 * @param {(n: number) => void} badge
 */
export function followUnread(badge) {
  updates().follow((/** @type {AppUpdates} */ u) => badge(u.unread || 0), 30000);
}
