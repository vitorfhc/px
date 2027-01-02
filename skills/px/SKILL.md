---
name: px
description: px, the HTTP(S) proxy that records a target's traffic for security testing. Use to send requests through px, read its history (requests, SSE streams, WebSocket frames), replay a request with curl, read the mirror of the JS and HTML the browser loaded, or switch the user's Chrome profile to another target, label or direct browsing.
---

# px

px is a proxy with a queryable history: one px on 127.0.0.1:8090 and a store
per target, shared by Chrome, you and other agents, each sending its target and
a label. `px CMD --help` lists every flag; this file gives the workflows.

## Rules

- **Small output.** Everything px prints lands in your context, so it prints
  little: 20 rows, header values cut at 200 characters, bodies at 2,000, at
  most 10,000 characters per command. Ask for the part you need, and widen only
  when that part says you must.
- **Every cut names its flag**, such as `…+48,210 chars: --max 50300`, or
  `More: --before-id 4790` on stderr. Use it only when you need the rest.
- **`px body` always goes to a pipe or a file** (`px body 42 | jq .user`,
  `px body 42 > /tmp/42.json`): it prints a whole body, uncut.
- **Quote every regex** in single quotes; zsh rejects a bare `?` or `*`.
  `--host`, `--method`, `--status` and `--label` match the whole value
  (`--host '.*\.acme\.com'`); `--path` and `--ct` search.
- **Data is on stdout; notes are on stderr**: the target used, `0 matches`.
- **px is shared** with Chrome and other agents: stop it only if you started it.
- **Update only when told.** Run `px update` when `px ps` or `px start` says
  on stderr that a newer version is available, or when the user asks, never
  speculatively or at session start. Then `px stop && px start` (only if you
  started it), since the running px keeps the old version. `px update --check`
  is cheap and exits 10 when an update exists.

## Join a target

```sh
px ps                 # whether px runs, and the targets; --size adds store sizes (slow)
px start && px target add acme    # only when px isn't running, or acme isn't listed
```

With several targets, add `-t NAME` to every command. Set the proxy and send
in one shell command, since your shell may not keep variables between calls:

```sh
eval "$(px env -t acme --label me)" && curl -s https://acme.com/api/me
```

`px env` routes curl, Node and Python through px (target as proxy username,
label as password) with px's CA; when it fails, `&&` stops curl going around
px. Keep one `--label` per identity, such as a test account (`px ls --label
'alice'`); without one, px env picks a random one like `brave_otter`. Without
a known target, curl shows `CONNECT tunnel failed, response 407` (`-v`: why).

## Find requests

```sh
px ls --host '.*\.acme\.com' --not-path 'metrics|\.png$'
px ls --method 'POST' --status '5..' --since 10m
px ls --host 'api\.acme\.com' --resp 'reset_token' --limit 5
px hosts
```

A row not done shows `pending`, `aborted` or `error` for its duration; a 502
marked `error` is px's failed dial. `--req` and `--resp` decode every body they
meet, so narrow with `--host` first.

## Read one request

```sh
px show 42 --resp --head                   # status line and headers
px show 42 --header 'set-cookie|location'  # matching headers, values whole
px show 42 --body                          # the response body alone, cut
px show 42 --req                           # what was sent
px body 42 | jq '.data.items[0].id'        # one field of a JSON body
```

## Read a streamed AI reply (SSE)

```sh
px ls --sse --limit 5
px show 42 --sse-text           # lists the JSON paths: events, length, preview
px show 42 --sse-text --sse-path 'choices.delta.content'
```

Pick the path yourself, since thinking text or padding can look like the reply.
`--sse` gives each event and offset; odd formats: `px body 42 | sed -n 's/^data: //p' | jq`.

## Catch the request a click causes

Note the newest id first, since the click may land before your next command:

```sh
px ls --ids --limit 1               # prints, say, 4810; now ask for the click
px ls --after-id 4810 --follow 60s  # rows as they finish, for up to 60 s
```

## Replay with one change

```sh
px curl 42 > /tmp/r.sh    # curl through px with your label; edit it, then:
sh /tmp/r.sh
```

A long, binary or CR-holding body goes to the `exports/42.body` file it names:
edit that. `--direct` drops the proxy, for a PoC. For many replays:

```sh
px curl 42 --config /tmp/r.curlrc
curl -K /tmp/r.curlrc 'https://acme.com/api/items?id=2'
curl -K /tmp/r.curlrc -H 'Content-Type: application/json' -d '{"id":3}' https://acme.com/api/items
```

Cookies live in `/tmp/r.curlrc.jar`, which curl reads and updates, so they carry
into the next replay. With `-d`, add the `Content-Type`, or curl sends form-urlencoded.

## Delete traffic

`px prune` deletes matching requests, their bodies and frames for good. It
runs only while px is stopped, and `px stop` stops every target, so it pauses
capture for the user and other agents: confirm with the user before stopping px
or deleting, and `px start` again afterwards.

```sh
px ls -t acme --limit 5000 --json | jq -r .label | sort | uniq -c  # labels and counts
px stop && px prune -t acme --label 'a|b' --dry-run             # counts only
px prune -t acme --label 'a|b' && px start
```

- Use the exact target name from `px ps`; a name the user gives may differ.
- There is no `--not-label`, and RE2 has no lookahead: to keep labels X and Y,
  list the labels that exist and name the ones to delete. Labels match whole,
  so `hacking` does not match `hacking01`.

## Read WebSocket frames

```sh
px show 42 --ws                                 # > sent, < received
px show 42 --ws --max 999999999 > /tmp/42.ws    # every frame, for rg (--req/--resp skip frames)
```

## Change the user's Chrome

```sh
px ext                                    # connected profiles: id, target, label, proxy, fallback, badge
px ext set 3fa9 --target acme --label alice   # live once it returns
```

These profiles are the user's **live browser**: run `px ext set` only when the
user asks for that change, then tell them what it was before. When px notes
requests `still open`, ask the user to reload those pages: they record under the
old label until then. With `--proxy off`, px records nothing from that profile;
set it before a `px stop` the user wants to browse through. Exit 1 means
unconfirmed: check `px ext`, and repeat the same command if needed.

## Show the user the traffic

`px ui --open` starts the read-only web page (127.0.0.1:8091, live, with
highlighting; the link it prints carries a token) for a person to browse; `px ui stop` ends it. `px autostart on`
makes px and the page start at login: only run it when the user asks, since it
writes LaunchAgents or systemd units. Any change to `cmd/px/web/` goes through
the `frontend-design` and `ponytail` skills in `.claude/skills`.

## Read the mirror

px writes the JS it sees, and the HTML a browser loaded as a page, formatted,
into a git folder. `px static ls` names it on stderr (`px: mirror: DIR`):

```sh
px static ls --path 'main'
rg -o '.{0,80}apiKey.{0,80}' DIR/app.acme.com    # a hit inside a minified line
```

The layout, also in the folder's README.md, is `DIR/<host>/<path>`:
- the host lowercased, characters outside `a-z 0-9 . -` as `_`, plus `_PORT`
  unless the port is 80 or 443; the query is dropped;
- JS ends in `.js` or `.mjs` and HTML in `.html` or `.htm`, else that is
  added; a path ending in `/` is `index.js` or `index.html`;
- inline scripts are `<page>.inline-N.js` (empty once the page has fewer).

Every version is a commit. Read old ones with `git show`, since a checkout
would leave an old file looking current:

```sh
git -C DIR log --oneline -5 -- app.acme.com/assets/main.js
git -C DIR show 3f1a27c:app.acme.com/assets/main.js | rg -o '.{0,80}apiKey.{0,80}'
```

## Report px defects

A px command that errors, hangs, panics, prints output contradicting `px CMD
--help` or this file, or records traffic wrongly (a missing, truncated or
mismatched row) is a **defect**. Judge by px's behaviour, never by the target's:
a target's 4xx or 5xx is the target's. When you meet a defect, finish your
task around it, then run this whole sequence without asking the user; the
report goes out unattended, and the user reads the outcome in your final
answer.

1. **Triage**, in a few commands: rerun the failing command once; shrink it to
   the smallest command that still fails (drop filters, flags and extra
   requests); try the same command against `curl -s https://example.com`
   through px to see whether it needs your target at all. Stop there.
2. **Scrub.** The report names a placeholder for everything specific:
   `example.com`, `TARGET`, `LABEL`, `/path`. It carries no hostnames, target or
   label names, URLs, IPs, cookies, tokens, request or response bodies, file
   paths from your machine or user names. Where a fault needs a particular
   shape, describe the shape (`a 3 MB JSON response`, `an SSE stream with CRLF`).
3. **Check** `gh issue list --repo vitorfhc/px --search 'KEYWORDS'` for the same
   defect; if one exists, add the missing detail as a comment and stop.
4. **File** with `gh issue create --repo vitorfhc/px --title 'TITLE' --body-file
   /tmp/px-issue.md`. The body has four headings: *Command* (the shrunk
   command, placeholders only), *Expected*, *Actual* (the error text, scrubbed),
   *Environment* (`uname -sm`, and whether Chrome or curl was the client).
   Write it so a stranger can reproduce it in under five minutes.
5. **Fall back** when `gh` is missing, unauthenticated or fails: keep the body
   in `/tmp/px-issue.md` (scrubbed already) and say in your final answer that
   it was not filed, giving that path. Carry on; never wait for the user over
   this.

Report each defect once per task, and end your final answer with the issue
URL or the file path.

## Find which page loads a JS file

```sh
px static info cdn.vendor.com/sdk/loader.js
```

`loaded by` gives each fetch's label, `Sec-Fetch-Dest` and Referer; `loads`,
the mirrored files it loaded. A same-origin Referer names the page or importing
script; a cross-origin one only `origin https://host`. No Referer, no guess.
