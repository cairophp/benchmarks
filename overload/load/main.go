// Open-loop load for the overload cases: -rate requests a second for -dur
// seconds, whatever the server answers, each from a client that gives up
// after -timeout, with at most -max requests under way (what k6 calls its
// VUs). A closed loop (wrk) slows down with the server and never shows what
// an overloaded server does.
//
// It prints a line for each -win seconds, by when a request was sent: how
// many were sent, answered 200 in time, timed out, got another answer (a
// 503) or failed, were not sent because -max were under way, and the median
// time of the good answers in milliseconds.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

type window struct {
	mu                             sync.Mutex
	sent, ok, timeout, other, drop int
	took                           []float64 // of the good answers, ms
}

func (w *window) count(n *int) {
	w.mu.Lock()
	*n++
	w.mu.Unlock()
}

func main() {
	url := flag.String("url", "http://127.0.0.1:8099/", "the page to ask for")
	rate := flag.Int("rate", 600, "requests a second")
	dur := flag.Int("dur", 60, "seconds")
	timeout := flag.Duration("timeout", 5*time.Second, "when a client gives up")
	limit := flag.Int64("max", 1500, "requests under way at most")
	win := flag.Int("win", 5, "seconds a line of the report covers")
	flag.Parse()

	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 4000}}
	windows := make([]window, *dur / *win + 1)
	var under atomic.Int64
	var wg sync.WaitGroup
	start := time.Now()
	// A tick a millisecond, and as many requests as are due by then: a tick
	// for each request is late at a few thousand a second, and the rate with it.
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	due := 0
	for time.Since(start) < time.Duration(*dur)*time.Second {
		<-tick.C
		elapsed := time.Since(start)
		w := &windows[int(elapsed.Seconds()) / *win]
		for ; due < int(elapsed.Seconds()*float64(*rate)); due++ {
			if under.Load() >= *limit {
				w.count(&w.drop)
				continue
			}
			under.Add(1)
			w.count(&w.sent)
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer under.Add(-1)
				ask(client, *url, *timeout, w)
			}()
		}
	}
	wg.Wait()

	total := 0
	fmt.Println("second sent ok timeout other not_sent median_ms")
	for i := range windows[:*dur / *win] {
		w := &windows[i]
		sort.Float64s(w.took)
		median := 0.0
		if len(w.took) > 0 {
			median = w.took[len(w.took)/2]
		}
		total += w.ok
		fmt.Printf("%d %d %d %d %d %d %.0f\n", i**win, w.sent, w.ok, w.timeout, w.other, w.drop, median)
	}
	fmt.Printf("TOTAL ok %d = %.1f ok/s\n", total, float64(total)/float64(*dur))
}

// ask sends one request and counts how it ended in w.
func ask(client *http.Client, url string, timeout time.Duration, w *window) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	began := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		w.count(&w.other)
		return
	}
	resp, err := client.Do(req)
	if err == nil {
		_, err = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	switch {
	case err == nil && resp.StatusCode == http.StatusOK:
		w.ok++
		w.took = append(w.took, float64(time.Since(began).Milliseconds()))
	case ctx.Err() != nil:
		w.timeout++
	default:
		w.other++
	}
}
