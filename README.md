# px

px is a small HTTP(S) proxy and CLI for AI agents doing security testing. It
forwards traffic without breaking streams (SSE, HTTP/2, WebSockets) or changing
it, records everything per target, and answers history queries in output short
enough for an agent's context. It also mirrors the JS and HTML it sees into a
git-versioned folder.

![Chrome browses a test app through px with the label chrome; in a terminal, Claude lists the same history and reads the assistant's streamed reply out of it](docs/images/hero.webp)

- **Streams pass through untouched:** SSE, chunked bodies, HTTP/2 and
  WebSockets reach the browser as they arrive.
- **One store per target,** shared by Chrome and every agent. Each client
  sends a label, so you can tell `chrome` from `claude`.
- **Output sized for a context window:** 20 rows, bodies cut at 2,000
  characters, at most 10,000 characters a command, and every cut names the flag
  that prints the rest.
- **A mirror of the JS and HTML** the browser loaded, formatted, in a git repo
  that keeps every version.

## What an agent sees

Everything below is real px output from one session: Chrome, with the
extension and the label `chrome`, uses Acme Billing, a test app served on
`*.acme.local`, while Claude works from the same history with the label
`claude`. Data goes to stdout; notes such as `px: instance acme` go to stderr
(dimmed in the images).

### Join an instance and send through it

```console
$ px ps
NAME  STATE  PORT  PID  REQUESTS  STORE  MIRROR  DROPPED  LAST
acme  running  8088  31375  8  266.8K  4  0  12:30:21
$ px hosts
px: instance acme
4  12:30:21  app.acme.local
2  12:30:21  cdn.acme.local
2  12:30:21  telemetry.acme.local
$ eval "$(px env --label claude)" && curl -s https://app.acme.local:4443/api/v1/me
px: instance acme
{"id":"usr_8Kd2","account":1042,"name":"Dana Reyes","email":"dana@acme.test","role":"member","org":"acme-billing","mfa":false}
```

### Find requests, then read only the part you need

```console
$ px ls --not-host 'telemetry\..*'
px: instance acme
px: 6 shown
7  12:30:21  chrome  GET 200  http  355  6ms  app.acme.local:4443/api/v1/invoices?account=1042
5  12:30:21  chrome  GET 101  ws  0  pending  app.acme.local:4443/api/v1/live
4  12:30:21  chrome  GET 200  http  126  5ms  app.acme.local:4443/api/v1/me
3  12:30:21  chrome  GET 200  http  672  10ms  cdn.acme.local:4443/assets/vendor.8a1d77c2.js
2  12:30:21  chrome  GET 200  http  2.6K  7ms  cdn.acme.local:4443/assets/app.js?v=4f9c2e1b
1  12:30:21  chrome  GET 200  http  3.9K  7ms  app.acme.local:4443/
$ px show 1 --resp --head
px: instance acme
HTTP/2 200
Content-Length: 3927
Content-Security-Policy: default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline' https://cdn.acme.local:4443; connect-src 'self' wss: https://telemetry.acme.local:4443
Content-Type: text/html; charset=utf-8
Date: Sat, 12 Dec 2026 15:30:21 GMT
Set-Cookie: session=s.eyJ1aWQiOjEwNDIsIm9yZyI6ImFjbWUtYmlsbGluZyJ9.Qm9fK2; Domain=acme.local; Path=/; Secure; HttpOnly; SameSite=Lax
X-Frame-Options: DENY
$ px show 4 --header 'set-cookie'
px: instance acme
Set-Cookie: csrf=b1c9e04f7a2d; Path=/; Secure; SameSite=Strict
```

### Read a streamed AI reply

![px ls --sse finds the chat request; px show --sse-text lists the JSON paths in the stream; --sse-path choices.delta.content joins the reply](docs/images/sse.webp)

Without `--sse-path`, `--sse-text` lists the paths instead of guessing. Here
`choices.delta.reasoning` holds the model's reasoning, which a guess could
have passed off as the reply.

### Catch the request a click causes

Note the newest id before asking for the click, since the click may land
before the next command:

```console
$ px ls --ids --limit 1
px: instance acme
px: 1 shown (newest first). More: --before-id 10
10
$ px ls --after-id 10 --follow 20s
px: instance acme
11  12:31:00  chrome  POST 200  sse  3.6K  2.2s  app.acme.local:4443/api/v1/assistant/chat
12  12:31:02  chrome  POST 204  http  0  5ms  telemetry.acme.local:4443/v1/metrics
px: 2 shown
```

### Replay with one change

![px curl 7 --config turns Chrome's invoices request into a curl config with a cookie jar; replaying it with account=1043 returns another customer's invoices](docs/images/replay.webp)

`px curl` copies Chrome's headers and cookies, and the replay goes through px
with the agent's own label, so it lands in the history next to the original.
Changing `account=1042` to `1043` returned another customer's invoices: the
API trusts the query, not the session.

### Every cut names its flag

```console
$ px show 21 --body --max 240
px: instance acme
{"account":1042,"rows":[{"day":"2026-11-01","seat":"usr_8000","events":40,"region":"us-east-1"},{"day":"2026-11-02","seat":"usr_8007","events":53,"region":"us-east-1"},{"day":"2026-11-03","seat":"usr_800e","events":66,"region":"us-east-1"},…+65,305 chars: --max 65545
$ px body 21 | jq '.rows | length'
px: instance acme
900
$ px show 5 --ws --max 520
px: instance acme
1  <  +0.000s  text  54  {"server":"live-3","session":"ws_7Kx2","type":"hello"}
2  >  +0.003s  text  57  {"op":"subscribe","topics":["invoices.1042","assistant"]}
3  <  +0.003s  text  60  {"topics":["invoices.1042","assistant"],"type":"subscribed"}
4  <  +0.701s  text  93  {"account":1042,"amount_cents":45600,"id":"INV-2207","status":"due","type":"invoice.updated"}
5  <  +4.702s  text  33  {"t":1797089426313,"type":"ping"}
6  >  +4.703s  text  31  {"op":"pong","t":1797089426313}
7  <  +8.703s  text  33  {"t":179708…+1,999 chars: --max 2519
```

`px body` prints a whole body, uncut, for a pipe or a file.

### The mirror keeps every version

The app shipped a new build mid-session. Chrome reloaded the page, and the
mirror committed the new `app.js` next to the old one:

![px static ls lists the mirrored files; git log shows two versions of app.js; the diff shows the new build adds an /admin/impersonate route](docs/images/mirror.webp)

```console
$ px static info cdn.acme.local_4443/assets/app.js
px: instance acme
px: mirror: ~/.px/instances/acme/static
file: cdn.acme.local_4443/assets/app.js
url: https://cdn.acme.local:4443/assets/app.js?v=9b70d3aa
request: 14  sha256 de881f39404627d3cd259e940eff48653cd58de1da9570097225e370a3479ba3
versions (newest first; git show COMMIT:cdn.acme.local_4443/assets/app.js):
  b253a60  #14  2026-12-12 12:31:42
  a796fea  #2  2026-12-12 12:30:26
loaded by (label, Sec-Fetch-Dest, Referer; newest request):
  chrome  script  origin https://app.acme.local:4443  #14
loads (mirrored files whose requests had this URL as Referer):
  none
```

## Install

```sh
git clone https://github.com/vitorfhc/px && cd px
go install ./cmd/px          # needs Go 1.27; puts px in $(go env GOPATH)/bin
```

Keep `$(go env GOPATH)/bin` on your PATH, and keep the clone: each Chrome
profile loads the extension from its `extension/` folder.

## Quick start

```sh
px start acme                                   # one instance per target
eval "$(px env --label me)" && curl https://acme.com/
px ls                                           # history, newest first
px show 1 --resp --head                         # one request, narrowed
```

Every client sends a label as its proxy username, so you can tell traffic
apart. Without one, px answers 407 and curl prints
`CONNECT tunnel failed, response 407`. `px env` without `--label` picks a
random name like `brave_otter`, as the extension does for each Chrome profile.

`px --help` lists every command; `px CMD --help` gives flags and examples.

## The Chrome extension

The extension sends one Chrome profile's traffic through one px instance, with
a label.

<img src="docs/images/popup.webp" alt="The px extension's popup: label chrome, port 8088, switched on, naming the px instance acme that answers on 127.0.0.1:8088; the toolbar badge shows ON" width="560">

1. Open `chrome://extensions`, turn on Developer mode, click **Load unpacked**
   and pick the `extension/` folder of your clone.
2. In its popup, set the port `px ps` shows and, if you like, a label (each
   profile starts with a random one like `brave_otter`). Check that "px is on"
   is ticked (it is by default). The popup names the instance answering on
   that port, and the badge shows `ON`.

By default a stopped px makes pages fail, so nothing goes around px unseen.
Tick "Browse directly while px isn't running" to browse directly instead: the
badge shows `DOWN` until px answers again, which the extension notices at the
next page load or within 30 seconds.

One profile serves one target. Disable Caido's extension in a px profile, since
both set Chrome's proxy. A new label applies only after quitting Chrome (⌘Q) or
opening `chrome://restart`, because Chrome caches proxy credentials.

## The agent skill

`skills/px/SKILL.md` teaches an agent px's workflows: reading one part of a
request, an AI chat's streamed reply, the request a click causes, replays with
curl, and the mirror. Link it into your agent's skills folder, for Claude Code
`ln -s "$PWD/skills/px" ~/.claude/skills/px`. Without it, `px --help` is enough.

## The mirror

Each instance writes the JS it sees, and the HTML a browser loads as a page,
formatted, into `~/.px/instances/NAME/static/` (`--mirror DIR` moves it). The
folder reads like the URLs (`app.acme.com/assets/main.js`), and its README.md
states the few naming rules. It is a git repo: every version is a commit, so
`git log -p -- FILE` shows how a script changed. `px static ls` lists the files
and `px static info FILE` the requests and pages behind one. `--no-mirror`
turns it off.

## Trusting the CA

px signs certificates with its own CA, created on first use. `px ca` prints
its path and two ways to trust it, without running either:

- **In the keychain**, with the `security add-trusted-cert …` command it
  prints. It asks for your password and makes every app on this Mac trust px.
  `px ca` also prints the command that removes it again.
- **For a dedicated Chrome only**, with the SPKI hash it prints:
  `open -na 'Google Chrome' --args --user-data-dir=DIR --ignore-certificate-errors-spki-list=HASH`,
  then Load unpacked inside it. The flag works only together with
  `--user-data-dir`.

## Day to day

- After a reboot or `px stop`, pages in that profile fail with a proxy error
  until `px start NAME`. `px ps` lists names, ports and store sizes.
- Free space: `px ps` shows store sizes; `px stop NAME`,
  `px prune -i NAME --before 7d`, then `px start NAME`.
- Delete a target: `px stop NAME`, then remove `~/.px/instances/NAME` and any
  `--mirror` folder.
- Uninstall: stop each instance, run the removal command `px ca` prints,
  delete `~/.px` and the binary, and remove the extension in each profile,
  which also clears its proxy setting.
