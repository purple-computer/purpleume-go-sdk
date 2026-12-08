package rtc

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultAPIURL  = "https://api.purpleume.com"
	endpointBudget = 1500 * time.Millisecond
	pingSamples    = 3
	// An endpoint's score is its round-trip time plus this per percent of load.
	loadWeight    = 500 * time.Microsecond
	overloadedPct = 90
)

// endpoint is a server to connect to: an edge normally, a core when no edge
// can be used, the region's own URL as the last resort.
type endpoint struct {
	url  string
	core bool
}

type measured struct {
	endpoint
	edgeID, pop string
	rtt         time.Duration
	load        float64
}

// chooseEndpoints returns where to connect, best first, always ending with
// the region's URL. Whatever goes wrong here ends there too, within
// endpointBudget.
func (r *Room) chooseEndpoints(ctx context.Context, claims tokenClaims, exclude string) ([]endpoint, error) {
	if r.opts.URL != "" {
		u, err := signalingURL(r.opts.URL)
		if err != nil {
			return nil, err
		}
		return []endpoint{{url: u}}, nil
	}
	home := regionURL(claims.Region)
	if r.opts.DisableEdges {
		return []endpoint{{url: home}}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, endpointBudget)
	defer cancel()
	cands, listed := r.listEndpoints(ctx, claims.Region)
	if listed != "" {
		home = listed
	}
	var (
		mu      sync.Mutex
		results []measured
		wg      sync.WaitGroup
	)
	for _, c := range cands {
		if c.url == exclude || c.url == home {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if rtt, load, err := r.ping(ctx, c.ping); err == nil {
				mu.Lock()
				results = append(results, measured{endpoint{c.url, c.core}, c.id, c.pop, rtt, load})
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return append(rank(results, claims.Room), endpoint{url: home}), nil
}

// rank orders measured endpoints: edges by location and the room's place in
// it (rankEdges), overloaded ones only when there is nothing else, then cores
// by round-trip time.
func rank(results []measured, room string) []endpoint {
	var edges, cores []measured
	for _, m := range results {
		if m.core {
			cores = append(cores, m)
		} else {
			edges = append(edges, m)
		}
	}
	if slices.ContainsFunc(edges, func(m measured) bool { return m.load < overloadedPct }) {
		edges = slices.DeleteFunc(edges, func(m measured) bool { return m.load >= overloadedPct })
	}
	score := func(m measured) time.Duration { return m.rtt + time.Duration(m.load*float64(loadWeight)) }
	placed := make([]placedEdge, len(edges))
	for i, m := range edges {
		placed[i] = placedEdge{m.edgeID, m.pop, float64(score(m))}
	}
	sort.SliceStable(cores, func(i, j int) bool { return cores[i].rtt < cores[j].rtt })
	var out []endpoint
	for _, i := range rankEdges(placed, room) {
		out = append(out, edges[i].endpoint)
	}
	for _, m := range cores {
		out = append(out, m.endpoint)
	}
	return out
}

type candidateEndpoint struct {
	url, ping string
	core      bool
	id, pop   string // edges only
}

func (r *Room) listEndpoints(ctx context.Context, region string) (cands []candidateEndpoint, home string) {
	base := strings.TrimRight(r.opts.APIURL, "/")
	if base == "" {
		base = defaultAPIURL
	}
	type node struct {
		ID      string `json:"id"`
		Pop     string `json:"pop"`
		RTCURL  string `json:"rtcUrl"`
		PingURL string `json:"pingUrl"`
		Status  string `json:"status"`
	}
	var body struct {
		Data []struct {
			ID     string `json:"id"`
			RTCURL string `json:"rtcUrl"`
			Edges  []node `json:"edges"`
			Cores  []node `json:"cores"`
		} `json:"data"`
	}
	resp, err := r.get(ctx, base+"/v1/regions")
	if err != nil {
		r.log.Info("the list of servers could not be loaded", "err", err)
		return nil, ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body) != nil {
		r.log.Info("the list of servers could not be read", "status", resp.StatusCode)
		return nil, ""
	}
	// "sjc" is the old name of "global" (a room joined with either is the same
	// room): a list without an "sjc" entry gives the one of "global".
	want := region
	if region == "sjc" {
		want = "global"
		for _, reg := range body.Data {
			if reg.ID == region {
				want = region
			}
		}
	}
	for _, reg := range body.Data {
		if reg.ID != want {
			continue
		}
		home, _ = signalingURL(reg.RTCURL)
		add := func(n node, core bool, statuses ...string) {
			u, err := signalingURL(n.RTCURL)
			if err == nil && n.PingURL != "" && (n.Status == "" || slices.Contains(statuses, n.Status)) {
				c := candidateEndpoint{url: u, ping: n.PingURL, core: core}
				if !core {
					c.id, c.pop = n.ID, n.Pop
				}
				cands = append(cands, c)
			}
		}
		for _, n := range reg.Edges {
			add(n, false, "available")
		}
		for _, n := range reg.Cores {
			add(n, true, "available", "degraded")
		}
	}
	return cands, home
}

// ping measures the round-trip time over a warm connection: the median of a
// few requests after one that pays for DNS, TCP and TLS.
func (r *Room) ping(ctx context.Context, url string) (rtt time.Duration, load float64, err error) {
	var samples []time.Duration
	for i := 0; i <= pingSamples; i++ {
		start := time.Now()
		resp, err := r.get(ctx, url)
		if err != nil {
			if len(samples) > 0 {
				break // the time is up: what was measured counts
			}
			return 0, 0, err
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			return 0, 0, fmt.Errorf("ping: HTTP %d", resp.StatusCode)
		}
		if l, ok := serverLoad(resp.Header.Get("Server-Timing")); ok {
			load = l
		}
		if i > 0 {
			samples = append(samples, time.Since(start))
		}
	}
	slices.Sort(samples)
	return samples[len(samples)/2], load, nil
}

func (r *Room) get(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "purpleume-go-rtc/"+Version)
	return r.httpClient().Do(req)
}

func (r *Room) httpClient() *http.Client {
	if r.opts.HTTPClient != nil {
		return r.opts.HTTPClient
	}
	return http.DefaultClient
}

// serverLoad reads the load in percent from `Server-Timing: load;dur=42`.
func serverLoad(header string) (float64, bool) {
	for _, entry := range strings.Split(header, ",") {
		params := strings.Split(entry, ";")
		if !strings.EqualFold(strings.TrimSpace(params[0]), "load") {
			continue
		}
		for _, p := range params[1:] {
			if v, ok := strings.CutPrefix(strings.TrimSpace(p), "dur="); ok {
				if f, err := strconv.ParseFloat(v, 64); err == nil {
					return min(100, max(0, f)), true
				}
			}
		}
	}
	return 0, false
}
