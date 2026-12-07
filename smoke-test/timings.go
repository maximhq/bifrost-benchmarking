package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Bifrost logs every request with its own timing: total latency, the time spent
// waiting on the provider (upstream) and the difference, its overhead. Reading
// those back gives Bifrost's cost without the network between the load
// generator and Bifrost, or between Bifrost and the mocker.

const (
	userAgentPrefix = "bifrost-smoke-test/"
	logsPageSize    = 1000
	// maxLogsBody caps one page of logs. A row is a few KB, so a full page is a
	// few MB.
	maxLogsBody = 64 << 20
	// logsWindowMargin widens the time filter on both sides. The run's user agent
	// is what selects its rows; the window only bounds the query, and the margin
	// absorbs clock skew between this machine and Bifrost.
	logsWindowMargin = 10 * time.Minute
	logsMaxWait      = 2 * time.Minute
	logsPollInterval = time.Second
	// logsSettled is how many polls in a row the count must hold still before the
	// test stops waiting for log rows that may never come (requests that failed
	// before reaching Bifrost are never logged).
	logsSettled = 5
)

var errNoLogs = errors.New("no request logs for this run; check that logging is enabled in Bifrost")

// verifyUserAgent marks the requests that check providers before the load, so
// they stay out of the load's numbers.
const verifyUserAgent = userAgentPrefix + "verify"

func loadUserAgent(prefix string) string {
	return fmt.Sprintf("%s%s-%d", userAgentPrefix, prefix, time.Now().UnixNano())
}

type logRow struct {
	Provider        string   `json:"provider"`
	UserAgent       *string  `json:"user_agent"`
	Latency         *float64 `json:"latency"`
	UpstreamLatency *float64 `json:"upstream_latency"`
	OverheadLatency *float64 `json:"overhead_latency"`
	NumberOfRetries int      `json:"number_of_retries"`
}

type logsPage struct {
	Logs       *[]logRow `json:"logs"`
	Pagination struct {
		TotalCount int `json:"total_count"`
	} `json:"pagination"`
}

// bifrostTiming is Bifrost's own measurement of one provider's requests, in ms.
type bifrostTiming struct {
	Logged int `json:"logged"`
	// Retried counts requests Bifrost retried. The wait between attempts is not
	// upstream time, so it lands in their overhead.
	Retried    int       `json:"retried"`
	OverheadMs latencyMs `json:"overhead_ms"`
	UpstreamMs latencyMs `json:"upstream_ms"`
	TotalMs    latencyMs `json:"total_ms"`
}

type logsQuery struct {
	providers []string
	userAgent string
	from, to  time.Time
}

func (q logsQuery) path(limit, offset int) string {
	v := url.Values{}
	v.Set("providers", strings.Join(q.providers, ","))
	v.Set("user_agents", q.userAgent)
	v.Set("start_time", q.from.UTC().Format(time.RFC3339Nano))
	v.Set("end_time", q.to.UTC().Format(time.RFC3339Nano))
	v.Set("limit", strconv.Itoa(limit))
	v.Set("offset", strconv.Itoa(offset))
	v.Set("sort_by", "timestamp")
	v.Set("order", "asc")
	return "/api/logs?" + v.Encode()
}

func (c *bifrostClient) logs(ctx context.Context, q logsQuery, limit, offset int) (*logsPage, error) {
	status, body, err := c.doLimit(ctx, http.MethodGet, q.path(limit, offset), nil, maxLogsBody)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, errors.New("Bifrost has no request logs to read (GET /api/logs: not found); turn on logging in Bifrost, or pass -no-bifrost-logs")
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("GET /api/logs: HTTP %d: %s", status, snippet(body))
	}
	var page logsPage
	var shape struct {
		Logs json.RawMessage `json:"logs"`
	}
	if json.Unmarshal(body, &shape) != nil || shape.Logs == nil {
		return nil, fmt.Errorf("GET /api/logs did not return request logs, so this Bifrost build may not expose them: %s", snippet(body))
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, fmt.Errorf("GET /api/logs: unexpected response (%v): %s", err, snippet(body))
	}
	if page.Logs == nil {
		page.Logs = &[]logRow{}
	}
	return &page, nil
}

// collectBifrostTimings waits for Bifrost to write the logs of the requests sent
// with userAgent, reads them back and returns Bifrost's timing per provider, with
// "" for all providers together. Bifrost writes logs asynchronously, so they can
// trail the load by a few seconds.
func collectBifrostTimings(ctx context.Context, bf *bifrostClient, providers []*Provider, userAgent string, from, to time.Time, sent int) (map[string]*bifrostTiming, error) {
	q := logsQuery{userAgent: userAgent, from: from.Add(-logsWindowMargin), to: to.Add(logsWindowMargin)}
	for _, p := range providers {
		q.providers = append(q.providers, p.Name)
	}

	deadline := time.Now().Add(logsMaxWait)
	total, held := -1, 0
	for {
		page, err := bf.logs(ctx, q, 1, 0)
		if err != nil {
			return nil, err
		}
		n := page.Pagination.TotalCount
		if n == total {
			held++
		} else {
			total, held = n, 0
		}
		if n >= sent || (n > 0 && held >= logsSettled) || time.Now().After(deadline) {
			break
		}
		if n == 0 && held >= 2*logsSettled {
			return nil, errNoLogs
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(logsPollInterval):
		}
	}

	type samples struct {
		overhead, upstream, total []float64
		retried                   int
	}
	byProvider := map[string]*samples{"": {}}
	for _, p := range providers {
		byProvider[p.Name] = &samples{}
	}
	withOverhead := 0
	for offset := 0; ; offset += logsPageSize {
		page, err := bf.logs(ctx, q, logsPageSize, offset)
		if err != nil {
			return nil, err
		}
		for _, row := range *page.Logs {
			// Builds that ignore the user_agents filter return other rows too.
			if row.UserAgent != nil && *row.UserAgent != userAgent {
				continue
			}
			s, ok := byProvider[row.Provider]
			if !ok || row.OverheadLatency == nil {
				continue
			}
			withOverhead++
			for _, dst := range []*samples{s, byProvider[""]} {
				dst.overhead = append(dst.overhead, *row.OverheadLatency)
				if row.UpstreamLatency != nil {
					dst.upstream = append(dst.upstream, *row.UpstreamLatency)
				}
				if row.Latency != nil {
					dst.total = append(dst.total, *row.Latency)
				}
				if row.NumberOfRetries > 0 {
					dst.retried++
				}
			}
		}
		if len(*page.Logs) < logsPageSize {
			break
		}
	}
	if withOverhead == 0 {
		if total > 0 {
			return nil, errors.New("Bifrost's request logs carry no overhead_latency; it needs Bifrost v2.0.0 or later")
		}
		return nil, errNoLogs
	}

	timings := map[string]*bifrostTiming{}
	for name, s := range byProvider {
		timings[name] = &bifrostTiming{
			Logged:     len(s.overhead),
			Retried:    s.retried,
			OverheadMs: distribution(s.overhead),
			UpstreamMs: distribution(s.upstream),
			TotalMs:    distribution(s.total),
		}
	}
	return timings, nil
}

// distribution returns exact percentiles of xs, interpolating between the two
// nearest samples.
func distribution(xs []float64) latencyMs {
	if len(xs) == 0 {
		return latencyMs{}
	}
	sorted := append([]float64(nil), xs...)
	sort.Float64s(sorted)
	sum := 0.0
	for _, x := range sorted {
		sum += x
	}
	at := func(q float64) float64 {
		pos := q * float64(len(sorted)-1)
		lo := int(pos)
		if lo+1 >= len(sorted) {
			return sorted[lo]
		}
		return sorted[lo] + (sorted[lo+1]-sorted[lo])*(pos-float64(lo))
	}
	return latencyMs{
		Mean: sum / float64(len(sorted)),
		P50:  at(0.50),
		P90:  at(0.90),
		P95:  at(0.95),
		P99:  at(0.99),
		Max:  sorted[len(sorted)-1],
	}
}
