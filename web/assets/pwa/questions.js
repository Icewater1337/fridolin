// The Questions tab: what runs ask the owner (scheduled agents, delegated
// runs, FrIDE threads), one card each, answered one by one. The answer
// goes back to the run that asked.

import { post } from '../app/api.js';
import { resource } from '../app/resources.js';
import { h, mount, reconcile } from '../lib/dom.js';
import { errorMessage } from '../lib/errors.js';
import { relTime } from '../lib/format.js';
import { pushButton } from './push.js';

/** @import { AppQuestion, AppQuestions } from '../../types/api.js' */

const questions = () => resource('/api/app/questions');

/**
 * A card for an open ask: its source, the short question, the controls
 * that answer it (quick answers first) and its details, collapsed. done runs once it is answered.
 * @param {AppQuestion} q
 * @param {() => void} done
 */
export function askCard(q, done) {
  const status = h('p.ask-status', { role: 'status' });
  // A fieldset, so that disabling it disables every control in it.
  const controls = h('fieldset.ask-controls');
  /** @param {string} answer */
  const answer = async (answer) => {
    controls.disabled = true;
    status.textContent = 'Sending…';
    try {
      await post(`/api/app/questions/${encodeURIComponent(q.id)}`, { answer });
      status.textContent = 'Answered.';
      done();
    } catch (e) {
      status.textContent = errorMessage(e);
      controls.disabled = false;
    }
  };
  if (q.kind === 'approval') {
    mount(controls,
      h('button.primary', { type: 'button', onclick: () => answer('approve') }, 'Approve'),
      h('button.ghost', { type: 'button', onclick: () => answer('deny') }, 'Deny'));
  } else {
    const free = h('textarea.field', { rows: 2, placeholder: 'Your answer', 'aria-label': 'Answer' });
    const form = h('form.free', { onsubmit: (/** @type {Event} */ e) => { e.preventDefault(); if (free.value.trim()) answer(free.value); } },
      free, h('button.primary', { type: 'submit' }, 'Answer'));
    // With quick answers, writing one of its own is the exception: collapsed.
    mount(controls, q.options.length
      ? [h('div.options', q.options.map((o) => h('button.option', { type: 'button', onclick: () => answer(o) }, o))),
          h('details.ask-other', h('summary', 'Other answer'), form)]
      : form);
  }
  // The question is short (the bridge holds it to two sentences); what
  // else the run said stays collapsed. context is details before it had
  // its own field.
  const details = q.details ?? q.context;
  return h(`article.card.ask.kind-${q.kind}`,
    h('header.ask-head', h('span.chip', q.source), q.risk ? h(`span.chip.risk-${q.risk}`, q.risk) : null,
      h('time.when', { datetime: q.asked }, relTime(q.asked))),
    h('p.ask-text', q.text),
    details ? h('details.ask-context', h('summary', 'Details'), h('p', details)) : null,
    controls, status);
}

/**
 * A settled ask, one line.
 * @param {AppQuestion} q
 */
function settledRow(q) {
  return h('li.settled', h('span.chip', q.source), h('span.settled-text', q.text),
    h(`span.pill.st-${q.status}`, q.answer ? `${q.status}: ${q.answer}` : q.status));
}

/**
 * The Questions tab in root; returns the function that leaves it.
 * @param {HTMLElement} root
 */
export function questionsView(root) {
  const open = h('div.cards');
  const settled = h('ul.settled-list');
  const r = questions();
  const unfollow = r.follow((/** @type {AppQuestions} */ q) => {
    reconcile(open, q.open, (x) => x.id, (x) => askCard(x, () => r.refresh()));
    if (!q.open.length) mount(open, h('div.card.empty', h('p', 'Nothing waits for you.'), h('p.muted', 'Questions from scheduled agents, FrIDE and other runs land here.')));
    reconcile(settled, q.answered, (x) => `${x.id}|${x.status}`, settledRow);
  }, 5000);
  mount(root, h('section.view.questions', h('header.view-head', h('h1.view-title', 'Questions'), pushButton()),
    h('div.scroll', open, h('details.settled-box', h('summary', 'Answered'), settled))));
  return unfollow;
}

/**
 * The open questions on the live pane, which also keeps the tab's badge.
 * @param {(n: number) => void} badge
 */
export function liveQuestions(badge) {
  const el = h('section.live-block', h('h3', 'Waiting for you'));
  const list = h('ul.live-list');
  el.append(list);
  questions().follow((/** @type {AppQuestions} */ q) => {
    badge(q.open.length);
    mount(list, q.open.length
      ? q.open.slice(0, 5).map((x) => h('li', h('a', { href: '#questions' }, h('span.chip', x.source), ' ', x.text)))
      : h('li.muted', 'No open questions'));
  }, 15000);
  return el;
}
