package main

// Runtime model choice for -provider anthropic.
//
// Nothing here knows a model id or family name. The list comes from the API
// (GET {base}/models) every refresh interval, so a model Anthropic adds later is
// considered on the next refresh with no code change. Selection uses only what
// the API returns about each model: lifecycle (skip retired/deprecated), `line`
// (the API's own opaque family label; newest created_at wins inside a line),
// and a live latency probe per candidate line. Intent (the same hard/easy test
// the DeepSeek router uses) then picks the quickest line for ordinary turns and
// the slowest (largest) line for hard ones. An explicit -model bypasses all of it.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	anthropicDefaultBase = "https://api.anthropic.com/v1"
	anthropicRefreshTTL  = 10 * time.Minute
)

type anthModel struct {
	ID       string
	Line     string
	Created  time.Time
	MaxInput int
	Retiring bool
	Inactive bool
}

func anthropicBase() string {
	if b := os.Getenv("PILOT_ANTHROPIC_BASE"); b != "" {
		return strings.TrimRight(b, "/")
	}
	return anthropicDefaultBase
}

// fetchAnthropicModels lists the models the key can use, following pagination.
func fetchAnthropicModels(base, apiKey string) ([]anthModel, error) {
	var all []anthModel
	after := ""
	for page := 0; page < 20; page++ {
		url := base + "/models?limit=1000"
		if after != "" {
			url += "&after_id=" + after
		}
		req, _ := http.NewRequest("GET", url, nil)
		req.Header.Set("x-api-key", apiKey)
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("anthropic-version", "2023-06-01")
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			return nil, err
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			return nil, fmt.Errorf("models %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
		}
		var out struct {
			Data []struct {
				ID           string  `json:"id"`
				Line         string  `json:"line"`
				CreatedAt    string  `json:"created_at"`
				MaxInput     int     `json:"max_input_tokens"`
				Lifecycle    string  `json:"lifecycle"`
				DeprecatedAt *string `json:"deprecated_at"`
				RetiresAt    *string `json:"retires_at"`
			} `json:"data"`
			HasMore bool   `json:"has_more"`
			LastID  string `json:"last_id"`
		}
		if err := json.Unmarshal(b, &out); err != nil {
			return nil, err
		}
		for _, m := range out.Data {
			t, _ := time.Parse(time.RFC3339, m.CreatedAt)
			all = append(all, anthModel{ID: m.ID, Line: m.Line, Created: t, MaxInput: m.MaxInput,
				Inactive: m.Lifecycle != "" && m.Lifecycle != "active",
				Retiring: m.DeprecatedAt != nil || m.RetiresAt != nil})
		}
		if !out.HasMore || out.LastID == "" {
			break
		}
		after = out.LastID
	}
	if len(all) == 0 {
		return nil, fmt.Errorf("models: empty list")
	}
	return all, nil
}

// candidateLines keeps usable models and returns the newest model of each line.
// A model with no `line` is its own line. Deprecated/retiring models are used
// only if nothing else is left.
func candidateLines(ms []anthModel) []anthModel {
	pick := func(allowRetiring bool) []anthModel {
		best := map[string]anthModel{}
		for _, m := range ms {
			if m.Inactive || (m.Retiring && !allowRetiring) {
				continue
			}
			k := m.Line
			if k == "" {
				k = m.ID
			}
			if cur, ok := best[k]; !ok || m.Created.After(cur.Created) {
				best[k] = m
			}
		}
		out := make([]anthModel, 0, len(best))
		for _, m := range best {
			out = append(out, m)
		}
		sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
		return out
	}
	if c := pick(false); len(c) > 0 {
		return c
	}
	return pick(true)
}

// pickTiers chooses (fast, strong) from candidate lines by measured latency:
// the quickest line serves ordinary turns, the slowest (the heaviest) serves hard
// ones. lat returns the measured round-trip for a model id, ok=false if unmeasured.
// With fewer than two measured lines both tiers are the newest model overall.
func pickTiers(cands []anthModel, lat func(id string) (time.Duration, bool)) (fast, strong anthModel) {
	if len(cands) == 0 {
		return
	}
	newest := cands[0]
	for _, m := range cands {
		if m.Created.After(newest.Created) {
			newest = m
		}
	}
	type ml struct {
		m anthModel
		d time.Duration
	}
	var meas []ml
	for _, m := range cands {
		if d, ok := lat(m.ID); ok {
			meas = append(meas, ml{m, d})
		}
	}
	if len(meas) < 2 {
		return newest, newest
	}
	sort.Slice(meas, func(i, j int) bool { return meas[i].d < meas[j].d })
	return meas[0].m, meas[len(meas)-1].m
}

// probeAnthropic times one tiny completion. It is a latency probe only; the
// answer is discarded. A short generation (not one token) so per-token speed counts, not just connection latency; best of three runs to damp noise.
func probeAnthropic(base, apiKey, model string) (time.Duration, bool) {
	best := time.Duration(0)
	for i := 0; i < 3; i++ {
		body, _ := json.Marshal(map[string]any{"model": model, "max_tokens": 64,
			"messages": []map[string]string{{"role": "user", "content": "Count from 1 to 40 separated by spaces. Output only the numbers."}}})
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		req, _ := http.NewRequestWithContext(ctx, "POST", base+"/chat/completions", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+apiKey)
		t0 := time.Now()
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == 200 {
				if d := time.Since(t0); best == 0 || d < best {
					best = d
				}
			}
		}
		cancel()
	}
	return best, best > 0
}

// anthRouter holds the discovered tiers and re-fetches them when stale.
type anthRouter struct {
	mu       sync.Mutex
	base     string
	key      string
	fetched  time.Time
	fast     anthModel
	strong   anthModel
	latCache map[string]time.Duration // by model id; a new id is probed once
	fetch    func(base, key string) ([]anthModel, error)
	probe    func(base, key, model string) (time.Duration, bool)
}

func newAnthRouter(key string) *anthRouter {
	return &anthRouter{base: anthropicBase(), key: key, latCache: map[string]time.Duration{},
		fetch: fetchAnthropicModels, probe: probeAnthropic}
}

// refresh re-reads the model list when older than the TTL (or force). On a
// fetch error the previous tiers stay in use.
func (r *anthRouter) refresh(force bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !force && !r.fetched.IsZero() && time.Since(r.fetched) < anthropicRefreshTTL {
		return nil
	}
	ms, err := r.fetch(r.base, r.key)
	if err != nil {
		return err
	}
	cands := candidateLines(ms)
	var wg sync.WaitGroup
	var lmu sync.Mutex
	for _, c := range cands {
		if _, ok := r.latCache[c.ID]; ok {
			continue
		}
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			if d, ok := r.probe(r.base, r.key, id); ok {
				lmu.Lock()
				r.latCache[id] = d
				lmu.Unlock()
			}
		}(c.ID)
	}
	wg.Wait()
	r.fast, r.strong = pickTiers(cands, func(id string) (time.Duration, bool) { d, ok := r.latCache[id]; return d, ok })
	r.fetched = time.Now()
	return nil
}

// choose returns the model for this turn.
func (r *anthRouter) choose(hard bool) anthModel {
	r.mu.Lock()
	defer r.mu.Unlock()
	if hard {
		return r.strong
	}
	return r.fast
}

// isHardIntent is the DeepSeek router's difficulty test, shared so both providers
// read intent the same way.
func isHardIntent(userLine string) bool {
	l := strings.ToLower(userLine)
	if len(userLine) > 240 {
		return true
	}
	for _, kw := range []string{"why", "design", "architect", "debate", "analyz", "compare",
		"plan", "refactor", "strateg", "trade-off", "tradeoff", "decide", "evaluate", "reason",
		"prove", "root cause", "orchestrat", "redesign", "critique", "explain how", "step by step",
		"figure out", "think through", "weigh", "implications", "consequence"} {
		if strings.Contains(l, kw) {
			return true
		}
	}
	return false
}
