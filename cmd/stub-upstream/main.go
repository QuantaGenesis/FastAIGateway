// stub-upstream: a fixed-latency OpenAI-compatible stub for load-testing
// fastgateway. Usage: stub-upstream -listen :9099 -delay 5ms
package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"sync/atomic"
	"time"
)

func main() {
	listen := flag.String("listen", ":9099", "listen address")
	delay := flag.Duration("delay", 3*time.Millisecond, "artificial latency")
	fail := flag.Int("fail", 0, "fail every Nth request with 500 (0=never)")
	flag.Parse()
	var calls atomic.Uint64
	http.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if *fail > 0 && n%uint64(*fail) == 0 {
			w.WriteHeader(500)
			io.WriteString(w, `{"error":"stub failure"}`)
			return
		}
		if *delay > 0 {
			time.Sleep(*delay)
		}
		var body struct{ Model string }
		io.Copy(io.Discard, r.Body)
		_ = body
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"stub","object":"chat.completion","model":"stub-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":3,"total_tokens":13}}`)
	})
	http.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"object":"list","data":[{"id":"stub-model"},{"id":"stub-model-large"}]}`)
	})
	log.Printf("stub-upstream on %s (delay=%s)", *listen, *delay)
	log.Fatal(http.ListenAndServe(*listen, nil))
}
