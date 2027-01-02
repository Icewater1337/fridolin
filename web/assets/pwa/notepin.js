// The NotePin tab, only inside the Fridolin Android app (docs/APP.md): the
// NotePin's status, its sync and audio settings, voice mode, always listening
// (the wake word "Hey Frido", ListenService.kt) and the log, in
// the web app's theme (only its tokens, so a theme picked in Settings shows
// at once); app updates are in Settings (settings.js). The app does the work:
// this tab reads its state and asks it to act through window.FridolinNotePin
// (plaud-android, NotePin.kt), and reads the state again every POLL_MS while
// it is shown.

import { h, mount } from '../lib/dom.js';

/**
 * What NotePinBridge.state() answers.
 * @typedef {object} NotePinState
 * @property {string} status
 * @property {string} log
 * @property {boolean} fridolin whether the build talks to Fridolin (voice mode, audio)
 * @property {boolean} voice
 * @property {boolean} speakLocked
 * @property {boolean} [listen] always listening (apps from before it leave these out)
 * @property {boolean} [listenSensitive]
 * @property {boolean} [listenHeadset]
 * @property {boolean} [listenConversation] (apps from before conversations leave it out)
 * @property {string} mode smart, interval or instant
 * @property {number} seconds
 * @property {number} minSeconds
 * @property {number} maxSeconds
 * @property {number} smartMinutes
 * @property {number} voiceMinutes
 * @property {number} audioMinutes
 * @property {number} maxAudioMinutes
 */

/** @typedef {{state(): string, updates(): string, act(name: string, value: string): void}} NotePinApp */

export const POLL_MS = 1500;

/** The app's NotePin interface: null in a browser, and in an app from before this tab. */
export function notePinApp() {
  return /** @type {NotePinApp | null} */ ((/** @type {any} */ (globalThis)).FridolinNotePin || null);
}

/**
 * The NotePin tab in root; returns the function that leaves it.
 * @param {HTMLElement} root
 * @param {NotePinApp | null} [app]
 */
export function notepinView(root, app = notePinApp()) {
  /** @returns {NotePinState | null} */
  const read = () => { try { return app && JSON.parse(app.state()); } catch { return null; } };
  const first = read();
  const head = h('header.view-head', h('h1.view-title', 'NotePin'), h('span.view-sub', 'Recordings from your Plaud NotePin, synced in the background.'));
  if (!app || !first) {
    mount(root, h('section.view', head, h('div.scroll', h('p.empty', 'The NotePin is reached from the Fridolin Android app.'))));
    return () => {};
  }
  /** @param {string} name @param {string | number | boolean} [value] */
  const act = (name, value = '') => app.act(name, String(value));
  act('permissions'); // Nearby devices and notifications, as the native screen asked on opening

  /** @param {string} label @param {string} name @param {boolean} primary */
  const button = (label, name, primary = false) => h(primary ? 'button.primary' : 'button.ghost', { type: 'button', onclick: () => act(name) }, label);
  /** @param {string} label @param {(on: boolean) => void} change */
  const check = (label, change) => {
    const box = h('input', { type: 'checkbox', onchange: () => change(box.checked) });
    return { box, row: h('label.np-check', box, h('span', label)) };
  };
  /** @param {string} label @param {string} name */
  const number = (label, name) => {
    const input = h('input.field', { type: 'number', inputmode: 'numeric', 'aria-label': label });
    // Saved when it is left or entered, as the native field did; act saves before it returns, so the read shows the value the app kept.
    input.addEventListener('change', () => { if (input.value.trim()) act(name, Math.trunc(Number(input.value))); refresh(true); });
    return input;
  };

  const status = h('p.plain.np-status', { role: 'status' });
  const voice = check('Voice mode: recordings go to Fridolin\'s voice brain, answers are read aloud', (on) => { act('voice', on); refresh(); });
  const ask = button('Ask Fridolin', 'ask', true);
  const locked = check('Speak answers while the phone is locked', (on) => act('speakLocked', on));
  const listen = check('Always listening: say \u201cHey Frido\u201d, and what you say next goes to Fridolin', (on) => { act('listen', on); refresh(); });
  const sensitive = check('More sensitive: hears \u201cHey Frido\u201d more readily, and more that was not', (on) => act('listenSensitive', on));
  const headset = check('Use a connected Bluetooth headset\'s microphone', (on) => act('listenHeadset', on));
  const conversation = check('Conversation: answers are spoken as they are written, it listens on for a follow-up, and talking over an answer stops it', (on) => act('listenConversation', on));
  const modes = [
    ['smart', `Smart (default): checks in every ${first.smartMinutes} min, and when you open the app, plug in or unlock the phone`],
    ['interval', 'Every N seconds, and when you open the app'],
    ['instant', 'Instant: stays connected, recordings arrive seconds after they stop (uses more pin battery)'],
  ].map(([mode, label]) => {
    const radio = h('input', { type: 'radio', name: 'np-mode', value: mode, onchange: () => { act('mode', mode); refresh(); } });
    return { mode, radio, row: h('label.np-check', radio, h('span', label)) };
  });
  const seconds = number('Seconds', 'seconds');
  seconds.placeholder = `Seconds (${first.minSeconds}–${first.maxSeconds})`;
  const audio = number('Minutes', 'audioMinutes');
  audio.placeholder = `Minutes (1–${first.maxAudioMinutes})`;
  const log = h('pre.log');

  mount(root, h('section.view.notepin', head, h('div.scroll', h('div.cards',
    h('div.card', h('h2.side-head', 'Status'), status),
    first.fridolin ? h('div.card', h('h2.side-head', 'Voice mode'), voice.row, ask, locked.row) : null,
    // The same words as the native screen's (PlaudActivity.LISTEN_NOTE).
    first.fridolin && first.listen !== undefined ? h('div.card', h('h2.side-head', 'Always listening'), listen.row, sensitive.row, headset.row,
      first.listenConversation !== undefined ? conversation.row : null,
      h('p.muted.np-note', 'Nothing leaves the phone before the wake word: it is heard on the phone, offline. ' +
        'After a short tone, say what you want; a pause of a second and a half ends it (at most five minutes), ' +
        'with a second tone. Fridolin answers it as a question and the phone reads the answer aloud. ' +
        'Listening keeps the microphone open: it costs some battery, and with a Bluetooth headset the headset is ' +
        'in call mode (on classic Bluetooth, music plays in call quality meanwhile). After a reboot, open the app to resume.' +
        (first.listenConversation !== undefined ? ' In a conversation, what you say streams to ElevenLabs through Fridolin\'s account while you speak; ' +
          'it ends after eight seconds without a follow-up, on \u201cstop\u201d or \u201ctsch\u00fcss\u201d, or with End in the notification. ' +
          'A yes or no to an approval still needs \u201cHey Frido\u201d first.' : ''))) : null,
    h('div.card', h('h2.side-head', 'Sync with the NotePin'),
      h('div', { role: 'radiogroup', 'aria-label': 'Sync with the NotePin' }, modes.map((m) => m.row)), seconds,
      h('p.muted.np-note', 'A connected NotePin cannot sleep, so instant runs its battery down fast. ' +
        'Smart and every N seconds connect only to fetch, then let it sleep: a recording can wait on the pin until the ' +
        `next check-in. With voice mode on, they check in at least every ${first.voiceMinutes} min; ` +
        'Fetch now (here and in the notification) gets a question off the pin at once.'),
      button('Fetch from NotePin now', 'fetch', true)),
    first.fridolin ? h('div.card', h('h2.side-head', 'Send the audio too, for recordings longer than (minutes)'), audio,
      h('p.muted.np-note', 'Shorter recordings send the transcript only. If the audio cannot be sent, the transcript still arrives and says so.')) : null,
    h('div.card.np-buttons', h('h2.side-head', 'Phone and pin'),
      button('Pair NotePin', 'pair'),
      button('Allow running in background', 'background'),
      button('Share log', 'shareLog'),
      button('Unpair (give back to Plaud app)', 'unpair')),
    h('div.card', h('h2.side-head', 'Log'), log)))));

  /** Shows the app's state; a field being typed in keeps its text unless force. */
  const refresh = (force = false) => {
    const s = read();
    if (!s) return;
    status.textContent = s.status;
    log.textContent = s.log;
    voice.box.checked = s.voice;
    ask.hidden = locked.row.hidden = !s.voice;
    locked.box.checked = s.speakLocked;
    listen.box.checked = !!s.listen;
    sensitive.row.hidden = headset.row.hidden = conversation.row.hidden = !s.listen;
    conversation.box.checked = !!s.listenConversation;
    sensitive.box.checked = !!s.listenSensitive;
    headset.box.checked = !!s.listenHeadset;
    for (const m of modes) m.radio.checked = m.mode === s.mode;
    seconds.hidden = s.mode !== 'interval';
    const typing = /** @type {Element | null} */ (document.activeElement);
    if (force || typing !== seconds) seconds.value = String(s.seconds);
    if (force || typing !== audio) audio.value = String(s.audioMinutes);
  };
  refresh(true);
  const timer = setInterval(refresh, POLL_MS);
  return () => clearInterval(timer);
}
