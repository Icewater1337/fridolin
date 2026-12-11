// A sign-in link handed to the running app (docs/APP.md): a changed fragment
// redeems its code, and a used code falls back to the session the app holds.

import { test } from 'node:test';
import assert from 'node:assert/strict';
import { installDom } from './fake-dom.js';
import { serve, settle, noConsoleErrors } from './serve.js';
import { h } from '../assets/lib/dom.js';

test('a link shared after the app started signs in; a used code still tries the session first', async (t) => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'] });
  await settle(1); // node's one-time MockTimers warning, before the console watch starts
  const document = installDom();
  Object.assign(document, { addEventListener() {} });
  noConsoleErrors(t);
  const root = h('div', { id: 'app' });
  document.body.append(root);
  const listeners = [];
  const location = { hash: '', pathname: '/app/' };
  Object.assign(globalThis, {
    location,
    window: { addEventListener: (type, fn) => listeners.push([type, fn]), history: { replaceState: (_s, _t, url) => { location.hash = url.slice(url.indexOf('#')); } } },
    localStorage: { getItem: () => null, setItem() {}, removeItem() {} },
    requestAnimationFrame: (fn) => setTimeout(fn, 0),
  });
  t.after(() => { for (const k of ['location', 'window', 'localStorage', 'requestAnimationFrame']) delete globalThis[k]; });
  let session = false;
  let codeOk = true;
  const calls = serve(t, (path) => {
    if (path === '/api/login') return codeOk ? (session = true, { binding: 'b' }) : { status: 401, body: { error: 'login code used' } };
    if (!session) return { status: 401, body: { error: 'unauthorized' } };
    if (path === '/api/app/questions') return { open: [], answered: [] };
    return path.startsWith('/api/app/chat') ? { lines: [], asks: [] } : { agents: [] };
  });
  const link = async (hash) => {
    location.hash = hash;
    for (const [type, fn] of listeners) if (type === 'hashchange') await fn();
    await settle();
  };
  await import('../assets/pwa/main.js');
  await settle();
  assert.ok(root.querySelector('form.connect'), 'signed out: the form');

  await link('#login=abc');
  assert.deepEqual(calls.filter((c) => c.path === '/api/login').at(-1).body, { code: 'abc' });
  assert.ok(root.querySelector('div.app'), 'the shared link signs in without a reload');
  assert.equal(location.hash, '#chat');

  // The activity was recreated: the same, used code arrives again, the session still holds.
  codeOk = false;
  await link('#login=abc');
  assert.ok(root.querySelector('div.app'), 'a used code keeps the live session');
  assert.equal(root.querySelector('form.connect'), null);

  // The session is gone as well: the form names the code's error.
  session = false;
  await link('#login=abc');
  assert.match(root.querySelector('form.connect').textContent, /login code used/);
});
