// The Runs tab: the scheduled agents with their schedule and next run,
// each agent's last runs, and a run's details on tap.

import { get } from '../app/api.js';
import { resource } from '../app/resources.js';
import { h, mount, reconcile } from '../lib/dom.js';
import { errorMessage } from '../lib/errors.js';
import { fmtDuration, fmtUSD, relTime } from '../lib/format.js';
import { triggerText } from '../lib/schedules.js';
import { runLinks, runTone } from './model.js';

/** @import { ScheduleAgent, ScheduleRun, SchedulesResponse } from '../../types/api.js' */

const schedules = () => resource('/api/schedules');

/** @param {string} status */
function pill(status) {
  const { label, tone } = runTone(status);
  return h(`span.pill.tone-${tone}`, label);
}

/** @param {ScheduleRun} r */
function duration(r) {
  return r.duration_ms !== undefined ? fmtDuration(Math.round(r.duration_ms / 1000)) : r.status === 'running' ? 'running' : '';
}

/** @param {ScheduleRun} r */
function runPath(r) {
  return `/api/schedules/${encodeURIComponent(r.brain)}/${encodeURIComponent(r.agent)}/runs`;
}

/**
 * What a run did: its answer, its error, the links it names, its cost and
 * a button for its log.
 * @param {ScheduleRun} r
 */
function runDetails(r) {
  const log = h('pre.log', { hidden: true });
  const links = runLinks(`${r.result || ''}\n${r.error || ''}`);
  return h('div.run-details',
    r.error ? h('div.run-error', h('strong', 'Error'), h('p', r.error)) : null,
    r.result ? h('div.run-result', h('p', r.result)) : h('p.muted', 'No summary.'),
    links.length ? h('div.links', links.map((l) => l.href ? h('a.chip.link', { href: l.href, target: '_blank', rel: 'noopener noreferrer' }, l.label) : h('span.chip', l.label))) : null,
    h('p.run-meta', [triggerText(r), r.node ? `on ${r.node}` : '', r.cost_usd ? fmtUSD(r.cost_usd) : '', r.tool_calls ? `${r.tool_calls} tool calls` : '', r.sent_to ? 'reported' : ''].filter(Boolean).join(' · ')),
    r.log_bytes ? h('button.ghost.small', {
      type: 'button',
      onclick: async () => {
        log.hidden = false;
        log.textContent = 'Loading…';
        try {
          const l = await get(`${runPath(r)}/${encodeURIComponent(r.id)}/log`);
          log.textContent = l.log + (l.cut ? '\n…' : '');
        } catch (e) { log.textContent = errorMessage(e); }
      },
    }, 'Show log') : null,
    log);
}

/** @param {ScheduleRun} r */
function runRow(r) {
  return h('details.run', h('summary', pill(r.status), h('span.run-start', relTime(r.started)), h('span.run-dur', duration(r))), runDetails(r));
}

/**
 * An agent's line: name, brain, task, last status, schedule and next run.
 * @param {ScheduleAgent} a
 */
function agentHead(a) {
  return h('summary.agent-head',
    h('div.agent-title', h('span.agent-name', a.name), h('span.muted', a.brain_name || a.brain)),
    h('div.agent-sub', a.task),
    h('div.agent-meta',
      a.running ? pill('running') : a.last_run ? pill(a.last_run.status) : h('span.pill.tone-quiet', 'never ran'),
      h('span', `⏱ ${a.schedule.when}`),
      h('span', a.next ? `next ${relTime(a.next)}` : a.state),
      a.last_run ? h('span.muted', `last ${relTime(a.last_run.started)}`) : null));
}

/**
 * An agent's card; its run history loads when it opens, and again when
 * the agent changes while it is open.
 * @param {ScheduleAgent} a
 */
function agentCard(a) {
  const runs = h('div.runs');
  const load = async () => {
    if (!runs.childNodes.length) mount(runs, h('p.muted', 'Loading runs…'));
    try {
      /** @type {ScheduleRun[]} */
      const list = await get(`/api/schedules/${encodeURIComponent(a.brain)}/${encodeURIComponent(a.name)}/runs?limit=15`);
      reconcile(runs, list, (r) => `${r.id}|${r.status}`, runRow);
      if (!list.length) mount(runs, h('p.muted', 'No runs yet.'));
    } catch (e) {
      mount(runs, h('p.error', errorMessage(e)));
    }
  };
  /** @type {HTMLDetailsElement & {update?: (a: ScheduleAgent) => void}} */
  const card = h('details.card.agent', { ontoggle: () => { if (card.open) load(); } }, agentHead(a), runs);
  card.update = (next) => {
    a = next;
    card.replaceChild(agentHead(a), /** @type {Node} */ (card.firstChild));
    if (card.open) load();
  };
  return card;
}

/**
 * The Runs tab in root; returns the function that leaves it.
 * @param {HTMLElement} root
 */
export function runsView(root) {
  const list = h('div.cards');
  const note = h('p.muted');
  const unfollow = schedules().follow((/** @type {SchedulesResponse} */ s) => {
    note.textContent = s.enabled ? '' : 'Scheduled agents are off (Settings → Schedules on the dashboard).';
    const agents = [...s.agents].sort((x, y) => Number(y.running) - Number(x.running) || (x.next || '~').localeCompare(y.next || '~'));
    reconcile(list, agents, (a) => `${a.brain}/${a.name}`, agentCard);
    if (!agents.length) mount(list, h('div.card.empty', h('p', 'No scheduled agents yet.')));
  }, 10000);
  mount(root, h('section.view.runs', h('header.view-head', h('h1.view-title', 'Runs'), note), h('div.scroll', list)));
  return unfollow;
}

/** The runs going now, on the live pane. */
export function liveRuns() {
  const list = h('ul.live-list');
  schedules().follow((/** @type {SchedulesResponse} */ s) => {
    const going = s.agents.filter((a) => a.running);
    const failing = s.agents.filter((a) => a.state === 'failing');
    mount(list,
      going.map((a) => h('li', pill('running'), ' ', a.name)),
      failing.map((a) => h('li', pill('failed'), ' ', a.name)),
      !going.length && !failing.length ? h('li.muted', 'Nothing running') : null);
  }, 15000);
  return h('section.live-block', h('h3', 'Runs now'), list);
}
