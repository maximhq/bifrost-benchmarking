package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDistributionIsExact(t *testing.T) {
	xs := make([]float64, 0, 101)
	for i := 100; i >= 0; i-- { // unsorted input
		xs = append(xs, float64(i))
	}
	d := distribution(xs)
	for name, got := range map[string]float64{"mean": d.Mean, "p50": d.P50, "p90": d.P90, "p99": d.P99, "max": d.Max} {
		want := map[string]float64{"mean": 50, "p50": 50, "p90": 90, "p99": 99, "max": 100}[name]
		if math.Abs(got-want) > 1e-9 {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
	if got := distribution([]float64{1, 2}).P50; got != 1.5 {
		t.Errorf("p50 of {1,2} = %v, want 1.5 (interpolated)", got)
	}
	if got := distribution(nil); got != (latencyMs{}) {
		t.Errorf("empty distribution = %+v", got)
	}
}

// fakeLogs serves /api/logs from rows, paging with limit and offset. With
// filterUA false it ignores the user_agents filter, like builds without it.
func fakeLogs(t *testing.T, rows []map[string]any, filterUA bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/logs" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		providers := map[string]bool{}
		for _, p := range strings.Split(q.Get("providers"), ",") {
			providers[p] = true
		}
		var match []map[string]any
		for _, row := range rows {
			if !providers[fmt.Sprint(row["provider"])] {
				continue
			}
			if filterUA && row["user_agent"] != q.Get("user_agents") {
				continue
			}
			match = append(match, row)
		}
		limit, _ := strconv.Atoi(q.Get("limit"))
		offset, _ := strconv.Atoi(q.Get("offset"))
		page := []map[string]any{}
		for i := offset; i < len(match) && i < offset+limit; i++ {
			page = append(page, match[i])
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"logs":       page,
			"pagination": map[string]any{"limit": limit, "offset": offset, "total_count": len(match)},
		})
	}))
}

func logRows(provider, ua string, n int, overhead float64) []map[string]any {
	rows := make([]map[string]any, n)
	for i := range rows {
		rows[i] = map[string]any{
			"provider":         provider,
			"user_agent":       ua,
			"latency":          20 + overhead,
			"upstream_latency": 20.0,
			"overhead_latency": overhead,
		}
	}
	return rows
}

func TestCollectBifrostTimings(t *testing.T) {
	const ua = userAgentPrefix + "smoke-mock-1"
	providers := []*Provider{{Name: "smoke-mock-a"}, {Name: "smoke-mock-b"}}
	// More rows than one page, plus rows the run must not count: the verify
	// requests, an earlier run and another provider.
	var rows []map[string]any
	rows = append(rows, logRows("smoke-mock-a", ua, 1200, 1)...)
	rows = append(rows, logRows("smoke-mock-b", ua, 300, 3)...)
	rows[len(rows)-1]["number_of_retries"] = 2
	rows = append(rows, logRows("smoke-mock-a", verifyUserAgent, 1, 500)...)
	rows = append(rows, logRows("smoke-mock-b", userAgentPrefix+"smoke-mock-0", 50, 500)...)
	rows = append(rows, logRows("openai", ua, 10, 500)...)

	for _, filterUA := range []bool{true, false} {
		t.Run(fmt.Sprintf("server filters user agent=%v", filterUA), func(t *testing.T) {
			srv := fakeLogs(t, rows, filterUA)
			defer srv.Close()
			bf := newBifrostClient(&Config{BifrostURL: srv.URL})
			timings, err := collectBifrostTimings(context.Background(), bf, providers, ua, time.Now(), time.Now(), 1500)
			if err != nil {
				t.Fatal(err)
			}
			if a, b, all := timings["smoke-mock-a"], timings["smoke-mock-b"], timings[""]; a.Logged != 1200 || b.Logged != 300 || all.Logged != 1500 {
				t.Fatalf("logged a=%d b=%d all=%d, want 1200, 300, 1500", a.Logged, b.Logged, all.Logged)
			}
			if got := timings["smoke-mock-a"].OverheadMs; got.P50 != 1 || got.Max != 1 {
				t.Errorf("smoke-mock-a overhead = %+v, want 1ms throughout", got)
			}
			if got := timings["smoke-mock-b"].TotalMs.P50; got != 23 {
				t.Errorf("smoke-mock-b total p50 = %v, want 23", got)
			}
			if b, all := timings["smoke-mock-b"].Retried, timings[""].Retried; b != 1 || all != 1 {
				t.Errorf("retried b=%d all=%d, want 1 and 1", b, all)
			}
			if got := timings[""].OverheadMs.Max; got != 3 {
				t.Errorf("overall overhead max = %v, want 3 (other runs' rows must not count)", got)
			}
		})
	}
}

func TestCollectBifrostTimingsUnavailable(t *testing.T) {
	providers := []*Provider{{Name: "smoke-mock-a"}}
	ua := userAgentPrefix + "x"
	cases := map[string]http.HandlerFunc{
		// Old builds serve their UI for unknown paths.
		"html": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<!doctype html><html></html>"))
		},
		"not found": func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) },
		"no overhead column": func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"logs":[{"provider":"smoke-mock-a","user_agent":"` + ua + `","latency":21}],"pagination":{"total_count":1}}`))
		},
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(h)
			defer srv.Close()
			bf := newBifrostClient(&Config{BifrostURL: srv.URL})
			if _, err := collectBifrostTimings(context.Background(), bf, providers, ua, time.Now(), time.Now(), 1); err == nil {
				t.Fatal("want an error")
			}
		})
	}
}

func TestLogsNullListIsEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"logs":null,"pagination":{"total_count":0}}`))
	}))
	defer srv.Close()
	page, err := newBifrostClient(&Config{BifrostURL: srv.URL}).logs(context.Background(), logsQuery{}, 1, 0)
	if err != nil || page.Logs == nil || len(*page.Logs) != 0 {
		t.Fatalf("page=%+v err=%v, want an empty list", page, err)
	}
}

func TestDoLimitRejectsOversizedBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 2<<20)))
	}))
	defer srv.Close()
	c := newBifrostClient(&Config{BifrostURL: srv.URL})
	if _, _, err := c.doLimit(context.Background(), http.MethodGet, "/big?q=1", nil, 1<<20); err == nil || !strings.Contains(err.Error(), "/big:") {
		t.Fatalf("err = %v, want a size error naming the path without its query", err)
	}
	if _, body, err := c.doLimit(context.Background(), http.MethodGet, "/big", nil, 4<<20); err != nil || len(body) != 2<<20 {
		t.Fatalf("len=%d err=%v, want the whole body under a larger cap", len(body), err)
	}
}
