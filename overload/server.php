<?php

declare(strict_types=1);

use Cairo\App;
use Cairo\Http\Request;
use Cairo\Http\Response;

// The page of the overload case: each request takes BURN_MS of CPU (8) and
// never waits, on THREADS PHP threads (2). MODE=isolated serves a request a
// thread at a time; otherwise fiber mode, with IN_FLIGHT requests a thread
// when it is set. NEWEST_FIRST_AFTER and MAX_QUEUE_WAIT are the App's
// settings of those names, where the binary has them. WAITS=1 has the page
// wait a moment after each millisecond of its work, as a page with queries
// does: other requests run there, and a request whose client left ends.
$app = (new App())->threads((int) (getenv('THREADS') ?: 2));
if (getenv('MODE') === 'isolated') {
    $app->concurrency('isolated');
} elseif (($n = (int) getenv('IN_FLIGHT')) > 0) {
    $app->maxInFlight($n);
}
if (($v = getenv('NEWEST_FIRST_AFTER')) !== false && method_exists($app, 'newestFirstAfter')) {
    $app->newestFirstAfter((float) $v);
}
if (($v = getenv('MAX_QUEUE_WAIT')) !== false && method_exists($app, 'maxQueueWait')) {
    $app->maxQueueWait((float) $v);
}
$http = $app->http(getenv('CAIRO_HTTP') ?: '127.0.0.1:8099');
$burn = (int) ((float) (getenv('BURN_MS') ?: 8) * 1e6);
$waits = (bool) getenv('WAITS');
$http->get('/', static function (Request $req) use ($burn, $waits): Response {
    $x = 0;
    for ($left = $burn; $left > 0; $left -= 1_000_000) {
        for ($end = hrtime(true) + min($left, $waits ? 1_000_000 : $left); hrtime(true) < $end;) {
            $x++;
        }
        if (!$waits) {
            break;
        }
        \Cairo\sleep(0.00001);
    }
    return new Response(200, ['Content-Type' => 'text/plain'], "ok {$x}\n");
});

return $app;
