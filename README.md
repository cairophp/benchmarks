# Cairo benchmarks

[Cairo](https://github.com/cairophp/cairo) against the other ways to serve PHP: nginx + PHP-FPM, FrankenPHP in
worker mode, RoadRunner and Swoole, with plain Go net/http as a ceiling. Every
server runs the same PHP (`apps/workload.php`) on PHP 8.5.12 with opcache on and
JIT off; only the way each one runs it differs.

This repository sits next to a checkout of
[cairophp/cairo](https://github.com/cairophp/cairo) (`../cairo`, or set
`CAIRO_REPO`): the binary under test is built there, and the gRPC cases use
its greeter example.

```sh
make -C ../cairo static                   # ../cairo/dist/cairo
PATH=/path/to/wrk-and-ghz:$PATH ./run.sh  # or: ./run.sh cairo swoole
WORKERS=64 CASES="sleep curl" ./run.sh fpm frankenphp roadrunner   # other settings
./ab.sh old/cairo new/cairo               # two Cairo builds, alternating
```

`run.sh` needs Docker, `wrk`, `ghz`, Go, and the `cairo-pg` / `cairo-mysql`
containers from Cairo's AGENTS.md. It seeds a 1000-row `bench_items` table in
both, builds the competitor images (`apps/*/Dockerfile`), and writes
`results/raw.csv` (every run) and `results/results.md` (medians).

[IMPROVEMENTS.md](IMPROVEMENTS.md) lists each performance change made from
these benchmarks, why, and Cairo's numbers after each one.

`coreops/run.sh cairo` measures what each operation of Cairo's core costs
(a sleep, a channel hand-over, `async()`, a Go operation, `offload()`) inside
one request on an idle server, and `coreops/compare.py` compares the runs of
two binaries.

`real/rounds.sh` measures a request shaped like an application's (a
browser's headers, two MySQL queries, a JSON answer; also uploads, large
answers and a cached page) under several binaries or settings in rotating
rounds, and `real/rounds.py` compares them.

## Cases

| Case | What one request does | wrk connections |
|---|---|---:|
| hello | return `Hello, World!` | 64 |
| json | `json_encode` a small array | 64 |
| cpu | recursive `fib(20)` in PHP, about 1 ms | 64 |
| cpu-cached | the same behind `->cache(ttl: 60)` (Cairo only) | 64 |
| sleep | `usleep(20000)` | 256 |
| curl | curl GET to a Go upstream that answers after 20 ms | 256 |
| pgsql, mysql | PDO prepared `SELECT ... WHERE id = ?` on a random row | 64 |
| pgsql-slow, mysql-slow | PDO query that takes 10 ms in the database | 256 |
| mysql-slow-cached | mysql-slow behind `->cache(ttl: 1, staleWhileRevalidate: 10)` (Cairo only) | 256 |
| grpc-unary | `SayHello`, ghz, 4 connections, 64 concurrent | – |
| grpc-stream-100 | `CountUp` server streaming 100 replies (Cairo only) | – |
| grpc-slow-20ms | `SlowHello`, a 20 ms `Cairo\sleep()` (Cairo only) | – |

## Setup

| Server | Version | Concurrency model and config |
|---|---|---|
| Cairo | static `dist/cairo`, PHP 8.5.12 | 4 PHP threads, a fiber per request; PDO through `Cairo\Pool` (10 per thread), curl handles pooled |
| nginx + PHP-FPM | nginx 1.29, php:8.5.12-fpm | `pm = static`, 40 children, persistent PDO, nginx 4 workers over FastCGI TCP |
| FrankenPHP | 1.13.5, PHP 8.5.12 | worker mode, 40 workers |
| RoadRunner | 2025.1.15, php:8.5.12-cli | 40 HTTP and 40 gRPC workers, PSR-7 (nyholm), ext-protobuf |
| Swoole | 6.2.5, PHP 8.5.12 | `SWOOLE_BASE`, 4 workers, coroutines with `SWOOLE_HOOK_ALL`, `Swoole\ConnectionPool` (10 per worker) |
| Go | net/http | `upstream/main.go` `/hello` |

Every server gets the same database budget: 40 connections to each database.
The one-request-per-worker servers (FPM, FrankenPHP, RoadRunner) get 40
workers, one connection each; Cairo and Swoole get 4 threads or processes
sharing 40 connections (10 each).

Machine: Intel i7-8565U laptop (4 cores, 8 threads, powersave governor),
30 GB RAM, Ubuntu 26.04, kernel 7.0, Docker 29 with host networking. The
server is pinned to two physical cores (CPUs 0,1,4,5), wrk/ghz to CPUs 2,3,6
and the upstream to CPU 7; the databases are not pinned. Each case runs 3 s
of warm-up, then 3 runs of 10 s; tables show the median.

## Results (2026-12-24, Cairo v0.20.0)

Requests per second, median of three 8-second runs after 2 s of warm-up, on
the cloud VM of the section below (KVM, 4 vCPUs of a Xeon at 2.3 GHz, 15 GB,
kernel 6.18): the server on CPUs 0 and 1, the load generator, MariaDB and
everything else on CPUs 2 and 3. This run is not the Docker suite of `run.sh`
either, and it has other pages than [Cases](#cases): the hello and mysql
cases of `apps/workload.php`, and the same two kinds of page in a Laravel
13.46 app, served through Octane 2.27 with each server's driver, and in a
Symfony 8.2 app, served through each server's runtime. Both apps have a
hello route and a page that reads 20 rows from SQLite, which Laravel returns
as JSON (Eloquent) and Symfony renders with Twig (DBAL). ReactPHP has no
Octane driver: a small bridge hands its requests to Octane's own worker.

Cairo is the released static binary of v0.20.0 (`cairo-linux-amd64`, PHP
8.6.1) on the host, at its defaults. The others run in containers with host
networking on the same two CPUs: nginx 1.29 + PHP-FPM, FrankenPHP 1.14.1,
RoadRunner 2025.1.15, ReactPHP (react/http 1.12) and Amp (amphp/http-server
3.4) on PHP 8.6.0, and Swoole 6.3.1 on PHP 8.5.14. The plain pages have 64
connections, two threads or processes for Cairo, Swoole, ReactPHP and Amp,
40 workers for the others, and 40 database connections for each server. The
Laravel and Symfony pages have 32 connections and two threads or workers
for every server (ReactPHP serves Laravel with 40 processes); Cairo is in
fiber mode with 8 requests in flight a thread. No request failed.

Since v0.20.0 Cairo turns PHP's JIT on by itself (`opcache.jit = 1054` with
a buffer of 64 MB, on PHP 8.4 and newer), so there are two tables. In the
first, the other servers get those two settings as well, and
`mysqlnd.collect_statistics = 0`, which Cairo also sets:

| Page | Cairo | Swoole | ReactPHP | Amp | FrankenPHP | RoadRunner | nginx + FPM |
|---|---:|---:|---:|---:|---:|---:|---:|
| plain hello | 68,444 | 202,363 | 54,225 | 23,984 | 13,348 | 6,619 | 13,504 |
| plain mysql | 38,765 | 44,770 | 17,142 | 6,170 | 8,305 | 6,215 | 8,009 |
| Laravel hello | 2,795 | 1,420 | 1,620 | – | 1,566 | 764 | – |
| Laravel, 20 rows as JSON | 1,371 | 731 | 820 | – | 787 | 584 | – |
| Symfony hello | 23,120 | 25,143 | – | – | 8,596 | 3,798 | – |
| Symfony, 20 rows in a Twig page | 7,132 | 5,136 | – | – | 3,677 | 2,230 | – |

In the second, every server has the JIT off, as in the sections below:

| Page | Cairo | Swoole | ReactPHP | Amp | FrankenPHP | RoadRunner | nginx + FPM |
|---|---:|---:|---:|---:|---:|---:|---:|
| plain hello | 64,567 | 204,492 | 44,851 | 17,083 | 13,054 | 7,581 | 13,377 |
| plain mysql | 37,166 | 38,731 | 11,610 | 4,879 | 8,690 | 5,344 | 7,380 |
| Laravel hello | 2,440 | 1,482 | 1,516 | – | 1,329 | 829 | – |
| Laravel, 20 rows as JSON | 1,121 | 830 | 883 | – | 768 | 580 | – |
| Symfony hello | 14,150 | 16,805 | – | – | 8,132 | 3,479 | – |
| Symfony, 20 rows in a Twig page | 6,243 | 4,813 | – | – | 3,375 | 1,925 | – |

Amp has no maintained bridge that serves a Laravel or a Symfony app, the
ReactPHP runtime for Symfony (runtime/react) serves PSR-15 handlers and not
a kernel, and nginx + FPM was measured on the plain pages only. Every row,
with its latency, CPU for a request and memory, is in
[results-v0.20.0](results-v0.20.0/results.md), beside the raw runs. This
machine's speed moves: the control rows there show the same binary on the
same page up to a sixth apart within an hour. Compare inside one table only,
and read a difference of less than a tenth as none. The numbers of one
machine never stand beside those of another.

- Laravel: Cairo answers 1.7 times the requests of the next server on both
  pages with the JIT on, and 1.3 to 1.6 times with it off. The JIT gives
  Cairo 15 and 22% there, and the other servers between 12% less and 18%
  more, with no pattern.
- Symfony: on the page with a query and a template Cairo answers 1.4 times
  Swoole's requests (1.3 with the JIT off), 1.9 times FrankenPHP's and 3.2
  times RoadRunner's. On hello, Swoole and Cairo are within a tenth with the
  JIT on, and Swoole is 19% ahead with it off. With 16 requests in flight a
  thread instead of 8, Cairo answered 25,588 and 8,039.
- Plain MySQL query: Swoole is 15% ahead with the JIT on in the table and
  5% ahead (41,169 against 39,203) in five more rounds of that page taken
  right after, on 1.5 of its two CPUs where Cairo uses 1.8. The two are
  level with the JIT off. Both answer more than twice ReactPHP's requests
  and over four times those of the servers with a worker for each request.
- Plain hello: Swoole answers 3 times Cairo's requests. As in the tables
  below, its HTTP server is C inside the PHP process. Cairo is a quarter
  ahead of ReactPHP with the JIT on for both.
- What the JIT gives differs by page and by server: 63% for Cairo and 50%
  for Swoole on Symfony's hello, 14% and 7% on Symfony's page with a query,
  21 to 48% for ReactPHP and Amp on the plain pages, 4 to 6% for Cairo
  there.
- Latency is in the results file and not in these tables: on this machine
  the 99th percentile moves too much from round to round to rank servers by
  it. Over those five rounds of the plain MySQL query it was 10 to 21 ms
  for Cairo and 5 to 54 ms for Swoole (medians 15 and 9).
- Memory while serving (PSS, MiB), JIT on. Symfony's page: Swoole 64,
  FrankenPHP 104, Cairo 110, RoadRunner 132. Laravel's page: Swoole 196,
  FrankenPHP 196, RoadRunner 209, Cairo 225, ReactPHP 313. Plain hello:
  ReactPHP 36, Swoole 39, Amp 41, nginx + FPM 61, Cairo 90, FrankenPHP 134,
  RoadRunner 714.

Eight hours earlier, in the night before the release, the same code was
measured on this VM as a build of main (7b7a563), with the same servers,
pages and settings: [results-v0.20.0/main.md](results-v0.20.0/main.md). The
machine was faster in that night (most rows are 10 to 30% higher), and with
the JIT on the first two servers of every page were the same as here. The
charts on Cairo's landing page are from that run.

## Results (2026-12-05, Cairo v0.13.1)

Requests per second, median of three 10-second runs, on a cloud VM (KVM,
4 vCPUs of a Xeon at 2.3 GHz, 15 GB, kernel 6.18): the server on CPUs 0 and
1, the load generator, the databases and the upstream on CPUs 2 and 3. This
run is not the Docker suite of `run.sh`: every server ran on the host, from
the same `apps/workload.php`, with ReactPHP, Amp, Node and Cairo's isolated
mode beside the servers above, PHP 8.5 with opcache on and JIT off, and
the workers and connections of [Setup](#setup). Cairo is the released static
binary of v0.13.1. The numbers of one machine never stand beside those of
another: the laptop's table is below.

| Case | Cairo fibers | Cairo isolated | Swoole | ReactPHP | Amp | FrankenPHP | RoadRunner | nginx + FPM | Go | Node (Express) |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| hello | 47,682 | 28,754 | 204,755 | 44,852 | 19,345 | 10,485 | 10,557 | 15,286 | 102,936 | 25,610 |
| json | 48,235 | 31,156 | 160,044 | 40,612 | 19,028 | 12,523 | 12,252 | 15,027 | 86,878 | 26,182 |
| cpu | 5,640 | 5,625 | 6,729 | 6,267 | 5,459 | 3,836 | 4,310 | 4,288 | 38,756 | 15,064 |
| sleep | 12,313 | 1,973 | 12,247 | 12,055 | 11,886 | 1,970 | 1,944 | 1,944 | 12,153 | 11,503 |
| curl | 11,307 | 1,901 | 11,218 | 7,785 | 3,378 | 1,897 | 1,851 | 1,862 | 11,628 | 10,314 |
| pgsql | 24,289 | 18,230 | 16,290 | 11,748 | 7,943 | 5,244 | 6,365 | 6,080 | 34,557 | 17,344 |
| pgsql-slow | 3,671 | 3,668 | 3,767 | 3,648 | 3,107 | 3,678 | 3,257 | 3,528 | 3,826 | 3,805 |
| mysql | 29,775 | 18,788 | 45,227 | 13,903 | 5,186 | 7,954 | 7,628 | 7,865 | 21,385 | 14,055 |
| mysql-slow | 3,844 | 3,834 | 3,870 | 3,703 | 3,413 | 3,778 | 3,673 | 3,582 | 3,856 | 3,829 |
| grpc-unary | 21,425 | 18,825 | – | – | – | – | 14,124 | – | 27,020 | 21,386 |
| grpc-stream-100 | 6,111 | 5,474 | – | – | – | – | – | – | 8,340 | 5,789 |
| grpc-slow-20ms | 3,040 | 1,974 | – | – | – | – | – | – | 2,993 | 3,027 |
| cpu-cached | 94,568 | 94,072 | – | – | – | – | – | 123,328 | – | – |
| mysql-slow-cached | 111,001 | 116,674 | – | – | – | – | – | 119,107 | – | – |

The Cairo fibers column is the median of all passes of v0.13.1 (two to six
for a case), and every other server ran one pass. Two passes of one binary
differ by up to a third here (MySQL point query: 22,786 to 32,199), so read
a difference of less than that as none. The cached rows under nginx + FPM
are nginx's FastCGI cache. Memory after the sleep case (PSS, MiB): Go 26,
Swoole 40, Amp 43, ReactPHP 46, nginx + FPM 61, Cairo fibers 94, Cairo
isolated 144, FrankenPHP 147, Node 565, RoadRunner 1,114.

v0.13.1 against v0.13.0, both released binaries in alternating passes
(v0.13.1 / v0.13.0, medians of six and five passes): hello 47,682 / 48,793,
MySQL point query 29,775 / 30,280, gRPC unary 21,425 / 21,539, gRPC stream
6,111 / 6,166. The release made the engine's own calls cheaper (steps 30 to
33 of [IMPROVEMENTS.md](IMPROVEMENTS.md)), and these requests make few of
them.

- Requests that wait (sleep, curl, the gRPC call that sleeps): Cairo in
  fiber mode, Swoole, ReactPHP, Go and Node hold hundreds of them on a
  thread. A server with one request per worker, Cairo's isolated mode among
  them, is capped at workers / latency (40 / 20 ms = 2,000 req/s).
- PostgreSQL point query: Cairo leads the PHP servers. MySQL point query:
  Swoole does 1.5 times Cairo with less CPU (165 of 200 against 193).
- hello and json: Swoole's HTTP server is C inside the PHP process and is
  ahead of plain Go. Cairo pays for Go's net/http and the hand-over to a
  PHP thread, and stands beside ReactPHP.
- The slow-query cases measure the 40 connections, not the server.

## Results (2026-11-17, Cairo with the perf-fixes branch, the laptop of Setup)

Requests per second, median of 3 runs, p99 latency in brackets. Cairo before
the fixes (v0.1.0, other servers on 16 workers) is in `results-v0.1.0/`.
The `client`, `sql-pgsql` and `sql-mysql` rows are from that date:
`Cairo\Http\Client` and `Cairo\Sql` have left Cairo since, and `run.sh` no
longer has these cases.

| Case | Go net/http | Cairo | nginx + PHP-FPM | FrankenPHP | RoadRunner | Swoole |
|---|---:|---:|---:|---:|---:|---:|
| hello | 99,085 (3.1 ms) | 49,601 (6.9 ms) | 13,798 (18.6 ms) | 18,144 (9.6 ms) | 13,604 (14.0 ms) | 121,563 (1.3 ms) |
| json | – | 45,959 (6.7 ms) | 11,248 (16.8 ms) | 16,897 (10.3 ms) | 13,443 (14.2 ms) | 119,565 (1.3 ms) |
| cpu | – | 4,039 (21.4 ms) | 3,146 (43.2 ms) | 3,174 (37.0 ms) | 3,808 (32.4 ms) | 3,801 (40.1 ms) |
| sleep | – | 11,303 (36.1 ms) | 1,921 (140.1 ms) | 1,967 (139.3 ms) | 1,901 (142.5 ms) | 11,981 (23.6 ms) |
| curl | – | 11,631 (44.4 ms) | 1,781 (160.9 ms) | 1,834 (151.9 ms) | 1,773 (156.0 ms) | 9,113 (49.8 ms) |
| client | – | 11,346 (46.4 ms) | – | – | – | – |
| pgsql | – | 14,271 (9.9 ms) | 6,357 (16.9 ms) | 7,622 (19.0 ms) | 6,367 (20.2 ms) | 9,246 (21.4 ms) |
| pgsql-slow | – | 3,650 (163.3 ms) | 3,643 (106.1 ms) | 3,750 (79.8 ms) | 3,528 (108.7 ms) | 3,607 (114.0 ms) |
| sql-pgsql | – | 16,621 (9.7 ms) | – | – | – | – |
| mysql | – | 15,659 (9.1 ms) | 7,901 (14.2 ms) | 9,610 (16.0 ms) | 9,014 (16.2 ms) | 24,803 (5.7 ms) |
| mysql-slow | – | 3,728 (80.5 ms) | 3,632 (103.0 ms) | 3,764 (92.1 ms) | 3,522 (93.8 ms) | 3,734 (92.2 ms) |
| sql-mysql | – | 15,938 (9.7 ms) | – | – | – | – |
| grpc-unary | – | 16,485 (8.6 ms) | – | – | 15,430 (9.8 ms) | – |
| grpc-stream-100 | – | 909 streams (151.4 ms) | – | – | – | – |
| grpc-slow-20ms | – | 2,795 (29.0 ms) | – | – | – | – |

Resident memory after the sleep case (MiB): Cairo 100, FPM + nginx 50,
FrankenPHP 96, RoadRunner 975, Swoole 26.

Cairo before and after the fixes, same machine: hello 19,481 → 49,601, json
19,231 → 45,959, curl 5,973 → 11,631, PostgreSQL point query 8,089 → 14,271,
MySQL point query 7,131 → 15,659, `Cairo\Sql` PostgreSQL 9,023 → 16,621 and
MySQL 6,854 → 15,938, gRPC unary 12,979 → 16,485, gRPC streaming 444 → 909
streams/s.

## Reading the numbers of 2026-11-17

- Requests that wait (sleep, curl): Cairo and Swoole hold hundreds of them
  per thread. Servers with one request per worker are capped at
  workers / latency (40 / 20 ms = 2,000 req/s), and more workers raise the
  cap at the cost of memory.
- The slow-query cases measure the connection budget, not the server: 40
  connections at 10 ms allow at most 4,000 req/s, and every server reaches
  about 3,600.
- Swoole is about 2.5x Cairo on hello and json, and ahead of plain Go: its HTTP
  server is C inside the PHP process. Cairo pays for Go's net/http (Go alone
  does 99k here) plus the handoff to a PHP thread.
- Swoole is 1.6x Cairo on the MySQL point query: its mysqlnd hooks run in C in
  its reactor, while each Cairo socket wait was a round trip through Go then.
  Since v0.5.0 a socket wait parks its fiber on the thread's own epoll.
- CPU-bound work is the same everywhere: it is PHP's speed on two cores.

## Caveats

- One laptop with a desktop session and the browser running, so numbers move
  by about 5-10 % between runs; the 3-run median smooths some of it.
- The server shares physical cores with nothing else, but the load generator
  and databases share the machine; at 100k+ req/s wrk itself is close to its
  limit.
- Cairo runs on the host and the others in Docker with `--network host`; the
  network path is the same.
- gRPC is Cairo against RoadRunner only, and streaming is Cairo alone:
  RoadRunner's gRPC plugin serves unary calls only, and FrankenPHP, FPM and
  Swoole have no gRPC server without extra libraries.
- Each run ends with wrk closing connections mid-request. Cairo cancels
  those requests, and `Cairo\Pool` drops the connections they held; the next
  request opens a new one. gRPC calls cut off when ghz stops are not counted
  as errors (RoadRunner's few remaining ones are the same cut-off, reported
  differently).
