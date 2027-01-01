# Performance work log

What was changed to make Cairo faster, why, and what each change measured.
Every number comes from `run.sh` (or a smaller run of the same cases)
on the machine described in [README.md](README.md): an i7-8565U laptop, the
server pinned to two physical cores, PHP 8.5.12 with opcache. Numbers on this
machine move by 5-10 % between runs, so a change is only kept when it shows
up beyond that.

## Results after each step

Cairo, requests per second (calls or streams per second for gRPC), median of
three 10 s runs. The other servers' numbers are in [README.md](README.md).

| Case | v0.1.0 | 1. first fixes | 2. MySQL + GC | 3. binary events |
|---|---:|---:|---:|---:|
| hello | 19,481 | 36,314 | 42,322 | **49,601** |
| json | 19,231 | 35,120 | 40,633 | **45,959** |
| cpu | 3,698 | 3,901 | 3,895 | 4,039 |
| sleep (20 ms) | 11,570 | 11,023 | 11,227 | 11,303 |
| curl (20 ms upstream) | 5,973 | 11,430 | 11,612 | 11,631 |
| `Cairo\Http\Client` | 8,043 | 10,631 | 11,351 | 11,346 |
| PDO PostgreSQL point query | 8,089 | 11,682 | 12,377 | **14,271** |
| PDO PostgreSQL 10 ms query | 3,630 | 3,567 | 3,620 | 3,650 |
| `Cairo\Sql` PostgreSQL | 9,023 | 13,875 | 15,374 | **16,621** |
| PDO MySQL point query | 7,131 | 12,881 | 13,461 | **15,659** |
| PDO MySQL 10 ms query | 3,722 | 3,679 | 3,666 | 3,728 |
| `Cairo\Sql` MySQL | 6,854 | 9,459 | 15,425 | **15,938** |
| gRPC unary | 12,979 | 15,075 | 15,926 | **16,485** |
| gRPC server streaming (100 replies) | 444 | 820 | 886 | **909** |
| gRPC 20 ms handler | 2,753 | 2,745 | 2,778 | 2,795 |

The sleep and 10 ms query cases do not move: they are bound by the wait
itself and by the 40 database connections every server gets (40 / 10 ms is
4,000 req/s at most). In v0.1.0 the PDO cases also returned errors (see 1e).

## 1. First fixes (commit d201bba)

Found by measuring per-thread CPU (`/proc/<pid>/task/*/stat`), context
switches and TLB shootdowns (`/proc/interrupts`) under load, and by
sweeping the thread count: on hello, one PHP thread did 29k req/s and four
did 22k, so something got worse with more threads.

### 1a. A Go scheduler slot for each PHP thread

**What.** `GOMAXPROCS` is set to the CPU count plus the number of PHP
threads, unless `GOMAXPROCS` is in the environment (`internal/sapi/engine.go`).

**Why.** A PHP thread is a C thread. Each time it calls into Go (to answer a
request, to start an I/O wait) it needs a free P, Go's scheduler slot. With
one P per CPU, net/http's goroutines held them all under load and the PHP
threads queued for one. Raising `GOMAXPROCS` from 4 to 8 by hand took hello
from 22.9k to 26.5k and halved its p99.

**Effect.** About +15 % on hello, p99 18 ms to 8-10 ms.

### 1b. Reuse request fibers

**What.** A fiber whose request finished is kept (up to 64 per thread) and
runs the next request or `async()` task (`Scheduler::startFiber()` in
`php/runtime.php`). The per-fiber deadline state in C is reset when the
handler's `cairo_guard()` ends, so a reused fiber starts clean
(`internal/sapi/cairo.c`).

**Why.** Every request created a Fiber: PHP mmaps its stack and munmaps it at
the end, and the munmap sends a TLB-shootdown interrupt to every CPU running
the process. Measured: 2.0 shootdowns per request, and creating a fiber cost
7.2 µs on its own.

**Effect.** Shootdowns per request 2.0 → 0.08. Together with 1c, hello went
from 23k to 34k with `GOMAXPROCS` pinned, before 1a's gain.

### 1c. Typed request events

**What.** The HTTP and gRPC servers built each request as a
`map[string]any` for `json.Marshal`; they now use structs.

**Why.** Encoding the map took 6.0 µs and 39 allocations per request, the
struct 1.4 µs and 8 (a Go benchmark of the same event). Replaced again in 3.

### 1d. curl keep-alive

**What.** The curl hook keeps one multi handle per easy handle, in a
per-thread table, and frees it in a hooked `curl_easy_cleanup()`
(`internal/sapi/curl_hook.c`, `scripts/build-static.sh`).

**Why.** A hooked `curl_exec()` ran the transfer on a new multi handle and
destroyed it after. A multi handle owns its connection cache, so every
`curl_exec()` opened a new TCP connection even on a reused handle: 239 µs
per call to a local server, against 123 µs through `Cairo\Http\Client`.

**Effect.** curl 6.1k → 11.2k req/s. Now ahead of Swoole (9.1k) on this case.

### 1e. `Cairo\Pool` drops connections of cancelled requests

**What.** `Pool::with()` drops the connection when the callback throws or the
request's context ended; a connection held with `get()` is dropped when the
fiber's context ended. `discard()` is documented for connection errors.

**Why.** A bug found while setting up the benchmark. When a client goes away,
Cairo cancels the request's query, which closes the PDO connection mid-reply,
and the pool handed the dead connection to the next request: every later
request on it failed with "server closed the connection" or "MySQL server has
gone away".

**Effect.** No more errors in the PDO cases (v0.1.0 had up to 53 per run).

### 1f. `Cairo\Sql` keeps its connections idle

**What.** `max_idle` defaults to `max_open` (10 when unlimited).

**Why.** It defaulted to 2, Go's default, so under load database/sql closed
almost every connection after use and opened a new one for the next query.

**Effect.** `Cairo\Sql` PostgreSQL at 64 connections: 950 → 11,400 req/s.

### 1g. gRPC stream replies are queued

**What.** `ServerStream::send()` hands the reply to a 64-entry queue that one
goroutine per stream writes (`internal/grpcserver/stream.go`), through a call
that does not suspend the fiber. A full queue falls back to waiting on the
fiber's goroutine. Replies are flushed before the call's status; a failed
write is thrown by the next `send()`.

**Why.** Each `send()` was a full round trip: JSON op, fiber suspend, the
goroutine writes, an event back, the fiber resumes.

**Effect.** Server streaming 480 → 836 streams/s (100 replies each).

### 1h. No stack trace for cancelled requests

**What.** A request cancelled by its client answers 499 without logging.

**Why.** Every client that went away logged a full stack trace at INFO.

## 2. MySQL round trips and Go's GC (commit 0e06390)

### 2a. `Cairo\Sql` MySQL interpolates parameters

**What.** MySQL URLs get `interpolateParams=true` unless they set it.

**Why.** go-sql-driver/mysql ran every parameterised query as a server-side
prepare, execute and close: three round trips, against one for PostgreSQL
(pgx caches its statements). The driver escapes for the connection's charset
and refuses the charsets where that is unsafe.

**Effect.** `Cairo\Sql` MySQL 10.4k → 14.5k in a direct comparison.

### 2b. `GOGC=400` by default

**What.** `debug.SetGCPercent(400)` unless `GOGC` is set.

**Why.** Go's live heap is small (request data lives in PHP), so at the
default of 100 the collector ran every few hundred requests. Measured on
hello: 100 → 43.5k, 200 → 44.0k, 400 → 45.3k, 800 → 45.9k req/s, for 61,
66, 73 and 89 MiB of RSS. 400 is where the gain flattens.

**Effect.** About +10 % on hello for about 12 MiB.

## 3. Binary events and raw bodies (commit d3bacd0)

**What.** Events from Go to PHP (requests and I/O results) are encoded in a
small tagged binary format (`internal/wire`) and decoded by C straight into
PHP arrays (`internal/sapi/wire.c`). Values without a direct encoding still
go as JSON and are decoded by PHP's json extension. Request and response
bodies cross as raw bytes: `cairo_respond()` takes the body as its own
argument. PHP → Go metadata (status, headers, op payloads) stays JSON: it is
small and Go decodes it into typed structs.

**Why.** Each request was JSON text that PHP decoded with `json_decode()`,
with the body base64'd inside it, and the response came back the same way.
The other servers all pass bodies raw: FrankenPHP reads PHP's output through
SAPI callbacks, RoadRunner puts the body after the JSON header in its frame,
FastCGI has raw STDIN/STDOUT records, and Swoole never leaves C.

**Options weighed.** msgpack needs an extra PHP extension and a
reflection-based Go encoder, for no speed over this. Building PHP values from
Go-owned C structs, as FrankenPHP does, needs C per event type. Keeping JSON
and moving only bodies out gets about half the gain.

**Safety.** The decoder checks every length against what is left of the
buffer and limits nesting to 64; a Go mirror of it is fuzzed
(`internal/wire`). Testing found that PHP's JSON scanner reads until a NUL
byte, so JSON values get their own terminated copy instead of a slice of the
buffer.

**Effect.** Encoding a request: 141 ns and no allocations, against 1.4 µs for
`encoding/json`. hello 46.1k → 50.9k and a 64 KiB echo 938 → 3,638 req/s
side by side; in the full run, hello 42.3k → 49.6k and the PostgreSQL and
MySQL point queries +15 %.

## 4. A working profiler, and responses without JSON (commits 6e53913, 0b8bb7e)

From here each step is measured with `ab.sh`, which runs the previous
build and the new one in turns on the same machine state (three rounds per
case, median). By this point the laptop ran about 15 % slower than in the
morning (the `cpu` case, which no change touches, went from 4.0k to 3.4k),
so absolute numbers from different hours no longer compare; side-by-side
runs do.

### 4a. Go's CPU profiler no longer crashes Cairo

**What.** PHP's signal handlers get `SA_ONSTACK` after PHP starts, and PHP
threads block `SIGPROF` (`internal/sapi/cairo.c`).

**Why.** Starting Go's CPU profiler aborted the process: "non-Go code set up
signal handler without SA_ONSTACK flag". PHP's signal layer (zend_signal)
installs handlers without that flag and passes signals it does not use on to
Go's handler, which must run on the alternate signal stack. Cairo does not
use `SIGPROF` itself (`max_execution_time` is 0; it stops PHP at deadlines on
its own). With the profiler working, the rest of this log is driven by
profiles instead of estimates.

### 4b. HTTP responses reach Go without JSON

**What.** `cairo_respond_http()` takes the status, the headers array and the
body; C writes the status and headers in `internal/wire`'s format, and
`wire.DecodeResponse` reads them into an `http.Header`, checking every length
(fuzzed).

**Why.** The first profile of hello showed 7.6 % of all CPU in Go's
`encoding/json` decoding PHP's response metadata, after PHP had normalised
the headers and `json_encode()`d them.

**Effect** (`ab.sh`, build d3bacd0 against 0b8bb7e):

| Case | Before | After | Change |
|---|---:|---:|---:|
| hello | 42,997 | 44,638 | +3.8 % |
| json | 38,711 | 42,929 | +10.9 % |
| PDO PostgreSQL point query | 11,079 | 11,398 | +2.9 % |
| PDO MySQL point query | 12,591 | 12,980 | +3.1 % |
| curl | 10,884 | 10,987 | +0.9 % |
| `Cairo\Sql` MySQL | 12,845 | 13,213 | +2.9 % |

### What the profile shows now (hello, 4 PHP threads)

| Where | Share of CPU |
|---|---:|
| net/http, of which the response `write` syscall is 18 % and the request `read` 5 % | 55 % |
| PHP threads (the PHP VM, `execute_ex` alone 7 %) | 30 % |
| Cairo's Go code in the request path (`Dispatch`, the route handler) | 14 % |
| Go's allocator / scheduler | 7 % / 5 % |

## 5. Cheaper socket waits (commits 39e255c, 55b25d8, 56e477a)

Measured on a different machine from steps 1-4: a cloud VM with 4 vCPUs
(Xeon @ 2.1 GHz, KVM, no SMT), Cairo built natively against PHP 8.5.12, the
server on CPUs 0-1 and wrk on 2-3. Its absolute numbers do not compare with
the laptop's; the A/B runs below compare builds on the same machine.

### Where the time went (cloud VM, before step 5)

Go's CPU profiler and `perf`, 8 s under wrk:

| Case | CPU per request | What dominates |
|---|---:|---|
| hello | 51 µs | kernel 37 % (thread wakeups, the response `write`), PHP 16 %, net/http's `write` 20 % of Go's samples |
| MySQL point query | 132 µs | PHP + mysqlnd 48 %; each socket wait costs a cgo callback, `runOp`, the poller (5 %) and `encoding/json` (4 %) |
| curl | 182 µs | CPU-bound at 10.5k req/s; libcurl 10 % |

"Try the socket read in C first" was already done: `cairo_wait_fd()` polls the
descriptor before suspending. So this step makes the wait itself cheaper.

### 5a. Socket waits reach Go without JSON

**What.** `cairo_fiber_wait()` and `cairo_fiber_waitset()` (new
`internal/sapi/waitops.c`) pass the descriptor, direction and timeout as
arguments; `Hooks::wait()` and `Hooks::waitSet()` use them.

**Why.** Every hooked read or write that has to wait went through
`json_encode()` in PHP and `json.Unmarshal` in Go for four fields.

**Effect.** MySQL point query +10.8 % (3 rounds); hello and curl unchanged.

### 5b. The poller keeps a socket in epoll between waits

**What.** `poller.wait()` re-arms a descriptor with one `EPOLL_CTL_MOD`
(`ADD` the first time) and leaves it in the set, disarmed by `EPOLLONESHOT`,
instead of `ADD` then `DEL` around every wait. A wait that times out or is
cancelled still deletes it, and the kernel drops a closed descriptor from the
set.

**Why.** Two `epoll_ctl` syscalls per wait, on every MySQL round trip.

**Effect.** MySQL point query +2.6 % (3 rounds), +5.1 % (6 rounds).

### 5c. Payload ops skip the op's JSON wrapper

**What.** `cairo_fiber_call($fiber, $op, $payload)` for `Go::call()`, PDO
pgsql and `offload()`.

**Why.** The payload was JSON, then encoded again as a string inside the op's
JSON (escaping every quote), then unescaped by Go before the op decoded it.

**Effect.** About +2 % on PDO PostgreSQL and `Cairo\Sql`, inside this
machine's noise; kept because it is less work per call and less code path.

### Step 5 together

`ab.sh`, 80ed102 against 5a-5c, 7 rounds, median:

| Case | Before | After | Change |
|---|---:|---:|---:|
| PDO MySQL point query | 16,181 | 17,693 | +9.3 % |
| PDO PostgreSQL point query | 13,524 | 13,829 | +2.3 % |
| `Cairo\Sql` MySQL | 17,486 | 17,794 | +1.8 % |
| json (untouched, as control) | 38,185 | 39,040 | +2.2 % |

The other cases (hello, cpu, sleep, curl, client, the 10 ms queries, gRPC)
did not move beyond ±5 % in a 3-round run of all of them.

## 6. Laravel: waits on the PHP thread, and connections kept across curl handles

Found with the Laravel benchmark (a dashboard endpoint: two Eloquent queries
on MariaDB and two `Http::get()` calls of 20 ms, 40 PHP threads in isolated
mode on 2 vCPUs of the cloud VM). `perf` on that endpoint at 64 connections:

| Where | Share of CPU |
|---|---:|
| libphp (Laravel's own PHP code; `execute_ex` alone 21 %) | 64 % |
| Kernel, about half of it thread switches (`finish_task_switch`, the run-queue lock) | 18 % |
| Cairo's Go side (scheduler, cgo callbacks) | 9 % |
| libc and libcurl | 8 % |

Two thirds is the application, the same on every server. What Cairo can
change is the cost of each wait and what the waits are for: `connect`,
`close`, `socket` and `pipe2` showed up because every `Http::get()` opened a
new connection.

### 6a. Short socket waits happen on the PHP thread

**What.** Before a hooked socket wait goes to Go, the thread polls the socket
itself for up to 1 ms (`cairo_wait_here()` in `internal/sapi/waitops.c`,
`Scheduler::waitHere()`), but only when nothing else could run on the thread
meanwhile: no fiber is ready or waiting for Go, and Go has no event queued for
the thread (isolated mode skips that last check, since a queued request waits
for the running one anyway).

**Why.** A wait through Go is a cgo call, an `epoll_ctl`, a goroutine wake and
an event back: about four thread switches. A database on the same network
answers a point query in 100-300 µs, so one `poll()` on the thread usually
gets the reply directly. When other fibers have work, the thread must not
block, so the wait goes to Go as before.

**Options.** (1) This. (2) The same without the queue check: faster at 1-4
connections (+40 % and +22 %) but 29 % slower at 64, because the thread held
still while requests queued. (3) An eventfd that interrupts the poll when Go
queues an event: no 1 ms cap needed, but a second wake path to maintain; not
needed for these numbers.

**Effect.** PDO MySQL point query in fiber mode, 2 threads (req/s, median of 3):

| Connections | Before | After | Change |
|---:|---:|---:|---:|
| 1 | 2,586 | 3,193 | +23 % |
| 4 | 7,811 | 8,329 | +7 % |
| 16 | 12,732 | 13,704 | +5 % (within noise) |
| 64 | 15,424 | 15,414 | 0 % |

Laravel dashboard, 64 connections, 5 alternating rounds: 376 → 386 req/s
(+2.6 %, within noise: at saturation the database's replies are slower than
the poll and Laravel dominates).

### 6b. A new curl handle takes over a closed handle's connections

**What.** When a hooked easy handle is closed, its multi handle (which owns
the connections) is kept, up to 4 per thread, and given to the thread's next
new easy handle (`spare_multis` in `internal/sapi/curl_hook.c`). They are
closed when the thread ends.

**Why.** Step 1d kept connections alive per easy handle. Laravel's `Http`
facade builds a new Guzzle client, and so a new curl handle, for every call,
as does any code that calls `curl_init()` per request: each call paid a TCP
connect (and for HTTPS a TLS handshake), a close and a new multi handle.
libcurl only reuses a connection whose host, TLS settings and credentials
match, so handing the cache to another handle is what a shared Guzzle client
does already.

**Options.** (1) This: 30 lines, no change to the handles themselves. (2) One
multi handle per thread for all transfers: also shares connections between
transfers that run at the same time, but fibers would complete each other's
transfers and consume each other's messages. (3) A curl share handle with
`CURL_LOCK_DATA_CONNECT` set on every easy handle: would override a share the
application set.

**Effect.** Laravel, 64 connections, 4 alternating rounds, against 6a alone:

| Case | Before | After | Change |
|---|---:|---:|---:|
| dashboard | 388 (p50 186 ms) | 434 (p50 164 ms) | +12 % |
| dashboard with `async()` | 396 (p50 172 ms) | 440 (p50 155 ms) | +11 % |

At 4 connections p50 went from 52.9 to 50.5 ms (sequential) and from 26.2 to
24.5 ms (`async()`), 6a and 6b together.

### Step 6 together

`ab.sh`, 5 rounds, the build before step 6 against 6a + 6b: hello
-0.4 %, PDO MySQL +0.2 %, curl -0.5 %, `Cairo\Sql` MySQL +0.2 % (all noise:
these cases run many fibers per thread and keep their curl handles), PDO
PostgreSQL +7.8 % (not touched by either change; noise).

## 7. Response cache in Go (`->cache()`)

Roadmap idea 2: a route that opts in with `->cache(ttl, staleWhileRevalidate,
vary)` is answered by Go from a bounded in-memory LRU (64 MiB per server, 1
MiB per response), identical requests in flight wait for one PHP call, and a
stale entry is served while one background request rebuilds it. Only GET and
200 responses without `Set-Cookie` or private `Cache-Control` are stored; a
request with `Authorization` or `Cookie` skips it unless the route varies on
that header.

**Options.** (1) Our own map + `container/list` LRU with a flight per key,
chosen. (2) `golang.org/x/sync/singleflight` for merging: it hands the
leader's answer to every waiter, including an answer that may not be shared
(`Set-Cookie`), so waiters would need a second check anyway; 30 lines of our
own are simpler. (3) A sharded cache: not needed, a hit holds the lock for a
map lookup and a list move, and the cached cases below run at 80-96k req/s.

**Effect on uncached routes.** The route handler was split into
`newEvent`, `callPHP` and `write`; `callPHP` returns its response by value so
the uncached path allocates what it did before (13 allocations,
`BenchmarkUncachedRoute`). `ab.sh`, 5 rounds in each order, the build
before against this one: hello -0.1 % and +2.1 %, json +1.1 % and +4.9 %
(noise). An earlier draft that allocated the response and a closure per
request measured -6.5 to -8.9 % on hello and was changed.

**Effect on cached routes.** `run.sh cairo`, 3 runs of 10 s:

| Case | Without cache | With `->cache()` | Change |
|---|---:|---:|---:|
| cpu (`fib(20)`, 64 connections) | 3,510 (p99 25.9 ms) | 82,560 (p99 9.0 ms) | 23x |
| PDO MySQL 10 ms query (256 connections, ttl 1 s, stale 10 s) | 3,716 (p99 83.6 ms) | 79,229 (p99 22.2 ms) | 21x |
| hello, uncached, same run | 46,428 | | |

A hit costs Go's HTTP server and a map lookup, so cached routes run above
uncached hello (no PHP at all) and below plain Go net/http (99k on hello).
In the MySQL case one background request rebuilds the entry about once a
second (the TTL); every other request gets the cached or stale copy.

### 7b. Purge by tag, and HEAD from the cache

`->cache(tags: [...])` and `Cairo\Cache::purge('tag')`: each tag has a
generation counter, an entry remembers the sum of its route's generations,
and a lookup treats an entry from an older generation as gone. HEAD reads
what a GET stored and never fills the cache.

**Options.** (1) A generation per tag, chosen: a purge is one atomic add per
tag, whatever the cache holds, and stale entries leave on their next lookup
or through the LRU. (2) Walking the cache on purge and deleting tagged
entries: holds the cache lock for up to ~250k entries while hits wait. (3)
An index from tag to entries: more memory and bookkeeping on every store for
the same result.

**Effect.** A hit on an untagged route does no extra work; a tagged route
reads one atomic per tag. `ab.sh`, 5 rounds, step 7 against this build:
hello +3.9 %, json +2.6 %, cpu-cached +0.7 % (83,503 and 84,106): all noise.

## 8. Connection pools done well (idea 3, pooling only)

Not a speed-up: `Cairo\Pool` gets a bounded wait (`acquireTimeout`), a reset
before a connection is reused (a PDO transaction left open is rolled back),
and `maxLifetime` / `maxIdleTime`. The work here was keeping the point-query
cases, where every request goes through the pool, from getting slower.

| Version | PDO MySQL point query | PDO PostgreSQL point query |
|---|---:|---:|
| Every waiter parks through Go, and the reset asks `inTransaction()` | -14.9 % | -12.6 % |
| Waiters wait in PHP unless `acquireTimeout` is set | -9.4 %, -2.8 % | -6.0 %, -6.4 % |
| The same, and pdo_pgsql keeps the transaction status from each reply | -3.1 %, -2.7 %, +1.5 %, +3.7 % | -2.1 %, +14.6 %, -2.5 %, -5.2 % |

`ab.sh`, 4 to 6 rounds, v0.2.0 against each version; several figures are
runs in both orders.

**Why.** (1) Waiting for a connection through a Go "park" costs two thread
crossings, and at 64 connections on 40 database connections most requests
wait once. The pool now waits in PHP alone, as before, unless
`acquireTimeout` asks for a timer; a request past its deadline is skipped
when a connection comes back. (2) `PDO::inTransaction()` on Cairo's pgsql
driver called Go and decoded JSON each time. Every reply now carries the
transaction status and the driver keeps it.

**Settled on a quiet host** (cloud VM, 4 vCPU, 2026-11-18; native PHP
8.5.12 ZTS builds of v0.2.0 and of this branch; MariaDB 11.4 and
PostgreSQL 16 on the same VM). `ab.sh` favours whichever binary runs first
in a round, so every comparison ran in both orders, and a control ran the
same binary against itself:

| Run | PDO MySQL point query | PDO PostgreSQL point query |
|---|---:|---:|
| Control: this branch against itself, 10 rounds | -2.1 % | -2.9 % |
| 6 rounds, both orders | +0.2 %, +2.2 % | -6.6 %, +8.8 % |
| 10 rounds, both orders | -3.6 %, +4.8 % | -7.0 %, -1.0 % |
| 10 rounds, both orders, databases pinned to their own CPU | -1.1 %, -2.3 % | +8.1 %, -4.6 % |

Averaged over both orders that is +0.8 %, +0.5 % and -1.7 % on MySQL and
+0.8 %, -4.0 % and +1.6 % on PostgreSQL: no change beyond the 2 to 3 % the
control shows. The slow-query cases moved by less than 1 % and hello, which
does not touch the pool, by -0.5 %.

**What `acquireTimeout` costs.** The same branch with `acquireTimeout: 5`
on both pools, against none, in both orders: MySQL point query -7.6 % and
-6.4 %, PostgreSQL -8.4 % and -3.9 %, the slow cases -0.7 % to -1.4 %. At 64
connections on 40 database connections most requests wait once, and with a
timeout that wait parks through Go. It is off by default, and the docs say
it costs a little on a pool that is always full.

## 9. One PostgreSQL pool for all threads (`cairo_pool=N` in a pgsql DSN)

PDO objects made with `cairo_pool=N` in their DSN share N server connections
held in Go, across all PHP threads. Each one borrows a connection for the
request that uses it. Before this, each thread's `Cairo\Pool` owned its own
connections, so a busy thread could wait while another thread had idle ones.

**Mixed load** (4 threads, 256 connections on `/sleep`, which uses no
database, at the same time as 64 on `/pgsql-slow`; 3 rounds, cloud VM):

| Database connections | Setup | `/pgsql-slow` req/s | p99 |
|---|---|---:|---:|
| 8 | Per-thread pools, `max: 2` | 723 | 223 ms |
| 8 | `cairo_pool=8` | 743 (+3 %) | 107 ms (-52 %) |
| 40 | Per-thread pools, `max: 10` | 3,430 | 44 ms |
| 40 | `cairo_pool=40` | 3,649 (+6 %) | 31 ms (-30 %) |

**Even load** (`ab.sh`, the `pgsql` point-query case, both orders): -2.4 %,
within the 2 to 3 % an A/A control shows. That is the cost of borrowing and
returning a connection in Go once per request. `pgsql-slow`: +0.2 %.

**Why.** Cairo sends each request to the least busy thread by requests in
flight, not by database use, so the requests that need a connection are
spread unevenly at any moment. With one pool, a waiting request gets
whichever connection is free first, on any thread.

## 10. `Cairo\Sql` hardening: no transaction left on a shared connection

A correctness fix with a cost check, not a speed-up. A plain `BEGIN` on a
`Cairo\Sql` pool left its transaction on the connection, and the next request
to get it, on any thread, ran inside it (seen on PostgreSQL and MariaDB).
Now `BEGIN`, `START TRANSACTION`, `SET autocommit`, `LOCK` and `XA` on the
pool are refused, a PostgreSQL connection that still comes back in a
transaction is closed, and `acquire_timeout` bounds the wait for a
connection (off by default).

**Cost.** The statement check takes 28 ns and allocates nothing
(`go test -bench`), against about 50 µs per request. `ab.sh`, 9 rounds,
both orders, against v0.3.0:

| Case | base first | new first | A/A control |
|---|---:|---:|---:|
| `sql-pgsql` | -3.4 % | -2.2 % | -5.5 % |
| `sql-mysql` | +2.7 % | +2.1 % | -7.4 % |

The A/A control on the same VM moved 5 to 7 % that day, so both cases are
within noise.

## 11. Dispatch passes over a thread stuck in one fiber (idea 6, step 1)

Go sent each request to the thread with the fewest requests in flight. A
thread running one 300 ms CPU loop has one request in flight, so it looked
idle and got new requests, which then waited for the loop. Now a thread
whose PHP has run 5 ms without coming back for an event is passed over
while another thread is not stuck.

**Arrivals during a long run** (`TestFairDispatch`: 2 threads, a 300 ms CPU
loop, 40 light requests from 4 clients meanwhile, 3 runs):

| | median | slowest |
|---|---:|---:|
| before | 6 ms | 256 ms |
| after | 6 ms | 6 to 7 ms |

**Steady mixed load** (1 connection on the new `/heavy` route, 40 ms of
CPU that never yields, plus 64 on `/sleep`; 2 threads; 4 rounds each,
alternating): `/sleep` p99 is 94 to 110 ms before and 96 to 115 ms after,
no change. Under steady load the heavy request starts on a thread that
already holds about half of the sleeping light requests, and their wake-ups
wait for it. Step 1 only helps requests that arrive while a thread is stuck.
The fibers already parked there need time slices (step 3) or `offload()`.

**Cost:** `ab.sh` hello -1.2 % and +0.9 %, json +0.4 % and -3.8 %, both
orders: within noise. One clock read per dispatch.

## 12. What the slow request log costs (`$app->slowRequests()`)

Not a speed-up: a check that the new log costs nothing. Go times every wait
of a request (one nil check per wait when the log is off, two clock reads
when it is on). `BENCH_SLOW_REQUESTS=10` turns it on with a threshold no
request reaches, so the cost is measured without any logging.

`ab.sh`, 5 rounds, both orders (an A/A control shows 5 to 7 % today):

| Comparison | hello | pgsql |
|---|---:|---:|
| v0.3.0 → log built in, off | -0.7 %, +1.7 % | +6.3 %, +0.2 % |
| off → on | +0.8 %, -1.8 % | +5.4 %, +0.8 % |

(The second number of each pair is the reverse run, sign flipped so both
read old → new.) All within noise.

## 13. What the repeated query detector costs (`$app->repeatedQueries()`)

Not a speed-up: a check that the N+1 detector is cheap enough to leave on.
With it on, PDO and `Cairo\Sql` report every statement to PHP, which works
out its shape (literals replaced by `?`) and counts it for the request.
`BENCH_REPEATED_QUERIES=1000` turns it on with a threshold no route
reaches, so nothing is logged.

`ab.sh`, both orders (old → new; an A/A control shows 5 to 7 % today):

| Comparison | Rounds | hello | pgsql | mysql |
|---|---:|---:|---:|---:|
| main → detector built in, off | 5 | -1.1 %, +0.8 % | -0.4 %, +1.4 % | -0.4 %, +2.9 % |
| off → on, first version | 5 | -1.0 %, +0.1 % | -4.9 %, -5.5 % | +2.8 %, -0.5 % |
| off → on, first version | 9 | | -3.2 %, -7.8 % | |
| off → on, shapes remembered | 9 | | +1.0 %, -0.2 % | |

The first version was about 5 % slower on pgsql in all four runs. Most of
that was four `preg_replace` patterns per statement (0.8 µs each time in a
microbenchmark). A statement usually runs many times, so each thread now
remembers the shapes of 512 statements of up to 1 KB, and a lookup costs
0.01 µs. With that cache the cost is within noise.

## 14. What the heavy-route warning costs (`$app->heavyRoutes()`)

Not a speed-up: a check that the warning costs nothing. It reuses the slow
log's timing (step 12): with it on, Go times each request's waits, and when
the request ends it reads the longest stretch of PHP and warns about the
route past the threshold. `BENCH_HEAVY_ROUTES=10` turns it on with a
threshold no route reaches, so nothing is logged.

`ab.sh`, 5 rounds, both orders (an A/A control shows 5 to 7 % today):

| Comparison | hello | pgsql |
|---|---:|---:|
| main → warning built in, off | -2.1 %, +1.4 % | -2.6 %, -3.1 % |
| off → on | -0.6 %, -0.9 % | -3.9 %, +0.2 % |

(The second number of each pair is the reverse run, sign flipped so both
read old → new.) All within noise.

## 15. What request-local statics cost (`Cairo\RequestLocal`)

Not a speed-up: a check that the swap of registered statics (idea 1, step 1)
costs plain apps nothing and Laravel-sized lists little.

- **Plain apps, nothing registered.** Each fiber start and request end now
  calls into C, and every fiber switch runs one more observer, which returns
  after one comparison. `ab.sh`, pgsql, 7 rounds, PostgreSQL and MariaDB
  pinned to CPU 3:

  | Comparison | pgsql |
  |---|---:|
  | main → main (A/A) | -0.4 % |
  | main → this | +3.5 %, +0.8 %, +0.1 % |

  (The middle number is the reverse run, sign flipped.) Within noise. A
  first run without the databases pinned showed -9 % and -5.6 %, and an
  A/A run would have shown the same: the databases shared CPUs with the
  load generator.
- **The swap itself.** A route ping-pongs two fibers of two different
  requests, 1,000,000 rounds, 7 runs, pinned to one CPU. The median fiber
  switch went from about 60 ns with nothing registered to about 75 ns with
  three statics: about 5 ns per static, far under the 1 µs budget.
## 16. Isolated mode: one FIFO queue for free threads

**Problem.** In isolated mode each thread runs one request at a time, but
dispatch sent every request to a thread at once (the least busy one), where
it waited in that thread's queue. A request that landed behind a slow one
waited for it even when another thread was free. Laravel through Octane at
256 connections had p99 1.8 to 3.5 s on Cairo, against 0.6 s on FrankenPHP,
which keeps one queue and hands a request only to a free thread.

**Change.** In isolated mode requests wait in Go, on a channel of free
thread slots (Go hands values to waiting receivers in order, so the queue is
first in, first out), and a thread gets its next request once it has
answered. Fiber mode is unchanged.

**Effect.** Laravel 13 + Octane on Cairo, 40 threads on 2 vCPUs, wrk on 1,
MariaDB and the upstream on 1; 3 × 10 s per case, two rounds in opposite
orders (medians):

| Case | main | FIFO |
|---|---|---|
| dashboard, 256 conn | 466 req/s, p99 1.8-2.1 s (max 6.3 s) | 498 req/s (+7 %), p99 0.59 s (max 0.74 s) |
| dashboard with `Octane::concurrently`, 256 conn | 467 req/s, p99 2.1 s | 471 req/s, p99 0.67 s |
| dashboard, 16 conn | 322 req/s | 315 req/s (-2 %, within noise) |
| hello, 64 conn | 2,040 req/s | 1,880 req/s (-8 %) |

Hello loses 8 %: with nothing queued, a thread waits while its answer goes
back through Go and the next request comes in. Letting each thread hold one
more request gave that back (2,118 req/s) but put that request behind a slow
one again (a test with one 2 s request and six of 50 ms on two threads: the
slowest short one took 1.95 s instead of 0.3 s), so it was not kept.

## 17. Laravel in fiber mode under slow dependencies (idea 1)

**Problem.** Every PHP server runs one Laravel request per worker, so when a
dependency slows down, throughput falls to workers ÷ request time: 40
workers and a request that waits 2 s serve 20 requests per second, with the
CPU idle.

**Change.** Idea 1, finished: `Cairo\RequestLocal` (step 15), the Octane
driver's fiber mode (cairophp/octane, one booted app per request in flight,
and every static an app sets while booting kept per app), and
`App::detectLeaks()` (cairo#25) to find statics that hold request state.
No change to the request path of plain Cairo apps.

**Effect.** Laravel 13 + Octane, the dashboard (one DB query, two upstream
calls) at 256 connections, measured in the cloud container (2 vCPUs for the
server, not the laptop above); req/s, median of 3 × 10 s:

| Upstream | FrankenPHP 40 workers | Cairo isolated 40 threads | Cairo fibers 4×10 | Cairo fibers 4×64 |
|---|---|---|---|---|
| 20 ms | 453 | 510 | 503 | 347 |
| 200 ms | 94 | 95 | 93 | **334** |
| 1,000 ms | 16 | 16 | 16 | **102** |
| 200 ms, calls in `Octane::concurrently()` | 92 | 188 | 188 | **335** |
| 1,000 ms, calls in `Octane::concurrently()` | 16 | 36 | 36 | **198** |

Memory: FrankenPHP 290 MiB, isolated 300-330, fibers 4×10 200-210, fibers
4×64 420-510 (256 booted apps). At 1 s the 4×64 setting serves 6.4 times
more than 40 workers. At 20 ms the CPU is the limit and 4×64 loses 30 %
(twice the p99) to switching between 256 apps and their GC, so
`--concurrency` should follow how slow the app's dependencies are.

Registering the 40 statics that a Laravel 13 app sets while booting (instead
of the fixed list of 16) costs nothing measurable: hello at 64 connections,
fibers 4×10, 1,994 and 2,127 req/s before, 1,913 and 2,133 after.

## 18. What the leak detector costs (`$app->detectLeaks()`)

Off by default, and then one bool check per request. On, it reads every
static of the app's classes when each request ends: Laravel hello at 2
threads goes from 2,018 to 521 req/s, about 3 ms of CPU per request. It is a
development aid; keep it off in production.

## 19. The core engine round: waits on the PHP thread, queues to Go, the scheduler in C

One pull request, [cairophp/cairo#36](https://github.com/cairophp/cairo/pull/36),
with a commit for each step. Its description has the options that were
compared and the tests of each; this is the record of what each step measured.

Until here every fiber had a goroutine and a context in Go, every wait (a
sleep, a channel, a socket) crossed to Go and back, and a PHP thread called
into Go for its next event and to hand over an answer. Each of those calls
held one of Go's processors, which Go's scheduler then took back and gave out
again. Now a fiber is PHP alone, a wait that needs nothing of Go stays on its
thread, Go and the threads pass requests and answers through queues that
neither side calls the other for, and a goroutine runs only for the length of
a Go operation.

### How it was measured

The cloud VM of step 5, the server on 2 CPUs with 4 PHP threads and wrk at 64
connections on the other two. Every commit's binary ran in turn with the
binary of the commit before it: 40 alternating rounds of 4 s for each route
(80 or 120 where the difference was near the error), and 6 to 12 runs of the
core operations (`coreops/`, below) on one PHP thread. A figure after "±" is
one standard error. Three rounds, as `ab.sh` does by default, cannot see a
change of 2% on this machine: run it with `ROUNDS=40`.

`hello` here is the plain-text route, `/cpu` computes for 350 µs in PHP, and
`/pgsql` and `/mysql` run one PDO query on a random row.

### The whole series

`main` before the pull request (6f35a4d) against its last commit (81eaaae):

| Case | Before | After | Difference |
|---|---:|---:|---|
| hello, requests per second | 38,221 | **51,619** | +35.1% ± 1.6%; CPU per request 51.5 to 37.7 µs |
| `/mysql` | 15,851 | **27,489** | +73.4% ± 2.2%; CPU per request 113.8 to 65.7 µs |
| `/cpu` | 3,491 | **4,029** | +15.4% ± 1.6% |
| `/pgsql` | 15,952 | 16,576 | +3.9% ± 1.6% |
| `Cairo\sleep(0)` | 37,531 ns | **761 ns** | -98.0% |
| A channel round trip between two fibers | 79,344 ns | **3,935 ns** | -95.0% |
| `withTimeout()` + `cancel()` | 4,615 ns | **347 ns** | -92.5% |
| `Channel` send + receive, nobody waits | 1,262 ns | **100 ns** | -92.1% |
| `async()` + `await()` | 6,057 ns | **1,194 ns** | -80.3% |
| `Context::current()` | 120 ns | **28 ns** | -76.6% |
| `Go::callNow` (a Go operation on the PHP thread) | 2,725 ns | **931 ns** | -65.8% |
| `offload()`, an empty job | 90,566 ns | **34,957 ns** | -61.4% |
| `Go::call`, 64 fibers at once (per call) | 3,959 ns | **2,281 ns** | -42.4% |
| `Go::call`, one fiber on an idle thread | 38,341 ns | 31,268 ns | -18.4% ± 1.9% |

### Each step

In the order they were made, which is the order of their dependencies. The
numbers of a step are against the commit before it.

| Step | What changed | What it measured |
|---|---|---|
| 19a (916465b) | Cairo's C code is compiled at `-O2`. The build set `CGO_CFLAGS` to PHP's include paths, which dropped the optimization Go asks for by default | `Go::call` ×64 -8.3%, `sleep(0)` ×64 -7.8%, `/pgsql` +3.6% ± 1.6%, hello +1.1% ± 1.5% |
| 19b (1ab5d2c) | Opcache holds Cairo's own PHP files. They are written at start, and opcache leaves out a file that changed in the last two seconds, so every thread compiled the runtime itself | `Context::current()` 121 to 63 ns, `async()` + `await()` -26.6%, hello +2.5% ± 1.1% |
| 19c (98275ea) | On glibc, a call from a fiber's stack into Go no longer makes Go fetch the thread's stack from the system (a `sched_getaffinity` call and an allocation each time) | `withTimeout()` + `cancel()` -27.4%, `async()` + `await()` -20.6%, `Go::callNow` -14.2%, hello +0.9% ± 0.9% |
| 19d (1e08160) | The calls a thread took and its fibers are in tables of that thread, not in two maps locked by all threads | hello +3.1% ± 1.0% |
| 19e (151bc9c) | A request's objects in Go are reused: eight allocations and 1 kB less per request | hello +2.4% ± 0.8% |
| 19f (db3ad52) | A request's fibers wait under the server's own context, not one made for each request: five allocations less | hello +4.4% ± 0.9% |
| 19g (b3c576d) | A request goes to a thread that is running PHP and will take it within 50 µs, when there is one, instead of waking a thread that sleeps | hello +6.1% ± 1.0%, `/pgsql` -0.2% ± 1.0% |
| 19h (0d9d674) | The arguments of a Go operation cross in the binary format of step 3, not as JSON | `Go::callNow` 2,268 to 910 ns, `Go::call` ×64 -9.9%, hello -0.2% ± 0.8% |
| 19i (f7ae72c, 03ddda8) | `sleep()`, channels, `select()` and `Cairo\Pool` wait on the PHP thread, which keeps the timers. Go and the thread share a mailbox, and a thread that gave Go an operation watches it for a few microseconds before it sleeps | `sleep(0)` 32,869 to 1,313 ns, channel round trip 62,518 to 5,597 ns, `Go::call` of one fiber -29.8%, hello 0.0% ± 1.3% |
| 19j (14f5a76) | Requests and answers cross in lock-free queues. A thread sleeps and wakes in C (a futex), and one goroutine collects the answers of all threads | hello +8.0% ± 1.8% (CPU per request -9.5%), `/cpu` +9.6% ± 0.9%, `/mysql` +8.0% ± 2.2%, `/pgsql` -3.0% ± 1.4%, `Go::call` of one fiber +23.4%, `offload()` +38.9% (fixed in 19m) |
| 19k (f4f0178) | A fiber has no goroutine and no context in Go. `async()` and the derived contexts are PHP alone, and an operation's goroutine then waits for the thread's next operation | `async()` + `await()` 3,593 to 1,421 ns, `withTimeout()` + `cancel()` 2,895 to 360 ns, hello +2.0% ± 0.8%, `/mysql` +1.8% ± 1.2% |
| 19l (cd44990) | Socket waits (PDO MySQL, streams, curl) on an epoll of each PHP thread, where a thread with nothing to run sleeps and Go wakes it through an eventfd | `/mysql` +19.8% ± 1.7% (CPU per request 88.3 to 69.4 µs), curl CPU per request -18.0% ± 2.7%, hello -0.5% ± 0.8% |
| 19m (a3b2e7f) | An `offload()` job goes from its request thread straight into the inbox of an offload thread and its result straight back: two wake-ups of threads, where it took four | An empty job 99,987 to 35,585 ns; a job of 50 µs costs 87 µs of CPU, where it cost 165 |
| 19n (a3fd582) | `Channel::send()` with room and `recv()` of a buffered value no longer go through `select()` | Send + receive 1,170 to 102 ns, round trip between two fibers -22.0% |
| 19o (81eaaae) | The scheduler's hot path in C: the context of each fiber, the idle fibers, the ready queue, and the parked waits with their timers | `sleep(0)` ×64 1,379 to 675 ns, `Context::current()` 69 to 33 ns, `/mysql` +15.8% ± 1.5% (a PDO query parks its fiber three times), hello +2.7% ± 1.0% |

### What stays open

- `/pgsql` lost 3.0% in 19j and is +3.9% over the whole series. A PDO pgsql
  query is a Go operation, so each one still takes a goroutine and two
  wake-ups; `/mysql`, which waits on its own socket, no longer does.
- `Go::call` from one fiber on a thread with nothing else to do takes about
  31 µs: the thread sleeps, and waking it costs most of that. From 64 fibers
  at once it is 2.3 µs a call.

### The machine, and the benchmark of the core operations

The smallest operations ran at one of two speeds from run to run of the same
binary, and a route seemed to lose 1.7% on code that had not changed. Both
were the machine. The cloud VM runs everything 1.3 to 2.1 times slower for
0.1 to 0.7 s at a time, at no fixed moment: a C program with no PHP and no Go,
alone on a CPU, shows it too, and a busy neighbour CPU makes no difference.
Code that calls and touches memory loses more in such a stretch than a bare
loop. Where code and data sit in memory moves these operations by about 1%,
across starts and across builds.

So the core operations are measured in short pieces. `coreops/server.php`
runs each operation in 25 pieces, in turn with the pieces of the others, and
its fastest piece counts; five long rounds in a row could all fall inside one
slow stretch. Six runs then agree to under 1% (`Context::current()` 60.5 ±
0.2 against 28.0 ± 0.0 ns for 19n and 19o), where twelve runs of the old way
left a standard error of up to 7%.

```sh
coreops/run.sh old/cairo > out/coreops-old-1.txt   # in turn, several times each
coreops/run.sh new/cairo > out/coreops-new-1.txt
coreops/compare.py out old new
```

For the routes, a slow stretch is shorter than a round of 4 s and hits both
binaries alike over 40 rounds. The 1.7% went away with more rounds: 120
rounds give -0.5% ± 0.7%, with the same CPU per request.

## 20. Five features removed (no speed change)

[cairophp/cairo#38](https://github.com/cairophp/cairo/pull/38) removes
`Cairo\Sql`, `Cairo\Http\Client`, the Revolt driver, the repeated query
detector (`$app->repeatedQueries()`) and the `cors()`, `rateLimit()` and
`gzip()` middleware. It is not a performance change: the reason is a smaller
set of extensions (4,582 lines less, and the Go MySQL driver with it). It is
here because this suite changed with it and because a removal is also
measured.

What changed in this suite: `apps/cairo/server.php` lost the routes
`/client`, `/sql-pgsql` and `/sql-mysql` and the `BENCH_REPEATED_QUERIES`
switch, and `run.sh` and `ab.sh` lost the three cases. The rows of
`Cairo\Http\Client` and `Cairo\Sql` in the tables above and in the README
are the record of their dates; a current Cairo cannot run them. Steps 1f,
2a, 10 and 13 are about `Cairo\Sql` and the detector and stay as history.

What it measured, as in step 19 (the cloud VM, the server on 2 CPUs with 4
PHP threads, wrk at 64 connections, 40 alternating rounds of 4 s), `main`
before it (1876d8f) against its last commit (3332ac7):

| Case | Before | After | Difference |
|---|---:|---:|---|
| hello | 50,832 | 50,016 | -0.9% ± 1.9%; CPU per request 38.8 to 39.4 µs |
| `/pgsql` | 18,033 | 17,630 | -1.8% ± 1.5%; CPU per request 104.0 to 106.0 µs |
| `/mysql`, first 40 rounds | 27,705 | 26,468 | -4.0% ± 1.4%; CPU per request 67.0 to 69.2 µs |
| `/mysql`, second 40 rounds | 27,639 | 27,452 | -0.3% ± 1.6%; CPU per request 66.7 to 67.3 µs |
| `/mysql`, all 80 rounds | | | -2.1% ± 1.1% |
| The binary of a native build | 29.35 MB | **23.22 MB** | -20.9% |

The first MySQL run stood out for a change that only removes code, so it was
checked. Profiles of both builds show no function that got slower: the
difference of the slow run is spread over the kernel, `libphp.so` (the same
file for both builds) and the binary, as in a slow stretch of the machine
(step 19, "The machine, and the benchmark of the core operations"). Per
request both builds make the same system calls (15.2 and 15.6) and thread
switches (0.67 and 0.61), the core operations of `coreops/` are within 3% in
both directions, and a second 40 rounds gave -0.3%. Reading: no change that this machine can measure. The
three routes lean one to two percent low, none by more than two standard
errors, and nothing points at a cause in the code.

## 21. The extensions round begins: gRPC messages and PDO PostgreSQL without JSON

One pull request, [cairophp/cairo#39](https://github.com/cairophp/cairo/pull/39),
with a commit for each step: candidates 17 and 18 of the list of
optimizations, and then the rest of gRPC (the client, and both directions
of a stream). Its description has the options that were compared and the
tests; this is the record of what each step measured.

Until here a gRPC message went from protobuf's bytes to a message object, to
protojson's text, to PHP's array, and the same way back, and every reply of
a stream was a Go operation of its own. PDO PostgreSQL sent each request to
Go as JSON, with parameters as base64 inside it, and got its answer as JSON
again.

### How it was measured

The cloud VM of step 19, the server on 2 CPUs with 4 PHP threads, the load on
the other two. gRPC: ghz with 4 connections and 64 concurrent calls, 20
alternating rounds of 4 s, each commit's binary against the one before it;
"unary" is `SayHello`, "stream" is `CountUp` with 100 replies, counted in
calls. `/pgsql`: wrk at 64 connections, 40 alternating rounds of 5 s. A
figure after "±" is one standard error.

### Each step

| Step | What changed | Unary, calls/s | Stream of 100, calls/s |
|---|---|---|---|
| 17a | The descriptors of the `.proto` files are protobuf-go's own (`protodesc.NewFile`) instead of the compiler's wrappers | 19,227 → 18,851 (-1.7% ± 1.7%) | 1,833 → 1,946 (+6.6% ± 2.2%) |
| 17b | `internal/pbwire` converts between protobuf's bytes and PHP's array directly; what it does not convert exactly as protojson would goes through protojson | 18,335 → 19,403 (+6.1% ± 2.0%); CPU per call 75.8 → 64.0 µs | 1,991 → 3,202 (+61.5% ± 4.0%); CPU per call 988 → 586 µs |
| 17c | A streamed reply is queued in Go by one direct call (`cairo_grpc_send()`) instead of an operation | 19,703 → 19,789 (+0.8% ± 2.4%) | 3,290 → 5,046 (+54.2% ± 3.7%); CPU per call 578 → 325 µs |
| 17, all | `main` (48404fb) against 17b in one run, then 17c against 17b | 18,136 → 19,403 (+7.4% ± 2.1%) | 1,686 → 3,202 → **5,046**, about 3 times |

| Step | What changed | `/pgsql`, req/s |
|---|---|---|
| 18 | The driver's requests and answers cross as arrays in the binary form, parameters as bytes | 17,655 → 18,055 (+2.6% ± 1.2%); CPU per request 105.8 → 103.5 µs |

Per message, in a Go benchmark of a small message (`BenchmarkMessage`): to
PHP 2,225 ns and 25 allocations through protojson, 117 ns and none directly;
from PHP 2,960 ns and 26 allocations, 160 ns and one. 17a's first run is
against `main`; in the run of 17b the same pair gave +19.0% ± 2.7% on the
stream, so its size is less certain than its sign.

### What the profiles say

A streamed reply costs 3.26 µs of the server's CPU after 17c (11.7 µs on
`main`). The call from PHP into Go and back is 0.10 µs of that. The plan had
the replies go through the queue of answers that the core has since step
19j, with no call at all: that could save 3% at most, before the cost of a
second hop through the goroutine that collects the queue, and it would
report a failed send late. So it was not built. What is left is PHP running
the handler and the generated classes, grpc-go and HTTP/2, and Go's
allocator.

On `/pgsql`, JSON and base64 were 3.6% of the server's CPU and are 0.3%
(the route's own `json_encode`); `internal/wire` went from 0.4% to 0.7%.
The larger part of a PostgreSQL query is elsewhere and untouched: the query
is a Go operation (the hand-over to a goroutine and back, and pgx waiting in
Go's poller), where PDO MySQL waits on the thread's own epoll. `/pgsql`
costs 104 µs of CPU per request against 67 µs for `/mysql`.

### The rest of gRPC: the client and both directions of a stream

After 17c a streamed reply was cheap to send from a handler, and everything
else on a stream was still a Go operation per message: the fiber parks, a
goroutine does the one call, an event comes back and the thread wakes for
it. Reading a message cost about 15 µs of CPU on the side that read it, and
sending a request on a client's stream about 17 µs. `Cairo\Grpc\Client`
also still converted through protojson.

The client is measured on a front server whose route makes the call to a
second Cairo server: wrk at 32 connections against the front, which has 2
CPUs and 4 PHP threads, 20 alternating rounds of 4 s. The handler that
reads is measured with ghz as before, on `JoinNames` with 100 messages per
call.

| Step | What changed | Measured |
|---|---|---|
| 17d | The client uses the server's converter and passes raw bytes to grpc-go; a method is resolved once instead of hashing its `.proto` files on every call | A route with one unary call: 12,982 → 13,955 req/s (+7.7% ± 1.8%); CPU per request 140.1 → 128.4 µs. A route that reads a stream of 100 replies: 873 → 1,206 (+38.3% ± 1.7%) |
| 17e | Go reads a stream ahead of PHP, 64 messages or 1 MiB at most, and one `recv` operation brings all that has arrived; for a handler and for the client | The route that reads 100 replies: 1,238 → 3,618 req/s (+193% ± 4.8%); CPU per request 1,580 → 504 µs. A handler that reads 100 messages: 1,539 → 4,492 calls/s (+193% ± 4.9%); CPU per call 1,276 → 370 µs. Unary through the client, as a control: +1.9% ± 1.6% |
| 17f | A client stream's `send()` queues the request in Go with one direct call, as a handler's does since 17c | A route that sends 100 requests on a client-streaming call: 919 → 2,998 req/s (+227% ± 5.9%); CPU per request 2,101 → 609 µs. The route that reads 100 replies, which opens with one operation less: +5.2% ± 2.7% |

`main` (48404fb) against the finished branch in one run of 10 rounds, on the
same VM later the same day (it had restarted in between and was slower:
`main` served 15,714 unary calls per second here against 18,136 in the
morning):

| | `main` | Branch | Change | CPU per call or request |
|---|---|---|---|---|
| Unary calls served | 15,714 | 17,422 | +11.1% ± 2.1% | 89.0 → 72.8 µs |
| A handler sends 100 replies | 1,539 | 4,337 | +183% ± 9% | 1,283 → 385 µs |
| A handler reads 100 messages | 977 | 4,082 | +320% ± 14% | 2,019 → 411 µs |
| A route makes one unary call | 12,188 | 12,583 | +3.3% ± 2.0% | 149.0 → 142.3 µs |
| A route reads 100 replies | 802 | 3,140 | +294% ± 13% | 2,433 → 577 µs |
| A route sends 100 requests | 811 | 3,244 | +301% ± 11% | 2,370 → 564 µs |

The first three rows are calls per second, the last three requests per
second of the front server.

What is left, from profiles of the front server on the finished branch. In
a unary call through the client, grpc-go and HTTP/2 are about 26% of the
front's CPU (its `Invoke` 11.5%, its writer 9.6%, its reader 5.0%) and the
conversion both ways 0.65%; the call stays one Go operation, since it has
to wait for its reply. Reading a stream, the goroutine that reads ahead is
19.7%, nearly all of it grpc-go's `RecvMsg`, and the conversion 2.9%.
Sending on a stream, grpc-go's `SendMsg` in the writer is 15.6% and the
direct call from PHP 10.4%, of which the conversion is 3.6%.

Not done: when a stream's queue is full, the message that found it full is
converted a second time by the operation that waits for room. That costs
one conversion (0.15 µs) on a path that then waits for the network.

### Two crashes found on the way

The fuzz test of the new converter found a message that protobuf-go
(1.36.12) panics on: a map entry whose key comes a second time with another
wire type. On `main` a unary call recovers the panic, but in a
client-streaming or bidirectional method it happens in a Go operation that
nothing recovers, and the server stops. 17b refuses such a message with
INTERNAL in both places.

The client had the same hole from the other side: the same bytes in a
reply, from a server that an app calls, ended the Cairo process that made
the call, unary or streamed. 17d closes it, and its test
(`TestGRPCClientDamagedReply`) fails on the commit before.

## 22. The HTTP round: requests shaped like an application's

One pull request, [cairophp/cairo#40](https://github.com/cairophp/cairo/pull/40),
with a commit for each step: candidates 30, 31, 34 and 32 of the list of
optimizations. Candidates 23 and 33 were measured and nothing of them was
built. Its description has the options that were compared and the tests;
this is the record of what each step measured.

Until here every step was judged on hello and on one-query routes. This
round is judged on a request that an application makes, because a gain on
hello says little about one: the whole HTTP layer is about a third of this
request's CPU, and under 5% of a Laravel request's.

### The request, and how it was measured

`real/server.php` with `real/real.lua`: `GET /api/items/{id}?page=2` with
the 13 headers a browser sends (856 bytes), a check of `Authorization`, two
PDO MySQL queries through `Cairo\Pool` (one row, then 20 rows) and a JSON
answer of about 1.5 KB with five headers. Beside it: a POST of a 1 KB JSON
order with the same two queries, a public page of the same data cached for a
minute, uploads of 100 KB and 1 MB, and answers of 100 KB and 1 MB.

The cloud VM of step 19, the server on 2 CPUs with 4 PHP threads, wrk with
64 connections on the other two, MariaDB on the same machine. `real/rounds.sh`
runs the configurations in turn, in an order that rotates each round, 8 s
each after 2 s of warm-up; `real/rounds.py` compares them by the ratio of
each round. A figure after "±" in this section is the 95% interval of those
ratios (1.96 standard errors), not one standard error as in the sections
before. The machine's speed moved by a quarter over the evening, so only
figures of one run compare.

Before the round, the GET cost 125.5 µs of CPU: PHP 34.4 (the handler, PDO's
calls, the pool), the MySQL driver and its socket 27.4, Go's net/http 32.7
(reading and parsing 10.1, writing 8.0, the goroutine that watches the
connection 5.7), Cairo's Go 12.3 (dispatch 5.3, the route handler 4.4), the
kernel and Go's collector the rest. Without the database the same request
costs 58.2 µs, and hello with the same headers 46.5 µs.

### mysqlnd's statistics (candidate 19): measured, documented, not a default

With `mysqlnd.collect_statistics` on, PHP's default, the GET serves 12,084
req/s; off, 15,360: +27.3% ± 2.3% (10 rounds). A thread-safe PHP takes a
global mutex for every counter, and the request makes 20.7 futex calls with
them on against 0.45 off. On the one-row `/mysql` route it is +8.7%. Cairo
does not change PHP's default: the docs recommend the setting
([mysql.md](https://github.com/cairophp/docs/blob/main/mysql.md)), and
`real/php.ini` has it off for everything below.

### Each step

Each commit's binary against the one before it.

| Step | What changed | Measured |
|---|---|---|
| 30 | The route handler: PHP's answer is decoded from one copy of its bytes, with canonical header names and one slice for all values; the response shares those slices with the client's header; the cache finds its three headers by name; the request's header names are sorted on the stack | The GET: 13,506 → 14,013 req/s (+4.0% ± 3.1%, 20 rounds). `BenchmarkAPIRoute`: 5,363 ns and 45 allocations → 4,448 ns and 21 |
| 31 | A cached route makes its key and looks the entry up before it reads the request, and builds the event only when PHP is going to be called | The cached page: 69,419 → 73,678 req/s (+6.3% ± 4.0%, 12 rounds). `BenchmarkCacheHit`: 843 ns and 10 allocations → 560 ns and 6 |
| 34a | An upload is read into one buffer sized from `Content-Length` (1 MiB of it on trust, then doubling as it fills) instead of `io.ReadAll`'s buffer that grows and is copied | Upload of 1 MB: 1,010 → 1,637 req/s (+62.0% ± 5.5%). Of 100 KB: 5,868 → 9,986 (+70.4% ± 8.3%). 8 rounds |
| 34b | An answer of 32 KiB or more stays in the C memory PHP queued it in: the HTTP server writes it to the client from there and frees it, instead of the collecting goroutine copying it into a Go slice | Answer of 1 MB: 2,018 → 3,164 req/s (+58.1% ± 16.1%). Of 100 KB: 10,172 → 15,201 (+49.8% ± 8.8%). 8 rounds |
| 34c | A request's body is copied once on its way to the PHP thread instead of twice: the event leaves it out and the engine copies it behind the event, into the thread's message | Upload of 1 MB: 1,854 → 2,228 req/s (+20.2% ± 6.3%). Of 100 KB: 11,051 → 13,534 (+22.5% ± 3.1%). 6 rounds |
| 32 | PHP's side: `Request::header()` finds a canonical name with one array lookup, `Request::query()` parses the query string once per request, an answer skips `Form::track()` without files | `real/request-bench.php` on PHP's CLI: a handler's three headers, one query value and one parameter cost 1,485 ns before and 769 ns after. That is 0.7 µs of a request's 104 µs, too little for the rounds to show |

Before 34a, `io.ReadAll` was 41% of the CPU of a 1 MB upload (copying 28.1%,
zeroing 11.6%) and the copy into the event 10.7%; after it that copy was 17%,
which is what 34c removes. Before 34b the copy into a Go slice was 21.7% of
a 1 MB answer, with the page faults of a new megabyte of heap each time.

### `main` against the branch

`main` (f1f994a) against the finished branch, one run of alternating rounds
per row:

| Request | `main`, req/s | Branch, req/s | Change |
|---|---|---|---|
| The GET (16 rounds) | 15,389 | 15,748 | +2.4% ± 1.9% |
| POST of the 1 KB order (6 rounds) | 13,258 | 14,625 | +10.5% ± 3.3% |
| The cached page (6 rounds) | 62,584 | 65,823 | +5.4% ± 4.2% |
| Upload of 100 KB (6 rounds) | 6,451 | 13,265 | +106% ± 7% |
| Upload of 1 MB (6 rounds) | 1,111 | 2,173 | +96% ± 3% |
| Answer of 100 KB (6 rounds) | 10,839 | 16,708 | +54% ± 8% |
| Answer of 1 MB (6 rounds) | 2,069 | 3,210 | +56% ± 8% |

The GET's gain is small because its HTTP part already was: what the round
changes there is the route handler's 4.4 µs. The gains are where a body is.

### Middleware (candidate 23): measured, nothing kept

On the GET, against no middleware:

| Middleware | Change | Rounds |
|---|---|---|
| `accessLog()` | -5.9% ± 3.2% | 8 |
| `requestId()` | -4.5% ± 9.2% | 6 |
| `timeout(5.0)` | -3.0% ± 7.1% | 6 |
| All three | -13.3% ± 4.4% | 6 |

Only the access log and the three together are told apart from nothing. In
a profile the three cost about 10.6 µs per request: the access log about 6,
nearly all of it `log/slog` formatting the line, the timeout 2.6 and the
request id 1.8. Neither the timeout nor the request id makes a system call.

What was tried is under "Tried and not kept": the log line with typed
attributes, the logger behind a buffer, ids from a counter, a reused timer.

### Go's collector (candidate 33): already in place

Cairo sets Go's GC percent to 400 when `GOGC` is not set, since step 2b of
this record. The candidate was listed without that having been
checked. Measured again on the GET (10 rounds each run):

| `GOGC` | Against 400 |
|---|---|
| 100, Go's default | -14.7% ± 2.6% |
| 200 | -3.4% ± 2.7% |
| 800 | -0.3% ± 2.5% |
| 1600 | 0.0% ± 3.1% |

At 100 Go collects 45 times a second against 8, and each collection stops
Go's side for 1.5 to 3 ms. Past 400 there is nothing left to gain, so the
setting stays.

## 23. The rest of the list: socket waits, thread recycling, Octane's fiber mode

Candidates 20, 26, 27 and 28 of the list of optimizations, in
cairophp/cairo (20 and the core's part of 26) and cairophp/octane (the
driver's part of 26, 27 and 28), a commit for each. Two of the four did not
do what the list had promised, and this section says so with the numbers.

Machine and method as in step 22. The Laravel figures are the app of the
Laravel benchmark through Octane with the Cairo driver: the server on 2
CPUs, wrk on a third, MariaDB and the upstream service on the fourth.

### 20. A hooked socket's read and write are tried first

A read or a write of a hooked stream (PDO MySQL's, `fsockopen`) asked the
kernel with `poll()` whether the socket was ready before every call, and
PHP's own read polled once more after the fiber's wait. Now the hook calls
`recv()` or `send()` without waiting, and the fiber waits only when the
socket is not ready. The end of a stream and every error are left to PHP's
own read and write.

The GET of step 22 (two MySQL queries):

| | Before | After |
|---|---|---|
| System calls per request | 19.29 | 15.70 |
| of which `poll` | 6.00 | 0 |
| of which `recvfrom` | 2.00 | 3.99 |
| Server CPU per request, first run (6 alternating pairs, each lower) | 99.8 µs | 95.5 µs |
| Server CPU per request, two hours later (8 alternating pairs, 4 lower) | 114.0 µs | 114.5 µs, +0.5% ± 1.8% |
| Requests per second (24 rounds) | 17,430 | 17,574, +0.9% ± 1.8% |

Four system calls fewer per request is what is certain (counted again two
hours later: 21.65 and 17.86). The 4% of CPU of the first run did not come
back in the second, on a machine that had become 15% slower by then, and
the requests per second are inside the interval both times. A `poll()` of
one socket is cheap, so the honest size of this step is about 1% of the
request's CPU, below what these runs can show. The list had estimated +2%.

### 26. Thread recycling

The list: "recycling counts requests per app and the replacement boots
before the old one leaves: up to +8% req/s, -25% p99 on fibers 4x64".

**The requests per second are not there.** Laravel hello on fibers 4x8 with
64 connections gives the same requests per second and CPU per request with
a thread replaced every 500 requests, every 4,000, and never (0 replaced in
the run); run-to-run noise is about ±5%. Recycling costs no throughput
today. A first run that seemed to show +5% with recycling off was noise,
and was not off: see the driver's bug below.

**What was real is a stall.** Go put the new thread in the old one's place
the moment it was created, before it had run `server.php`, so every request
that came during the boot waited behind it. Now the new thread tells Go when
it first comes to its loop, and the old one serves until then.

| Laravel hello, a thread replaced every 500 requests | Before | After |
|---|---|---|
| Fibers 4x8, 4 connections: 99.9th percentile (3 runs) | 14.5, 15.6, 15.5 ms | 7.4, 8.9, 9.1 ms |
| the same: 99th percentile | 5.9 to 6.3 ms | 5.1 to 5.4 ms |
| Isolated, 40 threads, 16 connections: 99.9th percentile | 52.7, 55.5, 64.5 ms | 36.9, 34.6, 39.2 ms |
| the same: 99th percentile | 23.2 ms | 20.8 ms |

`examples/supervise` with a boot of 600 ms: the slowest request during a
recycle was 603 ms and is under 300 ms now, which is the new test.

**The driver.** Octane's `--max-requests` is a count for one worker, which
is one booted app. A thread in fiber mode holds `--concurrency` apps, and
the driver gave the thread the count of one, so with the defaults a thread
was replaced after 500 requests, about 62 for each of its 8 apps. The
thread's limit is now `--max-requests` times `--concurrency`: 96 threads
replaced in 25 s before, 11 after, and the 99.9th percentile on fibers 4x8
with 4 connections is 9.9 to 11.4 ms with this alone and 6.9 to 7.9 ms with
both parts.

**A bug found on the way:** `--max-requests=0` did not turn recycling off.
The driver read "0" as not set and used 500. Fixed, with a test.

**A fact found on the way:** Go's HTTP server waits up to 5 s at its stop
for a connection that a client opened and never used. A stop with one such
connection takes 5.2 s on `main` too. One test's client left such a
connection in one run of five once answers during a recycle came faster,
and the test now closes its idle connections first.

**On a request that recycles nothing** the core's part changes nothing: the
GET of step 22, the build before against the build after, 15,794 and 15,648
req/s, -0.8% ± 2.6% with a median of 0.0% (20 rounds).

### 27. Requests per thread in fiber mode

The list asked for 8 to 10 as the default. **The default was 8 already**, so
no code changed; what was missing is when to raise it. A page with two
Eloquent queries and two HTTP calls to another service, 256 connections,
median of 3 runs of 10 s, memory once every app has booted:

| | Calls answer in 20 ms | Calls answer in 200 ms | Memory (PSS) |
|---|---:|---:|---:|
| isolated, 40 workers | 534 | 95 | 207 MB |
| fibers, 4 workers x 8 | 540 | 76 | 136 MB |
| fibers, 4 x 16 | 565 | 150 | 165 MB |
| fibers, 4 x 32 | 505 | 296 | 264 MB |
| fibers, 4 x 64 | 442 | 527 | 364 MB |
| fibers, 8 x 8 | 548 | 153 | 177 MB |

With calls of 20 ms the two CPUs are the limit and more requests at once
only share them: 64 per thread is 18% slower than 8 and its 99th percentile
is 1,030 ms against 528 ms. With calls of 200 ms the wait is the limit, and
each doubling of the requests per thread doubles the requests per second.
Hello with 64 connections is level across the shapes (2,009 to 2,301).
The driver's README has the table and the rule.

### 28. The statics of an app in fiber mode

In fiber mode the driver puts the statics that belong to an app in place
before each request and reads them back after it, 43 of them on Laravel 13,
through Reflection. The list estimated 1% of the CPU and proposed to do it
without Reflection.

| Measured | Result |
|---|---|
| The two steps 200,000 times in a loop on PHP's CLI, Reflection | 4.7 µs |
| the same with a closure bound to each class, or to each property | 4.0 to 4.5 µs |
| The two steps inside the server (Laravel hello, 2 connections) | 21.5 µs: putting in place 10.5, reading back 11.0 |
| each property on its own inside the server, 200 times in a row | 4.1 µs for all 43 |

**Reflection is not what costs.** In a loop the step is cheap whichever way
it is written. After a whole Laravel request the 43 properties and their
values are no longer in the CPU's caches, and each is several memory reads
away: that is the difference between 4 and 21 µs, about 2% of a hello
request of 1,000 µs and 0.6% of the page of candidate 27.

Kept: the read-back loops over the properties itself instead of calling a
closure for each (`array_map`): 11.0 → 8.8 µs inside the server.

Not built: a way in Cairo's core to hand a request its app's stored statics
as a whole. Cairo copies its own start values into each request first, and
the driver then overwrites them one by one; handing over the stored set
would save most of the 20 µs. It is a new public API in the part of the
core that keeps the state of requests apart, for 0.6% of a real page. Put to Mohamed, who
chose to leave it.

### `main` against the branch

The GET of step 22, `main` (3b8ea18) against the finished branch of
cairophp/cairo: 15,852 and 15,634 req/s, -1.3% ± 2.2% (16 rounds). This
round does not make that request faster, and within what the machine can
show it does not make it slower. What it changes is elsewhere: four system
calls fewer per request, no stall behind a booting thread, a driver that
recycles as Octane means it, and two entries of the list that are now
closed with their real numbers.

## 24. The end of the list: the PHP side of a socket wait, and `Pool::with`

Candidates 25 and 32 (its rest) of the list of optimizations, the last two
that were open. One is built, in cairophp/cairo; the other is measured and
nothing of it is kept. A first version of the built one made Laravel 5%
slower, and this section says how that was found and what it was.

Machine and method as in step 22. Neither candidate had ever been sized, so
both began with a measurement inside the running server: `hrtime()` around
the PHP in question and `clock_gettime()` around the C, added for the
measurement and taken out again, on the GET of step 22 (two MySQL queries)
with one PHP thread and 8 connections, so that the thread is not waiting
for a CPU while it is being timed.

**PHP that runs between two waits is several times slower than the same
PHP in a loop.** A call of a small PHP method costs about 0.25 µs here,
where a loop measures 0.05: after a whole request of other fibers, its
code and data are no longer in the CPU's caches. Step 23 found the same
for the statics of an app. An estimate from a loop is of no use for this
kind of code.

### 32. A fiber's wait on a socket

A read of a hooked socket that finds nothing waits: every MySQL query does
at least once. On `main` that wait went from C into PHP and ran seventeen
PHP functions: is the hook on (six calls), may the thread wait itself
(two), a `Waiter` object, the socket into the thread's epoll, the
deadline, the park, and the same undone after it. When the socket was
ready, the loop returned its number to PHP, which looked up the `Waiter`
and woke it.

| One wait on a socket, time of the thread outside the fiber's suspension | |
|---|---|
| `main` | 5.0 to 5.3 µs, and 0.5 µs more in the loop when the socket is ready |
| the arming, the park and the wake-up in C (`cairo_wait_socket()`) | 3.2 to 3.8 µs |
| and the app's hook flags read once instead of at every wait | 2.9 to 3.3 µs |

Now one call into C arms the socket and parks the fiber, the thread's
table of who waits on which socket is in C, and the loop wakes the fiber
itself. `Waits` in PHP lost three methods, a property and an object for
each wait. What is left of a wait: 1.9 µs of PHP before the C call (eight
functions: the fiber's context, the scheduler, whether its context has
ended, its deadline), 0.65 µs for `epoll_ctl`, 0.35 µs after it.

The GET makes two such waits, so about 5 µs of its 105 µs of CPU are gone.
System calls are the same in kind and number (`epoll_ctl` 1.95 and 1.93 a
request).

| Requests per second against `main`, alternating rounds | |
|---|---|
| The GET, first version, 20 rounds | +2.4% ± 1.9% |
| the same, 20 rounds an hour later | -1.0% ± 2.5% |
| the same, 20 rounds after that | +2.7% ± 2.8% |
| The GET, final version, 20 rounds | +1.9% ± 3.5% (median +2.8%) |
| Server CPU per request, first version, 10 rounds | -2.8% ± 3.2% |
| Laravel through Octane, fibers 4x8, the dashboard of step 23 at 64 connections, final version | 539 against 520 (6 and 12 runs of 10 s; runs spread ±3%) |

**The requests per second are not proven.** The machine was noisy that
night: single rounds of 8 s differ by ±10%, and one series of twenty came
out below zero. Every other series is above it and they agree on about 2%,
which is what 5 µs of 105 should give. The firm numbers are the time of a
wait above.

**The first version made Laravel 5% slower** (dashboard: 492 requests per
second against 520, in both orders). It woke every fiber whose socket was
ready in one call of the loop, and in the same call it took the next event
of the inbox. `main` does neither on a thread that has nothing else to
run: it takes one socket a turn, and no event while a socket is ready.

My first reading of the cause was wrong. I took it for the clock that Go
reads: how long a thread has run PHP since it last came to its loop, after
which dispatch passes it over (`stuckAfter`, 5 ms). A cross-check with one
build for each difference says otherwise:

| Laravel dashboard, fibers 4x8, 64 connections, 6 runs of 10 s each, orders mirrored | Requests per second |
|---|---|
| One socket a turn, no event with it (final version, as `main`) | 548 ± 6 |
| Every ready socket in one call, no event with them | 542 ± 8 |
| Every ready socket in one call and an event with them (the first version) | 520 ± 7 |
| the same, with Go's clock begun again between fibers | 528 ± 3 |
| One socket a turn and an event with it | 504 ± 3 |

**The order is the cause.** An event is most often a new request, and PHP
begins it before it runs the fibers that are ready. A fiber whose socket
is ready runs for a short time and then waits again, on its next query or
upstream call; a new request computes for longer before its first wait.
Begun ahead, it delays the waits of all the requests that are under way.
How many sockets a turn takes changes nothing that the benchmark can see,
and neither does the clock.

One socket a turn is kept for another reader of that clock, the blocking
detector: it would report fibers that each ran for a short time. A test
holds it: ten fibers whose sockets are ready at the same moment and that
each compute for 30 ms are not reported as blocking with a threshold of
100 ms. It fails on the first version.

Not built: the eight PHP functions that are left. Without them a wait
would be about 1 µs, but whether a context has ended and when its deadline
is are PHP's to say today (`Context`), and C would have to keep both.

### 32. The clock reads of the loop

The profile of the GET has 0.6% of the server's CPU in `clock_gettime`
below `cairo_next_event()`. A read costs 30 to 40 ns on this machine and a
call of the loop makes two: the wall clock for when the thread began to run
PHP, which Go compares with its own, and the monotonic clock for the
timers. Part of the 0.6% is the reads of the short watch before a thread
sleeps (step 19), which is waiting, not work. One read less in a call would
be 0.1% of the GET and would put both sides on one clock. Not changed.

### 25. `Pool::with`

| `$pool->with(fn)` inside the server, without the time in `fn` | |
|---|---|
| Borrowing a connection | 0.70 µs |
| Giving it back | 1.35 µs |
| Giving it back with two calls less (no exception object for a context that has not ended, no look for a waiting fiber when none waits) | 1.23 µs |

2 µs of a request of 105 µs, in six PHP calls: the fiber's context,
whether it has ended, the transaction check of PDO, the fiber that waits
for a connection. The two trims saved 0.1 µs, inside what the probe tells
apart from run to run, and nothing in requests per second (+2.2% ± 1.3%
with them against +2.4% ± 1.9% without, on top of candidate 32). **Not
kept.** Less than this would mean a pool in C, for 2% of a small request.

### Where the list ends

All 34 candidates are closed except 21, 22 and 29, which are set aside.
What the measurements of this step leave as a lead: a wait on a socket that
does not enter PHP (about 2 µs a query).

### Checked after: the fibers that one tick of the timers wakes

The loop wakes every fiber whose time is up in one call, takes an event in
the same call, and PHP runs them all without the thread coming back to its
loop: the two things the first version above did for sockets. Measured
with one build for each change, none of them kept:

| | Today | Go's clock begun again between fibers | Fibers whose time is up run before a new event |
|---|---|---|---|
| Plain PHP: a request sleeps 50 ms, then computes 1 ms; 4 threads, 64 connections | 1,087 ± 3 (8 rounds), 1,082 ± 6 (5 rounds) | 1,012 ± 2 | 1,043 ± 6 |
| Laravel through Octane, fibers 4x8: two queries and two sleeps of 20 ms, 64 connections | 609 ± 5, 623 ± 4 | 606 ± 3 | 627 ± 3 |

**Nothing to gain, and the plain request loses 4 to 7% with either
change.** Here the new request is the short one (it goes to sleep at once)
and the fibers that woke are the ones that compute, so today's order is
the right one for them. And a thread that has ten such fibers to run does
keep a new request waiting, so dispatch is right to pass it over: with the
clock begun again between fibers it no longer does, and the median wait
grows from 57 to 64 ms. A rule in dispatch that gives a thread no more
requests than `maxInFlight` allows was tried on the same pages too: 601 ±
2 against 609 ± 5, and on the dashboard 512 ± 4 against 510 ± 3 (both on
the build that wakes every ready socket). Nothing.

**One fault is real: the blocking detector blames the wrong fiber.** Ten
requests that sleep until the same moment and then each compute for 30 ms
are reported as one that kept its thread for 100 to 120 ms, on `main` and
on this branch. The detector reads the time since the thread last came to
its loop, and several fibers ran in it. It needs a clock of its own that
begins again between fibers (dispatch must keep the one it has, see the
table).

**Fixed after, in cairophp/cairo#43.** The thread notes in its mailbox when
it goes on from one ready fiber to the next, and the detector is told the
later of that and of when the thread left its loop. Dispatch reads what it
read before. A turn that runs one fiber, which is the path of a socket
wait, pays nothing; each further fiber of a row costs one clock read (30
to 40 ns).

| Against the build before | |
|---|---|
| Ten tasks, or ten requests, that sleep 200 ms and then each compute 30 ms; threshold 100 ms | 1 and 2 reports before, none now |
| Five such tasks of which the last blocks for 300 ms | one report, with its stack |
| The GET of step 22, two series of 10 alternating rounds | +4.2% ± 1.4% and -0.0% ± 3.0%: no change |
| The request that sleeps 50 ms and computes 1 ms, 5 rounds | 1,087 ± 2 against 1,080 ± 4 |

## 25. Before the release: isolated mode's hand-over between two requests

A check of `main` (35e47c9, after the work on the market gaps) against
v0.5.0 before the next release, and the one change it led to,
[cairophp/cairo#60](https://github.com/cairophp/cairo/pull/60). The full
report is in the project's notes; this is the record of what was measured.

Machine and method as in step 22: the cloud VM, the server on two vCPUs,
wrk on the other two, the GET of step 22 (two MySQL queries) and Laravel
through Octane, rounds alternating the binaries, means with their standard
error.

**`main` against v0.5.0: no change in speed, more memory.** The GET at 64
connections: fibers -0.9% ± 1.8%, isolated -2.2% ± 2.5%, the same p50 and
p99; with one client 1,814 against 1,727 req/s. Laravel hello and dashboard,
isolated 40 threads and fibers 4 × 10, within 2% either way. The process
holds 7 to 12 MB more, and 8.7 MB of it are pages of a binary that grew
from 23.4 to 35.8 MB (the Mercure hub is 5.8 MB of that: a `nomercure`
build is 30.0 MB), which this kernel keeps resident whole.

**Isolated mode doubles the cost of a small request.** A hello costs 84 µs
of CPU in isolated mode and 42 µs in fiber mode, with 2.9 thread switches
per request against 0.5 (the GET: 300 against 125 µs, 8 switches against
2). Between an answer and the thread's next request Go ran two goroutines
in turn while the PHP thread slept: the collector handed the answer to the
request's goroutine, which woke and gave the thread's slot back (step 16),
and the next goroutine that waited for a slot woke, encoded its event and
only then woke the thread. A longer watch of the inbox before the thread
sleeps (30 µs instead of 6) made the hello slower, 81 to 101 µs: the spin
takes the CPU that the hand-over needs.

**Change.** The collector gives the slot back itself, right after it hands
the answer over, so that the goroutine waiting for that thread is the one
Go runs next (the goroutine readied last goes first on its P), and a
request encodes its event before it waits for a slot.

| Against `main` | main | #60 | |
|---|---|---|---|
| hello, isolated, 4 threads, 64 connections (8 rounds) | 22,734 | 25,003 | +10.0% ± 1.6% |
| CPU per hello, isolated | 84.5 µs | 77.0 µs | |
| The GET of step 22, isolated | 5,879 | 6,260 | +6.5% ± 2.7%, p50 10.3 to 9.6 ms |
| The GET of step 22, fibers | 12,808 | 12,891 | no change |
| Laravel hello, isolated 40 threads (5 rounds) | 1,741 | 1,781 | +2.3% ± 2.4% |
| Laravel dashboard, 256 connections, isolated | 432 | 446 | +3.3% ± 3.6%, p99 667 to 633 ms |
| Laravel fibers 4 × 10, hello and dashboard | 1,987 and 463 | 1,932 and 467 | no change |

Memory is the same within 1 MB. Laravel's gain is inside the noise: one of
its requests costs about 1.1 ms of CPU here, against the 7.5 µs saved.

**What is left of the hand-over.** A hello in isolated mode still costs 35
µs of CPU more than in fiber mode. A queue in C from which a thread takes
its next request before it sleeps could remove most of it, but it is a
change to the core that recycling, reload, deadlines and classic mode must
all follow, and it can give Laravel 3% at most. It waits until after the
release.

## 26. Classic mode: a PHP request for each request, made cheaper

Classic mode (`concurrency('classic')` with `scripts()`) after the find
round on all three modes, in one pull request with a commit per change,
[cairophp/cairo#61](https://github.com/cairophp/cairo/pull/61), and a docs
note, [cairophp/docs#37](https://github.com/cairophp/docs/pull/37).

Machine and method as in step 22: the cloud VM, the server on two vCPUs,
wrk on the other two, MariaDB on the last one, 16 classic threads, 64
connections, rounds alternating the binaries. The real request is a script
with the two MySQL queries of step 22 (persistent PDO).

**Where a classic request went.** Each one starts a PHP request on its
thread, so everything a fiber-mode thread does once ran for every request:
the runtime's files, `server.php`, the declaration sent to Go and compared
there, `cairo_info()`'s JSON, `Superglobals::fill()`'s filter of
`$_SERVER` (a `getenv()` per key, each under PHP's process-wide lock: 206
keys here), PHP's own copy of the environment into `$_SERVER`, and a new
fiber, whose stack is mapped and unmapped with a TLB shootdown on every
CPU.

| Change (each against the one before) | before | after | |
|---|---|---|---|
| The filter reads the environment with one `getenv()` | 2,566 | 2,712 | +5.7% |
| A thread keeps its `cairo_info()` answer | 2,691 | 2,850 | +5.9% |
| `SA_ONSTACK` on PHP's signal handlers once per process | 2,850 | 2,865 | noise, fewer system calls |
| A `scripts()`-only thread checks its declaration once | 2,765 | 2,837 | +2.6% |
| No copy of the environment into `$_SERVER` after that check | 2,824 | 3,156 | +11.8% |
| The request runs on the thread's own stack, not in a fiber | 3,369 | 5,383 | +60% |
| The deadline ends the script's own waits on sockets and sleeps (30 s deadline) | 5,133 | 5,010 | noise |

**All of it against `main` (d1f94a4):**

| | main | #61 | |
|---|---|---|---|
| The real request (8 rounds) | 2,524 ± 34, 779 µs CPU | 5,440 ± 39, 353 µs CPU | +116%, p50 24.6 to 11.1 ms |
| hello.php (6 rounds) | 4,326 ± 65, 447 µs CPU | 14,684 ± 176, 133 µs CPU | 3.4x |
| The GET of step 22 in fiber mode (6 rounds) | 18,315 ± 297 | 18,929 ± 281 | no change |

The process holds about 7 MB more with 16 classic threads (98 to 105 MB).

**A persistent PDO connection** (docs only) takes the real request from
757 to 630 µs of CPU, about 20% more requests a second, as it does under
PHP-FPM.

## 27. PostgreSQL: PHP's own pdo_pgsql on libpq instead of Cairo's Go driver

[cairophp/cairo#78](https://github.com/cairophp/cairo/pull/78), docs
[cairophp/docs#48](https://github.com/cairophp/docs/pull/48).

**What it changes.** Cairo's driver for PDO pgsql was C on the PDO side and
pgx in Go. Each query was a Go operation: two crossings, a goroutine, and
results that went through Go's memory before PHP's. PHP's own `pdo_pgsql` on
libpq now does the work, and only libpq's waits are Cairo's: libpq waits in
`poll()`, which the binary defines, and that parks the fiber on the
thread's epoll. A new connection has `PDO::PGSQL_ATTR_DISABLE_PREPARES` on:
pdo_pgsql's own default prepares, executes and deallocates each statement,
three round trips, which measured 42 to 54% slower in the prototype.

Machine and method as in step 22: the cloud VM, server on two vCPUs, wrk on
the other two, 64 connections, 12 rounds alternating the binaries for each
mode. The real request makes two PostgreSQL queries (`/api/pgitems`).

| Mode | main (1c3fd91) | #78 | paired |
|---|---|---|---|
| fibers | 6,481 ± 280 req/s, 230.6 µs CPU | 8,536 ± 272, 153.6 µs CPU | **+33.5% ± 5.1** |
| isolated | 3,229 ± 80, 491.4 µs CPU | 4,733 ± 138, 327.7 µs CPU | **+47.4% ± 5.5** |

p50 goes from 8.9 to 6.7 ms in fiber mode and 18.9 to 12.6 ms in isolated
mode. The process holds 3 to 8 MB more, because libpq and its OpenSSL are
now linked in.

**Why the async variant (B) lost.** B was a driver of our own on libpq's
asynchronous API. Its p99 had a tail of about 1 s. The cause was its cancel
path: when a client left, B called the blocking `PQcancel` and then drained
with `poll(fd, 1000)` on the thread. libpq had already read the reply into
its TLS buffer, so that poll waited its full second with every fiber of the
thread. #78 never waits on the thread for a query that was cut: it shuts
that connection's socket instead.

## 28. opcache's JIT on by default, and libpq looked for once

[cairophp/cairo#82](https://github.com/cairophp/cairo/pull/82) (JIT), docs
[cairophp/docs#51](https://github.com/cairophp/docs/pull/51);
[cairophp/cairo#81](https://github.com/cairophp/cairo/pull/81) (libpq).

**JIT.** PHP 8.4 turned opcache's JIT off by default. The server now
defaults to `opcache.jit = tracing` with a 64 MB buffer where PHP has the
JIT, and a `php.ini` that sets it keeps its value. Cloud VM as in step 22,
native build, PHP 8.5, the same `php.ini` (no JIT line) for both binaries:

| Case | main (c2d54f6) | #82 | paired | RSS |
|---|---|---|---|---|
| Laravel hello via Octane, isolated, 8 threads, 6 rounds | 2,045 req/s, 974 µs CPU, p99 53.6 ms | 2,288, 870 µs, p99 49.5 ms | **+12.1% ± 3.5** | 141 → 165 MB |
| real GET (MySQL), isolated, 16 threads, 8 rounds | 11,077, 173 µs | 12,420, 154 µs | **+12.3% ± 2.3** | 120 → 133 MB |
| real GET (MySQL), fibers, 8 rounds | 15,877, 109 µs | 16,637, 104 µs | **+4.9% ± 1.3** | 91 → 102 MB |

**libpq.** Where libpq is a shared library, the binary's `poll()` told
libpq's calls from the others by their return address, and while no libpq
was loaded (an app without pdo_pgsql) it looked for one on every `poll()`
with `dl_iterate_phdr()` and `strstr()`: 2% of the CPU of a MySQL app in
isolated mode by `perf` (`strstr` 1.67%, `dl_iterate_phdr` 0.29%), gone
after #81. wrk on 16 alternating rounds stays inside the noise: isolated
+1.8% ± 2.2, classic +3.1% ± 2.2.

## 29. Laravel on one app for a thread: a new world for each request, after a warm boot

[cairophp/laravel#4](https://github.com/cairophp/laravel/pull/4), on
`Cairo\World::keep()` ([cairophp/cairo#138](https://github.com/cairophp/cairo/pull/138)).

The runtime package boots one Laravel app for a PHP thread and runs each
request in a world on it. How the app is reset between two requests had three
options: a new world for each request and no resets, worlds that are used
again with Octane's resets copied, and the same with Octane's own worker.

**Root cause first.** A new world costs about 3 µs. A request in a new world
was slower than Octane's worker in a reused one because it starts with the
app as boot left it and so does Laravel's first-time work again: a model's
boot (about 250 µs for a model with relations), the inflector behind its
table name (130 µs), the first query on a new connection object (190 µs), the
model's attribute caches (about 100 µs a query). Octane's own work for a
request (its sandbox and listeners) costs 0.3 to 0.4 ms over the bare kernel.

**The change.** The thread does that work once, before its requests and
before the app's objects are kept, so every world starts with it done: the
models of `app/Models`, the inflector and the default connection's object
always, and whole requests to the paths an app names (`warm`), after which the
container is put back to what it held.

Cloud VM, PHP 8.6, native build of cairo main (e7c49ca), a Laravel 13 app,
pools on, two alternating passes of two 6 s runs, medians of four.

One thread with 64 requests at once, µs of the thread for a request:

| | hello | Two queries | Queries and an HTTP call (20 ms) |
|---|---|---|---|
| Octane's worker in a world that is used again | 794 | 2,182 | 3,614 |
| A new world, nothing warmed | 488 | 2,595 | 4,148 |
| **A new world after the warm boot** | **483** | **1,928** | **3,089** |
| The same with three warm paths | 462 | 1,622 | 3,076 |
| The bound of any list of resets: a reused world, no reset at all | 369 | 1,642 | 3,356 |

Four threads with 64 in flight each, requests a second (CPU µs a request):

| | hello | Two queries | Queries and an HTTP call, 256 connections |
|---|---|---|---|
| Octane's worker in a world that is used again | 2,263 (878) | 798 (2,504) | 537 (3,689) |
| **A new world after the warm boot** | **3,342 (598)** | **901 (2,208)** | 521 (3,800) |
| The same with three warm paths | 3,573 (556) | 1,067 (1,872) | 504 (3,954) |
| The bound: no reset at all | 4,728 (420) | 1,101 (1,804) | 550 (3,634) |

The last column is inside the noise for all four (single runs from 476 to
681). A single run varies by about 15% on this VM.

**Isolation, measured beside it.** One request sets state in 28 places and a
later one says what it finds: 5 with a new world (a function's static
variable, a global, the time zone, an ini setting, `error_reporting()`: PHP's
own state of a thread), 16 with Octane's resets. The suite of an app with 46
packages gives 1,664 of 1,664 with each.

**What cannot be given back.** The request's own work (its middleware, its
controller, its response), and first-time work that no warm-up touched: with
the warm boot alone a request with two queries is 17% above the bound, and
with warm paths it is at the bound.

## 30. Channels park without `select()`, and `Context::current()` in C

[cairophp/cairo#146](https://github.com/cairophp/cairo/pull/146). The
candidates continue the numbered list, which ended at 34.

**Root cause first.** On v0.13.0 a round trip between two fibers over two
channels cost 1,637 ns (release binary, PHP 8.6, the JIT on). Split by
experiment: four fiber switches 178 ns, the two parks and wakes in C 202 ns,
`Waits::park()` and `Waiter::wake()` around them 388 ns, `Channel` and
`select()` 830 ns, `foreach` 39 ns. So the C was near its floor and three
quarters of the time was Cairo's own PHP: a `recv()` that had to wait called
`select([$this])`, the function for several cases. `Context::current()` cost
12 to 18 ns, of which the C function inside it is 3 to 6: the PHP call
around it is the cost.

**The changes**, one commit each, measured after each. Cloud VM (4 CPUs), a
native build on PHP 8.6, the server on two CPUs with one PHP thread, the JIT
on (Cairo's default), best of alternating runs, ns for a round trip with
`recv()` on both sides:

| | Round trip |
|---|---:|
| main (5bb79c4) | 1,826 |
| 38. The kind of a parked wait is passed, where it defaulted to a class constant (PHP evaluates such a default again at every call) | 1,718 |
| 35. A blocked `recv()`, `send()` or `foreach` parks on its channel, without `select()` | 1,198 |
| 36. The waiter parks with one call into C (`Waiter::park()`), and is woken with one | 1,067 |
| 39. `Context::current()` is a method written in C, which `Cairo\Context` inherits | 1,022 |

main against the branch, five alternating runs, best of each:

| Operation | main | #146 | |
|---|---:|---:|---|
| Channel round trip, `recv()` on both sides | 1,782 | 1,020 | **-43%** |
| The same with `foreach` on one side | 1,861 | 1,109 | **-40%** |
| A sender that waits for its receiver | 964 | 537 | **-44%** |
| Round trip through `select()` with two cases | 2,130 | 1,916 | -10% |
| `Context::current()` | 13 | 6 | **-54%** |
| `Context::set()` with `get()` | 52 | 37 | **-29%** |
| Channel with room, `Cairo\sleep(0)`, `async()` with `await()`, `withTimeout()` with `cancel()` | | | inside the noise |

With the JIT off, as `apps/php.ini` has it (`coreops`, mean of three
alternating runs): the round trip 3,093 to 1,632 ns (-47% ± 1.2),
`Context::current()` 23.7 to 10.3 ns (-56% ± 2.0), `Context::set()` with
`get()` 111 to 83 ns (-26% ± 0.8), every other operation inside the noise.

**What cannot be given back here.** The two parks and wakes in C with the
four fiber switches measure 412 ns on this build. Between that and 1,020 ns
is the channel's own PHP, which `select()` shares (`pollRecv()`,
`pollSend()`, the waiter's result): a test channel without those layers
reached 770 ns, and only a channel written in C (candidate 37) would come
near the floor. A request that uses no channel gains a few ns for each wait
from `Context::current()`, which no load test shows.

**Not built**, each waiting for a decision: 37 `Channel` in C (round trip to
about 420 ns, a send and receive with room 37 to about 12 ns, estimated);
40 a lighter context for a task (50 to 80 ns of `async()` with `await()`,
estimated); 41 `async()` and `await()` in C (663 to about 350 ns,
estimated); 42 `Go::callNow` without copies in Go (50 to 70 ns of 456,
estimated); 43 operations found by number, not by name (about 30 ns a call,
estimated); 44 quick functions with no cgo (456 ns to under 100, estimated).

## 31. A task of `async()` without its closure, and Go operations in one table

[cairophp/cairo#147](https://github.com/cairophp/cairo/pull/147). Candidates
40, 42 and 43 of step 30's list.

**Root cause first.** `async()` with `await()` for a task that never waits
cost 750 to 800 ns on main: the idle fiber that takes the job and gives the
thread back about 195 ns (C), the task's context made and ended 170 to 185
ns, the closure that was made around the task 60 to 120 ns, `cairo_guard()`
33 ns, `new Task()` 25 ns, and PHP calls between them for the rest. A call
into Go on its thread (`Go::callNow`) cost 450 ns, with a copy of the
operation's name, a copy of the arguments, and an answer built in Go memory
and copied into C memory made for it. In a request only `Cache::purge()` and
the leak report call that way; everything else goes from a fiber to a
goroutine and back (`Go::call`), where the name was looked up in two tables
and the arguments were copied twice.

**The changes**, one commit each. Cloud VM (4 CPUs), a native build on PHP
8.6, the server on two CPUs with one PHP thread, the JIT on (Cairo's
default), best of five alternating runs, ns:

| Operation | main (00bf2d6) | #147 | |
|---|---:|---:|---|
| `async()` with `await()`, a task that never waits | 747 | 645 | **-14%** |
| 64 tasks started, then awaited, for each task | 756 | 668 | **-12%** |
| `Go::callNow`, one tag to purge | 448 | 388 | **-13%** |
| `Go::callNow` of an operation that does not exist | 1,641 | 1,454 | -11% |
| `withTimeout()` with `cancel()`, `Context::current()`, `cairo_guard()` | | | inside the noise |

With the JIT off: `async()` with `await()` 874 to 772 ns (-12%), 64 tasks 907
to 819 ns a task (-10%), `Go::callNow` 512 to 420 ns (-18%).

- **40.** The task is the job of its fiber itself (`Task::run()`), where a
  closure bound the callable, the task and its context; and
  `Context::finish()` looks whether anything was deferred or set before it
  works. All of the gain in tasks is this.
- **43.** Both kinds of operation are in one table, under a handler that
  has the name, and the table is asked with PHP's own bytes: nothing copies
  the name. Not by a number: what is left of the lookup is one hash of a
  short string, and a number would need a table of names on the PHP side
  for no time that can be measured.
- **42.** A call on the thread gets its answer written into 256 bytes of
  the caller's stack, and C memory of its own only for a longer one. A call
  from a fiber copies its arguments once. The arguments are still copied
  once on both ways: a handler may keep what it read of them.

**A call from a fiber is not faster, and what it costs is not copies.**
Process-wide, wall time for each call of `cache.purge` from fibers that call
in a loop, median of four alternating runs (the runs of one build differ,
at two fibers by half):

| Fibers that call at once | main | 43 | #147 |
|---:|---:|---:|---:|
| 1 | 45.1 µs | 43.9 µs | 42.8 µs |
| 2 | 14.4 µs | 11.4 µs | 13.9 µs |
| 4 | 3.5 µs | 3.3 µs | 3.6 µs |
| 8 | 2.1 µs | 2.1 µs | 2.4 µs |
| 16 | 2.2 µs | 1.9 µs | 1.9 µs |
| 64 | 1.8 µs | 1.7 µs | 1.9 µs |

The same operation costs 0.4 µs on the thread. Between that and these
numbers is the hand-over: the goroutine that is woken for the operation, and
the PHP thread that is woken for the result when it has gone to sleep. Its
cost depends on whether the thread on the other side is still awake, which
is why it falls with every fiber that keeps both sides busy.

**What that timing did to the third change.** The event that wakes the fiber
was a map that Go encodes; written key by key it is two allocations and
about 300 ns less. With it the branch measured 12 to 18% less time than
main and 17 to 20% less CPU for each call from 64 fibers, and 20 to 50%
more from 2 to 16 fibers (2 fibers: a steady 17 to 18 µs against 4 to 15 on
main). The same build with 300 ns spent waiting before the result is sent
came back to 11 to 16 µs, and Go's garbage collector made no difference in either direction
(`GOGC` 25, 400 and 100000). So the result arriving 300 ns sooner is what
costs: the next operation then finds the other side asleep more often. Not
kept. Operations of real work (a query, a call to another server) take far
longer than either, so they are in neither case; the test is the worst one
for it, and it is the one that would show.

**What this leaves**, as candidates: 45, operations that never wait called
on the thread (`subscribe()` and `unsubscribe()` of a WebSocket, Early
Hints, opening a streamed answer: 0.4 µs where they pay the hand-over now);
46, the hand-over itself for an operation that is alone (43 µs, of which the
operation is 0.1), which steps 19i and 19j looked at from the PHP thread's
side only. Still open from step 30: 37, 41, 44.

## 32. A Go operation from a fiber finds its goroutine awake

[cairophp/cairo#148](https://github.com/cairophp/cairo/pull/148). Candidate
46 of step 31's list; candidate 45 was looked at and is not built.

**Root cause first.** A fiber that calls Go alone (`Go::call`, one call
after the other) paid 43 to 48 µs for an operation of 0.1 µs. Time stamps
at each stage of 20,000 such calls (cloud VM, 4 CPUs, the server on all
four, p50) say where: the call is two wake-ups of threads, and nothing else
in it is slow.

| Stage of a lone call | µs |
|---|---:|
| The whole call | 45.6 |
| The PHP thread wakes Go's thread: the system call itself, paid by the PHP thread | 9.2 |
| The goroutine runs, counted from the hand-over's start | 26.7 |
| The goroutine wakes the PHP thread: the system call itself, paid by the goroutine | 10.3 |
| The PHP thread has the result, counted from the moment it was queued | 14.0 |

The PHP thread watches its inbox for 6 µs before it sleeps (step 19j), and
the result of a lone call never comes that soon, so the thread is always
asleep when it comes. The same call with both sides awake is 2.9 µs: into
Go 0.08, the hand-over 0.35, the fiber suspended and the loop reached 0.26,
the goroutine has the operation 0.37 after it was left, the handler with
the event's map and its encoding 0.53, the event queued 0.71, the loop has
it 0.92 after, and decoding with the fiber's resume 0.64.

**The change.** The goroutine that finished an operation does not sleep at
once: for 20 µs it reads a slot of the thread, and `submit` leaves the next
operation there and wakes nobody. A fiber that calls again within that time
finds both sides awake. One goroutine of a thread watches at a time; none
while four operations or more of the thread are under way; and a watch that
caught nothing leaves the next one out, then two, up to 16.

Wall time for each call of `cache.purge` from fibers that call in a loop,
one PHP thread, µs, median of three rounds in which the two builds
alternate and change places:

| Fibers that call at once | main (c8a8bb8), 4 CPUs | #148, 4 CPUs | main, 2 CPUs | #148, 2 CPUs |
|---:|---:|---:|---:|---:|
| 1 | 51.1 | **2.7** | 44.9 | **3.5** |
| 2 | 19.9 | **3.0** | 15.3 | **3.3** |
| 4 | 6.0 | **2.9** | 4.5 | 3.5 |
| 8 | 3.5 | 2.6 | 3.2 | 2.0 |
| 16 | 2.9 | 2.6 | 2.1 | 2.5 |
| 64 | 2.1 | 2.4 | 2.1 | 2.0 |

The process's CPU for each call, same runs: 61.4 / 28.2 / 10.5 / 6.8 / 6.2 /
5.4 µs to 5.1 / 6.9 / 6.3 / 5.7 / 5.8 / 6.0 on 4 CPUs, and 49.7 / 18.9 / 7.3
/ 5.6 / 4.1 / 4.0 to 6.4 / 6.3 / 6.6 / 3.8 / 4.7 / 3.9 on 2. The runs of one
build differ by a fifth at 8 and 16 fibers, so only the first three rows and
the last one on 4 CPUs say something: 64 fibers cost a tenth more there in
each of the three rounds (CPU too), which is the watcher taking operations
one at a time at the edges of a stream that the woken goroutines take
together.

Real requests (one PHP thread, the server on two CPUs, wrk on a third,
median of the same three rounds):

| Request | Connections | main | #148 | |
|---|---:|---:|---:|---|
| Ten calls in a row | 1 | 1,524 req/s, p50 632 µs, 698 µs of CPU | 2,540 req/s, p50 346 µs, 457 µs of CPU | **+67%** |
| Ten calls in a row | 16 | 15,038 | 15,515 | inside the noise |
| One call | 1 | 5,579 | 5,430 | inside the noise |
| One call | 16 | 35,632 | 34,258 | inside the noise (35,744 and 35,646 in six rounds more) |
| Ten calls with 55 µs of PHP between them | 1 | 966 | 963 | the same |
| Ten calls with 55 µs of PHP between them | 16 | 2,122 | 2,057 | the same requests, about 5% more CPU |
| Hello (no call) | 1 and 16 | 7,904 and 47,954 | 8,288 and 48,529 | inside the noise |

Of the ten calls in a row two still pay the wake-ups: the first, and the
second, because the watch after the last call of the request before caught
nothing and the next one is left out. The calls with PHP between them are
the case with nothing to gain, since each comes later than the watch lasts:
over 13 rounds of both builds they gave 2,129 and 2,131 requests a second
and 632 and 663 µs of CPU a request, the watches that catch nothing.

**What it does not change.** The first call after a pause pays both
wake-ups (40 to 50 µs on this machine). Calls with more PHP between them
than the watch lasts pay one or both, as before. An operation that waits (a
query, a call to another server) takes far longer than any of this. And 2
to 3 µs is what two threads cost that pass an operation and its result
through each other's caches. All of it was measured on a cloud VM, where a
wake-up of a thread goes through the hypervisor: a machine of one's own was
not measured, and the gain there is expected to be smaller.

**45, not built.** Step 31 named four operations that "never wait" and
could be called on the thread (0.4 µs). Read one by one, none of them
holds. Opening a streamed answer and Early Hints write to the client's
connection, which can wait for a slow client for as long as the server's
write timeout (60 s with none set), and both need the request's context,
which a call on the thread does not have. `subscribe()` and `unsubscribe()`
of a WebSocket take the lock of the topics, which a publication holds while
it hands a message to every listener of a topic: with many thousands of
listeners that can be milliseconds for which the PHP thread would stand
(read from the code, not measured). They
could try the lock and fall back to the operation when it is taken, as
`send()` does with its queue, but a socket subscribes once in its life and
after this step such a call costs about 3 µs when it follows another one.
No other operation is left that never waits: `Cache::purge()` and the leak
report are called on the thread already.

**What this leaves**, as candidates: 47, the path with both sides awake
itself (the result without a map that is encoded, the event's memory used
again: 0.3 to 0.6 µs of the 2.9, estimated; step 31's version of it failed
on the timing that this step removes, so it has to be measured again); 48,
the PHP thread watching its inbox for 20 µs instead of 6, which is not worth
building (a lone call 42 to 29 µs without the watch here, and step 25 showed
what a longer look costs). Still open from step 30: 37, 41, 44.

## 33. A Go operation's result without a map, in a message the mailbox owns

[cairophp/cairo#149](https://github.com/cairophp/cairo/pull/149). Candidate
47 of step 32's list.

**Root cause first.** With both sides awake, a call from a fiber was about 3
µs (step 32). A profile of a fiber that calls alone (perf, the build of
step 32 with the first change below) says what the two threads do in that
time. The PHP thread works for about 1.05 µs of it: leaving the operation
to Go 0.21 (the thread's fields, which the goroutine wrote last), freeing
the event's message 0.13, taking it out of the inbox 0.08, and PHP's own
suspend, decoding and resume for the rest. The goroutine works for about
0.9 µs: allocating the event's message 0.14, queueing it 0.12, the
handler's own reading of its arguments 0.09, and the cgo call. The rest of
the time each watches for the other. Step 31 had measured the map of the
event and its encoding at 0.3 µs more, two allocations. The calls that
still pay a wake-up of a thread are 0.15% of them (about 2,000 futex calls
a second at 330,000 calls a second), so the kernel is not in it.

So two things on the path are memory that is made and thrown away for each
call: the map and its encoding in Go, and the event's message in C, which
the goroutine allocates and the PHP thread frees, the slowest way through
an allocator.

**The changes**, one commit each:

- **a. No map.** The event is written key by key (`ioEvent`), in the bytes
  that the map's encoding had, into memory that the goroutine keeps for its
  next operation (4 KiB at most) and wipes once the thread has its copy.
  Step 31 tried this and lost 20 to 50% at 2 to 16 fibers, because a result
  that came 300 ns sooner found the other thread asleep more often. The
  watching goroutine of step 32 took that away.
- **b. The mailbox's own message.** Each mailbox has one message of its own
  with room for a short event (224 bytes, as the result of most operations
  is). A sender takes it with an atomic exchange when nobody has it, and
  the thread wipes it and gives it back once it has read the event. Every
  other event has the allocator's memory, as before.

Wall time for each call of `cache.purge` from fibers that call in a loop,
one PHP thread, µs, median of eight rounds in which the three builds
alternate and change places (cloud VM, 4 CPUs, a native build on PHP 8.6):

| Fibers that call at once | main (310929b), 4 CPUs | a | a + b | main, 2 CPUs | a | a + b |
|---:|---:|---:|---:|---:|---:|---:|
| 1 | 3.00 | 2.36 | **1.93** | 3.67 | 3.59 | **2.62** |
| 2 | 3.27 | 1.99 | **1.84** | 3.74 | 3.56 | **2.49** |
| 4 | 2.71 | 1.98 | **1.93** | 3.28 | 2.19 | **2.07** |
| 8 | 2.13 | 1.81 | **1.72** | 2.06 | 1.79 | **1.69** |
| 16 | 2.03 | 1.78 | 1.81 | 1.69 | 1.91 | 1.66 |
| 64 | 1.89 | 1.71 | **1.70** | 2.06 | 1.40 | 1.85 |

The process's CPU for each call, main against a + b: 5.7 / 7.6 / 5.9 / 4.6
/ 4.5 / 4.5 µs to 3.7 / 4.0 / 4.1 / 3.7 / 3.8 / 3.9 on 4 CPUs, and 6.7 /
6.8 / 6.2 / 4.0 / 3.3 / 4.0 to 4.8 / 4.6 / 4.0 / 3.2 / 3.2 / 3.5 on 2. The
runs of one build differ by a third this time, and the two last cells on 2
CPUs are those runs: twelve more rounds of them gave 2.19 / 1.80 / 1.78 at
16 fibers and 1.96 / 1.69 / 1.71 at 64. No count is slower than main, which
is what step 31's version of the first change could not say.

Real requests (one PHP thread, the server on two CPUs, wrk on a third),
main against a + b:

| Request | Connections | main | a + b | Rounds |
|---|---:|---:|---:|---:|
| Ten calls in a row | 1 | 2,627 req/s, 442 µs of CPU | 2,982 req/s, 392 µs of CPU | 8 |
| Ten calls in a row | 16 | 17,298 req/s, 101 µs of CPU | 19,718 req/s, 87 µs of CPU | 8 |
| One call | 16 | 35,083 | 34,632 | 10 |
| Hello (no call) | 16 | 50,921 | 49,601 | 10 |
| One call, hello | 1 | 6,196 and 9,510 | 5,751 and 9,385 | 3 |
| Ten calls with 55 µs of PHP between them | 1 and 16 | 940 and 2,160 | 1,084 and 2,160 | 3 |

The ten calls gain about a tenth, with ranges that overlap; everything else
is inside the noise, as it has to be for 1 µs of a request. The first three
rounds had hello, which calls nothing, 11% slower on the new build: ten
rounds of it say that was the hour.

**The second change and memory safety.** The first version of b kept the
memory of whatever short event the thread had read last, and knew such a
message by its kind and its length. That is an inference from fields that
other code sets too: isolated mode allocates messages with no room at all,
zeroed, which have the same kind and a length of zero. None of them reaches
the place that reads events, but one that did would have been written past
its end by the next sender. The version that is kept knows its one message
by its address: static memory, which no block of the allocator's can be
taken for, with the room declared beside it. Handing it to `free()` ends
the process instead of corrupting the heap, and the one other place that an
inbox's events come to, the end of a thread, takes it off its list first.
It is wiped before the next sender has it. The whole end-to-end suite
passes on an address-sanitizer build.

**What this leaves.** What a call from a fiber costs now is each thread
reading what the other wrote, and PHP's own part: the fiber suspended from
PHP, an array made of the event, a table of waiting fibers in PHP, the
resume. A candidate for that, 49: the wait for an operation parked in C, as
a wait for a socket is, with no array for the event and no table in PHP;
about 0.3 µs by the profile, not prototyped, and it touches cancellation,
the waits of the thread's own stack and the probes. 48 stays not worth
building. Still open from step 30: 37, 41, 44.

## 34. The static binary on musl runs PHP's code for the CPU it is on

[cairophp/cairo#152](https://github.com/cairophp/cairo/pull/152), released
in v0.13.2.

**Root cause first.** In the benchmark of v0.13.1 a Laravel route that
computes 50,000 SHA-256 hashes did 74 req/s on the released static binary
(musl), with 27 ms of CPU a request, against 146 to 170 on the other
servers and 189 on a glibc build of Cairo; hello was level. A loop of
hashes alone showed the same gap, so it was PHP and not the server. PHP's
`configure` checks for the compiler's `ifunc` and `target` attributes "on
all systems except ones without glibc": for a musl host it skips both.
Without the `target` attribute PHP compiles none of the functions that it
picks at run time by what the CPU has: SHA-256 with the SHA extensions,
base64 with SSSE3 and AVX2, `crc32()`, `addslashes()` with SSE4.2 and their
kin all run their plain versions. PHP on Alpine has the same limit; the
glibc binaries (`-gnu`) and the `-trixie` images never had it. v0.13.0 was
the same: not a regression.

**The change.** `scripts/build-static.sh` defines
`HAVE_FUNC_ATTRIBUTE_TARGET` for x86-64 on musl, after a test that the
compiler has the attribute. PHP then picks each function when it starts,
through function pointers, as its macOS and Windows builds do: no `ifunc`,
which a static musl program cannot have, and no higher baseline for the
binary, which still starts on any x86-64 CPU. The build fails if the code
is missing from libphp. arm64 is as before. The two other ways were a
build for a newer CPU baseline (`-march=x86-64-v2`, `-msha`: a binary that
dies with SIGILL on a CPU without it) and the glibc binary as the default
download (a product decision; it loads extensions but needs a glibc as
new as Debian 12's).

One loop on one CPU, opcache on, JIT off, the released binaries with
PHP 8.5.13, ms, three runs each (cloud VM, 4 CPUs):

| | v0.13.1 musl | v0.13.2 musl | v0.13.2 glibc |
|---|---:|---:|---:|
| SHA-256 of 50 MiB (50 times 1 MiB) | 143 to 149 | **31 to 36** | 31 to 32 |
| 200,000 SHA-256 of short strings | 96 to 119 | **41 to 51** | 37 to 43 |
| 200,000 MD5 of short strings | 30 to 37 | 30 to 40 | 26 to 28 |
| A loop of 3,000,000 additions | 17 | 17 to 19 | 16 to 17 |

A script that calls the functions with a code path for the CPU (hashes,
base64, crc32, slashes, strings) prints the same on all three. The same
switch on a PHP 8.6 built with musl-gcc: PHP's own tests of ext/hash, 121
passed, none failed.

Real requests: a Laravel 13 app through Octane's Cairo driver and a
Symfony 7.4 app through its runtime, both in fiber mode with 4 threads and
64 requests in flight each, the server on two CPUs, wrk on a third. The
two releases in alternating passes, two passes each, req/s:

| App | Release | hello | cpu | block | db | http | mixed |
|---|---|---:|---:|---:|---:|---:|---:|
| Laravel | v0.13.1 | 3,420 | 77 | 2,425 | 1,181 | 1,033 | 370 |
| Laravel | v0.13.2 | 3,411 | **174** | 2,463 | 1,261 | 1,060 | **476** |
| Symfony | v0.13.1 | 13,896 | 77 | 3,874 | 2,908 | 2,123 | 557 |
| Symfony | v0.13.2 | 14,480 | **182** | 3,828 | 2,763 | 1,966 | **796** |

The cpu route is 50,000 hashes and the mixed page has 4,000 of them
beside its waits. CPU for a request of the cpu route: 26.1 ms to 11.5 ms
under Laravel, 26.1 ms to 11.0 ms under Symfony; of the mixed page: 5.35 to
4.16 ms and 3.53 to 2.42 ms. The routes that only wait do not move beyond
what two passes differ by.

**What this leaves.** On the cpu route the musl binary is now level with
the other servers (187 to 200 req/s under Symfony) and a tenth behind the
glibc binary (210 req/s on v0.13.1): musl's allocator and string functions,
not a code path of PHP's. arm64 was not changed and not measured.

## 35. The static binary on musl copies memory with a routine of its own

[cairophp/cairo#157](https://github.com/cairophp/cairo/pull/157), released
in v0.13.4.

**Root cause first.** After step 34 the glibc binary still used less CPU a
request than the musl one: on the mixed page of the Symfony app 3 to 21%
less in four pairs of passes of v0.13.3, 12% in the mean, while one thread
alone ran PHP's own benchmarks at the same speed in both. A profile of both
binaries under the same load has the same time in SHA-256 (0.47 ms a
request) and in the interpreter's loop (0.40 ms), and in memory copies
0.11 to 0.14 ms on musl against 0.04 on glibc: a quarter of the gap. The
musl binary copies with musl's C `memcpy()`, a loop of 16 bytes behind a
chain of branches for what is left, where glibc picks a routine for the
CPU at start. One `substr()` of 1 KiB takes 83 ns on musl against 49, of
4 KiB 258 against 89, of 64 KiB 5.2 us against 1.9. `memset()` and libc's
allocator measure the same in both: of what step 34 named for the rest
(the allocator and string functions), the copy is the part that a
measurement pins.

**The change.** The static build on musl for x86-64 defines `memmove()`
and `memcpy()` itself (`internal/sapi/memmove.c`), which a static link
takes for every library in the binary. One routine on SSE2, which every
x86-64 has, so nothing is chosen by CPU and the binary starts where it
did: up to 128 bytes the first and the last bytes of each half are loaded
and then stored, with no branch on the exact length; longer copies go 64
bytes at a time; from 2048 bytes a CPU that reports a fast `rep movsb`
uses it. The build fails if the routine calls anything or if the linker
took libc's own. The glibc binaries and arm64 are as before.

The ways compared, ns a copy of a random size in the range, one CPU
(cloud VM):

| Size | musl in the binary | musl's assembly | Compiler inline | FreeBSD | FreeBSD, ERMS | **The routine** | glibc |
|---|---:|---:|---:|---:|---:|---:|---:|
| 1 to 16 | 25.8 | 55.8 | 23.7 | 3.6 | 3.4 | **4.2** | 5.5 |
| 16 to 64 | 30.5 | 54.6 | 35.1 | 4.9 | 4.8 | **5.2** | 5.1 |
| 64 to 256 | 40.9 | 58.6 | 39.5 | 11.7 | 11.2 | **9.0** | 7.7 |
| 256 to 1024 | 67.0 | 116.4 | 61.6 | 93.9 | 31.6 | **38.9** | 25.0 |
| 1 to 4 KiB | 163 | 185 | 168 | 168 | 103 | **107** | 97 |
| 4 to 16 KiB | 526 | 536 | 496 | 521 | 341 | **342** | 338 |
| 1 MiB | 70,753 | 72,356 | 77,312 | 76,880 | 62,491 | **65,337** | 61,669 |

musl's assembly and the compiler's inline copies are `rep movsq`, slower
than the loop for the short copies PHP makes most. FreeBSD's routine is as
fast for short copies and no faster elsewhere, and would be foreign
assembly to carry. AVX2 or AVX-512 chosen at start, as glibc has it, is
more code and a pointer call a copy for the last tenth of the long
copies. The glibc binary as the default download is a product decision,
and it used 88 MB more memory on the mixed page (264 MB against 176).

A static musl binary is built only in CI, so the numbers below are of the
released v0.13.3 binary with only the machine code of its `memcpy()` and
`memmove()` replaced by the routine's (the same source, compiled by GCC
13). The binary that the PR builds can be measured once it is released.

One thread, opcache on, JIT off, PHP 8.5, the minimum of 6 runs, ms:

| Loop | v0.13.3 musl | with the routine | v0.13.3 glibc |
|---|---:|---:|---:|
| 50,000 SHA-256 of short strings | 13.78 | **12.98** | 12.06 |
| JSON encode and decode | 19.47 | **18.53** | 18.22 |
| HTML built from strings | 6.12 | **5.03** | 4.72 |
| Arrays | 9.21 | 9.12 | 9.66 |

Real requests: the apps and options of step 34 (fiber mode, 4 threads, 64
requests in flight each, the server on two CPUs, wrk on a third). The two
binaries in alternating passes, 8 passes each for hello and cpu over two
runs, 4 for db and mixed:

| App | Route | req/s before | after | | CPU ms a request before | after | |
|---|---|---:|---:|---:|---:|---:|---:|
| Symfony | hello | 9,260 | 9,579 | +3.4% | 0.214 | 0.206 | -3.7% |
| Symfony | cpu | 104.8 | **116.4** | +11.1% | 19.12 | 17.19 | -10.1% |
| Symfony | db | 1,897 | 1,936 | +2.0% | 1.03 | 0.98 | -5.0% |
| Symfony | mixed | 552 | **567** | +2.7% | 3.54 | 3.42 | -3.3% |
| Laravel | hello | 2,719 | 2,739 | +0.7% | 0.736 | 0.731 | -0.8% |
| Laravel | cpu | 103.8 | **108.1** | +4.2% | 19.29 | 18.53 | -4.0% |
| Laravel | db | 924 | 955 | +3.4% | 2.17 | 2.09 | -3.8% |
| Laravel | mixed | 326 | **340** | +4.2% | 6.11 | 5.83 | -4.5% |

Memory after the mixed page: 205 MB before and 201 MB after under
Symfony, 296 MB and 296 MB under Laravel. hello is inside the noise: the
two Symfony runs gave +11% and -4%. The cpu route's two runs gave +15%
and +7% under Symfony, +2% and +6% under Laravel. The VM was a third
slower that day than for the tables of step 34 (it had been restarted),
so these rows compare the two binaries with each other and with nothing
else.

**The released binary.** The numbers above were taken before the release,
on v0.13.3 with the routine's code put in place of musl's. The binaries of
v0.13.3 and v0.13.4 as released, the same apps and options, alternating
passes, 4 passes each (the VM had been restarted once more: these rows
compare the two releases with each other only):

| App | Route | req/s v0.13.3 | v0.13.4 | | CPU ms a request v0.13.3 | v0.13.4 | |
|---|---|---:|---:|---:|---:|---:|---:|
| Symfony | hello | 8,611 | 8,576 | -0.4% | 0.228 | 0.228 | -0.4% |
| Symfony | cpu | 102 | **108** | +6.0% | 19.65 | 18.49 | -5.9% |
| Symfony | db | 1,719 | 1,690 | -1.7% | 1.12 | 1.13 | +0.1% |
| Symfony | mixed | 507 | **519** | +2.4% | 3.88 | 3.78 | -2.4% |
| Laravel | hello | 2,403 | 2,357 | -1.9% | 0.835 | 0.853 | +2.2% |
| Laravel | cpu | 96 | **100** | +3.5% | 21.08 | 20.09 | -4.7% |
| Laravel | db | 873 | 865 | -0.8% | 2.31 | 2.31 | +0.3% |
| Laravel | mixed | 290 | **300** | +3.5% | 6.92 | 6.66 | -3.8% |

A second Symfony run of the mixed page alone, 4 passes each: 555 to 586
req/s (+5.7%), 3.55 to 3.33 ms of CPU a request. One `substr()` of 1 KiB
takes 44 ns in the released binary (82 in v0.13.3), of 4 KiB 75 ns (258),
of 64 KiB 1.8 us (3.3): the same as the test build. The gain on the cpu
route and the mixed page holds in the released binary; the 2 to 3% on the
db route of the first measurement does not show, and hello is level.

Memory after the mixed page, Laravel: 272 MB on v0.13.3 and 268 MB on
v0.13.4. Symfony: 174 MB against 182 MB in the mean of ten passes each
(short and long ones), with single passes from 157 to 192 MB on v0.13.3
and from 172 to 198 MB on v0.13.4, and two long passes of v0.13.4 one
after the other at 186 and 173 MB. The routine allocates nothing; a
difference of 8 MB is inside what passes of one binary differ by, and
these runs cannot say more than that.

**What this leaves.** With the routine the musl binary is still behind the
glibc one on the mixed page, by about three quarters of what it was.
That rest is not one function: PHP's memory manager (+0.03 ms a request), its
string functions (+0.05), the hash wrappers (+0.05), the kernel (+0.05)
and Go (+0.02) in the profile, none of them pinned on a cause yet. arm64
was not measured.

## 36. A quick native function is called in C, by a number, with a decoder made once

[cairophp/cairo#165](https://github.com/cairophp/cairo/pull/165).

**Root cause first.** A quick native function (`cairo.QuickFunc`, called
with `Cairo\Native::call()`) runs on the PHP thread that calls it, so
nothing waits and no thread is woken. A call of one that takes four floats
and returns one was 739 to 777 ns all the same, and one that takes nothing
and returns nothing 333 to 371. Entering Go from C and coming back, measured
alone, is about 34 ns (Go 1.27, from a thread that C made and from one of
Go's alike). So nine tenths of an empty call was the way around the
function:

- two methods in PHP (`Native::call()`, then `Go::callNow()`);
- the name of the operation hashed again in Go at every call;
- a copy of the arguments for Go (`C.GoBytes`), because a handler of an
  operation may keep what it read;
- an envelope around the result (`{result: ...}`), encoded in Go and
  unpacked in PHP, and a result of more than 256 bytes allocated in C;
- a decoder that asked `reflect` about the argument's type again at every
  call, field by field, and memory allocated for the two values (two
  allocations for four floats).

**The changes**, one commit each:

- **1. The call in C.** `Native::call()` is a method in C of a class that
  `Cairo\Native` extends. It finds the name in a table that is made when the
  module starts and only read afterwards (name to number), packs the
  arguments into a buffer that the thread keeps, and calls Go once with the
  number. Go reads the arguments where the thread packed them and appends
  the result into 4096 bytes on the caller's stack. No envelope: a failure
  is a flag, the kind, a zero byte and the message.
- **2. A decoder made once for a type**, inside `wire.Unmarshal`, so every
  Go operation has it, not only native functions. `reflect` and nothing
  unsafe.
- **3. A function's codec found once**: the decoder of its argument, the
  encoder of its result, and a pool of the memory that the two values are
  in during a call, which goes back zeroed.
- **4. The hop for a function that waits.** A name that is no quick
  function goes on from C to the method in PHP that was there before. The
  class is the one the method was called on and the method is called as a
  known function, where the first version looked the class up by its name.

ns for each call, one PHP thread, `cairo php`, PHP 8.6.0, a native build on
the cloud VM (4 CPUs), best of 9, the range of three runs in which the
builds alternate:

| Quick function | main (a688af4) | 1 | 1 + 2 | 1 + 2 + 3 |
|---|---:|---:|---:|---:|
| Nothing in, nothing out | 333 to 371 | **105 to 106** | 132 to 133 | 138 to 155 |
| Four floats in, one out | 739 to 777 | 407 to 418 | 342 to 351 | **276 to 305** |
| `geo.distance` (two points of two floats) | 857 to 863 | 533 to 562 | 424 to 452 | **364 to 385** |
| An order (9 fields, 2 items) in and out | 3,384 to 3,552 | 2,188 to 2,292 | 1,980 to 2,088 | **1,767 to 1,812** |

The empty call is 30 ns slower with the decoder and the pool than with the
first change alone: a look into the table of decoders, and a frame taken
from the pool and put back, for a struct with no fields. It is the one case
they cost more than they save.

In Go alone (`go test -bench`, ns):

| | main | Now |
|---|---:|---:|
| `Unmarshal`, four floats in two structs | 131 to 148 | 75 to 88 |
| `Unmarshal`, the order | 1,333 to 1,483 | 1,028 to 1,202 |
| `Unmarshal`, two fields | 96 to 154 | 70 to 80 |
| `Unmarshal`, one integer | 57 to 77 | 40 to 46 |
| `Unmarshal`, a struct with no fields | 16 to 17 | 31 to 34 |
| Decode, run and encode, four floats | 121 to 132, 2 allocations | 62 to 66, none |

Real requests (4 PHP threads, 8 connections, the load tool on the same VM,
runs of 5 to 6 s, the builds alternating):

| Request | main | The branch |
|---|---:|---:|
| Hello (no call) | 24.9k to 34.0k req/s, median 31.6k | 25.3k to 34.1k, median 29.5k |
| 10 calls of a quick function | 18.6k to 22.5k, median 20.7k | 19.9k to 26.6k, median 22.9k |
| 100 calls | 7.2k to 8.2k | 12.4k to 14.0k |
| 1,000 calls | 1.27k to 1.32k | 2.44k to 2.58k |

Hello is inside the noise of this VM, as it has to be for a request that
calls nothing. With 10 calls the branch was ahead in each of the seven
rounds, by 7 to 28%. What a page
gains is what it calls: a function called once a request is not seen in
requests per second, and a loop of a hundred calls is.

The suite's HTTP cases call no native function, and the decoder that
changed reads only what PHP passes to a Go operation, which none of them
makes (PDO, curl and `sleep()` wait on the thread's own loop). v0.14.0
against the branch, requests per second, means of rounds in which the two
take turns (4 PHP threads on two CPUs, wrk, runs of 5 s):

| Case | v0.14.0 | The branch | Change | Standard error | Rounds |
|---|---:|---:|---:|---:|---:|
| hello | 54,279 | 54,242 | -0.1% | 4.2% | 8 |
| json | 55,138 | 56,868 | +3.1% | 4.2% | 8 |
| cpu | 5,921 | 5,907 | -0.2% | 1.3% | 8 |
| cpu, cached | 96,036 | 97,436 | +1.5% | 3.7% | 8 |
| sleep (20 ms) | 12,212 | 12,184 | -0.2% | 0.3% | 8 |
| curl (20 ms upstream) | 11,627 | 11,607 | -0.2% | 0.6% | 8 |
| PostgreSQL point query | 18,850 | 18,089 | -4.0% | 3.6% | 42 |
| PostgreSQL 10 ms query | 3,571 | 3,595 | +0.7% | 0.8% | 8 |
| MySQL point query | 33,543 | 32,917 | -1.9% | 2.0% | 42 |
| MySQL 10 ms query | 3,853 | 3,844 | -0.2% | 0.2% | 8 |
| MySQL slow query, cached | 117,900 | 115,531 | -2.0% | 2.2% | 42 |

No case differs beyond its noise. The three with 42 rounds are the noisy
ones on this VM, and a lesson in it again: after 24 rounds they stood at -4
to -5%, with no code on their path changed (the cached case is answered by
Go alone). A control then ran v0.14.0 against an identical copy of itself
and the branch for 18 rounds: the copy differed from itself by ±3 to 4%, and
the branch was ahead of both. 10,000 PostgreSQL queries in a row on one
thread, six runs of each build: 69.9 µs a query on v0.14.0 and 69.6 on the
branch, 28.4 and 27.9 µs of CPU.

**A function that waits** (`cairo.Func`), alone on its thread in
`cairo php`: with no arguments 724 to 793 ns on main and 794 to 821 now
(835 to 935 before change 4). That is the hop from C back to PHP, which a
quick function does not make. With the order as its argument and its result
2,427 to 2,731 → 2,167 to 2,292: the decoder gains more than the hop costs.

**Memory safety.** Three things here read or keep memory in a way that was
a copy before:

- The arguments are read in the thread's buffer. That holds only because
  the decoder copies every string and every list of bytes it gives out, so
  a function that keeps its argument keeps nothing of the buffer. A test
  overwrites the buffer after the call for a field of each kind and
  compares what was kept.
- The kept buffer. Packing an object runs PHP code (`jsonSerialize()`),
  which can call a native function again or suspend its fiber for another
  that does. The prototype wrote the nested call's arguments over the outer
  ones. A call now takes the buffer out of the thread's slot while it uses
  it, and one that finds none packs into its own. It is the request's
  memory: freed when the request shuts down, forgotten when it ends, and
  not kept past 64 KiB.
- The pooled values. They go back zeroed and are dropped after a panic, so
  a call starts with zero values and finds nothing of the one before, which
  may have been another request's.

The result cannot pass its room (Go appends into a slice with the room's
capacity, and a longer result is C memory that is freed on every path). The
new decoder was held against main's on 21 types, 8.8 million inputs and 7.3
million fuzz executions, with no difference, and the native and handler
tests pass on an address-sanitizer build in every mode.

**What this leaves.** Of a call with four floats, about 85 ns is PHP's
array packed and unpacked in C, 34 ns the way into Go and back, 62 to 66 ns
Go's decode, the function and the encode; the rest was not taken apart.
A prototype of a PHP function
of its own for each native function, with typed arguments in 8-byte slots
and nothing packed, measured 65 ns for the same call: not built, it is an
API to decide first. A function that waits keeps the cost of its hand-over
(step 33), and `cairo.Call`, where Go calls PHP, was not looked at.

## 37. A native function is a PHP function of its own, and numbers cross unpacked

[cairophp/cairo#166](https://github.com/cairophp/cairo/pull/166).

**Root cause first.** After step 36 a call of a quick function with four
floats was about 220 to 290 ns, and step 36 said where it goes: about 85 ns
is a PHP array that is built, packed in C and unpacked in Go, 34 ns the way
into Go and back, and the lookup of the name. A PHP function for each
native function takes its arguments as arguments, so the array is not
needed, the name is not looked up, and PHP's own argument checks replace
the decoder's for the outer level.

**The changes:**

- **1. The functions.** At module startup C makes a PHP function for each
  registered function (`geo.distance` is `Native\Geo\distance()`), with
  the fields of the Go argument as its parameters. A call reads each
  argument by PHP's rules and packs the map that `Native::call()` would
  have sent, straight from the arguments, with no PHP array in between.
- **2. Numbers alone.** A quick function whose parameters (8 at most) and
  result are all numbers and bools gets them as 8 bytes each: nothing is
  packed, nothing decoded, and the result is 8 bytes back. In Go the
  values are set into the fields of a frame from a pool, with `reflect`
  and nothing unsafe.
- **3. The result is checked against its declared type** in C, because
  PHP's compiler trusts it. That is a comparison for each call that is
  packed.

ns for each call, one PHP thread, `cairo php`, PHP 8.6.0, a native build on
the cloud VM (4 CPUs), best of 9, the range of three runs, the final build:

| Call | `Native::call()` | Its own function |
|---|---:|---:|
| Nothing in, nothing out | 151 to 153 | **122 to 126** |
| Four floats in, a struct of one float out | 284 to 294 | 269 to 281 |
| Four floats in, a float out (numbers alone) | 218 to 224 | **115 to 118** |
| Two ints in, an int out (numbers alone) | not measured | 94 to 96 |
| `geo.distance` (two points of two floats) | 413 to 425 | **368 to 370** |
| An order (9 fields, 2 lines) in and out, the array built for each call | 2,119 to 2,215 | 1,991 to 2,077 |
| The same order, the array built once before the loop | 1,960 to 2,188 | 2,084 to 2,231 |

PHP's own `hypot()` is 11 to 12 ns in the same loop, and the empty loop 2.

Real requests (4 PHP threads, wrk with 32 connections on the same VM, 5
rounds of 4 s in which the routes take turns, the median and the range):

| Request | `Native::call()` | Its own function |
|---|---:|---:|
| Hello (no call) | 77,000 (68,000 to 79,800) | the same route |
| 10 calls with four floats | 69,900 (59,000 to 81,100) | 69,300 (65,100 to 82,600) |
| 100 calls with four floats | 47,100 (42,300 to 49,800) | **62,700** (52,900 to 67,300) |
| 10 calls of `geo.distance` | 67,800 (65,800 to 73,000) | 68,100 (62,600 to 81,000) |
| 100 calls of `geo.distance` | 38,700 (35,200 to 40,100) | 39,100 (35,700 to 40,800) |
| 10 calls with the order | 44,400 (40,300 to 49,700) | 48,400 (39,100 to 50,700) |
| 100 calls with the order | 10,300 (9,400 to 10,700) | 10,600 (8,800 to 10,700) |

**What it shows.** One case gains in requests per second: a page that
makes a hundred calls with numbers, a third more. With 10 calls a request
the difference is inside the noise of this VM, whatever the arguments are.
A call that carries arrays (the two points, the order) saves the outer
array and the lookup, 45 ns of 415 for the points, and nothing that can be
measured for the order: its time is the values that cross.

**What did not hold.** Step 36 ended with a prototype of this at 65 ns for
four floats. That prototype called one Go function of a fixed signature.
The real path serves any struct of numbers: the values are set into the
argument's fields with `reflect`, the frame comes from a pool and goes back
zeroed so that a call finds nothing of the one before, and the call can
fail with a kind and a message. It measures 115 to 118 ns, of which about 34 is
the way into Go and back (step 36); the rest was not taken apart.

**Not built.** Setting the fields through their offsets with `unsafe`
instead of `reflect`: an estimate of about 10 ns of the 115, not measured, and left out,
because the rule here is standard facilities unless a measurement says
the gain is worth it. Generated code for each function (no `reflect` at
all) would need a build step for every app.

**Memory safety.** The new C was reviewed and run under the address
sanitizer in every mode. What the review changed: a result is held to its
declared type (PHP does not check an internal function's result, and its
JIT compiles by the declared type), a parameter is packed one level down
so that a value is refused at the depth `Native::call()` refuses it, a
failure longer than the room on the stack comes whole in C memory that is
freed on every path, and the description of a function is checked when it
is registered.

## 38. A native function in Rust, called from C with no Go on the way

[cairophp/cairo#167](https://github.com/cairophp/cairo/pull/167).

**Root cause first.** Step 37 left a quick Go function with numbers at 115
ns, and said that about 34 ns of every quick call is the way into Go and
back (cgo), and that the rest of the numbers' path is `reflect` and a pool.
A function in Rust is machine code with C's calling convention: C can call
it as it calls a C function, so a quick function in Rust needs no Go at
all, and serde's derived code reads the argument's fields with no
reflection.

**The changes:**

- **1. Called from C.** A Rust library hands Cairo a record for each
  function, and the C that calls a quick Go function through cgo calls a
  quick Rust function by its pointer, on the PHP thread. The answer is
  written into room on the caller's stack, or into C memory when it is
  longer.
- **2. Numbers alone.** As in step 37 the values cross in 8 bytes each;
  the crate reads them with a serde deserializer over those slots, with
  no packed bytes in between.
- **3. A function that waits** is unchanged in its way: an operation on a
  goroutine, which calls the Rust function through cgo and keeps that
  thread for the call's length (64 at a time).
- **4. The room of a call made from Go comes from a pool.** It was a
  kilobyte made for each call, which is garbage that Go's collector then
  scans: one call at a time of a function that waits was 1,713 to 1,750 ns
  before and is 1,264 to 1,336 with the pool.

The same function written in Go and in Rust, in one binary. ns for each
call, one PHP thread, `cairo php`, PHP 8.6.0, a native build on the cloud
VM (4 CPUs), best of 9, the range of three runs:

| Call | Go, `Native::call()` | Rust, `Native::call()` | Go, its own function | Rust, its own function |
|---|---:|---:|---:|---:|
| Nothing in, nothing out | 149 to 156 | 45 to 48 | 120 to 124 | **40 to 41** |
| Four floats in, a struct of one float out | 283 to 296 | 194 to 203 | 304 to 312 | **190 to 197** |
| Four floats in, a float out (numbers alone) | 233 to 244 | 152 to 159 | 112 to 115 | **54 to 56** |
| Two ints in, an int out (numbers alone) | not measured | not measured | 90 to 99 | **32 to 33** |
| A distance (two points of two floats) | 405 to 418 | 268 to 279 | 345 to 366 | **232 to 244** |
| An order (9 fields, 2 lines) in and out | 2,110 to 2,318 | 1,491 to 1,522 | 2,186 to 2,239 | 1,549 to 1,669 |

PHP's own `hypot()` is 11 to 12 ns in the same loop, and the empty loop 2.

Real requests (4 PHP threads, wrk with 32 connections on the same VM, 5
rounds of 4 s in which the routes take turns, the median and the range),
each call as its own PHP function:

| Request | Go | Rust |
|---|---:|---:|
| Hello (no call) | 84,800 (74,500 to 94,000) | the same route |
| 10 calls with four floats | 79,300 (78,100 to 86,600) | 80,800 (77,700 to 93,000) |
| 100 calls with four floats | 64,600 (54,600 to 68,200) | 71,100 (59,100 to 85,000) |
| 10 calls of the distance | 74,000 (67,200 to 87,500) | 72,700 (63,700 to 90,800) |
| 100 calls of the distance | 38,500 (36,700 to 40,600) | **48,600** (41,400 to 50,600) |
| 10 calls with the order | 47,200 (38,900 to 49,100) | 55,700 (46,800 to 61,800) |
| 100 calls with the order | 10,700 (9,800 to 12,200) | **15,400** (15,200 to 16,200) |

A function that may wait and returns at once (it takes a value and gives
it back), through `Native::call()`, in a script of `cairo php`. ns for each
call, best of 7, the range of three runs:

| Call | Go | Rust |
|---|---:|---:|
| The same value on the PHP thread (quick; two runs) | 170 to 179 | 214 to 220 |
| One call at a time | 764 to 853 | 1,264 to 1,336 |
| From 8 fibers at once | 1,660 to 2,146 | 2,294 to 3,518 |
| From 64 fibers at once | 1,638 to 2,161 | 2,101 to 3,065 |

**A function that waits costs more in Rust**, about half a microsecond a
call, and so does a quick one whose argument has no type of its own (the
first row: `serde_json::Value` against Go's `any`, 40 ns more). A profile of the lone call says where: the call through cgo with the
function itself (about 220 ns), telling the function when its context ends
(`context.AfterFunc` and its stop, about 170 ns), and the place among the
64 calls that may run (about 50 ns). Go's function runs on the goroutine
that has the operation anyway, with the context it was given.

**Not built.** A cheaper way to tell a function of its context's end
(asking Go from C only when the function asks): it would save about 170 ns
of a call that is made to wait for something that takes microseconds to
milliseconds, and every `done()` would cross into Go.

**What it shows.** A call of a quick function in Rust costs a third to a
half of the same function in Go where only numbers cross, and about two
thirds to three quarters where an array crosses. The difference was not
taken apart: a quick call in Rust has no way into Go and back (about 34 ns
in step 36), no frame from a pool and no `reflect`, and what stays is the
values that cross. In requests it shows where a page makes many calls that
carry arrays: 100 calls with the order, 44% more requests, and 100 calls
of the distance, 26% more. With 10 calls a request the two are inside the
noise of this VM. With 100 calls on numbers alone the medians differ by
10%, which is what 60 ns a call would give in a request of about 50 µs,
but the ranges overlap, so it is not claimed.

**Not measured.** The same on arm64 and on musl, and a Rust function
against a PHP function that does the same work.

**Memory safety.** The crate's `unsafe` is where it meets C and nowhere
else (the boundary's types, the entry points, the context's two
questions): what reads and writes values has none. The new C was reviewed
and run under the address sanitizer in every mode. A call is answered
once and the first answer counts, a function that gave none fails as
`internal`, a library can register only while it is loaded, every length
that crosses is checked on the side that reads it, and a panic is caught
in the crate and fails its own call.

## 39. Offload threads run `server.php` at their first job

[cairophp/cairo#176](https://github.com/cairophp/cairo/pull/176).

**Root cause first.** Every thread ran `server.php` when the server started,
the offload threads too, and where nobody names a number of them there is
one for each CPU. For a framework `server.php` is the boot of the app, so a
Laravel app on four CPUs booted nine times (four request threads, four
offload threads, the declaration) and kept nine apps in memory, of which an
app that never calls `offload()` uses five.

**The change.** Where no number of offload threads is named, an offload
thread runs `server.php` when its first job arrives. An app that names a
number gets its threads booted at start, as before.

Cloud VM, 4 vCPUs, PHP 8.6, a Laravel 13.45 app in fiber mode:

| | before | after |
|---|---:|---:|
| Boots of the app at start | 9 | 5 |
| Anonymous memory of the process (`Pss_Anon`) | 53.3 MB | 45.1 MB |
| The first `offload()` job of a thread | | +25 ms, once |

**What cannot be given back.** The boot itself: a thread that does run a
job pays it then instead of at start, and an app that wants no first job to
wait names its number of offload threads.

## 40. Laravel's SQLite connection comes from the thread's pool

[cairophp/laravel#16](https://github.com/cairophp/laravel/pull/16).

**Root cause first.** On a page that reads 20 Eloquent models from SQLite
and returns them as JSON, fiber mode needed a third more CPU than isolated
mode through Octane (12.95 M cycles a request against 9.67 M on the laptop),
on a page with no wait where the two should be near.
Not the new world of each request (about 90 µs): SQLite was the one driver
whose connections did not come from the thread's pools, and a world starts
with the app's SQLite connection as boot left it, disconnected. So every
request opened the file again: a new PDO, Laravel's pragmas, SQLite's read
of the schema, and the close at the world's end, 203 µs for the connection
and its first query. Counted: 190 opens of the file in 200 requests. Octane's
worker keeps its one connection open.

**The change.** SQLite has a pooled connection class like the other
drivers. Before the next request has a connection, the pool sets what
Laravel's connector sets on a new one (0.5 µs for one pragma, 1.7 µs for
three), so a request that turned its foreign keys off leaves them off for
nobody. An in-memory database stays unpooled. The pool of a file has a
limit of its own (1024 for a thread) and not `--pool-max`: a request keeps
its SQLite connection until it ends, and with a server's limit the tasks of
requests that each held one waited for each other.

Cloud VM, 4 vCPUs, Laravel 13.45, Cairo 0.15.2 (PHP 8.6), four threads with
8 requests in flight each, production settings, array sessions,
`ab -k -c 32 -n 10000` after a warm-up, the pool off and on in turn, medians
of five rounds. CPU is the server process's for a request:

| | pool off | pool on | |
|---|---:|---:|---:|
| 20 models from SQLite as JSON, CPU a request | 4,489 µs | 3,511 µs | −22% (rounds −21 to −24%) |
| The same, requests a second | 832 | 1,091 | +31% |
| The welcome page (no query), CPU a request | 1,688 µs | 1,614 µs | inside the spread of its rounds |

Three more rounds on the final commit, at a slower hour of the same VM:
4,748 and 3,866 µs (−19%, rounds −12 to −24%).

The i7-8565U laptop, the final commit, five rounds with the variants in
rotation, in CPU cycles for a request because that machine's clock moves
between runs, medians (min to max):

| 20 models from SQLite as JSON | cycles a request | requests a second |
|---|---:|---:|
| pool off | 12.95 M (12.81 to 14.12) | 929 |
| pool on | 9.60 M (9.52 to 9.73) | 1,271 |
| pool on, a config that sets four pragmas | 9.73 M (9.55 to 9.78) | 1,267 |
| isolated mode through Octane | 9.67 M (9.61 to 9.84) | 1,277 |

−26% with the pool (rounds −24 to −32%), level with isolated mode, and
setting four pragmas again instead of one is inside the spread. The welcome
page there: 5.99 M without the pool, 5.96 M with it.

**What cannot be given back.** The query, the 20 models and their JSON,
which are Laravel's and the same in every mode. A request that touches no
database gains nothing.

## 41. A pool defers a fiber's release once, and its wait ends with the request

[cairophp/cairo#178](https://github.com/cairophp/cairo/pull/178).

**Root cause first.** Found while measuring what it costs to end a pool's
wait at its request's deadline (below). A fiber's connection goes back when
the fiber ends, which `Cairo\Pool::get()` has the fiber's context do with a
deferred closure, once: it asked the `WeakMap` of held connections whether
the context was known. `WeakMap::offsetExists()` is false for a value of
null, which is what `put()` leaves, so every `get()` after a `put()` deferred
another closure, kept until the fiber ended. A request of cairophp/laravel
takes and gives back for each statement under `--pool=statement`, and for
each Redis command.

**The change.** The contexts that release are a `WeakMap` of their own.

Cloud VM, 4 vCPUs, PHP 8.6, native builds of cairo main (5d894c2) and the
branch. Two fibers pass a pool's one connection back and forth, so each
turn is a `get()` that waits and a `put()` that wakes; 20,000 turns each,
medians of 9 runs, three rounds with the builds in rotation:

| | main | the wait under its context | and the release deferred once |
|---|---:|---:|---:|
| ns a turn, round 1 | 599 | 789 | 335 |
| round 2 | 806 | 653 | 312 |
| round 3 | 836 | 683 | 207 |
| fastest run of the three rounds | 486 | 453 | 190 |
| kept until the fibers end, 40,000 turns | 16.6 MB | 16.6 MB | 138 KB |

400,000 turns ran into `memory_limit` on main.

**The wait, measured beside it.** The same pull request has every wait of a
pool park on the thread under its fiber's context, where a wait with no
`acquireTimeout` was a bare `Fiber::suspend()` that only a returned
connection ended: a request that kept a connection while its task waited
for one never ended, and a thread full of such requests served nothing more
(a Laravel app with MariaDB, 8 requests in flight that each run two tasks
that query: all 504 at the deadline, and no answer to a plain page two
minutes later; with the change, the 504s, and the next page 0.6 s later).
The middle column is that change alone: inside the spread of the rounds.

**What cannot be given back.** The wait and the wake themselves, two
switches of fibers a turn.

**On real pages.** The same VM, Laravel 13.45 on cairophp/laravel with
MariaDB 10.11 on the same machine, fiber mode, 4 threads with 8 requests in
flight each, `ab -k -c 32`. Before: cairo main with a pool of 8, which was
the default (`in_flight`). After: the branch with
[cairophp/laravel#17](https://github.com/cairophp/laravel/pull/17), whose
default is a pool of 16 (twice `in_flight`).

A page that queries, runs two tasks that query (`Concurrency::run()`) and
waits 20 ms, 45 s of load:

| | before | after |
|---|---|---|
| load from a cold start, run 1 | 223 req/s, 24 answers 504 | 1,078 req/s, none |
| load from a cold start, run 2 | 119 req/s, 28 answers 504 | 1,102 req/s, none |
| a warm server | 962 req/s, none, p99 50 ms | 1,063 req/s, none, p99 45 ms |
| 8 connections | 312 req/s | 313 req/s |
| the branch with a pool of 8, cold | | 354 req/s, 27 answers 504 |

Before, a thread whose eight requests each had their connection before any
of their tasks had one stalled and never served again: a burst does that
(a cold start under load), and a warm server under even load went through
45 s without one. With the branch alone such a thread stalls until the
deadline of its requests and serves again; with the larger pool it does not
stall. MariaDB had 53 connections open after a run, against 28.

A page of 20 statements under `--pool=statement`, CPU of the server for a
request, three rounds with the builds in turn: 3,096, 2,858 and 2,957 µs
before, 2,919, 2,924 and 2,783 after. Nothing to measure: 20 closures are
8 µs. One request of 50,000 statements (an import, a report): 40 MB kept
until the request ends before, under 1 MB after, in 6.9 s either way.

## 42. What a pooled connection keeps of a request, and what cleaning it costs

Not a gain: the cost of an option, recorded so that nobody has to measure it again.
cairophp/laravel#18 and #19 (2026-12-08). A pooled connection goes from one request to the
next with what the first one left on it, as with any pool (Go's `database/sql`, HikariCP,
Octane on any server). `'reset' => true` in a connection's `pool` entry cleans it, and is off
by default, so the default pays nothing.

Cloud VM, 4 vCPU, Cairo 0.15.2, fiber mode with 4 threads and 8 requests in flight each,
production settings, `ab -k -c 32 -n 10000`, both sides served in turn.

**SQLite** (a connection that a request left changed is closed: the pool compares it with how
it was opened). CPU per request of the server, median:

| | `/users` (20 Eloquent models as JSON) | a page with one `select 2` |
|---|---|---|
| PHP 8.6, 5 rounds | 3,847 → 3,915 µs (+2%), 996 → 980 req/s | 1,501 → 1,638 µs (+9%), 2,538 → 2,344 req/s |
| PHP 8.3, 3 rounds | 4,607 → 4,670 µs (inside the spread) | 1,611 → 2,195 µs (+36%), 2,392 → 1,726 req/s |

Once per real request on PHP 8.6: 30 settings read 67 to 89 µs, the database list 11 to 15,
collations and `LIKE` 22 to 26, PDO's attributes 4. SQLite's list of all its functions alone is
180 to 190 µs, which is why a `Pdo\Sqlite` subclass notes added functions itself on PHP 8.4 and
newer, and why PHP 8.3 pays 0.5 ms.

**PostgreSQL 16** (`DISCARD ALL`, then the config's settings again: two more round trips):
a page that reads 50 rows 1,607 → 1,518 req/s (-6%), a page with one query 1,938 → 1,755 (-9%).

**MariaDB 10.11**, not built: one `SET` statement for the common settings measured 1,431 →
1,310 req/s (-8%) and 1,794 → 1,668 (-7%), and leaves user variables and temporary tables, which
no SQL statement clears; the protocol's reset command is not reachable from PDO.

What the measuring taught: a loop is no guide for a per-request cost. The SQLite look measured
124 µs in a loop and 300 to 600 µs once per real request in its first version (cold caches: a
statement costs about 0.8 µs in a loop and 2.6 µs in a request). Measure inside the served app.

## 43. An answer of 2 KiB or more is lent to Go, not copied

[cairophp/cairo#180](https://github.com/cairophp/cairo/pull/180).

**Root cause first.** Found while timing every stage of the hand-over
between Go and the PHP threads (a build with a timer around each stage). An
answer comes to Go as a message in C's memory, and the one goroutine that
collects the answers copied its body into Go's memory, unless the body was
32 KiB or more: that one stayed in the message (lent), and the request freed
it once it was written to its client. The stage timer showed the copy itself
as small: 0.3 µs at 1 KiB, 0.6 at 4 KiB, 1.5 at 16 KiB, 2.3 at 30 KB. A
request with such an answer cost far more than that, because each copy is
garbage that Go's collector has to find again. `GODEBUG=gctrace=1`, a route
that answers 16 KiB, 5 s of load on 2 CPUs (one run each, on the VM as it
was before it restarted in the middle of this work):

| | collections a second | the collector's CPU a request | CPU a request |
|---|---:|---:|---:|
| copied | 36 | 7.9 µs | 65.5 µs |
| lent | 10 | 2.1 µs | 47.7 µs |

The collector's own time is a third of the difference; the rest was not
broken down (the allocator's work for each copy, and memory that is cold
when it is written and read once).

**The change.** The limit is 2 KiB. Cloud VM, 4 vCPUs (Xeon, 2.1 GHz), PHP
8.6, native builds of cairo main (fd62164, v0.15.3) and the branch; the
server on 2 CPUs with 4 PHP threads, wrk with 64 connections on a third; a
route that answers n bytes; medians of 4 rounds with the builds in rotation:

| Answer | main, req/s | branch, req/s | | CPU a request |
|---|---:|---:|---:|---|
| 1 KiB (copied either way) | 54,510 | 53,041 | noise | 35.1 → 36.0 µs |
| 2 KiB | 50,759 | 53,769 | +5.9% | 37.5 → 35.8 |
| 3 KiB | 51,264 | 53,625 | +4.6% | 37.2 → 36.0 |
| 4 KiB | 44,245 | 47,141 | +6.5% | 43.2 → 40.5 |
| 8 KiB | 37,155 | 42,730 | +15% | 51.2 → 44.5 |
| 16 KiB | 33,019 | 41,301 | +25% | 57.0 → 46.2 |
| 30 KB | 26,498 | 38,288 | +44% | 71.2 → 50.0 |

**Where the limit is.** The probe build can lend from any size. Lent from
1 KiB against copied, 8 runs each in the order A B B A B A A B: 1 KiB 49,040
and 49,297 req/s, 1.5 KiB 48,927 and 49,274, 2 KiB 48,581 and 50,811, 3 KiB
47,168 and 48,352. Below 2 KiB nothing: a lent body is freed with a call
into C of its own, where the copies are freed in one call for all that the
collector took together.

**On real pages.** The chirps API (a page of 29 KB from three MariaDB
queries, plain PHP, 4 threads, 32 connections), lent from 4 KiB against main,
4 rotated pairs: 572 → 551 µs of CPU a request (-3.7%), 3,188 → 3,267 req/s,
which is inside the spread of the runs. The same page from Laravel (10,200 µs
a request): nothing to measure.

**What cannot be given back.** The one copy that is left, from PHP's string
into the message: a `zend_string` is in the PHP request's memory, which only
its thread may free, and the thread goes on to its next request at once.

## 44. A body without a length starts with 8 KiB, not 64

[cairophp/cairo#180](https://github.com/cairophp/cairo/pull/180).

**Root cause first.** A request body with no `Content-Length` (chunked, as
a proxy or a client that streams sends it) was read into a first buffer of
64 KiB, because nothing says how much will come. Go clears what it
allocates, and gives an allocation of that size spans of its own: a JSON
POST of 270 bytes sent chunked cost 68 to 78 µs of CPU, where the same POST
with its length cost 44 to 47. Each such request also took 64 KiB of the
server's body budget before a byte of its body had come.

**The change.** The first buffer of such a body is 8 KiB, and it doubles as
the body fills it, as the buffer of a body with a length does from 64 KiB.
Before it grows, the reader asks for one byte more: a body that ended
exactly where its buffer did grew it for a read that found nothing.

The pull request first kept another form, 8 KiB and then 64 KiB, chosen
from a table of three runs a cell. A review of the pull request said two
things of it, and both hold: a body of exactly 8,192 bytes took 64 KiB and
a new buffer (the same was true before, at 65,536 bytes), and every body of
8 to 64 KiB took 64 KiB of the budget whatever it sent. Measured again, 12
runs a cell in four rotated rounds, the time to read a body in a
micro-benchmark of `readBody` (2 CPUs, µs, medians):

| Body | 64 KiB first (before) | 8 KiB, then 64 KiB | the same, asked before it grows | 8, 32, then 64 KiB, asked | 8 KiB that doubles, asked (kept) |
|---|---:|---:|---:|---:|---:|
| 270 bytes | 21.4 | 6.3 | 6.2 | 6.3 | 6.3 |
| 6 KB | 21.6 | 6.5 | 6.4 | 6.4 | 6.4 |
| 8,192 bytes | 21.8 | 25.1 | 6.4 | 6.3 | 6.4 |
| 12 KB | 21.7 | 25.2 | 25.1 | 16.9 | 12.2 |
| 20 KB | 20.4 | 25.9 | 25.4 | 16.9 | 23.2 |
| 30 KB | 22.2 | 26.5 | 26.0 | 17.5 | 23.8 |
| 50 KB | 23.2 | 27.7 | 26.7 | 37.2 | 42.5 |
| 100 KB | 64.6 | 65.0 | 64.0 | 75.8 | 81.3 |
| 200 KB | 155 | 172 | 156 | 164 | 167 |

The time follows the bytes that are allocated on the way. No form wins at
every size: the jump to 64 KiB is 4 µs behind the code before it from 8 to
64 KiB, and the two that grow in steps win below 32 KB and lose 14 to 19 µs
above. What a body takes from the budget:

| Body without a length | before | 8 KiB, then 64 KiB | 8 KiB that doubles, asked (kept) |
|---|---:|---:|---:|
| up to 8,191 bytes | 64 KiB | 8 KiB | 8 KiB |
| 8,192 bytes | 64 KiB | 64 KiB | 8 KiB |
| up to 16 KiB | 64 KiB | 64 KiB | 16 KiB |
| up to 32 KiB | 64 KiB | 64 KiB | 32 KiB |
| up to 64 KiB | 64 KiB (128 at 65,536 bytes) | 64 KiB (128 at 65,536 bytes) | 64 KiB |

On requests, the same VM and setup as step 43, builds in rotation. The 270
bytes are of the first form, whose way for a body under 8 KiB is the kept
one's:

| | 64 KiB first | 8 KiB, then 64 KiB | |
|---|---:|---:|---|
| JSON POST of 270 bytes, chunked, 4 rounds | 28,570 req/s, 67.5 µs | 35,654 req/s, 54.5 µs | +25% |
| the POST with its length, 4 rounds | 43,774 req/s | 42,679 req/s | not touched |

Six rounds before the machine restarted, 64 KiB first against 8 KiB that
doubles and 4 KiB that doubles: the chunked POST 24,412, 39,270 and 37,342
req/s (78.3, 48.9 and 51.4 µs).

Larger bodies: an order in JSON, sent in chunks of 4 KB and decoded by its
handler, four rotated rounds, medians, requests a second and CPU for a
request (the three new forms all ask before they grow):

| Body | 64 KiB first (before) | 8 KiB, then 64 KiB | 8, 32, then 64 KiB | 8 KiB that doubles (kept) |
|---|---:|---:|---:|---:|
| 12 KB | 9,971, 195.8 µs | 9,466, 206.7 µs | 10,044, 194.2 µs | 10,331, 189.7 µs |
| 30 KB | 4,838, 407.9 µs | 4,869, 407.4 µs | 4,915, 403.8 µs | 4,840, 408.6 µs |
| 50 KB | 3,065, 648.0 µs | 3,062, 649.3 µs | 3,007, 663.2 µs | 2,970, 667.5 µs |
| 100 KB | 1,568, 1,271 µs | 1,549, 1,286 µs | 1,538, 1,293 µs | 1,532, 1,300 µs |

The kept form is 3.6% ahead of the code before it at 12 KB, level at 30 KB,
3% behind at 50 KB and 2% behind at 100 KB. The three forms are within 5% of
each other everywhere, so the choice went by the other two things: doubling
is the rule the code already had (one branch less than the jump), and a
client makes the server hold at most twice what it has sent, where the jump
let 8 KiB and a byte hold 64 KiB.

**What cannot be given back.** A chunked POST is still slower than one with
its length (35,654 against 42,679 req/s): net/http's reader of chunks, and a
buffer that is larger than the body.

## 45. One call looks for room in a full inbox, the others wait in line

[cairophp/cairo#180](https://github.com/cairophp/cairo/pull/180).

**Root cause first.** An inbox takes 4,096 events for its thread. A call
that found every usable inbox full looked again every millisecond, each
call with a timer of its own. With more requests waiting than the inboxes
take, those timers were most of what the server did: one PHP thread whose
requests burn 20 ms each, 10,000 connections, 2 CPUs: Go's threads took 158%
of a CPU, and the PHP thread, which is the one that answers, got 42% of its
own.

**The change.** The calls that wait stand in a line, a channel of one
place: the first looks every millisecond, and the others wait for its place
or for the end of their context. A call that finds room never touches the
line. Options: a timer for each call (before); the line; a signal from the
thread when it takes its events, which it does in C with no call into Go
(that is what keeps a request's hand-over cheap, steps 30 to 33); refusing
the request, which is another behaviour (such a request waits for its
deadline today).

The same VM, one PHP thread on 2 CPUs, a handler that burns 20 ms, wrk on a
third CPU, 10 s:

| Connections | main, req/s | branch, req/s | Go's threads on main | on the branch | the PHP thread on main | on the branch |
|---:|---:|---:|---:|---:|---:|---:|
| 3,000 | 49.4 | 49.4 | 1% of a CPU | 1% | 101% | 100% |
| 6,000 | 46.9 | 49.1 | 132% | 6% | 66% | 101% |
| 10,000 | 43.5 | 48.9 | 158% | 6% | 42% | 100% |

Two threads, 12,000 connections, two rounds in turn: 79.8 and 80.9 req/s on
main, 97.3 and 96.7 on the branch (+21%).

**What cannot be given back.** The first in line still looks every
millisecond, so room that comes is found up to a millisecond late, as
before. And a server with this many requests waiting is still overloaded:
the line only keeps the wait from taking the CPU that the answers need.

## 46. A thread keeps the idle fibers its load used, and gives them back

[cairophp/cairo#181](https://github.com/cairophp/cairo/pull/181).

**Root cause first.** A fiber that has answered its request waits for the
next one, and a thread kept 64 of them. Past that, a fiber that ended
unmapped its stack, and `munmap` has the kernel interrupt every other CPU
that runs a thread of the process (a TLB shootdown: `flush_tlb_mm_range` and
`smp_call_function_many_cond` were 8.1% of all samples on 2 CPUs). So a
thread with more than 64 requests waiting at once mapped and unmapped a
stack for each of the others: four system calls and a page fault for the
fiber itself (3.8 µs against 0.8 for one that is reused), and the interrupt
on the other CPUs. A run on one CPU hides it.

**The change.** The list of idle fibers grows with the load, to 1,024 at
most. Every second the thread's loop ends half of the idle fibers above 8
that nothing took during that second (the lowest count the list had in it),
the oldest first. A steady load keeps what it uses, and the fibers of a
burst are gone about ten seconds after it. Options: a larger constant (the
same speed, and a thread keeps every stack of its largest burst for good,
with the pages each touched); grow and give back (kept); `madvise` on the
stack of an idle fiber instead of ending it (the same interrupt as `munmap`,
not built).

The same VM, 2 PHP threads on 2 CPUs, wrk on the other two, a handler that
waits 20 ms, four rotated rounds, medians:

| Requests waiting | main, req/s | branch, req/s | CPU a request | p99 |
|---:|---:|---:|---|---|
| 1,024 | 28,305 | 38,103 (+35%) | 65.4 → 45.5 µs | 60 → 40 ms |
| 256 | 11,962 | 12,010 | 71.8 → 68.2 µs | 25 → 25 ms |
| 64 | 3,066 | 3,072 | 97.1 → 92.0 µs | 22 → 22 ms |
| hello, 64 connections | 54,796 | 55,321 | 34.4 → 34.4 µs | 5 → 5 ms |

**The floor.** Measured with a build that takes the floor from the
environment, after a burst of 1,024 and 15 quiet seconds: a burst of 64 ran
at 3,000 to 3,050 req/s with every floor (0, 4, 8, 16, 32, 64) and on main,
and made 81, 64, 60, 43, 11 and 0 new fibers. The floor does not show in
speed; it is what a quiet thread holds. The fiber stacks of both threads,
counted from the process's memory map, with a handler whose stack is 190 KB
deep when it waits:

| After the burst | main | floor 0 | floor 8 (kept) | floor 64 |
|---|---:|---:|---:|---:|
| 0.4 s | 128 stacks, 25 MB | 430, 84 MB | 430, 84 MB | 440, 86 MB |
| 3 s | 128, 25 MB | 107, 21 MB | 118, 23 MB | 260, 51 MB |
| 6 s | 128, 25 MB | 12, 2 MB | 28, 5 MB | 139, 27 MB |
| 15 s | 128, 25 MB | 0 | 16, 3 MB | 128, 25 MB |

With a handler that only sleeps the stacks are 9 MB at 0.4 s (1,070 of
them) and 0.1 MB at rest, against 0.6 MB on main.

**What cannot be given back.** For a few seconds after a burst a thread
holds more stacks than before (84 MB against 25 in the deep test), though
never more than the burst itself had mapped. The rest of the process keeps
its peak as before: PHP's heap and Go's were 50 MB larger at rest after the
deep burst on the branch, which had a fifth more requests in flight at the
peak. With 64 requests or fewer waiting on a thread, which is what a
framework's requests are, nothing changes.

## 47. Under overload the newest request goes first

[cairophp/cairo#183](https://github.com/cairophp/cairo/pull/183),
[cairophp/laravel#23](https://github.com/cairophp/laravel/pull/23),
[cairophp/octane#20](https://github.com/cairophp/octane/pull/20). The kit is
[overload/](overload/README.md).

**Root cause first.** On a laptop, Laravel on one CPU answered 115 requests
a second, and past that rate it answered nobody in time, on Cairo and on
FrankenPHP alike. The requests that wait for a PHP thread, or for a place
among a thread's requests in flight, were served in the order they came.
With more requests than the server can run that queue only grows, until
each request that gets its turn has waited about as long as its client is
willing to: the server works at full speed and every answer is late. A
request whose client left while it waited was already dropped, so that was
not it. The collapse comes when the requests that may wait, divided by what
the server answers in a second, is more than the time a client waits.

**The change.** Requests are handed out oldest first until the oldest has
waited 0.1 s, and newest first from then on (`App::newestFirstAfter()`).
The newest request is the one whose client is surely still there, and the
old ones cost nothing while they wait and leave the queue when their
clients do. `App::maxQueueWait()`, off unless an app asks for it, refuses a
request that has waited that long with a 503 right then. The queue of
isolated and classic mode is a linked hash map in C (a list for the order,
a hash table by id), so a request whose client left is out at once from
wherever it is. In fiber mode with no cap a request waits in its thread's
inbox, which nothing can take it out of: the loop now does not begin a
call whose client has left.

Options: the order of arrival (before); a ring in place of the queue (a
ring serves in order too, and the hand-over it would save is 0.1 to 0.7% of
a request); always newest first (in a short burst the first request would
wait for all the others); oldest first, then newest first (kept); only
refusing after a longest wait (kept as an option: each refusal is an error
for a client that might have waited). For taking a request out of the
queue: lazily, when a thread reaches its id (under newest first the old end
is never reached, and the dead entries grew by 300 a second, 1,498 to
17,951 in 60 s); a pointer of Go's to the node in C (who owns the node then
needs a second lock); the linked hash map (kept: 1,497 to 1,499 entries in
the same test, all live).

One cloud VM, 2 PHP threads on CPUs 0 and 1, `overload/run.sh`: a page that
takes 8 ms of CPU (250 requests a second is its capacity), 750 requests a
second for 60 s, clients that give up after 5 s, 1,500 requests under way
at most. Good answers a second:

| | main | branch | median good answer |
|---|---:|---:|---|
| isolated | 89.0 | 251.9 | 5.0 s → 10 ms |
| isolated, `maxQueueWait(1)` | | 246.8, and 500 refused a second | 9 ms |
| isolated, `newestFirstAfter(0)` | | 107.0 | 5.0 s |
| fibers, `maxInFlight(8)` | 78.6 | 239.6 | 5.0 s → 68 ms |
| fibers, `maxInFlight(8)`, `maxQueueWait(1)` | | 245.5, and 500 refused a second | 66 ms |
| fibers, no cap | 30.5 | 180.6 | 5.0 s → 5.0 s |
| fibers, no cap, `WAITS=1` (the page waits after each millisecond of its work) | 30.0 | 69.8 | 5.0 s |

Not overloaded, hello at `wrk -c64`, rotated runs, requests a second
(median and range): isolated 38,060 (33,020 to 42,655) on main and 40,281
(36,266 to 46,888) on the branch, 8 runs each; fibers with no cap 43,485
and 45,822, 8 runs each; fibers with `maxInFlight(8)` 34,515 (31,080 to
36,731) and 33,811 (29,025 to 38,129), 12 runs each. Equal within the
noise of the machine. The places of `maxInFlight()` were a channel, which
cannot hand out newest first: a list of waiters under a mutex takes 1.8 µs
for a wait, with no allocation, against 1.35 to 3.2 µs for the channel with
a context (64 callers for 16 places). A first version that allocated for
each wait cost hello 5.7% there and was replaced.

**Laravel.** Laravel 13 through Octane on the same VM, 2 threads, MariaDB
on a CPU of its own, a page of 50 rows with their authors (298 requests a
second in fiber mode with `wrk -c16`, 235 in isolated mode), 900 requests a
second for 60 s, clients that give up after 5 s, 3,000 under way at most.
Good answers a second, each run:

| | main | branch | branch, `--max-queue-wait=1` |
|---|---|---|---|
| isolated | 66.8, 74.2 | 266.6, 257.9 | 236.8, 244.9 |
| fibers | 54.6, 46.9 | 260.6, 260.7, 287.1, 306.9 | 244.9, 259.8 |
| fibers, `--stop-when-client-leaves` | 39.6, 62.0 | 251.4, 235.4, 274.9, 320.0 | 228.6, 226.0 |

The median good answer went from 4.9 s to 60 ms in fiber mode and to 9 ms
in isolated mode. With `--max-queue-wait=1` no client timed out, and 650 a
second were refused. With the one-row page of the earlier benchmarks (930
requests a second) and 1,500 under way, main does not collapse at 3 times
its capacity: the queue is 1.6 s long, which a client that waits 5 s sees
through.

**Stopping a request whose client left.** The Laravel runtime runs a
request to its end when its client leaves. `stop_when_client_leaves`
(`--stop-when-client-leaves`, off by default) has it end at its next wait
instead, as a Go server's handler does; Octane's isolated mode always did.
In the table above it makes no difference, on main or on the branch: a
server that is short of CPU loses its time in the queue, not in requests
that run for nobody. It matters where requests wait while their clients
leave. Fiber mode, 2 threads with 8 requests each, one request in five
waits 3 s for a slow dependency, 60 requests a second, clients that give up
after 1 s (48 good answers a second is all there can be):

| | setting off | setting on |
|---|---|---|
| main | 21.5, 22.6 | 47.9, 48.7 |
| branch | 22.2, 22.0 | 47.5, 47.5 |

With the setting off a slow request holds its place for 3 s, the last two
of them for a client that has left, and the quick requests wait behind it.

**What cannot be given back.** Fiber mode with no cap still serves a
thread's inbox in the order of arrival, so it gains only what the requests
of clients that left no longer cost (30.5 to 180.6, and their median is
still 5 s): `maxInFlight()` is what gives a fiber-mode server the policy.
A request that runs code which never waits is not stopped when its client
leaves, in any mode, before its deadline. And newest first is unfair by
design: under overload the requests that came first are the ones that time
out.

## 48. Huge pages for opcache's memory

[cairophp/cairo#188](https://github.com/cairophp/cairo/pull/188).

**How steps 48 to 52 were measured.** On a cloud VM (4 virtual CPUs, Linux
6.18, PHP 8.6.0 ZTS with the JIT on) whose speed moves by a quarter between
runs, so two servers ran at the same time on ONE CPU, 2 PHP threads each,
each with its own `wrk -t1 -c16` that sends a browser's 13 headers (wrk on
a second CPU, MariaDB on a third), 3 s of warm-up and 10 s measured, fresh
servers every round, 6 to 8 rounds. The number is the mean of the per-round
ratios of the server's CPU time per request, with the range of the rounds;
the same build against itself gives +0.7% and -0.3%, and under 2% is not a
finding. Three apps: Laravel 13 on the cairophp/laravel runtime (`hello`,
and a page that reads a row with its user), Symfony 8.2 on
cairophp/symfony-runtime (`hello`, and a page with a query and a Twig
template), and a plain PHP app on Cairo's own API (`hello`, and the same
row from MariaDB). Where a change has a switch, one binary ran with it on
and off.

**Root cause first.** A framework's request walks through megabytes of
compiled scripts in opcache's shared memory, and with the JIT through its
code there. The CPU finds the memory behind an address in a small cache
(the TLB), which holds a few thousand pages: 4 KiB each by default, 2 MiB
with huge pages. PHP's own `opcache.huge_code_pages` does nothing under
Cairo: it remaps PHP's own code, not this memory, and opcache turns it on
by the name of the SAPI.

**The change.** `cairo serve` asks the kernel itself. A goroutine reads
`/proc/self/maps` for the shared anonymous mappings (opcache's, APCu's) and
asks for each 2 MiB chunk of them that has a quarter of its pages in use to
be collapsed into a huge page (`MADV_COLLAPSE`, Linux 6.1), after 1 s and
then twice as long each time up to a minute, because opcache fills as
requests come. A chunk that is done is remembered: each call has the kernel
interrupt every CPU. `--huge-pages=false` or `CAIRO_HUGE_PAGES=off` turns it
off. Options: this (kept; it needs no setting of the host and works where
`transparent_hugepage/shmem_enabled` is `never`); telling users to change
that host setting (a container cannot, and it is for every program);
reserved huge pages (the host's administrator has to reserve them before
the server starts).

One binary, the whole stack of steps 48 to 52, the switch on against off:

| Page | CPU per request | Requests per second |
|---|---|---|
| Laravel hello | -7.5% (-10.5 to -5.8) | +8.2% |
| Laravel, a page that reads a row | -5.3% (-6.9 to -2.0) | +5.6% |
| Symfony hello | -2.3% (-5.4 to +0.5) | +1.1% |
| Symfony, a page with a query and a template | -2.4% (-3.8 to -0.1) | +2.6% |
| Plain PHP hello | +0.2% (-1.3 to +1.3) | +1.7% |
| Plain PHP, a page that reads a row | -0.5% (-1.2 to -0.1) | +0.7% |

On the laptop (i7-8565U, static binary): the switch on against off, CPU per request, 6 rounds: Laravel hello -5.3% (-7.4 to -2.0), Laravel row -5.2% (-7.1 to -3.1), Symfony hello -0.6% (-1.6 to +0.0), Symfony posts -1.6% (-2.3 to -0.2), plain hello -0.3% (-2.2 to +0.7), plain row +0.1% (-0.8 to +1.9). Both sides showed the binary's own code on no huge page (`FilePmdMapped` 0).

**PHP's heaps as well** (`USE_ZEND_ALLOC_HUGE_PAGES=1`, PHP's own switch),
on top of the above: Laravel -0.9% and -0.7%, Symfony -0.3% and -0.2%,
plain +0.2% and -0.3%, for 2 to 4 MiB of memory a thread. Not kept.

**What cannot be given back.** A server has 2 to 4 MiB more memory in use (Laravel 132 to 135 MiB, Symfony 103 to 105, plain 88 to 90). A huge page that is partly used
is wholly there. A kernel before 6.1, or one with transparent huge pages
off, changes nothing. These numbers are a guest's on a cloud host: how much
of the TLB a guest has is the host's choice.

## 49. Laravel: each thread asks for a page the app does not have before it serves

[cairophp/laravel#25](https://github.com/cairophp/laravel/pull/25), [cairophp/laravel#26](https://github.com/cairophp/laravel/pull/26).

**Root cause first.** On the cairophp/laravel runtime each request runs in
a new world, which starts with the app as its thread booted it. What Laravel
builds on a request's way through the HTTP kernel, whatever the route (the
pipeline with the global middleware, the request's services, the exception
handler and its error page), every request built again, because no request
had run before the worlds began: the bound measured on 13 December, with
requests that share the app (unsafe, measurement only), was 32% of a hello
and 17% of a page that reads a row.

**The change.** Before a thread serves, it sends one GET for `/__cairo/warm`
through the kernel, which the app answers with a 404, then the pages the app
names in `warm` as before. An app with a route for every path is not asked,
`warm_framework` turns it off, and every warm request has the header
`X-Cairo-Warm: 1`. Options: this (kept: nobody has to name a page, and none
of the app's controllers runs); only the pages an app names (what there was:
the default names none); `/` by default (runs the app's own code at boot).

The same binary and app, the setting on against off, 8 rounds:

| Page | CPU per request | Requests per second |
|---|---|---|
| hello | -10.8% (-13.1 to -7.3) | +13.1% |
| a row | -2.8% (-4.1 to -0.9) | +2.8% |

On the laptop (i7-8565U, static binary): the setting on against off, 6 rounds: Laravel hello -5.1% (-6.6 to -3.9), Laravel row -3.4% (-4.3 to -2.6).

**What only the app can give.** Its own pages warm (`CAIRO_WARM=/,/login`)
measured about 4% more on the page that reads a row, and its database over a
Unix socket instead of TCP 4.0%: `cairo:install` now says both.

**What cannot be given back.** What a request builds that depends on its
route or its user is built by every request: the rest of the bound above is
Laravel's own code spread thin (nothing over 5 µs) and the move of a world's
values at a switch (15 µs of a hello, 47 of the row's page).

## 50. A framework's request and response cross once

[cairophp/cairo#189](https://github.com/cairophp/cairo/pull/189), [cairophp/symfony-runtime#8](https://github.com/cairophp/symfony-runtime/pull/8).

**Root cause first.** A Symfony hello on Cairo cost 127 µs of CPU on this
VM: a plain hello on Cairo is 43, Symfony's own work 32 (the same in a bare
loop around `$kernel->handle()`), and the rest was the way in and out.
`Adapter::toSymfony()` made the request with `Request::create()`, which is
HttpFoundation's helper for tests: it parses a URL that Cairo had built for
it, writes the query string anew and adds headers the client did not send
(4.8 µs in a hot loop, against 3.0 for the constructor). And the Symfony
runtime handed the response over with its request, so it was prepared a
second time (`prepare()`: 1 µs, and the conversion 1.8 µs against 0.55).
In a server those cost two to three times the hot loop's numbers, with the
caches cold.

**The change.** The request is made as `Request::createFromGlobals()` makes
it under PHP-FPM: from what the superglobals would hold, by the class's
constructor or the factory the app set (`Request::setFactory()`). The
Symfony runtime sends the response as the kernel returned it. An app sees
it: a request has only the headers its client sent (no `User-Agent:
Symfony`, no default `Accept`, `Accept-Language`, `Accept-Charset`), and
`getRequestUri()` is the client's own text.

| Page | CPU per request | Requests per second |
|---|---|---|
| Symfony hello | -6.2% (-9.8 to -3.3) | +4.3% |
| Symfony, a query and a template | -2.6% (-4.7 to -0.8) | +3.6% |
| Laravel hello | -3.0% (-5.9 to +0.3) | +3.3% |
| Laravel, a row | -1.4% (-2.1 to -0.5) | +1.2% |

On the laptop (i7-8565U, static binary): against the binary of step 48, 6 rounds: Symfony hello -4.7% (-5.6 to -4.1), Symfony posts -2.4% (-3.4 to -1.4) (with the Symfony runtime's change), Laravel hello -0.8% (-1.8 to +0.9), Laravel row +0.8% (-1.7 to +8.6): no change for Laravel here.

**What cannot be given back.** `Superglobals::build()` is 2.6 µs of PHP for
each request (1.5 µs could go with a version in C, not built: it is the
code that reads a client's headers). Symfony's own 32 µs is Symfony's.

## 51. A request's headers are written for PHP in one pass

[cairophp/cairo#190](https://github.com/cairophp/cairo/pull/190).

**Root cause first.** On a hello with a browser's 13 headers,
`wire.AppendHeader` was 2.4 µs and the handler that deletes the names PHP
would take for another one (`cleanHeaders`) 0.9 µs of 67 (the profile of 11
December): the map was walked once to delete, once to collect its keys,
sorted, and looked up again key by key.

**The change.** The one place that writes a request for PHP filters, sorts
and writes while it walks the map once, with room on the stack for 32
headers; more are sorted by the library's sort, because their number is the
client's choice (an insertion sort is quadratic there). PHP gets the same
headers in the same order. Apart from the server, the two steps took about
820 ns and the one pass takes about 580, with no allocation. Options: this
(kept); the map's order (faster still, but the order PHP sees would change
from request to request); inserting each header into its sorted place while
collecting (as fast for 13 headers, quadratic for a client that sends
thousands).

| Page | CPU per request |
|---|---|
| Plain hello | -3.1% (-3.5 to -2.4), 45 to 44 µs |
| Plain, a row | -0.5% (-1.3 to +0.6) |
| Laravel hello, a row | -1.0% (-3.6 to +2.3), -0.6% (-2.6 to +0.6) |
| Symfony hello, a query and a template | -0.7% (-2.8 to +1.1), -0.2% (-2.2 to +0.9) |

On the laptop (i7-8565U, static binary): against the binary of step 50, 6 rounds: plain hello -1.8% (-3.3 to -0.3), plain row -0.9% (-2.1 to +0.1), Laravel hello +0.9% (-0.7 to +3.0), Symfony hello -1.5% (-5.9 to +1.5): under 2% on every page.

A framework's page is ten to thirty times a plain hello, so the same
microsecond does not show there.

## 52. A server starts with mysqlnd's statistics off

[cairophp/cairo#191](https://github.com/cairophp/cairo/pull/191).

**Root cause first.** mysqlnd counts what it does in about 160 counters,
one table for the process, and in PHP's thread-safe build every increment
takes a lock on it. Under PHP-FPM each process has its own table and needs
no lock; here the PHP threads of a server queue for it on every packet, and
a thread that waits for it sleeps in the kernel (about 20 system calls a
request on a page of two queries, against fewer than one). The docs told
every app with MySQL to set `mysqlnd.collect_statistics = 0`.

**The change.** It is a default of the server's SAPI, as `opcache.jit` is:
a `php.ini` that turns the statistics on still counts, and `cairo php`
keeps PHP's default. Options: the default (kept); the docs alone (what
there was); a forced setting (nobody could read the counters).

One binary, the setting on against off in `php.ini`, 2 threads on one CPU:

| Page | CPU per request | Requests per second |
|---|---|---|
| Plain, a row | -4.8% (-6.1 to -3.7) | +5.4% |
| Laravel, a row | -1.3% (-2.1 to -0.3) | +1.1% |

On the laptop (i7-8565U, static binary): the setting on against off, 6 rounds: plain row -4.7% (-5.2 to -4.4), Laravel row -0.5% (-2.2 to +0.8); with 4 threads on 2 cores and 64 connections plain row -1.7% (-1.8 to -1.6), Laravel row -2.1% (-3.7 to -1.3), the same requests per second on both sides.

On one CPU the threads rarely meet at the lock. With 4 threads on 2 CPUs
and 64 connections (measured for the docs' MySQL page): two queries and a
1.5 KB JSON answer 12,084 to 15,360 req/s (+27%), one query of one row
29,554 to 32,052 (+8.7%).

**What cannot be given back.** `mysqli_get_client_stats()`,
`mysqli_get_connection_stats()` and `phpinfo()` show zeroes unless
`php.ini` turns the statistics on.

## 53. A request that computes gives way at the end of its time slice

[cairophp/cairo#194](https://github.com/cairophp/cairo/pull/194), [cairophp/laravel#27](https://github.com/cairophp/laravel/pull/27).

**Root cause first.** Fibers do not interrupt one another, and a fiber
stays on its thread. A request that computes has its PHP thread until it
waits, and every request that had begun on that thread waits with it.
Dispatch already sent new requests past a thread that one fiber had kept
for 5 ms (`stuckAfter`), but the requests that were there stayed. Go has
no such case: its scheduler takes a goroutine off its thread after 10 ms
and moves the others to another thread. On v0.17.0, 2 CPUs and 2 PHP
threads, 32 connections on a page that waits 2 ms beside one connection
that asks for 200 ms of PHP again and again: the page's 90th percentile
was 184 to 197 ms where Go's server has 3.7 to 3.8, and it was answered
half as often.

**The change.** Time slices, 5 ms by default and on with nothing to set
(`App::timeSlice()`, `cairo serve --time-slice`, `CAIRO_TIME_SLICE`; 0
turns them off; fiber mode only). A watcher looks at the threads that run
PHP and asks the fiber that has computed for a whole slice, in CPU time.
The thread answers at the VM's interrupt: a fiber gives way only where
nothing but its own PHP code is under way (every function on its stack
was called by PHP code, no class is being loaded, no output handler runs,
no error handler is on that it set in this turn), parks behind the
thread's other fibers, and goes on when a turn of the loop found nothing
else to run. `Cairo\keepTurn()` keeps a fiber's turn until its next wait,
for the few statements that read a value the thread's requests share and
write it back; the Laravel package's Redis connection needed it (a client
handed over through a property that the tasks of a request share).

How the fiber is asked, the options: a watcher beside the threads and
PHP's own interrupt (kept: PHP takes the interrupt at a jump, as a
function begins and after a call, and nothing is added to the code that
runs); a timer signal for each thread (a signal interrupts the system
calls of every extension on that thread, and a mask would be inherited by
the processes an app starts); `declare(ticks)` (every file of an app
would have to say it, and all its code would be slower); a count of
opcodes in the engine (a patch of PHP).

What the watcher is and what it counts, the options. (1) Built first: a
goroutine with a timer, as the blocking detector is, that counted a slice
by the clock. It cost an ordinary app, which the first measurement (three
plain pages, each server alone on two CPUs) did not show and two servers
side by side on one CPU did: a Laravel request cost 1.9 to 6.0% more CPU
with slices on (the table of the costs below), and 2.2 to 2.6% on a
laptop. Two causes. Time on the clock is not time computed: a thread that
the system keeps off its CPU, or that one call holds, looked like one
that had computed for a slice. One server alone on a CPU asked 589 times
for 3,456 requests and 140 of them gave way; with a second server on the
same CPU it asked 2,739 times for 1,430 requests and 612 gave way, 43% of
them for nothing. And the timer itself: a Go timer that fires every few
milliseconds wakes Go's monitor thread, which wakes again for each call
into C and then polls every 20 µs for a while. That was 7 thread switches
for each look; the monitor thread went from 556 to 1,616 wake-ups a
second and from 50 to 240 ms of CPU in 10 s, and the voluntary thread
switches of a request from 8 to 19. (2) The goroutine with the CPU time
of the thread, read of the thread's CPU clock: the asks fell from 230 a
second to 6 and the cost stayed (+2.9, +4.2, +6.1%), because the looks
were the cost and not the asks. (3) The looks further apart: a slice
then ends late by as much, and each look that is left costs the same.
(4) The thread reads its own CPU clock as it resumes a fiber: a system
call for every resume, in the core's hot path. (5) A CPU timer of each
thread, with its signal to the thread itself: a signal on a PHP thread,
which is the option above (the timers kept below signal the watcher's
thread, where the signal is waited for and no handler runs). (6) The PHP
threads look at one another from their loops: nobody looks when every
thread computes, or where there is one thread. (7) A thread in C that
sleeps on a condition variable until the next slice can end, with a slice
by the clock: one wake-up for each look, and the timer's cost is gone,
but a thread that waits for its CPU is still asked for nothing. Against
(8) on two servers side by side on one CPU, 4 rounds, a Laravel request
cost +2.5% (0.0 to +5.0), +1.3% (+0.9 to +1.9) and +1.6% (+0.5 to +2.7)
more CPU by the clock. (8) Kept: that thread, reading the CPU clock of
each request thread that runs PHP, so a thread that waits for a CPU or
sits in a call is not asked. The core exports one function for it
(`cairo_thread_runs_since()`: what `EachBusyThread` tells in Go). (9)
That thread with the clock for a fiber that computed three quarters of
it, to have the clock's slice where a thread computes and (8)'s cost
where it does not: the cost was (8)'s (+0.2%, +0.9% and +1.6%, 8 rounds)
and beside a heavy request the three rules answered alike (the third
table of the gain), so it is a rule more for nothing that was measured.

What dispatch does with a thread whose fiber gives way and computes on,
the options. Such a thread visits its loop at every slice, so it looked
free. (1) A rule of its own: new requests kept off a thread for three
slices from when a fiber was asked. Built first, and it cost a real app:
it also kept them off a thread that one blocking call had held and that
was free again, and a Laravel app with its sessions in SQLite answered
11% fewer requests (4,967 against 5,581 in 10 s, 4 rounds). (2) That rule
only for a fiber that had used half a slice of CPU time since it went on:
the Laravel app -0.8%, but new requests were kept off only 15 ms into a
heavy request (the page's 90th percentile 4.8 to 5.5 ms), and a CPU clock
was read at each slice's end. (3) No sleeping thread is passed over: one
line, and the Laravel app still -4%. (4) Kept: the mailbox says since
when the fiber that runs computes, carried across its give-way waits
(`kept`), so the rule that was there for a thread one fiber keeps applies
to it, for as long as that fiber runs and no longer. Nothing new is
exported, and the table below is better than with (1), which had 75,000
to 84,000 answers and a 90th percentile of 4.2 to 4.8 ms.

Who asks again where a fiber cannot give way at the interrupt but can a
few opcodes on (as an internal function returns, before an argument is
stored), the options. PHP takes an interrupt only when one is asked for.
(1) Built first: the thread asks again itself in both places. It hung a
request. Before an argument PHP goes on through the handler of the opcode
that is next, and where that opcode begins a trace of the JIT which
leaves at its first guard, PHP looks at the flag again before the opcode
has run (`zend_jit_trace_exit()` hands such an exit to a stub that takes
a pending interrupt and then jumps to the trace again), so the interrupt
was taken at that opcode for ever. A Laravel request went round in its
container (`$concrete($this, $this->getLastParameterOverride())`: the
trace that begins after the inner call is made for one closure and left
for every other) until its deadline of 30 s, in about one of three runs
of one test of cairophp/laravel with slices of 1 ms, and nothing kept it
from happening with slices of 5 ms. (2) The watcher asks again in both
places: safe as well, and one answer less in the core, but the time of a
request can be nearly all inside calls of internal functions, and the
watcher's second ask comes a slice later. Beside the heavy request of the
tables below, whose time is `md5()`, four rotated rounds against (5):
75,126 to 76,847 answers against 83,148 to 84,810, a 90th percentile of
7.8 to 11.0 ms against 3.7 to 3.9, and a 99th of 76 to 92 ms against 8.1
to 9.2. (3) The thread asks again unless it asked at the same opcode last
time: state of each thread for what the frame at the top already tells,
and one round at the same opcode would still be made. (4) The thread asks
again a number of times at most: a number with no reason behind it. (5)
Kept: the thread asks again itself only as an internal function returns,
where PHP called the interrupt from the opcode that made the call and
goes on with it whatever the interrupt did, and before an argument the
watcher asks, at its next look. `TestTimeSliceInCompiledCode` is the
container's code in twenty lines of the example (`/builds`), with every
exit of a trace kept young: it answers 504 on (1) every time.

**The gain.** Cloud VM (4 vCPUs, the server on 2 of them, 2 PHP threads,
PHP 8.6, the JIT off in this build), the test above for 8 s, three rounds
in rotated order; the page that waits:

| | Answers in 8 s | 90th percentile | 99th percentile |
|---|---|---|---|
| Cairo, slices off (as v0.17.0) | 46,618 to 48,436 | 183.96 to 197.35 ms | 374.94 to 383.86 ms |
| Cairo, slices of 5 ms | 81,409 to 84,581 | 3.91 to 4.23 ms | 7.86 to 9.89 ms |
| Go's `net/http`, the same pages | 84,514 to 86,313 | 3.69 to 3.80 ms | 5.94 to 6.25 ms |

The heavy page was answered 44 or 45 times in every run of all three: it
is not slowed. Other lengths, the median of the three rounds:

| Slice | Answers in 8 s | 90th percentile | 99th percentile |
|---|---|---|---|
| 1 ms | 86,341 | 3.73 ms | 5.85 ms |
| 2 ms | 85,374 | 3.83 ms | 6.32 ms |
| 5 ms | 81,444 | 4.04 ms | 8.61 ms |
| 10 ms | 75,370 | 4.69 ms | 17.52 ms |
| 20 ms | 78,475 | 5.17 ms | 37.55 ms |

The default is 5 ms although 1 and 2 ms have the better 99th percentile:
a request of an ordinary app computes for less than 5 ms between two
waits, so it is never switched, and the watcher looks about once a slice,
so a shorter slice has it look more often. The first version and the one
that was kept, side by side in four rotated rounds of the same test:
80,623 to 89,854 answers against 81,323 to 85,074 (90th percentile 3.45
to 4.33 ms against 3.80 to 4.26; Go 86,502 to 90,110 and 3.44 to 3.62):
the same within what this VM resolves.

What a slice counts, options (7), (8) and (9) in one binary, six rotated
rounds of the same test (the VM was less quiet than for the tables
above):

| What a slice counts | Answers in 8 s, mean (range) | 90th percentile | 99th percentile |
|---|---|---|---|
| CPU time (kept) | 80,490 (76,141 to 85,912) | 3.76 to 4.43 ms | 8.16 to 9.55 ms |
| The clock | 81,651 (76,202 to 85,755) | 3.71 to 4.53 ms | 8.07 to 9.64 ms |
| The clock, for a fiber that computed three quarters of it | 80,992 (73,073 to 85,169) | 3.78 to 4.94 ms | 7.93 to 9.46 ms |
| Go's `net/http`, the same pages | 85,495 (84,574 to 86,326) | 3.60 to 3.71 ms | 5.52 to 6.09 ms |

The ranges lie on one another: this test does not tell the three apart.
Four earlier rounds of (7) against (8) had the clock 3% ahead (87,671
answers against 84,815), which these six did not repeat (1.4%, inside the
ranges).

**The cost.** The same VM. Two servers side by side on ONE CPU, one with
slices and one with `CAIRO_TIME_SLICE=0`, 2 PHP threads each, wrk on
another CPU, a Laravel app through Octane with MySQL, rounds of 10 s.
CPU for a request with slices against without, and the range of
the rounds, for the three versions of the watcher:

| Laravel page | A goroutine with a timer, a slice by the clock (4 rounds) | That goroutine with CPU time (4 rounds) | A thread in C with CPU time, kept (8 rounds) |
|---|---|---|---|
| Hello | +1.9% (0.0 to +5.4) | +2.9% (+1.1 to +5.9) | +1.6% (-1.1 to +4.0) |
| One row from MySQL | +5.9% (+3.6 to +8.4) | +4.2% (+2.3 to +6.3) | +0.8% (-2.3 to +2.7) |
| A list of 50 rows | +6.0% (+5.4 to +6.4) | +6.1% (+4.4 to +7.6) | +1.4% (-0.6 to +2.5) |

What is left is the watcher. One server alone on one CPU under the list
page: 238 looks a second, 0.47% of the CPU (20 µs a look). With the
goroutine's timer, Go's monitor thread alone had 1,876 wake-ups a second
and 2.5% of the CPU, against 991 a second with the thread in C, which is
what it has with no slices. An idle server: 50 looks a second and 0.17%
of a CPU (the whole server 0.24%, and 0.02% without slices). The looks
follow the slice and not the requests: the next one is when the first
fiber that runs can have had its slice. Nearly all of a look is the
thread's sleep and wake-up, which this VM makes expensive: a timed wait
of 1 ms that nothing wakes costs 24 µs of CPU here, where reading another
thread's CPU clock costs 0.2 µs. So about 1% is left in the table above,
where a server has half a CPU: the watcher's half percent of one CPU.

With no heavy request, CPU per request with slices on against off, three
rounds each (each server alone on two CPUs):

| Page | Slices of 5 ms | Slices off |
|---|---|---|
| Hello | 46.8, 41.7, 43.6 µs | 42.5, 47.7, 40.5 µs |
| 1 ms of PHP | 1,090, 1,090, 1,085 µs | 1,117, 1,105, 1,088 µs |
| A wait of 2 ms | 83.2, 79.1, 75.8 µs | 86.5, 76.3, 83.6 µs |

The Laravel app above whose database calls block its thread (SQLite
sessions, debug mode, 8 connections on 2 threads), 8 rounds of 10 s in
alternating order:

5,258 answers in 10 s with slices against 5,325 without (-1.3%). The
first round with slices was cold (4,238 answers); the other seven have
5,404 against 5,283 (+2.3%). No difference that this machine can tell.

**The watcher without its looks.** The half percent above is paid on a
CPU, and where PHP threads outnumber the CPUs each look took a CPU that a
PHP thread was waiting for. A laptop (i7-8565U, 4 cores and 8 threads,
kernel tick 1 ms, the static binary, PHP 8.6), two servers side by side
with 4 PHP threads each on 2 cores, 64 connections, each pair in both
orders of the two seats (the seats of that test differ by 0.5 to 1.9% for
two identical servers, so one order alone says nothing): slices of 5 ms
cost a Laravel hello +1.6% CPU and a Symfony page +1.3%, with no fiber
asked to give way in 10 s of either (counted). Slices of 10 ms cost
nothing there and were the default for a night; that was making the cost
rarer and not removing it, and it doubled the tail beside a heavy request
(99th percentile 17 to 18 ms against 7 to 8), so it was not kept.

Kept: the watcher does not look, it is told. Each request thread has a
timer on its own CPU clock (`timer_create()`, with a signal that only the
watcher's thread gets and waits for in `sigtimedwait()`: no handler, and
no thread is interrupted), set as the loop switches to a fiber when it was
last set more than half a slice before (0.3 µs a call, two a slice at
most). The watcher sleeps until one ends, and from then until that thread
sets its timer again or sleeps it looks at that thread as before. A timer
on a CPU clock ends at a kernel tick, up to a tick late (a 5 ms timer
ended at 8 ms on the VM, whose tick is 4 ms): it is set a tick short where
that leaves three quarters of the slice, and a fiber that gave way and
goes on gets one a tick short in any case. Weighed and not built: a timer
on the clock or a timerfd (it ends for a thread that was kept off its CPU,
which is the case of more threads than CPUs again, and has to be disarmed
at every sleep), perf events (refused in containers), and a shorter CPU
timer on a coarse tick (it would end for every page of a millisecond).

The same laptop, the same two servers on 2 cores, slices on against off,
three rounds in each order, and how often the watcher woke in 10 s of
full load on a server alone:

| Page | CPU for a request | Requests a second | Wake-ups in 10 s |
|---|---|---|---|
| Symfony, a list of posts (0.48 ms) | +0.1% | -0.7% | 0 |
| Laravel, a list of 50 rows (3.2 ms) | +0.3% | -0.1% | about 12 |
| Laravel, one row (1.6 ms) | +0.7% | -0.7% | 0 |
| Laravel, hello (0.46 ms) | +1.3% | -1.3% | 0 |

The hello's rounds ranged from +0.7 to +5.1% in one order and -1.0 to
+0.9% in the other, with nothing woken for it: three rounds do not tell
that row from zero. With the servers on one CPU and 2 threads each, every
page was within 1% either way. The light page beside heavy requests, the
laptop, 32 connections for 8 s, the server on 2 CPUs with 2 PHP threads:

| | One heavy connection: answers, 99th percentile, slowest | Three heavy connections: answers, 90th, 99th percentile |
|---|---|---|
| Timers (kept) | 89,261 to 90,379, 7.9 to 8.0 ms, 13 to 15 ms | 14,312 to 14,973, 70 to 71 ms, 118 to 129 ms |
| A look every slice | 86,571 to 90,564, 7.5 to 8.4 ms, 25 to 27 ms | 13,282 to 16,091, 73 to 75 ms, 131 to 137 ms |
| Slices off | 51,879 to 52,616, 381 to 386 ms, 402 to 404 ms | 548 to 594, 601 to 698 ms, 701 to 802 ms |
| Go's `net/http` | 91,994 to 93,290, 4.6 to 5.0 ms, 8 to 13 ms | 12,750 to 12,776, 32 ms, 47 ms |

That two-server test also makes a request look twice as expensive as it
is, with slices or without: its servers run on CPUs that are the two
threads of the same cores (a Laravel hello 860 to 900 µs there, 458 µs for
the same binary and threads alone on its CPUs).

**What cannot be given back.** A slice is no second CPU: the heavy
request still has its thread's CPU, and the others get their turns in
between. One call of a C function is not divided (`password_hash()`, a
blocking driver), nor is the code inside the callback of one (`usort()`):
the blocking detector still reports those. And the code between two waits
no longer runs with no other request of its thread in between: code that
counted on that for a static or an object the requests share (check, then
write) can now be interleaved. `Cairo\keepTurn()`, state that is the
request's own, or `--time-slice 0` are the ways out. On a kernel with a
tick of 4 ms the first slice of a request can be up to 4 ms longer than
it is set. Beside several heavy requests at once Go's slowest answers are
still two to three times sooner (the table above): a fiber that had a
whole slice gets a whole one again, where a shorter one for it measured
40,000 answers against 8,700 in a prototype (candidate 79, not built). The 99th
percentile stays behind Go's: a request that arrives behind a heavy one
waits for the rest of a slice, where Go moves it to another thread. And a
slice ends only where PHP looks for an interrupt, of which code that the
JIT compiled has fewer: a loop whose traces hand over to one another in a
ring (it only calls small methods that were compiled before it) has none
but after its calls of internal functions, where no fiber gives way, so
such a request keeps its thread while it is in there. Beside a second of
that loop (`/builds` of the example, slices of 1 ms, one thread) 9 to 73
light requests were answered with the JIT's defaults and 330 to 350 with
the JIT off; a report over 2,000 rows, a callback for each row, a plain
loop and a JSON round trip gave way as often with the JIT as without it
(73 to 92 requests began beside 200 ms of each, either way). A fiber that
gave way in line as an internal function returns, where no call follows,
would end a slice in that loop too, and one that gave way before an
argument with the argument's slot made safe first (as `interrupt_throw.c`
does for an exception) would need no second ask there: candidate 78, not
built. And the interrupt comes in whatever fiber runs: a task that
`async()` starts runs at once, in the turn of the code that started it,
so where that turn's slice ends inside the new task it is the task that
gives way, and tasks need not begin in the order they were started (the
test of 300 sleeping tasks counted on that and failed in 1 request of 150
with slices of 1 ms; its route now notes the order they went to sleep
in).

## 54. A request that had a whole slice goes on with shorter ones

https://github.com/cairophp/cairo/pull/196

**Root cause first.** With every slice the same length, a request that
computes and the requests that wait share a thread turn by turn: the heavy
one has a slice, the others have their turn, which is short, and the heavy
one has the next slice. A light request needs two turns (it begins, and it
answers after its wait), and with more requests that compute than threads
each turn waits behind a slice of each of them. Three connections on a
page of 200 ms of PHP, 2 CPUs and 2 PHP threads, 32 connections on a page
that waits 2 ms: its 90th percentile was 91 to 104 ms with slices of 5 ms.

**The change.** A fiber that had a whole slice, gave way and goes on has a
quarter of a slice from then on until it waits (a millisecond at least):
it has shown that it computes. The first slice stays whole, so a request
that computes for less than a slice is switched no more often than before.
No timer tells of such a slice, which can be less than a tick of the
kernel's: the watcher goes on looking at a thread while a fiber that it
made give way waits to go on or has gone on, and looks again within a
short slice of asking.

**Options.** Every slice shorter (the default at 1 or 2 ms): switches the
ordinary requests of an app that compute for a few milliseconds, which
step 53 measured as a cost. Half, a quarter or a tenth of a slice for the
fiber that goes on, measured in the prototype with slices of 10 ms and
three heavy connections: 24,600, 40,100 and 48,700 answers of the light
page in 8 s, where every slice the same had 8,700. A quarter: a heavy
request waits behind the others for a whole slice at the most whatever its
own slice is, so it keeps a fifth of its thread at the least, where a
tenth leaves it a tenth for a fifth more answers.

**Measured** (a cloud VM with 4 CPUs, the server on 2 of them with 2 PHP
threads, PHP 8.6, 8 s, two rounds; the heavy page does a fixed amount of
work, about 200 ms alone):

| Three heavy connections | Light page, answers | p90 | p99 | One heavy request |
|---|---:|---:|---:|---:|
| Every slice 5 ms | 12,293 to 13,854 | 91 to 104 ms | 155 to 185 ms | 305 to 343 ms |
| Shorter after a whole one | 47,461 to 49,278 | 7.9 to 8.1 ms | 12.8 to 13.3 ms | 333 to 436 ms |
| Go's net/http | 9,548 to 9,928 | 40 to 41 ms | 60 to 63 ms | 346 to 366 ms |

| One heavy connection | Light page, answers | p90 | p99 | One heavy request |
|---|---:|---:|---:|---:|
| Every slice 5 ms | 59,336 to 65,318 | 5.7 to 7.1 ms | 14 to 24 ms | 208 to 224 ms |
| Shorter after a whole one | 63,414 to 68,432 | 5.2 to 6.1 ms | 10 to 13 ms | 212 to 219 ms |
| Go's net/http | 71,546 to 76,136 | 4.3 to 5.0 ms | 8 to 21 ms | 205 to 224 ms |

**A first version gained nothing**, and why: after it asked a fiber, the
watcher looked again a whole slice later. The fiber gave way, the thread's
light requests had their turn in well under a millisecond, the fiber went
on, and nobody looked at it before its shorter slice was long over (three
heavy connections: 18,159 answers, p90 61 ms). It looks again within a
short slice now.

**The same on a laptop** (kernel tick 1 ms, the server on 2 CPUs with 2
PHP threads, 8 s, two rounds; the heavy page is a fixed amount of work,
about 205 ms alone). Beside three heavy connections:

| | Light requests | p90 | p99 | Heavy requests done |
|---|---|---|---|---|
| Step 53 | 13,828 to 18,632 | 93 to 99 ms | 175 to 189 ms | 33 to 49 |
| This step | 50,015 to 50,840 | 7.3 to 7.5 ms | 10.2 to 10.9 ms | 52 to 59 |
| Go's net/http | 9,249 to 9,341 | 46 to 49 ms | 71 to 75 ms | 37 to 57 |

Beside one heavy connection nothing moves that the run can tell: 83,164
to 83,232 light requests and a p99 of 7.9 ms before, 83,606 and 5.8 ms
with it in the round that other work on the laptop left alone (Go: 88,998
to 90,429, p99 4.7 to 5.4 ms).

## 55. A slice that is over inside a callback ends when it has returned

https://github.com/cairophp/cairo/pull/197

**Root cause first.** A fiber gives way only where nothing but PHP code
that PHP code called is on its stack (step 53), so an ask that finds it
inside `__get()`, which PHP's C code calls, is refused. The refused ask
was dropped, and the watcher asked again a millisecond later, then after
2, 4 and 5 ms. A loop that reads its rows through `__get()`, as a model's
attributes are read, spends nearly all its time in there, so each ask
found it inside again as likely as not: with slices of 8 ms such a request
kept its thread for 20 to 90 ms at a time. The same was seen in CI on the
test of a shared object, where 280 of 311 asks in 300 ms were refused
inside `__get()`, 111 of them the thread's own ask after the call before.

**The change.** The core tells the two refusals apart
(`CAIRO_GIVES_WAY_AFTER_RETURN`: nothing is in the way but C code that
called the PHP code which runs), and there the thread asks itself again
at PHP's next place for an interrupt, up to 64 times in a row, until the
fiber is back in code that PHP code called. Where a fiber may give way is
unchanged.

From PHP 8.4. PHP 8.3 looks at the interrupt flag again as the interrupt
function returns, before an opcode has run (`zend_interrupt_helper` ends
in `ZEND_VM_ENTER()`; 8.4 goes on without that look), so each of the 64
asks came back at the same place and the slice was not ended: CI showed
it, 23 stretches of 9 ms where the test wants 2 ms. There the watcher asks
again every millisecond, which had stretches of 10 to 15 ms with slices of
8, against 14 to 24 ms with step 54 alone.

**Options.** The watcher asks again sooner (every millisecond, or every
250 µs): the slice still ends only when an ask happens to come between two
calls, and a long sort would wake the watcher all along. A hook where the
callback returns (an observer of function ends): PHP then observes every
call of every request. The thread asks itself again without a bound: code
that the JIT compiled can take the interrupt at one opcode again and
again (step 53), which the bound ends after 64.

**Measured** (the same VM and set-up; the heavy page reads 3 columns of
50 rows through `__get()` again and again, 43 ms alone, one connection;
two rounds):

| | Light page, answers in 8 s | p90 | p99 | One heavy request |
|---|---:|---:|---:|---:|
| Step 53 | 47,794 to 48,130 | 40 ms | 81 to 82 ms | 45 ms |
| With step 54 | 53,441 to 53,590 | 30 to 31 ms | 63 to 68 ms | 46 to 47 ms |
| With this too | 70,747 to 72,353 | 5.2 to 5.3 ms | 10.9 to 11.3 ms | 49 to 50 ms |

Three connections on that page, twice as long: 5,720 answers and a p90 of
110 ms with step 54 alone, 45,890 and 8.7 ms with this. What it costs
where the ask is carried and never taken: a `usort()` of 300,000 numbers
with a comparison in PHP took 247 to 284 ms without it and 256 to 326 ms
with it, five runs twice each, which is the noise of that VM.

**The same on a laptop** (as in step 54; the heavy page reads rows through
`__get()`, 44 ms alone). Beside one such connection, two rounds:

| | Light requests | p90 | p99 | Heavy requests done |
|---|---|---|---|---|
| Step 53 | 54,464 to 57,306 | 40 to 41 ms | 86 to 88 ms | 179 to 186 |
| Step 54 | 58,791 to 59,745 | 32 to 35 ms | 70 to 72 ms | 177 to 179 |
| This step | 55,926 to 62,989 | 6.2 to 7.0 ms | 10.7 to 11.9 ms | 92 to 115 |

Beside three: 2,338 light requests and a p99 of 294 ms with step 53, 4,925
and 204 ms with step 54, 45,156 and 52 ms with this. The heavy page pays
for it: it is done 35 to 50% fewer times, because it has its share of the
thread now where it had the thread.

**What both steps cost a server with no such request**, on that laptop:
the two steps against step 53, two servers side by side, both seat orders,
net of the seats (CPU of the server for each request, requests a second).

| Page | 4 threads on 2 cores | 1 thread for each CPU |
|---|---|---|
| Laravel hello | +0.6%, -0.6% | +0.7%, -0.8% |
| Laravel, one row | -0.1%, +0.1% | +0.3%, -0.4% |
| Symfony, a list | -1.3%, +1.2% | -0.4%, +0.4% |
| Laravel, a list | -0.6%, +0.2% | -0.6%, +1.9% |

The rounds differ by about 1.5% either way, so that is nothing: these
pages never have a whole slice, and the new code does not run for them.

## Tried and not kept

| Change | Result | Branch |
|---|---|---|
| PHP threads spin before waiting for an event | Worse (hello 21.9k → 19.2k): a spinning thread inside a Go callback holds a P that net/http needs | not kept |
| The socket poller wakes the PHP thread directly, skipping the fiber's goroutine | No difference: that goroutine wake runs on the same P and costs no thread switch | not kept |
| PHP threads wait for events in a C queue (inbox.c) instead of inside Go | No difference then: hello 49k either way, 76-80 µs CPU and 2.1 context switches per request. Done in step 19j together with the way of the answers, where it gains 8% | `experiment-c-inbox` |
| msgpack instead of the binary format | Not built: slower to decode in PHP without an extension | – |
| Pooled request buffers, and response headers written straight into the `ResponseWriter` | No difference in alternating runs (48-61k either way) | not kept |
| Fewer closures and `Context::current()` lookups per request in runtime.php | No difference (hello -0.8 %, json +2.8 %, 6 rounds): PHP is 16 % of hello's CPU on the cloud VM, and this was a small part of it | not kept |
| `Cairo\Pool` `processMax`: one connection limit for all threads (PDO MySQL and PostgreSQL) | First version -29 % on `/mysql-slow` under mixed load (moving a slot closed a connection on one thread and opened one on another, all the time). Reworked so only a thread above its fair share gives connections up: ties with per-thread pools (+1 %, 0 %, +1 %, -1 %). Per-thread pools with `max` = limit / threads already give the same cap | not kept |
| Merging identical upstream GETs in flight at once (`Cairo\Http\Client` option `coalesce`) | Upstream calls 89k → 355 under load, but only +1 % req/s and p99 -6 %. Dropped on 2026-11-19: only `Cairo\Http\Client` gets it (Guzzle and Laravel's `Http::` use curl), one request's call silently answering another can confuse, and the response cache already covers hot endpoints | `http-coalesce` (cairo#13, closed) |
| Isolated mode: each thread holds its running request and one more | Hello back to main (2,118 req/s) with the same p99, but the extra request waits behind a slow one | not kept (step 16) |
| Step 19i with the thread asleep on its own eventfd instead of inside Go | The waits were as fast, but a Go operation of one fiber took 46 µs against 33. Step 19j moved the sleep to C with the queues | not kept |
| Step 19j with the operations through the queue too | `Go::call` of one fiber 37.6 µs against 21.8; from 64 fibers 19% faster (1.95 µs). The single call decided | not kept |
| A wait of up to 1 ms on the thread itself before parking a fiber on its socket (step 6a), next to other requests | It cost 4 to 7% on `/mysql` once a socket wait was a wait of the thread (19l). Kept only in isolated mode, where the thread has nothing else to run | removed in 19l |
| The thread always sleeps in its epoll, also with no fiber on a socket | Not built: a wake-up there is a write and epoll's own wake-up, where the futex is one call, and routes that wait on no socket would pay it | – |
| Request and offload threads watch their inbox for 6 µs before they sleep on an `offload()` job | An empty job takes 19 µs, but a job of 50 µs takes 88 µs either way and pays 12 µs more CPU | not kept |
| The lists of the scheduler (step 19o) in `malloc` memory | Built first and replaced: outside `memory_limit` and `maxMemory()`, so timers left behind by waits that ended early could grow unseen | replaced in 19o |
| Pinning the fast level of the smallest operations (code and data layout) | Nothing to pin: the two levels are the machine's slow stretches (step 19), and layout moves these operations by about 1% | – |
| opcache's tracing JIT for the Laravel benchmark (`opcache.jit=tracing`, 128 MB buffer) | No difference in two alternating runs (373-383 and 360-369 without, 343-368 and 362-372 with): framework code is calls and hash lookups, which the JIT does not speed up | not kept |
| The access log's line with typed attributes (`LogAttrs`) | -2.1% ± 2.8% against the present code on the request of step 22 (8 rounds, 95% interval): the cost is slog formatting the line, not building its arguments | not kept (step 22) |
| The logger behind a 64 KiB buffer | -0.8% ± 4.1% in the same run, and it is the most a batched log could gain; log lines would come late and the last ones be lost in a crash | not built (step 22) |
| Request ids from a counter instead of `crypto/rand` | Not built: making an id is 0.26% of the request's CPU, and ids would become guessable | – |
| A reused timer and context for `timeout()` | Not built: the response cache's background refresh keeps the request's context after the request, so a pooled one could be read after its reuse | – |
| `Request::header()` through an index by lower-case name, built at the first lookup | Slower than the loop it replaces for the one lookup in an unusual spelling that most such requests make (664 ns against 327 ns). A direct lookup of the canonical spelling was kept instead | not kept (step 22) |
| Go's GC percent above 400 | 800: -0.3% ± 2.5%; 1600: 0.0% ± 3.1% on the request of step 22, for a larger heap | not kept (step 22) |
| `async()` and `await()` in C (candidate 41): a task's state, its `run()` and `await()` in C, and `async()` starting it on a fiber that waits for a job | A task that never waits 816 ns to 707, one that sleeps 0 1,963 to 1,721 (cloud VM, PHP 8.6, the fastest of 8 or more server starts each). The rest is the task's context: `Context::child()` is 160 to 174 ns, and its constructor called from C about 135. Only C writing the context's fields itself went further (569 ns), which is the constructor copied by hand into C. No page of the suite gets faster from any of it | not kept (2026-12-23) |
| Counting recycled requests per app in the core, for a server with several apps on a thread | Not built: a new public API for one caller. The Octane driver multiplies its limit by its apps (step 23) | – |
| Recycling threads less often for more requests per second | Nothing to gain: Laravel hello gives the same requests per second and CPU with a thread replaced every 500 requests and never | not kept (step 23) |
| The statics of an Octane app through closures bound to their classes instead of Reflection | No faster: 4.0 to 4.5 µs against 4.7 µs in a loop, and the cost inside the server is cold memory, not the call | not kept (step 23) |
| Taking an event of the inbox in the same turn as the sockets that are ready (first version of step 24) | Laravel's dashboard through Octane 5 to 8% slower (520 and 504 against 548): new requests begin ahead of the fibers that are ready to go on. Waking every ready socket in one call changes nothing by itself (542 against 548), but the blocking detector would blame the wrong fiber; one socket a turn, as before, is kept | not kept |
| For the fibers that one tick of the timers wakes: Go's clock begun again between fibers, or those fibers run before a new event (step 24) | A request that sleeps and then computes: 4 to 7% slower with either (1,012 and 1,043 against 1,087); a Laravel page that sleeps: no difference | not built |
| `Pool::with`: two PHP calls less when a connection is given back (candidate 25) | 1.35 → 1.23 µs inside the server, inside the noise of the probe; no change in requests per second | not kept |
| One clock read less in a call of the thread's loop (candidate 32) | Not built: 0.1% of a request with two queries, and Go and C would have to agree on one clock | – |
| Isolated mode: the thread watches its inbox for 30 µs instead of 6 before it sleeps (step 25) | Worse: a hello 81 to 101 µs of CPU, the spin takes the CPU that the hand-over needs | not kept |
| Classic mode: `$_SERVER` and `$_COOKIE` built in C instead of PHP (step 26) | Built and identical on 11 edge cases, but 3,413 against 3,400 req/s: about 2 µs of a request | not kept |
| Classic mode: a classic thread's fiber ends with its request instead of waiting for the next job (step 26) | -4.5%: the stack is unmapped either way when the PHP request ends; running on the thread's own stack is what removed it | not kept |
| Cairo's own async driver on libpq (variant B, step 27) | Same speed class as #78, but a second driver to maintain (notify, COPY, large objects still to write), and its cancel path stalled the thread for 1 s | not kept |
| Laravel on one app for a thread: worlds that are used again, with Octane's resets, instead of a new world for each request (step 29) | Slower once the thread warms its app before the requests (794 / 2,182 / 3,614 µs against 483 / 1,928 / 3,089), and a later request finds 16 of 28 kinds of state against 5 | not kept as the default |
| `Context::current()` as a C function under the same PHP method (step 30) | 12 ns against 13: the PHP call is the cost, not what it runs | a method in C on a parent class instead (6 ns) |
| The park of a channel written into `recv()` and `send()` in place of one method (step 30) | 1,072 ns a round trip against 1,067 | one method |
| A direct park without `try` and `finally`, and without the check that a scheduler runs (step 30) | 20 ns and 30 ns of a round trip | kept both: a waiter left behind is handed the next value, and a fiber that PHP destroys after its scheduler ended must get the error it got |
| The event of a finished Go operation written key by key instead of as a map that is encoded (step 31) | 64 fibers: -12 to -18% for each call. 2 to 16 fibers: +20 to +50%, and a wait of 300 ns in its place took most of that back: the result came sooner than the other thread stays awake | not kept |
| A task's context made without its constructor, from a blank one, its properties no longer `readonly` (step 31) | 30 to 40 ns of a task's 645, for a request's id that code could then write | not kept |
| Operations of Go found by a number that PHP holds instead of by name (step 31) | Not built: once the name is not copied, the lookup is one hash of a short string in a call of 388 ns or more | – |
| The watching goroutine handed its operation through its channel instead of a slot (step 32) | 0.6 µs more for a lone call: the channel's lock, which the watcher and the PHP thread fight over | a slot and one atomic flag |
| The watch with no limit on the operations under way (step 32) | 64 fibers 8 to 24% slower, and a server with every CPU busy and ten calls a request 12 to 24% fewer requests: one goroutine took the operations one by one where the woken ones take a stream of them together | none while four or more are under way |
| A goroutine watches only when the PHP thread had gone to sleep for the result before (step 32) | Two fibers 6.6 µs a call against 3.0 | not kept |
| A watch of 5 µs instead of 20 (step 32) | A lone call 19.3 µs: a watch that just misses leaves both sides asleep | 20 µs |
| After a catch the back-off is halved instead of begun again (step 32) | Ten calls in a row 2,155 req/s against 2,547 (main 1,556), for CPU on spaced calls that differed inside the noise (624 against 658 µs a request, main 663) | not kept |
| The PHP thread watches its inbox for 20 or 80 µs instead of 6, with no watching goroutine (candidate 48, step 32) | A lone call 42 to 29 and 24 µs, where the watching goroutine gives 3; the CPU of the look is the thread's own | not built |
| Operations that "never wait" called on the thread (candidate 45, step 32) | Not built: the four that were named can wait (a slow client's connection, the lock of the topics during a publication) | – |
| The memory of the last short event that a thread read, kept for the next one and known by the event's kind and length (first version of step 33's second change) | As fast as what was kept, and unsafe: a message that another allocator made with no room has the same kind and a length of zero, and would be written past its end | one static message for each mailbox, known by its address |
| Offsets with `unsafe` in the decoder of a native function's argument instead of `reflect` (step 36) | 61 ns against 62 to 66 for decode, run and encode of four floats: nothing to gain for the risk | `reflect` |
| The strings of a call's arguments sharing one copy of them instead of a copy each (step 36) | 766 ns against 720 for an order of 9 fields, for 5 allocations instead of 12 | not kept |
| The decoder's reader kept in a pool so that a pointer to it can be passed on (step 36) | 25 ns more for an empty call | the reader passed by value, the decoder returns its place |
| Answers lent to Go from 1 KiB instead of 2 (step 43) | 49,040 against 49,297 req/s at 1 KiB, 48,927 against 49,274 at 1.5 KiB: nothing, for a call into C to free each | 2 KiB |
| A first buffer of 4 KiB that doubles for a body without a length (step 44) | The chunked POST of 270 bytes 37,342 req/s against 39,270 with 8 KiB over six rounds: no gain, and one buffer more for a body of 4 to 8 KiB | 8 KiB |
| A first buffer of 8 KiB and then 64 KiB for a body without a length (step 44; kept at first, from a table of three runs a cell) | 9,466 req/s against 9,971 before for a chunked order of 12 KB, and 64 KiB of the budget for a body of 8 KiB and a byte | 8 KiB that doubles |
| 8, 32, then 64 KiB (step 44) | 10,044 against 10,331 req/s at 12 KB, 3,007 against 2,970 at 50 KB: inside the spread, for a rule of its own and up to four times what was sent held | 8 KiB that doubles |
| A pooled buffer of 64 KiB for a body without a length (step 44) | Not built: every request that waits for its body would still hold 64 KiB of the budget | – |
| A fixed 1,024 idle fibers for a thread (step 46) | The same speed as the list that grows and gives back; a thread then keeps every stack of its largest burst for good | grow, then give back |
| A floor of 0 or of 64 for the idle fibers (step 46) | About 3,000 req/s in a burst of 64 after a quiet time with every floor; 64 holds 25 MB of deep stacks at rest where 8 holds 3, and 0 saves those 3 for 21 more new fibers in that burst | 8 |
| PHP's heaps on huge pages as well (`USE_ZEND_ALLOC_HUGE_PAGES=1`), on top of step 48 | Laravel -0.9% and -0.7%, Symfony -0.3% and -0.2%, plain +0.2% and -0.3%, for 2 to 4 MiB a thread | not kept (step 48) |
| `zend.assertions=-1` as the server's default | One binary, the setting in `php.ini`, six pages: between 0.0% and +2.1%, inside the noise; these apps run almost no `assert()` | not kept |
| PHP built with Clang 20 (the tail-call VM) instead of gcc -O3, checked again on top of steps 48 to 52 | Laravel -1.4% and -0.4%, Symfony 0.0% and +2.7%, plain -1.4% and -0.5% (4 rounds): no gain | not kept |
| PHP built with Clang 20 and ThinLTO, checked again on top of steps 48 to 52 | 8 rounds: Laravel -1.8% and -1.5% with ranges that cross zero, Symfony -1.5% and +0.8%, plain -0.1% and -1.9%: under 2%, inside the noise | not kept |
| PHP built with gcc and LTO, checked again on top of steps 48 to 52 | Slower: Laravel +2.5% and +0.7%, Symfony +0.8% and +5.6%, plain -0.4% and +1.8% | not kept |
| The cycle collector off (`zend.enable_gc=0`), checked again on top of steps 48 to 52 | Between -1.1% and +1.2% on six pages: no gain | not kept |
| Bigger JIT limits (trace and buffer sizes), checked again on top of steps 48 to 52 | Between -1.1% and -0.1% on six pages, ranges cross zero: no gain | not kept |
| The JIT off, checked again on top of steps 48 to 52 | A loss now: Symfony hello +24.5% CPU and posts +7.4%, plain +3.1% and +6.8%, Laravel hello +7.1% (the Laravel row -2.5%). The JIT stays on | not kept |
| Each PHP thread pinned to one CPU of the server's (`CAIRO_PIN_THREADS=1`, a patch for measuring only), on top of steps 48 to 52 | On the laptop (i7-8565U, static binary), 4 threads on 2 cores, 64 connections, 6 rounds, CPU per request: Laravel hello +0.7%, Laravel row -0.3%, Symfony hello -4.6%, Symfony posts -0.0%, plain hello -0.3%, plain row +0.8%. A gain on the Symfony hello alone, inside the noise elsewhere | measurement only |
| A static binary on glibc (`Dockerfile.gnu`) instead of musl, on top of steps 48 to 52 | On the laptop, 6 rounds, CPU per request: Laravel hello +0.1%, Laravel row +1.0%, Symfony hello -3.2%, Symfony posts +0.1%, plain hello +0.3%, plain row -0.8%; the Symfony page with a query had 2.1% fewer requests per second | measurement only |
| The binary's own code on huge pages | On the laptop no page of the static binary's code was a huge page (`FilePmdMapped` 0 in every run); nothing to measure without a change | not built |
| The watcher of the time slices as a goroutine with a timer (step 53) | Two servers side by side on one CPU: a Laravel request +1.9%, +5.9% and +6.0% CPU with slices on, and +2.9%, +4.2%, +6.1% with CPU time counted in the goroutine. The timer keeps Go's monitor thread awake: 7 thread switches for each look. A thread in C: +1.6%, +0.8%, +1.4%, ranges across zero | not kept |
| A time slice counted by the clock instead of the thread's CPU time (step 53) | With the watcher in C, two servers on one CPU: a Laravel request +2.5%, +1.3% and +1.6% CPU against CPU time, no round below zero. A thread that waits for its CPU is asked to give way for nothing (43% of the requests in that setup). Beside a heavy request the page was answered as often either way (81,651 times against 80,490, six rounds, the ranges on one another) | not kept |
| A time slice counted by the clock for a fiber that computed three quarters of it (step 53) | The cost of CPU time (+0.2%, +0.9%, +1.6% CPU for a Laravel request, 8 rounds) and beside a heavy request the same answers (80,992 against 80,490 for CPU time, six rounds): a rule more for nothing that was measured | not kept |
| A slice's end that is taken more than 1 ms after it was asked is skipped, because the thread sat in one call of a C function meanwhile (step 53) | The Laravel app with blocking database calls: 3.2% behind slices off with it, 2.9% without, the same inside the noise | not kept |
| The thread asks for the next interrupt itself wherever its fiber can give way a few opcodes on (step 53) | Before an argument, code that the JIT compiled took that interrupt at the same opcode again before the opcode had run: a Laravel request went round in its container until its deadline of 30 s, in about one of three runs of one test at slices of 1 ms. Kept: the thread asks only as an internal function returns, the watcher before an argument | not kept |
| The watcher alone asks a fiber again that can give way a few opcodes on, also after a call of an internal function (step 53) | Beside a heavy request whose time is `md5()`, four rounds: the page was answered 75,126 to 76,847 times against 83,148 to 84,810, with a 90th percentile of 7.8 to 11.0 ms against 3.7 to 3.9 and a 99th of 76 to 92 ms against 8.1 to 9.2. The watcher's second ask comes a slice later, and lands after a call again | not kept |
| The watcher of the time slices looks at the PHP threads once a slice, from a thread in C (step 53) | Where PHP threads outnumber the CPUs each look takes a CPU from one: a laptop, 4 PHP threads on 2 cores, both orders of the seats, a Laravel hello +1.6% CPU and a Symfony page +1.3% with no fiber asked | timers on the threads' CPU clocks, the watcher sleeps until one ends |
| Slices of 10 ms by default, to halve those looks (step 53) | Nothing to measure in cost on the same laptop, but the cause stays, and beside a heavy request the 99th percentile is 17 to 18 ms against 7 to 8 | not kept: 5 ms, and the looks removed |
| The request's goroutine runs PHP on its own Go thread, with no hand-over to a PHP thread (a harness of its own beside Cairo's way, 2026-12-15) | Cloud VM, the server on 2 CPUs: a hello 31.4 to 21.7 µs of CPU; nothing with each server on one CPU (the gain is the wake-up across CPUs), and nothing that can be measured on a page of 1 or 3 ms of PHP. PHP has no interface to move its state between threads: with it moved by hand the autoloader found no class on another thread and the first `preg_match()` ended the process. With an app for each Go thread instead, Go chooses how many copies there are (66 for 64 connections) and a fiber that waits must come back to its thread, which is the hand-over again | not built |

## Where the time goes now

On hello at 64 connections, with 4 PHP threads on the cloud VM, Cairo spends
37.7 µs of CPU per request after step 19 (51.5 µs before it). PHP takes 5.4 µs
of that (Cairo's runtime: Request, Context, the response) and Cairo's C 1.4
µs, sampled with perf. The rest is Go's HTTP server and the kernel under it:
reading the request, writing the response and waking threads. So the HTTP
server is the next place to look, not the scheduler.

Before step 19, on the laptop with one PHP thread, hello cost about 65 µs:
about 17 µs in PHP and about 48 µs in Go, of which plain net/http is about
25 µs. Swoole spends about 33 µs in total: its HTTP server is C on the same
thread as PHP.

## 56. A route that Go or Rust answers, with no PHP

https://github.com/cairophp/cairo/pull/199

**Why.** A native function (steps 37 and 38) makes the work of a route
cheap, but the request still pays for a PHP thread and, in a framework
app, for the framework around the controller: on this laptop Laravel's two
chirps routes cost 955 µs of CPU a request with their queries moved into a
Go function that the controller calls. A route whose answer needs nothing
of PHP can leave PHP out.

**The change.** A handler compiled into the binary answers the route on
Go's HTTP server: a plain `net/http` handler registered with
`cairo.Route()`, or a Rust function on the `http` crate's types
(`route` in `cairo::module!`). `server.php` names it with its language,
`new GoRoute('chirps.feed')` or `new RustRoute('chirps.show')`, and the
server checks the name and the language against the binary before it
listens. Cairo's middleware, metrics, traces, timeout and `compress()`
run around it; no PHP thread is taken. A Laravel app declares such routes
in `routes/cairo.php` and a Symfony app in `config/cairo.php`.

**Options.** A PHP closure that calls the native function (what could be
written before): the request still crosses to a PHP thread and back, and
nothing says which language answers. One class for both languages
(`NativeRoute`): a reader of `server.php` cannot tell Go from Rust, and
the server could not refuse a name of the other language. A Rust route
that streams its body: the request crosses to the library in one piece,
so the server reads the body first, within what it holds of bodies for
PHP.

**Measured** (the laptop, the chirps API of the Laravel benchmark app,
MySQL on the same machine, each server alone on one CPU, k6 with 64
clients in a closed loop for 20 s after 400 warm-up requests, CPU of the
server process for a request; the mix is the benchmark's own, of the feed
and one chirp; Cairo in fiber mode through the Octane driver, 4 workers
with 8 requests in flight each; two to three rounds, the clean ones only,
because the laptop was not idle):

| | Mix | Feed | One chirp |
|---|---:|---:|---:|
| Laravel on Cairo, Eloquent (through Octane) | about 7,800 µs | | |
| Laravel Go 0.1.1 | 559 to 560 µs | 625 µs | 263 µs |
| Laravel Rust 0.1.0 | 461 to 492 µs | 502 µs | 261 µs |
| Rust routes beside Laravel on Cairo | 326 to 335 µs | 361 µs | 153 µs |
| Go routes beside Laravel on Cairo | 288 to 353 µs | 332 µs | 128 µs |

The twelve test requests give the same JSON, status and headers as
Laravel's own routes. Requests a second are left out for the two native
rows: MySQL was at its limit there (94 to 116% of its core in the mix,
with the server at 74 to 84% of its own), so they are MySQL's number.
Two things favour the native rows and are not the route's doing: they
send each query as text in one round trip where Laravel's PDO prepares
and executes, and these two routes need no middleware of Laravel's. The
Rust rows cost MySQL more for a request than Go's (318 against 229 µs for
one chirp), which was not looked into, and the Rust server held 290 MiB
against 160 MiB.

## 57. A new world costs what its requests change

[cairophp/cairo#228](https://github.com/cairophp/cairo/pull/228)

**Why.** A Laravel request in a world cost 25.6% more CPU than the same
app with no worlds on Laravel hello, and 13.1% more on a page that reads
a row (v0.18.0, laravel 0.5.0, cloud VM). A booted Laravel app has 1,851
statics and kept properties, and a world that does not run kept a value
for every one of them: each new world, one for each request, copied all
of them in as declared values and freed all of them again, where a
request changes a few dozen.

**The change.** A world that does not run keeps only the values that are
not the declared ones, each with the number of its slot. A value is the
declared one when its type, its extra bits and all 8 bytes of it are the
same. A new world starts with nothing. A switch still looks at every slot.

**Options.** Keep every value (before). The prototype of 10 December did
the same as this one but compared 32 of the 64 bits of a value, so an int
that differs only above them was lost; it was judged then by rotated
runs, which could not see a gain under 10%, and not kept. One world for
every request is a bound (-9.3% hello, -6.7% row), not an option: it
gives up the isolation.

**Measured.** Two servers at the same time on one CPU, as in step 48,
8 rounds, CPU per request with a 95% interval, this change against the
same commit without it:

| Machine | Laravel hello | Laravel, a page with a query | Symfony, plain PHP |
|---|---|---|---|
| Laptop (i7-8565U), static release builds | +0.6% [-1.9 .. +3.1] | users -1.2% [-1.9 .. -0.5] | -0.2 to +0.4% |
| Cloud VM (Xeon 2.3 GHz, 4 vCPU), native builds | -6.2% [-9.8 .. -3.5], +7.3% req/s | one chirp -1.5% [-3.5 .. +0.2] | not run |

The two machines differ by about three times on Laravel hello, and the
cloud's number held when it was run again with the final code; why the
machines differ is not known. The
laptop's hello duel was its noisiest (two rounds of eight at +4% and
+6%, about -0.9% without them).

On one thread, a new world with 30 values changed, made, run and freed
(cloud VM, pinned, 3 rounds):

| Statics | Before | After |
|---:|---:|---:|
| 300 | 2.9 µs | 2.6 µs |
| 1,000 | 6.7 µs | 4.8 µs |
| 3,000 | 15 µs | 11 µs |
| 3,000, 300 changed | 27 µs | 24 µs |

Entering and leaving a world that is used again costs the same.

## 58. The framework's services that a warm request made stay

[cairophp/laravel#34](https://github.com/cairophp/laravel/pull/34)

**Why.** A trace of one Laravel hello in a world made 27 container builds
and 4,069 calls, against 21 builds and 3,609 calls with no worlds: after
the warm requests, `Warm::requests()` forgot every instance they made, so
the response factory, the redirector, the route dispatchers, the
maintenance mode manager, the exception handler and the Blade compiler
were built again for every request.

**The change.** Those seven stay, by a list, each only where it is the
framework's own class and reaches nothing the warm requests made but the
framework's own objects. With them the PHP work of a request in a world
is that of the same app with no worlds (3,649 calls against 3,609).

**Options.** A rule instead of a list (every service of the framework's
whose objects do not reach the warm request): it kept Vite, whose list of
assets to preload is one page's. Keep nothing (before).

**Measured** (duels as in step 57, this change against cairophp/laravel
d90b148, on the same binary):

| Machine | Laravel hello | Laravel, a page with a query | Symfony, plain PHP |
|---|---|---|---|
| Laptop | -1.3% [-2.4 .. -0.2] | users -1.4% [-3.0 .. +0.3] | 0 |
| Cloud VM, no warm paths | -4.9% [-7.6 .. -0.9], +5.2% req/s | one chirp -1.1% [-3.2 .. +1.7] | not run |
| Cloud VM, warm paths `/api/hello` and `/api/v1/chirps/1` | -4.0% [-6.5 .. -1.4] | one chirp -0.5% [-2.3 .. +2.6] | not run |

Steps 57 and 58 together against v0.18.0's way (main 6fb60f7 and
laravel d90b148), on the laptop: Laravel hello -2.3% [-3.4 .. -1.3],
+3.1% req/s, 4.5 MB less memory; users -1.8% [-3.1 .. -0.5], +2.0%
req/s; Symfony and plain PHP unchanged. The change in cairophp/laravel
that forgets the warm requests' visitor, which this one is stacked on,
measured nothing on any page.

## 59. A build with PHP extensions compiles the extensions and links

https://github.com/cairophp/cairo/pull/224,
https://github.com/cairophp/cairo/pull/225 and
https://github.com/cairophp/cli/pull/11

**Why.** The static binary loads no extension (musl's static programs have
no `dlopen`), so an app that needed one more had Cairo built again from
its source with `Dockerfile.static` (`EXTRA_EXTENSIONS`,
`PECL_EXTENSIONS`). The extensions' arguments came before the one step that
built the C libraries and PHP, so a change in the list threw Docker's cache
away, and `configure` with another extension changes `php_config.h`, which
every file of PHP includes: each build compiled the libraries, all of PHP
and Cairo again, 11 to 12 minutes on GitHub's runner, for extensions that
compile in seconds.

**The change.** The C libraries are a step of their own, before the
extensions' arguments (#224): a new list builds PHP and Cairo again, and
not the libraries. And the builder image, which has the libraries, PHP as
a static library and Go's caches from a build of its own, compiles an
app's extensions into a new binary (#225): each extension is built as PHP
builds one of its own (phpize, configure, make) against the builder's PHP,
with its `COMPILE_DL_` taken out, and linked whole after a check that no
symbol is defined twice; the core adds the extensions' module entries
through PHP's `php_register_internal_extensions_func`. No file of PHP and
no Go package is compiled again: Go links. The sources come from
`cairo.lock`, fetched and checked in one step and compiled in another with
no network. The cairo CLI writes the pins (`cairo ext add`) and runs that
build (`cairo build`).

**Options.** PHP's build tree and ccache kept in an image: `configure`
still runs and PHP links again, and the tree of each PHP and architecture
is gigabytes. Only the libraries' own step (#224, kept for
`Dockerfile.static`): a build is still PHP and Cairo, 7 to 8 minutes.
Extensions as shared objects: the static binary cannot load them, which is
what being static means; the glibc binary and the Debian image load them,
and stay as they are.

**Measured** (CI, GitHub's runners with 4 CPUs). Before: CI's
`static-extensions` job, `Dockerfile.static` with APCu and shmop (amd64,
musl, PHP 8.5.13), nothing cached, in two runs of the same day:

| | Run 1 | Run 2 |
|---|---:|---:|
| The whole build | 10.7 min | 12.3 min |
| of which the C libraries | 4.1 min | 4.7 min |
| of which PHP | 5.3 min | 6.2 min |
| of which Cairo (Go) | 1.1 min | 1.2 min |
| With the libraries cached (#224), from the steps above | 6.7 min | 7.7 min |

After: the `static` job's build of `test/testdata/ext` with the builder of
the same PHP, libc and architecture, the image already there: shmop (PHP's
own), PECL's mailparse, phpredis 6.4.0RC3 from PIE and a folder's
extension. The time is the whole `docker build`: the sources fetched and
checked in one step (5 to 7 s), then compiled, linked and checked with no
network:

| PHP | amd64, musl | arm64, musl | amd64, glibc | arm64, glibc |
|---|---:|---:|---:|---:|
| 8.3.37 | 40.3 s | 32.8 s | 27.8 s | 23.8 s |
| 8.4.28 | 34.2 s | 24.9 s | 26.1 s | 22.3 s |
| 8.5.13 | 33.6 s | 30.8 s | 25.5 s | 24.3 s |
| 8.6.0 | 43.2 s | 34.6 s | 24.4 s | 25.7 s |

On amd64 with musl and PHP 8.5.13, the static binary with four extensions
took 34 s where one with two extensions took 11 to 12 minutes. The
extensions themselves compile in 12 to 16 s (phpredis is about half of
it); the rest is the link and its checks (`php -m`, `php --ri` and a
server on 4 threads), 3 to 4 s for glibc and 10 to 20 s for musl, whose
binary links every library in.

What a build with the builder does not count: the builder image, which
`cairo build` pulls the first time for a version of Cairo and of PHP
(about 950 MB compressed for 0.17 with PHP 8.6), and the Docker step that
copies the pins and the app's extension folders, which took no measurable
time. A build after a change of the list takes the same time again: every
source is fetched and compiled for each build, so nothing of an older
build can end up in the binary.

## 60. Cairo's code on huge pages

[cairophp/cairo#232](https://github.com/cairophp/cairo/pull/232)

**Why.** v0.18.0 took 2.1% more CPU than v0.17.0 on Laravel hello on the
laptop, and the commit that cost it added tens of nanoseconds of work to a
request: what it changed was where the code is. The CPU's counters showed
why that costs so much: 8 to 9% of a Laravel request's user cycles waited
for the addresses of the binary's own code, which a request runs through
on 280 to 575 pages of 4 KiB, where the i7-8565U keeps the addresses of
128, and padding the code by 8.8 KB cost the same 2.3%.

**The change.** As `cairo serve` starts, before Go starts a thread, a
constructor in C copies the code that requests run, the binary's and
`libphp.so`'s where PHP is a library of its own, into anonymous memory
that the kernel puts on pages of 2 MiB, and puts the copy in the code's
place (`mremap()`). Not for `cairo php`, nor with `--huge-pages=false` or
`CAIRO_HUGE_PAGES=off`, nor where the kernel maps the file's code on huge
pages already. Whatever fails, the code is where it was, as it was or as
an exact copy of it.

**Options.** `MADV_COLLAPSE` of the file's own code, which costs no
memory: the kernel refuses it (EINVAL) unless it was built with
`CONFIG_READ_ONLY_THP_FOR_FS`, which neither kernel measured was. The same
copy made from Go once the server runs: Go's threads would run code that
is gone for a moment. Leave it to the kernel: one whose cache holds large
folios maps a binary that was just written on huge pages (the cloud VM's
6.18 on ext4), but not the same file once its cache was dropped, and the
laptop's never did. Build flags that keep the code's layout stable
(aligned functions): they keep a change from costing what a move costs,
and leave the stalls as they are.

**Measured.** Two servers at the same time on one CPU, as in step 48,
8 rounds, CPU per request with a 95% interval, this change against the
same commit without it, both at the default settings (opcache's memory on
huge pages on both sides):

| Machine | Laravel hello | Laravel, a page with a query | Symfony hello | Symfony posts | Plain hello | Plain, a query |
|---|---|---|---|---|---|---|
| Laptop (i7-8565U), static release builds | -3.6% [-6.0 .. -1.1], +4.1% req/s | users -2.4% [-3.9 .. -0.9] | -3.1% [-4.0 .. -2.3] | -2.5% [-3.1 .. -1.9] | -1.3% [-1.9 .. -0.8] | -2.3% [-2.6 .. -2.1] |
| Cloud VM (Xeon 2.3 GHz), native builds (PHP in `libphp.so`, moved too), file caches dropped | -1.5% [-3.3 .. +1.3], +1.5% req/s | one chirp -1.3% [-3.2 .. +0.7] | -2.3% [-5.8 .. +0.9], +1.9% req/s | not run | -1.7% [-2.5 .. -0.8] | not run |

On the laptop the moved code was 28 MiB, all of it on huge pages in every
round, and each server had 26 to 29 MB more anonymous memory and 9 to 12
MB more RSS (the file's pages that it ran its code from were counted in
its RSS before). A start from files whose cache was dropped took the same
time (medians of 10: Laravel 543 ms before, 540 after; plain PHP 194.5 ms
and 196). With `CAIRO_HUGE_PAGES=off` on both sides the change costs
nothing: Laravel hello -0.4% [-1.0 .. +0.2] (6 rounds).

On the cloud VM a binary that was just built had its code on huge pages of
its file already (the kernel's own), and the same duel then measured no
clear difference: the server leaves such code where it is. The numbers above are
from servers whose binaries' caches were dropped first, which is what a
binary that was installed some time ago looks like.

## 61. A time slice ends in a loop that the JIT compiled in pieces

[cairophp/cairo#261](https://github.com/cairophp/cairo/pull/261)

**Why.** Step 55 left one kind of request that a time slice could not
end: a loop that the JIT compiled as traces which hand over to one another
in a ring (a loop that calls methods which were compiled before it). PHP
takes the end of a slice at a jump, as a function begins and after a call,
and such a ring has none of the first two. Its one place is where a
function of PHP's own returns, and there no fiber gave way: the answer
was to ask for the interrupt again, which PHP then took at the same place.
A request in such a loop kept its thread until the loop was done, and
every request that had begun on that thread waited for it.

**The change.** From PHP 8.4 the interrupt after an internal function is
taken inside the opcode of the call, by the interpreter and by compiled
code alike, with the function's frame still the last one. That is the
stack of a fiber whose function waited, which PHP and its collector know
how to leave and come back to. The fiber gives way there, unless the code
goes on to make another call at once: two calls in a row count on nothing
running between them, and that rule stays as it is before PHP 8.4.

**Options.** Give way after every internal function, also where a call
follows: no gain that was measured, and it gives up the rule above. Give
way before an opcode that stores an argument as well, with the slot made
safe for the collector first: measured only where the JIT leaves compiled
code at its first step (`opcache.jit_hot_side_exit=0`: a 99th percentile
of 15 ms to 9), and it writes into a frame that PHP is in the middle of
filling, so it is left out. Have the watcher ask more often: the interrupt
is taken at the same place however often it is asked for.

**Measured.** Cloud VM (Xeon 2.1 GHz), native builds on PHP 8.6 with the
JIT's defaults, 2 PHP threads on 2 CPUs: 8 connections on the light page of
`examples/timeslice` (`/quick`) for 6 s, beside 2 connections that ask for
500 ms of the loop one request after another (`/builds?ms=500`), 3 rounds:

| | Light page, 99th percentile | Light requests answered in 6 s | Heavy requests done in 7 s |
|---|---|---|---|
| Before | 1,003 to 1,365 ms | 73 to 5,021 | 23 to 26 |
| After | 9.1 to 9.7 ms | 11,071 to 11,951 | 27 to 28 |

Beside requests that gave way before, nothing changed: the light page's
median and 90th percentile beside `/compute`, `/work` and `/stretches`
were the same within 0.3 ms in each of 2 rounds. A loop of such traces
that calls no function of PHP's own still has no place to give way at.

On the laptop (i7-8565U), static musl binaries on PHP 8.6.1, the branch
below this change against this one, one server at a time on one core (both
of its hardware threads) with 2 PHP threads, the same two loads, 5 rounds
with each binary once a round, medians and ranges:

| | Light page, 99th percentile | Light page, median | Light requests answered a second | Heavy requests done in 7 s |
|---|---|---|---|---|
| Before | 1,360 ms (983 to 1,460) | 1.36 ms (1.29 to 1.75) | 1,836 (469 to 3,737) | 21 (16 to 25) |
| After | 7.0 ms (6.95 to 7.08) | 3.03 ms (2.80 to 3.28) | 2,459 (2,343 to 2,653) | 27 (26 to 27) |

The 90th percentile was 672 ms and is 4.9. The median is longer: a light
request now shares its thread with a heavy one in slices, where it was
either answered at once or waited for a whole heavy request.

## 62. PostgreSQL keeps a connection's statements prepared

[cairophp/cairo#262](https://github.com/cairophp/cairo/pull/262)

**Why.** Step 27 made a PDO pgsql statement one round trip. The server
still parsed and planned the same SQL again for every request: on a page
whose PHP is small, that is most of what its database does for it, and the
time of each query is what a connection of the page waits for.

**The change.** A connection made with the option
`'cairo.keep_statements' => true` has the server prepare a statement at its
fifth use, once, and Cairo runs it by name from then on, still in one
round trip. It is done where pdo_pgsql calls libpq (`PQexecParams()`), so
pdo_pgsql and the app's code are as they were. A kept name is used only
outside a transaction, where the two refusals that a prepared statement
alone can get (the server no longer has it; a migration changed the
columns of its result) come before the statement has run, and it is then
run again as it came. 256 statements a connection, and a name holds random
bits of its connection.

**Options.** On for every connection: it gains nothing behind a pooler in
transaction mode that does not know prepared statements, and costs round
trips there until the connection gives up, so the connection asks. Keep
PHP's own prepared statements (`PDOStatement`) alive across requests: a
statement object belongs to the code that made it, and one that is freed
at the wrong moment waits for the server from wherever its last reference
went. An API of its own for a kept statement: every query builder and ORM
would have to call it. A package for Laravel alone: Symfony and plain PDO
would have none.

**Measured.** Cloud VM (Xeon 2.1 GHz), native builds on PHP 8.6, the
server on one CPU with 2 PHP threads, PostgreSQL 16 on another, 16
connections for 6 s, 4 rounds, each connection of a `Cairo\Pool`:

| Page | Without the option | With it |
|---|---|---|
| Two lookups by key | 4,600 to 5,400 req/s, median 2.7 to 3.2 ms | 6,700 to 9,400 req/s, median 1.5 to 2.2 ms |
| One join with a count | 4,200 to 4,400 req/s, median 3.3 to 3.4 ms | 7,200 to 8,200 req/s, median 1.8 to 2.0 ms |

A connection that does not ask measured as before the change (4,800 to
5,200 and 4,200 req/s). On a Laravel page of two queries (one of them with
its values in the text, which is never kept) nothing was measured either
way on this machine: the page's own PHP is 1.7 to 2 ms of CPU, and the
gain is the database's.

On the laptop (i7-8565U), static musl binaries on PHP 8.6.1, one server at
a time on one core (both of its hardware threads) with 2 PHP threads and a
`Cairo\Pool` of 8, PostgreSQL 16 on the other cores, 16 connections for
10 s, 5 rounds with each variant once a round. Medians without and with the
option, and the change round by round as its median and range:

| Page | Requests a second | CPU for a request |
|---|---|---|
| Two lookups by key | 9,090 and 10,656, +17.2% (+14.7 to +20.3) | 195.8 µs and 176.3, -10.0% (-10.7 to -8.7) |
| One join with a count | 10,833 and 14,140, +30.5% (+29.4 to +40.2) | 156.9 µs and 133.2, -15.1% (-17.7 to -14.3) |

The join's median fell by 24% and its 99th percentile stayed (-0.9%, -17.0
to +5.2). The lookups' median fell from 1.67 ms to 1.35, and their 99th
percentile rose from 4.01 ms to 4.82 (+20.2%, +19.0 to +23.9, in every
round): at that load the server used 1.88 of its 2 hardware threads with
the option and 1.78 without. With each connection pausing 0 to 8 ms
between its requests (the server at 0.95 and 0.99 of the 2), the 99th
percentile was 6.28 ms without and 5.37 with (-14.5%, -32.2 to +1.2), the
90th 2.02 ms and 1.58, at 3,089 and 3,208 requests a second. A connection
that does not ask measured as the branch below this change (+0.5%, -1.9 to
+2.2, and -0.5%, -6.8 to +2.3).

## 63. `Cairo\Net` costs less for each connection and each byte

[cairophp/cairo#263](https://github.com/cairophp/cairo/pull/263)

**Why.** A `Cairo\Net` connection was given 64 KiB to read ahead into when
it was made. Memory of that size is 14 µs to allocate and wipe, and most
connections are made for one exchange. And what a connection or a datagram
socket wrote and read crossed between PHP and Go as base64 text: encoded on
one side, decoded on the other, a third larger on the way.

**The change.** A connection reads ahead into 4 KiB, the default of Go's
`bufio`, which is what `readLine()` needs; a read of that many bytes or
more goes around the buffer into its own memory, as it did. The bytes cross
as they are: the format of an operation's arguments and of its result has
a binary-safe string both ways.

**Options.** A pool of 64 KiB readers, given back when a connection
closes: as fast as the small buffer (282 to 310 µs against 280 to 306 for
the line below), with a reader that must never be given back while a read
is under way on it. A reader made at the first `readLine()`: one more
state of a connection, for the time of a 4 KiB allocation. The small
buffer has neither.

**Measured.** Cloud VM (Xeon 2.1 GHz), native builds on PHP 8.6, the
server on two CPUs with 2 PHP threads, an echo server on another, 16
connections for 6 s, 5 rounds. Each request dials, writes once, reads once
and closes. CPU for a request, median and range:

| Exchange | Before | Bytes as they are | And the 4 KiB buffer |
|---|---|---|---|
| A line of 20 bytes | 371 µs (340 to 408) | 352 (338 to 400) | 310 (291 to 336) |
| 4 KiB each way | 379 µs (363 to 439) | 375 (331 to 390) | 303 (274 to 346) |
| 256 KiB each way | 2,566 µs (2,448 to 2,686) | 1,301 (1,237 to 1,367) | 1,282 (1,212 to 1,300) |

Requests a second, the medians before and after: 4,840 and 5,730, 4,870
and 6,040, 740 and 1,460. A line of 64 KiB, which is read through the
buffer a byte at a time, and twenty short lines on one connection measured
the same with either buffer (means of 1,314 µs with 64 KiB and 1,376 with
4 KiB, each within the other's range; 1,313 and 1,294).

On the laptop (i7-8565U), static musl binaries on PHP 8.6.1, the branch
below this change against this one, one server at a time on one core (both
of its hardware threads) with 2 PHP threads, an echo server on the other
cores, 16 connections for 10 s, 5 rounds with each binary once a round.
Medians before and after, and the change round by round as its median and
range:

| Exchange | Requests a second | CPU for a request |
|---|---|---|
| A line of 20 bytes | 5,348 and 5,534, +3.5% (+2.1 to +4.2) | 360.5 µs and 349.2, -3.1% (-3.8 to -2.5) |
| 4 KiB each way | 4,669 and 5,238, +12.2% (+11.2 to +14.3) | 412 µs and 368.5, -10.6% (-11.5 to -10.1) |
| 256 KiB each way | 704 and 1,362, +93.5% (+85.9 to +99.1) | 2,813 µs and 1,443, -48.7% (-50.1 to -46.9) |

The 99th percentile: +1.2% (-5.3 to +1.9) for the line, -10.7% for 4 KiB,
and 40.0 ms to 20.7 for 256 KiB.

## 64. Isolated mode: many threads, a few of them running

[cairophp/cairo#264](https://github.com/cairophp/cairo/pull/264)

**Why.** A thread of isolated mode has one request, so an app whose
requests wait wants many threads. When its requests do not wait, every one
of those threads computes at once: a thread that answers takes the next
request itself, all stay runnable, and the system shares the CPUs among
them in turns. A request paused halfway waits for the other threads'
turns. 100 threads on 2 CPUs answered a page that only computes 27,400
times a second with a 99th percentile of 74 ms, where 2 threads answer it
44,100 times with 12 ms.

**The change.** `$app->maxRunning(n)` (`limits.max_running`), off unless it
is set. A request is given to a free thread only while fewer than `n`
threads run one, and to the thread that was free last. A thread that
sleeps with its request does not count: it says so before it sleeps, hands
the requests that now have room to their threads, and counts again when it
wakes, at once. While more than `n` run (threads woke), a thread whose
request is over does not take the next one, which is how the number comes
back down.

**Options.** On by itself whenever there are more threads than CPUs: a
call that waits where Cairo does not see it keeps its place, and the last
row below is slower with it, so no app gets it unasked. A thread that
wakes waits for a place too: a request in the middle of its work would
wait with what it holds (a transaction, a lock) for requests that have not
begun. Fewer threads (the 8 of the table): the requests that wait then
wait for a thread.

**Measured.** Cloud VM (Xeon 2.1 GHz), native build on PHP 8.6, the server
on 2 CPUs, 200 connections for 5 s, 2 or 3 rounds:

| Requests | 8 threads | 100 threads | 100, 2 running | 100, 4 running |
|---|---|---|---|---|
| Only compute (hello) | 41,500 req/s, p99 18 ms | 27,400, p99 74 ms | 35,900 to 38,900, p99 16 to 18 ms | 37,200 to 38,000, p99 19 to 22 ms |
| Only wait (100 ms) | 78 | 976 | 976 | 976 |
| Wait 2 ms, compute 2.5 ms | 718, p50 17 ms | 728 to 748, p50 210 to 245 ms | 763 to 776, p50 60 to 68 ms | 805 to 835, p50 45 ms |
| Wait 10 ms, compute 0.5 ms | 725 | 2,677 to 2,806, p99 150 ms | 2,282 to 2,364, p99 120 ms | 2,371 to 2,461, p99 135 ms |

Two kinds of requests at once, 100 connections on the page that only
computes beside 50 on the one that waits 100 ms: the fast page was
answered 25,300 to 28,000 times a second with a 99th percentile of 35 to
37 ms on 100 threads, 27,200 to 32,700 with 10 to 11 ms with 2 running and
29,200 to 34,900 with 13 to 15 ms with 4; the page that waits 460 times a
second each way, its 99th percentile 135 ms and 117.

The last row of the table is the cost: with the limit a request begins on
a thread that has to be woken, where a thread that answered took the next
one itself, and where each request computes for half a millisecond that
wake-up is 8% more CPU for a request and 12 to 16% fewer answers at full
load.

On the laptop (i7-8565U), static musl binaries on PHP 8.6.1, one server at
a time on one core (both of its hardware threads), 100 threads, 200
connections for 5 s, 5 rounds with each variant once a round. Medians
without the setting and with `maxRunning(threads: 2)`, and the change round
by round as its median and range:

| Requests | Requests a second | Median | 99th percentile |
|---|---|---|---|
| Only compute (hello) | 20,395 and 25,739, +26.2% (+21.5 to +32.3) | | 99.8 ms and 20.1 |
| Wait 2 ms, compute 2.5 ms | 485 and 508, +4.7% (-1.4 to +6.7) | 278 ms and 163 | 2,110 ms and 1,870 (-39.6 to +80.7%) |
| Wait 10 ms, compute 0.5 ms | 2,735 and 2,427, -11.3% (-13.1 to -9.5) | 71 ms and 84 | 144 ms and 112 |

The page that only computes cost 97.9 µs of CPU a request without the
setting and 75.3 with it (-23.1%), and its 90th percentile fell from 30.1
ms to 10.9. The middle row's 90th percentile fell from 835 ms to 296. The
last row is the cost that the cloud's table has: the server used 1.93 of
its 2 hardware threads without the setting and 1.71 with it. The two pages
that wait do a fixed amount of work (`usleep()`, then 13,350 or 2,040
rounds of `md5()`): a first run with a page that computes until a time on
the clock is not in this log, because without the setting such a page does
less work for each request. A server that does not set it measured as the
branch below this change on all three (+0.1%, -1.0 to +1.5; +2.4%, +0.2 to
+9.3; -0.9%, -2.3 to +1.7).

The CPU for a request of the two pages that wait is not in the table: on
this laptop it measures the CPU's clock more than the work. With one
thread and one connection, the 2,040 rounds cost the PHP thread 397 µs
with no sleep before them and 1,658 after a sleep of 10 ms, at a sampled
1,444 MHz against 3,879 (`intel_pstate`, the powersave governor).

## 65. A channel's values and waits in C

[cairophp/cairo#265](https://github.com/cairophp/cairo/pull/265)

**Why.** `Cairo\Channel` was PHP: a queue object for its values, two arrays
of those that wait, and `send()` and `recv()` as methods that ask the
context, make a waiter object and call into C to park. A round trip between
two fibers over a channel was 1.5 µs.

**The change.** The class that `Cairo\Channel` extends is C: a ring for the
buffered values, which grows with what is buffered, the two lists of waits,
and `send()` and `recv()` themselves. A value that is there, or a fiber
that waits for one, is handed over with no PHP call, and a fiber of a
request that has to wait parks from C under its context, whose properties
C reads. `select()`, `close()`, `foreach` and a context's `done()` channel
stay PHP and list their cases on the channel in C.

**Options.** All of it in C, `select()` too: `select()` is where a
timeout, a context's `done()`, the thread's own stack and several channels
meet: a few hundred lines of policy that would be C, on a path that the
hand-over in C already made faster. A second class in C beside the PHP one (the prototype): two
kinds of channel for an app to choose between. C under the one class, with
`select()` in PHP, has neither.

**Measured.** Cloud VM (Xeon 2.1 GHz), native builds on PHP 8.6 with the
JIT's defaults, one PHP thread, each case 100,000 to 500,000 times in one
request, 8 runs of each binary in turns. Medians, and the fastest run:

| Case | Before | In C |
|---|---|---|
| Send and receive, the channel has room, nobody waits | 49 ns (47) | 21 (21) |
| Round trip between two fibers, `recv()` on both sides | 1,534 ns (1,479) | 794 (775) |
| The same with `foreach` on one side | 1,678 ns (1,572) | 890 (834) |
| The same, both channels with room for 1 | 1,637 ns (1,451) | 796 (769) |
| A sender that waits for its receiver | 921 ns (783) | 438 (390) |
| Round trip through `select()` with two cases on both sides | 3,083 ns (2,654) | 2,741 (2,391) |

`async()` with `await()`, `Cairo\sleep(0)` and `Context::current()`, which
the change does not touch, measured the same at their fastest (812 and 822
ns, 611 and 595, 7 and 7). Memory: a channel that holds one value 403
bytes to 203, an empty one 187 either way, 100,000 buffered values 31.2
MiB to 30.7.

No page of the suite uses a channel between its fibers, so none of them
moves: this is for apps that do.

## 66. mimalloc in the static binary, and the memory it frees given back

[cairophp/cairo#266](https://github.com/cairophp/cairo/pull/266)

**Why.** musl's allocator takes one lock for all the threads of a process
and maps and unmaps each block of a few KiB, and the static binary calls
it for everything outside PHP's own memory: the libraries (libpq,
libcurl, OpenSSL, ICU), Go's calls into C, and the messages between Go
and the PHP threads, among them the body of every answer.

**The change.** The static musl binary links mimalloc (v3.7.2, pinned
by its SHA-256, built as one object from its source, hardened:
`MI_SECURE=4` with guard pages, encoded free lists and a check of each
free, and `MI_SECURE_ENV=1`, so the environment changes none of its
options) in the place of musl's allocator, and the link fails when any
part of musl's allocator is in the binary beside it. Every musl build has
it: the release binaries and the builder images, so an app's own build too.
The glibc binary, its builder and the native image keep glibc's. Built and
measured on amd64 only.

mimalloc gives memory that was freed back to the system only on the slow
path of an allocation, every few thousand of them on a thread, and never
when a thread ends. A PHP thread whose requests allocate in PHP's own
memory seldom takes that path, and a PHP thread allocates 2 to 3 MiB with
`malloc()` as it starts (PHP's tables for the thread) and frees them as it
ends. So the first build kept the memory of every PHP thread that was
replaced, and of a burst of large answers. Cairo now calls mimalloc's
documented `mi_collect()`: forced where a PHP thread has ended, and not
forced every 10 s from a goroutine, which gives back only what has been
free for mimalloc's purge delay (4 s), so the buffers that requests use all
the time stay. The binary references `mi_collect()` weakly, so another
allocator links and nothing is called, and the static link fails when
the binary does not have it.

**Options.** Measured in the cloud (static musl build of main, PHP 8.6,
Laravel /api/hello, 8 PHP threads, 16 connections, anonymous memory after
4 minutes; musl's allocator 78 MB):

| What gives memory back | Anonymous MB |
|---|---|
| Nothing (the first build) | 113 to 117, and rising |
| mimalloc's compile switch `MI_ARENA_PURGE_ON_FREE` (a purge at a later free, not documented) | 95 to 97 |
| Only the call every 10 s | 92 to 94 |
| **A thread's end and every 10 s (taken)** | **87.5 to 88.4** |
| A thread's start, its end and every 10 s | 86.6 to 87.3 |
| The same with the compile switch too | 87.3 |

Dropped:

- A purge delay of 0: the memory was fine, but every large block was given back and faulted in again on each request, at +54% CPU for answers of 100 KiB and +68% for 1 MiB.
- The compile switch: it is no documented option, and with the calls it changes nothing.
- The call at a thread's start: 0.2 to 1.2 MB at 8 threads, not worth a second place.
- A limit of one forced call a second: 2 MB more on Laravel at 8 threads (89.5 against 87.3 MB). It saved 2.1% CPU only on a plain page whose threads were replaced 20 times a second.

**Measured.** Two servers at the same time on one CPU, as in step 48,
this change against main with musl's allocator, CPU per request with a
95% interval.

Laptop (i7-8565U), static release builds, 2 PHP threads, 8 rounds:

| Page | CPU per request | req/s |
|---|---|---|
| Laravel hello | +0.7% [-0.2 .. +1.6] | -0.8% |
| Laravel, a page with a query (users) | -0.5% [-1.3 .. +0.3] | +0.5% |
| Laravel hello, 8 PHP threads | +0.9% [-0.7 .. +2.5] | -0.3% |
| Symfony hello | -0.8% [-1.7 .. +0.1] | +0.7% |
| Symfony posts | -4.6% [-5.1 .. -4.0] | +3.7% |
| Plain hello | -3.5% [-4.1 .. -3.0] | +4.3% |
| Plain, a MySQL query | -3.7% [-4.1 .. -3.2] | +3.1% |
| Plain, a PostgreSQL query (pdo_pgsql) | -3.1% [-3.5 .. -2.7] | +2.2% |
| Plain, a curl request to a local server | -1.8% [-2.1 .. -1.5] | +2.5% |
| An answer of 16 KiB | -16.1% [-16.7 .. -15.5] | +38.7% |
| An answer of 100 KiB | -18.0% [-18.4 .. -17.5] | +16.6% |
| An answer of 1 MiB | -38.3% [-38.5 .. -38.1] | +99% |
| A POST of 100 KiB | -19.9% [-20.8 .. -19.0] | +31.5% |

Cloud VM (Xeon 2.3 GHz), static builds, 6 to 10 rounds:

| Page | CPU per request | req/s |
|---|---|---|
| Symfony posts | -6.9% [-7.2 .. -6.4] | |
| Plain, a query | -2.0% | |
| Laravel hello | -1.8% [-4.5 .. +0.1] | |
| Plain hello (10 rounds) | +0.9% [-1.3 .. +2.6] | |
| Laravel, a query; Symfony hello | level | |
| An answer of 16 KiB | -18.4% | +38% |
| An answer of 100 KiB | -23.1% | +24% |
| An answer of 1 MiB | -39.4% | +77% |
| A POST of 100 KiB | -23.1% | +43% |

The calls cost nothing measurable where threads stay: trims on against
off in one binary, plain hello +0.3% [-1.4 .. +2.2] (cloud). Where a
thread is replaced every 500 requests (about 20 a second) they cost 2.1%
on a plain hello and on answers of 100 KiB, for 12 MB less RSS (cloud).

Memory, laptop, anonymous MB at the end, main against this change side
by side (wrk, 16 connections):

| Server | main | mimalloc | More |
|---|---|---|---|
| Laravel hello, the app's threads, 15 min | 77.7 | 82.2 | +4.5 (+2.5 to +4.5 over the run) |
| Laravel hello, 2 PHP threads, 5 min | 81.5 | 85.2 | +3.7 |
| Laravel hello, 8 PHP threads, 5 min | 116.9 | 124.0 | +7 to +14 (Go's heap swings 10 MB on both) |
| Laravel hello, 16 PHP threads, 5 min | 136.9 | 156.9 | +16 to +20 |
| Plain hello, 3 min | 62.1 | 66.2 | +4.1 |
| Threads replaced every 500 requests, 15 min | 75.6 | 82.7 | +7.1 (the first build: +16 to +19) |
| Answers of 1 MiB for 20 s, then idle: at the end | 63.0 | 86.2 | +23 |
| ... 10 s later, and after 30 s | 63.0 | 67.5 | +4.5 |

On the server whose threads are replaced, both binaries grew by 11 to 12 MB
in 15 minutes: that is not the allocator's. It is what PHP and OpenSSL keep
for each thread that ends, about 400 bytes: the lists of `zend_dtoa()`,
which PHP 8.4 to 8.6 free only when the process ends (fixed in PHP as
GH-26008 for its next releases, and for the releases of today by
[cairophp/cairo#257](https://github.com/cairophp/cairo/pull/257),
a call at a thread's end), and OpenSSL's record of each configuration load,
which PHP 8.5 and later make for every thread (not fixed anywhere).

Uploads of 100 KiB swing both servers between 70 and 130 MB (Go's heap of
the bodies), mimalloc about 10 MB higher on average (cloud). Lines of
`/proc/PID/maps` at the end: 50 to 90 more with mimalloc, growing with the
threads (its guard pages).
Cairo's code on huge pages was 28,672 kB on both binaries on the laptop;
in the cloud mimalloc's binary crossed one more 2 MiB boundary (one huge
page more, 2 MB).

## 67. A release's PHP is compiled with a profile of Cairo's own pages

[cairophp/cairo#267](https://github.com/cairophp/cairo/pull/267)

**Why.** Most of a framework's request is PHP's own C code: the VM's
handlers, the hash tables, the allocator, the string functions. gcc lays
that code out by guesses about which branch is taken and which function
calls which. With the counts of a run it knows: the paths that run stay
together, the rest moves away, and what is called most is inlined.

**The change.** A release's static binaries, on musl and on glibc, and the
builder images have a PHP that gcc compiled with such counts
(`-fprofile-use`). The counts are those of a training run inside a build
whose PHP counts (`-fprofile-generate`): Cairo's own training pages (a
small app with a router, templates, a model on SQLite, JSON and a
validator, in fiber mode, and the classic example), served with no
network. They are kept as a small image (1,668 files, 0.4 MB) that the
repository names by its digest for each PHP, libc and architecture, so a
release is built from an input that was reviewed and is the same binary
when it is built again. Only PHP's own make has the flags: the libraries,
Cairo's C and Go are compiled as before. A build stops on counts of
another compiler or another PHP, and at a function whose code is not the
one that was counted.

**Options.** What the training runs. Cairo's own pages (taken), or the
same with copies of the Laravel and the Symfony app beside them:

| Page (static musl, PHP 8.6) | Cairo's pages | With Laravel and Symfony |
|---|---|---|
| Laravel hello | -1.5% [-2.1 .. -0.8] | -3.6% [-5.4 .. -1.8] |
| Laravel users (SQLite) | -3.0% [-4.6 .. -1.4] | -5.2% [-6.0 .. -4.4] |
| Symfony hello | -1.8% [-3.1 .. -0.5] | -4.3% [-5.0 .. -3.5] |
| Symfony posts | -3.2% [-3.9 .. -2.5] | -4.7% [-5.8 .. -3.7] |
| Plain hello | -1.1% [-1.5 .. -0.7] | 0.0% [-0.2 .. +0.2] |
| Plain, a MySQL query | -2.0% [-2.6 .. -1.5] | -1.5% [-2.2 .. -0.8] |

The frameworks in the training gain 2% more on their own pages and lose
the plain page's gain. They are also code that is not Cairo's (the two
frameworks and their vendor folders), run during a release's build and
shaping its binary: not taken.

Where the counts are. A training run is not the same twice (two runs gave
two binaries), so a release that trained as it was built could not be
built again. Counts in the repository: 16 sets of 1,668 binary files, new
with every PHP release. A file of the release with its checksum: the
release that is being made would have to exist first. Images by digest
(taken): the registry stores them, the repository has one line for each,
and the release checks that the repository's own workflow made each one
on main.

**Measured.** Laptop, two servers at the same time on one CPU as in step
48, static builds, the profiled binary against the same build without a
profile, CPU per request, median of 6 rounds with a 95% interval where it
was kept, and requests a second:

| Page | musl, PHP 8.6 | glibc, PHP 8.6 |
|---|---|---|
| Laravel hello | -1.5% [-2.1 .. -0.8], +1.8% | -4.2%, +4.9% |
| Laravel users (SQLite) | -3.0% [-4.6 .. -1.4], +3.0% | -5.3%, +5.9% |
| Symfony hello | -1.8% [-3.1 .. -0.5], +1.3% | -3.0%, +2.2% |
| Symfony posts | -3.2% [-3.9 .. -2.5], +3.5% | -4.9%, +5.7% |
| Plain hello | -1.1% [-1.5 .. -0.7], +1.4% | -2.1%, +4.1% |
| Plain, a MySQL query | -2.0% [-2.6 .. -1.5], +1.6% | -2.8%, +1.7% |

PHP 8.3.38, which has no JIT in the static binary, the plain pages (the
two framework apps need PHP 8.4): musl hello -2.0% [-2.7 .. -1.2] and
+3.7%, a MySQL query -3.0% [-3.5 .. -2.5] and +2.6%; glibc -0.9% and
+2.8%, -3.1% and +3.4%.

Those rounds trained with a script that asked the same pages. The same
duel with the counts that the build's own trainer makes (`scripts/pgo-train`
in the Dockerfile's `pgo-train` stage, with no network; counts from the top
of the stack, the binaries from this change on top of step 66), PHP 8.6.1,
2 PHP threads, 16 connections, 6 rounds, the geometric mean of the rounds
with its 95% interval, CPU per request and requests a second:

| Page | musl, PHP 8.6 | glibc, PHP 8.6 |
|---|---|---|
| Laravel hello | -2.4% [-3.4 .. -1.4], +2.5% | -4.6% [-5.4 .. -3.8], +5.0% |
| Laravel users (SQLite) | -3.6% [-4.8 .. -2.3], +3.8% | -4.9% [-5.2 .. -4.6], +5.3% |
| Symfony hello | -1.8% [-2.4 .. -1.1], +0.9% | -4.1% [-4.6 .. -3.6], +2.9% |
| Symfony posts | -1.4% [-2.9 .. +0.2], +1.8% | -4.4% [-5.4 .. -3.4], +5.1% |
| Plain hello | -1.5% [-1.9 .. -1.2], +1.5% | -2.6% [-3.0 .. -2.2], +2.0% |
| Plain, a MySQL query | -2.1% [-2.6 .. -1.5], +0.9% | -3.7% [-4.0 .. -3.3], +2.9% |

In CPU per request without and with the profile, musl: Laravel hello 881
to 860 µs, Laravel users 2,205 to 2,126, Symfony hello 147.0 to 144.5,
Symfony posts 409 to 403, plain hello 41.7 to 41.1, a MySQL query 97.7 to
95.6. glibc: 928 to 885, 2,389 to 2,273, 149.3 to 143.2, 411 to 393, 42.6
to 41.4, 103.3 to 99.5. No round was dropped on musl; on glibc four runs
(two pages, one round each, both servers) were dropped for a build that
ran beside them or an answer that was no 200, and run again.

Memory: 1.0 to 1.9 MB more on musl and 4.5 to 5.7 MB more on glibc, where
the profiled code is 30 MB on huge pages instead of 28 (one 2 MiB page
more).

The binary's file is 16 KB larger on musl and 2.1 MB on glibc, and has no
code that counts. A release's build is one build, as before. A profile costs a
counting build (14 minutes on musl, 9.5 on glibc), a training run of a
minute and a half, and is made again when PHP's version, its patches, its
configure options or the build's image change.

An earlier try (the cloud VM, a native build with PHP as a library,
another training set, with the look at Cairo's PHP and C layers) measured
0 to 3% on Laravel and nothing on plain pages, and was not kept then.
Not measured: arm64, where no profile was made yet.

## 68. The server's threads under Linux's batch policy

[cairophp/cairo#268](https://github.com/cairophp/cairo/pull/268)

**Why.** A Laravel and a Symfony page measured faster with more PHP threads
than CPUs, a plain page slower, and the reason was not the threads. PHP's
own CPU for a request is the same with 2 threads or 8. Counted for each
thread of the server (`/proc/PID/task/*/stat`) on a server whose CPUs all
run PHP: Go's threads sleep and wake about 3.3 times a request (the
request that arrives, its answer, the write), and under Linux's normal
policy a thread that wakes takes the CPU from the thread that runs there,
so each PHP thread was pushed off its CPU about once a request for a few
microseconds of Go's work. More PHP threads only made Go's threads wait
for a CPU, where they then took several events in one turn (1.7 sleeps a
request with 4 threads, 0.9 with 8).

**The change.** `cairo serve` gives every thread of the server Linux's
batch policy (`SCHED_BATCH`), which needs no privilege and is no `nice`: a
batch thread that wakes waits for a free CPU, or for the end of the turn
of the thread that runs. While a CPU is free nothing changes. The watcher
of the time slices keeps the normal policy, because its wake is the one
that must come while every CPU runs PHP. A policy that the server was
started with stays, and a kernel or a sandbox that refuses leaves the
server as it was started. `--sched-batch=false` or `CAIRO_SCHED_BATCH=off`
turns it off.

**Options.** More PHP threads for each CPU: part of the gain on framework
pages, 6 to 9% slower on a plain page, and a thread's memory each. The
policy for Go's threads alone: measured no better (Laravel hello -0.7%
[-5.5 .. +18.1], plain MySQL +0.7% [-21.1 .. +9.5] against all threads),
and Go starts its next thread from whichever thread asks, a PHP thread in
a callback too. `GOMAXPROCS=1`: halves Go's sleeps for 0 to 5% more
requests. Docs only (`chrt -b 0 cairo serve`): the watcher of the time
slices is batch then too.

**Measured.** Laptop (i7-8565U, Linux 7.0, 1000 ticks a second), static
musl build on PHP 8.6.1, the server on one core's two hardware threads
with 2 PHP threads, wrk on a CPU of its own, the same binary with the
switch off and on in turns, medians of 5 rounds with the range of the
rounds:

| Page, 16 connections | req/s | CPU per request | p99 |
|---|---|---|---|
| Plain hello | +10.0% [+7.2 .. +19.5] | -10.4% | 3.34 to 1.61 ms |
| Laravel users (SQLite) | +8.7% [-4.2 .. +14.6] | -7.9% | -34% |
| Symfony posts | +6.3% [+5.1 .. +10.3] | -5.5% | +1.5% |
| Symfony hello | +3.7% [+2.9 .. +11.2] | -5.3% | -10% |
| Plain, a MySQL query | +2.9% [-1.7 .. +9.0] | -3.2% | -5% |
| Laravel hello | +1.9% [-4.1 .. +13.7] | -1.9% | -12% |

At 64 connections: Laravel hello +6.6% [+1.5 .. +8.1] and -6.1% CPU,
Symfony posts +5.6% [+5.0 .. +7.2] and -4.8%, plain hello +4.4%
[+3.7 .. +4.8] and -4.6%. With 3 PHP threads on the two CPUs, the policy
against none: Laravel hello +5.9% [+3.9 .. +9.0], plain hello +12.2%
[+10.3 .. +13.4] with its 99th percentile at 1.66 ms where it was 6.17.

What it costs, same laptop, off to on:

| Case | Off | On |
|---|---|---|
| A file that Go serves alone, 1 connection, beside 16 of Laravel hello | 4,784 req/s, p50 0.134 ms, p99 3.42 ms | 1,187 req/s, p50 0.427 ms, p99 4.15 ms (Laravel beside it +27%) |
| A page that waits, 32 connections, beside 2 requests that compute for 200 ms | 7,388 req/s, p50 4.23 ms, p99 9.36 ms | 6,400 req/s, p50 4.67 ms, p99 10.52 ms |
| Half load (Laravel hello, 16 connections that pause 20 ms) | p50 1.42 ms, p99 12.3 ms | req/s +0.2%, CPU -6.2%, p50 1.48 ms, p99 13.0 ms |
| MariaDB on the server's own two CPUs, plain MySQL, 16 connections | 8,796 req/s, p99 5.54 ms | 8,991 req/s (+2.8% [+0.2 .. +6.6]), p99 4.67 ms, the database's CPU per request unchanged |
| The same, 64 connections | | -0.4% [-1.8 .. +1.3], p99 -1% |

Cloud VM (Xeon, Linux 6.18, 250 ticks a second), native build, the same
duel, 5 rounds: Symfony posts +35.6% [+21.8 .. +47.7], Laravel hello
+30.5% [+11.1 .. +38.5] with its median from 5.35 to 3.83 ms, plain hello
+22.9% [+12.7 .. +31.1]; the file beside a busy server had a median of
0.95 ms where it had 0.14. Isolated mode there, 8 threads on 2 CPUs: a
page that computes +10 to +14% with a median of 8.1 ms where it was 10.3
and a 99th percentile of 35 ms where it was 30.

The change as it ships, on the top of the stack (the static binary with
steps 61 to 67, PHP 8.6.1), laptop, the switch off against on in one
binary, 2 PHP threads, 16 connections, 5 rounds, medians. On the two
CPUs: plain hello +11.9% [-12.5 .. +21.1] with 11.4% less CPU a request
and a 99th percentile of 1.55 ms where it was 4.70; Laravel hello +10.2%
[-4.4 .. +29.2] with 8.9% less CPU a request. The ranges are wide: these
rounds ran beside the desktop.

In a container limited to one CPU (`docker run --cpus=1` on the same two
CPUs, Docker's default seccomp profile, its own pid namespace and
`/proc`): plain hello +7.2% [-7.9 .. +14.7], CPU a request -8.9% [-14.1
.. -2.2] (124.2 to 113.1 µs), 99th percentile 38.4 to 34.0 ms; Laravel
hello -1.4% [-10.1 .. +10.9], CPU a request +1.8% [-10.0 .. +12.0], 99th
percentile -3.1%: unchanged. Read inside the container, every thread of
the server had the batch policy but one, the watcher of the time slices.

Not measured: a kernel before 6.6, whose scheduler is another one (its
rule for a batch thread that wakes is the same).

## 69. A public folder asks the kernel once about a request that is a route's

[cairophp/cairo#274](https://github.com/cairophp/cairo/pull/274)

**Why.** A run with every server tuned left a question: Swoole answers
more Symfony hellos with more workers than CPUs, and Cairo gains nothing
from more PHP threads. Counted for each thread of both servers, the reason
is that on a small page Cairo's CPUs are full of Go's side of a request,
not of PHP: 38 to 41 µs of a Symfony hello's 87 to 92 are Go's threads. Two layers of
that side do work for every request that nearly no request needs. This is
the first: `publicDir()` asks its folder about every GET before the app's
routes, and a request that is a route's walked its name through the
folder's `os.Root` (a cleaned copy of the path, the rules for a name, an
`fstatat()` under the root): 0.7 to 0.9 µs and 9 allocations.

**The change.** The server keeps the folder open and asks the kernel once
about the first part of the path (`fstatat()` on the open folder, which
follows no link). Only "nothing has that name" is an answer: the request
is the app's. Every other answer, an error too, goes the way it went, so
what is served and what is refused are the same. Nothing is remembered: a
file is served from the moment it is in the folder. Linux only; elsewhere
the old way.

**Options.** The names in the folder remembered and read again every
second: 40 ns for a miss, but a file that was just written (a build's, an
upload's) would be a 404 for up to a second. The kernel's file events for
the folder: they do not arrive in a directory shared with a container,
which is why `--watch` does not use them either.

**Measured.** The package's own benchmark (`BenchmarkPublicMiss`, 2 CPUs),
a folder with three files: `/hello` 668 to 722 ns, 336 bytes and 9
allocations before, 300 to 337 ns, 8 bytes and 1 allocation now;
`/api/items/42` 883 to 939 ns and 10 allocations before, 298 to 358 ns and
1 now.

In a server (cloud VM: Xeon at 2.3 GHz, 4 CPUs, Linux 6.18; static musl
binaries of main and of main with this change, PHP 8.6.0; the Symfony app
through cairophp/symfony-runtime, 2 PHP threads on 2 CPUs, wrk with 32
connections on the other two; the binaries in turns), the layer's cost by
the profile (`perf`, 1999 samples a second, each sample given to the
function of the server that owns it, the kernel's part included):

| Page | CPU per request | The public folder's part, before | Now |
|---|---|---|---|
| Symfony hello, 4 rounds | 92 µs | 1.57 µs | 0.79 µs |
| Symfony posts, 3 rounds | 350 µs | 1.83 µs | 0.85 µs |

Requests a second did not move beyond what the machine varies by itself
(hello: 20,823 before and 21,043 now, with rounds from 20,590 to 22,165):
0.8 µs is 0.9% of a Symfony hello and 0.3% of the query page, and a
Laravel page (about 700 µs) has a tenth of a percent of it.

## 70. A route's timeout makes its timer only when something asks for it

[cairophp/cairo#275](https://github.com/cairophp/cairo/pull/275)

**Why.** The second layer of step 69's finding. `Middleware::timeout()`
gave every request `context.WithTimeout`: a timer, a place among the
children of the request's context and eight allocations, taken down again
when the handler returned, for a deadline that nearly no request reaches.
2.5 µs of a Symfony hello by the profile.

**The change.** The middleware's context only says when it ends, and
becomes the standard library's own (`context.WithDeadline`, made once) the
first time something asks whether it has ended: `Done()`, `Err()` from the
deadline on, and every context that the standard library derives from it,
which asks its parent's `Done()` as it is made. The one that waits without
asking is the engine's wait for PHP's answer: it asks whether the deadline
is still pending and then watches the request's own context and a timer
that the pooled request keeps from one request to the next. Neither is
taken for the end: each only sends the wait on to the context's own
`Done()`. A request whose context has a deadline already gets
`context.WithTimeout` as before. HTTP only.

**Options.** A context of our own that is pooled: a handler that kept it
past its request would read another request's. The deadline kept beside
the context, for the engine alone: anything that asks the context then
never hears of it, which fails open. One goroutine that sweeps the
requests in flight for those past their deadline: a second way to end a
request beside the context's, to save one timer. The middleware applied
once for the routes instead of to each: about twice the gain, and a route
added later could be left without its deadline with no test that sees it.

**Measured.** The package's own benchmark (`BenchmarkTimeout`, a request
whose context can be canceled, as a server's is): 623 to 679 ns, 592
bytes and 5 allocations before, 204 to 226 ns, 384 bytes and 2 now. With
a wait as the engine's beside it: 1,625 ns over a request with no timeout
before, 850 now.

In a server, step 69's machine and method, main against main with this
change alone. The layer is `context.WithDeadlineCause`, `WithTimeout`,
the timer context's cancel and the middleware before, and the middleware,
the engine's `watch` and what `await` and `free` cost more now:

| Page | CPU per request | The timeout's part, before | Now |
|---|---|---|---|
| Symfony hello, 4 rounds | 92 µs | 2.48 µs | 1.16 µs |
| Symfony posts, 3 rounds | 350 µs | 2.76 µs | 1.83 µs |

Nothing moved into Go's scheduler or its timers (every owner of the two
profiles compared). Requests a second did not move beyond the machine's
noise here either (hello: 20,823 and 20,919).

Both steps in one binary against main, Symfony hello, 5 rounds in turns:
the public folder's part 1.54 to 0.75 µs and the timeout's with the wait
4.44 to 3.41, 22,066 requests a second before and 22,123 now, 87.0 µs of
CPU a request and 86.4, with rounds from 81 to 93 either way. So the two
are worth about 2% of a Symfony hello and half a percent of its query
page, which this machine cannot show in requests a second and the profile
can. A small page on Cairo is still mostly Go's HTTP server (net/http
about 11 µs, the kernel's send about 10): these two were what could go
without touching that.

## 71. A move between two worlds reads less and frees nothing

[cairophp/cairo#305](https://github.com/cairophp/cairo/pull/305)

**Why.** Not a search for speed: `worlds.c` was written again on the layer
that says who frees what in Cairo's C (`own.h`), and the move of the
values at a switch between the fibers of two worlds (`Cairo\World`) was
the part that had to be right where no code may run. Counted afterwards,
a move costs a quarter to a third fewer instructions than it did.

**The change.** The scan takes the slots, the declared values and their
common count once, so its loop keeps no check of an index: six
instructions for a slot that holds its declared value. What a move does
seldom is in functions of its own. A world's two lists get their room
together, so a push in the move never grows one. A declared copy leaves
its slot with a verb of the layer that counts one less and frees nothing
(`val_unshare()`), where PHP's drop was called for each.

**Options.** A slot that holds an expression taken for the declared value,
which would skip its copy: it changes which world evaluates an expression.
A checked index into each list, as the layer has by default: a check a
slot, which the compiler keeps where two lists go by one index. The move left as it was, by hand under `unsafe_`: no
gain, and the file would stay off the layer.

**Measured.** Instructions (callgrind, PHP 8.6.1, a script of `cairo php`,
binaries built as a release is, 300 classes with 1,800 statics, main
against the change), for one move:

| Case | Before | Now |
|---|---:|---:|
| Two worlds take turns, 40 statics changed in each | 32,808 | 24,021 |
| Tasks start and end in a world, no static changed | 31,562 | 20,766 |

The switch observer, the guard around it and the binding of a fiber to
its world are the same to the instruction. What runs once costs more: a
new slot 114 instructions where it was 49 (a reserve for each of its
lists): 205,373 for the 1,800 statics where it was 88,323.

In a server (cloud VM, 4 CPUs, native glibc build, PHP 8.6.1, fiber mode,
the same 300 classes loaded), the server's CPU for a request, main and the
change in turns, each measurement over 100,000 requests on 8 connections,
median and range of 12 in µs:

| Page | Before | Now |
|---|---:|---:|
| Five bytes, no world | 65 (63 to 72) | 65 (62 to 71) |
| A request in a world of the thread's: 40 statics changed, one sleep | 109 (106 to 150) | 107 (104 to 138) |
| The same in a new world for each request | 109 (106 to 112) | 105.5 (104 to 110) |
| Four tasks in a request's world, each sleeps once | 150.5 (144 to 168) | 136 (131 to 148) |

No request failed. The page with tasks gains most because each task that
ends is unbound from its world, which is a move out to the thread's own
values and one back: two moves a task that change nothing. Those moves
are still made; not making them is a candidate of its own.

## 72. Cairo's C reads PHP's globals through a thread-local pointer

[cairophp/cairo#316](https://github.com/cairophp/cairo/pull/316)

**Why.** A count of the instructions of one fiber switch (callgrind, a
channel round trip between two fibers, which is two waits and two
wake-ups): 1,080 of 5,639 were `tsrm_get_ls_cache()` and the
`pthread_getspecific()` it calls. Every `EG()`, `CG()` or `SG()` in
Cairo's C was that call, because Cairo's C was compiled without
`ZEND_ENABLE_STATIC_TSRMLS_CACHE`, which PHP's own code and every
extension that PHP loads are compiled with.

**The change.** Both builds set the macro in `CGO_CFLAGS`. Where PHP is
linked into the binary, the pointer is PHP's own, which PHP sets for each
thread. Where PHP is a library of its own, `libphp.so` keeps that pointer
to itself, so the build also sets `ZEND_COMPILE_DL_EXT` and the binary has
a pointer of its own (`internal/core/tsrm_cache.c`), set wherever a thread
gets its globals and cleared where it gives them back.

**Options.** The flag in the `#cgo` lines of the Go files: the build whose
PHP is a library needs a second macro that only its build script knows.
The pointer kept by hand in each hot function: many edits, again for each
new function.

**Measured.** Cloud VM, 4 CPUs, PHP 8.6.1, one PHP thread, main (88a53fb)
against the change, every build once a round in turned order, the three
rounds, wall ns of one operation:

| Operation | PHP linked in, before | Now | PHP as a library, before | Now |
|---|---:|---:|---:|---:|
| Channel round trip between two fibers | 500 / 466 / 477 | 384 / 385 / 399 | 493 / 552 / 494 | 428 / 400 / 402 |
| `sleep(0)` among 64 fibers | 352 / 318 / 323 | 298 / 290 / 304 | 338 / 337 / 341 | 335 / 299 / 299 |
| `async()` + `await()` | 630 / 573 / 571 | 532 / 531 / 534 | 637 / 621 / 639 | 630 / 569 / 555 |
| A pair of raw fiber switches | 121 / 104 / 108 | 86 / 82 / 84 | 116 / 119 / 116 | 101 / 93 / 92 |

Instructions of the round trip: 5,639 to 4,655 with PHP linked in, 5,584
to 4,797 with PHP as a library. Go's channel round trip on the same
machine in the same hour: 335 to 355 ns.

A hello page under load (2 PHP threads, 1, 4 and 16 connections) is inside
the machine's noise of about 7% either way. A test page that starts 8
tasks which each send 4 values on a channel: 328,000 instructions for its
body to 308,000. A page of a framework switches a few times a request and
was not measured again.

**Not done, named for later.** A fiber that starts to wait switching
straight to the next ready fiber (3,642 instructions for the round trip
as test code), the waits of `sleep()` and `await()` in C, `select()` in
C, and a short look before a PHP thread sleeps after it handed work to
another PHP thread (a lone `offload()` 28 µs to 2.5).

## 73. A fiber that waits switches straight to the next one, a sleep parks from C

[cairophp/cairo#317](https://github.com/cairophp/cairo/pull/317)

**Why.** After step 72, the instructions of a channel round trip between
two fibers (4,450, two waits and two wake-ups) were mostly the switches
themselves: a fiber that began to wait went back to its thread's loop,
which took the next fiber off the ring and switched to it. Two switches,
each with PHP's observers and Cairo's four, where the loop did nothing in
between. And `Cairo\sleep()` was nine PHP calls around the one C function
that parks: 2,900 of a sleep's 5,600 instructions were PHP's interpreter.

**The change.** Three, a commit each.

1. `handoff()` in `fibers.c`: the fiber that begins to wait makes one
   switch to the next ready fiber, with PHP's own steps for a suspend and
   a resume. Only under the budget of `cairo_run_ready()` (the loop is
   back after 64, for Go's events and the timers), only from a fiber that
   the loop resumed to one that is bound to a request. The time slice's
   timer became a `turn` hook, called as a fiber gets the thread, and is
   no fiber switch observer any more. Cairo's own PHP suspends with
   `cairo_suspend()`, so `await()` and a Go operation's wait hand on too.
2. `cairo_sleep()` in `under.c`: the sleep of a fiber of a request reads
   its context in C, with what `channel.c` already read for `recv()` and
   `send()`. Every other case stays PHP's.
3. A channel's wait takes the node of the thread's last wait that is over.

**Options.** For the switch: a cheaper loop keeps both switches; one
merged observer in place of Cairo's four gains little. For the sleep:
`Cairo\sleep()` as an internal function saves one more PHP frame and
moves the fallback and the stubs to C. For the node: a free list is more
code for the same gain in what was measured; the fiber's stack is where
a channel must not point after a fatal error.

**Measured.** Cloud VM, 4 CPUs, PHP 8.6.1, one PHP thread, main with step
72 against the change. Instructions of one operation (callgrind):

| Operation | PHP linked in, before | Now | PHP as a library, before | Now |
|---|---:|---:|---:|---:|
| Channel round trip between two fibers | 4,450 | 3,475 | 4,653 | 3,655 |
| `sleep(0)` among 64 fibers | 5,621 | 1,684 | 5,821 | 1,773 |
| `async()` + `await()`, the task never waits | 10,395 | 10,397 | 10,685 | 10,713 |
| Round trip through `select()` | 40,377 | 39,634 | 41,904 | 41,163 |
| Body of a page with 8 tasks, a channel and 32 sleeps | 303,900 | 176,600 | 315,000 | 182,400 |

By part, PHP as a library: the round trip 4,818 to 3,841 with the direct
switch (on the main before the clock change of cairo#315, which took 170
off by itself), 3,857 to 3,662 with the node; the sleep 5,512 to 1,762
with `cairo_sleep()`.

Wall ns, every build once a round in turned order, the three rounds:

| Operation | PHP linked in, before | Now | PHP as a library, before | Now |
|---|---:|---:|---:|---:|
| Channel round trip between two fibers | 441 / 446 / 382 | 288 / 332 / 295 | 401 / 402 / 461 | 314 / 300 / 348 |
| Round trip through `select()` | 2,681 / 2,717 / 2,343 | 2,093 / 2,375 / 2,061 | 2,320 / 2,306 / 2,650 | 2,277 / 2,282 / 2,652 |
| `Cairo\sleep(0)`, one fiber | 386 / 391 / 343 | 282 / 327 / 280 | 350 / 351 / 413 | 296 / 298 / 342 |
| `sleep(0)` among 64 fibers | 308 / 335 / 296 | 179 / 204 / 177 | 311 / 310 / 347 | 184 / 185 / 214 |
| `async()` + `await()` | 526 / 613 / 534 | 519 / 715 / 519 | 557 / 556 / 628 | 546 / 555 / 637 |

Go's channel round trip on the same machine, measured for step 72: 335
to 355 ns.

The page with 8 tasks under load (2 PHP threads, PHP linked in, two
rounds of 4 s): at 4 connections 20,213 and 19,337 requests a second
before and 23,079 and 21,124 now (108 and 112 µs of CPU a request to 96
and 104); at 16 connections 40,609 and 38,903 before and 40,967 and
44,939 now (68.6 and 71.4 µs to 67.0 and 61.3). The machine's noise is
about 7%. A page of a framework switches a few times a request and was
not measured again.

**Not done, named for later.** A task without its `Task` object
(`async()` + `await()` is unchanged here: its task never waits),
`select()` in C, the tables of `parked.c` (700 of the round trip's
3,475), the clock read at each resume, and a short look before a PHP
thread sleeps after it handed work to another PHP thread.

## 74. `go()` and the groups: tasks as Go has goroutines, at the cost of `async()`

[cairophp/cairo#318](https://github.com/cairophp/cairo/pull/318), its
first commit

**Why.** The new concurrency API starts a task with `go()`, which returns
nothing: results go on a channel, and a `Sync\WaitGroup` or a
`Sync\Group` waits. The question for this log is what such a task costs
beside one of `async()` with `await()`.

**The change.** A task of `go()` is the job of its fiber itself
(`Internal\Spawned`), as a `Task` of `async()` is: no closure around it.
A group is told of each task's end through a method of an internal
interface, not through a closure for each task.

**Options.** A closure for each task of a group: 12,671 instructions for
`$wg->go()` with `wait()`, against 11,794 with the method. A constructor
that promotes readonly properties for the task's own fields: 11,297 for a
`go()`, against 10,270 with plain properties that have a default.

**Measured.** Cloud VM, 4 CPUs, PHP 8.6.1, one PHP thread, PHP as a
library. Instructions of one operation (callgrind):

| Operation | Instructions |
|---|---:|
| `go()`, the task never waits | 10,270 |
| `async()` + `await()`, the task never waits | 10,900 |
| `$wg->go()` with `$wg->wait()` | 11,620 |
| A task that sleeps once, `async()` + `await()` | 17,430 |
| A task that sleeps once, `$wg->go()` + `wait()` | 18,590 |

Parity, and no cut: this step is the API and its rule for a task that
fails.

**Not done, named for later.** The cheaper task (candidate 98): most of
the 10,000 instructions are the task's context and the fiber's start in
PHP, which is a cut in C. Candidate 103: the private constructor
properties of `Cairo\Context` that are not readonly, about 280
instructions a context.

## 75. `select()` checks its cases and waits in C

[cairophp/cairo#318](https://github.com/cairophp/cairo/pull/318), its
second commit

**Why.** After step 73 a round trip between two fibers on a channel was
3,655 instructions and the same trip through `select()` 41,163: the wait
was a loop in PHP, with an `Internal\Waiter` object for each wait, a case
of it in a hash table on each channel, and a second pass that took the
cases off. Go's `select` on the same machine is twice a plain channel
operation, not eleven times.

**The change.** `cairo_select()` in `internal/core/select.c`: C reads the
cases, draws the order they are tried in from a sequence of the thread's
own, does the first that can go, and otherwise parks the fiber once with
a node of every case on its channel under one wait id. The first case's
node says whether the select went, and a channel passes over a case of a
select that did. A channel no longer frees a wait or a waiter's value:
the fiber that waited does once it runs again, so the set-aside list that
kept a destructor out of the middle of a channel operation is gone. Each
case holds its channel and the value it sends for the length of the call.

**Options.** Keeping the PHP loop and making its parts cheaper: the loop,
its object and its tables were three quarters of the cost. A struct of
its own for the select in place of the flag in the first node: one more
allocation. `mt_rand()` for the order: it draws from the app's seeded
sequence. More in `channel.c`: past 900 lines.

**Measured.** Same machine and build as step 74. Instructions of a round
trip between two fibers through `select()` with two cases on each side
(callgrind): 41,163 to 11,858. A plain channel round trip: 3,557 before
and 3,533 now.

Wall ns, both builds once a round in turned order, the three rounds:

| Operation | Before | Now |
|---|---:|---:|
| Round trip through `select()`, two cases on both sides | 2,606 / 2,667 / 2,747 | 930 / 766 / 898 |
| Channel round trip between two fibers | 368 / 359 / 355 | 353 / 295 / 348 |
| `sleep(0)` among 64 fibers | 216 / 179 / 218 | 225 / 226 / 219 |
| `async()` + `await()` | 655 / 587 / 708 | 672 / 596 / 704 |

Go's `select` with two cases on both sides, measured for step 72 on the
same machine: about 630 ns.

**Not done, named for later.** What is left of the 11,858 is mostly the
PHP around the call (the array of cases, the array of the answer: 786 in
`zend_hash_next_index_insert` alone) and two fiber switches. A select
that waits on the thread's own stack still goes through an `async()`
task.

## 76. `Cairo\Sync\Mutex` and `Semaphore`: a lock that is free costs no PHP call

[cairophp/cairo#319](https://github.com/cairophp/cairo/pull/319)

**Why.** The tasks of a thread change places at a wait, so a step that
waits in the middle needs a lock, and the new concurrency API has Go's:
`Mutex`, `Semaphore`, `Once`, `Cond`. The question for this log is what a
lock costs, since code takes one on every pass through the step it
guards, and nearly always finds it free.

**The change.** The state of a mutex and of a semaphore is C, in the
class each extends, as a channel's is: the free permits, who holds how
many, and the waits in the order they came. A lock that is free is one
internal method and no wait. A task that ends with a lock has it given
back from C, because a request stopped at its deadline runs no `finally`.
`Once` and `Cond` are PHP on the mutex.

**Options.** A mutex written in PHP on a `Channel` of one place: 54 ns
for lock and unlock against 27, and it has no owner, so nothing gives it
back for a task that is gone, and no order for a semaphore's waits that
ask for several permits. A lock kept in Go: every `lock()` and `unlock()`
would be a call into Go, 95 to 115 ns each on the fastest way this log
has for one (step 37) against 27 for the pair, and the wait would still
park its fiber in C. Giving a task's locks back from PHP (`Context::finish()`):
a PHP call for every task, where the hook in C is a load and a branch.

**Measured.** Cloud VM, 4 CPUs, PHP 8.6.1, one PHP thread, PHP as a
library, a script of `cairo php`. Instructions by callgrind, times the
best of five rounds.

| Operation | Instructions | Time |
|---|---:|---:|
| `lock()` + `unlock()`, free, with the loop around them | 539 | 27 ns |
| `with(fn)` of a closure that does nothing | 882 | 52 ns |
| `acquire()` + `release()` of a semaphore | | 31 ns |
| A lock handed between two tasks that wait for it (unlock, the grant, one switch) | 2,057 | 222 ns |
| For scale: a channel round trip between two fibers (two switches) | 3,523 | |
| A mutex in PHP on `Channel(1)`, lock + unlock | | 54 ns |

What it costs the code that takes no lock: a task of `go()` with a
`WaitGroup` was 11,630 instructions and is 11,750. The 120 are the look
for locks to give back at the two places where a fiber lets go of its
context (35 in the hook itself).

**Not done, named for later.** Locks, maps and counters that all threads
share, by a name: the next step, where the cost that counts is the copy
of a value between threads.

## 77. `Cairo\Sync\Atomic` and `Cairo\Sync\Map`: shared values without an operation (candidate 104)

**What.** The first two things that every PHP thread of a server shares
by a name: an integer (`Atomic::named('hits')`, on Go's `atomic.Int64`)
and a map (`Map::named('rates')`, on Go's `sync.Map`). A PHP thread has
its own memory, so what is shared lives in Go, and a value crosses as a
copy. Each call is one small step in Go, so what it costs is the way
there. The first build went through `Go::callNow()`, the way every
operation of Cairo's PHP takes: a PHP array for the arguments, its
encoding, the op registry, an answer decoded into a PHP value. The second
is two C functions of their own (`cairo_atomic()`, `cairo_shared()`):
an atomic's integers cross as they are, and a map's key and values as
the bytes of each, one behind the other in one buffer, with the answer
written into room on the caller's stack.

**Options.** Shared memory and atomics by hand in C: about 20 ns an
operation, and a map, its memory and its locks of our own to keep right;
Mohamed's decision is Go for what is shared and C for a thread's own
locks. Go's `sync.Map` against a map of our own under a `RWMutex`: the
standard type, made for keys that are written once and read by many,
which is what a shared cache is. Values kept as their bytes against
decoded Go values: Go never reads a value, so the bytes are compared and
handed back as they came. `serialize()` against JSON for what is no
scalar: an object stays an object and an array keeps its keys' types.

**Measured.** Cloud VM, 4 CPUs, PHP 8.6.1, a script of `cairo php`, the
best of seven rounds of 200,000 calls; an empty closure call is 12 ns of
each number.

| Call | Through `Go::callNow()` | Direct |
|---|---:|---:|
| `Atomic::load()` | 380 ns | 92 ns |
| `Atomic::add()` | 423 ns | 105 ns |
| `Atomic::named()` + `add()` | 448 ns | 126 ns |
| `Map::load()`, an integer | 725 ns | 217 ns |
| `Map::store()`, an integer | 986 ns | 352 ns |
| `Map::load()`, a small array | 1,093 ns | 563 ns |
| `Map::store()`, a small array | 1,342 ns | 731 ns |
| `Map::compareAndSwap()` | 900 ns | 317 ns |

An atomic is now at the floor this log has for a call into Go (95 to
115 ns, step 37). A map's array pays PHP's `serialize()` and
`unserialize()` on top, about 350 ns of the 563 and 731.

**Not done, named for later.** A value kept decoded for the thread that
stored it (a second `load()` of the same bytes would skip
`unserialize()`): only worth it for a page that reads one large value
many times. Channels and locks by a name: the next steps.

## 78. `Channel::named()`: a channel that every PHP thread shares

**What.** `Channel::named('jobs', 64)` is the same channel for every PHP
thread of a server: a channel of Go's (`chan []byte` of that capacity),
so the order, the meeting of a sender and a receiver with no capacity and
who is woken are Go's own. A step that can go at once (a value that is
there, a place that is free, the other side waiting in Go) is the direct
call of step 77. Only a step that has to wait is a Go operation, so the
wait is its fiber's and ends with its context.

**Options.** A queue of our own in Go under a mutex, with a list of the
waits: more code for what Go's channel already does, and its fairness
would be ours to get right. Every step as an operation: 380 ns and up for
a step that never waits. The waiting operations registered as fiber
operations as well as plain ones: a plain operation's result is dropped
when its context has ended, and a value that the operation took off the
channel in that moment would be lost (the test takes 300 jobs with waits
of 2 ms and wants every one once). The try steps straight from C, with no
PHP function between (candidate 105): about 90 of the 310 ns of a step
for a scalar; not built, the PHP function is where a value that is no
scalar is serialized.

**Measured.** Cloud VM, 4 CPUs, PHP 8.6.1, a script of `cairo php`, the
best of seven rounds.

| Pair | A thread's own channel | A named channel |
|---|---:|---:|
| `send()` + `recv()` with room, an integer | 48 ns | 565 to 625 ns |
| `send()` + `recv()` with room, a small array | 51 ns | 1,120 to 1,380 ns |
| `trySend()` + `tryRecv()` | 123 ns | 690 to 800 ns |
| A round trip between two tasks, no capacity | 394 ns | 21,100 to 25,900 ns |

The ranges are three runs of the script on a machine whose runs differ.
A step with room is 280 to 310 ns: the direct call into Go (about 100 ns)
and the one PHP function that C calls for every method of a shared
channel. The last line is two tasks of ONE thread that hand a value back
and forth through Go: each side is asleep when the other answers, so each
hand-over pays the wake-up of a thread, which is this log's 12 to 13 µs.
Between two threads that are both at work the same hand-over finds its
thread awake. A channel between the tasks of one thread stays the one
made with `new`: a name is for what crosses threads.

**Not built.** Candidate 105 above. A wait on a named channel is not
ended by a task's failure (`Context::fail()` ends what is parked on the
thread, and an operation in Go runs to its end): the docs say to give
such a wait a timeout.

## 79. Named locks, `Once::value()` and an `Atomic` of a float or a bool

**What.** `Mutex::named()`, `Semaphore::named()` and `Once::named()` are
one for every PHP thread of a server. Go has the permits and the line of
those that wait, the longest wait first. C keeps what it keeps for a
thread's own lock, which task of the thread holds how many, so `with()`,
the give-back of a task that ends and the order of a release are the code
of step 76, which then tells Go. A step that can go at once is one direct
call into Go, and only a wait is a Go operation. `Once::value()` returns
what its function returned, and a named one keeps that value in Go for
every thread. An `Atomic` holds an int, a float or a bool: its 64 bits
are the int, the float's own bits, or 1 and 0.

**Options.** The holds in Go as well, by task: a call into Go for every
question that C answers from a list today (whose is it, what does a task
still hold as it ends), and Go's rule that anybody may unlock would then
hold across threads; not taken, and a named lock is released on the
thread that took it. The whole lock in shared memory with atomics in C
(about 20 ns a step): the line of waits, its order and the release of a
request that died would be code of our own. A holder for each task
instead of each PHP request: more numbers drawn, and nothing gained,
because C already knows the task. The holders under a mutex: every step
of every thread took it; they are a `sync.Map`, read with no lock. A
table of atomics for each type: three name spaces for one class; the kind
goes with the step instead, and Go refuses a step of another kind.

**Measured.** Cloud VM, 4 CPUs, PHP 8.6.1, a script of `cairo php`,
several runs of 200,000 calls each; every line includes the call of the
closure that the loop makes (about 11 ns).

| Step | A thread's own | Named |
|---|---:|---:|
| `Mutex` `lock()` + `unlock()` | 41 to 52 ns | 280 to 370 ns |
| `Mutex` `with(fn)` | 62 to 99 ns | 335 to 390 ns |
| `Semaphore` `acquire()` + `release()` | 44 to 70 ns | 300 to 334 ns |
| `tryLock()` + `unlock()` | | 290 to 330 ns |
| `Once::value()` after the first call | 46 to 52 ns | 46 to 48 ns |
| A lock handed between two tasks of one thread | 750 to 950 ns | 12,200 to 16,000 ns |

| `Atomic` | int | float | bool |
|---|---:|---:|---:|
| `load()` | 104 to 116 ns | 97 to 108 ns | 103 to 109 ns |
| `add()` | 102 to 110 ns | 109 ns | |
| `swap()` | | | 110 to 127 ns |

The ranges are the runs of the script on a machine whose runs differ. A
named pair is two direct calls into Go (about 100 ns each) and C's own
list of who holds what. A named `Once` costs what a thread's own costs
once the thread has read the value, because each thread keeps its copy.
The last line of the first table is two tasks of ONE thread that take a
lock in turns with nothing else to run: each hand-over is a Go operation
and the wake-up of a thread that went to sleep, this log's 12 to 13 µs.
Two threads that are both at work find each other awake. A lock between
the tasks of one thread stays the one made with `new`: a name is for a
rule that is the server's. An `Atomic` costs the same for the three
types: the type is checked in C and the kind in Go, on values that are
there already.

**Not built.** A wait for a named lock is not ended by a task's failure,
as a named channel's is not: the docs say to give such a wait a timeout.
The try and the release straight from C with no direct call (the lock in
shared memory): the second option above.

## 80. `offload()`: a thread looks for what the other PHP thread sends back (candidate 99)

**What.** A job of `offload()` goes from its request thread straight to an
offload thread, and its result straight back. Each of the two hand-overs
woke a thread that had just gone to sleep: the request thread slept as soon
as it had sent the job, and the offload thread as soon as it had sent the
result. A PHP thread already looks at its inbox for 6 µs before it sleeps
when it gave Go something (steps 32 and 33). It now does the same when it
gave another PHP thread a job or a job's result, so two threads that pass
short jobs back and forth stay awake for each other.

A job's result comes when the job is done, not within the look, so a look
for every hand-over would burn 6 µs before every sleep of a thread whose
jobs are long (the prototype of the switch-cost study: jobs of 50 µs cost 5
to 12% more CPU). So a look for another PHP thread that caught nothing
leaves the next one out, then two, then four, up to 16, and a look that
caught something looks again next time. A thread of long jobs so looks for
one hand-over in 17.

**Options.** (a) Look after every hand-over to a PHP thread: the least
code, and the cost above for long jobs. (b) The back-off above: two bytes of
the thread, no clock read, nothing added to a job. (c) Predict from how long
jobs ran: the worker stamps the time it took a job, the result carries how
long the job ran, the sender keeps a moving average and looks only while it
is under half the look. Built and measured: it reads the clock twice a job
and adds a field to every result, and it was slower than (b) on the short
jobs it is for, because the average follows a change a few jobs late.
(b) was taken.

**Measured.** Cloud VM, 4 CPUs, PHP 8.6.1 native build, one request thread
and one offload thread, the `/ops` page of the switch-cost kit, 3 rounds
for each column (6 for the back-off); wall time and CPU time for a job, the
range of the rounds, in ns.

| Case | Before, wall | Before, CPU | Back-off, wall | Back-off, CPU | Job time, wall | Job time, CPU |
|---|---|---|---|---|---|---|
| `offload('strlen', 'x')`, one after the other | 26,142-26,644 | 26,094-26,685 | 2,670-3,526 | 4,805-5,942 | 3,763-4,389 | 6,677-7,511 |
| the same from 64 fibers at once | 2,603-3,022 | 4,405-4,935 | 1,985-2,193 | 3,858-4,563 | 2,165-2,320 | 4,430-4,631 |
| a job that computes 50 µs | 76,810-79,636 | 76,969-79,479 | 72,139-77,571 | 77,159-79,820 | 77,250-77,937 | 77,159-77,581 |
| a job that computes 500 µs | 559,477-567,979 | 540,500-544,078 | 551,968-565,789 | 537,109-545,516 | 563,308-572,303 | 540,672-549,484 |

The same under load: 2 request threads, `wrk` for 4 s, 2 rounds, a request
that makes `n` short jobs one after the other.

| Request | Connections | Before, req/s | Before, CPU µs/req | Back-off, req/s | Back-off, CPU µs/req | Job time, req/s | Job time, CPU µs/req |
|---|---|---|---|---|---|---|---|
| 1 job | 1 | 6,450-6,571 | 214.6-217.8 | 6,660-6,724 | 213.6-215.0 | not measured | not measured |
| 1 job | 4 | 22,032-22,282 | 101.1-102.5 | 21,203-21,908 | 103.6-107.1 | not measured | not measured |
| 1 job | 16 | 49,799-50,218 | 54.8-55.3 | 50,224-50,247 | 54.8 | not measured | not measured |
| 10 jobs | 1 | 1,913-1,929 | 560.1-571.2 | 3,102-3,122 | 430.7-430.9 | 2,730-2,834 | 462.2-470.7 |
| 10 jobs | 8 | 14,365-14,661 | 161.9-164.9 | 18,836-19,295 | 132.3-136.3 | 19,885-19,918 | 133.3-133.5 |

Short jobs in a row are what gains: a job costs a tenth of the time and a
fifth of the CPU, and a request of ten of them is answered 62% more often
on one connection. A lone job in a request gains nothing, because its
offload thread is asleep whatever the sender does, and loses nothing that
the noise of this machine shows (at 4 connections one round had 1 to 5%
more CPU). Jobs of 50 µs and 500 µs are within the rounds of each other.

**How it is held.** The tests' binary counts the looks that were left out,
that caught nothing and that caught something (`test/probe/look.go`):
of 40 jobs of 2 ms most looks are left out, and for 2,000 short jobs no
more than 16 are left out for each look that caught nothing, which holds on
a debug build under the address sanitizer too, where no look catches.

**Not built.** A request thread that looks for its own answer from Go
(candidate 102) is its own step.

## 81. The tables of the parked waits, and the clock of a wait (candidates 96 and 95)

**What.** A fiber that waits is written into two tables of its thread: by
the id of its wait, for whoever wakes it, and by its request, for whoever
ends the request's context. The second one was a hash table entry that the
first wait of a request added and its last wait deleted, and a fiber that
waits alone, as each side of a channel does, is the first and the last wait
of its request every time. A request's waits are now a list under a small
struct that stays in the table when the last wait has left, so the next
wait of the request finds it there (the one that was asked for last without
a lookup). The structs of requests that wait no more are dropped once they
are more than 64 and more than half of all of them.

A wait under a deadline also read the clock before it began, to throw at
once when the deadline was past: 25 ns here, twice for a round trip. It now
asks the reading that the thread took when the fiber got the thread, which
the time slices and the blocking detector already need. A fiber that
computed past its deadline since then begins its wait with a timer that is
due, and the thread's next turn ends it with the deadline's exception.
After a wait the clock is read as before.

Two smaller ones: the timer of a wait that ended early is taken off the
heap with it when it is the last of the heap's list (a leaf, so the heap
stays one), which is where the timer of a wait under one deadline that
began last is, and the loop hands the reading of the clock that it took for
its turn to the timers, which read it again.

**Options.** For the request's waits: (a) the table entry added and deleted
for each wait, as it was; (b) the struct that stays, with the sweep above:
one allocation for a request that waits, freed by the sweep or with the PHP
request; (c) a pointer to the list in the `Cairo\Context` object: no table,
but C would keep a pointer of its own in a PHP object, which the layer has
no owner for. (b) was taken.

For the deadline: (a) the clock, as it was; (b) the coarse clock
(`CLOCK_MONOTONIC_COARSE`, 4.5 ns here): its step is 4 ms on this kernel, so
a deadline would be seen up to 4 ms late, and a timer covers that anyway;
(c) the thread's own stamp: no read at all, and the timer covers the rest.
(c) was taken.

**Measured.** Cloud VM, 4 CPUs, PHP 8.6.1 native build. Instructions for a
round (callgrind, which does not count the kernel's clock code in the
vDSO), `cairo php` on one thread:

| Case | Before | After |
|---|---|---|
| A round trip between two fibers on a channel | 3,589.8 | 3,284.5 |
| The same in a context with a deadline | 3,755.5 | 3,471.3 |
| A sleep of no time among 64 fibers | 1,814.7 | 1,772.2 |

Of the round trip's 305, by function: `zend_hash_index_add_new` 96 to
none, `zend_hash_index_del` 216 to 114, `zend_hash_index_find` 52 to 36,
`begin()` 174 to 156, `unlist()` 80 to 62, and the check of the context 65
to 49. Under a deadline the clock is read twice a round trip where it was
read four times.

Wall time on the timing page of the switch-cost kit (`/ops`), a server with
one PHP thread, five rounds of each binary in turn, each round's ns for one
operation, sorted:

| Case | Before | After |
|---|---|---|
| Round trip | 301, 304, 354, 365, 368 | 278, 278, 279, 301, 344 |
| Round trip under a deadline | 357, 361, 423, 428, 451 | 292, 293, 317, 352, 366 |
| Sleep among 64 fibers | 190, 193, 217, 228, 232 | 185, 187, 194, 206, 234 |
| Sleep among 64 fibers under a deadline | 235, 239, 268, 277, 289 | 209, 210, 234, 236, 260 |

The machine is noisy (the rounds of one binary differ by a fifth), so the
instruction counts are the measure and the times only say that they go the
same way.

**How it is held.** `test/late_waits_test.go`: a `recv()`, a `send()`, a
sleep, a `select()` and a `lock()` that begin 20 ms past their deadline all
throw the deadline's exception within 15 ms, in a script and in a server
with time slices and without; 300 requests that each wait once, one after
the other on one thread, and then 50 that sleep 300 ms together; and
sleepers of 1 to 20 ms that wake in order and never early while 2,000
round trips under the same deadline put timers on the heap and take them
off. The fatal-error tests of a wait that begins hold as before: a wait is
still written into the tables last.

**Not taken, with what was measured.**

- *The resume stamp without a clock read.* Each fiber that gets the thread
  is stamped with the time (`cairo_loop_resumes()`), which is the other two
  clock reads of a round trip. A throwaway build that did not read the clock
  there ran the round trip in 3,407.0 instructions against 3,589.8, and each
  read is 25 ns that callgrind does not count. Every way to drop the read
  makes the stamp wrong: the coarse clock is up to 4 ms off where a time
  slice is 5 ms, so a slice could end after 1 ms and the blocking detector
  would name the wrong fiber; one stamp shared by the fibers of a hand-off
  chain blames the last fiber for the time of the first; a counter of turns
  says that a fiber changed but not since when, which the slice's timer
  needs. `rdtsc` is 14 ns here against 25, for code of one architecture.
  Left as it is.
- *The table of waits by id.* It is still 258 of the round trip's 3,284
  instructions (`zend_hash_index_add` 108, `zend_hash_index_del` 114,
  `zend_hash_index_find` 36). A table of slots with the slot's number in the
  id would be a hash table written by hand, for ids that must stay unique
  for the thread's life (a timer left behind names its wait by id), and a
  pointer in the place of the id would let a late wake-up write to a stack
  that is gone. Not built.

## 82. A request that looks for its own answer (candidate 102)

**What.** The answer of a request crosses three parties that sleep. The PHP
thread queues it for Go and writes a descriptor. One goroutine, which
waits on that descriptor in Go's poller, wakes, takes the queue and sends
the answer to the channel of the request. The request's goroutine wakes
from that channel. On a server with one request in flight every one of
them is asleep when its turn comes, and a small page spent a third of its
time there.

The goroutine of a request now does not sleep at once. For up to 50 µs it
has the place of the collecting goroutine: it reads where the queue begins
straight from C's memory, hands on whatever is there by the same loop the
collecting goroutine runs (its own answer, and any other message), and
then gives the place back. No thread writes the descriptor meanwhile, so
the collecting goroutine sleeps through it.

Three rules keep it to where it pays:

- Only the one call in flight looks: no other call on its thread, and none
  on any other request thread.
- Only while two CPUs are free beside the threads that run PHP: the
  goroutine that looks keeps a CPU busy.
- A look that caught nothing leaves the next one out, then 2, 4, up to 16.
  A look that caught its answer starts again from none.

A request that waited for a thread in C's queue never looks.

**Options.** (a) As it was. (b) The look above, with the engine-wide rule:
taken. (c) A look for every call that is alone on its thread, whatever the
other threads hold: more answers at two connections, a worse tail at four.
(d) (b), ending the look as soon as another call's answer was handed on:
no gain. (e) `runtime.Gosched()` in the spin: no gain. (f) One cgo call for
each turn of the spin, with no read of C's memory from Go: about 5% more
CPU a request at four connections. (g) No rule about free CPUs: slower on
a machine of two CPUs. (h) A look of 20 µs caught too few answers, and one
of 100 µs no more than 50.

**Measured.** Cloud VM, 4 CPUs, PHP 8.6.1 native build, wrk pinned to one
CPU, medians of 4 rounds of 3 s. "Off" and "look" are ONE binary with a
switch that only the measuring build has, because two builds of the same
code differ by up to 6% here.

A page that only prints, 4 CPUs, 2 PHP threads:

| Connections | | Requests/s | Median | 99th pct | CPU a request | Thread sleeps a request |
|---|---|---|---|---|---|---|
| 1 | off | 9,956 | 94 µs | 198 µs | 146.9 µs | 7.35 |
| 1 | look | 14,611 | 64 µs | 156 µs | 106.0 µs | 4.58 |
| 2 | off | 18,724 | 102 µs | 229 µs | 97.3 µs | 3.92 |
| 2 | look | 21,216 | 85 µs | 276 µs | 87.9 µs | 2.92 |
| 4 | off | 31,278 | 121 µs | 318 µs | 71.0 µs | 2.48 |
| 4 | look | 32,716 | 114 µs | 323 µs | 69.7 µs | 2.30 |
| 16 | off | 75,242 | 190 µs | 774 µs | 37.8 µs | 0.61 |
| 16 | look | 74,860 | 194 µs | 694 µs | 37.7 µs | 0.67 |

A page of about 200 µs of PHP (tasks and a channel), same server:

| Connections | | Requests/s | Median | CPU a request |
|---|---|---|---|---|
| 1 | off | 2,352 | 402 µs | 475.5 µs |
| 1 | look | 2,414 | 393 µs | 471.9 µs |
| 4 | off | 8,532 | 464 µs | 285.7 µs |
| 4 | look | 8,640 | 456 µs | 285.6 µs |
| 16 | off | 8,386 | 1.91 ms | 286.0 µs |
| 16 | look | 8,340 | 1.93 ms | 291.1 µs |

Smaller and larger servers, the page that only prints:

| Server | Connections | | Requests/s | Median | 99th pct | CPU a request |
|---|---|---|---|---|---|---|
| 2 CPUs, 2 threads | 1 | off | 11,235 | 86 µs | 158 µs | 110.7 µs |
| 2 CPUs, 2 threads | 1 | look | 11,288 | 86 µs | 154 µs | 110.8 µs |
| 2 CPUs, 2 threads | 4 | off | 30,975 | 123 µs | 568 µs | 56.2 µs |
| 2 CPUs, 2 threads | 4 | look | 31,144 | 122 µs | 452 µs | 55.5 µs |
| 1 CPU, 1 thread | 1 | off | 14,994 | 65 µs | 628 µs | 57.9 µs |
| 1 CPU, 1 thread | 1 | look | 14,563 | 68 µs | 710 µs | 60.7 µs |
| 4 CPUs, 4 threads | 1 | off | 10,427 | 92 µs | 159 µs | 141.8 µs |
| 4 CPUs, 4 threads | 1 | look | 15,142 | 62 µs | 128 µs | 101.6 µs |
| 4 CPUs, 4 threads | 4 | off | 33,368 | 114 µs | 254 µs | 69.3 µs |
| 4 CPUs, 4 threads | 4 | look | 32,396 | 114 µs | 324 µs | 72.0 µs |
| 4 CPUs, 4 threads | 16 | off | 74,038 | 192 µs | 766 µs | 40.6 µs |
| 4 CPUs, 4 threads | 16 | look | 72,002 | 198 µs | 750 µs | 41.8 µs |

On one and two CPUs the rule about free CPUs lets nothing look, so the two
columns are the same code path and their difference is the noise of this
machine (3% on one CPU). With 4 threads at 4 and 16 connections the rounds
of one column spread wider than the columns differ (16 connections: 68,799
to 77,294 with the look, 72,254 to 74,700 without).

**What it costs.** The tail at a few connections. A request that is alone
for a moment looks, another request comes in during the look, and its
answer is handed on by a goroutine that then goes on looking. At two
connections the 99th percentile was 229 µs without the look and 276 with
it, and with 4 threads at four connections 254 and 324, for the same or
more answers a second.

**The rules, measured.** Same server (4 CPUs, 2 threads), the page that
only prints:

| Rule | 2 connections, requests/s | 4 connections, 99th pct |
|---|---|---|
| No look | 19,692 | 261 µs |
| (c) every call alone on its thread | 22,020 | 356 µs |
| (b) the one call in flight | 21,340 | 308 µs |

(d) against (b), 6 rounds: two connections 20,851 against 21,431 requests a
second, four connections 32,946 against 32,166 (no look: 18,939 and
32,250).

(g), 2 CPUs with 2 PHP threads, one connection, 6 rounds: 11,037 requests a
second on the build before this step, 10,926 with the look switched off,
10,827 with the rule and 10,191 without it.

**Tests.** `internal/core/look_test.go` has the back-off and the rule of
the free CPUs. `test/look_test.go` asks a server for 400 answers one after
another and 400 at once, short ones and ones of 2 KiB and more, which Go
is lent, while its threads are replaced every 60 requests, in the three
modes, and a server built with Go's race detector passes it.

## 83. What the race detector costs (`cairo serve --race`)

**What.** Not a cut: a new tool for development and CI, and its price. With
`--race` the server watches every use of a static property of the app's
classes and logs two mistakes that requests of one thread make with them
(cairophp/docs, `races.md`). It puts a handler of its own in front of PHP's
for the 14 opcodes that use a static, and PHP's JIT refuses to run beside
such handlers, so the JIT is off too. A server that is started without it
registers none of them.

**Options.** (a) Handlers for the opcodes: taken. Every use is seen, with
its line. (b) Comparing the statics at each fiber switch: no line, and a
read is not seen at all. (c) Rewriting the app's code as it is loaded: a
parser for every PHP version.

**Measured.** A Symfony 7.4 app (Twig, validator, serializer) on
symfony-runtime in fiber mode, whose pages compute and wait for nothing,
in a cloud VM with 4 CPUs, PHP 8.6.1, one binary. 7 rounds, the three
servers in turn in each round, medians.

| Page | Server | Requests/s | CPU a request |
|---|---|---|---|
| HTML | default | 13,179 | 259 µs |
| HTML | JIT off | 11,046 | 313 µs |
| HTML | `--race` | 10,081 | 346 µs |
| JSON | default | 11,742 | 287 µs |
| JSON | JIT off | 10,408 | 332 µs |
| JSON | `--race` | 10,046 | 336 µs |

So 17 to 34% more CPU than the default, of which the watching itself is 1
to 11% and the rest is the JIT. The rounds of one server spread widely (at
worst 312 to 389 µs), so the two numbers for the watching say "little" and
not more. They are from the build before the last fix, which changed the
first use of a class's statics on a thread and no later one.

**False reports.** The same app with a wait in its controllers, 32
connections for 36 s: 248,000 requests, none reported, memory between 116
and 117 MB. With a race written into its controller, that race is reported
with its three lines and the server ends with status 66.

That is this app, and no proof for others. A review found correct code that
was reported: a task that sets a static and uses it at each step (a locale,
a tenant), with waits between the steps, also under a `Mutex`. That is fixed.
What stays is a read, a wait and an assignment that has nothing to do with
what was read: the detector cannot see what a value was made of. With the
fix the Symfony app was asked 265,000 times at 16 connections, none was
reported, and the CPU of a request was 345 µs before it and 345 after for
the page, 358 and 375 for the API (the runs of one binary were up to 12%
apart).

## 84. What it costs to see that a request is stuck

**What.** Not a cut: a request whose tasks all wait for one another is now
ended with an error that names the places (Go's "all goroutines are
asleep"). This is what the waits and the check cost.

**How it is known.** A wait that only another task can end says what it
waits for, in the frame of the function that parks the fiber. The thread's
loop looks once a second at most, and only while such a wait is there. A
request that slept through a whole look is checked: every reference is
followed from its sleeping fibers and counted, as PHP's cycle collector
does.

**Measured.** Instructions a round (callgrind, cloud VM, PHP 8.6.1), before
and after:

| Script | Before | After |
|---|---|---|
| Channel round trip between two fibers | 3,302 | 3,406 |
| `go()` and a channel | 11,245 | 11,209 |
| `go()` and `WaitGroup::wait()` | 18,436 | 19,349 |
| `async()` and `await()` | 10,940 | 10,917 |
| Sleep among 64 fibers | 1,755 | 1,816 |
| Lock and unlock | 564 | 560 |
| `select()` with two cases | 11,750 | 11,812 |

Of the channel's 104 about 18 are this change and the rest is Go's runtime,
which differs from run to run. The `WaitGroup` pays for another change that
came with it: `wait()` asks after its wait whether a task of the request
failed (cairophp/cairo#323).

An `await()` that has to wait says what it waits for since a review of the
change found that tasks which only wait for one another's end were never
seen: 57 ns more (1,765 to 1,822 ns a task, the best of 7 rounds). One whose
task is over costs the same.

The check itself: 0.2 to 0.9 ms for a stuck request of a Symfony app that
had rendered a page (1,500 to 4,200 values). A request that waits for
another one on purpose is checked after 1 s, 2, 4 and then every 64 s.

## 85. What it costs to watch the properties of shared objects

**What.** Not a cut: the race detector (step 83) now watches the properties
of objects that more than one task uses, beside the statics. This is what
that adds, with `cairo serve --race` alone. Without the flag none of it runs.

**How it stays affordable.** A page uses object properties many times more
often than statics, and nearly all of those objects are the request's own.
The detector first asks whose an object is, by its number in a list, and
notes nothing for one that a single task has.

**Measured.** CPU microseconds a request, a Symfony app (Twig, validator,
serializer) without waits, medians of 3 interleaved rounds of 2 s, cloud VM
with 4 CPUs, PHP 8.6.1:

| Server | Page | API |
|---|---|---|
| Default (the JIT is on) | 257 | 282 |
| The JIT off, no detector | 332 | 348 |
| The detector with statics alone | 352 | 356 |
| The detector with statics and objects | 515 | 495 |

So a page takes about twice the CPU of a server without the detector, and
about 1.5 times the CPU of the detector with statics alone.

**One cut inside it, kept.** A read looked for its request's own note before
it had asked whether any request had ever set the property. Asked in the
other order, a page took 574 us and not 617, the API 631 and not 642
(4 rounds, in a set where the machine was slower).

**False reports.** The Symfony app under load with waits: over 59,000
requests, 13.9 million uses of a property, none reported, memory flat at
105 MB. An app on Slim with PHP-DI, Twig and Monolog, and one Symfony kernel
that all requests share: only the mistakes that were planted are reported.

Those are the apps that were measured. A review found correct code that was
reported here too, a service that sets what it uses at each step (step 83),
and it is fixed: 184,000 requests of the Symfony app then, none reported. The
fix adds nothing that shows: the page 577 us before it and 573 after, the API
607 and 602 (means of 3 rounds, on a day when the machine was slower than in
the table).

## 86. What `defer()` costs

**What.** Not a cut: `Cairo\defer($fn)` runs a call when the function it is
written in ends, as in Go, also where a request is stopped at its deadline
and PHP runs no `finally`. PHP's compiler writes the call as one on an
object that a hidden variable of the function holds, and gives the function a
`finally` that runs the calls. Where PHP runs no `finally` the object's
destructor does. This is what a function pays that defers, and what PHP's
compiler pays for the look at each file.

**Measured.** Nanoseconds a call of a function that returns its argument,
the best of 9 rounds of 300,000, cloud VM with 4 CPUs, PHP 8.6.1:

| The function | Interpreter | opcache and its JIT |
|---|---|---|
| Nothing to clean up | 37 | 25 |
| `try` and `finally` around it | 57 | 56 |
| An object made for its destructor | 266 | 244 |
| One `defer()` | 363 | 317 |
| One `defer()` with an argument | 611 | 512 |
| Three `defer()` | 769 | 700 |

So the first `defer()` of a call costs about 0.33 us, and each one after it
about 0.2. The first version had the destructor alone, which let the
function's parameters go before its deferred calls ran, and cost more: one
`defer()` 408 and 360, three 812 and 747, in the same run. A file, a lock or a query costs more than that, and a loop that
runs a million times a second is no place for it. A function that defers
nothing runs the code it ran before.

**Compiling.** The 1,984 PHP files (8.1 MB) of a Symfony app's vendor
folder, medians of 12 rounds in random order: 519 ms before and 521 with the
change, which is the noise. A file without the word `defer` is only searched
for it, and 20 of these files have it.

**Not built.** The object could be a class in C instead of PHP (candidate
106): it would save three PHP calls for a `defer()`. Not measured.

## 87. A named lock that two threads want: one place in line for a thread, and a free lock is nobody's

**What.** `Mutex::named()` (step 79) fell apart as soon as two PHP threads
wanted one lock at the same time: a page that takes it 200 times was
answered 81 times a second on two threads, and 11,700 times on one (medians
of 3 rounds of the same run).
`Semaphore::named()` and `Once::named()` are the same code.

**Why.** A lock convoy. Every wait had a place of its own in one line in Go,
and a release gave the lock to the first of them, whose thread slept or was
busy with something else. Counters in Go showed the lock held by nobody who
ran for 35 to 78 us at each hand-over; whoever asked meanwhile joined the
line, so it never ended: of 64 requests 61 to 63 stood in it all the time.
46 to 79% of the hand-overs went to a task of the thread that had just
released the lock, and went through a goroutine and the thread's inbox all
the same.

**The change.** A thread has one place in Go's line, and its tasks wait on the
thread, in C, in the order they came. Permits that were released are nobody's
until somebody takes them: the thread that released them goes on and may take
them again, and the thread that is called takes them when it comes. A thread
that came for nothing after 1 ms in the line has them kept for it, which is
the rule of Go's own `Mutex`. So the order is strict among the waits of one
thread, and between threads nobody is passed for much longer than that.

**Options.** Go's rule alone, with a place for each wait: measured before this
step, and it changed nothing, because the first in line had always waited for
more than 1 ms. One place for a thread, with a release that gives the lock to
the thread's next task at once: 200 locks 3,418 requests a second, where the
fix had 10,151 in the same runs, because each lock was then a fiber switch.
The time that others may pass a thread: 0, 0.1, 1 and 10 ms are the same on
four of five pages, and with 40 us of PHP in the lock 0 is 8% slower than
1 ms (6 rounds).

**Measured.** Cloud VM with 4 CPUs, server on 2 and wrk on the other 2, PHP
8.6.1, JIT off, 64 connections, medians of 3 rounds of 2 s, the two binaries
in turns. Requests a second, and the 99th percentile.

| Fiber mode, 2 threads | Before | After |
|---|---:|---:|
| No lock | 40,859 (4.0 ms) | 41,602 (3.9 ms) |
| 1 lock | 11,230 (8.3 ms) | 40,310 (4.1 ms) |
| 10 locks | 1,692 (43 ms) | 36,507 (4.6 ms) |
| 200 locks | 69 (724 ms) | 9,656 (30 ms) |
| 40 us of PHP in the lock | 7,680 (27 ms) | 13,698 (12 ms) |
| A short lock, then 2 ms of PHP | 697 (125 ms) | 785 (97 ms) |
| 1 ms of sleep in the lock | 792 (97 ms) | 846 (85 ms) |
| `Semaphore` of 8, 1 ms of sleep in it | 6,410 (13 ms) | 6,793 (20 ms) |
| `Semaphore` of 2, short | 41,227 (4.8 ms) | 40,751 (4.7 ms) |

| 16 threads | Isolated, before | Isolated, after | Classic, before | Classic, after |
|---|---:|---:|---:|---:|
| No lock | 22,578 (6 ms) | 21,929 (6 ms) | 4,796 (26 ms) | 4,766 (26 ms) |
| 1 lock | 7,577 (11 ms) | 21,352 (6 ms) | 2,487 (31 ms) | 4,902 (51 ms) |
| 10 locks | 1,212 (56 ms) | 18,233 (7 ms) | 843 (86 ms) | 4,843 (51 ms) |
| 200 locks | 90 (735 ms) | 9,199 (35 ms) | 62 (521 ms) | 3,221 (60 ms) |
| 40 us of PHP in the lock | 6,007 (14 ms) | 11,963 (19 ms) | 1,966 (37 ms) | 3,179 (55 ms) |

On one thread nothing changed (200 locks 11,655 requests a second before and
12,253 after, one lock 45,651 and 45,536), and a lock that is free costs the same (about
0.27 us for lock and unlock on that day, before and after). Two tasks of one
thread that take a named lock in turns: 6.6 us a hand-over to 1.8 (a lock made
with `new`: 0.95).

**What it costs.** The slowest requests of some pages are slower, although
the page as a whole is faster: classic mode with one lock (99th percentile 31
to 51 ms), 40 us of PHP in the lock in isolated and classic mode, and the
semaphore of 8. The order between threads is no longer strict.

**What stays.** A lock lets one in at a time: what waits 1 ms in it is done at
most 1,000 times a second. A counter is an `Atomic`, not a number behind a
`Mutex`. A task that fails now ends its request's wait for a named lock, which
step 79 had left out.

## 88. A request's superglobals, built where its code first uses one

**What.** From Cairo 0.21.0 on a request in fiber mode has `$_GET`, `$_POST`,
`$_COOKIE`, `$_SERVER`, `$_FILES` and `$_REQUEST` of its own. Every request
paid for them, also one whose handler reads only the `Request`: it was the
largest part found of what the light pages lost against 0.20.0 (plain hello
13% of its requests a second, released binaries). Now a request begins with
its event alone, and the six arrays are built where its code first uses one
(cairophp/cairo#369).

**How.** PHP has no hook for the first use, because compiled code reads a
superglobal straight from the table of globals. So the compiler writes
`$_GET` as `$GLOBALS[\cairo_superglobal('_GET')]`, which has the same opcode
and one call of an internal function in front.

**Options.** A note per thread that some code names a superglobal does
nothing for frameworks, which all do. An observer of each function costs
every call. Handlers for the opcodes turn the JIT off. Arrays that are only
cheaper to make are still made for a request that reads none.

**Measured.** Cloud VM with 4 CPUs, server on 2 and wrk on the other 2, 2 PHP
threads, one PHP 8.6.1 for all three builds, no compiler profile, all servers
up at once and loaded for 1 s in turn, 16 or 24 paired rounds. CPU for a
request, with the 95% interval of the difference in brackets, and requests a
second, against the version before.

| Page | CPU before | Difference | Requests a second | 0.20.0 against before |
|---|---:|---:|---:|---:|
| Plain hello | 26.8 us | -1.7 us [-1.9, -1.7] | +7.7% | +13.7% |
| Plain MySQL | 43.1 us | -4.2 us [-4.6, -3.8] | +12.6% | +19.2% |
| Symfony hello | 85.2 us | -5.4 us [-7.3, -3.2] | +7.4% | +11.3% |
| Symfony posts | 242 us | -5.7 us [-7.3, -3.6] | +2.3% | +5.0% |
| Laravel hello | 580 us | -1.0 us [-5.2, +5.4] | +0.2% | left out |
| Laravel users | 1,314 us | +8.0 us [-5.3, +21.1] | -0.7% | +1.5% |

So about half to two thirds of the loss is back. The 0.20.0 built for this
was 18% slower than the version before on Laravel hello, where the released
binaries were level, so its number is left out.

A handler that reads `$_GET` costs the same as before: +0.3 us of 30 in fiber
mode, -0.5 of 32 in isolated and +2.9 of 470 in classic, all inside the noise
of 8 rounds.

**Compiling.** The compiler looks through each file for the six names. The
2,854 PHP files (13.4 MB) of a Symfony app's vendor folder, medians of 12
rounds in turns: 627 ms before and 638 with the change, once for a start of
the server.

**Left.** A plain hello is still 1.4 us from 0.20.0 in these builds. Part of
it is what every request of fiber mode has for PHP's own way to answer (its
headers, its status, the page that `echo` writes). Not split further.

## 89. A request in fiber mode costs what it cost in 0.20.0 again

**What.** After step 88 main was still behind 0.20.0 on light pages. This
counts a request's instructions on the PHP thread, function by function, on
both versions, and takes off what 0.21.0 added (cairophp/cairo#373).

**How.** A single-stepper (ptrace) ran one PHP thread of a server under load
and counted each function's instructions for a request. Plain hello: 31,010
in 0.20.0, 37,212 on main, 23,108 now. Plain MySQL: 44,602 in 0.20.0 and
40,706 now.

- The headers cross as one packed string, read where code asks for one. An
  array of arrays was made of them for every request.
- No closure around a handler, fewer PHP calls around it, and the kept state
  of the request that ended is the next one's.
- The memory limit of a request is PHP's to hear only when it changed.
- The keys of an event are strings that PHP keeps.
- SQLite is on the default non-blocking list, and PDO's methods belong to
  every driver, so each PDO call of a MySQL page compared class and driver
  names: about 1,500 instructions a request. The last driver is remembered.

**Measured against 0.20.0** (cloud VM with 4 CPUs, server on 2 and wrk on the other 2, 2 PHP threads, a browser's headers, one PHP 8.6.1 for all builds and no compiler profile, all servers up at once and loaded for 1 s in turn). CPU for a request with its 95% interval, and requests a second:

| Page | main | this |
|---|---|---|
| Plain hello | +1.3 us [+0.6, +2.0], -0.9% | -0.7 us [-1.1, -0.3], +0.7% |
| Plain MySQL | +3.4 us [+2.6, +4.1], -5.1% | +0.0 us [-0.6, +0.6], +0.7% |
| Symfony hello | -1.2 us [-5.8, +3.4], +1.9% | -8.5 us [-9.3, -7.8], +7.6% |
| Symfony posts | +33 us [+4, +63], -4.4% | -14 us [-37, +9], +2.3% |

Laravel is level. One start of a server can differ from the next by more than 25% there, so a second copy of 0.20.0 ran beside the first. Laravel users over 8 starts: this -1.7%, the second copy of 0.20.0 -2.1%. Laravel hello over 6 starts, each against this build: 0.20.0 +3.8%, its second copy +0.4%. With the JIT off (4 starts) this build is +2.2% on hello and +6.8% on users, inside the noise.

**Left.** Fewer instructions than 0.20.0 and about the same CPU on the plain
pages: most of a light request is the kernel's network code and Go's HTTP
server, which this does not touch. PHP with the release's compiler profile
was not measured here.
