# px

px is a small HTTP(S) proxy and CLI for AI agents doing security testing. It
forwards traffic without breaking streams (SSE, HTTP/2, WebSockets) or changing
it, records everything per target, and answers history queries in output short
enough for an agent's context. It also mirrors the JS and HTML it sees into a
git-versioned folder.

![Chrome browses a test app through px with the label chrome; in a terminal, Claude lists the same history and reads the assistant's streamed reply out of it](docs/images/hero.webp)

- **Streams pass through untouched:** SSE, chunked bodies, HTTP/2 and
  WebSockets reach the browser as they arrive.
- **One px on 127.0.0.1:8090, one store per target,** shared by Chrome and
  every agent. Each client sends its target and a label, so you can tell
  `chrome` from `claude`, or one test account from another.
- **Output sized for a context window:** 20 rows, bodies cut at 2,000
  characters, at most 10,000 characters a command, and every cut names the flag
  that prints the rest.
- **A mirror of the JS and HTML** the browser loaded, formatted, in a git repo
  that keeps every version.

## How it works

![Four clients send target:label credentials to one px on 127.0.0.1:8090: two Chrome profiles as acme:alice and acme:bob, an agent shell as acme:claude, and a test run as globex:ci. px opens its own TLS to each site and records acme's traffic in ~/.px/targets/acme (px.db, bodies, static mirror) and globex's in ~/.px/targets/globex; agents read a target's history with the px CLI](docs/images/arch.webp)

One px listens on `127.0.0.1:8090` for every client. Each client sends a
target and a label as its proxy credentials. The target picks the folder the
traffic goes to, `~/.px/targets/NAME`, which holds the SQLite store, the
bodies and the mirror; the label tags each request with who sent it, so two
test accounts, or Chrome and an agent, stay apart within one target. Agents
read that history with the px CLI, in output sized for a context window.

![One request through px: Chrome sends CONNECT with Proxy-Authorization acme:alice; px answers 200, or 407 with the fix; TLS with a certificate px makes for the host; px writes row 11 as pending, forwards the request unchanged over its own TLS, passes each response chunk on as it arrives while copying it to tmp/11.part, and when the exchange ends records status, size and timing, stores the body once by SHA-256 and commits JS and page HTML to the mirror; an agent then reads the reply with px show 11 --sse-text](docs/images/flow.webp)

For HTTPS, px answers the browser with a certificate it makes for the host,
signed by its own CA, and opens its own TLS to the real site. It writes a
request's row before forwarding it, passes each response chunk on the moment
it arrives while copying it to disk, and records the rest when the exchange
ends: status, size and timing, the body once by SHA-256, and for JS and page
HTML a formatted copy committed to the mirror. Nothing is changed in transit,
so SSE, HTTP/2 and WebSockets behave as they do without px.

## What an agent sees

Everything below is real px output from one session: Chrome, with the
extension, target `acme` and label `chrome`, uses Acme Billing, a test app
served on `*.acme.local`, while Claude works from the same history with the
label `claude`. Data goes to stdout; notes such as `px: target acme` go to
stderr (dimmed in the images).

### Join a target and send through it

```console
$ px ps
px running on 127.0.0.1:8090, pid 74724
TARGET  REQUESTS  STORE  MIRROR  DROPPED  LAST
acme  8  -  4  0  16:49:18
px: store sizes: px ps --size (looks at every file: slow on a big store)
$ px hosts
px: target acme
4  16:49:18  app.acme.local
2  16:49:18  cdn.acme.local
2  16:49:18  telemetry.acme.local
$ eval "$(px env -t acme --label claude)" && curl -s https://app.acme.local:4443/api/v1/me
px: target acme
{"id":"usr_8Kd2","account":1042,"name":"Dana Reyes","email":"dana@acme.test","role":"member","org":"acme-billing","mfa":false}
```

### Find requests, then read only the part you need

```console
$ px ls --not-host 'telemetry\..*'
px: target acme
px: 6 shown
6  16:49:18  chrome  GET 200  http  355  7ms  app.acme.local:4443/api/v1/invoices?account=1042
5  16:49:18  chrome  GET 101  ws  0  pending  app.acme.local:4443/api/v1/live
4  16:49:18  chrome  GET 200  http  126  6ms  app.acme.local:4443/api/v1/me
3  16:49:18  chrome  GET 200  http  2.6K  7ms  cdn.acme.local:4443/assets/app.js?v=4f9c2e1b
2  16:49:18  chrome  GET 200  http  672  11ms  cdn.acme.local:4443/assets/vendor.8a1d77c2.js
1  16:49:18  chrome  GET 200  http  3.9K  8ms  app.acme.local:4443/
$ px show 1 --resp --head
px: target acme
HTTP/2 200
Content-Length: 3927
Content-Security-Policy: default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline' https://cdn.acme.local:4443; connect-src 'self' wss: https://telemetry.acme.local:4443
Content-Type: text/html; charset=utf-8
Date: Sat, 12 Dec 2026 19:49:18 GMT
Set-Cookie: session=s.eyJ1aWQiOjEwNDIsIm9yZyI6ImFjbWUtYmlsbGluZyJ9.Qm9fK2; Domain=acme.local; Path=/; Secure; HttpOnly; SameSite=Lax
X-Frame-Options: DENY
$ px show 4 --header 'set-cookie'
px: target acme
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
px: target acme
px: 1 shown (newest first). More: --before-id 10
10
$ px ls --after-id 10 --follow 20s
px: target acme
11  16:49:35  chrome  POST 200  sse  3.6K  2.2s  app.acme.local:4443/api/v1/assistant/chat
12  16:49:38  chrome  POST 204  http  0  6ms  telemetry.acme.local:4443/v1/metrics
px: 2 shown
```

### Replay with one change

![px curl 6 --config turns Chrome's invoices request into a curl config with a cookie jar; replaying it with account=1043 returns another customer's invoices](docs/images/replay.webp)

`px curl` copies Chrome's headers and cookies, and the replay goes through px
with the agent's own label, so it lands in the history next to the original.
Changing `account=1042` to `1043` returned another customer's invoices: the
API trusts the query, not the session.

### Every cut names its flag

```console
$ px show 21 --body --max 240
px: target acme
{"account":1042,"rows":[{"day":"2026-11-01","seat":"usr_8000","events":40,"region":"us-east-1"},{"day":"2026-11-02","seat":"usr_8007","events":53,"region":"us-east-1"},{"day":"2026-11-03","seat":"usr_800e","events":66,"region":"us-east-1"},…+65,305 chars: --max 65545
$ px body 21 | jq '.rows | length'
px: target acme
900
$ px show 5 --ws --max 520
px: target acme
1  <  +0.000s  text  54  {"server":"live-3","session":"ws_7Kx2","type":"hello"}
2  >  +0.002s  text  57  {"op":"subscribe","topics":["invoices.1042","assistant"]}
3  <  +0.003s  text  60  {"topics":["invoices.1042","assistant"],"type":"subscribed"}
4  <  +0.701s  text  93  {"account":1042,"amount_cents":45600,"id":"INV-2207","status":"due","type":"invoice.updated"}
5  <  +4.702s  text  33  {"t":1797104962999,"type":"ping"}
6  >  +4.703s  text  31  {"op":"pong","t":1797104962999}
7  <  +8.704s  text  33  {"t":179710…+1,039 chars: --max 1559
```

`px body` prints a whole body, uncut, for a pipe or a file.

### The mirror keeps every version

The app shipped a new build mid-session. Chrome reloaded the page, and the
mirror committed the new `app.js` next to the old one:

![px static ls lists the mirrored files; git log shows two versions of app.js; the diff shows the new build adds an /admin/impersonate route](docs/images/mirror.webp)

```console
$ px static info cdn.acme.local_4443/assets/app.js
px: target acme
px: mirror: ~/.px/targets/acme/static
file: cdn.acme.local_4443/assets/app.js
url: https://cdn.acme.local:4443/assets/app.js?v=9b70d3aa
request: 14  sha256 de881f39404627d3cd259e940eff48653cd58de1da9570097225e370a3479ba3
versions (newest first; git show COMMIT:cdn.acme.local_4443/assets/app.js):
  387ac50  #14  2026-12-12 16:50:07
  7d24d14  #3  2026-12-12 16:49:23
loaded by (newest request, label, Sec-Fetch-Dest, Referer):
  #14  chrome  script  origin https://app.acme.local:4443
loads (mirrored files whose requests had this URL as Referer):
  none
```

## Install

```sh
go install github.com/vitorfhc/px/cmd/px@latest   # needs Go 1.27; puts px in $(go env GOPATH)/bin
```

Keep `$(go env GOPATH)/bin` on your PATH. Each Chrome profile loads the
extension from a clone's `extension/` folder, and the agent skill lives there
too, so keep a clone as well:

```sh
git clone https://github.com/vitorfhc/px
```

Inside the clone, `go install ./cmd/px` builds that checkout instead.

`px update` moves px to the latest release, whichever of these installed it:
a release binary is replaced after its checksum is verified, a `go install`
build is reinstalled with `@latest`, and a clone build runs `git pull --ff-only`
and `go install ./cmd/px` in that clone. `px update --check` only reports.
Restart a running px (`px stop && px start`) to use the new version. The running px
checks for a new release daily, and `px ps` and `px start` mention one on
stderr, at most once a day; `PX_NO_UPDATE_CHECK=1` turns that off.

Without Go, take the binary from the
[latest release](https://github.com/vitorfhc/px/releases/latest) instead
(`px_OS_ARCH.tar.gz` for `darwin` or `linux` on `arm64` or `amd64`, with
`checksums.txt`), and still keep the clone for the extension:

```sh
curl -fsSL https://github.com/vitorfhc/px/releases/latest/download/px_darwin_arm64.tar.gz | tar -xz px
```

That puts `px` in the current folder; move it to a folder on your PATH. A copy
downloaded with a browser is quarantined by macOS:
`xattr -d com.apple.quarantine px` lets it run.

## Quick start

```sh
px start                                        # one px, on 127.0.0.1:8090
px target add acme                              # a store and mirror for acme
eval "$(px env -t acme --label me)" && curl https://acme.com/
px ls                                           # history, newest first
px show 1 --resp --head                         # one request, narrowed
```

Every client sends its target as the proxy username and a label as the
password: `curl -x http://acme:me@127.0.0.1:8090 -k https://acme.com/`. The
target picks the store; the label tells browsers, accounts or test runs apart
within it, and `--label` filters on it. Without credentials, or with a target
px doesn't have, px answers 407 and curl prints
`CONNECT tunnel failed, response 407` (`curl -v` shows why). `px env` without
`--label` picks a random name like `brave_otter`, as the extension does for
each Chrome profile.

`px --help` lists every command; `px CMD --help` gives flags and examples.

## The Chrome extension

The extension sends one Chrome profile's traffic through px to one target,
with a label.

<img src="docs/images/popup.webp" alt="The px extension's popup: target acme, label chrome, switched on, fallback off, saying px has target acme on 127.0.0.1:8090; the toolbar badge shows ON" width="560">

1. Open `chrome://extensions`, turn on Developer mode, click **Load unpacked**
   and pick the `extension/` folder of your clone.
2. In its popup, type the target (`px ps` lists them) and, if you like, a
   label (each profile starts with a random one like `brave_otter`). Until a
   target is set, the badge shows `SET` and pages fail. Check that "px is on"
   is ticked (it is by default). The popup says whether px has that target,
   and the badge shows `ON`.

By default a stopped px makes pages fail, so nothing goes around px unseen.
Tick "Browse directly while px isn't running" to browse directly instead: the
badge shows `DOWN` until px answers again, which the extension notices at the
next page load or within 30 seconds.

One profile serves one target; give two profiles the same target and
different labels to test two accounts side by side. Disable Caido's extension
in a px profile, since both set Chrome's proxy. A changed target or label
applies at the next request: the extension names the proxy host after them,
so Chrome's cache of proxy credentials never sends the old pair.

You or an agent can change the same settings from a shell while px runs:

```sh
px ext                                      # connected profiles and their settings
px ext set --label bob                      # with one profile connected
px ext set 3fa9 --target acme --proxy on    # with several, by id or label
```

It returns once the extension has applied the change. Pages already streaming
keep the old label until they reload, and px says how many there are. The
extension reaches px on `127.0.0.1:8089`, where px also tells it the proxy's
port, so `px start --port N` needs no change in Chrome. Only a px in `~/.px`
listens there, and `px start` says so when it can't. `px ext` uses a token in
`~/.px/px.json` (mode 0600), so web pages and other users can't use it. The
extension itself trusts whatever program holds port 8089: on a computer you
share, another user's program that takes it before px does can redirect or
switch off the profile. After updating px, `git pull` the clone and reload the
extension in `chrome://extensions`.

## The web page

`px ui --open` starts a read-only page on `http://127.0.0.1:8091` (detached
like `px start`; `px ui stop` ends it). It lists requests newest first,
filters by search, host and status class, and shows headers and bodies with
syntax highlighting, WebSocket frames, and Copy as cURL. It updates every
second: when you are at the top, new rows slide in; when you have scrolled
down, nothing moves and a "N new requests" pill offers the jump. Keys: `j`/`k`
move, `1`/`2` switch request and response, `/` searches, `g` goes to the top.

It reads the stores directly, so it works with px stopped, sends nothing and
changes nothing (Copy as cURL pipes a body too long to inline from
`px body ID --req --raw`), and needs no network. Because it shows every cookie
px saw, it asks for a token: `px ui` prints a link with it, and it lives in
`~/.px/ui.json` (mode 0600), so other users and programs on this machine
can't read the traffic. The page keeps the token in local storage for its own
address and sends it in a header, not a cookie: the browser would send a
cookie to every server on 127.0.0.1, whatever the port. Bodies are cut at 1 MB.
After changing classes in `cmd/px/web`, run `scripts/tailwind.sh` (needs node)
to rebuild `web/tailwind.css`.

`px autostart on` starts px and the page when you log in and restarts them if
they die: LaunchAgents on macOS (which can't run before login), `systemd --user`
units on Linux (with linger, so they start at boot). A clean `px stop` stays
stopped until the next login; `px autostart off` removes both. It never stops
a px that is already running.

## The agent skill

`skills/px/SKILL.md` teaches an agent px's workflows: reading one part of a
request, an AI chat's streamed reply, the request a click causes, replays with
curl, and the mirror. Link it into your agent's skills folder, for Claude Code
`ln -s "$PWD/skills/px" ~/.claude/skills/px`. Without it, `px --help` is enough.

To install it with [`npx skills`](https://github.com/vercel-labs/skills)
instead, which also keeps it current:

```sh
# This project only: writes into the project's agent skills folder
npx skills add vitorfhc/px --skill px -p

# Every project: -g installs into your home directory
npx skills add vitorfhc/px --skill px -g

# Pull newer versions of installed skills
npx skills update -p       # project scope
npx skills update -g       # global scope
```

Project installs are recorded in `skills-lock.json`, so commit it and
teammates restore the same version with `npx skills install`.

## The mirror

Each target gets the JS it sees, and the HTML a browser loads as a page,
formatted, in `~/.px/targets/NAME/static/` (`px target add NAME --mirror DIR`
moves it). The
folder reads like the URLs (`app.acme.com/assets/main.js`), and its README.md
states the few naming rules. It is a git repo: every version is a commit, so
`git log -p -- FILE` shows how a script changed. `px static ls` lists the files
and `px static info FILE` the requests and pages behind one. `px start
--no-mirror` turns it off.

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

- After a reboot or `px stop`, pages in px profiles fail with a proxy error
  until `px start` (or `px autostart on`, once). `px ps` lists the targets.
- Free space: `px ps --size` adds up each store's files (about 20 s per
  500,000), which plain `px ps` skips so that it answers at once; `px stop`,
  `px prune -t NAME --before 7d`, then `px start`. Stopping px pauses every
  target.
- Delete a target: `px stop`, remove `~/.px/targets/NAME` and any `--mirror`
  folder, then `px start`.
- Coming from the px that ran one daemon per instance: stop those daemons, and
  the first `px start` moves each `~/.px/instances/NAME` to the target `NAME`,
  history and mirror kept.
- Uninstall: `px stop`, run the removal command `px ca` prints, delete `~/.px`
  and the binary, and remove the extension in each profile, which also clears
  its proxy setting.

## Releasing

Releases come from commit messages. Each commit on main starts with a
[Conventional Commits](https://www.conventionalcommits.org/) type, as
[AGENTS.md](AGENTS.md) spells out: `fix:` bumps the patch version, `feat:` the
minor, and `feat!:` or a `BREAKING CHANGE:` footer the major. `docs:`,
`chore:` and the like release nothing.

On each push to main, [`.github/workflows/release.yml`](.github/workflows/release.yml)
runs `go vet ./...`, `go test -race ./...` and the e2e suite
(`go test -tags e2e ./...`) on Ubuntu, then release-please,
which keeps one release PR open with the next version in `cmd/px/main.go` and
`extension/manifest.json` and the changes in `CHANGELOG.md`. To release, merge
that PR: release-please tags `vX.Y.Z`, and the workflow builds `CGO_ENABLED=0`
binaries for macOS and Linux (arm64 and amd64) stamped with
`-ldflags "-X main.version=X.Y.Z"`, attaches them with `checksums.txt`, and
publishes the release. A `Release-As: X.Y.Z` footer in a commit forces the
next version.
