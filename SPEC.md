# px: spec

px is a small, fast, self-contained HTTP(S) proxy and CLI for AI agents doing security testing. It forwards traffic without breaking streams (SSE, chunked bodies, HTTP/2, WebSockets) and without changing it. It records everything in a store per target and answers history queries with regex filters, in output short enough for an agent's context. It also mirrors the JS and HTML it sees into a formatted, git-versioned folder.

It replaces Caido and Burp for agents. It does not intercept, has no UI, and depends on no other tool. Agents use the CLI; a person uses the same CLI and the Chrome extension. Chrome is the main traffic source, and agents add curl and other programs.

## Built for agents: small output

px's main user is an AI agent, and everything px prints lands in that agent's context window. That context is small, costs money on every turn, and holds the agent's whole task. One command that prints a 500 KB body crowds out the work. Harnesses also cut long tool output without saying where, so the part that mattered may be the part that was lost. In the transcripts behind the Grounding, agents piped the old proxy's output through `head` and `cut -c1-200` to protect themselves. px does that for them.

These rules come before every other output detail in this spec. When a detail seems to conflict with them, the rules win.

- **Bounded by default.** Every command's default output stays small, however big the store:
  - lists show 20 rows, with each line cut at 160 characters;
  - header values are cut at 200 characters;
  - bodies are cut at 2,000 decoded characters;
  - SSE events and WebSocket frames obey `--max`.

  On top of those cuts, no command prints more than 10,000 characters to stdout unless the agent asked for more. One writer enforces that budget for every command, so a field added later can't break it. It cuts only at a line end and writes its note to stderr, so what reaches a pipe stays valid. `px body` and `px curl` are exempt, because their output is useful only whole.
- **Every cut says so.** It says what is left and gives the exact flag or command that gets it, for example `…+48,210 chars: --max 50300`. Nothing is dropped silently.
- **One knob for more.** `--max N` counts characters, for header values, bodies, SSE events, joined text and WebSocket frames alike, and `--limit N` counts rows. `px body` prints a whole body. It is made for pipes and files, and its `--help` and the skill say to redirect it.
- **Binary is never printed.** It becomes one line with its type, size and hash.
- **Data goes on stdout, notes on stderr,** one line each: the instance used, `20 shown, more: --before-id 4790`, `0 matches`.
- **Ask for the part you need.** Every view has a narrower form, and help and the skill lead with it:
  - `px show ID --resp --head` gives the status and headers;
  - `--header 'set-cookie'` gives one header in full;
  - `--body` gives the body alone;
  - `px ls --ids` gives ids only;
  - `px curl --config FILE` keeps the cookies out of the command.
- **Help is short too.** `px --help` fits in 60 lines, and each command's help in 30.

## Grounding

These numbers come from 14 real projects in another proxy (36 GB). The budgets below are set from them.

- Largest project: 207,630 requests over 312 h. Peaks: 14,512/hour, 1,964/minute, 269/second.
- Response bodies: mean about 28 KB, largest 528 MB. In one project, 16 GB of 20 GB were `application/zstd` downloads and 3.5 GB were zips.
- Repeats: 207k responses had only 29k distinct bodies, so 5.7 GB of bodies were 2.5 GB unique.
- SSE: up to 29% of responses in an AI-chat project (13,111 of 44,636), averaging 794 B, largest 1.45 MB.
- WebSockets: up to 104k frames in one project.
- Chrome sends `Accept-Encoding: gzip, deflate, br, zstd`, so most bodies arrive compressed.
- What agents did with that proxy, over 1,997 history searches: host equals, path does not contain (noise such as `metrics`), method, path contains, created after a time. Body searches were rare (61). Other commands: dump a body 906 times, show a request 480, show a response 275, make a curl command 105. Agents piped output through `head` and `cut -c1-200`, so default output must already be short.
- Agents read the JS/HTML mirror 4,733 times and its old versions 61 times, and used almost nothing else from the mirror tool.
- Five reviews of an earlier draft, some with test runs on this Mac, found the problems this version fixes. Their measurements are quoted where they set a rule.

## Decisions

These were settled with the user. Do not reopen them.

1. **One daemon per target.** Each instance has a name, a port, and a folder holding everything about that target. Several targets mean several px instances on different ports. A Chrome profile serves one target and points at one instance.
2. **Labels say who sent a request.** The proxy username is the label. px answers 407 to any client that sends no credentials. The Chrome extension sends its profile's label, which stays fixed until Chrome restarts.
3. **Store everything in full, losslessly.** No size cap and no skipped types. Bodies are stored as the wire bytes: after chunked transfer decoding, before content decoding (still gzip, br or zstd). Each distinct body is stored once, keyed by SHA-256 and zstd-compressed. px decodes for display and search.
4. **WebSockets** pass through, and every frame is recorded.
5. **No rewriting, no intercept, no send/replay.** px changes nothing in transit. `px curl <id>` prints an equivalent curl command, and agents send with curl through px.
6. **Exact protocol passthrough.** The client's protocol is kept to the server: h2 stays h2 and HTTP/1.1 stays HTTP/1.1.
7. **Filters are flags with RE2 regex values,** and every flag must match.
8. **SSE is shown as events, and as joined text** from a JSON path the agent names.
9. **Lifecycle:** `px start`, `stop` and `ps`, plus `serve` in the foreground.
10. **Instances by name,** chosen with `-i NAME` or `PX_INSTANCE`. If only one is running, it is the default. Every command says which instance it used.
11. **Own CA, shared by all instances,** with an option to import another cert and key.
12. **A built-in mirror, on by default** (`--no-mirror` turns it off). It is px's own minimal replacement for jxscout and starts with each instance. It works from a bounded queue with CPU limits, formats JS with esbuild (in a child px process), extracts inline scripts, and versions every file with go-git (one commit of all changed files after a quiet period). Its folder reads like the URLs (`<host>/<path>`), with as few naming rules as possible and a README that states them. "What loaded this file" is read from the `Referer` header in history when asked. There are no source maps.
13. **Everything about a target lives in its folder:** one SQLite database (traffic tables plus separate mirror tables) and `instance.json`. No database is shared between instances.
14. **Disk:** `px prune` deletes old traffic. Nothing packs or compresses stopped stores.

## Layout

`PX_HOME` defaults to `~/.px` and is created with mode 0700, since it holds every cookie px sees. No path outside it is hardcoded.

```
~/.px/ca/ca.crt ca.key leaf.key     CA, and one key shared by all leaf certs (keys 0600)
~/.px/instances/<name>/instance.json   port, mirror dir, settings
~/.px/instances/<name>/lock            flock held by the running daemon; holding it is what "running" means
~/.px/instances/<name>/px.db           traffic and mirror tables
~/.px/instances/<name>/bodies/ab/<sha256>.zst
~/.px/instances/<name>/tmp/<id>.part   body of a request still streaming, raw
~/.px/instances/<name>/exports/        body files written by px curl
~/.px/instances/<name>/static/         mirror (a git repo); --mirror DIR moves it
~/.px/instances/<name>/px.log
```

Instance names match `[A-Za-z0-9._-]+`.

- The first command that needs the CA creates it, `px ca` included. Its common name is `px CA`, so a person can find it in Keychain Access.
- `start` and the mirror run px itself through `os.Executable()`, never through PATH.

## Proxy

**Listener and requests to px itself**
- Listen only on `127.0.0.1:PORT`. The port comes from `--port`, else the one in `instance.json`, else the first port from 8090 up that binds and isn't saved in another instance's `instance.json` (8080 is Caido's default). Choose it by binding, never by probing whether it's free, and save it.
- A saved port that won't bind is an error: `px: port 8090 is in use: px start A --port N`, exit 2. Taking another port silently could send one target's Chrome profile into another target's instance.
- The daemon ignores `HTTP(S)_PROXY` and similar variables, so its own upstream traffic never loops back into px.
- **Direct requests** to px's own port (origin form, not proxied) are answered only when `Host` is `127.0.0.1:PORT` or `localhost:PORT`. `GET /` returns `{"px":"<version>","instance":"<name>","port":N}` with no label needed. Anything else gets a 400.

**Labels**
- Read `Proxy-Authorization: Basic`. The username is the label: at most 64 characters of `[A-Za-z0-9._+-]` (an `@` breaks curl's proxy URL). The password is ignored.
- Without credentials, answer `407` with `Proxy-Authenticate: Basic realm="px"`. Put a one-line hint in both the reason phrase and the body, for example `curl -x http://agentA:x@127.0.0.1:8090 …` or `eval "$(px env --label agentA)"`.
- curl over HTTPS shows only `CONNECT tunnel failed, response 407`, so `px --help` quotes that message and its fix.
- A CONNECT's label applies to every request in its tunnel. Never forward `Proxy-*` headers.

**Tunnels**
- Plain HTTP requests in absolute form are forwarded.
- **CONNECT:** reply 200, then peek at the first bytes. A TLS ClientHello means MITM; anything else is read as plain HTTP inside the tunnel.
- **Leaf certs:** the SAN holds the SNI, or the CONNECT host as an IP SAN when that is an IP. EKU serverAuth, valid for at most 397 days, `NotBefore` one day back. Signed by the CA, with every leaf sharing `leaf.key` (so one `--ignore-certificate-errors-spki-list` hash covers every host in a test Chrome). Cached in memory.

**Upstream, per tunnel**
- In `tls.Config.GetConfigForClient`, dial the server first (10 s timeout), offering the client's ALPN list and SNI. Answer the client with the protocol the server chose.
- Then give the tunnel its own `http.Transport`:
  - `DisableCompression: true` and `Proxy: nil`.
  - Upstream TLS: `InsecureSkipVerify`, `MinVersion` TLS 1.0, and every suite from `CipherSuites()` plus `InsecureCipherSuites()`. Go 1.27 refuses legacy TLS by default, and old hosts are common targets.
  - `Protocols` set to the protocol the server chose.
  - Its `DialTLSContext` returns the connection from the handshake the first time, then dials fresh, offering only that protocol.

  It survives `Connection: close` and GOAWAY; binding one client connection per tunnel does not (shown in a test run). Call `CloseIdleConnections` when the tunnel ends. Don't use x/net/http2: Go 1.27 keeps its own h2 internally.
- **Failed dial:** finish the client handshake as http/1.1 and answer each request with a 502, recorded with state `error`, so dead hosts stay in history.
- **Loopback and link-local:** refuse dials to them unless the requested host is literally `localhost`, `127.0.0.1` or `::1`. Behind a proxy, Chrome lets px resolve names, so without this a hostile page could reach the tester's local services through DNS rebinding.

**Nothing changes in transit** (Decision 5). Go changes requests and responses unless told not to; the earlier review saw each of these.
- The upstream gets:
  - the request target exactly as received, not re-escaped, with the query untouched (Go turns `/a|b^c` into `/a%7Cb%5Ec` and drops a query it can't parse, such as `?x=%zz`);
  - the received headers minus `Proxy-*`.
- px adds nothing upstream: no `User-Agent`, no `Accept-Encoding`, no `X-Forwarded-*`. `httputil.ReverseProxy` changes `X-Forwarded-For`, so don't use it as-is.
- The client gets only the upstream's headers. When the upstream sent no `Content-Type` or `Date`, set them to nil so Go doesn't add them.
- Go's server still normalizes HTTP/1.1 header case and order, and rejects malformed requests; that's accepted.

**Streaming**
- Forward every chunk and flush it as soon as it is read, for every response and not only SSE.
- HTTP/1.1 requests use `ResponseController.EnableFullDuplex()`; h2 is full duplex already.
- Response trailers are kept.
- Body bytes go to the `.part` file inside the copy loop, and nothing in that loop waits on SQLite.

**In-progress rows**
- Allocate the id and queue the row under one lock, so rows reach the database in id order. Insert at request start as `pending`.
- Update when the response headers arrive (status, headers, time to first byte), and finish with `done`, `error` or `aborted` plus size and duration.
- While a response streams, its body grows in `tmp/<id>.part` (raw), and `px show` and `px body` read it there.

**WebSockets** (an HTTP/1.1 Upgrade)
- After `101`, relay the bytes both ways untouched while parsing frames for the record: direction, opcode, length, time and unmasked payload.
- permessage-deflate is decoded one direction at a time, in order, keeping the window. Chrome uses context takeover, so each message depends on the ones before.
- px uses the standard h2 server, which does not advertise extended CONNECT, so Chrome opens WebSockets over HTTP/1.1.

**Decoding** for display and search: gzip, deflate, br and zstd, including stacked encodings. A body that fails to decode is shown as bytes, with a note.

## Storage

**`px.db`** (`modernc.org/sqlite`, WAL, `synchronous=NORMAL`)
- One writer goroutine per daemon owns the write connection (`_txlock=immediate`) and batches every 100 ms. Everything px writes goes through it, mirror tables included.
- Set `journal_size_limit`. Every 30 s the writer tries `wal_checkpoint(TRUNCATE)` and ignores BUSY. With 20 readers looping, the WAL grew from 4.4 MB to 39 MB and never shrank.
- CLI commands open the file read-only. No reader holds a transaction while it sleeps or scans bodies.
- If a write to the store fails, from a full disk for example, the daemon logs it and exits. Forwarding traffic it can't record would break Decision 3 without anyone noticing, and Chrome's proxy error is the louder signal.

**Tables**
- **`requests`** stays narrow. Headers live in a side table: with 3 KB of headers in the row, a full regex scan of 1M rows took 1,051 ms, and 211 ms without them. Columns:
  - id, and `seq` (stamped by the writer when the row reaches a final state)
  - start and end times (ms), label, protocol (`h1` or `h2`, the same on both sides)
  - scheme, host, port, method, path, query; host and port are the server px dials (the CONNECT or absolute-form target), and a different `Host` header stays in the headers
  - request body hash and length; status; response body hash and length
  - content type, content encoding, kind (`http`, `sse` or `ws`), state, error
  - time to first byte, duration
- **`headers`** holds the request and response headers.
- **`ws_frames`** holds frames: small payloads inline, large ones in the body store.
- **`static_files`** (path, URL, current request id, body hash) and **`static_versions`** (path, request id, body hash, commit, time) hold the mirror's data.
- Indexes: whatever the budgets need. A host regex runs over `SELECT DISTINCT host` first (1 ms after `ANALYZE`), then uses the index.
- **Regex:** register a SQLite function per query, with the compiled pattern captured.

**Bodies**
- While streaming, write the raw bytes to `.part` and compute the SHA-256.
- At the end, if the hash is new, compress with a pool of reused zstd encoders (`WithEncoderConcurrency(1)`) into a temp file, fsync it, and rename it to `bodies/<2 hex>/<sha256>.zst`. If the hash already exists, don't write it again. Keeping 100 encoders open while streaming used 168 MB; zstd over bytes already compressed ran at 3.4 GB/s.
- Order of operations: store the body, commit the row, then delete the `.part`. A reader that gets ENOENT on a `.part` re-reads the row once.

**Startup recovery.** Before listening, `serve`:
- stores each leftover `tmp/<id>.part` as its row's body,
- marks every `pending` row `aborted`,
- empties `tmp/`.

`px stop` leaves its part files for this step, so stopping stays fast.

## CLI

**Conventions**
- No prompts, no color unless stdout is a TTY, and no spinners.
- Every command that reads a store prints the instance it used on stderr (`px: instance acme`).
- `--help` on every command lists its flags with three examples; `px --help` gives each command with a one-line example.
- Errors are one line: what went wrong and the command that fixes it.
- Exit codes: 0 for success, including an empty result; 2 for usage or instance errors.
- An empty result prints `0 matches` on stderr, plus a reminder that `--host`, `--method`, `--status` and `--label` match the whole value (`--host '.*\.acme\.com'`) and that `? . + ( [ |` need a backslash.
- `px --help` lists `-i NAME` first, and every command takes it. With several instances running and no `-i`, the error names them.
- Every regex in a help example is single-quoted, since zsh rejects an unquoted `?` or `*`.
- Flags may come before or after the arguments (`px show 42 --resp`).
- Lists show 20 by default. Lists print no totals, because counting a body regex means scanning everything.
- `ls --json` prints the ls columns, without headers, one object per line.

**Commands**

| Command | Does |
|---|---|
| `px start NAME [--port N] [--no-mirror] [--mirror DIR]` | Creates the instance if it is new, runs `serve` detached (logging to px.log), waits until it listens, and prints: name, address, pid, mirror folder, and the `px env` line to run. If the instance is already running, prints the same and exits 0. If `serve` exits before it listens, prints the last line of px.log and exits 2 |
| `px serve NAME [same flags]` | The same, in the foreground (for launchd, tmux or tests). Takes the instance's lock, or exits 2 if another process holds it |
| `px stop NAME` | SIGTERM to the lock holder, then waits for the flush. Requests still in flight end as `aborted` |
| `px ps` | One line per instance folder: name, state (by its lock), port, pid, requests, store size, mirror files, dropped mirror jobs, last request time |
| `px env [--label L]` | `export` lines: `http_proxy`, `https_proxy`, `HTTP_PROXY` and `HTTPS_PROXY` with the label as credentials; `NO_PROXY` and `no_proxy` set to `localhost,127.0.0.1,::1`; `NODE_USE_ENV_PROXY=1`; `NODE_EXTRA_CA_CERTS`, `REQUESTS_CA_BUNDLE` and `CURL_CA_BUNDLE` set to the CA; `PX_INSTANCE` and `PX_LABEL`. Without `--label` it keeps a valid `PX_LABEL`, else picks a random `adjective_noun` like the extension's (`brave_otter`) and names it on stderr: `px: label brave_otter, picked at random: pass --label brave_otter to keep it`. On any error it also prints `false` on stdout, so `eval "$(px env …)" && curl …` stops instead of sending around px (a failed command substitution leaves `eval` an empty string, which succeeds). `--help` says that Java tools can't be labeled (Java refuses Basic auth on CONNECT) and that Go tools need `SSL_CERT_FILE` or their own `-k` |
| `px ca [--import CERT KEY]` | Prints the CA path, the leaf SPKI hash, the macOS trust command (`security add-trusted-cert -r trustRoot -p ssl -k ~/Library/Keychains/login.keychain-db …`) and the command that removes the cert with its trust (`security delete-certificate -t -Z <SHA-256> ~/Library/Keychains/login.keychain-db`; `remove-trusted-cert` would leave the cert behind), without running either. `--import` checks that the key matches and the cert is a CA, and says it applies from the next start |
| `px ls [filters] [--limit N] [--before-id N] [--after-id N] [--follow DUR] [--json] [--ids]` | History, newest first; with `--after-id`, oldest first |
| `px show ID [--req\|--resp] [--head\|--body\|--header RE] [--max N] [--sse\|--sse-text --sse-path P] [--ws]` | One request: the request line, headers and body, then the same for the response. Header values are cut at 200 characters and bodies at 2,000 decoded characters; `--max N` raises both. Each cut gives what is left and the `--max` that prints it. A binary body becomes a one-line summary. Narrower views, each combining with `--req` or `--resp`: `--head` prints only the start line and headers; `--body` prints only the body, still cut; `--header RE` prints only the headers whose name matches RE in full, case-insensitive like `--host`, with their values uncut (`--header 'set-cookie\|location'`) |
| `px body ID [--req] [--raw]` | The whole body on stdout, decoded unless `--raw`, for piping into a file, jq or rg |
| `px curl ID [--direct] [--config FILE]` | An equivalent curl command (see below) |
| `px hosts [filters] [--limit N]` | Distinct hosts with count and last time seen, highest count first |
| `px prune (--before DUR\|TIME \| filters) [--dry-run]` | Only on a stopped instance. Deletes matching requests, their headers and frames, then any body file nothing uses anymore. Prints counts and bytes freed. Requires `--before` or at least one filter |
| `px static ls [--host RE] [--path RE] [--limit N]` | Mirrored files: path (relative to the mirror folder, which stderr names), current request id, number of versions, URL last |
| `px static info FILE\|URL [--limit N]` | One file (see Mirror) |

**`px curl`**
- Every header is inline except `Host` (kept when it differs from the URL's host), `Content-Length`, `Connection`, `Accept-Encoding` and `Proxy-*`.
- Adds `--compressed`, `--path-as-is -g`, and the recorded HTTP version.
- The body goes inline only if it is text of at most 2,000 characters whose only control characters are `\n` and `\t`. Otherwise it is saved to `exports/<id>.body` and referenced by absolute path, because an agent retyping a multipart body loses the CRs.
- By default the command goes through this instance with the caller's label (`PX_LABEL`, else `curl`) and `-k`.
- `--direct` drops the proxy for a portable PoC.
- `--config FILE` writes a curl config instead, for `curl -K`: the proxy, `-k`, and the same headers minus `Content-Type` and `Cookie`.
  - The cookies go to a jar, `FILE.jar`, in Netscape format: the request's host, path `/`, secure for https, and session expiry.
  - The config both reads the jar (`cookie = "FILE.jar"`) and updates it (`cookie-jar = "FILE.jar"`). Cookies the server sets or rotates then carry over to the next replay; this Mac's curl 8.7.1 showed it.
  - Its help says to add `-H 'Content-Type: …'` with `-d`, because curl otherwise sends form-urlencoded.

**Filters**, all of which must match:
- `--host`, `--not-host`, `--method`: the whole value, case-insensitive.
- `--status`, `--label`: the whole value (`--status '5..'`).
- `--path`, `--not-path`: an unanchored search, which matches if it matches the path alone or the path with its query.
- `--ct`: an unanchored search of the response content type.
- `--since`, `--until`: a duration such as `10m`, or RFC 3339.
- `--req RE`, `--resp RE`: the decoded headers and body. Each body hash is decoded once per query, and the scan stops at `--limit`. They don't search WebSocket frames, and `ls --help` says so.
- `--sse` (the response Content-Type is `text/event-stream`), `--ws`, `--pending`.

**`ls` line**, cut to 160 characters with the URL last, so the cut trims the URL:

```
4812  14:03:22  chrome  POST 200  sse  12.4K  3.1s  api.target.com/v1/chat?stream=1
```

- When a row's state isn't `done`, the line shows the state (`pending`, `aborted`, `error`) in place of the duration, so px's own 502 for a failed dial isn't mistaken for the server's.
- stderr then says, for example, `20 shown (newest first). More: --before-id 4790`.
- `--follow DUR` prints matching rows as each reaches a final state, polling `seq`. It starts from `--after-id`, printing first the rows already final after that id, or else from the moment the command started. It exits after DUR or `--limit` rows. Agents note the newest id before asking for a click, since the click may come before their next command.

**SSE**
- `--sse` prints one line per event: number, time offset, `event=`, `id=` and data. Event lines aren't cut at 160; the whole output obeys `--max`.
- `--sse-text` joins the events' text:
  - when the data fields aren't JSON, it joins them as they are;
  - when they are JSON, it joins the string values at `--sse-path` (a key path with array indices ignored, such as `choices.delta.content`);
  - without `--sse-path`, it lists the candidate paths instead, longest total first and cut like a list, each with its event count, total length and a 60-character preview, and guesses nothing. A wrong guess (thinking text, padding fields) would look like the model's reply.
- `--help` gives the fallback: `px body ID | sed -n 's/^data: //p' | jq`.

**`--ws`** lists frames one per line (direction, time offset, opcode, length, payload), and the whole output obeys `--max`. To keep every frame: `px show ID --ws --max 999999999 > frames.txt`.

## Mirror (on by default)

**Input**
- After a response finishes, queue a job if it is 2xx and is either:
  - JS, by content type, or
  - HTML whose request had `Sec-Fetch-Dest` set to `document` or `iframe`, so fuzzing a single-page app doesn't mirror every path.
- Skip, and count, a body that decodes to more than 20 MB, counted while decoding.

**Queue and limits**
- A bounded channel of 10,000. When it is full, drop the job, add one to the counter `px ps` shows, and never slow the proxy.
- `max(1, NumCPU/4)` workers.
- Skip any job whose (URL, body hash) was already processed.

**Formatting** happens in a child process (`px fmt`, reading stdin and writing stdout), killed after 10 s; on failure or timeout the original is written.
- Hostile JS (1 MB of `!`, long `x=>` chains) ends esbuild with a fatal stack overflow that no `recover` catches, and `Transform` can't be cancelled. That's why it runs in a child.
- JS: esbuild `api.Transform`, no minification, `Charset: CharsetUTF8`. Minified input comes out on many lines; long object literals may stay on one line.
- HTML: re-indented with `x/net/html` v0.45.0 or later, which caps nesting.
- Bodies over 5 MB are written unformatted.
- Each inline `<script>` whose type is JS (no type, a JS MIME type, or `module`) is also written to its own formatted file (see Paths). Other scripts, such as JSON data, stay in the HTML.

**Paths.** The folder reads like the URLs, with as few rules as possible. jxscout's `(index)` names and `.sources` folders are gone.

```
static/
  README.md                        these rules, for an agent that finds the folder first
  app.target.com/
    index.html                     https://app.target.com/
    index.inline-1.js              its first inline <script>
    settings/profile.html          https://app.target.com/settings/profile
    settings/profile.inline-1.js
    assets/main.4f2a.js            https://app.target.com/assets/main.4f2a.js?v=3
  cdn.vendor.com/
    sdk/loader.js                  https://cdn.vendor.com/sdk/loader (served as JS)
  app.target.com_8443/
    index.html                     https://app.target.com:8443/
```

- **Folder:** the host, lowercased, with any character outside `a-z 0-9 . -` replaced by `_`, plus `_PORT` when the port isn't 80 or 443.
- **File:** the URL path without its query.
  - JS keeps its name if it ends in `.js` or `.mjs`; otherwise `.js` is added.
  - HTML keeps its name if it ends in `.html` or `.htm`; otherwise `.html` is added.
  - A path ending in `/` becomes `index.js` or `index.html` in that folder.
  - An inline script takes the page's file name with `.inline-N.js` in place of its extension, N counting from 1 in document order. When a newer version of the page has fewer, the extra files are emptied, so no stale script looks current.
- **Same file:** the same path with a different query maps to the same file, and a new body is a new version.
- **No collisions by design:** every file ends in `.js` or `.html`, so a page at `/a` (`a.html`) and a script at `/a/b.js` (`a/b.js`) don't collide. Paths that differ only in case share one file on macOS; that's accepted.
- **`README.md`** is written once, when the mirror is created, in at most ten lines, for an agent that finds the folder before it knows px:
  - what the folder is, and its instance (`--mirror DIR` hides the name);
  - the rules above, and that HTML is mirrored only when a browser loaded it as a page;
  - old versions with `git log --oneline -5 -- <file>` and `git show <commit>:<file>` (a checkout would leave an old file looking current);
  - `px -i NAME static info <file>` for the requests behind a file;
  - `rg -o '.{0,80}X.{0,80}'` for minified lines.

**Confinement** (hostile input). Go decodes `%2f` in `URL.Path`, so `/..%2f..%2fLibrary%2fLaunchAgents%2fx.plist` would land outside the folder.
- Build each path by splitting `URL.EscapedPath()` on `/` and unescaping each segment.
- Skip the file, and count it, if a segment other than the last is empty, or any segment is `.`, `..`, `.git` in any case, contains `/`, `\` or NUL, or is over 255 bytes.
- Write only through `os.Root` on the mirror folder. A write that fails, such as a file where a folder must go, is skipped and counted.

**Versions**
- The mirror folder is a go-git repo with one committer goroutine.
- When no mirror file has changed for 5 s, or at most 60 s after the first change, commit every changed file in one commit, with `AddWithOptions{SkipStatus: true}` per path. Without SkipStatus, go-git re-hashes the whole worktree on each Add.
- The commit message lists each path with its px request id.
- Every file is versioned, pages and inline scripts included. Record each version in `static_versions` with its commit hash.

**`px static info FILE|URL`** prints:
- the URL, the current request id and body hash;
- the versions (commit, request id, time);
- **loaded by:** each distinct (label, `Sec-Fetch-Dest`, `Referer`) among the requests that fetched the file, once, with the Referer compared without its query.
  - Chrome sends a full Referer only for a same-origin load: the page's URL, or for a module import the importing script's URL.
  - A cross-origin load, even from a sibling subdomain, carries only the origin, printed as `origin https://host` and never as a page.
  - No Referer means nothing is shown. Nothing is guessed.
- **loads:** the mirrored files whose requests had this file's URL as `Referer`.

It is all read from history when asked, and nothing extra is stored.

## Chrome extension (`extension/`)

The simple way to send a Chrome profile's traffic through px. One profile serves one target (Decision 1), so the popup has one port, not a list.

It keeps what the user likes in the Caido Chrome extension (v0.1.2), traced in its code:
- the one-click switch: on is `chrome.proxy.settings.set({value: {mode: "fixed_servers", rules: {singleProxy: {scheme: "http", host, port}}}, scope: "regular"})`;
- re-applying the setting when storage changes and when the service worker starts;
- the `ON` badge;
- a reachability check.

It drops Caido's list of entries, its colors, its port auto-detect, its host field and its Test button.

The px extension:

- MV3, plain JS, no build step, at most about 150 lines including the popup.
- Permissions: `proxy`, `webRequest`, `webRequestAuthProvider`, `storage` and `alarms`; host permission `<all_urls>`.
- **Popup:**
  - the label, checked against the label rule as it is typed. A new profile starts with a random `adjective_noun` name, like Docker's container names (`brave_otter`), picked once and kept;
  - a port field;
  - an on/off switch, on by default;
  - "Browse directly while px isn't running", off by default.

  The proxy is always `127.0.0.1:PORT`. When the popup opens, it calls `GET http://127.0.0.1:PORT/` and shows the instance name px returns, or `nothing answers on 127.0.0.1:PORT: run px ps, then px start NAME`. Changing the port while on applies at once.
- **Background:**
  - Sets the proxy as above, with no bypass list, since Chrome already sends loopback addresses direct.
  - Off is `chrome.proxy.settings.clear({scope: "regular"})`. Caido's `{mode: "system"}` would override another proxy extension and leave it showing ON while traffic goes direct.
  - Answers `webRequest.onAuthRequired` (`asyncBlocking`) only when `isProxy` is true and the challenger is `127.0.0.1:PORT`, with `{username: label, password: "px"}`. It answers each request id once, then cancels, so a rejected label can't loop.
  - **Fallback**, only while on and "browse directly" is ticked: when `GET http://127.0.0.1:PORT/` doesn't return px's answer within 2 s, the extension clears the proxy setting, so the profile browses directly and px sees nothing. It checks when the setting changes or the worker starts, when a request fails with `net::ERR_PROXY_CONNECTION_FAILED` (a failed `GET` page load is then reloaded directly), on each page load while direct, and every 30 s (`chrome.alarms`). The page load that finds px back still goes direct; the next request goes through px. Unticked, a stopped px makes pages fail, so nothing goes around px unseen.
- **Storage:** `chrome.storage.local`, so each profile keeps its own label, port and switches.
- **Label changes:** Chrome caches proxy credentials, so a new label applies only after quitting Chrome (⌘Q) or opening `chrome://restart`, which restarts every profile. Closing the windows isn't enough on macOS. The popup says so under the label field.
- **Badge:** `ON` while traffic goes through px, `DOWN` while the fallback browses directly (the tooltip says why), empty while off. Chrome fits only about four characters, so a label wouldn't fit.
- **Install:** `chrome://extensions`, Developer mode, Load unpacked on the `extension/` folder of the px clone, documented in the README.

## Skill (`skills/px/SKILL.md`) and README

An Agent Skills file (`name`, `description` frontmatter) of at most 150 lines. It gives the goal of each workflow with a worked example:
- start or join an instance (`px ps`, then `-i NAME` on every command when several run), then run `eval "$(px env --label me)" && curl …` in the same shell command (an agent's shell may not keep variables between calls);
- read only what's needed: `--resp --head` for status and headers, `--header RE` for one header in full, `--body` for the body alone, `px body ID | jq …` for a field of a JSON body;
- find a chat request and read its SSE text (list the paths, then pick one);
- catch the request a click causes: note the newest id (`px ls --ids --limit 1`) before asking for the click, then `px ls --after-id ID --follow 60s`;
- replay with one change: `px curl ID > /tmp/r.sh`, edit it (or the `exports/<id>.body` file it names), run it. For many replays in one session, run `px curl ID --config /tmp/r.curlrc` once, then `curl -K /tmp/r.curlrc …` with the changes; its jar keeps the cookies current;
- read WebSocket frames, and save them all with `--max` and a redirect;
- find which page loads a JS file;
- read the mirror: where it is (`px static ls` names it), its layout rules (the same as its README.md), old versions with `git log` and `git show`, and long lines with `rg -o '.{0,80}X.{0,80}'`.

It also says:
- the small-output rules, and that `px body` always goes to a pipe or a file;
- quote every regex;
- never stop an instance you didn't start, since Chrome and other agents share it.

The CLI must be usable without the skill: `--help` alone should be enough.

The README covers people:
- **Install:** `go install ./cmd/px` in the clone, with `$(go env GOPATH)/bin` on PATH. Keep the clone, since each profile loads `extension/` from it.
- **Trusting the CA**, in one of two ways:
  - in the keychain with the command `px ca` prints, which asks for the password and makes every app on this Mac trust px;
  - for a dedicated Chrome only: `open -na 'Google Chrome' --args --user-data-dir=DIR --ignore-certificate-errors-spki-list=HASH`, then Load unpacked inside it. The flag works only together with `--user-data-dir`.
- **The extension.** Disable Caido's extension in a px profile.
- **After a reboot or `px stop`,** pages in that profile fail with a proxy error until `px start NAME`. `px ps` lists names and ports.
- **Freeing space:** `px ps` (store size), `px stop NAME`, `px prune -i NAME --before 7d`, `px start NAME`.
- **The mirror:** its git history keeps every page version.
- **Cleanup:**
  - Delete a target: `px stop NAME`, then remove `~/.px/instances/NAME` and any `--mirror` folder.
  - Uninstall: stop each instance, run the removal command `px ca` prints, delete `~/.px` and the binary, and remove the extension in each profile, which also clears its proxy setting.

## Dependencies

The Go 1.27 standard library, plus:

- `modernc.org/sqlite`: it met every budget in a measured review once rows were narrow, and it is in the module cache.
- `github.com/klauspost/compress` (zstd)
- `github.com/andybalholm/brotli` (decode only)
- `github.com/evanw/esbuild`
- `golang.org/x/net` v0.45.0 or later (html only)
- `github.com/go-git/go-git/v5`
- **Tests only:** `github.com/coder/websocket` (a WebSocket peer with permessage-deflate) and `github.com/chromedp/chromedp` (drives Chrome for Testing in gate 4).

Build with `CGO_ENABLED=0` into a single binary. Anything else needs the user's OK.

## Out of scope

- Intercept or edit, match & replace, send/replay, any web UI
- HTTP/3 or QUIC; h2 extended CONNECT WebSockets; request trailers on h2
- Source maps (fetching or unpacking)
- A stored load graph, and any guessing of a file's page
- Packing or compressing stopped stores
- A Firefox extension; upstream proxy chaining; scope configuration
- Any jxscout integration (starting it, feeding it, reading its files). The built-in mirror replaces it.
- Byte-exact HTTP/1.1 header framing (Go normalizes header case and order)
- Labeling Java tools (Java refuses Basic proxy auth on CONNECT)
- Any change to other tools on this machine, or to the user's Chrome profiles and keychain

## Build order

Commit after each step, with its tests passing.

1. CA, listener, labels, CONNECT and MITM, passthrough, streaming, nothing changed in transit, the writer and body store, startup recovery, and `ls`, `show` and `body`. This is the first usable proxy.
2. `start`, `stop`, `ps`, `env`, `curl`, `hosts`, and the SSE views.
3. WebSockets.
4. Gate 3 and BENCH.md.
5. Mirror files, then versions, then `static info`.
6. `prune`.
7. Extension, gate 4, skill and README.

## Acceptance gates

All of these must pass, with their output shown.

**1. Build.** `go vet ./...`, `go test -race ./...` (unit tests) and `CGO_ENABLED=0 go build ./cmd/px` pass.

**2. End to end** (`go test -tags e2e ./...`)
- px runs as a subprocess built without `-race`, against local TLS test servers (h2 and HTTP/1.1), with a temporary `PX_HOME` and random ports. Each test shows:
- **SSE:** 20 events 200 ms apart each reach curl and a Go client through px within 100 ms of being written. History holds the body byte for byte. Mid-stream, the request shows as `pending` with the body so far. `px show --sse-text --sse-path …` prints the joined text, and with no path it lists the candidates.
- **Passthrough:**
  - an h2 client reaches the server over h2, and an HTTP/1.1 client over HTTP/1.1;
  - a client offering h2 to an HTTP/1.1-only server ends up on HTTP/1.1 on both sides;
  - when the upstream sends `Connection: close` after each response, or GOAWAY, later requests in the same tunnel still succeed.
- **Nothing changes in transit:** an echo server sees exactly what the client sent. Nothing is added (`User-Agent`, `Accept-Encoding`, `X-Forwarded-For`), and `/a|b^c?x=%zz;y=1&z=2` arrives as-is. A response with no `Content-Type` or `Date` reaches the client without them.
- **Failure and protocol details:**
  - a failed dial is a 502 row with state `error`;
  - response trailers arrive;
  - an h2 echo works full duplex.
- **WebSocket:** 100 text and binary frames each way with permessage-deflate and context takeover, using `coder/websocket` as the peer. They are recorded in order, and `px show --ws` prints them decoded.
- **Encodings:** for gzip, br and zstd responses, the stored bytes match the server's (SHA-256), and `--resp` and `px show` see the decoded text.
- **Labels:** no credentials gets a 407 with the hint; the label is recorded; `--label` filters on it. The `px env` lines route curl, Node and Python through px with the label; without `--label`, `px env` keeps `PX_LABEL` or picks a random `adjective_noun`, the same words as the extension's.
- **Crash:** `kill -9` mid-stream, then restart. The row is `aborted` with its partial body, and `tmp/` is empty.
- **Mirror:** a test site with an external script, a module import, an `import()` chunk, inline scripts and a cross-site script produces:
  - the files at the paths the layout rules give, formatted, with README.md at the root. The site includes `/` (`index.html`), a page at `/a` beside a script at `/a/b.js`, and a script served without `.js`;
  - `static info` showing the right Referers;
  - one commit for a burst of changes.

  Hostile input: `..%2f` and `.git` paths are skipped and counted, with nothing written outside `static/`; 1 MB of `!` as JS doesn't stop the daemon.
- **CLI:**
  - `px curl` output, run as-is, repeats the request (the echo server compares);
  - a `--config` replay sends the recorded cookies, and a cookie the server sets reaches the next replay through the jar;
  - every `--help` has examples and stays within its line limit;
  - `show --head`, `--body` and `--header RE` each print only their part, on either side; `--header` prints a 2 KB CSP whole;
  - **the output budget holds.** A test runs every command with default flags against a store of worst cases: a 50 MB text body, 300 headers of 8 KB, 100k WebSocket frames, a 1.45 MB SSE stream, 10k hosts and 10k mirrored files. It fails if any command except `px body` and `px curl` prints more than 10,000 characters to stdout, or cuts something without saying how to get the rest;
  - `eval "$(px env --label t)" && curl …` doesn't run curl when `px env` fails;
  - `px start` on a saved port that's in use exits 2 with the fix;
  - `--follow 2s` returns;
  - `prune` refuses a running instance and works on a stopped one;
  - `ca --import` works;
  - lists default to 20.

**3. Load** (`go test -tags load ./...`, numbers written to BENCH.md)
- Clients use keep-alive. Without it, two hops of TIME_WAIT at this rate exhaust the Mac's 16,384 ephemeral ports.
- 500 requests/s for 60 s, mixed sizes, while 20 `px ls` processes with filters run in parallel against the same instance:
  - no request is lost: the store's count equals the number sent;
  - no CLI gets a "database is locked" error;
  - p50 overhead under 5 ms, measured as the same keep-alive client and server, direct versus through px, in the same run.
- A 500 MB response streams through while px stays under 150 MB RSS, and downloading it a second time adds no body file.
- A synthetic store of 1M requests, with at least 3 KB of headers per request and about 300 hosts:
  - `px ls --host RE --limit 20` and `px ls --since 1h --limit 20` each under 200 ms;
  - `px ls --path RE --limit 20` under 1 s, with a regex that matches nothing, so it scans everything.
- If a budget is missed, make one focused optimization pass. Then write the real number in BENCH.md, say it was missed, and move on. A near miss is a report, not a reason to keep tuning.

**4. Real Chrome**
- Use the private copy of Chrome for Testing at `.chrome/Google Chrome for Testing.app` in the repo (gitignored; copied from Playwright's cache, which other agents share). Branded Chrome 137 and later ignores `--load-extension`. Launch it with chromedp's exec allocator, a new temporary `--user-data-dir` per run and `--remote-debugging-port=0`; never attach to a running browser, kill Chrome by name, or open URLs in the default browser. Drive it with chromedp: a temporary `--user-data-dir`, `--load-extension=extension`, and `--ignore-certificate-errors-spki-list=<px ca hash>`.
- Chrome sends loopback addresses direct and leaves name resolution to the proxy, so serve the test page on this Mac's non-loopback IP, or use a public SSE endpoint.
- It shows:
  - a new profile's label is a random `adjective_noun`, and the extension is on with the fallback off;
  - the popup shows the instance name, and with px stopped it shows the `px start` hint;
  - with px stopped and the fallback off, a page fails with `ERR_PROXY_CONNECTION_FAILED` and the proxy stays set;
  - with the fallback on, a page loads directly while px is stopped (badge `DOWN`), the next page load after px starts sets the proxy again (badge `ON`), and a page load that fails because px stopped is reloaded directly;
  - the traffic carries the label;
  - a page streaming SSE shows its tokens one by one while px records them.
- Evidence in the reply: `px ls`, `px show --sse-text --sse-path …`, and a screenshot or timing log.
- Never use the user's own Chrome, profiles or keychain.
