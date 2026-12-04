package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/swanchain/computing-provider-v2/conf"
	"github.com/swanchain/computing-provider-v2/internal/computing"
)

// maxMergedDepth is how far back a merged page may reach. Merging N streams
// means reading offset+limit rows from each, so depth is bounded; a single
// stream pages through its source directly and is not limited.
const maxMergedDepth = 1000

// maxMergedStreams bounds machines x models x sources, each one history read.
const maxMergedStreams = 64

type mergedQuery struct {
	Machines []string // empty: this node and every peer
	Models   []string // empty: every model
	Sources  []string // empty: every source
	Limit    int
	Offset   int
}

type mergedPage struct {
	Requests []map[string]any `json:"requests"`
	Total    int              `json:"total"`
	Limit    int              `json:"limit"`
	Offset   int              `json:"offset"`
	// MaxDepth is how many of the newest matching rows can be paged through;
	// 0 when the page came from a single stream and is not limited.
	MaxDepth int `json:"max_depth"`
	// Every machine that can be chosen: this node first, then each peer.
	Machines []string `json:"machines"`
	// Machines that could not be read, with why. Their rows are missing from
	// the page and their requests from the total.
	Errors map[string]string `json:"errors,omitempty"`
}

// localHistory reads this node's own history; a function so tests need no
// inference service.
type localHistory func(computing.RequestHistoryQuery) computing.RequestHistoryPage

var validSources = map[string]bool{
	string(computing.SourceHub): true, string(computing.SourceHealth): true,
	string(computing.SourceSelfCheck): true, string(computing.SourceLocal): true,
}

// mergeRequests reads request history from this node and its peers, with
// any number of models and sources, and returns one page newest first. Each
// read uses a single model and a single source, the filters every node
// understands, so an older peer needs nothing new; the combinations are
// disjoint, so their totals add up.
func mergeRequests(ctx context.Context, local localHistory, nodeName string, peers []conf.Peer, q mergedQuery) (mergedPage, error) {
	if q.Limit <= 0 {
		q.Limit = 25
	}
	if q.Limit > maxMergedDepth {
		q.Limit = maxMergedDepth
	}
	if q.Offset < 0 {
		q.Offset = 0
	}
	for _, s := range q.Sources {
		if !validSources[s] {
			return mergedPage{}, fmt.Errorf("unknown source %q", s)
		}
	}
	known := map[string]*conf.Peer{}
	for i := range peers {
		known[peers[i].Name] = &peers[i]
	}
	machines := q.Machines
	if len(machines) == 0 {
		machines = append([]string{nodeName}, peerNames(peers)...)
	}
	for _, m := range machines {
		if _, ok := known[m]; !ok && m != nodeName {
			return mergedPage{}, fmt.Errorf("unknown machine %q", m)
		}
	}
	models, sources := orAll(q.Models), orAll(q.Sources)
	streams := len(machines) * len(models) * len(sources)
	if streams > maxMergedStreams {
		return mergedPage{}, fmt.Errorf("%d machine, model and source combinations; at most %d", streams, maxMergedStreams)
	}

	// One stream pages through its source directly; several are each read
	// from the newest row down to the requested depth and merged.
	limit, offset, maxDepth := q.Limit, q.Offset, 0
	if streams > 1 {
		if q.Offset+q.Limit > maxMergedDepth {
			return mergedPage{}, fmt.Errorf("only the newest %d requests can be paged through across machines, models or sources; narrow the filters to go further back", maxMergedDepth)
		}
		limit, offset, maxDepth = q.Offset+q.Limit, 0, maxMergedDepth
	}

	type result struct {
		machine string
		rows    []map[string]any
		total   int
		err     error
	}
	var wg sync.WaitGroup
	results := make(chan result, streams)
	for _, machine := range machines {
		for _, model := range models {
			for _, source := range sources {
				wg.Add(1)
				go func(machine, model, source string) {
					defer wg.Done()
					r := result{machine: machine}
					if machine == nodeName && known[machine] == nil {
						page := local(computing.RequestHistoryQuery{Limit: limit, Offset: offset, Model: model, Source: source})
						r.total = page.Total
						raw, err := json.Marshal(page.Requests)
						if err == nil {
							err = json.Unmarshal(raw, &r.rows)
						}
						r.err = err
					} else {
						v := url.Values{"limit": {strconv.Itoa(limit)}, "offset": {strconv.Itoa(offset)}, "model": {model}, "source": {source}}
						var raw json.RawMessage
						raw, _, r.err = fetchPeerRequests(ctx, peers, machine, v)
						if r.err == nil {
							var page struct {
								Requests []map[string]any `json:"requests"`
								Total    int              `json:"total"`
							}
							if r.err = json.Unmarshal(raw, &page); r.err == nil {
								r.rows, r.total = page.Requests, page.Total
							}
						}
					}
					results <- r
				}(machine, model, source)
			}
		}
	}
	wg.Wait()
	close(results)

	out := mergedPage{Requests: []map[string]any{}, Limit: q.Limit, Offset: q.Offset, MaxDepth: maxDepth,
		Machines: append([]string{nodeName}, peerNames(peers)...)}
	var rows []map[string]any
	for r := range results {
		if r.err != nil {
			if out.Errors == nil {
				out.Errors = map[string]string{}
			}
			out.Errors[r.machine] = r.err.Error()
			continue
		}
		out.Total += r.total
		for _, row := range r.rows {
			row["machine"] = r.machine
			rows = append(rows, row)
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		ti, tj := startTime(rows[i]), startTime(rows[j])
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		return fmt.Sprint(rows[i]["machine"], rows[i]["request_id"]) < fmt.Sprint(rows[j]["machine"], rows[j]["request_id"])
	})
	if streams > 1 {
		if q.Offset < len(rows) {
			rows = rows[q.Offset:]
		} else {
			rows = nil
		}
	}
	if len(rows) > q.Limit {
		rows = rows[:q.Limit]
	}
	out.Requests = append(out.Requests, rows...)
	return out, nil
}

func orAll(v []string) []string {
	if len(v) == 0 {
		return []string{""}
	}
	return v
}

func startTime(row map[string]any) time.Time {
	s, _ := row["start_time"].(string)
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}
