// pwa-boot.js watches the app's boot: the app never stays on its boot
// screen. It reloads once, then says why with a reload button.

import { test } from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { installDom } from './fake-dom.js';

const source = fs.readFileSync(new URL('../assets/pwa-boot.js', import.meta.url), 'utf8');

function boot(t, { retried = false } = {}) {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const document = installDom();
  const app = document.createElement('div');
  app.id = 'app';
  app.className = 'boot';
  document.body.append(app);
  const storage = new Map(retried ? [['fridolinAppRetried', '1']] : []);
  const sessionStorage = { getItem: (k) => storage.get(k) ?? null, setItem: (k, v) => storage.set(k, v), removeItem: (k) => storage.delete(k) };
  const location = { reloads: 0, reload() { this.reloads += 1; } };
  const listeners = [];
  const window = { addEventListener: (type, fn) => listeners.push([type, fn]) };
  vm.runInNewContext(source, { window, document, sessionStorage, location, setTimeout });
  const fire = (type, props = {}) => listeners.forEach(([ty, fn]) => { if (ty === type) fn({ type, target: window, ...props }); });
  const error = () => app.querySelector('.boot-error')?.textContent ?? '';
  return { app, storage, location, fire, error };
}

test('a boot that never ends reloads the app once', (t) => {
  const { location, storage, error } = boot(t);
  t.mock.timers.tick(14000);
  assert.equal(location.reloads, 0);
  t.mock.timers.tick(2000);
  assert.equal(location.reloads, 1);
  assert.equal(storage.get('fridolinAppRetried'), '1');
  assert.equal(error(), '');
});

test('after the reload it says why and offers a reload button', (t) => {
  const { app, location, fire, error } = boot(t, { retried: true });
  fire('error', { target: { tagName: 'SCRIPT' } });
  assert.equal(location.reloads, 0);
  assert.match(error(), /did not start: a part of it did not load/);
  app.querySelector('button').click();
  assert.equal(location.reloads, 1);
});

test('a module that throws ends the boot', (t) => {
  const { fire, error } = boot(t, { retried: true });
  fire('error', { error: new TypeError('navigator.serviceWorker is undefined') });
  assert.match(error(), /serviceWorker is undefined/);
});

test('a promise nobody catches ends the boot', (t) => {
  const { fire, error } = boot(t, { retried: true });
  fire('unhandledrejection', { reason: new Error('no network') });
  assert.match(error(), /no network/);
});

test('nothing happens once the app started', (t) => {
  const { app, location, storage, fire, error } = boot(t, { retried: true });
  app.classList.remove('boot');
  fire('error', { error: new Error('later') });
  t.mock.timers.tick(20000);
  assert.equal(location.reloads, 0);
  assert.equal(error(), '');
  assert.equal(storage.has('fridolinAppRetried'), false, 'a later failure may reload again');
});
