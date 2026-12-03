package computing

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/filswan/go-mcs-sdk/mcs/api/common/logs"
	"github.com/swanchain/computing-provider-v2/internal/db"
)

// Usage the node did not see.
//
// Every request that passes through the node is recorded with its source. A
// client that calls a model server directly passes through nothing, so the
// only record of that work is the server's own token counters. Sampling them
// and subtracting what the node recorded for the same models gives "direct"
// usage: GPU time spent on something the node never handled and nobody paid
// for.
//
// Only generated tokens are compared. llama.cpp's prompt counter excludes
// tokens served from its prompt cache while a request's prompt_tokens does
// not, so subtracting the two would report cache hits as missing work.

// backendCounterNames maps each engine's cumulative counters to prompt and
// generated tokens. vLLM and SGLang label theirs per model; the lines are
// summed, since an endpoint's samples are compared against every model on it.
var backendCounterNames = map[string]string{
	"llamacpp:prompt_tokens_total":    "prompt",
	"llamacpp:tokens_predicted_total": "generated",
	"vllm:prompt_tokens_total":        "prompt",
	"vllm:generation_tokens_total":    "generated",
	"sglang:prompt_tokens_total":      "prompt",
	"sglang:generation_tokens_total":  "generated",
}

// parseBackendCounters reads cumulative prompt and generated token counts from
// a Prometheus text exposition. ok is false when no generated-token counter is
// present — an engine or build this does not know how to read.
func parseBackendCounters(r io.Reader) (prompt, generated float64, ok bool) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		name, rest, found := strings.Cut(line, " ")
		if i := strings.IndexByte(name, '{'); i >= 0 {
			// Labels may contain spaces, so re-split after the closing brace.
			end := strings.LastIndexByte(line, '}')
			if end < 0 {
				continue
			}
			name, rest = line[:i], strings.TrimSpace(line[end+1:])
		} else if !found {
			continue
		}
		kind, known := backendCounterNames[name]
		if !known {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			continue
		}
		v, err := strconv.ParseFloat(fields[0], 64)
		if err != nil {
			continue
		}
		if kind == "prompt" {
			prompt += v
		} else {
			generated += v
			ok = true
		}
	}
	return prompt, generated, ok
}

// BackendUsageSample is one reading of an endpoint's cumulative counters.
type BackendUsageSample struct {
	ID uint `gorm:"primaryKey;autoIncrement"`
	// The counter index serves "one counter's values since T", which the
	// Proxies view asks for on every refresh. It holds the values too, so the
	// read never touches the table: on the time index alone it read every
	// counter's last day, and on the endpoint index its whole retention.
	Endpoint  string    `gorm:"index;index:idx_backend_usage_samples_counter,priority:1;not null"`
	Time      time.Time `gorm:"index;index:idx_backend_usage_samples_counter,priority:2;not null"`
	Prompt    float64   `gorm:"index:idx_backend_usage_samples_counter,priority:3"`
	Generated float64   `gorm:"index:idx_backend_usage_samples_counter,priority:4"`
}

func (BackendUsageSample) TableName() string { return "backend_usage_samples" }

const backendCounterIndex = "idx_backend_usage_samples_counter"

// BackendEndpointStatus says whether an endpoint's counters can be read.
type BackendEndpointStatus struct {
	Endpoint string   `json:"endpoint"`
	Models   []string `json:"models"`
	Measured bool     `json:"measured"`
	// Reason explains an endpoint that cannot be measured, in terms of what to
	// change: the fix for llama.cpp is a flag, not a mystery.
	Reason   string    `json:"reason,omitempty"`
	LastRead time.Time `json:"last_read,omitempty"`
}

const (
	backendSampleInterval  = time.Minute
	backendSampleRetention = 35 * 24 * time.Hour
)

// BackendUsageSampler polls each model endpoint's counters and stores them.
type BackendUsageSampler struct {
	endpoints func() map[string]endpointInfo
	client    *http.Client
	// managementKey reads CLIProxyAPI's usage queue on an endpoint with no
	// /metrics; empty leaves such endpoints unmeasured.
	managementKey string

	mu     sync.Mutex
	status map[string]BackendEndpointStatus
	// queueTotals are the running token counts drained from each CLIProxyAPI
	// endpoint's usage queue, which reports requests rather than totals, per
	// endpoint and model ID; queueStart is each endpoint's first read.
	queueTotals map[string]map[string]queueTotal
	queueStart  map[string]time.Time
	// queueAuth counts the drained records per endpoint and credential
	// (CLIProxyAPI's auth_index). Each upstream attempt is a record, so a
	// credential that fails and is retried on another is counted as failed.
	queueAuth map[string]map[string]*credentialTally
	stop      chan struct{}
	done      chan struct{}
}

// endpointInfo is what the sampler needs to know about one endpoint.
type endpointInfo struct {
	Models []string
	APIKey string
	// Names maps the name the server knows a model by (its local_model, or
	// the model ID itself) to the model ID, for counters reported per model.
	Names map[string]string
}

// A sample's Endpoint is the endpoint URL, or for counters kept per model
// the URL, perModelSep and the model ID, so a proxy fronting many models can
// say which of them did the work.
const perModelSep = "#"

func perModelKey(endpoint, model string) string { return endpoint + perModelSep + model }

// counterReading is one cumulative counter read from an endpoint.
type counterReading struct {
	Key               string
	Prompt, Generated float64
	// At, when set, dates the reading earlier than the sample: a baseline.
	At time.Time
}

func NewBackendUsageSampler(endpoints func() map[string]endpointInfo) *BackendUsageSampler {
	return &BackendUsageSampler{
		endpoints: endpoints,
		client:    &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DialTLSContext: dialBackendTLS}},
		status:    make(map[string]BackendEndpointStatus),

		queueTotals: make(map[string]map[string]queueTotal),
		queueStart:  make(map[string]time.Time),
		queueAuth:   make(map[string]map[string]*credentialTally),
	}
}

// Start migrates the table and begins sampling. Without a database there is
// nowhere to keep samples, so the sampler does not run.
func (b *BackendUsageSampler) Start() error {
	database := db.NewDbService()
	if database == nil {
		return nil
	}
	if !database.Migrator().HasIndex(&BackendUsageSample{}, backendCounterIndex) {
		// Built once, over every stored sample: tens of seconds on a node
		// that has kept a month of them, before the hub is connected.
		logs.GetLogger().Infof("Indexing stored backend usage samples (one-time, may take a minute)")
	}
	if err := database.AutoMigrate(&BackendUsageSample{}); err != nil {
		return err
	}
	b.stop = make(chan struct{})
	b.done = make(chan struct{})
	go b.loop()
	return nil
}

func (b *BackendUsageSampler) Stop() {
	if b.stop == nil {
		return
	}
	close(b.stop)
	<-b.done
}

func (b *BackendUsageSampler) loop() {
	defer close(b.done)
	defer func() {
		if err := recover(); err != nil {
			logs.GetLogger().Errorf("[backend_usage] panic recovered: %v\n%s", err, debug.Stack())
		}
	}()
	b.sampleAll()
	ticker := time.NewTicker(backendSampleInterval)
	defer ticker.Stop()
	prune := time.NewTicker(6 * time.Hour)
	defer prune.Stop()
	for {
		select {
		case <-b.stop:
			return
		case <-ticker.C:
			b.sampleAll()
		case <-prune.C:
			if database := db.NewDbService(); database != nil {
				database.Where("time < ?", time.Now().Add(-backendSampleRetention)).Delete(&BackendUsageSample{})
			}
		}
	}
}

func (b *BackendUsageSampler) sampleAll() {
	eps := b.endpoints()
	now := time.Now()
	var rows []BackendUsageSample
	for ep, info := range eps {
		st := BackendEndpointStatus{Endpoint: ep, Models: info.Models}
		if !onThisMachine(ep) {
			// A remote endpoint is most often a third-party API: its counters,
			// if it publishes any, are not this node's, and polling it every
			// minute is load on somebody else's service for nothing.
			st.Reason = "not on this machine — not measured"
			b.mu.Lock()
			b.status[ep] = st
			b.mu.Unlock()
			continue
		}
		readings, err := b.read(ep, info, now)
		if err != nil {
			st.Reason = err.Error()
		} else {
			st.Measured, st.LastRead = true, now
			for _, r := range readings {
				at := now
				if !r.At.IsZero() {
					at = r.At
				}
				rows = append(rows, BackendUsageSample{Endpoint: r.Key, Time: at, Prompt: r.Prompt, Generated: r.Generated})
			}
		}
		b.mu.Lock()
		b.status[ep] = st
		b.mu.Unlock()
	}
	b.mu.Lock()
	for ep := range b.status {
		if _, ok := eps[ep]; !ok {
			delete(b.status, ep)
		}
	}
	b.mu.Unlock()
	if len(rows) > 0 {
		if database := db.NewDbService(); database != nil {
			if err := database.Create(&rows).Error; err != nil {
				logs.GetLogger().Warnf("Failed to store backend usage samples: %v", err)
			}
		}
	}
}

func (b *BackendUsageSampler) read(endpoint string, info endpointInfo, now time.Time) ([]counterReading, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(endpoint, "/")+"/metrics", nil)
	if err != nil {
		return nil, err
	}
	if info.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+info.APIKey)
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("unreachable: %v", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotImplemented:
		return nil, fmt.Errorf("metrics disabled (HTTP 501) — llama.cpp needs --metrics")
	case resp.StatusCode == http.StatusNotFound && b.managementKey != "":
		return b.readUsageQueue(ctx, endpoint, info, now)
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("no metrics endpoint (HTTP %d)", resp.StatusCode)
	}
	prompt, generated, ok := parseBackendCounters(resp.Body)
	if !ok {
		return nil, fmt.Errorf("metrics carry no token counters this node can read")
	}
	return []counterReading{{Key: endpoint, Prompt: prompt, Generated: generated}}, nil
}

// CLIProxyAPI, which fronts subscription-backed models, has no /metrics. Its
// management API instead keeps a queue with one record per request, each
// carrying the tokens it used, and popping a record removes it. Draining the
// queue every sample and adding it to a running total turns it into the same
// cumulative counter the engines expose, so the rest of the direct-usage
// arithmetic is unchanged. The total lives in memory: after a daemon restart
// it starts again from zero, which counterDeltas already reads as a restart.
//
// Each record names the model the client asked for, so the totals are kept
// per model: one proxy serves many models at very different rates, and a
// total for all of them can be neither attributed nor priced. Every model the
// node maps to the endpoint is written every sample, zero or not, so each
// has a baseline from the first read. A name the node does not serve is kept
// under that name, with a zero baseline dated to the first read, which is
// when its total really was zero.
//
// Two settings on the CLIProxyAPI side matter. usage-statistics-enabled must
// be true, or the queue stays empty and every endpoint would read as idle —
// so it is checked, not assumed. And the queue drops records older than
// redis-usage-queue-retention-seconds (default 60), which is close to the
// sample interval; a few minutes of retention keeps a slow sample from losing
// requests. A management panel subscribed to the live usage feed receives
// records in place of the queue, so this undercounts while one is open.

type queueTotal struct{ prompt, generated float64 }

// usageQueuePage is how many records one request pops; the sampler keeps
// popping until a page comes back short.
const (
	usageQueuePage     = 500
	usageQueueMaxPages = 20
)

type usageQueueRecord struct {
	Alias     string    `json:"alias"`
	Model     string    `json:"model"`
	AuthIndex string    `json:"auth_index"`
	Timestamp time.Time `json:"timestamp"`
	Failed    bool      `json:"failed"`
	Fail      struct {
		StatusCode int `json:"status_code"`
	} `json:"fail"`
	Tokens struct {
		Input  float64 `json:"input_tokens"`
		Output float64 `json:"output_tokens"`
	} `json:"tokens"`
}

// credentialTally is what one proxy credential did since the first read,
// with the last day also kept by hour so a split can say what is happening
// now rather than averaging over however long the daemon has been up.
type credentialTally struct {
	Success, Failed int64
	LastAt          time.Time
	LastFailed      bool
	LastStatus      int
	hours           [credentialWindowHours]credentialHour
}

const credentialWindowHours = 24

// credentialHour counts one clock hour; hour is its Unix hour number, so a
// slot left over from a day ago is recognised as stale and not counted.
type credentialHour struct {
	hour            int64
	success, failed int64
}

func (t *credentialTally) add(r usageQueueRecord, now time.Time) {
	if r.Failed {
		t.Failed++
	} else {
		t.Success++
	}
	at := r.Timestamp
	if at.IsZero() || at.After(now) {
		at = now
	}
	h := at.Unix() / 3600
	if h > now.Unix()/3600-credentialWindowHours {
		slot := &t.hours[h%credentialWindowHours]
		if slot.hour != h {
			*slot = credentialHour{hour: h}
		}
		if r.Failed {
			slot.failed++
		} else {
			slot.success++
		}
	}
	// Pages are popped oldest first, but a record without a timestamp is
	// still the newest seen.
	if r.Timestamp.IsZero() || !r.Timestamp.Before(t.LastAt) {
		t.LastAt, t.LastFailed, t.LastStatus = r.Timestamp, r.Failed, r.Fail.StatusCode
	}
}

// lastDay sums the hourly slots covering the 24 hours up to now.
func (t credentialTally) lastDay(now time.Time) (success, failed int64) {
	cur := now.Unix() / 3600
	for _, s := range t.hours {
		if s.hour > cur-credentialWindowHours && s.hour <= cur {
			success += s.success
			failed += s.failed
		}
	}
	return success, failed
}

// credentialTallies copies the per-credential counts for an endpoint, keyed
// by auth_index, and when counting began.
func (b *BackendUsageSampler) credentialTallies(endpoint string) (map[string]credentialTally, time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]credentialTally{}
	for k, t := range b.queueAuth[endpoint] {
		out[k] = *t
	}
	return out, b.queueStart[endpoint]
}

func (b *BackendUsageSampler) readUsageQueue(ctx context.Context, endpoint string, info endpointInfo, now time.Time) ([]counterReading, error) {
	base := strings.TrimRight(endpoint, "/") + "/v0/management/"
	var enabled struct {
		Enabled *bool `json:"usage-statistics-enabled"`
	}
	if err := b.management(ctx, base+"usage-statistics-enabled", &enabled); err != nil {
		return nil, err
	}
	if enabled.Enabled == nil || !*enabled.Enabled {
		return nil, fmt.Errorf("CLIProxyAPI usage statistics are off — set usage-statistics-enabled: true in its config")
	}
	b.mu.Lock()
	if b.queueTotals[endpoint] == nil {
		b.queueTotals[endpoint] = map[string]queueTotal{}
		b.queueStart[endpoint] = now
	}
	if b.queueAuth[endpoint] == nil {
		b.queueAuth[endpoint] = map[string]*credentialTally{}
	}
	b.mu.Unlock()
	var seen []string
	for page := 0; page < usageQueueMaxPages; page++ {
		var records []usageQueueRecord
		if err := b.management(ctx, fmt.Sprintf("%susage-queue?count=%d", base, usageQueuePage), &records); err != nil {
			return nil, err
		}
		// Popped records are gone from the queue, so they are added to the
		// totals before anything else can fail.
		b.mu.Lock()
		totals := b.queueTotals[endpoint]
		for _, r := range records {
			model := queueRecordModel(r, info.Names)
			t, known := totals[model]
			if !known {
				seen = append(seen, model)
			}
			t.prompt += r.Tokens.Input
			t.generated += r.Tokens.Output
			totals[model] = t
			if r.AuthIndex != "" {
				c := b.queueAuth[endpoint][r.AuthIndex]
				if c == nil {
					c = &credentialTally{}
					b.queueAuth[endpoint][r.AuthIndex] = c
				}
				c.add(r, now)
			}
		}
		b.mu.Unlock()
		if len(records) < usageQueuePage {
			break
		}
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	totals, start := b.queueTotals[endpoint], b.queueStart[endpoint]
	var out []counterReading
	if start.Before(now) {
		for _, m := range seen {
			if !containsString(info.Models, m) {
				out = append(out, counterReading{Key: perModelKey(endpoint, m), At: start})
			}
		}
	}
	names := append([]string(nil), info.Models...)
	for m := range totals {
		if !containsString(names, m) {
			names = append(names, m)
		}
	}
	sort.Strings(names)
	for _, m := range names {
		t := totals[m]
		out = append(out, counterReading{Key: perModelKey(endpoint, m), Prompt: t.prompt, Generated: t.generated})
	}
	return out, nil
}

// queueRecordModel is the model ID a usage record belongs to: the name the
// client asked for, mapped back to the node's model ID when it serves it.
func queueRecordModel(r usageQueueRecord, names map[string]string) string {
	name := strings.TrimSpace(r.Alias)
	if name == "" {
		name = strings.TrimSpace(r.Model)
	}
	if id, ok := names[name]; ok {
		return id
	}
	if name == "" {
		return "unknown"
	}
	return name
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// management GETs a CLIProxyAPI management route and decodes its JSON.
func (b *BackendUsageSampler) management(ctx context.Context, url string, into any) error {
	return b.managementRequest(ctx, http.MethodGet, url, nil, into)
}

// managementRequest calls a CLIProxyAPI management endpoint. body, when not
// nil, is sent as JSON. into receives the JSON answer, or the raw bytes when it
// is a *[]byte; nil discards it.
func (b *BackendUsageSampler) managementRequest(ctx context.Context, method, url string, body, into any) error {
	// The management key controls the proxy and its accounts. A 404 from some
	// endpoint's /metrics is no evidence that endpoint is a proxy, so the key
	// is never sent off this machine, whatever asked for it.
	if !onThisMachine(url) {
		return fmt.Errorf("not on this machine — the CLIProxyAPI management key is only sent to a proxy on loopback")
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+b.managementKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return fmt.Errorf("unreachable: %v", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("CLIProxyAPI rejected the management key (HTTP %d)", resp.StatusCode)
	case method != http.MethodGet && resp.StatusCode/100 != 2:
		// A write names one thing; the proxy says why it refused it.
		var e struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&e)
		if e.Error != "" {
			return fmt.Errorf("CLIProxyAPI refused (HTTP %d): %s", resp.StatusCode, e.Error)
		}
		return fmt.Errorf("CLIProxyAPI refused (HTTP %d)", resp.StatusCode)
	case resp.StatusCode == http.StatusNotFound:
		return fmt.Errorf("no metrics endpoint and no CLIProxyAPI management API (HTTP 404)")
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("CLIProxyAPI management API answered HTTP %d", resp.StatusCode)
	}
	switch dst := into.(type) {
	case nil:
		return nil
	case *[]byte:
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAuthFileBytes+1))
		if err != nil {
			return fmt.Errorf("unreadable CLIProxyAPI answer: %v", err)
		}
		if len(raw) > maxAuthFileBytes {
			return fmt.Errorf("CLIProxyAPI answer is larger than %d bytes", maxAuthFileBytes)
		}
		*dst = raw
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(into); err != nil {
		return fmt.Errorf("unreadable CLIProxyAPI usage: %v", err)
	}
	return nil
}

// Status reports every endpoint and whether it is measured.
func (b *BackendUsageSampler) Status() []BackendEndpointStatus {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]BackendEndpointStatus, 0, len(b.status))
	for _, st := range b.status {
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Endpoint < out[j].Endpoint })
	return out
}

// generatedDeltas turns an endpoint's cumulative samples, oldest first, into
// tokens generated per bucket.
func generatedDeltas(samples []BackendUsageSample, bucketOf func(time.Time) time.Time) map[time.Time]float64 {
	return counterDeltas(samples, bucketOf, func(s BackendUsageSample) float64 { return s.Generated })
}

// promptDeltas is generatedDeltas for the prompt counter: prompt tokens the
// server processed, which excludes tokens served from its prompt cache.
func promptDeltas(samples []BackendUsageSample, bucketOf func(time.Time) time.Time) map[time.Time]float64 {
	return counterDeltas(samples, bucketOf, func(s BackendUsageSample) float64 { return s.Prompt })
}

// counterDeltas turns one cumulative counter into its increase per bucket. A
// counter that goes down means the server restarted; the new reading is then
// the work done since.
func counterDeltas(samples []BackendUsageSample, bucketOf func(time.Time) time.Time, value func(BackendUsageSample) float64) map[time.Time]float64 {
	out := make(map[time.Time]float64)
	for i := 1; i < len(samples); i++ {
		d := value(samples[i]) - value(samples[i-1])
		if d < 0 {
			d = value(samples[i])
		}
		if d > 0 {
			out[bucketOf(samples[i].Time)] += d
		}
	}
	return out
}
