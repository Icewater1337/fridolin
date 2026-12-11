// The Settings tab: the theme, and the notifications switch.

import { h, mount } from '../lib/dom.js';
import { pushButton } from './push.js';
import { THEMES, applyTheme, savedTheme } from './themes.js';

/**
 * The Settings tab in root; returns the function that leaves it.
 * @param {HTMLElement} root
 */
export function settingsView(root) {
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
  mount(root, h('section.view.settings', h('header.view-head', h('h1.view-title', 'Settings')),
    h('div.scroll', h('div.cards',
      h('div.card', h('h2.side-head', 'Theme'), h('div.themes', { role: 'radiogroup', 'aria-label': 'Theme' }, options)),
      push && h('div.card', h('h2.side-head', 'Notifications'), push)))));
  return () => {};
}
