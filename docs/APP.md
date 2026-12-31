# The Fridolin app

An installable web app (PWA) for the owner's daily chat with the personal
brain, the scheduled agents' runs and the questions runs ask. It will in
time replace WhatsApp for that chat. On Android it comes as the Fridolin
app, which Plaud Sync became ([The Android app](#the-android-app)).
Issues #985, #989. This page is the design; what v1 does is marked.

## Where it runs

The bridge serves the app at `/app/` next to the dashboard: plain
HTML/CSS/JS embedded from `web/app/` and `web/assets/pwa/`, under the
dashboard's CSP (no inline script, Trusted Types with no policy), with the
dashboard's element builder (`lib/dom.js`) and Markdown renderer
(`components/markdown.js`). No second server, no build step, no new
dependency.

- **Reach.** The core's tailnet address
  (`https://fridolin-core.<tailnet>.ts.net/app/`). A service worker,
  installing and the microphone all need a secure context, so the app
  needs HTTPS on in the tailnet (Tailscale's certificate, which the core
  already fetches) or `localhost`. Over plain `http://` on the tailnet it
  still works as a page, without install, offline shell or voice.
- **Sign-in.** The dashboard's session: `fridolin open --tailnet` (or
  `!dashboard` in WhatsApp) gives a one-time link, which the app trades
  for a 30-day session cookie plus its binding in `localStorage`. The app
  calls the same `/api/` with the same guard (token or session, Host and
  Origin checks). Nothing new is exposed to the tailnet that the dashboard
  does not already expose there.
- **Install.** `web/app/manifest.webmanifest` (scope `/app/`, standalone,
  dark theme colours, SVG and PNG icons) and `web/app/sw.js` (scope
  `/app/`), which caches the app's shell so it opens offline and shows
  "not connected", and handles push.

## Opening it

Sign the browser in as for the dashboard (`!dashboard` in WhatsApp, or
`fridolin open --tailnet`), then open `/app/` on the same address; the
app shares the dashboard's session. `/app/#login=CODE` signs in directly
with a code. On a phone, "Add to home screen" installs it; "Notify me of
questions" in the side panel (wide screens) turns on push.

The app never stays on its "Fridolin" boot screen: `assets/pwa-boot.js`,
a classic script that runs before the modules, watches the boot. A module
that fails to load or throws, a promise nobody catches, or 15 seconds
without the shell or the sign-in form reloads the app once in that tab,
and then shows why with a Reload button; an error `boot()` throws itself
ends on the sign-in form with the reason.

## The API it talks to

Polling with ETags, as the dashboard does (`writeJSONIfChanged` answers
304 while nothing changed); a websocket is not needed for one owner, and
polling survives the phone sleeping and Tailscale reconnecting. All under
`/api/app/`:

| Route | v1 | What |
| --- | --- | --- |
| `GET /api/app/chat?limit=` | yes | The owner's DM with the DM brain: the history lines of that chat (`Brain.Backlog`), each brain reply also as the Markdown tree `internal/wiki` renders (tables, code, lists; never HTML), whether a run is going, and the approvals and questions pending in that chat. |
| `POST /api/app/chat` | yes | `{text}`: the owner writes in the DM. It goes through `handleInbound` like a WhatsApp DM (commands, routing, OTP guard, debouncer), as the owner's first allowed number, `Source: app`. |
| `POST /api/app/voice` | yes | The recording's bytes (`audio/webm`, `audio/mp4`, `audio/ogg`): saved into the media inbox like a WhatsApp voice note and handed in as its `Media`, so the brain transcribes it with its transcription skill, the same path a voice note takes. |
| `POST /api/app/attach` | yes | `multipart/form-data`: an optional `text` caption and up to 10 `file` parts (pictures from the gallery or camera, screenshots, any file). Each is saved into the media folder's incoming folder as a WhatsApp attachment is (name sanitized, no path survives; held to `max_media_mb`, 413 over it; the whole request to 1 GiB), then the message goes through `handleInbound` like a DM with `Media` set, so the brain gets the files as `files` paths. Nothing is handed over unless every file was saved; file contents are never logged. Same sign-in, header and Host/Origin checks as the chat. |
| `GET /api/app/media/{name}` | yes | A file of the chat by its bare name in the DM brain's inbox (or still in the incoming folder); nothing else is reachable. Pictures (png, jpg, gif, webp, never SVG) are served inline for the chat's thumbnails, anything else only as a download, never sniffed. |
| `GET /api/app/questions` | yes | The questions inbox (below). |
| `POST /api/app/questions/{id}` | yes | `{answer}`: answers a question or decides an approval; the answer goes back to the run that asked. |
| `GET /api/schedules`, `…/{brain}/{name}/runs`, `…/runs/{run}/log` | existing | The Runs tab. |
| `GET /api/app/updates?limit=` | yes | The Updates tab (below): the newest updates (100 by default, 500 at most), newest first, and how many are unread. |
| `POST /api/app/updates/read` | yes | `{upto}`: every update up to that id is read. |
| `GET /api/app/push`, `POST /api/app/push` | yes | The VAPID public key; stores the browser's push subscription. |

**Same conversation as WhatsApp.** A brain run is `claude -p` with a prompt
rebuilt from the brain's `conversation-history.jsonl`, keyed by chat. The
app writes into the owner's DM chat (`ownerChat`), so WhatsApp and the app
are one conversation and one history. The reply is delivered as today,
through the outbox to WhatsApp, and recorded in history once delivered; the
app shows it from there. While WhatsApp stays the fallback, replies to what
was typed in the app also reach WhatsApp. Taking the app off WhatsApp
(`AnswerOnly`, recording the reply in history without the outbox) is the
step that comes when WhatsApp is retired for this chat.

## Questions

There is a store already: `ask_user` and `request_approval` write each ask
to bridge.db's `approvals` table (`store.Approval`, kind `question` or
`approval`), with the run's thread, brain, options and state, and a waiting
tool call or a late-answer path behind it (`App.decide`). The app reads
that table and answers through `decide`, the same function a WhatsApp poll
vote or a typed answer goes through, so the answer reaches the run exactly
as it would from WhatsApp.

**Routing rule.** An ask whose thread is the owner's DM (`Thread` is a
WhatsApp chat) belongs to the conversation: the chat tab shows it inline,
with buttons. An ask from anywhere else (a scheduled agent's
`schedule:<agent>`, a delegated run, an errand, housekeeping, a FrIDE
thread) is a run's question: it goes to the Questions tab, not into the
chat. Each card names its source (agent, brain, FrIDE thread), the
question, its details, quick buttons for its options or approve/deny, and
a free-text answer.

| Source | v1 | Answer routed through |
| --- | --- | --- |
| `ask_user` / `request_approval` from any run that is not the DM (scheduled agents, delegated runs) | yes | `decide`: the waiting call, or a late answer handed to the brain |
| FrIDE threads waiting for a reply (`fride_status: needs_reply`) | yes | the brain that handed the work over, as the owner's message quoting the question (below) |
| Errands' `ask_owner` | later | `answerErrand` |
| Housekeeping's and the disk watch's asks, owner approvals (`!approve` items) | later | their own decide functions |

**Answers to FrIDE.** An answer to a FrIDE thread's question goes to the
brain that handed the work over, not to FrIDE: it arrives in the owner's
DM as their message with the question quoted, just as a reply in WhatsApp
does. FrIDE works in its workspace on one machine and cannot update or
restart the core, build the app or reach another machine; the brain does
such a step itself and passes the rest on with `fride_reply`. The answer
is kept with the thread's news (kind `answer`, on the FrIDE page), and the
card is gone until FrIDE says more. A thread whose news goes to another
chat than the owner's DM gets the answer directly.

**Mirroring.** While the app is new, run questions still go to WhatsApp as
they do today, and the app shows them too; an answer in either place
settles the ask once (`decide` refuses a second). A setting to stop
mirroring comes once the app has push; the owner decides its default.

## Updates

What runs and the bridge tell the owner without being asked goes to the
**Updates** tab (#1062), not into the chat: the chat is the direct
back-and-forth only. Each update names its source (the scheduled agent,
`FrIDE #N`, the node agent session, the brain, housekeeping), when it
came, its text, and links: the Runs tab for a scheduled agent, and the
pull requests and issues its text names. The tab's badge counts the
unread ones; opening the tab reads them. They are kept in bridge.db's
`updates` table, the newest 500.

| What | Where it goes |
| --- | --- |
| A brain's reply to what the owner wrote (WhatsApp DM, the app's chat, Plaud voice) | the chat, as before |
| Questions and approvals waiting for the owner (`ask_user`, `request_approval`, FrIDE's questions, node agents' questions and approval polls, errands' drafts and notices, a `/send` that asks for a one-time code) | the chat or the Questions tab, as before; answers route back as before |
| A scheduled agent's report | Updates |
| A scheduled agent's failure | Updates, as an alert |
| FrIDE's news about a thread (started, merged, "done", queued, moved) | Updates |
| FrIDE's failures, a FrIDE node without its Claude login | Updates, as an alert |
| A node agent session's end | Updates (as an alert when it failed) |
| What a brain's run sends the owner's chat through `/send` (progress notes, "closed 3 FrIDE threads") | Updates; as an alert with `"alert": true` ("icebase offline") |
| A disk that runs full or has room again, and what a cleanup deleted | Updates (as an alert while it runs full) |
| Housekeeping's summary and stop results | Updates (as an alert when something is left it cannot fix) |
| A brain's calendar that stopped working, files replaced on the core's host | Updates, as an alert |
| What a script sends through `/send` (scripts token or none), anything for a group or another person | WhatsApp, as before |

Nothing in Updates is pushed: only a question or an approval is
(below). While no browser
subscribed to the app's pushes (`core/app-push.json` has none, as in the
Android app, which has no Web Push), an alert also goes to WhatsApp, so
that a failure is never heard of nowhere.

**The switch.** brain.json's `notifications` decides per brain: `app`
(the default, also when unset) or `whatsapp`, which sends it all to the
owner's WhatsApp chat as before. The bridge's own news follows the brain
that takes the owner's DMs. Only news for the owner's own direct chat is
rerouted; a brain whose news goes to a group is not affected.

**What runs see.** An update a brain's work produced is still recorded in
that brain's history, marked `"update": true`, so its next run knows what
the owner was told (as "…, shown in the app's Updates, not in the
chat"); the app's chat leaves such lines out. A scheduled run's message
says its report goes to the owner's Updates tab.

## Notifications

**Web Push** (RFC 8030) with VAPID keys kept in the data dir, and no
payload. The core sends an empty push to the browser's push service (FCM
for Chrome on Android, Apple's for an installed iPhone app, Mozilla's for
Firefox) when a run asks something or waits for an approval, and for nothing else
(not for Updates, alerts included); the service worker then shows
"Fridolin needs you · A question is waiting." and opens the Questions
tab, which loads everything over the tailnet.

Why this, and not ntfy or FCM directly:

- **It works with Tailscale off.** The push services are on the internet;
  the core reaches them outbound and the phone gets the push without the
  tailnet. Only opening the question needs the tailnet. No relay of our own
  is needed.
- **Nothing private leaves.** An empty push carries no text, so neither
  Google nor Apple sees a question. ntfy (self-hosted or ntfy.sh) and FCM
  data messages carry their text unless we add our own encryption.
- **No extra app or account.** ntfy needs its app on the phone and a server
  or topic; FCM needs a Firebase project. Web Push needs neither and works
  on iPhone (16.4+, installed to the home screen).
- **Standard library only.** VAPID is an ES256 JWT (`crypto/ecdsa`); with
  no payload there is no message encryption to write.

ntfy stays the fallback if Web Push proves unreliable on a device (e.g.
battery savers killing the browser), as a second notifier behind the same
"a question arrived" hook.

## Look

"Midnight": near-black navy background, violet-to-pink gradient accents,
rounded cards, one type scale. Its tokens are its own (`web/assets/pwa.css`)
so the dashboard's theme is untouched. Bottom tabs on a phone; on a wide
screen three panes: conversations (just the DM in v1) on the left, the chat
in the middle, live context (runs going now, open questions) on the right.

## Themes

The **Settings** tab picks one of four themes; the choice is kept in the
browser's (or the Android WebView's) `localStorage` (`fridolin.theme`) and
applied before the first paint (`assets/pwa-boot.js`, `pwa/themes.js`).
Each theme only sets tokens in `pwa.css`.

- **Midnight**: the dark theme above, unchanged (default).
- **Light**: the same layout, white and soft lavender.
- **Fridolin**: dark, from the logo's fox (`web/favicon.svg` draws `docs/logo.webp`): deep teal, orange `#ef7d2d`, cream `#fff3e6`.
- **Fox**: light and techy: off-white `#eeece8`, black text and 2 px borders, orange `#f57c1f` as accent, cyan `#2ec4e6` for what is live (online dot, send button, focus). Cyan is not used for text, which it would not contrast with on off-white; links use a darker cyan.

The Android app's own native screens (connect, offline, NotePin) stay Midnight.

## Attachments

The chat's 📎 button sends pictures and files (a screenshot pasted into the box too); chosen files show as chips until sent, and sent pictures appear as thumbnails (fetched signed in, as blobs). In the Android app the button opens Android's chooser with gallery, files and **camera** (`onShowFileChooser`, a picture taken lands in the app's cache and is uploaded from there). The Android share sheet lists **Fridolin** for pictures and files (one or many): `MainActivity` posts them to `/api/app/attach` with the web app's session (`Attach.kt`), caption from the shared text, and reports the result in a toast.

## The Android app

Plaud Sync (`plaud-android/`) is the Fridolin Android app (#989): one app
for the web app and the NotePin. It is Plaud Sync updated in place: the
package (`local.plaudsync`), the signing key and the app's storage stay,
so a phone takes it through the app's own updates ([docs/PLAUD.md,
Updates](PLAUD.md#updates)) with its pairing and settings.

- **The web app inside.** `MainActivity`, still the launcher entry, shows
  `/app/` full-screen in a WebView, edge to edge. A Trusted Web Activity
  would need Digital Asset Links on a public origin and Chrome; the core is
  on the tailnet. The app learns the core's address from the sign-in link
  `!dashboard` sends (`https://<core>/#login=CODE`), shared to the app or
  pasted on its first screen, and opens `/app/#login=CODE` there: the same
  session sign-in as in a browser. A link shared later from another
  address asks before moving the app. Links off that address open in the
  browser; the microphone goes to that address only, after Android's own
  permission prompt. Offline, the service worker's copy shows, and
  without one a page that says to turn Tailscale on.
- **NotePin tab.** The app adds `FridolinAndroid/<version>` to its user
  agent, and the web app then drops the Web Push button. Since app 0.17 the
  app also gives the page `window.FridolinNotePin` (`NotePinBridge`,
  `NotePin.kt`), and the web app shows a **NotePin** tab of its own
  (`#notepin`, `web/assets/pwa/notepin.js`): the NotePin's status, sync
  and audio settings, voice mode, Ask Fridolin, always listening (the wake
  word "Hey Frido", docs/PLAUD.md), pairing and the log, in
  the theme chosen in Settings (only its tokens, so a theme picked there
  shows at once), with the tab bar staying. The
  tab reads the app's state every 1.5 seconds while it is shown and asks
  the app to act; the interface answers only while the WebView shows the
  core's own address. The native NotePin screen (`PlaudActivity`, the
  former Plaud Sync screen, in Midnight) stays for the offline and connect
  pages, which have no web app, and for an app before 0.17, where the tab
  is a `fridolin-app://plaud` link the app catches. In a browser the web
  app is as before.
- **App updates in Settings.** Since 0.17 the app's version and its
  update are in the web app's Settings (**App updates**, `#settings/updates`,
  from `FridolinNotePin.updates()`): the version, the build waiting, how
  its install goes, **Allow app updates** and **Install update**. A
  banner in the page's theme says when a build waits and opens that
  section. Only inside the app, and only in a build that talks to
  Fridolin; the native banner shows only on the native pages.
- **Questions notify natively.** A WebView has no Web Push. The app asks
  `GET /api/app/questions` every 15 minutes (an inexact alarm, which Doze
  may stretch) with the web app's session (its cookie and the binding the
  web app keeps in `localStorage`), over the tailnet, and notifies each
  open ask once; the tap opens the Questions tab. The question's text is
  hidden on the lock screen. With Tailscale off nothing arrives until it
  is on again. This is the app's only alerting notification: the
  NotePin's ongoing one (which Android requires while it syncs) is
  minimised and silent, and a sync or a disconnect only changes its text.
- **Look.** Midnight in the native screens (`Midnight.kt`): the same
  colours, rounded cards and gradient buttons; the web app's icon as an
  adaptive icon and the Android 12 splash.

## Not in v1

Home, spending and calendar dashboards; the Plaud recording list; any
conversation beyond the personal DM; errand and housekeeping questions in
the inbox; the switch that stops mirroring questions to WhatsApp.
