// Notifications: subscribes this browser to the bridge's empty Web Push
// (docs/APP.md, "Notifications"), which the service worker turns into
// "Fridolin needs you": a question or an alert waits.

import { get, post } from '../app/api.js';
import { h } from '../lib/dom.js';
import { errorMessage } from '../lib/errors.js';
import { inAndroidApp } from './model.js';

/**
 * The bytes of a base64url string, as PushManager.subscribe takes a key.
 * @param {string} s
 */
export function keyBytes(s) {
  const b = atob(s.replace(/-/g, '+').replace(/_/g, '/') + '='.repeat((4 - (s.length % 4)) % 4));
  return Uint8Array.from(b, (c) => c.charCodeAt(0));
}

/**
 * Asks for permission, subscribes and hands the subscription to the
 * bridge. Resolves with what to tell the person; rejects with why not.
 * @returns {Promise<string>}
 */
async function enablePush() {
  if (!('serviceWorker' in navigator) || !('PushManager' in window)) {
    throw new Error('This browser has no Web Push here (on an iPhone: add the app to the home screen first; it needs HTTPS)');
  }
  if (await Notification.requestPermission() !== 'granted') throw new Error('Notifications are blocked for this app');
  const reg = await navigator.serviceWorker.ready;
  const { public_key: key } = await get('/api/app/push');
  const sub = await reg.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: keyBytes(key) });
  await post('/api/app/push', sub.toJSON());
  return '🔔 Notifications on';
}

/**
 * The button that turns notifications on, and then says so or why not.
 * None inside the Android app: a WebView has no Web Push, and the app
 * notifies itself.
 */
export function pushButton() {
  if (inAndroidApp()) return null;
  const btn = h('button.push-btn', { type: 'button' }, '🔔 Notify me of questions and alerts');
  btn.addEventListener('click', async () => {
    btn.disabled = true;
    try {
      btn.textContent = await enablePush();
    } catch (e) {
      btn.textContent = errorMessage(e);
      btn.disabled = false;
    }
  });
  return btn;
}
