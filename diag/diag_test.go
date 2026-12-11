package diag

import (
	"context"
	"encoding/json"
	"errors"
	"expvar"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/suiniara/zego/buildinfo"
)

func startTestServer(t *testing.T, cfg Config) *Server {
	t.Helper()
	srv, err := New(cfg, zap.NewNop())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	execute, interrupt := srv.Actor()
	done := make(chan error, 1)
	go func() {
		done <- execute()
	}()

	t.Cleanup(func() {
		interrupt(errors.New("test cleanup"))
		if err := <-done; err != nil {
			t.Errorf("diag actor returned error: %v", err)
		}
	})

	select {
	case <-srv.Listening():
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for diag server to listen")
	}

	return srv
}

func httpGet(t *testing.T, url string) (int, http.Header, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Errorf("close response body: %v", err)
		}
	}()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	return resp.StatusCode, resp.Header, string(body)
}

func httpDo(t *testing.T, method, url, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest %s %s: %v", method, url, err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Errorf("close response body: %v", err)
		}
	}()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	return resp.StatusCode, string(raw)
}

func TestDiagEndpointsAndIsolation(t *testing.T) {
	expvar.NewInt("zego_diag_test_counter").Add(1)

	cfg := DefaultConfig()
	cfg.Addr = "127.0.0.1:0"
	cfg.FlightRecorderMinAge = time.Second

	srv := startTestServer(t, cfg)
	level := zap.NewAtomicLevelAt(zap.InfoLevel)
	srv.RegisterLogLevel(level)
	baseURL := "http://" + srv.Addr()

	// 1. /healthz and /livez return 200.
	for _, p := range []string{"/healthz", "/livez"} {
		code, _, _ := httpGet(t, baseURL+p)
		if code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", p, code)
		}
	}

	// 2. /readyz flips between 503 and 200 and enforces checks.
	srv.SetReady(false)
	code, _, _ := httpGet(t, baseURL+"/readyz")
	if code != http.StatusServiceUnavailable {
		t.Fatalf("GET /readyz (not ready) status = %d, want 503", code)
	}
	code, _, body := httpGet(t, baseURL+"/readyz?verbose")
	if code != http.StatusServiceUnavailable || !strings.Contains(body, `"not_ready"`) {
		t.Fatalf("GET /readyz?verbose (not ready) = (%d, %q), want (503, not_ready)", code, body)
	}

	srv.SetReady(true)
	code, _, _ = httpGet(t, baseURL+"/readyz")
	if code != http.StatusOK {
		t.Fatalf("GET /readyz (ready) status = %d, want 200", code)
	}

	var failCheck atomic.Bool
	srv.RegisterCheck("dep", func(context.Context) error {
		if failCheck.Load() {
			return errors.New("dependency down")
		}
		return nil
	})
	code, _, _ = httpGet(t, baseURL+"/readyz")
	if code != http.StatusOK {
		t.Fatalf("GET /readyz (healthy check) status = %d, want 200", code)
	}
	failCheck.Store(true)
	code, _, body = httpGet(t, baseURL+"/readyz")
	if code != http.StatusServiceUnavailable || !strings.Contains(body, "check dep failed") {
		t.Fatalf("GET /readyz (failing check) = (%d, %q), want 503", code, body)
	}

	// 3. /debug/ index, /debug/vars, /debug/runtime, /debug/buildinfo, /debug/log/level.
	code, _, body = httpGet(t, baseURL+"/debug/")
	if code != http.StatusOK {
		t.Fatalf("GET /debug/ status = %d, want 200", code)
	}
	for _, want := range []string{"/debug/pprof/", "/debug/buildinfo", "/debug/runtime", "/debug/vars", "/debug/log/level", "/livez"} {
		if !strings.Contains(body, want) {
			t.Fatalf("GET /debug/ missing %q in:\n%s", want, body)
		}
	}

	code, _, body = httpGet(t, baseURL+"/debug/vars")
	if code != http.StatusOK || !strings.Contains(body, "zego_diag_test_counter") {
		t.Fatalf("GET /debug/vars = (%d, %q), want 200 with counter", code, body)
	}

	code, hdr, body := httpGet(t, baseURL+"/debug/runtime")
	if code != http.StatusOK {
		t.Fatalf("GET /debug/runtime status = %d, want 200", code)
	}
	if ct := hdr.Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("GET /debug/runtime Content-Type = %q, want application/json", ct)
	}
	var rtSnap runtimeSnapshot
	if err := json.Unmarshal([]byte(body), &rtSnap); err != nil {
		t.Fatalf("unmarshal /debug/runtime: %v (body=%q)", err, body)
	}
	if rtSnap.GoVersion == "" || rtSnap.NumCPU <= 0 || rtSnap.GOMAXPROCS <= 0 || rtSnap.NumGoroutine <= 0 {
		t.Fatalf("incomplete runtime snapshot: %+v", rtSnap)
	}

	code, body = httpDo(t, http.MethodGet, baseURL+"/debug/log/level", "")
	if code != http.StatusOK || !strings.Contains(body, `"info"`) {
		t.Fatalf("GET /debug/log/level = (%d, %q), want (200, info)", code, body)
	}
	code, body = httpDo(t, http.MethodPut, baseURL+"/debug/log/level", `{"level":"debug"}`)
	if code != http.StatusOK || !strings.Contains(body, `"debug"`) {
		t.Fatalf("PUT /debug/log/level = (%d, %q), want (200, debug)", code, body)
	}
	if level.Level() != zap.DebugLevel {
		t.Fatalf("AtomicLevel = %v, want debug", level.Level())
	}

	code, hdr, body = httpGet(t, baseURL+"/debug/buildinfo")
	if code != http.StatusOK {
		t.Fatalf("GET /debug/buildinfo status = %d, want 200", code)
	}
	if ct := hdr.Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("GET /debug/buildinfo Content-Type = %q, want application/json", ct)
	}
	var bi buildinfo.Info
	if err := json.Unmarshal([]byte(body), &bi); err != nil {
		t.Fatalf("unmarshal /debug/buildinfo: %v (body=%q)", err, body)
	}
	if bi.Version == "" || bi.GoVersion == "" || bi.Commit == "" {
		t.Fatalf("incomplete build info: %+v", bi)
	}

	// Removed heavy endpoints must not be mounted by default.
	for _, removedPath := range []string{"/metrics", "/debug/fgprof"} {
		code, _, _ = httpGet(t, baseURL+removedPath)
		if code != http.StatusNotFound {
			t.Fatalf("GET %s status = %d, want 404", removedPath, code)
		}
	}

	// 4. /debug/pprof/heap returns 200.
	code, _, _ = httpGet(t, baseURL+"/debug/pprof/heap")
	if code != http.StatusOK {
		t.Fatalf("GET /debug/pprof/heap status = %d, want 200", code)
	}

	// 5. /debug/flightrecorder returns 200 and non-empty trace bytes.
	code, hdr, traceBody := httpGet(t, baseURL+"/debug/flightrecorder")
	if code != http.StatusOK {
		t.Fatalf("GET /debug/flightrecorder status = %d, want 200 (body=%q)", code, traceBody)
	}
	if gotCT := hdr.Get("Content-Type"); gotCT != "application/octet-stream" {
		t.Fatalf("Content-Type = %q, want application/octet-stream", gotCT)
	}
	if len(traceBody) == 0 {
		t.Fatal("GET /debug/flightrecorder returned empty body")
	}

	// 6. Verify http.DefaultServeMux is NOT polluted by net/http/pprof or expvar.
	for _, p := range []string{"/debug/pprof/", "/debug/vars"} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		rec := httptest.NewRecorder()
		http.DefaultServeMux.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("http.DefaultServeMux GET %s status = %d, want 404", p, rec.Code)
		}
	}
}

func TestDiagConcurrentChecksPanicVerboseAndLiveChecks(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Addr = "127.0.0.1:0"
	cfg.FlightRecorderEnabled = false
	cfg.CheckTimeout = time.Second

	srv := startTestServer(t, cfg)
	srv.SetReady(true)
	baseURL := "http://" + srv.Addr()

	for _, name := range []string{"a", "b", "c"} {
		srv.RegisterCheck(name, func(context.Context) error {
			time.Sleep(80 * time.Millisecond)
			return nil
		})
	}

	start := time.Now()
	code, hdr, body := httpGet(t, baseURL+"/readyz?verbose")
	elapsed := time.Since(start)
	if code != http.StatusOK {
		t.Fatalf("GET /readyz?verbose status = %d, want 200 (body=%q)", code, body)
	}
	if ct := hdr.Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	if elapsed >= 200*time.Millisecond {
		t.Fatalf("concurrent checks took %v, expected < 200ms", elapsed)
	}

	var report probeReport
	if err := json.Unmarshal([]byte(body), &report); err != nil {
		t.Fatalf("unmarshal readyz verbose: %v", err)
	}
	if report.Status != "ok" || len(report.Checks) != 3 {
		t.Fatalf("unexpected readyz verbose report: %+v", report)
	}

	srv.RegisterCheck("panicker", func(context.Context) error {
		panic("check boom")
	})
	code, _, body = httpGet(t, baseURL+"/readyz?verbose")
	if code != http.StatusServiceUnavailable {
		t.Fatalf("GET /readyz?verbose (panic) status = %d, want 503", code)
	}
	if err := json.Unmarshal([]byte(body), &report); err != nil {
		t.Fatalf("unmarshal failing readyz verbose: %v", err)
	}
	if report.Status != "fail" || !strings.Contains(report.Checks["panicker"].Error, "check boom") {
		t.Fatalf("unexpected failing report: %+v", report)
	}

	var liveFail atomic.Bool
	srv.RegisterLiveCheck("loop", func(context.Context) error {
		if liveFail.Load() {
			return errors.New("loop wedged")
		}
		return nil
	})
	code, _, _ = httpGet(t, baseURL+"/livez?verbose")
	if code != http.StatusOK {
		t.Fatalf("GET /livez?verbose status = %d, want 200", code)
	}
	liveFail.Store(true)
	code, _, body = httpGet(t, baseURL+"/healthz?verbose")
	if code != http.StatusServiceUnavailable || !strings.Contains(body, "loop wedged") {
		t.Fatalf("GET /healthz?verbose (failing live check) = (%d, %q), want 503", code, body)
	}
}

func TestDiagProbeCacheBypassAndImmediateNotReady(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Addr = "127.0.0.1:0"
	cfg.FlightRecorderEnabled = false
	cfg.CheckCacheTTL = time.Hour

	srv := startTestServer(t, cfg)
	srv.SetReady(true)
	baseURL := "http://" + srv.Addr()

	var calls atomic.Int32
	srv.RegisterCheck("cached", func(context.Context) error {
		calls.Add(1)
		return nil
	})

	code, _, _ := httpGet(t, baseURL+"/readyz")
	if code != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("first /readyz = (%d, calls=%d), want (200, 1)", code, calls.Load())
	}

	code, _, _ = httpGet(t, baseURL+"/readyz")
	if code != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("cached /readyz = (%d, calls=%d), want (200, 1)", code, calls.Load())
	}

	code, _, _ = httpGet(t, baseURL+"/readyz?nocache=1")
	if code != http.StatusOK || calls.Load() != 2 {
		t.Fatalf("nocache /readyz = (%d, calls=%d), want (200, 2)", code, calls.Load())
	}

	// SetReady(false) MUST return 503 immediately even with a warm cache.
	srv.SetReady(false)
	code, _, _ = httpGet(t, baseURL+"/readyz")
	if code != http.StatusServiceUnavailable {
		t.Fatalf("SetReady(false) /readyz status = %d, want 503 despite warm cache", code)
	}
}

func TestDiagServerRunAndCancel(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Addr = "127.0.0.1:0"
	cfg.FlightRecorderEnabled = false

	srv, err := New(cfg, zap.NewNop())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runErr := make(chan error, 1)
	go func() {
		runErr <- srv.Run(ctx)
	}()

	select {
	case <-srv.Listening():
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Run() to bind")
	}

	code, _, _ := httpGet(t, "http://"+srv.Addr()+"/healthz")
	if code != http.StatusOK {
		t.Fatalf("GET /healthz during Run() = %d, want 200", code)
	}

	cancel()
	select {
	case err := <-runErr:
		if err != nil {
			t.Fatalf("Run() returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Run() exit after cancel")
	}
}

func TestDiagDisabledActor(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Enabled = false

	srv, err := New(cfg, zap.NewNop())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	execute, interrupt := srv.Actor()
	done := make(chan error, 1)
	go func() {
		done <- execute()
	}()
	interrupt(nil)
	if err := <-done; err != nil {
		t.Fatalf("disabled actor returned error: %v", err)
	}
}

func TestDiagNonBlockingInterruptAndGracefulDrain(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Addr = "127.0.0.1:0"
	cfg.FlightRecorderEnabled = false
	cfg.ShutdownTimeout = 2 * time.Second

	srv, err := New(cfg, zap.NewNop())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	srv.SetReady(true)

	inFlight := make(chan struct{})
	release := make(chan struct{})
	srv.mux.HandleFunc("GET /slow", func(w http.ResponseWriter, _ *http.Request) {
		close(inFlight)
		<-release
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("done"))
	})

	execute, interrupt := srv.Actor()
	execDone := make(chan error, 1)
	go func() {
		execDone <- execute()
	}()

	select {
	case <-srv.Listening():
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for diag server to listen")
	}

	reqErrCh := make(chan error, 1)
	reqCodeCh := make(chan int, 1)
	go func() {
		resp, getErr := http.Get("http://" + srv.Addr() + "/slow")
		if getErr != nil {
			reqErrCh <- getErr
			return
		}
		_ = resp.Body.Close()
		reqCodeCh <- resp.StatusCode
	}()

	<-inFlight

	start := time.Now()
	interrupt(errors.New("shutdown"))
	if elapsed := time.Since(start); elapsed >= 200*time.Millisecond {
		close(release)
		t.Fatalf("interrupt() blocked for %v; expected non-blocking", elapsed)
	}

	if srv.ready.Load() {
		close(release)
		t.Fatal("expected readiness to flip false immediately on interrupt()")
	}

	// Execute must wait for the in-flight request to drain before completing.
	select {
	case err := <-execDone:
		close(release)
		t.Fatalf("execute() exited early while request was still in flight: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(release)

	select {
	case getErr := <-reqErrCh:
		t.Fatalf("in-flight /slow request failed: %v", getErr)
	case code := <-reqCodeCh:
		if code != http.StatusOK {
			t.Fatalf("in-flight /slow status = %d, want 200", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for in-flight request")
	}

	select {
	case err := <-execDone:
		if err != nil {
			t.Fatalf("execute() returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for diag actor shutdown")
	}
}

func TestDiagCustomHandler(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Addr = "127.0.0.1:0"
	cfg.FlightRecorderEnabled = false

	srv, err := New(cfg, zap.NewNop())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	srv.Handle("GET /custom", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("custom-ok"))
	}))

	execute, interrupt := srv.Actor()
	done := make(chan error, 1)
	go func() {
		done <- execute()
	}()
	t.Cleanup(func() {
		interrupt(errors.New("test cleanup"))
		if err := <-done; err != nil {
			t.Errorf("diag actor returned error: %v", err)
		}
	})

	select {
	case <-srv.Listening():
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for diag server to listen")
	}

	code, _, body := httpGet(t, "http://"+srv.Addr()+"/custom")
	if code != http.StatusOK || body != "custom-ok" {
		t.Fatalf("GET /custom = (%d, %q), want (200, %q)", code, body, "custom-ok")
	}
}

func TestConfigValidate(t *testing.T) {
	if err := DefaultConfig().Validate(); err != nil {
		t.Fatalf("DefaultConfig().Validate() = %v, want nil", err)
	}

	for _, addr := range []string{"", "127.0.0.1:0", ":6060", "[::1]:6060"} {
		cfg := DefaultConfig()
		cfg.Addr = addr
		if err := cfg.Validate(); err != nil {
			t.Fatalf("Validate() failed for addr %q: %v", addr, err)
		}
	}

	tests := []struct {
		name   string
		mutate func(*Config)
	}{
		{
			name:   "missing port",
			mutate: func(c *Config) { c.Addr = "not-a-host-port" },
		},
		{
			name:   "port out of range",
			mutate: func(c *Config) { c.Addr = "127.0.0.1:99999" },
		},
		{
			name:   "whitespace in host",
			mutate: func(c *Config) { c.Addr = "bad host:6060" },
		},
		{
			name:   "zero shutdown_timeout",
			mutate: func(c *Config) { c.ShutdownTimeout = 0 },
		},
		{
			name:   "negative shutdown_timeout",
			mutate: func(c *Config) { c.ShutdownTimeout = -time.Second },
		},
		{
			name:   "negative check_timeout",
			mutate: func(c *Config) { c.CheckTimeout = -time.Second },
		},
		{
			name:   "negative check_cache_ttl",
			mutate: func(c *Config) { c.CheckCacheTTL = -time.Second },
		},
		{
			name:   "negative flight_recorder_min_age",
			mutate: func(c *Config) { c.FlightRecorderMinAge = -time.Second },
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			tc.mutate(&cfg)
			if err := cfg.Validate(); err == nil {
				t.Fatalf("Validate() = nil for %s, want error", tc.name)
			}
			if _, err := New(cfg, zap.NewNop()); err == nil {
				t.Fatalf("New() = nil for invalid %s, want error", tc.name)
			}
		})
	}
}
