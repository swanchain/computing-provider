package computing

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// activityMetrics names, per engine, the gauges that move while the engine is
// working on a request: how many requests it is running, and how many tokens
// it holds for them. The second grows with every token prefilled or generated,
// unlike the engines' token counters, which SGLang advances only when a
// request ends.
//
// llama.cpp (started with --metrics) has no held-token gauge; its count of
// decode calls advances with every batch it prefills or generates, which says
// the same thing.
//
// vLLM is absent on purpose: it sends its own SSE keep-alive comments, which
// are already passed on. Ollama has no metrics endpoint. An engine not listed
// here cannot be vouched for, and its silent streams are left to the hub's
// inactivity limit as before.
var activityMetrics = []struct{ running, tokens string }{
	{running: "sglang:num_running_reqs", tokens: "sglang:num_used_tokens"},
	{running: "llamacpp:requests_processing", tokens: "llamacpp:n_decode_total"},
}

// backendActivity is one reading of an engine's activity gauges.
type backendActivity struct {
	Running float64
	Tokens  float64
}

// parseBackendActivity reads the activity gauges from Prometheus text. ok is
// false when the text carries neither gauge of any engine this node knows.
func parseBackendActivity(r io.Reader) (a backendActivity, ok bool) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || line[0] == '#' {
			continue
		}
		name := line
		if i := strings.IndexAny(line, "{ "); i >= 0 {
			name = line[:i]
		}
		for _, m := range activityMetrics {
			if name != m.running && name != m.tokens {
				continue
			}
			rest := line[len(name):]
			if i := strings.LastIndex(rest, "}"); i >= 0 {
				rest = rest[i+1:]
			}
			fields := strings.Fields(rest)
			if len(fields) == 0 {
				continue
			}
			v, err := strconv.ParseFloat(fields[0], 64)
			if err != nil {
				continue
			}
			ok = true
			if name == m.running {
				a.Running += v
			} else {
				a.Tokens += v
			}
		}
	}
	return a, ok
}

// activityHTTPClient reads /metrics during a silent stream. The timeout is
// short: a reading that arrives late says nothing about now.
var activityHTTPClient = &http.Client{Timeout: 3 * time.Second}

func readBackendActivity(ctx context.Context, endpoint, apiKey string) (backendActivity, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(endpoint, "/")+"/metrics", nil)
	if err != nil {
		return backendActivity{}, false
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := activityHTTPClient.Do(req)
	if err != nil {
		return backendActivity{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return backendActivity{}, false
	}
	return parseBackendActivity(resp.Body)
}

// generationWitness decides, from successive readings of one engine, whether
// it is generating. The engine must be running at least one request and its
// token count must have moved since the previous reading of the same silence.
// The first reading of a silence therefore proves nothing and only sets the
// baseline, and a reading that cannot be taken proves nothing either.
//
// The gauges belong to the engine, not to one request: on an engine serving
// several streams at once, work on another request moves them too. What this
// rules out is the case that matters, an engine that has stopped while its
// connection stays open.
type generationWitness struct {
	read func() (backendActivity, bool)
	prev backendActivity
	have bool
}

func (w *generationWitness) working() bool {
	cur, ok := w.read()
	if !ok {
		w.have = false
		return false
	}
	moved := w.have && cur.Running >= 1 && cur.Tokens != w.prev.Tokens
	w.prev, w.have = cur, true
	return moved
}

// reset forgets the baseline, so that the next silence starts from its own.
func (w *generationWitness) reset() { w.have = false }
