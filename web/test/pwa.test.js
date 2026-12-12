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
import { chatView } from '../assets/pwa/chat.js';
import { notepinView } from '../assets/pwa/notepin.js';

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
      { id: 'fride:7', kind: 'fride', source: 'FrIDE #7', text: '<b>Which branch?</b>', options: [], status: 'pending', asked },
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
  assert.match(cards[0].textContent, /Two are red/, 'the context is there');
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
    audioMinutes: 5, maxAudioMinutes: 1440, updateReady: false, updatesAllowed: true,
  };
  /** @type {[string, string][]} */
  const acts = [];
  const app = {
    state: () => JSON.stringify(state),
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
  assert.equal(button('Install update').hidden, true, 'no update, no Install update');
  assert.equal(button('Allow app updates').hidden, true);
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

  state.updateReady = true;
  state.updatesAllowed = false;
  state.status = 'New version available';
  t.mock.timers.tick(1500);
  assert.equal(button('Install update').hidden, false, 'the next read shows a ready update');
  assert.equal(button('Allow app updates').hidden, false);
  assert.match(root.textContent, /New version available/);
  button('Install update').click();
  assert.deepEqual(acts.shift(), ['install', '']);

  const plain = h('div');
  notepinView(plain, null);
  assert.match(plain.textContent, /Fridolin Android app/, 'in a browser it says where the NotePin is');
});
