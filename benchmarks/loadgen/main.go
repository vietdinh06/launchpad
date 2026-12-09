package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

func main() {
	method := flag.String("m", "GET", "method")
	url := flag.String("u", "", "url (use {n} for a unique counter)")
	body := flag.String("b", "", "body (use {n} for a unique counter)")
	token := flag.String("t", "", "bearer token")
	conc := flag.Int("c", 10, "concurrency")
	dur := flag.Duration("d", 10*time.Second, "duration")
	name := flag.String("name", "", "label")
	flag.Parse()

	tr := &http.Transport{MaxIdleConnsPerHost: *conc * 2, MaxConnsPerHost: 0}
	cl := &http.Client{Transport: tr, Timeout: 30 * time.Second}
	var n int64
	var mu sync.Mutex
	var lats []time.Duration
	codes := map[int]int{}
	errs := 0
	deadline := time.Now().Add(*dur)
	start := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < *conc; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			local := make([]time.Duration, 0, 4096)
			lc := map[int]int{}
			le := 0
			for time.Now().Before(deadline) {
				k := atomic.AddInt64(&n, 1)
				u := strings.ReplaceAll(*url, "{n}", fmt.Sprint(k))
				var rb io.Reader
				if *body != "" {
					rb = bytes.NewBufferString(strings.ReplaceAll(*body, "{n}", fmt.Sprint(k)))
				}
				req, _ := http.NewRequest(*method, u, rb)
				if *token != "" {
					req.Header.Set("Authorization", "Bearer "+*token)
				}
				if rb != nil {
					req.Header.Set("Content-Type", "application/json")
				}
				t := time.Now()
				resp, err := cl.Do(req)
				if err != nil {
					le++
					continue
				}
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				local = append(local, time.Since(t))
				lc[resp.StatusCode]++
			}
			mu.Lock()
			lats = append(lats, local...)
			for k, v := range lc {
				codes[k] += v
			}
			errs += le
			mu.Unlock()
		}()
	}
	wg.Wait()
	el := time.Since(start).Seconds()
	sort.Slice(lats, func(i, j int) bool { return lats[i] < lats[j] })
	p := func(q float64) float64 {
		if len(lats) == 0 {
			return 0
		}
		return float64(lats[int(q*float64(len(lats)-1))].Microseconds()) / 1000
	}
	ok := 0
	for c, v := range codes {
		if c < 400 {
			ok += v
		}
	}
	out := map[string]any{
		"name": *name, "conc": *conc, "requests": len(lats), "rps": float64(len(lats)) / el,
		"p50_ms": p(.5), "p90_ms": p(.9), "p95_ms": p(.95), "p99_ms": p(.99), "max_ms": p(1),
		"codes": codes, "transport_errors": errs,
		"error_rate": 1 - float64(ok)/float64(max(1, len(lats)+errs)),
	}
	b, _ := json.Marshal(out)
	fmt.Println(string(b))
}
