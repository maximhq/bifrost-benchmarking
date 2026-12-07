package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func TestSpecUnmarshalAcceptsNumbersAndStrings(t *testing.T) {
	var got struct {
		A spec   `json:"a"`
		B spec   `json:"b"`
		L []spec `json:"l"`
	}
	if err := json.Unmarshal([]byte(`{"a": 100, "b": "100:20", "l": [50, "1:2:3:4"]}`), &got); err != nil {
		t.Fatal(err)
	}
	if got.A != "100" || got.B != "100:20" || !reflect.DeepEqual(got.L, []spec{"50", "1:2:3:4"}) {
		t.Fatalf("got %+v", got)
	}
}

func TestSpecValidation(t *testing.T) {
	for _, s := range []spec{"0", "100", "100:20", "200:400:600:1200"} {
		if err := s.validateLatency(); err != nil {
			t.Errorf("latency %q: %v", s, err)
		}
	}
	for _, s := range []spec{"", "abc", "1:2:3", "-5", "1.5"} {
		if err := s.validateLatency(); err == nil {
			t.Errorf("latency %q: want error", s)
		}
	}
	for _, s := range []spec{"0", "10", "10:3"} {
		if err := s.validateFailure(); err != nil {
			t.Errorf("failure %q: %v", s, err)
		}
	}
	for _, s := range []spec{"101", "1:2:3"} {
		if err := s.validateFailure(); err == nil {
			t.Errorf("failure %q: want error", s)
		}
	}
}

func TestFlagsGenerateProvidersAndCycleLatencies(t *testing.T) {
	cfg, err := loadConfig([]string{
		"-bifrost-url", "localhost:8080", "-providers", "3", "-keys", "2",
		"-provider-latencies", "10,20", "-key-latencies", "", "-mocker-port", "9500",
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BifrostURL != "http://localhost:8080" {
		t.Errorf("url %q", cfg.BifrostURL)
	}
	providers, err := resolveProviders(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(providers) != 3 {
		t.Fatalf("got %d providers", len(providers))
	}
	wantLatency := []spec{"10", "20", "10"}
	for i, p := range providers {
		if p.Port != 9500+i || len(p.Keys) != 2 {
			t.Errorf("%s: port %d keys %d", p.Name, p.Port, len(p.Keys))
		}
		if p.Keys[0].Latency != wantLatency[i] || p.Keys[1].Latency != wantLatency[i] {
			t.Errorf("%s: latencies %q %q, want %q", p.Name, p.Keys[0].Latency, p.Keys[1].Latency, wantLatency[i])
		}
	}
	if providers[0].Name != "smoke-mock-1" || providers[0].Keys[1].Name != "smoke-mock-1-key-2" || providers[0].Keys[1].Value != "sk-smoke-mock-1-2" {
		t.Errorf("names: %s %s %s", providers[0].Name, providers[0].Keys[1].Name, providers[0].Keys[1].Value)
	}
}

func TestConfigFileThenCommandLineFlags(t *testing.T) {
	path := filepath.Join(t.TempDir(), "smoke.json")
	file := `{
		"bifrost_url": "http://from-file:8080",
		"rate": 300,
		"defaults": {"keys": 2, "latency_ms": 100},
		"providers": [
			{"name": "a"},
			{"name": "b", "keys": 3, "key_latencies_ms": [5, "50:5"], "key_weights": [2, 1], "key_failure_percents": [0, 10]}
		]
	}`
	if err := os.WriteFile(path, []byte(file), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig([]string{"-config", path, "-rate", "40"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Rate != 40 || cfg.BifrostURL != "http://from-file:8080" || cfg.DurationSeconds != 30 {
		t.Errorf("rate %d url %s duration %d", cfg.Rate, cfg.BifrostURL, cfg.DurationSeconds)
	}
	providers, err := resolveProviders(cfg)
	if err != nil {
		t.Fatal(err)
	}
	a, b := providers[0], providers[1]
	if a.Name != "smoke-mock-a" || len(a.Keys) != 2 || a.Keys[0].Latency != "100" {
		t.Errorf("a: %+v", a)
	}
	var lat, fail []spec
	var weights []float64
	for _, k := range b.Keys {
		lat, fail, weights = append(lat, k.Latency), append(fail, k.Failure), append(weights, k.Weight)
	}
	if !reflect.DeepEqual(lat, []spec{"5", "50:5", "5"}) || !reflect.DeepEqual(fail, []spec{"0", "10", "0"}) || !reflect.DeepEqual(weights, []float64{2, 1, 2}) {
		t.Errorf("b keys: lat %v fail %v weights %v", lat, fail, weights)
	}

	args := strings.Join(mockerArgs(cfg, b), " ")
	for _, want := range []string{
		"-latency-auth-keys sk-smoke-mock-b-1=5,sk-smoke-mock-b-2=50:5,sk-smoke-mock-b-3=5",
		"-failure-auth-keys sk-smoke-mock-b-1=0,sk-smoke-mock-b-2=10,sk-smoke-mock-b-3=0",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("mocker args %q lack %q", args, want)
		}
	}
}

func TestMockerArgsOmitZeroSettings(t *testing.T) {
	cfg, err := loadConfig([]string{"-bifrost-url", "x", "-providers", "1"})
	if err != nil {
		t.Fatal(err)
	}
	providers, err := resolveProviders(cfg)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(mockerArgs(cfg, providers[0]), " ")
	if strings.Contains(args, "auth-keys") || strings.Contains(args, "-big-payload") {
		t.Errorf("args %q", args)
	}
}

func TestResolveRejectsBadSettings(t *testing.T) {
	for _, args := range [][]string{
		{"-keys", "-1"},
		{"-concurrency", "6000"},
		{"-key-latencies", "1:2:3"},
		{"-failure-percent", "150"},
	} {
		cfg, err := loadConfig(append([]string{"-bifrost-url", "x"}, args...))
		if err == nil {
			_, err = resolveProviders(cfg)
		}
		if err == nil {
			t.Errorf("%v: want error", args)
		}
	}
}

// fakeBifrost serves the management endpoints the smoke test uses. With
// keysEndpoint false it behaves like Bifrost releases that took keys inline and
// answered unknown GET paths with the dashboard's HTML.
type fakeBifrost struct {
	mu           sync.Mutex
	keysEndpoint bool
	providers    map[string][]string // provider -> key names
	posted       []string            // keys added through the keys endpoint
	deleted      []string
}

func (f *fakeBifrost) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	path := strings.TrimPrefix(r.URL.Path, "/api/providers")
	switch {
	case r.Method == http.MethodPost && path == "":
		var p struct {
			Provider string `json:"provider"`
			Keys     []struct {
				Name string `json:"name"`
			} `json:"keys"`
		}
		_ = json.Unmarshal(body, &p)
		if _, ok := f.providers[p.Provider]; ok {
			http.Error(w, `{"error":{"message":"Provider already exists"}}`, http.StatusConflict)
			return
		}
		f.providers[p.Provider] = nil
		if !f.keysEndpoint {
			for _, k := range p.Keys {
				f.providers[p.Provider] = append(f.providers[p.Provider], k.Name)
			}
		}
	case r.Method == http.MethodDelete:
		name := strings.TrimPrefix(path, "/")
		delete(f.providers, name)
		f.deleted = append(f.deleted, name)
	case strings.HasSuffix(path, "/keys") && !f.keysEndpoint:
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<!DOCTYPE html><html></html>")
	case strings.HasSuffix(path, "/keys") && r.Method == http.MethodGet:
		name := strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/keys")
		keys := []map[string]string{}
		for _, k := range f.providers[name] {
			keys = append(keys, map[string]string{"name": k})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys, "total": len(keys)})
	case strings.HasSuffix(path, "/keys") && r.Method == http.MethodPost:
		name := strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/keys")
		var k struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal(body, &k)
		f.providers[name] = append(f.providers[name], k.Name)
		f.posted = append(f.posted, k.Name)
	default:
		http.NotFound(w, r)
	}
}

func testProvider() *Provider {
	return &Provider{Name: "smoke-mock-1", BaseURL: "http://127.0.0.1:9100", Concurrency: 1, BufferSize: 1, TimeoutSeconds: 1,
		Keys: []Key{{Name: "smoke-mock-1-key-1", Value: "a", Weight: 1}, {Name: "smoke-mock-1-key-2", Value: "b", Weight: 1}}}
}

func TestRegisterProviderAcrossBifrostVersions(t *testing.T) {
	for _, keysEndpoint := range []bool{true, false} {
		fake := &fakeBifrost{keysEndpoint: keysEndpoint, providers: map[string][]string{"smoke-mock-1": {"stale"}}}
		srv := httptest.NewServer(fake)
		c := newBifrostClient(&Config{BifrostURL: srv.URL})
		p := testProvider()
		replaced, err := c.createProvider(context.Background(), p, "m", false)
		if err != nil || !replaced {
			t.Fatalf("keysEndpoint=%v: replaced=%v err=%v", keysEndpoint, replaced, err)
		}
		if err := c.ensureKeys(context.Background(), p, "m"); err != nil {
			t.Fatal(err)
		}
		want := []string{"smoke-mock-1-key-1", "smoke-mock-1-key-2"}
		if got := fake.providers["smoke-mock-1"]; !reflect.DeepEqual(got, want) {
			t.Errorf("keysEndpoint=%v: keys %v, want %v", keysEndpoint, got, want)
		}
		// Running ensureKeys again must not add duplicates.
		if err := c.ensureKeys(context.Background(), p, "m"); err != nil {
			t.Fatal(err)
		}
		if keysEndpoint && len(fake.posted) != 2 {
			t.Errorf("posted %v", fake.posted)
		}
		if !keysEndpoint && len(fake.posted) != 0 {
			t.Errorf("legacy Bifrost got keys posted: %v", fake.posted)
		}
		srv.Close()
	}
}

func TestCreateVirtualKeyFallsBackWithoutWildcards(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		bodies = append(bodies, body)
		pc := body["provider_configs"].([]any)[0].(map[string]any)
		if _, ok := pc["key_ids"]; ok {
			http.Error(w, `{"error":{"message":"some keys not found"}}`, http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, `{"virtual_key":{"id":"vk-1","value":"sk-bf-1"}}`)
	}))
	defer srv.Close()
	c := newBifrostClient(&Config{BifrostURL: srv.URL})
	id, value, err := c.createVirtualKey(context.Background(), "vk", []*Provider{testProvider()})
	if err != nil || id != "vk-1" || value != "sk-bf-1" {
		t.Fatalf("id=%q value=%q err=%v", id, value, err)
	}
	if len(bodies) != 2 {
		t.Fatalf("want a retry, got %d requests", len(bodies))
	}
}

func TestAuthHeader(t *testing.T) {
	for _, tc := range []struct{ header, key, wantName, wantValue string }{
		{"", "abc", "Authorization", "Bearer abc"},
		{"Authorization", "Basic xyz", "Authorization", "Basic xyz"},
		{"x-api-key", "abc", "x-api-key", "abc"},
	} {
		name, value := authHeader(&Config{APIKeyHeader: tc.header, APIKey: tc.key})
		if name != tc.wantName || value != tc.wantValue {
			t.Errorf("%+v: got %s: %s", tc, name, value)
		}
	}
}
