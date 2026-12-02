package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// stubAPI serves a /models list from a mutable slice, so a test can "release"
// a model the code has never seen and check it is picked up with no code change.
func stubAPI(models *[]map[string]any, lat map[string]time.Duration, hits *int32) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			atomic.AddInt32(hits, 1)
			json.NewEncoder(w).Encode(map[string]any{"data": *models, "has_more": false})
		case "/chat/completions":
			var b struct{ Model string }
			json.NewDecoder(r.Body).Decode(&b)
			time.Sleep(lat[b.Model])
			fmt.Fprint(w, `{"choices":[{"message":{"content":"x"}}]}`)
		}
	}))
}

func model(id, line, created string) map[string]any {
	return map[string]any{"id": id, "line": line, "created_at": created, "lifecycle": "active", "max_input_tokens": 100000}
}

func TestAnthRouterPicksUnseenModelsFromList(t *testing.T) {
	models := []map[string]any{
		model("zz-small-1", "zz-small", "2026-01-01T00:00:00Z"),
		model("zz-big-1", "zz-big", "2026-01-01T00:00:00Z"),
	}
	lat := map[string]time.Duration{"zz-small-1": 5 * time.Millisecond, "zz-big-1": 60 * time.Millisecond}
	var hits int32
	srv := stubAPI(&models, lat, &hits)
	defer srv.Close()
	t.Setenv("PILOT_ANTHROPIC_BASE", srv.URL)
	r := newAnthRouter("k")
	if err := r.refresh(true); err != nil {
		t.Fatal(err)
	}
	if got := r.choose(false).ID; got != "zz-small-1" {
		t.Fatalf("fast=%s", got)
	}
	if got := r.choose(true).ID; got != "zz-big-1" {
		t.Fatalf("strong=%s", got)
	}

	// Anthropic "releases" models nobody has seen: a newer model in an existing line,
	// a brand-new line that is quick, and one that is retired (must be ignored).
	models = append(models,
		model("zz-big-2", "zz-big", "2026-06-01T00:00:00Z"),
		model("qq-novel-9", "qq-novel", "2026-06-02T00:00:00Z"),
		map[string]any{"id": "old-1", "line": "old", "created_at": "2026-07-01T00:00:00Z", "lifecycle": "retired"})
	lat["zz-big-2"] = 70 * time.Millisecond
	lat["qq-novel-9"] = 1 * time.Millisecond
	if err := r.refresh(false); err != nil { // inside the TTL: no re-fetch, no change
		t.Fatal(err)
	}
	if r.choose(true).ID != "zz-big-1" {
		t.Fatal("refetched inside TTL")
	}
	r.fetched = time.Now().Add(-2 * anthropicRefreshTTL) // TTL elapsed
	if err := r.refresh(false); err != nil {
		t.Fatal(err)
	}
	if got := r.choose(false).ID; got != "qq-novel-9" {
		t.Fatalf("new quick line not picked up: fast=%s", got)
	}
	if got := r.choose(true).ID; got != "zz-big-2" {
		t.Fatalf("newest of the heavy line not picked: strong=%s", got)
	}
}

func TestAnthRouterFetchFailureKeepsLastTiers(t *testing.T) {
	r := &anthRouter{latCache: map[string]time.Duration{}}
	r.fast, r.strong = anthModel{ID: "a"}, anthModel{ID: "b"}
	r.fetch = func(string, string) ([]anthModel, error) { return nil, fmt.Errorf("down") }
	if err := r.refresh(true); err == nil {
		t.Fatal("want error")
	}
	if r.choose(false).ID != "a" || r.choose(true).ID != "b" {
		t.Fatal("tiers lost on fetch failure")
	}
}

func TestPickTiersSingleLine(t *testing.T) {
	c := []anthModel{{ID: "only", Created: time.Now()}}
	f, s := pickTiers(c, func(string) (time.Duration, bool) { return time.Millisecond, true })
	if f.ID != "only" || s.ID != "only" {
		t.Fatal("single model must serve both tiers")
	}
}

func TestIsHardIntent(t *testing.T) {
	if isHardIntent("what time is it") {
		t.Fatal("easy flagged hard")
	}
	if !isHardIntent("why does this loop forever, explain how the planner decides") {
		t.Fatal("hard not flagged")
	}
}
