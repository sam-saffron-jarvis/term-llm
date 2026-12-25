package modelsdev

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

const stableWritesFixture = `{
 "anthropic":{"models":{
  "opus":{"cost":{"input":4,"output":20,"cache_read":0.2,"cache_write":5}},
  "tiered":{"cost":{"input":0.1,"output":0.5,"cache_write":0.125,
   "tiers":[{"input":0.5,"output":2.5,"cache_write":0.625,"tier":{"type":"context","size":100000}}]}},
  "repriced":{"cost":{"input":3,"output":15,"cache_write":3.75}},
  "odd":{"cost":{"input":1,"output":5,"cache_write":1.25}}
 }},
 "reseller":{"models":{"opus":{"cost":{"input":4,"output":20,"cache_write":5}}}},
 "openai":{"models":{"gpt":{"cost":{"input":2,"output":8,"cache_write":2.5}}}}
}`

const v2WritesFixture = `{
 "anthropic":{"models":{
  "opus":{"cost":{"text":{"input":{"price":4,"cache":{"read":0.2,"write":{"5m":5,"1h":8}}},"output":{"price":20}}}},
  "tiered":{"cost":{"text":{"input":{"price":0.1,"cache":{"write":{"5m":0.125,"1h":0.2}},"overrides":[
   {"when":{"region":{"equals":"us"}},"price":0.5,"cache":{"write":{"5m":0.625,"1h":9}}},
   {"when":{"context":{"gt":100000},"service_tier":{"equals":"fast"}},"price":0.5,"cache":{"write":{"5m":0.625,"1h":9}}},
   {"when":{"context":{"gt":100000}},"price":0.5,"cache":{"write":{"5m":0.625,"1h":1}}}]}}}},
  "repriced":{"cost":{"text":{"input":{"price":2,"cache":{"write":{"5m":2.5,"1h":4}}}}}},
  "odd":{"cost":{"text":{"input":"schema changed"}}},
  "brand-new":{"cost":{"text":{"input":{"price":1,"cache":{"write":{"5m":1.25,"1h":2}}}}}}
 }},
 "reseller":{"models":{"opus":{"cost":{"text":{"input":{"price":4,"cache":{"write":{"5m":5,"1h":4}}}}}}}},
 "openai":{"models":{"gpt":{"cost":{"text":{"input":{"price":2,"cache":{"write":2.5}}}}}}}
}`

func writesClient(t *testing.T, dir string, v2 func() (int, string)) *Client {
	t.Helper()
	return NewClient(dir, &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, stableWritesFixture
		if req.URL.Path == cacheWritePath {
			status, body = v2()
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})})
}

func oneHour(t *testing.T, client *Client, provider, model string) *float64 {
	t.Helper()
	entry, _, ok := client.Lookup(provider, model)
	if !ok || entry.Cost == nil {
		t.Fatalf("%s/%s missing", provider, model)
	}
	return entry.Cost.CacheWrite1h
}

func TestRefreshAddsPublishedOneHourWrites(t *testing.T) {
	dir := t.TempDir()
	client := writesClient(t, dir, func() (int, string) { return http.StatusOK, v2WritesFixture })
	must.NoErr(t, client.Refresh(context.Background()))
	reloaded := NewClient(dir, nil)
	must.NoErr(t, reloaded.Load())
	for _, c := range []*Client{client, reloaded} {
		if got := oneHour(t, c, "anthropic", "opus"); got == nil || *got != 8 {
			t.Fatalf("one-hour price = %v", got)
		}
		// A reseller's own price wins over any assumed multiple of input.
		if got := oneHour(t, c, "reseller", "opus"); got == nil || *got != 4 {
			t.Fatalf("reseller one-hour price = %v", got)
		}
		tiered, _, _ := c.Lookup("anthropic", "tiered")
		if got := tiered.Cost.Tiers[0].CacheWrite1h; *tiered.Cost.CacheWrite1h != 0.2 || got == nil || *got != 1 {
			t.Fatalf("tier one-hour price = %v", got)
		}
		for _, missing := range [][2]string{{"anthropic", "repriced"}, {"anthropic", "odd"}, {"openai", "gpt"}} {
			if got := oneHour(t, c, missing[0], missing[1]); got != nil {
				t.Fatalf("%v invented a one-hour price: %v", missing, *got)
			}
		}
		if _, _, found := c.Lookup("anthropic", "brand-new"); found {
			t.Fatal("supplement added a model to the catalog")
		}
	}
	entry, _, _ := client.Lookup("anthropic", "opus")
	*entry.Cost.CacheWrite1h = 99
	if *oneHour(t, client, "anthropic", "opus") != 8 {
		t.Fatal("caller mutated the shared snapshot")
	}
}

func TestRefreshSurvivesMissingOneHourFeed(t *testing.T) {
	for name, response := range map[string]string{"gone": "", "malformed": "{", "reshaped": `{"providers":[]}`} {
		t.Run(name, func(t *testing.T) {
			status, body := http.StatusOK, v2WritesFixture
			client := writesClient(t, t.TempDir(), func() (int, string) { return status, body })
			must.NoErr(t, client.Refresh(context.Background()))
			body = response
			if response == "" {
				status = http.StatusNotFound
			}
			must.NoErr(t, client.ForceRefresh(context.Background()), "supplement failure blocked ordinary prices")
			if got := oneHour(t, client, "anthropic", "opus"); got == nil || *got != 8 {
				t.Fatalf("last known one-hour price lost: %v", got)
			}
		})
	}
}

func TestOlderSnapshotIsUsableButRefreshedForOneHourWrites(t *testing.T) {
	dir := t.TempDir()
	at := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
	old := `{"version":1,"fetched_at":"` + at + `","catalog":` + stableWritesFixture + `}`
	must.NoErr(t, os.WriteFile(filepath.Join(dir, CacheFile), []byte(old), 0o600))
	// A custom endpoint has no one-hour feed, so an early refresh is pointless.
	custom := NewClient(dir, &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		t.Errorf("fresh snapshot refetched from %s", req.URL)
		return nil, http.ErrServerClosed
	})})
	custom.Endpoint = "https://catalog.example/api.json"
	must.NoErr(t, custom.Refresh(context.Background()))
	requests := 0
	client := writesClient(t, dir, func() (int, string) { requests++; return http.StatusOK, v2WritesFixture })
	must.NoErr(t, client.Load())
	if got := oneHour(t, client, "anthropic", "opus"); got != nil {
		t.Fatalf("unexpected one-hour price %v", *got)
	}
	for range 2 {
		must.NoErr(t, client.Refresh(context.Background()))
	}
	if got := oneHour(t, client, "anthropic", "opus"); got == nil || *got != 8 || requests != 1 {
		t.Fatalf("one-hour price = %v after %d requests", got, requests)
	}
}
