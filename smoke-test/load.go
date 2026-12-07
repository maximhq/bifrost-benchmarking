package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"text/tabwriter"
	"time"

	vegeta "github.com/tsenart/vegeta/v12/lib"
)

func newLoadClient(cfg *Config) *http.Client {
	return &http.Client{
		Timeout: time.Duration(cfg.RequestTimeoutSeconds) * time.Second,
		Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			MaxIdleConnsPerHost: 100000,
			IdleConnTimeout:     90 * time.Second,
			TLSHandshakeTimeout: 10 * time.Second,
		},
	}
}

func inferenceHeaders(cfg *Config) http.Header {
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	if cfg.APIKey != "" && cfg.InferenceAuth {
		name, value := authHeader(cfg)
		h.Set(name, value)
	}
	if cfg.VirtualKey != "" {
		h.Set("x-bf-vk", cfg.VirtualKey)
	}
	return h
}

// chatBody numbers each request so no cache in front of the mocker can answer it.
func chatBody(model string, n uint64) []byte {
	b, _ := json.Marshal(map[string]any{
		"model": model,
		"messages": []map[string]string{
			{"role": "user", "content": "Smoke test request " + strconv.FormatUint(n, 10) + ". Reply briefly."},
		},
	})
	return b
}

func chatModel(cfg *Config, p *Provider) string { return p.Name + "/" + cfg.Model }

var errVirtualKeyRequired = errors.New("Bifrost requires a virtual key on inference requests")

// verifyProviders sends one request per provider through Bifrost, retrying until
// it gets a chat completion back, since new providers can take a moment to load.
func verifyProviders(ctx context.Context, cfg *Config, providers []*Provider, client *http.Client) error {
	endpoint := cfg.BifrostURL + "/v1/chat/completions"
	headers := inferenceHeaders(cfg)
	headers.Set("User-Agent", verifyUserAgent)
	for _, p := range providers {
		deadline := time.Now().Add(time.Duration(cfg.VerifyTimeoutSeconds) * time.Second)
		for {
			// Bound each attempt by the time left, so a request Bifrost never answers
			// fails the check on time instead of waiting out the client timeout.
			attemptDeadline := deadline
			if floor := time.Now().Add(2 * time.Second); attemptDeadline.Before(floor) {
				attemptDeadline = floor
			}
			attemptCtx, cancel := context.WithDeadline(ctx, attemptDeadline)
			start := time.Now()
			status, body, err := post(attemptCtx, client, endpoint, headers, chatBody(chatModel(cfg, p), 0))
			cancel()
			if err == nil && status == http.StatusOK && hasChoices(body) {
				detail("%-24s ok in %s", p.Name, time.Since(start).Round(time.Millisecond))
				break
			}
			last := ""
			if err != nil {
				last = err.Error()
			} else {
				last = fmt.Sprintf("HTTP %d: %s", status, snippet(body))
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// Credentials do not fix themselves, so stop instead of retrying.
			if status == http.StatusUnauthorized || status == http.StatusForbidden {
				if cfg.VirtualKey == "" && bytes.Contains(bytes.ToLower(body), []byte("virtual key")) {
					return errVirtualKeyRequired
				}
				return fmt.Errorf("%s: Bifrost refused the inference request (%s); check -api-key, -virtual-key and -no-inference-auth", p.Name, last)
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("%s did not answer through Bifrost within %ds; last response: %s", p.Name, cfg.VerifyTimeoutSeconds, last)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(500 * time.Millisecond):
			}
		}
	}
	return nil
}

func post(ctx context.Context, client *http.Client, url string, headers http.Header, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header = headers.Clone()
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, data, err
}

func hasChoices(body []byte) bool {
	var r struct {
		Choices []json.RawMessage `json:"choices"`
	}
	return json.Unmarshal(body, &r) == nil && len(r.Choices) > 0
}

type stats struct {
	metrics vegeta.Metrics
	errors  map[string]int
}

func newStats() *stats { return &stats{errors: map[string]int{}} }

func (s *stats) add(r *vegeta.Result) {
	s.metrics.Add(r)
	if ok(r) {
		return
	}
	reason := r.Error
	if r.Code != 0 {
		reason = fmt.Sprintf("HTTP %d: %s", r.Code, snippet(r.Body))
	}
	if len(reason) > 160 {
		reason = reason[:160] + "..."
	}
	if _, seen := s.errors[reason]; !seen && len(s.errors) >= 10 {
		reason = "other errors"
	}
	s.errors[reason]++
}

func ok(r *vegeta.Result) bool { return r.Error == "" && r.Code >= 200 && r.Code < 300 }

// runLoad gives each provider its own attacker at rate/n requests per second, so
// results stay attributable to a provider. Every request carries userAgent, which
// marks the run in Bifrost's request logs.
func runLoad(ctx context.Context, cfg *Config, providers []*Provider, client *http.Client, userAgent string) ([]*stats, *stats) {
	n := len(providers)
	duration := time.Duration(cfg.DurationSeconds) * time.Second
	// Freq hits every n seconds is Freq/n hits per second, without integer rounding.
	pacer := vegeta.ConstantPacer{Freq: cfg.Rate, Per: time.Duration(n) * time.Second}
	endpoint := cfg.BifrostURL + "/v1/chat/completions"
	headers := inferenceHeaders(cfg)
	headers.Set("User-Agent", userAgent)

	type sample struct {
		i int
		r *vegeta.Result
	}
	samples := make(chan sample, 4096)
	attackers := make([]*vegeta.Attacker, n)
	var wg sync.WaitGroup
	for i, p := range providers {
		attackers[i] = vegeta.NewAttacker(vegeta.Client(client))
		var seq atomic.Uint64
		model := chatModel(cfg, p)
		targeter := func(t *vegeta.Target) error {
			t.Method = http.MethodPost
			t.URL = endpoint
			t.Header = headers.Clone()
			t.Body = chatBody(model, seq.Add(1))
			return nil
		}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for r := range attackers[i].Attack(targeter, pacer, duration, providers[i].Name) {
				samples <- sample{i, r}
			}
		}(i)
	}
	finished := make(chan struct{})
	defer close(finished)
	go func() {
		select {
		case <-ctx.Done():
			for _, a := range attackers {
				a.Stop()
			}
		case <-finished:
		}
	}()
	go func() {
		wg.Wait()
		close(samples)
	}()

	perProvider := make([]*stats, n)
	for i := range perProvider {
		perProvider[i] = newStats()
	}
	overall := newStats()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	start := time.Now()
	var responses, succeeded int
	for open := true; open; {
		select {
		case s, more := <-samples:
			if !more {
				open = false
				break
			}
			perProvider[s.i].add(s.r)
			overall.add(s.r)
			responses++
			if ok(s.r) {
				succeeded++
			}
		case <-ticker.C:
			detail("%4ds  %d responses, %d ok", int(time.Since(start).Seconds()), responses, succeeded)
		}
	}
	for _, s := range perProvider {
		s.metrics.Close()
	}
	overall.metrics.Close()
	return perProvider, overall
}

type latencyMs struct {
	Mean float64 `json:"mean"`
	P50  float64 `json:"p50"`
	P90  float64 `json:"p90"`
	P95  float64 `json:"p95"`
	P99  float64 `json:"p99"`
	Max  float64 `json:"max"`
}

type providerResult struct {
	Provider       string         `json:"provider"`
	Keys           int            `json:"keys,omitempty"`
	MockerLatency  string         `json:"mocker_latency_ms,omitempty"`
	Requests       uint64         `json:"requests"`
	SuccessPercent float64        `json:"success_percent"`
	RequestRate    float64        `json:"request_rate"`
	ThroughputRPS  float64        `json:"throughput_rps"`
	LatencyMs      latencyMs      `json:"latency_ms"`
	StatusCodes    map[string]int `json:"status_codes"`
	Errors         map[string]int `json:"errors,omitempty"`
	// Bifrost is Bifrost's own timing of the same requests, from its request logs.
	Bifrost *bifrostTiming `json:"bifrost,omitempty"`
}

type report struct {
	Timestamp         string           `json:"timestamp"`
	BifrostURL        string           `json:"bifrost_url"`
	Model             string           `json:"model"`
	Rate              int              `json:"rate"`
	DurationSeconds   int              `json:"duration_seconds"`
	MinSuccessPercent float64          `json:"min_success_percent"`
	Passed            bool             `json:"passed"`
	Interrupted       bool             `json:"interrupted,omitempty"`
	Failures          []string         `json:"failures,omitempty"`
	Providers         []providerResult `json:"providers"`
	Overall           providerResult   `json:"overall"`
	// BifrostTimingsNote says why Bifrost's own timings are missing, when they are.
	BifrostTimingsNote string `json:"bifrost_timings_note,omitempty"`
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func toResult(name string, s *stats) providerResult {
	m := &s.metrics
	codes := map[string]int{}
	for code, n := range m.StatusCodes {
		codes[code] = n
	}
	var errs map[string]int
	if len(s.errors) > 0 {
		errs = s.errors
	}
	return providerResult{
		Provider:       name,
		Requests:       m.Requests,
		SuccessPercent: 100 * m.Success,
		RequestRate:    m.Rate,
		ThroughputRPS:  m.Throughput,
		LatencyMs: latencyMs{
			Mean: ms(m.Latencies.Mean), P50: ms(m.Latencies.P50), P90: ms(m.Latencies.P90),
			P95: ms(m.Latencies.P95), P99: ms(m.Latencies.P99), Max: ms(m.Latencies.Max),
		},
		StatusCodes: codes,
		Errors:      errs,
	}
}

func buildReport(cfg *Config, providers []*Provider, perProvider []*stats, overall *stats, interrupted bool) *report {
	rep := &report{
		Interrupted:       interrupted,
		Timestamp:         time.Now().Format(time.RFC3339),
		BifrostURL:        cfg.BifrostURL,
		Model:             cfg.Model,
		Rate:              cfg.Rate,
		DurationSeconds:   cfg.DurationSeconds,
		MinSuccessPercent: cfg.MinSuccessPercent,
		Overall:           toResult("all", overall),
	}
	for i, p := range providers {
		r := toResult(p.Name, perProvider[i])
		r.Keys = len(p.Keys)
		r.MockerLatency = summarize(p.Keys, func(k Key) spec { return k.Latency })
		rep.Providers = append(rep.Providers, r)
		switch {
		case r.Requests == 0:
			rep.Failures = append(rep.Failures, p.Name+": no requests completed")
		case r.SuccessPercent < cfg.MinSuccessPercent:
			rep.Failures = append(rep.Failures, fmt.Sprintf("%s: %.2f%% success, below %.2f%%", p.Name, r.SuccessPercent, cfg.MinSuccessPercent))
		}
	}
	if interrupted {
		rep.Failures = append(rep.Failures, "interrupted before the full duration")
	}
	rep.Passed = len(rep.Failures) == 0
	return rep
}

// attachBifrostTimings adds Bifrost's own timings, keyed by provider name with ""
// for all providers, to the report.
func (rep *report) attachBifrostTimings(timings map[string]*bifrostTiming) {
	for i := range rep.Providers {
		rep.Providers[i].Bifrost = timings[rep.Providers[i].Provider]
	}
	rep.Overall.Bifrost = timings[""]
}

func printReport(cfg *Config, providers []*Provider, rep *report) {
	step("Results")
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(w, "provider\tmocker ms\trequests\tsuccess\trate/s\tok/s\tmean\tp50\tp90\tp99\tmax\t")
	row := func(r providerResult) {
		l := r.LatencyMs
		fmt.Fprintf(w, "%s\t%s\t%d\t%.2f%%\t%.1f\t%.1f\t%.2fms\t%.2fms\t%.2fms\t%.2fms\t%.2fms\t\n",
			r.Provider, r.MockerLatency, r.Requests, r.SuccessPercent, r.RequestRate, r.ThroughputRPS,
			l.Mean, l.P50, l.P90, l.P99, l.Max)
	}
	for _, r := range rep.Providers {
		row(r)
	}
	if len(rep.Providers) > 1 {
		row(rep.Overall)
	}
	w.Flush()
	fmt.Println("    latency as the load generator sees it, including the network to Bifrost")

	printBifrostTimings(rep)

	for _, r := range rep.Providers {
		if len(r.Errors) == 0 {
			continue
		}
		fmt.Printf("\n    %s errors:\n", r.Provider)
		reasons := make([]string, 0, len(r.Errors))
		for reason := range r.Errors {
			reasons = append(reasons, reason)
		}
		sort.Slice(reasons, func(a, b int) bool { return r.Errors[reasons[a]] > r.Errors[reasons[b]] })
		for _, reason := range reasons {
			fmt.Printf("      %6d  %s\n", r.Errors[reason], reason)
		}
	}

	fmt.Println()
	if rep.Passed {
		fmt.Printf("PASS: every provider succeeded on at least %.2f%% of requests\n", cfg.MinSuccessPercent)
		return
	}
	if rep.Interrupted {
		fmt.Println("INTERRUPTED: results cover the part of the run that completed")
		return
	}
	fmt.Println("FAIL:")
	for _, f := range rep.Failures {
		fmt.Println("  " + f)
	}
	for _, p := range providers {
		for _, k := range p.Keys {
			if !k.Failure.isZero() {
				fmt.Println("  (failures were injected into the mocker; lower -min-success to match)")
				return
			}
		}
	}
}

func printBifrostTimings(rep *report) {
	step("Measured by Bifrost (from its request logs)")
	if rep.Overall.Bifrost == nil {
		detail("%s", rep.BifrostTimingsNote)
		return
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(w, "provider\tlogged\toverhead p50\tp90\tp99\tmax\tupstream p50\ttotal p50\t")
	row := func(r providerResult) {
		b := r.Bifrost
		if b == nil {
			b = &bifrostTiming{}
		}
		o := b.OverheadMs
		fmt.Fprintf(w, "%s\t%d\t%.3fms\t%.3fms\t%.3fms\t%.3fms\t%.3fms\t%.3fms\t\n",
			r.Provider, b.Logged, o.P50, o.P90, o.P99, o.Max, b.UpstreamMs.P50, b.TotalMs.P50)
	}
	for _, r := range rep.Providers {
		row(r)
	}
	if len(rep.Providers) > 1 {
		row(rep.Overall)
	}
	w.Flush()
	fmt.Println("    overhead: Bifrost's own time, total minus the time spent waiting on the mocker (upstream);")
	fmt.Println("    it leaves out the network to the load generator and to the mocker")
	for _, r := range rep.Providers {
		if r.Bifrost != nil && uint64(r.Bifrost.Logged) < r.Requests {
			detail("%s: %d of %d requests logged with timings", r.Provider, r.Bifrost.Logged, r.Requests)
		}
	}
	if n := rep.Overall.Bifrost.Retried; n > 0 {
		detail("%d request(s) were retried; the wait between attempts counts as overhead, so measure overhead with -max-retries 0", n)
	}
}

func writeReport(path string, rep *report) error {
	data, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}
