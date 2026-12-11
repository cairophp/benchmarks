# Overload

What a server does with more requests than it can run. `wrk` cannot show
it: a closed loop sends the next request when the last one is answered, so
it slows down with the server. `load/main.go` is an open loop, as the
clients of a site are: a fixed number of requests a second whatever the
server answers, each from a client that gives up after a time, with a cap
on the requests under way (what k6 calls its VUs). It counts the good
answers: a 200 that came before its client gave up.

```sh
./run.sh old/cairo 750 MODE=isolated
./run.sh ../../cairo/bin/cairo 750 MODE=isolated
./run.sh ../../cairo/bin/cairo 750 IN_FLIGHT=8 MAX_QUEUE_WAIT=1
```

`server.php` is a page that takes 8 ms of CPU, on 2 PHP threads: 250
requests a second is all it can answer, and 750 is three times that. A line
of the report is 5 seconds of the run:

```
second sent ok timeout other not_sent median_ms
0 2715 1219 1496 0 1034 11
```

`timeout` are clients that gave up, `other` every other answer (the 503 of
`App::maxQueueWait()`), `not_sent` the requests that the cap kept back, and
`median_ms` the median time of the good answers.

A server collapses in this test when the requests that may wait, divided by
what it answers in a second, is more than the time a client waits: every
request it serves is then as old as its client's patience. With 1,500 under
way and 250 answers a second that is 6 s against 5.

## Laravel

The same through Octane, on an app with the chirps of the earlier Laravel
benchmarks and `laravel/routes.php` in its `routes/api.php`:

```sh
# more work than the threads can do: 298 requests a second is the page's capacity
LARAVEL=/srv/app PAGE=/api/v1/chirps MAX=3000 ./run.sh ../../cairo/bin/cairo 900 --mode=fibers
LARAVEL=/srv/app PAGE=/api/v1/chirps MAX=3000 ./run.sh ../../cairo/bin/cairo 900 --mode=isolated --max-queue-wait=1

# a slow dependency, and clients that give up after a second
LARAVEL=/srv/app PAGE=/api/v1/slow-mix TIMEOUT=1s ./run.sh ../../cairo/bin/cairo 60 --mode=fibers
LARAVEL=/srv/app PAGE=/api/v1/slow-mix TIMEOUT=1s ./run.sh ../../cairo/bin/cairo 60 --mode=fibers --stop-when-client-leaves
```

The numbers are in [IMPROVEMENTS.md](../IMPROVEMENTS.md), step 47.
