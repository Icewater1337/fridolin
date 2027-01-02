// The Fridolin app (docs/APP.md): its pure helpers, and the Questions
// tab against a stubbed bridge.

import { test } from 'node:test';
import assert from 'node:assert/strict';
import { installDom } from './fake-dom.js';
import { serve, settle, noConsoleErrors } from './serve.js';
import { h } from '../assets/lib/dom.js';
import { runTone, runLinks, tabOf, recordingType, inAndroidApp, PLAUD_LINK, TABS, NOTEPIN } from '../assets/pwa/model.js';
import { keyBytes, pushButton } from '../assets/pwa/push.js';
import { THEMES, themeId, DEFAULT_THEME } from '../assets/pwa/themes.js';
import { questionsView } from '../assets/pwa/questions.js';
import { updatesView } from '../assets/pwa/updates.js';
import { chatView } from '../assets/pwa/chat.js';
import { notepinView } from '../assets/pwa/notepin.js';
import { settingsView, updateBanner, UPDATES_HASH } from '../assets/pwa/settings.js';

test('a run status reads as a word and a colour', () => {
  assert.deepEqual(runTone('ok'), { label: 'ok', tone: 'ok' });
  assert.deepEqual(runTone('nothing'), { label: 'nothing to do', tone: 'ok' });
  assert.equal(runTone('interrupted').tone, 'failed');
  assert.equal(runTone('running').tone, 'running');
  assert.deepEqual(runTone('gated'), { label: 'gated', tone: 'quiet' });
  assert.equal(runTone('').label, 'unknown');
});

test('a run links the pull requests, issues and FrIDE threads it names, each once', () => {
  const text = 'Opened https://github.com/acme/api/pull/12 for https://github.com/acme/api/issues/7; FrIDE #3 asks. Again https://github.com/acme/api/pull/12 and FrIDE #3.';
  assert.deepEqual(runLinks(text), [
    { label: 'acme/api PR #12', href: 'https://github.com/acme/api/pull/12' },
    { label: 'acme/api #7', href: 'https://github.com/acme/api/issues/7' },
    { label: 'FrIDE #3', href: '' },
  ]);
  assert.deepEqual(runLinks(undefined), []);
  assert.deepEqual(runLinks('http://github.com/acme/api/pull/1 javascript:alert(1)'), [], 'only https GitHub links');
});

test('the address names a tab, chat by default', () => {
  assert.equal(tabOf('#runs'), 'runs');
  assert.equal(tabOf('#notepin'), 'chat', 'NotePin only where the page shows it');
  assert.equal(tabOf('#notepin', [...TABS, NOTEPIN]), 'notepin');
  assert.equal(tabOf('#/questions'), 'questions');
  assert.equal(tabOf('#login=abc'), 'chat');
  assert.equal(tabOf(''), 'chat');
});

test('the Android app is known by its user agent, and gets no Web Push button', () => {
  const android = 'Mozilla/5.0 (Linux; Android 15; wv) AppleWebKit/537.36 Chrome/140.0 Mobile Safari/537.36 FridolinAndroid/0.15';
  assert.equal(inAndroidApp(android), true);
  assert.equal(inAndroidApp('Mozilla/5.0 (Linux; Android 15) Chrome/140.0 Mobile Safari/537.36'), false);
  assert.equal(inAndroidApp(''), false);
  assert.equal(PLAUD_LINK, 'fridolin-app://plaud', 'MainActivity.kt catches this link');
  installDom();
  const ua = Object.getOwnPropertyDescriptor(globalThis, 'navigator');
  Object.defineProperty(globalThis, 'navigator', { value: { userAgent: android }, configurable: true });
  try {
    assert.equal(pushButton(), null);
  } finally {
    if (ua) Object.defineProperty(globalThis, 'navigator', ua); else delete (/** @type {any} */ (globalThis)).navigator;
  }
});

test('a recording is made in the first type the browser can and the bridge takes', () => {
  assert.equal(recordingType((t) => t === 'audio/mp4'), 'audio/mp4', 'Safari');
  assert.equal(recordingType(() => true), 'audio/webm;codecs=opus');
  assert.equal(recordingType(() => false), '');
});

test('the push key is the bytes of its base64url', () => {
  assert.deepEqual([...keyBytes('_-8')], [255, 239]);
  assert.equal(keyBytes('BAAA').length, 3);
});

test('the Questions tab shows each open ask with its controls, and sends the answer back', async (t) => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'] });
  installDom();
  noConsoleErrors(t);
  const asked = '2026-12-09T09:00:00Z';
  const bridge = {
    open: [
      { id: 'q1', kind: 'question', source: 'scheduled agent fix-bugs', text: 'Which repo first?', context: 'Two are red.', options: ['api', 'web'], status: 'pending', asked },
      { id: 'a1', kind: 'approval', source: 'scheduled agent fix-bugs', text: 'Close issue 4', options: [], risk: 'irreversible', status: 'pending', asked },
      { id: 'fride:7', kind: 'fride', source: 'FrIDE #7', text: '<b>Which branch?</b>', details: 'The long report.', context: 'The long report.', options: [], status: 'pending', asked },
    ],
    answered: [{ id: 'q0', kind: 'question', source: 'brain main', text: 'Tea?', options: [], status: 'answered', answer: 'yes', asked }],
  };
  const calls = serve(t, (path, init) => {
    if (init.method === 'POST') return { status: 'answered' };
    if (path === '/api/app/questions') return bridge;
    return {};
  });
  const root = h('div');
  document.body.append(root);
  const stop = questionsView(root);
  t.after(stop);
  await settle();

  const cards = root.querySelectorAll('article.ask');
  assert.equal(cards.length, 3);
  assert.match(cards[0].textContent, /scheduled agent fix-bugs/);
  assert.match(cards[0].textContent, /Two are red/, 'the context of an older bridge is there');
  for (const c of [cards[0], cards[2]]) {
    const d = c.querySelector('details.ask-context');
    assert.ok(d && !d.open, 'the details are there, collapsed');
  }
  assert.equal(cards[2].querySelectorAll('details.ask-context').length, 1, 'details and context show once');
  const other = cards[0].querySelector('details.ask-other');
  assert.ok(other && !other.open && other.querySelector('textarea'), 'with quick answers, a free one is collapsed');
  assert.equal(cards[2].querySelectorAll('details.ask-other').length, 0, 'without them it is the answer');
  assert.match(cards[2].textContent, /<b>Which branch\?<\/b>/, 'text stays text');
  const label = (el, l) => el.querySelectorAll('button').find((b) => b.textContent === l);
  assert.ok(label(cards[1], 'Approve') && label(cards[1], 'Deny'), 'an approval has Approve and Deny');
  assert.equal(cards[1].querySelectorAll('textarea').length, 0, 'and no free text');
  assert.match(root.textContent, /answered: yes/);

  label(cards[0], 'web').click();
  await settle();
  const post = calls.find((c) => c.method === 'POST');
  assert.equal(post.path, '/api/app/questions/q1');
  assert.deepEqual(post.body, { answer: 'web' });

  label(cards[1], 'Deny').click();
  await settle();
  assert.deepEqual(calls.filter((c) => c.method === 'POST').at(-1), { ...calls.filter((c) => c.method === 'POST').at(-1), path: '/api/app/questions/a1', body: { answer: 'deny' } });
});

test('the Updates tab lists what nobody asked for, newest first, links it, and marks it read', async (t) => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'] });
  installDom();
  noConsoleErrors(t);
  const at = '2026-12-09T09:00:00Z';
  let bridge = {
    unread: 2,
    items: [
      { id: 2, kind: 'fride', source: 'FrIDE #7', brain: 'core', text: 'Done: https://github.com/you/fridolin/pull/12', link: '', alert: false, read: false, at },
      { id: 1, kind: 'agent', source: 'fix-bugs', brain: 'core', text: '<b>failed</b>', link: '#runs', alert: true, read: false, at },
    ],
  };
  const calls = serve(t, (path, init) => {
    if (init.method === 'POST') {
      bridge = { unread: 0, items: bridge.items.map((x) => ({ ...x, read: true })) };
      return { status: 'read' };
    }
    if (path.startsWith('/api/app/updates')) return bridge;
    if (path === '/api/app/questions') return { open: [{ id: 'q1', kind: 'question', source: 'brain main', text: 'Tea?', options: [], status: 'pending', asked: at }], answered: [] };
    return {};
  });
  const root = h('div');
  document.body.append(root);
  const stop = updatesView(root);
  t.after(stop);
  await settle();

  const cards = root.querySelectorAll('article.update');
  assert.equal(cards.length, 2);
  assert.match(cards[0].textContent, /FrIDE #7/);
  assert.ok(cards[0].querySelectorAll('a').some((a) => a.getAttribute('href') === 'https://github.com/you/fridolin/pull/12'), 'the PR is linked');
  assert.ok(cards[1].classList.contains('alert'), 'an alert stands out');
  assert.ok(cards[1].querySelectorAll('a').some((a) => a.getAttribute('href') === '#runs'), 'a run links to Runs');
  assert.match(cards[1].textContent, /<b>failed<\/b>/, 'text stays text');
  const read = calls.find((c) => c.method === 'POST');
  assert.equal(read.path, '/api/app/updates/read');
  assert.deepEqual(read.body, { upto: 2 });
  assert.match(root.textContent, /questions? waits? for you/, 'a push opens this tab, so waiting questions are named');
});

test('after a 401 the app shows one sign-in form, its polls wait behind it, and signing in brings the shell back', async (t) => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'] });
  const document = installDom();
  Object.assign(document, { addEventListener() {} });
  noConsoleErrors(t);
  const root = h('div', { id: 'app' });
  document.body.append(root);
  const listeners = [];
  Object.assign(globalThis, {
    location: { hash: '#questions', pathname: '/app/' },
    window: { addEventListener: (type, fn) => listeners.push([type, fn]), history: { replaceState() {} } },
    localStorage: { getItem: () => null, setItem() {}, removeItem() {} },
  });
  t.after(() => { for (const k of ['location', 'window', 'localStorage']) delete globalThis[k]; });
  let signedIn = true;
  const calls = serve(t, (path) => {
    if (path === '/api/login') { signedIn = true; return { binding: 'b' }; }
    if (!signedIn) return { status: 401, body: { error: 'unauthorized' } };
    if (path === '/api/app/questions') return { open: [], answered: [] };
    if (path.startsWith('/api/app/updates')) return { items: [], unread: 0 };
    return path.startsWith('/api/app/chat') ? { lines: [] } : { agents: [] };
  });
  await import('../assets/pwa/main.js');
  await settle();
  assert.ok(root.querySelector('div.app'), 'the shell is up');

  signedIn = false;
  t.mock.timers.tick(30000);
  await settle();
  const form = root.querySelector('form.connect');
  assert.ok(form, 'a 401 shows the sign-in form');
  const input = form.querySelector('input');
  input.value = 'tok';
  const asked = calls.length;
  t.mock.timers.tick(60000);
  await settle();
  assert.equal(calls.length, asked, 'the polls wait behind the form');
  assert.equal(root.querySelector('form.connect'), form, 'and nothing mounts it again');
  assert.equal(input.value, 'tok', 'so the typed token stays');

  form.dispatchEvent(new Event('submit', { cancelable: true }));
  await settle();
  assert.deepEqual(calls[asked].body, { token: 'tok' });
  assert.ok(root.querySelector('div.app'), 'signing in brings the shell back');
  assert.equal(root.querySelector('form.connect'), null);
  assert.ok(calls.slice(asked + 1).some((c) => c.method === 'GET'), 'and its polls go on');
});

test('themes: unknown saved values fall back, and every theme has its tokens in pwa.css', async () => {
  const { readFileSync } = await import('node:fs');
  const css = readFileSync(new URL('../assets/pwa.css', import.meta.url), 'utf8');
  assert.equal(themeId('fox'), 'fox');
  assert.equal(themeId('nope'), DEFAULT_THEME);
  assert.equal(themeId(null), DEFAULT_THEME);
  assert.deepEqual(THEMES.map((t) => t.id), ['midnight', 'light', 'fridolin', 'fox']);
  for (const t of THEMES.filter((x) => x.id !== DEFAULT_THEME)) assert.ok(css.includes(`html[data-pwa-theme="${t.id}"] {`), t.id);
  assert.equal(tabOf('#settings'), 'settings');
});

test('the chat sends only the files and text it took: what is added during an upload stays, a failed upload gives its files back, and more than 10 files are not sent', async (t) => {
  installDom();
  noConsoleErrors(t);
  Object.assign(globalThis, { requestAnimationFrame: (fn) => setTimeout(fn, 0) });
  t.after(() => { delete globalThis.requestAnimationFrame; });
  /** @type {((answer: any) => void)[]} */
  const uploads = [];
  const calls = serve(t, (path) => {
    if (path === '/api/app/attach') return new Promise((r) => uploads.push(r));
    return { lines: [], asks: [] };
  });
  const root = h('div');
  document.body.append(root);
  t.after(chatView(root));
  await settle();
  const picker = root.querySelector('input');
  const text = root.querySelector('textarea');
  const form = root.querySelector('form');
  const pick = (...names) => {
    // @ts-expect-error a plain array stands in for the picker's FileList: chat.js only spreads it
    picker.files = names.map((n) => new File(['x'], n));
    picker.dispatchEvent(new Event('change'));
  };
  const chips = () => root.querySelectorAll('div.attach-chip').map((c) => c.querySelector('span').textContent);
  const sendForm = () => form.dispatchEvent(new Event('submit', { cancelable: true }));

  pick('video.mp4');
  text.value = 'look';
  sendForm();
  await settle();
  assert.deepEqual(chips(), [], 'the files sent leave the composer');
  pick('later.png');
  text.value = 'typed meanwhile';
  uploads.shift()({ status: 202, body: { status: 'sent' } });
  await settle();
  const sent = calls.filter((c) => c.path === '/api/app/attach');
  assert.equal(sent.length, 1);
  assert.deepEqual(sent[0].body.getAll('file').map((f) => f.name), ['video.mp4']);
  assert.deepEqual(chips(), ['later.png'], 'a file picked during the upload stays');
  assert.equal(text.value, 'typed meanwhile', 'so does text typed during it');

  sendForm();
  await settle();
  pick('third.pdf');
  uploads.shift()({ status: 413, body: { error: 'the upload is too large' } });
  await settle();
  assert.deepEqual(chips(), ['later.png', 'third.pdf'], 'a failed upload puts its files back in front');
  assert.equal(text.value, 'typed meanwhile');
  assert.match(root.textContent, /the upload is too large/);

  pick(...Array.from({ length: 9 }, (_, i) => `p${i}.jpg`));
  sendForm();
  await settle();
  assert.equal(calls.filter((c) => c.path === '/api/app/attach').length, 2, '11 files are not sent');
  assert.equal(chips().length, 11, 'and stay in the composer');
  assert.match(root.textContent, /At most 10 files in one message: remove 1/);
});

test('the NotePin tab shows the app\'s state and asks the app to act, and says where it is without the app', async (t) => {
  t.mock.timers.enable({ apis: ['setInterval'] });
  installDom();
  noConsoleErrors(t);
  const state = {
    status: 'Connected\nNotePin battery: 80%', log: 'newest\nolder', fridolin: true, voice: false, speakLocked: false,
    mode: 'smart', seconds: 1800, minSeconds: 30, maxSeconds: 14400, smartMinutes: 10, voiceMinutes: 2,
    audioMinutes: 5, maxAudioMinutes: 1440,
  };
  /** @type {[string, string][]} */
  const acts = [];
  const app = {
    state: () => JSON.stringify(state),
    updates: () => 'null',
    act: (/** @type {string} */ name, /** @type {string} */ value) => {
      acts.push([name, value]);
      if (name === 'voice') state.voice = value === 'true';
      if (name === 'mode') state.mode = value;
    },
  };
  const root = h('div');
  document.body.append(root);
  t.after(notepinView(root, app));
  const button = (/** @type {string} */ l) => root.querySelectorAll('button').find((b) => b.textContent === l);

  assert.deepEqual(acts.shift(), ['permissions', ''], 'opening it asks for Nearby devices, as the native screen did');
  assert.match(root.querySelector('p.np-status').textContent, /NotePin battery: 80%/);
  assert.equal(root.querySelector('pre.log').textContent, 'newest\nolder');
  assert.equal(button('Install update'), undefined, 'app updates are in Settings');
  assert.equal(button('Allow app updates'), undefined);
  assert.equal(button('Ask Fridolin').hidden, true, 'Ask only with voice mode on');
  const seconds = root.querySelector('input[type=number]');
  assert.equal(seconds.hidden, true, 'seconds only for every N seconds');

  button('Pair NotePin').click();
  button('Fetch from NotePin now').click();
  button('Unpair (give back to Plaud app)').click();
  assert.deepEqual(acts.splice(0), [['pair', ''], ['fetch', ''], ['unpair', '']]);

  const voice = root.querySelector('input[type=checkbox]');
  voice.checked = true;
  voice.dispatchEvent(new Event('change'));
  assert.deepEqual(acts.shift(), ['voice', 'true']);
  assert.equal(button('Ask Fridolin').hidden, false, 'voice mode on shows Ask at once');

  const interval = root.querySelectorAll('input[type=radio]').find((r) => r.value === 'interval');
  interval.checked = true;
  interval.dispatchEvent(new Event('change'));
  assert.deepEqual(acts.shift(), ['mode', 'interval']);
  assert.equal(seconds.hidden, false);
  assert.equal(seconds.value, '1800');
  seconds.value = '45';
  seconds.dispatchEvent(new Event('change'));
  assert.deepEqual(acts.shift(), ['seconds', '45']);

  state.status = 'Connected\nNotePin battery: 75%';
  t.mock.timers.tick(1500);
  assert.match(root.querySelector('p.np-status').textContent, /75%/, 'the next read shows the new state');

  const plain = h('div');
  notepinView(plain, null);
  assert.match(plain.textContent, /Fridolin Android app/, 'in a browser it says where the NotePin is');
});

test('the NotePin tab turns always listening on and off, its options shown only while it is on, and leaves it out for an app from before it', async (t) => {
  t.mock.timers.enable({ apis: ['setInterval'] });
  installDom();
  noConsoleErrors(t);
  const base = { status: 'Connected', log: '', fridolin: true, voice: false, speakLocked: false, mode: 'smart', seconds: 60,
    minSeconds: 30, maxSeconds: 600, smartMinutes: 10, voiceMinutes: 2, audioMinutes: 5, maxAudioMinutes: 60 };
  const state = { ...base, listen: false, listenSensitive: false, listenHeadset: true, listenConversation: true };
  /** @type {[string, string][]} */
  const acts = [];
  const app = {
    state: () => JSON.stringify(state),
    updates: () => 'null',
    act: (/** @type {string} */ name, /** @type {string} */ value) => {
      acts.push([name, value]);
      if (name === 'listen') state.listen = value === 'true';
    },
  };
  const root = h('div');
  document.body.append(root);
  t.after(notepinView(root, app));
  const box = (/** @type {RegExp} */ label) => root.querySelectorAll('label.np-check').find((l) => label.test(l.textContent));
  const listen = box(/^Always listening/);
  assert.ok(listen, 'the card is there');
  assert.equal(box(/^More sensitive/).hidden, true, 'its options only while it is on');
  const input = listen.querySelector('input');
  input.checked = true;
  input.dispatchEvent(new Event('change'));
  assert.deepEqual(acts.filter(([n]) => n.startsWith('listen')), [['listen', 'true']]);
  assert.equal(box(/^More sensitive/).hidden, false);
  assert.equal(box(/headset/).querySelector('input').checked, true);
  const conversation = box(/^Conversation/);
  assert.equal(conversation.querySelector('input').checked, true);
  conversation.querySelector('input').checked = false;
  conversation.querySelector('input').dispatchEvent(new Event('change'));
  assert.deepEqual(acts.at(-1), ['listenConversation', 'false']);
  assert.match(root.textContent, /needs \u201cHey Frido\u201d first/);

  const old = h('div');
  document.body.append(old);
  t.after(notepinView(old, { ...app, state: () => JSON.stringify(base) }));
  assert.doesNotMatch(old.textContent, /Always listening/, 'an app without it shows no card');
});

test('a theme picked in Settings recolors the open NotePin tab at once: the page changes its theme, and pwa.css colours only through the theme tokens', async (t) => {
  t.mock.timers.enable({ apis: ['setInterval'] });
  installDom();
  noConsoleErrors(t);
  const app = {
    state: () => JSON.stringify({ status: 'Connected', log: '', fridolin: true, voice: true, speakLocked: false, mode: 'smart',
      seconds: 60, minSeconds: 30, maxSeconds: 600, smartMinutes: 10, voiceMinutes: 2, audioMinutes: 5, maxAudioMinutes: 60 }),
    updates: () => 'null',
    act: () => {},
  };
  const pin = h('div');
  const settings = h('div');
  document.body.append(pin, settings);
  t.after(notepinView(pin, app));
  t.after(settingsView(settings, app));
  const view = pin.firstChild;
  for (const id of ['fox', 'light', 'fridolin', 'midnight']) {
    settings.querySelectorAll('button.theme-opt').find((b) => b.dataset.theme === id).click();
    assert.equal(document.documentElement.getAttribute('data-pwa-theme'), id, `${id} is on the page at once`);
  }
  assert.equal(pin.firstChild, view, 'the tab is not built again: the page\'s tokens recolor it');
  assert.ok(pin.querySelector('section.notepin'));

  const { readFileSync } = await import('node:fs');
  const css = readFileSync(new URL('../assets/pwa.css', import.meta.url), 'utf8').replace(/\/\*[\s\S]*?\*\//g, '');
  const colour = /#[0-9a-f]{3,8}\b|\b(?:rgba?|hsla?)\(/i;
  for (const [, selector, body] of css.matchAll(/([^{}]+)\{([^{}]*)\}/g)) {
    if (selector.includes('data-pwa-theme')) continue; // a theme's own tokens and touches
    for (const decl of body.split(';')) {
      if (selector.trim() === ':root' && decl.trim().startsWith('--')) continue; // Midnight's tokens
      assert.doesNotMatch(decl, colour, `${selector.trim()} { ${decl.trim()} } names a colour instead of a theme token`);
    }
  }
});

test('Settings shows the app\'s version and update inside the Android app, not in a browser, and the update banner opens it', (t) => {
  t.mock.timers.enable({ apis: ['setInterval'] });
  installDom();
  noConsoleErrors(t);
  const u = { fridolin: true, version: '0.17', build: 24, available: 0, status: '', allowed: false };
  /** @type {string[]} */
  const acts = [];
  const app = { state: () => 'null', updates: () => JSON.stringify(u), act: (/** @type {string} */ name) => { acts.push(name); } };
  const root = h('div');
  document.body.append(root);
  t.after(settingsView(root, app));
  const button = (/** @type {string} */ l) => root.querySelectorAll('button').find((b) => b.textContent === l);
  const card = root.querySelector('#updates');
  assert.ok(card, 'an App updates section inside the app');
  assert.match(card.textContent, /This app: 0\.17 \(build 24\)/);
  assert.match(card.textContent, /No new version waiting/);
  assert.equal(button('Install update').hidden, true);
  button('Allow app updates').click();
  assert.deepEqual(acts.splice(0), ['allowUpdates']);

  const banner = updateBanner(app);
  assert.equal(banner.hidden, true, 'no banner without an update');
  assert.equal(banner.getAttribute('href'), UPDATES_HASH, 'the banner opens Settings at its updates');

  Object.assign(u, { available: 25, allowed: true, status: 'Update to 25: ready, tap Install update' });
  t.mock.timers.tick(1500);
  assert.match(card.textContent, /New version available: build 25/);
  assert.match(card.textContent, /ready, tap Install update/);
  assert.equal(button('Allow app updates').hidden, true);
  button('Install update').click();
  assert.deepEqual(acts.splice(0), ['install']);
  t.mock.timers.tick(15000);
  assert.equal(banner.hidden, false, 'the banner shows the update');

  const browser = h('div');
  settingsView(browser, null);
  assert.equal(browser.querySelector('#updates'), null, 'no App updates in a browser');
  assert.doesNotMatch(browser.textContent, /App updates/);
  assert.equal(updateBanner(null), null);
  const noFridolin = h('div');
  settingsView(noFridolin, { ...app, updates: () => JSON.stringify({ ...u, fridolin: false }) });
  assert.equal(noFridolin.querySelector('#updates'), null, 'nor in a build without Fridolin, which gets no updates');
});
