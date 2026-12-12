# px

px is a small HTTP(S) proxy and CLI for AI agents doing security testing. It
forwards traffic without breaking streams (SSE, HTTP/2, WebSockets) or changing
it, records everything per target, and answers history queries in output short
enough for an agent's context. It also mirrors the JS and HTML it sees into a
git-versioned folder.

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
`CONNECT tunnel failed, response 407`.

`px --help` lists every command; `px CMD --help` gives flags and examples.

## The Chrome extension

The extension sends one Chrome profile's traffic through one px instance, with
a label.

1. Open `chrome://extensions`, turn on Developer mode, click **Load unpacked**
   and pick the `extension/` folder of your clone.
2. In its popup, set the port `px ps` shows and a label (default `chrome`),
   then switch it on. The popup names the instance answering on that port, and
   the badge shows `ON`.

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
