// Command smoke-test sets up and load-tests a running Bifrost instance end to end.
//
// It starts one mocker per provider on this machine, registers each mocker in
// Bifrost as a custom OpenAI-compatible provider with its own keys, checks that
// every provider answers through Bifrost, drives constant-rate load across all of
// them, prints a report and removes the providers it created.
//
// See README.md in this directory for usage.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// spec is a mocker setting in the mocker's own syntax: "100", "100:20" or
// "200:400:600:1200" for latency, "10" or "10:3" for a failure percentage.
type spec string

// UnmarshalJSON accepts a bare number (100) or a string ("100:20").
func (s *spec) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) > 0 && b[0] == '"' {
		var str string
		if err := json.Unmarshal(b, &str); err != nil {
			return err
		}
		*s = spec(strings.TrimSpace(str))
		return nil
	}
	var n float64
	if err := json.Unmarshal(b, &n); err != nil {
		return fmt.Errorf("want a number or a string such as \"100:20\", got %s", b)
	}
	*s = spec(strconv.FormatFloat(n, 'f', -1, 64))
	return nil
}

func (s spec) parts() ([]int, error) {
	fields := strings.Split(string(s), ":")
	out := make([]int, len(fields))
	for i, f := range fields {
		n, err := strconv.Atoi(strings.TrimSpace(f))
		if err != nil || n < 0 {
			return nil, fmt.Errorf("%q: every part must be a whole number >= 0", string(s))
		}
		out[i] = n
	}
	return out, nil
}

func (s spec) validateLatency() error {
	p, err := s.parts()
	if err != nil {
		return err
	}
	if len(p) != 1 && len(p) != 2 && len(p) != 4 {
		return fmt.Errorf("%q: latency is ms, ms:jitter or p50:p90:p95:p99", string(s))
	}
	return nil
}

func (s spec) validateFailure() error {
	p, err := s.parts()
	if err != nil {
		return err
	}
	if len(p) != 1 && len(p) != 2 {
		return fmt.Errorf("%q: failure is percent or percent:jitter", string(s))
	}
	if p[0] > 100 {
		return fmt.Errorf("%q: failure percent must be 0-100", string(s))
	}
	return nil
}

// isZero reports whether every part of s is 0, so the mocker needs no flag for it.
func (s spec) isZero() bool {
	p, err := s.parts()
	if err != nil {
		return false
	}
	for _, n := range p {
		if n != 0 {
			return false
		}
	}
	return true
}

// ceilingMs is the slowest latency s is likely to produce: avg+jitter, or the p99.
func (s spec) ceilingMs() int {
	p, err := s.parts()
	if err != nil || len(p) == 0 {
		return 0
	}
	if len(p) == 2 {
		return p[0] + p[1]
	}
	return p[len(p)-1]
}

func parseSpecList(csv string) []spec {
	var out []spec
	for _, f := range strings.Split(csv, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, spec(f))
		}
	}
	return out
}

// ProviderSpec describes one provider and the mocker behind it. Zero values fall
// back to Config.Defaults; list values are cycled over the provider's keys.
type ProviderSpec struct {
	Name               string    `json:"name,omitempty"`
	Keys               int       `json:"keys,omitempty"`
	Latency            spec      `json:"latency_ms,omitempty"`
	KeyLatencies       []spec    `json:"key_latencies_ms,omitempty"`
	FailurePercent     spec      `json:"failure_percent,omitempty"`
	KeyFailurePercents []spec    `json:"key_failure_percents,omitempty"`
	KeyWeights         []float64 `json:"key_weights,omitempty"`
	BigPayload         *bool     `json:"big_payload,omitempty"`
	Concurrency        int       `json:"concurrency,omitempty"`
	BufferSize         int       `json:"buffer_size,omitempty"`
	TimeoutSeconds     int       `json:"timeout_seconds,omitempty"`
	MaxRetries         *int      `json:"max_retries,omitempty"`
	MockerArgs         []string  `json:"mocker_args,omitempty"`
}

type MockerConfig struct {
	Bin      string `json:"bin"`
	Dir      string `json:"dir"`
	Bind     string `json:"bind"`
	Host     string `json:"host"`
	BasePort int    `json:"base_port"`
}

type Config struct {
	BifrostURL            string         `json:"bifrost_url"`
	APIKeyHeader          string         `json:"api_key_header"`
	InferenceAuth         bool           `json:"inference_auth"`
	Rate                  int            `json:"rate"`
	DurationSeconds       int            `json:"duration_seconds"`
	Model                 string         `json:"model"`
	ProviderPrefix        string         `json:"provider_prefix"`
	ProviderCount         int            `json:"provider_count"`
	ProviderLatencies     []spec         `json:"provider_latencies_ms"`
	Defaults              ProviderSpec   `json:"defaults"`
	Providers             []ProviderSpec `json:"providers"`
	Mocker                MockerConfig   `json:"mocker"`
	VerifyTimeoutSeconds  int            `json:"verify_timeout_seconds"`
	RequestTimeoutSeconds int            `json:"request_timeout_seconds"`
	MinSuccessPercent     float64        `json:"min_success_percent"`
	KeepProviders         bool           `json:"keep_providers"`
	BifrostLogs           bool           `json:"bifrost_logs"`
	Output                string         `json:"output"`

	// Secrets come from flags or the environment only, never from the config file.
	APIKey     string `json:"-"`
	VirtualKey string `json:"-"`
}

// loadConfig builds the config in three layers: flag defaults, then the config
// file, then the flags given on the command line.
func loadConfig(args []string) (*Config, error) {
	fs := flag.NewFlagSet("smoke-test", flag.ContinueOnError)
	var (
		configPath      = fs.String("config", "", "JSON config file (see example.json); flags given on the command line override it")
		bifrostURL      = fs.String("bifrost-url", "", "Bifrost base URL, e.g. http://localhost:8080 (env BIFROST_URL)")
		apiKey          = fs.String("api-key", "", "API key for Bifrost, if it requires one (env BIFROST_API_KEY)")
		apiKeyHeader    = fs.String("api-key-header", "Authorization", "header that carries -api-key; on Authorization a bare key is sent as \"Bearer <key>\"")
		noInferenceAuth = fs.Bool("no-inference-auth", false, "send -api-key on management calls only, not on inference requests")
		virtualKey      = fs.String("virtual-key", "", "virtual key sent as x-bf-vk on inference requests (env BIFROST_VIRTUAL_KEY)")
		rate            = fs.Int("rate", 50, "total requests per second, split evenly across providers")
		duration        = fs.Int("duration", 30, "load duration in seconds; 0 sets up and verifies without load")
		providers       = fs.Int("providers", 2, "number of providers (each gets its own mocker)")
		keys            = fs.Int("keys", 2, "keys per provider")
		model           = fs.String("model", "gpt-4o-mini", "model name requested from every provider")
		latency         = fs.Int("latency", 0, "mocker latency in ms for every key")
		jitter          = fs.Int("jitter", 0, "random ± jitter in ms on -latency")
		providerLats    = fs.String("provider-latencies", "", "comma-separated latency per provider, cycled, e.g. \"50,200:20,1000\"")
		keyLats         = fs.String("key-latencies", "", "comma-separated latency per key within each provider, cycled; ms, ms:jitter or p50:p90:p95:p99")
		failurePct      = fs.Int("failure-percent", 0, "percentage of mocker responses that fail with HTTP 500")
		bigPayload      = fs.Bool("big-payload", false, "mocker returns large (20k-50k token) responses")
		concurrency     = fs.Int("concurrency", 1000, "Bifrost concurrency per provider")
		bufferSize      = fs.Int("buffer-size", 5000, "Bifrost queue buffer size per provider")
		providerTimeout = fs.Int("provider-timeout", 30, "Bifrost's request timeout to the mocker, seconds")
		maxRetries      = fs.Int("max-retries", 0, "Bifrost retries per request to the mocker")
		prefix          = fs.String("provider-prefix", "smoke-mock", "prefix for every provider name the test creates")
		mockerBin       = fs.String("mocker-bin", "", "prebuilt mocker binary (default: build ../mocker or ./mocker)")
		mockerDir       = fs.String("mocker-dir", "", "mocker source directory to build (default: auto-detect)")
		mockerBind      = fs.String("mocker-bind", "127.0.0.1", "address the mockers listen on")
		mockerHost      = fs.String("mocker-host", "", "address Bifrost uses to reach the mockers (default: -mocker-bind, or 127.0.0.1 if that is 0.0.0.0)")
		mockerPort      = fs.Int("mocker-port", 9100, "port of the first mocker; provider i uses port+i")
		verifyTimeout   = fs.Int("verify-timeout", 30, "seconds to wait for each provider to answer before load starts")
		requestTimeout  = fs.Int("request-timeout", 60, "client timeout per request, seconds")
		minSuccess      = fs.Float64("min-success", 99, "minimum success percentage per provider for the test to pass")
		keep            = fs.Bool("keep", false, "leave the providers in Bifrost after the run (mockers still stop)")
		noBifrostLogs   = fs.Bool("no-bifrost-logs", false, "skip reading Bifrost's own timings (overhead, upstream) from its request logs")
		output          = fs.String("output", "smoke-results.json", "where to write the JSON report (empty to skip)")
	)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: go run ./smoke-test -bifrost-url http://localhost:8080 [flags]\n\nFlags:\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return nil, err
	}

	cfg := &Config{}
	apply := func(name string) {
		switch name {
		case "bifrost-url":
			cfg.BifrostURL = *bifrostURL
		case "api-key":
			cfg.APIKey = *apiKey
		case "api-key-header":
			cfg.APIKeyHeader = *apiKeyHeader
		case "no-inference-auth":
			cfg.InferenceAuth = !*noInferenceAuth
		case "virtual-key":
			cfg.VirtualKey = *virtualKey
		case "rate":
			cfg.Rate = *rate
		case "duration":
			cfg.DurationSeconds = *duration
		case "providers":
			cfg.ProviderCount = *providers
		case "keys":
			cfg.Defaults.Keys = *keys
		case "model":
			cfg.Model = *model
		case "latency", "jitter":
			cfg.Defaults.Latency = spec(strconv.Itoa(*latency))
			if *jitter > 0 {
				cfg.Defaults.Latency = spec(fmt.Sprintf("%d:%d", *latency, *jitter))
			}
		case "provider-latencies":
			cfg.ProviderLatencies = parseSpecList(*providerLats)
		case "key-latencies":
			cfg.Defaults.KeyLatencies = parseSpecList(*keyLats)
		case "failure-percent":
			cfg.Defaults.FailurePercent = spec(strconv.Itoa(*failurePct))
		case "big-payload":
			cfg.Defaults.BigPayload = bigPayload
		case "concurrency":
			cfg.Defaults.Concurrency = *concurrency
		case "buffer-size":
			cfg.Defaults.BufferSize = *bufferSize
		case "provider-timeout":
			cfg.Defaults.TimeoutSeconds = *providerTimeout
		case "max-retries":
			cfg.Defaults.MaxRetries = maxRetries
		case "provider-prefix":
			cfg.ProviderPrefix = *prefix
		case "mocker-bin":
			cfg.Mocker.Bin = *mockerBin
		case "mocker-dir":
			cfg.Mocker.Dir = *mockerDir
		case "mocker-bind":
			cfg.Mocker.Bind = *mockerBind
		case "mocker-host":
			cfg.Mocker.Host = *mockerHost
		case "mocker-port":
			cfg.Mocker.BasePort = *mockerPort
		case "verify-timeout":
			cfg.VerifyTimeoutSeconds = *verifyTimeout
		case "request-timeout":
			cfg.RequestTimeoutSeconds = *requestTimeout
		case "min-success":
			cfg.MinSuccessPercent = *minSuccess
		case "keep":
			cfg.KeepProviders = *keep
		case "no-bifrost-logs":
			cfg.BifrostLogs = !*noBifrostLogs
		case "output":
			cfg.Output = *output
		}
	}
	fs.VisitAll(func(f *flag.Flag) { apply(f.Name) })
	if *configPath != "" {
		data, err := os.ReadFile(*configPath)
		if err != nil {
			return nil, err
		}
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		if err := dec.Decode(cfg); err != nil {
			return nil, fmt.Errorf("%s: %w", *configPath, err)
		}
	}
	fs.Visit(func(f *flag.Flag) { apply(f.Name) })

	if cfg.BifrostURL == "" {
		cfg.BifrostURL = os.Getenv("BIFROST_URL")
	}
	if cfg.APIKey == "" {
		cfg.APIKey = os.Getenv("BIFROST_API_KEY")
	}
	if cfg.VirtualKey == "" {
		cfg.VirtualKey = os.Getenv("BIFROST_VIRTUAL_KEY")
	}
	return cfg, cfg.normalize()
}

func (c *Config) normalize() error {
	c.BifrostURL = strings.TrimRight(strings.TrimSpace(c.BifrostURL), "/")
	if c.BifrostURL == "" {
		return errors.New("-bifrost-url (or BIFROST_URL) is required")
	}
	if !strings.Contains(c.BifrostURL, "://") {
		c.BifrostURL = "http://" + c.BifrostURL
	}
	if c.Mocker.Host == "" {
		c.Mocker.Host = probeHost(c.Mocker.Bind)
	}
	switch {
	case c.DurationSeconds < 0:
		return errors.New("duration must be >= 0")
	case c.DurationSeconds > 0 && c.Rate <= 0:
		return errors.New("rate must be > 0")
	case c.Model == "":
		return errors.New("model is required")
	case c.Mocker.BasePort <= 0 || c.Mocker.BasePort > 65535:
		return errors.New("mocker port must be 1-65535")
	}
	return nil
}

// probeHost turns a listen address into one this machine can dial.
func probeHost(bind string) string {
	switch bind {
	case "", "0.0.0.0", "::", "[::]":
		return "127.0.0.1"
	}
	return bind
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// Provider is a fully resolved provider: a mocker on Port plus its Bifrost settings.
type Provider struct {
	Name           string
	Port           int
	BaseURL        string
	Keys           []Key
	BigPayload     bool
	Concurrency    int
	BufferSize     int
	TimeoutSeconds int
	MaxRetries     int
	MockerArgs     []string
}

type Key struct {
	Name    string
	Value   string
	Weight  float64
	Latency spec
	Failure spec
}

var nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

func resolveProviders(cfg *Config) ([]*Provider, error) {
	specs := cfg.Providers
	if len(specs) == 0 {
		specs = make([]ProviderSpec, cfg.ProviderCount)
	}
	if len(specs) == 0 {
		return nil, errors.New("need at least one provider")
	}
	if cfg.Mocker.BasePort+len(specs)-1 > 65535 {
		return nil, errors.New("not enough ports above -mocker-port for every provider")
	}
	d := cfg.Defaults
	seen := map[string]bool{}
	out := make([]*Provider, 0, len(specs))
	for i, s := range specs {
		suffix := s.Name
		if suffix == "" {
			suffix = strconv.Itoa(i + 1)
		}
		name := cfg.ProviderPrefix + "-" + suffix
		if cfg.ProviderPrefix == "" {
			name = suffix
		}
		if !nameRE.MatchString(name) {
			return nil, fmt.Errorf("provider name %q: use letters, digits, '-' and '_'", name)
		}
		if seen[name] {
			return nil, fmt.Errorf("provider name %q is used twice", name)
		}
		seen[name] = true

		p := &Provider{
			Name:           name,
			Port:           cfg.Mocker.BasePort + i,
			BigPayload:     boolOr(s.BigPayload, d.BigPayload),
			Concurrency:    firstInt(s.Concurrency, d.Concurrency, 1000),
			BufferSize:     firstInt(s.BufferSize, d.BufferSize, 5000),
			TimeoutSeconds: firstInt(s.TimeoutSeconds, d.TimeoutSeconds, 30),
			MaxRetries:     intOr(s.MaxRetries, d.MaxRetries),
			MockerArgs:     append(append([]string{}, d.MockerArgs...), s.MockerArgs...),
		}
		p.BaseURL = "http://" + net.JoinHostPort(cfg.Mocker.Host, strconv.Itoa(p.Port))
		if p.Concurrency < 1 || p.BufferSize < 1 || p.TimeoutSeconds < 1 || p.MaxRetries < 0 {
			return nil, fmt.Errorf("%s: concurrency, buffer size and timeout must be > 0, max retries >= 0", name)
		}
		if p.Concurrency > p.BufferSize {
			return nil, fmt.Errorf("%s: concurrency (%d) must not exceed buffer size (%d)", name, p.Concurrency, p.BufferSize)
		}

		latency := firstSpec(s.Latency, cycled(cfg.ProviderLatencies, i), d.Latency, "0")
		failure := firstSpec(s.FailurePercent, d.FailurePercent, "0")
		keyLatencies := firstList(s.KeyLatencies, d.KeyLatencies)
		keyFailures := firstList(s.KeyFailurePercents, d.KeyFailurePercents)
		weights := s.KeyWeights
		if len(weights) == 0 {
			weights = d.KeyWeights
		}
		nKeys := firstInt(s.Keys, d.Keys, 1)
		if nKeys < 1 {
			return nil, fmt.Errorf("%s: needs at least one key", name)
		}
		for k := 0; k < nKeys; k++ {
			key := Key{
				Name:    fmt.Sprintf("%s-key-%d", name, k+1),
				Value:   fmt.Sprintf("sk-%s-%d", name, k+1),
				Weight:  1,
				Latency: firstSpec(cycled(keyLatencies, k), latency),
				Failure: firstSpec(cycled(keyFailures, k), failure),
			}
			if len(weights) > 0 {
				key.Weight = weights[k%len(weights)]
			}
			if key.Weight <= 0 {
				return nil, fmt.Errorf("%s: key weights must be > 0", key.Name)
			}
			if err := key.Latency.validateLatency(); err != nil {
				return nil, fmt.Errorf("%s latency: %w", key.Name, err)
			}
			if err := key.Failure.validateFailure(); err != nil {
				return nil, fmt.Errorf("%s failure: %w", key.Name, err)
			}
			p.Keys = append(p.Keys, key)
		}
		out = append(out, p)
	}
	return out, nil
}

// mockerArgs gives every key an explicit per-key latency and failure rate, so a
// provider's keys can behave differently behind the same mocker.
func mockerArgs(cfg *Config, p *Provider) []string {
	args := []string{"-host", cfg.Mocker.Bind, "-port", strconv.Itoa(p.Port), "-models", cfg.Model}
	var lat, fail []string
	latSet, failSet := false, false
	for _, k := range p.Keys {
		lat = append(lat, k.Value+"="+string(k.Latency))
		fail = append(fail, k.Value+"="+string(k.Failure))
		latSet = latSet || !k.Latency.isZero()
		failSet = failSet || !k.Failure.isZero()
	}
	if latSet {
		args = append(args, "-latency-auth-keys", strings.Join(lat, ","))
	}
	if failSet {
		args = append(args, "-failure-auth-keys", strings.Join(fail, ","))
	}
	if p.BigPayload {
		args = append(args, "-big-payload")
	}
	return append(args, p.MockerArgs...)
}

func cycled(list []spec, i int) spec {
	if len(list) == 0 {
		return ""
	}
	return list[i%len(list)]
}

func firstSpec(vals ...spec) spec {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func firstList(vals ...[]spec) []spec {
	for _, v := range vals {
		if len(v) > 0 {
			return v
		}
	}
	return nil
}

func firstInt(vals ...int) int {
	for _, v := range vals {
		if v != 0 {
			return v
		}
	}
	return 0
}

func boolOr(vals ...*bool) bool {
	for _, v := range vals {
		if v != nil {
			return *v
		}
	}
	return false
}

func intOr(vals ...*int) int {
	for _, v := range vals {
		if v != nil {
			return *v
		}
	}
	return 0
}

func step(format string, args ...any) { fmt.Printf("\n==> "+format+"\n", args...) }

func detail(format string, args ...any) { fmt.Printf("    "+format+"\n", args...) }

func main() { os.Exit(run()) }

func run() (code int) {
	cfg, err := loadConfig(os.Args[1:])
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "smoke-test: %v\n", err)
		return 2
	}
	providers, err := resolveProviders(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "smoke-test: %v\n", err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	fail := func(err error) int {
		if ctx.Err() != nil {
			fmt.Fprintln(os.Stderr, "\nInterrupted.")
			return 130
		}
		fmt.Fprintf(os.Stderr, "\nFAIL: %v\n", err)
		return 1
	}

	printPlan(cfg, providers)

	bf := newBifrostClient(cfg)
	step("Checking Bifrost at %s", cfg.BifrostURL)
	if err := bf.check(ctx, cfg.APIKey != ""); err != nil {
		return fail(err)
	}
	detail("reachable, management API accepted the request")

	runDir, err := os.MkdirTemp("", "bifrost-smoke-")
	if err != nil {
		return fail(err)
	}
	// Runs after the mockers stop: drop the build and logs of a passing run, keep
	// the logs of any other.
	defer func() {
		if code == 0 {
			_ = os.RemoveAll(runDir)
		} else {
			fmt.Fprintf(os.Stderr, "Mocker logs: %s\n", runDir)
		}
	}()
	step("Preparing the mocker")
	bin, err := mockerBinary(ctx, cfg, runDir)
	if err != nil {
		return fail(err)
	}
	detail("binary: %s", bin)

	mockers := &mockerSet{}
	defer mockers.stopAll()
	step("Starting %d mocker(s); logs in %s", len(providers), runDir)
	for _, p := range providers {
		if err := mockers.start(bin, p.Name, cfg.Mocker.Bind, p.Port, mockerArgs(cfg, p), runDir); err != nil {
			return fail(err)
		}
		detail("%-24s listening on %s:%d", p.Name, cfg.Mocker.Bind, p.Port)
	}

	var created []*Provider
	defer func() {
		if len(created) == 0 {
			return
		}
		if cfg.KeepProviders {
			step("Keeping %d provider(s) in Bifrost (-keep); their mockers stop now", len(created))
			return
		}
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		step("Removing %d provider(s) from Bifrost", len(created))
		for _, p := range created {
			if err := bf.deleteProvider(cctx, p.Name); err != nil {
				detail("warning: %v", err)
			}
		}
	}()

	step("Registering providers in Bifrost")
	allowPrivate := !isLoopbackHost(cfg.Mocker.Host)
	for _, p := range providers {
		replaced, err := bf.createProvider(ctx, p, cfg.Model, allowPrivate)
		if err != nil {
			return fail(err)
		}
		created = append(created, p)
		if err := bf.checkCustomProvider(ctx, p); err != nil {
			return fail(err)
		}
		if err := bf.ensureKeys(ctx, p, cfg.Model); err != nil {
			return fail(err)
		}
		note := ""
		if replaced {
			note = " (replaced a leftover from an earlier run)"
		}
		detail("%-24s %d key(s) -> %s%s", p.Name, len(p.Keys), p.BaseURL, note)
	}

	client := newLoadClient(cfg)
	step("Checking every provider answers through Bifrost")
	err = verifyProviders(ctx, cfg, providers, client)
	if errors.Is(err, errVirtualKeyRequired) {
		step("Bifrost requires a virtual key: creating a temporary one for the smoke providers")
		var vkID, vkValue string
		vkID, vkValue, err = bf.createVirtualKey(ctx, fmt.Sprintf("%s-vk-%d", cfg.ProviderPrefix, time.Now().Unix()), providers)
		if vkID != "" {
			defer func() {
				cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				if err := bf.deleteVirtualKey(cctx, vkID); err != nil {
					detail("warning: %v", err)
				}
			}()
		}
		if err != nil {
			return fail(fmt.Errorf("%w (or pass one with -virtual-key)", err))
		}
		cfg.VirtualKey = vkValue
		detail("created virtual key %s; it is deleted when the run ends", vkID)
		err = verifyProviders(ctx, cfg, providers, client)
	}
	if err != nil {
		return fail(err)
	}

	if cfg.DurationSeconds == 0 {
		step("Duration is 0: setup verified, skipping load")
		return 0
	}
	warnCapacity(cfg, providers)
	step("Load: %d req/s for %ds across %d provider(s)", cfg.Rate, cfg.DurationSeconds, len(providers))
	userAgent := loadUserAgent(cfg.ProviderPrefix)
	loadStart := time.Now()
	perProvider, overall := runLoad(ctx, cfg, providers, client, userAgent)
	loadEnd := time.Now()
	rep := buildReport(cfg, providers, perProvider, overall, ctx.Err() != nil)
	switch {
	case !cfg.BifrostLogs:
		rep.BifrostTimingsNote = "skipped (-no-bifrost-logs)"
	case rep.Interrupted:
		rep.BifrostTimingsNote = "skipped: the run was interrupted"
	case overall.metrics.Requests == 0:
		rep.BifrostTimingsNote = "no requests were sent"
	default:
		step("Reading Bifrost's request logs")
		timings, err := collectBifrostTimings(ctx, bf, providers, userAgent, loadStart, loadEnd, int(overall.metrics.Requests))
		if err != nil {
			rep.BifrostTimingsNote = "not available: " + err.Error()
		} else {
			rep.attachBifrostTimings(timings)
		}
	}
	printReport(cfg, providers, rep)
	if cfg.Output != "" {
		if err := writeReport(cfg.Output, rep); err != nil {
			detail("warning: could not write %s: %v", cfg.Output, err)
		} else {
			detail("report written to %s", cfg.Output)
		}
	}
	if rep.Interrupted {
		return 130
	}
	if !rep.Passed {
		return 1
	}
	return 0
}

func printPlan(cfg *Config, providers []*Provider) {
	keys := 0
	for _, p := range providers {
		keys += len(p.Keys)
	}
	step("Plan: %d provider(s), %d key(s), model %s", len(providers), keys, cfg.Model)
	if cfg.DurationSeconds > 0 {
		detail("load: %d req/s for %ds (%.1f req/s per provider)", cfg.Rate, cfg.DurationSeconds, float64(cfg.Rate)/float64(len(providers)))
	}
	for _, p := range providers {
		detail("%-24s mocker :%d  latency(ms) %s  failure%% %s  concurrency %d/%d", p.Name, p.Port,
			summarize(p.Keys, func(k Key) spec { return k.Latency }),
			summarize(p.Keys, func(k Key) spec { return k.Failure }),
			p.Concurrency, p.BufferSize)
	}
}

// summarize lists each key's value, collapsing to one value when all keys agree.
func summarize(keys []Key, get func(Key) spec) string {
	vals := make([]string, len(keys))
	same := true
	for i, k := range keys {
		vals[i] = string(get(k))
		same = same && vals[i] == vals[0]
	}
	if same && len(vals) > 0 {
		return vals[0]
	}
	return strings.Join(vals, "|")
}

// warnCapacity flags providers whose Bifrost concurrency is below the number of
// requests the load will keep in flight, which shows up as queueing latency.
func warnCapacity(cfg *Config, providers []*Provider) {
	perProvider := float64(cfg.Rate) / float64(len(providers))
	for _, p := range providers {
		worst := 0
		for _, k := range p.Keys {
			worst = max(worst, k.Latency.ceilingMs())
		}
		inFlight := perProvider * (float64(worst)/1000 + 0.05)
		if inFlight > float64(p.Concurrency) {
			detail("warning: %s may hold ~%.0f requests in flight but its concurrency is %d; raise -concurrency to avoid queueing", p.Name, inFlight, p.Concurrency)
		}
	}
}
