<?php

// The pages of the Laravel overload cases, for an app's routes/api.php
// (`require` this file there). The app has the chirps of the earlier
// Laravel benchmarks: the models App\Models\Chirp and App\Models\Author
// (a chirp belongs to an author), 600 chirps of 10 authors.

use App\Models\Chirp;
use Illuminate\Support\Facades\Route;

// More work than the threads can do: 50 chirps with their authors.
Route::get('/v1/chirps', fn () => Chirp::with('author')->orderByDesc('id')->paginate(50));

// A slow dependency: one request in five waits 3 s for it (a sleep stands
// in), then every request runs its query. Clients that give up after a
// second have left long before a slow request ends.
Route::get('/v1/slow-mix', function () {
    if (random_int(1, 5) === 1) {
        usleep(3_000_000);
    }
    return Chirp::findOrFail(1)->load('author');
});
