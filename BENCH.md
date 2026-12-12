# BENCH

Written by `go test -tags load ./...` on 2026-12-12.

## 500 requests/s for 60 s, with 20 `px ls` processes

Mixed response sizes (2 KB 60%, 20 KB 25%, 100 KB 10%, 300 KB 5%) over h2 with keep-alive; the same client and server direct and through px, interleaved.

| Measure | Result | Budget |
|---|---|---|
| Requests sent through px | 30000 in 1m0s (500/s) | 500/s |
| Rows stored (state done) | 30000 | equal to sent: met |
| Client errors | 0 | 0 |
| `px ls` runs / "database is locked" / failures | 27090 / 0 / 0 (slowest 200 ms) | no locked error: met |
| p50 direct / through px | 3.24 ms / 5.11 ms | |
| p50 overhead | 1.87 ms | under 5 ms: met |
| p99 direct / through px | 15.09 ms / 156.64 ms | |

## A 500 MB response

| Measure | Result | Budget |
|---|---|---|
| Download through px (1st, 2nd) | 1.152s, 1.061s | |
| px peak RSS | 50 MB | under 150 MB: met |
| Body files after 1st / 2nd download | 1 / 1 | no new file: met |

## A store of 1M requests

1000000 requests, 3 KB of headers each, 300 hosts, over 312 h; px.db is 4.4 GB (generated in 45s). Each command ran 6 times as a fresh process, times including process start: the first run after the store was written, then the median of 5 warm runs.

| Command | First (cold) | Warm median | Budget |
|---|---|---|---|
| `px ls --host app017\.target3\.com --limit 20` | 63.07 ms | 12.40 ms | under 200ms: met |
| `px ls --host app0[0-4].\.target.* --limit 20` | 13.43 ms | 13.20 ms | under 200ms: met |
| `px ls --since 1h --limit 20` | 7.62 ms | 6.77 ms | under 200ms: met |
| `px ls --path nomatch --limit 20` | 1117.50 ms | 367.25 ms | under 1s: met warm; **missed** cold |

