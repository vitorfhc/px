# px: spec

px is a small, fast, self-contained HTTP(S) proxy and CLI for AI agents doing security testing. It forwards traffic without breaking streams (SSE, chunked bodies, HTTP/2, WebSockets) and without changing it. It records everything in a store per target and answers history queries with regex filters, in output short enough for an agent's context. It also mirrors the JS and HTML it sees into a formatted, git-versioned folder.

It replaces Caido and Burp for agents. It does not intercept, has no UI in the proxy (`px ui` is a separate read-only viewer), and depends on no other tool. Agents use the CLI; a person uses the same CLI and the Chrome extension. Chrome is the main traffic source, and agents add curl and other programs.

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
- **Data goes on stdout, notes on stderr,** one line each: the target used, `20 shown, more: --before-id 4790`, `0 matches`.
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

1. **One daemon, one port, a store per target.** px runs once per `PX_HOME`, on `127.0.0.1:8090`, and serves every target. Each target has a name and a folder holding everything about it. A Chrome profile serves one target. (Until 2026-12-12 px ran one daemon per target on its own port; the user changed this so clients deal with one port. Since 2026-12-24 the Chrome extension also has a control port, `127.0.0.1:8089`: clients still send traffic to one port.)
2. **Target and label in the proxy credentials.** The proxy username is the target and the password is the label. The target picks the store; the label says who sent a request, and tells browsers, accounts or test runs apart within a target (account isolation, separate tests). px answers 407 to a client that sends no credentials, a target it doesn't have, or a bad label. The Chrome extension sends its profile's target and label, which stay fixed until Chrome restarts.
3. **Store everything in full, losslessly.** No size cap and no skipped types. Bodies are stored as the wire bytes: after chunked transfer decoding, before content decoding (still gzip, br or zstd). Each distinct body is stored once, keyed by SHA-256 and zstd-compressed. px decodes for display and search.
4. **WebSockets** pass through, and every frame is recorded.
5. **No rewriting, no intercept, no send/replay.** px changes nothing in transit. `px curl <id>` prints an equivalent curl command, and agents send with curl through px.
6. **Exact protocol passthrough.** The client's protocol is kept to the server: h2 stays h2 and HTTP/1.1 stays HTTP/1.1.
7. **Filters are flags with RE2 regex values,** and every flag must match.
8. **SSE is shown as events, and as joined text** from a JSON path the agent names.
9. **Lifecycle:** `px start`, `stop` and `ps`, plus `serve` in the foreground. `px target add NAME` adds a target, even while px runs; px never creates one from traffic, so a typo can't scatter it.
10. **Targets by name,** chosen with `-t NAME` or `PX_TARGET`. If only one exists, it is the default. Every command that reads a store says which target it used.
11. **Own CA, shared by all targets,** with an option to import another cert and key.
12. **A built-in mirror, on by default** (`--no-mirror` turns it off). It is px's own minimal replacement for jxscout and runs for each target. It works from a bounded queue with CPU limits, formats JS with esbuild (in a child px process), extracts inline scripts, and versions every file with go-git (one commit of all changed files after a quiet period). Its folder reads like the URLs (`<host>/<path>`), with as few naming rules as possible and a README that states them. "What loaded this file" is read from the `Referer` header in history when asked. There are no source maps.
13. **Everything about a target lives in its folder:** one SQLite database (traffic tables plus separate mirror tables) and `target.json`. No database is shared between targets.
14. **Disk:** `px prune` deletes old traffic. Nothing packs or compresses stopped stores.

## Layout

`PX_HOME` defaults to `~/.px` and is created with mode 0700, since it holds every cookie px sees. No path outside it is hardcoded.

```
~/.px/ca/ca.crt ca.key leaf.key      CA, and one key shared by all leaf certs (keys 0600)
~/.px/lock                           flock held by the daemon (its pid inside); holding it is what "running" means
~/.px/px.json                        the last run: port, no_mirror, ext_port and ext_token (keys px ext; mode 0600)
~/.px/px.log
~/.px/targets/<name>/target.json     mirror dir; the file is what makes a target
~/.px/targets/<name>/px.db           traffic and mirror tables
~/.px/targets/<name>/bodies/ab/<sha256>.zst
~/.px/targets/<name>/tmp/<id>.part   body of a request still streaming, raw
~/.px/targets/<name>/exports/        body files written by px curl
~/.px/targets/<name>/static/         mirror (a git repo); px target add NAME --mirror DIR moves it
```

Target names match `[A-Za-z0-9._-]{1,64}`, and aren't `.` or `..`. Names that differ only in case are one name, on every system: macOS folders ignore case, so `Acme` would open `acme`'s store a second time. `px target add Acme` beside `acme` exits 2 naming `acme`, and the proxy's 407 and `-t Acme` say so too.

- `serve` moves each `~/.px/instances/<name>` left by the one-daemon-per-instance px to `targets/<name>` once, keeping its traffic and mirror setting. It writes `target.json` before moving the folder, so a crash leaves the folder in `instances/` for the next start. An old daemon still holding its instance's lock stops the move with exit 2, and an old `px prune` holding it asks to wait. An instance it can't move stays, with a fix in px.log, and the others still move: one whose name isn't a valid target name, and one whose name a target already has, names that differ only in case included (px.log gives the `mv` that keeps it as a new target, `NAME-old`). `px start` then says some weren't moved. Files in `instances/`, such as macOS's `.DS_Store`, are no instance: they are ignored, and removed with `instances/` once no instance is left.

- The first command that needs the CA creates it, `px ca` included. Its common name is `px CA`, so a person can find it in Keychain Access.
- `start` and the mirror run px itself through `os.Executable()`, never through PATH.

## Proxy

**Listener and requests to px itself**
- Listen only on `127.0.0.1:8090` (8080 is Caido's default). `--port N` on `start` or `serve` changes it for that run only, for tests and clashes; px.json records it so CLI commands find the daemon, and the extension follows it over the control port.
- A port that won't bind is an error: `px: port 8090 is in use: px ps, or px start --port N`, exit 2. px never moves to another port by itself.
- `serve` writes px.json with its port as soon as it holds the lock, so `px env` and a second `px start` never hand out the last run's port while targets open; `px start` prints only once px answers. It opens every target before listening (store, writer, mirror), and `px start` waits as long as that takes, saying so on stderr after 15 s; a px that listens gets 15 s to answer. A target that fails to open is logged and skipped, so one broken target doesn't stop the others; its requests get 502 with the error. A target added while px runs opens at its first request; a name with no folder isn't remembered, so `px target add` needs no restart.
- The daemon ignores `HTTP(S)_PROXY` and similar variables, so its own upstream traffic never loops back into px.
- **Direct requests** to px's own port (origin form, not proxied) are answered only when `Host` is `127.0.0.1:PORT` or `localhost:PORT`. `GET /` returns `{"px":"<version>","port":N,"pid":N,"targets":["<name>",…]}` with no credentials needed. Anything else gets a 400.

**Target and label**
- Read `Proxy-Authorization: Basic`. The username is the target, a name px has. The password is the label: at most 64 characters of `[A-Za-z0-9._+-]` (an `@` breaks curl's proxy URL).
- Otherwise answer `407` with `Proxy-Authenticate: Basic realm="px"`, and a one-line hint in both the reason phrase and the body that fits the case: without credentials `curl -x http://acme:me@127.0.0.1:8090 …` or `eval "$(px env -t acme --label me)"`; for an unknown target `px has no target X: px target add X`; for a bad label, the label rule. A target whose store fails to open gets a 502 with the error.
- After the 407, px ends its side of the connection and reads what the client still sends, for up to 2 s and 64 MB, before closing. Closing with unread bytes sends a reset, which can beat the 407: Python's `requests` sends its whole body before it reads, and got only the reset.
- curl over HTTPS shows only `CONNECT tunnel failed, response 407`, so `px --help` quotes that message and its fix.
- A CONNECT's target and label apply to every request in its tunnel. Never forward `Proxy-*` headers.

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

  It survives `Connection: close` and GOAWAY; binding one client connection per tunnel does not (shown in a test run). Call `CloseIdleConnections` when the tunnel ends, and set `IdleConnTimeout` (90 s) on every upstream transport: that call skips a connection with an h2 stream still open, and nothing else would close it. Don't use x/net/http2: Go 1.27 keeps its own h2 internally.
- **Failed dial:** finish the client handshake as http/1.1, or h2 for a client that offers only h2 (gRPC), and answer each request with a 502, recorded with state `error`, so dead hosts stay in history. On HTTP/1.1 the 502 carries `Connection: close`, so the client's next request opens a new tunnel. Each request dials again, offering the client's protocol, unless the last dial failed under a second ago (requests at once share one dial), so a host that comes back is reached in the same h2 tunnel.
- **First request on the handshake's connection:** the client may send it after the server has closed that idle connection (Chrome preconnects; a server with a 1 s `ReadHeaderTimeout` against a client idle for 2 s gave `502 px: EOF`). Go retries only on connections it reused. Nothing reads the connection while it waits for that request, so px can't tell when it dies (the server's idle close, a network change): it waits 2 s, then px closes it and the first request dials anew. A client that takes longer pays one more dial; a connection that died waiting would cost a request px can't send twice. Within those 2 s, before the first request on h1, a 1 ms read tells whether the server has closed it; then px dials anew (an h2 server sends SETTINGS first, so h2 skips the check). When a request on that connection still fails before any response byte and px still has the whole request (no body, or a body not yet read), send it once more on a fresh connection, but only if it is idempotent or was never written, as Go does: a server may have acted on a POST before the connection broke. A request with a body counts as never written only until px begins to read that body: the transport sends the request's head before it reads the body, so after a read that gave no bytes (an empty body of unknown length, or one that fails at its first byte) the server may have the head, and only an idempotent request goes again.
- **Dead pooled connections:** after a network change pooled upstream connections can be dead while Go still holds them, and Go's h2 client doesn't retry the failed write. When a request with no body fails with a write error, send it again if it is idempotent (GET, HEAD, OPTIONS, TRACE) or was never written. Only h2's `WroteRequest` trace proves the server has a request; h1 fires it before the flush. A write error can still come after the server has the request: the h2 read loop failing to ack a PING aborts every stream with that error. Each failure closes its connection and the next pooled one may be dead too, so try up to 6 more times. A request with a body gets the 502: px streamed its body and has nothing to replay. One exception: when no try got a connection, nothing of the request was sent (the handshake's h2 connection died in its 2 s and the preface failed to write, `px: write …: broken pipe`), so px sends it once more, body and all, on a connection it dials anew.
- **The 502 for a request that failed upstream** has a one-line text body, `px: <the error>`, with ` (tried N times)` after it when px sent the request more than once, so a report of that page says whether px retried. It doesn't name px's version: a page's script can read this body, and the version would tell a hostile site which px its visitor runs. The record keeps the error alone.
- **A status outside 100–999** gets the same 502, naming the status: Go's server panics when asked to write one.
- **A failed request keeps its body** (Decision 3). The transport reads a body only as it sends it, and not at all after a failed dial, so before the 502 px reads the rest of the client's body into the record: for up to 2 s and 64 MB, so a slow or endless body can't hold the 502 back. A client still waiting for 100 Continue isn't asked for its body.
- **Loopback and link-local:** refuse dials to them unless the requested host is literally `localhost`, `127.0.0.1` or `::1`. Behind a proxy, Chrome lets px resolve names, so without this a hostile page could reach the tester's local services through DNS rebinding. The check is on the address dialed, in any form: with a zone too (`fe80::1%lo0`, as mDNS names give on macOS), and one that doesn't parse is refused.

**Nothing changes in transit** (Decision 5). Go changes requests and responses unless told not to; the earlier review saw each of these.
- The upstream gets:
  - the request target exactly as received, not re-escaped, with the query untouched (Go turns `/a|b^c` into `/a%7Cb%5Ec` and drops a query it can't parse, such as `?x=%zz`). That includes:
    - a path starting with `//`: as `URL.Opaque` Go would send it in absolute form, so it goes as `Path` and `RawPath`, unless Go would escape it, and then in absolute form, which servers must accept;
    - absolute form inside a tunnel, forwarded as received. Go's server has already set `Host` from its authority and dropped the `Host` header, so that one is lost;
    - `OPTIONS *`: the server sets `DisableGeneralOptionsHandler`, or Go answers it itself and nothing is recorded;
  - the received headers minus `Proxy-*`, and the request's trailers.
- px adds nothing upstream: no `User-Agent`, no `Accept-Encoding`, no `X-Forwarded-*`. `httputil.ReverseProxy` changes `X-Forwarded-For`, so don't use it as-is.
- The client gets only the upstream's headers. When the upstream sent no `Content-Type` or `Date`, set them to nil so Go doesn't add them.
- **Expect: 100-continue** (HTTP/1.1). Go's server sends 100 Continue as soon as the body is read, so the transports set `ExpectContinueTimeout` (1 s), and px forwards the server's 100 and reads the body only after it, or once that second has passed. When the server answers with a final status first, Go's transport would still send the body to keep its connection; px fails that read instead, so the client gets no 100 and the server no body.
- **1xx responses** (103 Early Hints) reach the client from `Got1xxResponse`, their headers removed again before the final response; not to an HTTP/1.0 client, nor once Go's server may be writing its own 100 Continue on the same connection (an Expect body read after the 1 s wait).
- Go's server still normalizes HTTP/1.1 header case and order, and rejects malformed requests; that's accepted.
- Go's client changes a few requests too. Fixing that would mean writing an HTTP/1.1 client, so it's accepted:
  - a request without a body gets `Content-Length: 0` if it is a POST, PUT or PATCH (many servers expect one), and none otherwise, whatever the client sent;
  - only the first `User-Agent` goes, and none when it is empty: Go writes that header itself, on h1 and h2;
  - HTTP/1.0 goes out as HTTP/1.1, the only version Go writes, with `Host` set to the dialed host and port when the client sent none;
  - on h2, Go's server drops `Expect: 100-continue` and sends the 100 itself when the body is read, so an h2 server never sees it.

**Streaming**
- Forward every chunk and flush it as soon as it is read, for every response and not only SSE.
- HTTP/1.1 requests use `ResponseController.EnableFullDuplex()`; h2 is full duplex already.
- Response trailers are kept.
- When the server breaks off mid-body, the row ends as `error` and px breaks off the client's body too (it closes the h1 connection, or resets the h2 stream), so a cut-off response never looks complete.
- Body bytes go to the `.part` file inside the copy loop, and nothing in that loop waits on SQLite.

**In-progress rows**
- Allocate the id and queue the row under one lock, so rows reach the database in id order. Insert at request start as `pending`.
- Update when the response headers arrive (status, headers, time to first byte), and finish with `done`, `error` or `aborted` plus size and duration.
- While a response streams, its body grows in `tmp/<id>.part` (raw), and `px show` and `px body` read it there.

**WebSockets** (an HTTP/1.1 Upgrade)
- After `101`, relay the bytes both ways untouched while parsing frames for the record: direction, opcode, length, time and unmasked payload.
- A side that ends cleanly half-closes the other side's write (FIN, or a TLS close_notify) while the other direction carries on, so a client can send its last frame, shut down its write and still get the reply. Both close once that direction ends too, or after 30 s without a byte.
- permessage-deflate is decoded one direction at a time, in order, keeping the window. Chrome uses context takeover, so each message depends on the ones before. A message that inflates to more than 20 MB is recorded compressed, as it came: 1 MB can hold 1 GB, and a full disk stops px. px decodes on without storing it, up to 1 GB, to keep the window; past that, later messages in that direction are recorded compressed too.
- A message the socket's end cuts short isn't recorded, and leaves nothing in `tmp/`.
- px uses the standard h2 server, which does not advertise extended CONNECT, so Chrome opens WebSockets over HTTP/1.1.

**Decoding** for display and search: gzip, deflate, br and zstd, including stacked encodings. A body that fails to decode is shown as bytes, with a note.

## Storage

**`px.db`** (`modernc.org/sqlite`, WAL, `synchronous=NORMAL`)
- One writer goroutine per target owns that store's write connection (`_txlock=immediate`) and batches every 100 ms. Everything px writes to the store goes through it, mirror tables included.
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
- Indexes: whatever the budgets need. A host regex runs over the distinct hosts first, then uses the index. px lists them by seeking from each host to the next in the host index (2 ms for 2,081 hosts in 2.5M requests). `SELECT DISTINCT host` does so only when the statistics say 12 rows per host or more: on that store, sampled ones said 10 where there were 1,200, and it read the whole index in 130 ms.
- **Filters that match few rows** must not read the whole table, 16 s with a cold cache on 2.9M requests. `--pending` uses `seq=0`, and `--sse` and `--ws` a partial index on `kind`, which px builds once per store, in one such read. `--since`, newest first, stops at the oldest id of the period, then looks in the time index for older ids, stored before the clock was set back. That look costs 1.5 s for a period of 2.5M requests, so px skips both when the period is larger than what they save: the ids before it, or 200,000 when a host, kind or pending filter has its own index. The rest (`--path`, `--status` and others) do read the table: once one page of `px ls`, `px hosts` or a `px ui` search has taken 100 ms, eight readers fetch the rows ahead of it into the file cache until the page is read, which takes 3 s in all. `--follow` polls by the `seq` index whatever the filter.
- **Statistics:** on opening a store and every 30 s, the writer runs `ANALYZE requests_host` if the store has rows and no statistics, or has grown more than tenfold since they were taken. Commits wait while it reads the index (128 MB on a store of 1M requests), so statistics from 100,000 rows or more stay for good. No other index needs any, and a bare `ANALYZE` also counts `headers`: 4.6 GB on the same store.
- **Request count:** ids go up by one, so the number of requests is the highest id less the ids no row has anymore, which `meta` holds as `gone`. The writer counts the rows to set it the first time it opens a store, and a trigger adds each row deleted. So the count stays right when an older px, which knows nothing of it, records or prunes in the same store. `px ps` counts the rows only in a store without `gone`, one that only older versions have opened: `COUNT(*)` reads a whole index, 1.2 to 1.7 s for 2.9M requests each time it has left the page cache, which took under two minutes on a busy Mac.
- **Regex:** register a SQLite function per query, with the compiled pattern captured.

**Bodies**
- While streaming, write the raw bytes to `.part` and compute the SHA-256.
- At the end, if the hash is new, compress with a pool of reused zstd encoders (`WithEncoderConcurrency(1)`) into a temp file, flush it, and rename it to `bodies/<2 hex>/<sha256>.zst`. The flush only has to put the bytes on disk before the rename, so on macOS it is `F_BARRIERFSYNC`: the response ends after it, and `F_FULLFSYNC` (Go's `Sync`) took 5 ms a body and 56 ms with 16 at once. If the hash already exists, don't write it again. Keeping 100 encoders open while streaming used 168 MB; zstd over bytes already compressed ran at 3.4 GB/s.
- Order of operations: store the body, commit the row, then delete the `.part`. A reader that gets ENOENT on a `.part` re-reads the row once.

**Startup recovery.** Before listening, `serve` opens every target and, for each:
- stores each leftover `tmp/<id>.part` as its row's body,
- marks every `pending` row `aborted`, found by `seq=0`, which has an index. Opening a store reads no row it needn't: reading them all took 15 s of each start on a store of 2.9M requests,
- empties `tmp/`.

`px stop` leaves its part files for this step, so stopping stays fast.

## CLI

**Conventions**
- No prompts, no color unless stdout is a TTY, and no spinners.
- Every command that reads a store prints the target it used on stderr (`px: target acme`).
- `--help` on every command lists its flags with three examples; `px --help` gives each command with a one-line example.
- Errors are one line: what went wrong and the command that fixes it.
- Exit codes: 0 for success, including an empty result; 2 for usage or target errors.
- An empty result prints `0 matches` on stderr, plus a reminder that `--host`, `--method`, `--status` and `--label` match the whole value (`--host '.*\.acme\.com'`) and that `? . + ( [ |` need a backslash.
- `px --help` lists `-t NAME` first, and every command that reads a target takes it. With several targets and no `-t`, the error names them.
- Every regex in a help example is single-quoted, since zsh rejects an unquoted `?` or `*`.
- Flags may come before or after the arguments (`px show 42 --resp`).
- Lists show 20 by default. Lists print no totals, because counting a body regex means scanning everything.
- `ls --json` prints the ls columns, without headers, one object per line.

**Commands**

`px ui [serve|stop] [--port N] [--open]` runs a read-only viewer on `127.0.0.1:8091`, detached like `px start`, with its own lock (`~/.px/ui.lock`) and `ui.json`; GET only, and only for Host `127.0.0.1:PORT` or `localhost:PORT`. Its API needs a token (in `ui.json`, 0600): the page takes it from the `?token=` link `px ui` prints, keeps it in `localStorage` and drops it from the address, and sends `Authorization: Bearer TOKEN` with each call. Not a cookie: cookies ignore the port, so every server on 127.0.0.1 the browser visits would get it. The page's own files hold no data and load without it. It opens each store with `openRead` per request and works with px stopped. It shows a WebSocket's first 500 frames and says how many there are. `px autostart on|off|status` installs LaunchAgents (macOS) or systemd user units (Linux) that run `px serve` and `px ui serve` at login (Linux: at boot, with linger) and restart them on failure, not after a clean stop.

| Command | Does |
|---|---|
| `px start [--port N] [--no-mirror]` | Runs `serve` detached (logging to `~/.px/px.log`), waits until it listens, and prints: address, pid, targets, mirror on or off, and the `px env` line to run. If px is already running, prints the same and exits 0. If `serve` exits before it listens, prints the last line of px.log and exits 2 |
| `px serve [same flags]` | The same, in the foreground (for launchd, tmux or tests). Takes `~/.px/lock`, or exits 2 if another process holds it |
| `px stop` | SIGTERM to the lock holder, then waits for every target's flush. Requests still in flight end as `aborted`. It stops every target, so its help says to stop px only if you started it |
| `px ps [--size]` | A first line saying whether px runs (address, pid), then one line per target: name, requests, store size, mirror files, dropped mirror jobs, last request time. Agents run it to learn whether px is up, so it answers at once on a store of any size: it walks no folder and reads no index of `requests` whole. The request count comes from the highest id and `meta`, and the store size is `-`, with a stderr line naming `--size`. stderr names each target whose `target.json` can't be read, as `px start` and px.log do, and such a target still counts when a command without `-t` looks for the only one. `--size` adds up every file in each target's folder and prints each target as it is done: 38 s for two stores of 970,000 files in all, mostly bodies and the mirror's git objects |
| `px target add NAME [--mirror DIR]` | Creates the target's folder, `target.json` and an empty store. A running px takes it at its first request. On an existing target, `--mirror` is saved and applies when px next opens it |
| `px env [--label L]` | `export` lines: `http_proxy`, `https_proxy`, `HTTP_PROXY` and `HTTPS_PROXY` with the target and label as credentials (`http://TARGET:LABEL@127.0.0.1:8090`); `NO_PROXY` and `no_proxy` set to `localhost,127.0.0.1,::1`; `NODE_USE_ENV_PROXY=1`; `NODE_EXTRA_CA_CERTS`, `REQUESTS_CA_BUNDLE` and `CURL_CA_BUNDLE` set to the CA; `PX_TARGET` and `PX_LABEL`. The target comes from `-t`, `PX_TARGET` or the only one, and must exist; px must be running. Without `--label` it keeps a valid `PX_LABEL`, else picks a random `adjective_noun` like the extension's (`brave_otter`) and names it on stderr: `px: label brave_otter, picked at random: pass --label brave_otter to keep it`. On any error it also prints `false` on stdout, so `eval "$(px env …)" && curl …` stops instead of sending around px (a failed command substitution leaves `eval` an empty string, which succeeds). `--help` says that Java tools can't be labeled (Java refuses Basic auth on CONNECT) and that Go tools need `SSL_CERT_FILE` or their own `-k` |
| `px ca [--import CERT KEY]` | Prints the CA path, the leaf SPKI hash, the macOS trust command (`security add-trusted-cert -r trustRoot -p ssl -k ~/Library/Keychains/login.keychain-db …`) and the command that removes the cert with its trust (`security delete-certificate -t -Z <SHA-256> ~/Library/Keychains/login.keychain-db`; `remove-trusted-cert` would leave the cert behind), without running either. `--import` checks that the key matches and the cert is a CA, and says it applies from the next start |
| `px ls [filters] [--limit N] [--before-id N] [--after-id N] [--follow DUR] [--json] [--ids]` | History, newest first; with `--after-id`, oldest first |
| `px show ID [--req\|--resp] [--head\|--body\|--header RE] [--max N] [--sse\|--sse-text --sse-path P] [--ws]` | One request: the request line, headers and body, then the same for the response. Header values are cut at 200 characters and bodies at 2,000 decoded characters; `--max N` raises both. Each cut gives what is left and the `--max` that prints it. A binary body becomes a one-line summary. Narrower views, each combining with `--req` or `--resp`: `--head` prints only the start line and headers; `--body` prints only the body, still cut; `--header RE` prints only the headers whose name matches RE in full, case-insensitive like `--host`, with their values uncut (`--header 'set-cookie\|location'`) |
| `px body ID [--req] [--raw]` | The whole body on stdout, decoded unless `--raw`, for piping into a file, jq or rg |
| `px curl ID [--direct] [--config FILE]` | An equivalent curl command (see below) |
| `px hosts [filters] [--limit N]` | Distinct hosts with count and the time of the newest request, highest count first. With no filter but the host, the host index alone gives both, 3.4 s with a cold cache on 2.9M requests: reading each row for its time took minutes |
| `px prune (--before DUR\|TIME \| filters) [--dry-run]` | Only while px is stopped (it holds `~/.px/lock` meanwhile, so px can't start). Deletes matching requests, their headers and frames, the bodies `px stop` left for them in `tmp/`, then any body file nothing uses anymore; if the list of those in use can't be read to its end, it deletes nothing. Prints counts and bytes freed. Requires `--before` or at least one filter, and refuses a flag given an empty value, as an unset shell variable gives |
| `px update [--check]` | Moves px to the latest release, by how it was installed: a release binary is replaced after its `checksums.txt` entry matches; a `go install` build is reinstalled at the latest tag; a clone build (clean tree, on a branch with an upstream) runs `git pull --ff-only` and `go install ./cmd/px` there, so it gets that branch, not the tag. Fails when `go install` writes a different file than the running px. `--check` only reports and exits 10 when an update exists. A running px keeps the old version until `px stop && px start`. The daemon looks up the latest release at most daily (`~/.px/latest.json`, no command waits on the network) and `px ps` and `px start` print one stderr line when it is newer, at most once a day per version; `PX_NO_UPDATE_CHECK=1` disables both |
| `px static ls [--host RE] [--path RE] [--limit N]` | Mirrored files: path (relative to the mirror folder, which stderr names), current request id, number of versions, URL last |
| `px static info FILE\|URL [--limit N]` | One file (see Mirror) |

**`px curl`**
- Every header is inline except `Host` (kept when it differs from the URL's host), `Content-Length`, `Connection`, `Accept-Encoding` and `Proxy-*`.
- Adds `--compressed`, `--path-as-is -g`, and the recorded HTTP version.
- The body goes inline only if it is text of at most 2,000 characters whose only control characters are `\n` and `\t`. Otherwise it is saved to `exports/<id>.body` and referenced by absolute path, because an agent retyping a multipart body loses the CRs.
- By default the command goes through px to this target with the caller's label (`PX_LABEL`, else `curl`) and `-k`.
- `--direct` drops the proxy for a portable PoC.
- A HEAD that had a body replays with `-X HEAD`, since curl refuses `--head` with a body; stderr says curl may then wait for a response body.
- A target that ends in a bare `?` (`/a?`) replays as `/a`: rows keep the path and the query, not whether a `?` came with no query, and keeping it would change the schema of every store. That's accepted.
- `--config FILE` writes a curl config instead, for `curl -K`: the proxy, `-k`, and the same headers minus `Content-Type` and `Cookie`.
  - The cookies go to a jar, `FILE.jar`, in Netscape format: the host (the `Host` header's when it differs from the URL's, since curl picks cookies by that), path `/`, secure for https, and session expiry.
  - The config both reads the jar (`cookie = "FILE.jar"`) and updates it (`cookie-jar = "FILE.jar"`). Cookies the server sets or rotates then carry over to the next replay; this Mac's curl 8.7.1 showed it.
  - A jar can't hold every `Cookie` header: curl keeps one cookie per name here, writes `flag` as `flag=`, sends `__Host-` and `__Secure-` ones over https only, and drops cookies with a tab, over 150, or over about 5,000 characters each or 8,190 in all. Then stderr says the replay sends others, and names `px curl ID`.
  - Its help says to add `-H 'Content-Type: …'` with `-d`, because curl otherwise sends form-urlencoded.

**Filters**, all of which must match:
- `--host`, `--not-host`, `--method`: the whole value, case-insensitive.
- `--status`, `--label`: the whole value (`--status '5..'`).
- `--path`, `--not-path`: an unanchored search, which matches if it matches the path alone or the path with its query.
- `--ct`: an unanchored search of the response content type.
- `--since`, `--until`: a duration back from now such as `10m`, or RFC 3339. A negative duration is an error, here and in `px prune --before`, where a time in the future would match everything.
- `--req RE`, `--resp RE`: the decoded headers and body. Each body hash is decoded once per side and query, eight rows at a time, and the scan stops at `--limit`. They don't search WebSocket frames, and `ls --help` says so.
- `--sse` (the response Content-Type is `text/event-stream`), `--ws`, `--pending`.

**`ls` line**, cut to 160 characters with the URL last, so the cut trims the URL:

```
4812  14:03:22  chrome  POST 200  sse  12.4K  3.1s  api.target.com/v1/chat?stream=1
```

- When a row's state isn't `done`, the line shows the state (`pending`, `aborted`, `error`) in place of the duration, so px's own 502 for a failed dial isn't mistaken for the server's.
- stderr then says, for example, `20 shown (newest first). More: --before-id 4790`.
- `--follow DUR` prints matching rows as each reaches a final state, polling `seq`. It starts from `--after-id`, printing first the rows already final after that id (0 for all of them), or else from the moment the command started. It exits after DUR or `--limit` rows. Agents note the newest id before asking for a click, since the click may come before their next command.

**SSE**
- `--sse` prints one line per event: number, time offset, `event=`, `id=` and data. Event lines aren't cut at 160; the whole output obeys `--max`.
- `--sse-text` joins the events' text:
  - when the data fields aren't JSON, it joins them as they are. In a stream that mixes the two, such as a `connected` before JSON events, the larger part decides, and with `--sse-path` one JSON event is enough; stderr counts the events left out;
  - when they are JSON, it joins the string values at `--sse-path` (a key path with array indices ignored, such as `choices.delta.content`);
  - without `--sse-path`, it lists the candidate paths instead, longest total first and cut like a list, each with its event count, total length and a 60-character preview, and guesses nothing. A wrong guess (thinking text, padding fields) would look like the model's reply.
- `--help` gives the fallback: `px body ID | sed -n 's/^data: //p' | jq`.

**`--ws`** lists frames one per line (direction, time offset, opcode, length, payload), and the whole output obeys `--max`. To keep every frame: `px show ID --ws --max 999999999 > frames.txt`.

`px ext` lists the connected Chrome profiles (`PROFILE  TARGET  LABEL  PROXY  FALLBACK  BADGE`), and `px ext set [PROFILE] [--target T] [--label L] [--proxy on|off] [--fallback on|off]` changes one: see **Control port** under Chrome extension. PROFILE is its id or label, needed only when several are connected. `-t` and `PX_TARGET` don't reach it: `-t` is exit 2, so a target meant for reading can't move the user's browser. Exit 2 means nothing changed; exit 1, that the extension didn't confirm. After a change it says how many requests are still open under the old target and label.

## Mirror (on by default)

**Input**
- After a response finishes, queue a job if it is 2xx and is either:
  - JS, by content type, or
  - HTML whose request had `Sec-Fetch-Dest` set to `document` or `iframe`, so fuzzing a single-page app doesn't mirror every path.
- Skip, and count, a body that decodes to more than 20 MB, counted while decoding.

**Queue and limits**
- A bounded channel of 10,000. When it is full, drop the job, add one to the counter `px ps` shows, and never slow the proxy.
- `max(1, NumCPU/4)` workers per target, and at most that many `px fmt` children at once across all targets.
- Skip a job whose file already holds its body hash. A file counts only if it is in the mirror folder, so after `--mirror` moves the folder, or once it is deleted, a body that comes again is written again. A job that was skipped, such as one with an unsafe path, isn't redone for the same (URL, body hash).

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
- **`README.md`** is written when there is none, and rewritten when px's own text changes (a README.md that doesn't start `# px mirror of` is never touched), in at most ten lines, for an agent that finds the folder before it knows px:
  - what the folder is, and its target (`--mirror DIR` hides the name);
  - the rules above, and that HTML is mirrored only when a browser loaded it as a page;
  - old versions with `git log --oneline -5 -- <file>` and `git show <commit>:<file>` (a checkout would leave an old file looking current);
  - `px -t NAME static info <file>` for the requests behind a file;
  - `rg -o '.{0,80}X.{0,80}'` for minified lines.

**Confinement** (hostile input). Go decodes `%2f` in `URL.Path`, so `/..%2f..%2fLibrary%2fLaunchAgents%2fx.plist` would land outside the folder.
- Build each path by splitting `URL.EscapedPath()` on `/` and unescaping each segment.
- Skip the file, and count it, if a segment other than the last is empty, or any segment is `.`, `..`, or what git takes for `.git` (`.git` or `git~1` in any case, either with trailing dots or spaces or a `:` stream, or `.git` with code points HFS+ ignores), contains `/`, `\` or a control character, or is over 255 bytes.
- Write only through `os.Root` on the mirror folder. A write that fails, such as a file where a folder must go, is skipped and counted.

**Versions**
- The mirror folder is a go-git repo with one committer goroutine. px makes it and marks it as its own in `.git/config` (`[px] mirror = true`); a mirror from before the mark is known by px's README.
- A `--mirror DIR` that is a git repo px didn't make is left alone, and the target runs without a mirror, with the fix in px.log: a commit there would take whatever its owner staged.
- Except on Windows, px sets `core.protectNTFS = false` in the mirror, so go-git takes names only Windows reserves, such as `aux.js` or a host `con.example.com`.
- When no mirror file has changed for 5 s, or at most 60 s after the first change, commit every changed file in one commit, with `AddWithOptions{SkipStatus: true}` per path. Without SkipStatus, go-git re-hashes the whole worktree on each Add. The git index stays in memory meanwhile and is written once: go-git reads and rewrites it on each Add, 45 ms a file in a mirror of 25,000. A path go-git refuses is logged, counted and left out, so it can't keep the others out.
- go-git writes each object to a file of its own, 115,000 in a mirror of 8,600 commits. So after a commit, at most once an hour, px has the user's git pack up to 50,000 of them once there are 10,000: at low priority, 60 s and 73 MB, and 473 MB became 152 MB. go-git's own packer holds every object in memory. An object's file goes in the run after the one that packed it, as in git's own background task, so a commit meanwhile finds it either way. Without git, objects stay as they are.
- The commit message lists each path with its px request id.
- A failed commit is tried again with the next change, or after 60 s, and never keeps the target from opening. When px ends before a commit, killed for one, the next start commits every file whose current request has no row in `static_versions`.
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

The simple way to send a Chrome profile's traffic through px. One profile serves one target (Decision 1), so the popup has one target field, not a list.

It keeps what the user likes in the Caido Chrome extension (v0.1.2), traced in its code:
- the one-click switch: on is `chrome.proxy.settings.set({value: {mode: "fixed_servers", rules: {singleProxy: {scheme: "http", host, port}}}, scope: "regular"})`;
- re-applying the setting when storage changes and when the service worker starts;
- the `ON` badge;
- a reachability check.

It drops Caido's list of entries, its colors, its port auto-detect, its host field and its Test button.

The px extension:

- MV3, plain JS, no build step, at most about 260 lines including the popup.
- Permissions: `proxy`, `webRequest`, `webRequestAuthProvider`, `storage` and `alarms`; host permission `<all_urls>`.
- **Popup:**
  - the target, checked against the target rule as it is typed. A new profile has none;
  - the label, checked against the label rule as it is typed. A new profile starts with a random `adjective_noun` name, like Docker's container names (`brave_otter`), picked once and kept;
  - an on/off switch, on by default;
  - "Browse directly while px isn't running", off by default.

  There is no port field: px names its proxy's port over the control port, and until it has, the port is 8090. On install or update the extension removes the `port` key the old popup saved per profile. The popup follows storage while it is open, so a change from `px ext` shows at once; it waits for a pause in typing and leaves a field that isn't valid yet. When the popup opens, and as the target is typed, it calls `GET http://127.0.0.1:8090/` and shows `px target acme on 127.0.0.1:8090`, `px has no target acme: px target add acme`, `type a target: px ps lists them`, or `nothing answers on 127.0.0.1:8090: run px start`.
- **Background:**
  - Sets the proxy as above, with no bypass list, since Chrome already sends loopback addresses direct.
  - Off is `chrome.proxy.settings.clear({scope: "regular"})`. Caido's `{mode: "system"}` would override another proxy extension and leave it showing ON while traffic goes direct.
  - Answers `webRequest.onAuthRequired` (`asyncBlocking`) only when `isProxy` is true and the challenger is `127.0.0.1:PORT`, with `{username: target, password: label}`. With no target it cancels, so pages fail and nothing goes around px. It answers each request id once, then cancels, so a rejected target or label can't loop.
  - **Fallback**, only while on and "browse directly" is ticked: when `GET http://127.0.0.1:PORT/` doesn't return px's answer within 2 s, the extension clears the proxy setting, so the profile browses directly and px sees nothing. It checks when the setting changes or the worker starts, when a request fails with `net::ERR_PROXY_CONNECTION_FAILED` (a failed `GET` page load is then reloaded directly), on each page load while direct, and every 30 s (`chrome.alarms`). The page load that finds px back still goes direct; the next request goes through px. Unticked, a stopped px makes pages fail, so nothing goes around px unseen.
- **Control port:** px listens on `127.0.0.1:8089` too, always the same, so the extension finds px whatever port its proxy has, without scanning (another local program could answer a scan).
  - The extension keeps one WebSocket to `/ext` there. px's first message names the proxy's port. The extension reports its settings and badge on connecting and after each change; it applies one change at a time and answers each once the new proxy setting is in place, so `px ext set` returns with the change live.
  - Settings live only in the extension's storage. px keeps no copy on disk and queues nothing: with px stopped or the profile not connected, `px ext set` fails and says why. Changes set absolute values, so repeating one is safe.
  - Each profile has a random four-digit hex id, kept in its storage, so a changed label doesn't change how `px ext` names it. A copied profile folder has the same id: `px ext` lists both, and `px ext set` refuses to pick one.
  - It connects when Chrome starts, 1 s after the socket ends, on each page load, and every 30 s (`chrome.alarms`), since Chrome stops an idle worker. px's ping every 20 s keeps the worker running while connected. Without the control port, as with an older px, the rest of the extension works the same.
  - px accepts the socket only from a `chrome-extension://` origin, which no page can send, and everything else only with the token in px.json and a loopback `Host`. A site under test can't switch off its own recording. The extension can't tell px from another local program that took 8089 first, and obeys it, as it would one on the proxy's port; the README says so.
  - Only the px whose folder is `~/.px` listens there, so a px run for a test (another `PX_HOME`) can't take over the user's browser. `PX_EXT_PORT` picks another port for px's own tests. When the port is taken, px logs it and proxies as usual, and `px start` and `px ext` say where to look. A server on every address counts as holding it: macOS would let px bind beside it and take its local visitors.
- **Storage:** `chrome.storage.local`, so each profile keeps its own target, label and switches.
- **Target and label changes:** Chrome caches proxy credentials per proxy host and port, so the proxy host is named after a hash of the target and label, `pHASH.localhost` (always loopback): each pair has its own cached credentials, and a changed target or label applies at the next request, without restarting Chrome. The popup says so.
- **Badge:** `ON` while traffic goes through px, `SET` while on with no target (pages fail), `DOWN` while the fallback browses directly (the tooltip says why), empty while off. Chrome fits only about four characters, so a label wouldn't fit.
- **Install:** `chrome://extensions`, Developer mode, Load unpacked on the `extension/` folder of the px clone, documented in the README.

## Skill (`skills/px/SKILL.md`) and README

An Agent Skills file (`name`, `description` frontmatter) of at most 150 lines. It gives the goal of each workflow with a worked example:
- join a target (`px ps`, then `px start` or `px target add NAME` if missing, and `-t NAME` on every command when there are several), then run `eval "$(px env -t NAME --label me)" && curl …` in the same shell command (an agent's shell may not keep variables between calls); a label per identity, such as a test account, keeps its traffic apart;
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
- never stop px unless you started it, since Chrome and other agents share it and it stops every target.

The CLI must be usable without the skill: `--help` alone should be enough.

The README covers people:
- **How it works:** two diagrams, one of clients, px, the sites and the target folders, one of a request's path through px.
- **What an agent sees:** real output from one session, as screenshots and text.
- **Install:** `go install github.com/vitorfhc/px/cmd/px@latest`, with `$(go env GOPATH)/bin` on PATH, or the binary from the latest release. Keep a clone too, since each profile loads `extension/` from it.
- **Releasing:** Conventional Commit prefixes pick the bump; merging release-please's PR ships the release; what the workflow then does.
- **Trusting the CA**, in one of two ways:
  - in the keychain with the command `px ca` prints, which asks for the password and makes every app on this Mac trust px;
  - for a dedicated Chrome only: `open -na 'Google Chrome' --args --user-data-dir=DIR --ignore-certificate-errors-spki-list=HASH`, then Load unpacked inside it. The flag works only together with `--user-data-dir`.
- **The extension.** Disable Caido's extension in a px profile.
- **Targets and labels:** `px start`, `px target add NAME`, then `px env -t NAME --label L` or `curl -x http://NAME:L@127.0.0.1:8090`; labels for account isolation and separate tests.
- **After a reboot or `px stop`,** pages in px profiles fail with a proxy error until `px start`. `px ps` lists the targets.
- **Freeing space:** `px ps --size`, `px stop`, `px prune -t NAME --before 7d`, `px start`.
- **Coming from one daemon per instance:** stop the old daemons; the first `px start` moves each instance to a target of the same name.
- **The mirror:** its git history keeps every page version.
- **Cleanup:**
  - Delete a target: `px stop`, remove `~/.px/targets/NAME` and any `--mirror` folder, then `px start`.
  - Uninstall: `px stop`, run the removal command `px ca` prints, delete `~/.px` and the binary, and remove the extension in each profile, which also clears its proxy setting.

## Dependencies

The Go 1.27 standard library, plus:

- `modernc.org/sqlite`: it met every budget in a measured review once rows were narrow, and it is in the module cache.
- `github.com/klauspost/compress` (zstd)
- `github.com/andybalholm/brotli` (decode only)
- `github.com/evanw/esbuild`
- `golang.org/x/net` v0.45.0 or later (html only)
- `github.com/go-git/go-git/v5`
- `github.com/coder/websocket` (the control port's server side, and a WebSocket peer with permessage-deflate in tests)
- **Tests only:** `github.com/chromedp/chromedp` (drives Chrome for Testing in gate 4).

Build with `CGO_ENABLED=0` into a single binary. Anything else needs the user's OK.

**Releases.** The module is `github.com/vitorfhc/px`, so `go install github.com/vitorfhc/px/cmd/px@latest` works without a clone. `version` in `cmd/px/main.go` and `version` in `extension/manifest.json` hold the latest release. Commit messages follow Conventional Commits (rules in `AGENTS.md`). Each push to main runs `.github/workflows/release.yml`: gates 1 and 2 on an Ubuntu runner, never macOS (with Python's `requests` installed, for the `px env` test), then release-please (`release-please-config.json`, `.release-please-manifest.json`), which keeps a release PR open that bumps both versions and `CHANGELOG.md`. Merging it tags `vX.Y.Z` and creates a draft release; the build job checks both files say X.Y.Z, builds `CGO_ENABLED=0` with `-ldflags "-X main.version=X.Y.Z"` for darwin and linux on arm64 and amd64, attaches `px_OS_ARCH.tar.gz` files and `checksums.txt`, and publishes it.

## Out of scope

- Intercept or edit, match & replace, send/replay, any web UI that writes or sends (`px ui` only reads)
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
The proxy's unit tests run it in-process, so `-race` sees its goroutines: `//x`, absolute form, `OPTIONS *`, request trailers and HTTP/1.0 reach a raw server as sent; Expect against a server that sends 100 late, one that refuses with 413 (the client gets no 100, the server no body) and one that never answers; 103 on h1 and h2; a first request after the server closed the handshake's connection (h1, h2, Expect); a first request after the 2 s, on a connection the server reset, closed or left open, dials anew; a POST with a body whose first connection was dead on arrival is sent once more and recorded whole, and a second dead one gives the 502 that says px tried twice; a POST whose body fails at its first byte reaches the server once, and a GET with an empty chunked body is still resent; a dead host on h1 (`Connection: close`) and h2-only, then back in the same tunnel; a 407 read by a client that sends its whole body first.

**2. End to end** (`go test -tags e2e ./...`)
- px runs as a subprocess built without `-race`, against local TLS test servers (h2 and HTTP/1.1), with a temporary `PX_HOME` and random ports. Each test shows:
- **SSE:** 20 events 200 ms apart each reach curl and a Go client through px within 100 ms of being written. History holds the body byte for byte. Mid-stream, the request shows as `pending` with the body so far. `px show --sse-text --sse-path …` prints the joined text, and with no path it lists the candidates.
- **Passthrough:**
  - an h2 client reaches the server over h2, and an HTTP/1.1 client over HTTP/1.1;
  - a client offering h2 to an HTTP/1.1-only server ends up on HTTP/1.1 on both sides;
  - when the upstream sends `Connection: close` after each response, or GOAWAY, later requests in the same tunnel still succeed.
- **Nothing changes in transit:** an echo server sees exactly what the client sent. Nothing is added (`User-Agent`, `Accept-Encoding`, `X-Forwarded-For`), and `/a|b^c?x=%zz;y=1&z=2` arrives as-is. A response with no `Content-Type` or `Date` reaches the client without them.
- **Failure and protocol details:**
  - a failed dial is a 502 row with state `error`, with the request body recorded (tunnel and plain proxy), and an h2-only client gets one too;
  - response trailers arrive;
  - an h2 echo works full duplex;
  - `OPTIONS *` reaches the server and gets a row.
- **WebSocket:** 100 text and binary frames each way with permessage-deflate and context takeover, using `coder/websocket` as the peer. They are recorded in order, and `px show --ws` prints them decoded.
- **Encodings:** for gzip, br and zstd responses, the stored bytes match the server's (SHA-256), and `--resp` and `px show` see the decoded text.
- **Targets and labels:** no credentials, an unknown target and a bad label each get a 407 with their hint; the label is recorded; `--label` filters on it. A target added while px runs takes traffic at once, into its own store (`px ls -t` sees only its own). With two targets and no `-t`, commands name both. An old `instances/NAME` folder becomes target `NAME` with its traffic, unless its old daemon still runs. The `px env` lines route curl, Node and Python through px with the target and label; without `--label`, `px env` keeps `PX_LABEL` or picks a random `adjective_noun`, the same words as the extension's.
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
  - `px start` on a port that's in use exits 2 with the fix;
  - `--follow 2s` returns;
  - `prune` refuses while px runs and works while it's stopped;
  - `ca --import` works;
  - lists default to 20.

**3. Load** (`go test -tags load ./...`, numbers written to BENCH.md)
- Clients use keep-alive. Without it, two hops of TIME_WAIT at this rate exhaust the Mac's 16,384 ephemeral ports.
- 500 requests/s for 60 s, mixed sizes, while 20 `px ls` processes with filters run in parallel against the same target:
  - no request is lost: the store's count equals the number sent;
  - no CLI gets a "database is locked" error;
  - p50 overhead under 5 ms, measured as the same keep-alive client and server, direct versus through px, in the same run.
- A 500 MB response streams through while px stays under 150 MB RSS, and downloading it a second time adds no body file.
- A synthetic store of 1M requests, with at least 3 KB of headers per request and about 300 hosts:
  - `px ls --host RE --limit 20` and `px ls --since 1h --limit 20` each under 200 ms;
  - `px ls --path RE --limit 20` under 1 s, with a regex that matches nothing, so it scans everything.
- If a budget is missed, make one focused optimization pass. Then write the real number in BENCH.md, say it was missed, and move on. A near miss is a report, not a reason to keep tuning.

**4. Real Chrome**
- Use the private copy of Chrome for Testing at `.chrome/Google Chrome for Testing.app` in the repo (gitignored; copied from Playwright's cache, which other agents share). Branded Chrome 137 and later ignores `--load-extension`. Launch it with chromedp's exec allocator, a new temporary `--user-data-dir` per run and `--remote-debugging-port=0`; never attach to a running browser, kill Chrome by name, or open URLs in the default browser. Drive it with chromedp: a temporary `--user-data-dir`, `--load-extension` with a copy of `extension/` whose control port is the test px's, and `--ignore-certificate-errors-spki-list=<px ca hash>`.
- Chrome sends loopback addresses direct and leaves name resolution to the proxy, so serve the test page on this Mac's non-loopback IP, or use a public SSE endpoint.
- It shows:
  - a new profile has no target and a random `adjective_noun` label, and the extension is on with the fallback off; with no target the badge shows `SET`, the page doesn't load, and px records nothing;
  - the popup names an unknown target's fix, then `px target t on …` for one px has, and with px stopped it shows the `px start` hint;
  - with px stopped and the fallback off, a page fails with `ERR_PROXY_CONNECTION_FAILED` and the proxy stays set;
  - with the fallback on, a page loads directly while px is stopped (badge `DOWN`), the next page load after px starts sets the proxy again (badge `ON`), and a page load that fails because px stopped is reloaded directly;
  - the traffic carries the label;
  - `px ext set` changes the target, label and proxy switch for the next request, the open popup follows, and an open stream keeps its label; twelve at once each get their own answer; and the extension comes back with its id and settings after px moves to another port and after Chrome stops its worker;
  - a page streaming SSE shows its tokens one by one while px records them.
- Evidence in the reply: `px ls`, `px show --sse-text --sse-path …`, and a screenshot or timing log.
- Never use the user's own Chrome, profiles or keychain.
