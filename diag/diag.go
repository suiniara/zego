// Package diag hosts an isolated internal diagnostics and health probe HTTP server.
//
// Importing diag replaces http.DefaultServeMux in init() so stdlib pprof and expvar
// handlers registered during package initialization are not exposed on the global mux.
package diag

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"expvar"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/pprof"
	"runtime"
	"runtime/debug"
	"runtime/trace"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	validation "github.com/go-ozzo/ozzo-validation/v4"
	"go.uber.org/zap"

	"github.com/suiniara/zego/buildinfo"
)

func init() {
	// net/http/pprof and expvar register handlers on http.DefaultServeMux in their init().
	// Replace DefaultServeMux so diagnostics are only exposed on diag's private mux.
	http.DefaultServeMux = http.NewServeMux()
}

// ErrFlightRecorderDisabled indicates FlightRecorder is disabled or already stopped.
var ErrFlightRecorderDisabled = errors.New("flight recorder is disabled")

// Config configures the isolated internal diagnostics HTTP server.
type Config struct {
	Enabled                bool          `koanf:"enabled" json:"enabled"`
	Addr                   string        `koanf:"addr" json:"addr"`
	ShutdownTimeout        time.Duration `koanf:"shutdown_timeout" json:"shutdown_timeout"`
	CheckTimeout           time.Duration `koanf:"check_timeout" json:"check_timeout"`
	CheckCacheTTL          time.Duration `koanf:"check_cache_ttl" json:"check_cache_ttl"`
	FlightRecorderEnabled  bool          `koanf:"flight_recorder_enabled" json:"flight_recorder_enabled"`
	FlightRecorderMinAge   time.Duration `koanf:"flight_recorder_min_age" json:"flight_recorder_min_age"`
	FlightRecorderMaxBytes uint64        `koanf:"flight_recorder_max_bytes" json:"flight_recorder_max_bytes"`
}

// DefaultConfig returns sensible production defaults for the diag server.
func DefaultConfig() Config {
	return Config{
		Enabled:                true,
		Addr:                   "127.0.0.1:6060",
		ShutdownTimeout:        5 * time.Second,
		CheckTimeout:           3 * time.Second,
		CheckCacheTTL:          0,
		FlightRecorderEnabled:  true,
		FlightRecorderMinAge:   5 * time.Second,
		FlightRecorderMaxBytes: 10 * 1024 * 1024,
	}
}

// Validate checks that the diag configuration fields are well-formed.
func (c Config) Validate() error {
	return validation.ValidateStruct(&c,
		validation.Field(&c.Addr, validation.By(validateHostPort)),
		validation.Field(&c.ShutdownTimeout, validation.Required, validation.Min(time.Duration(0)).Exclusive()),
		validation.Field(&c.CheckTimeout, validation.Min(time.Duration(0))),
		validation.Field(&c.CheckCacheTTL, validation.Min(time.Duration(0))),
		validation.Field(&c.FlightRecorderMinAge, validation.Min(time.Duration(0))),
	)
}

func validateHostPort(value any) error {
	addr, ok := value.(string)
	if !ok {
		return fmt.Errorf("expected string, got %T", value)
	}
	if addr == "" {
		return nil
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if strings.ContainsAny(host, " \t\r\n") {
		return errors.New("host contains whitespace")
	}
	port, convErr := strconv.Atoi(portStr)
	if convErr != nil || port < 0 || port > 65535 {
		return fmt.Errorf("port %q must be an integer in [0, 65535]", portStr)
	}
	return nil
}

// CheckResult describes the outcome of a single liveness or readiness dependency check.
type CheckResult struct {
	Status   string `json:"status"`
	Duration string `json:"duration"`
	Error    string `json:"error,omitempty"`
}

type probeReport struct {
	Status string                 `json:"status"`
	Checks map[string]CheckResult `json:"checks,omitempty"`
}

type cachedProbe struct {
	at     time.Time
	report probeReport
	fails  []string
	ok     bool
}

type runtimeSnapshot struct {
	GoVersion       string `json:"go_version"`
	GOOS            string `json:"goos"`
	GOARCH          string `json:"goarch"`
	NumCPU          int    `json:"num_cpu"`
	GOMAXPROCS      int    `json:"gomaxprocs"`
	NumGoroutine    int    `json:"num_goroutine"`
	GoMemLimitBytes int64  `json:"gomemlimit_bytes"`
	HeapAllocBytes  uint64 `json:"heap_alloc_bytes"`
	HeapInuseBytes  uint64 `json:"heap_inuse_bytes"`
	HeapSysBytes    uint64 `json:"heap_sys_bytes"`
	StackInuseBytes uint64 `json:"stack_inuse_bytes"`
	NumGC           uint32 `json:"num_gc"`
	LastGCPauseNs   uint64 `json:"last_gc_pause_ns"`
}

// Server hosts isolated stdlib pprof, expvar, FlightRecorder, build/runtime info, and health/readiness probes.
type Server struct {
	cfg     Config
	log     *zap.Logger
	mux     *http.ServeMux
	httpSrv *http.Server

	ready        atomic.Bool
	hasLogLevel  atomic.Bool
	checksMu     sync.RWMutex
	checks       map[string]func(context.Context) error
	liveChecksMu sync.RWMutex
	liveChecks   map[string]func(context.Context) error

	readyCacheMu sync.Mutex
	readyCache   *cachedProbe
	liveCacheMu  sync.Mutex
	liveCache    *cachedProbe

	frMu sync.Mutex
	fr   *trace.FlightRecorder

	addrMu        sync.RWMutex
	boundAddr     string
	listening     chan struct{}
	listeningOnce sync.Once

	stopOnce     sync.Once
	stopCh       chan struct{}
	shutdownOnce sync.Once
	shutdownDone chan struct{}
	shutdownErr  error
}

// New initializes the diag server and (when enabled) starts the FlightRecorder.
func New(cfg Config, log *zap.Logger) (*Server, error) {
	if log == nil {
		log = zap.NewNop()
	}

	if cfg.Enabled {
		if err := cfg.Validate(); err != nil {
			return nil, fmt.Errorf("invalid diag config: %w", err)
		}
	}

	mux := http.NewServeMux()
	s := &Server{
		cfg:          cfg,
		log:          log,
		mux:          mux,
		checks:       make(map[string]func(context.Context) error),
		liveChecks:   make(map[string]func(context.Context) error),
		boundAddr:    cfg.Addr,
		listening:    make(chan struct{}),
		stopCh:       make(chan struct{}),
		shutdownDone: make(chan struct{}),
		httpSrv: &http.Server{
			Addr:              cfg.Addr,
			Handler:           mux,
			ReadHeaderTimeout: 5 * time.Second,
		},
	}

	s.registerRoutes()

	if cfg.Enabled && cfg.FlightRecorderEnabled {
		fr := trace.NewFlightRecorder(trace.FlightRecorderConfig{
			MinAge:   cfg.FlightRecorderMinAge,
			MaxBytes: cfg.FlightRecorderMaxBytes,
		})
		if err := fr.Start(); err != nil {
			return nil, fmt.Errorf("start flight recorder: %w", err)
		}
		s.fr = fr
	}

	return s, nil
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /debug/{$}", s.handleDebugIndex)
	s.mux.HandleFunc("GET /debug/pprof/", pprof.Index)
	s.mux.HandleFunc("GET /debug/pprof/cmdline", pprof.Cmdline)
	s.mux.HandleFunc("GET /debug/pprof/profile", pprof.Profile)
	s.mux.HandleFunc("GET /debug/pprof/symbol", pprof.Symbol)
	s.mux.HandleFunc("POST /debug/pprof/symbol", pprof.Symbol)
	s.mux.HandleFunc("GET /debug/pprof/trace", pprof.Trace)

	s.mux.Handle("GET /debug/vars", expvar.Handler())
	s.mux.HandleFunc("GET /debug/flightrecorder", s.handleFlightRecorder)
	s.mux.HandleFunc("GET /debug/buildinfo", s.handleBuildInfo)
	s.mux.HandleFunc("GET /debug/runtime", s.handleRuntime)
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /livez", s.handleHealthz)
	s.mux.HandleFunc("GET /readyz", s.handleReadyz)
}

// Handle registers an additional HTTP handler on the isolated diag ServeMux.
// Callers should register routes before starting Actor() or Run().
func (s *Server) Handle(pattern string, handler http.Handler) {
	if pattern == "" || handler == nil {
		return
	}
	s.mux.Handle(pattern, handler)
}

// RegisterLogLevel mounts a dynamic log level HTTP handler (such as zap.AtomicLevel) at /debug/log/level.
func (s *Server) RegisterLogLevel(handler http.Handler) {
	if handler == nil {
		return
	}
	s.mux.Handle("/debug/log/level", handler)
	s.hasLogLevel.Store(true)
}

// SetReady sets the readiness probe state.
func (s *Server) SetReady(ready bool) {
	s.ready.Store(ready)
}

// RegisterCheck adds a named dependency health check evaluated on /readyz.
func (s *Server) RegisterCheck(name string, fn func(context.Context) error) {
	if name == "" || fn == nil {
		return
	}
	s.checksMu.Lock()
	s.checks[name] = fn
	s.checksMu.Unlock()

	s.readyCacheMu.Lock()
	s.readyCache = nil
	s.readyCacheMu.Unlock()
}

// RegisterLiveCheck adds a named liveness check evaluated on /healthz and /livez.
func (s *Server) RegisterLiveCheck(name string, fn func(context.Context) error) {
	if name == "" || fn == nil {
		return
	}
	s.liveChecksMu.Lock()
	s.liveChecks[name] = fn
	s.liveChecksMu.Unlock()

	s.liveCacheMu.Lock()
	s.liveCache = nil
	s.liveCacheMu.Unlock()
}

// DumpTrace writes a snapshot of the recent execution trace window into w.
func (s *Server) DumpTrace(w io.Writer) error {
	s.frMu.Lock()
	defer s.frMu.Unlock()
	if s.fr == nil || !s.fr.Enabled() {
		return ErrFlightRecorderDisabled
	}
	_, err := s.fr.WriteTo(w)
	return err
}

// Listening returns a channel closed once the server is bound and ready to accept connections.
func (s *Server) Listening() <-chan struct{} {
	return s.listening
}

// Addr returns the bound listener address (useful when configured with port 0).
func (s *Server) Addr() string {
	s.addrMu.RLock()
	defer s.addrMu.RUnlock()
	return s.boundAddr
}

// Actor returns an execute/interrupt pair compatible with oklog/run.Group.
func (s *Server) Actor() (execute func() error, interrupt func(error)) {
	if !s.cfg.Enabled {
		return func() error {
				<-s.stopCh
				return nil
			}, func(error) {
				s.triggerStop()
			}
	}

	execute = func() error {
		ln, err := net.Listen("tcp", s.cfg.Addr)
		if err != nil {
			s.listeningOnce.Do(func() { close(s.listening) })
			return fmt.Errorf("listen diag %q: %w", s.cfg.Addr, err)
		}

		addr := ln.Addr().String()
		s.addrMu.Lock()
		s.boundAddr = addr
		s.addrMu.Unlock()
		s.listeningOnce.Do(func() { close(s.listening) })

		select {
		case <-s.stopCh:
			_ = ln.Close()
			return s.shutdown()
		default:
		}

		shutCh := make(chan error, 1)
		go func() {
			<-s.stopCh
			shutCh <- s.shutdown()
		}()

		s.log.Info("diag server listening", zap.String("addr", addr))
		serveErr := s.httpSrv.Serve(ln)
		s.triggerStop()
		shutErr := <-shutCh

		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			return serveErr
		}
		return shutErr
	}

	interrupt = func(error) {
		s.triggerStop()
	}

	return execute, interrupt
}

// Run runs the diag server until ctx is canceled or the server exits.
func (s *Server) Run(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	execute, interrupt := s.Actor()
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			interrupt(ctx.Err())
		case <-done:
		}
	}()
	err := execute()
	close(done)
	return err
}

// Close marks readiness false, stops the FlightRecorder, and gracefully shuts down the HTTP server.
func (s *Server) Close() error {
	return s.shutdown()
}

func (s *Server) triggerStop() {
	s.SetReady(false)
	s.stopOnce.Do(func() {
		close(s.stopCh)
	})
}

func (s *Server) shutdownTimeout() time.Duration {
	if s.cfg.ShutdownTimeout > 0 {
		return s.cfg.ShutdownTimeout
	}
	return 5 * time.Second
}

func (s *Server) checkTimeout() time.Duration {
	if s.cfg.CheckTimeout > 0 {
		return s.cfg.CheckTimeout
	}
	return 3 * time.Second
}

func (s *Server) shutdown() error {
	s.triggerStop()
	s.shutdownOnce.Do(func() {
		defer close(s.shutdownDone)
		s.stopFlightRecorder()

		ctx, cancel := context.WithTimeout(context.Background(), s.shutdownTimeout())
		defer cancel()
		if err := s.httpSrv.Shutdown(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.shutdownErr = err
		}
	})
	<-s.shutdownDone
	return s.shutdownErr
}

func (s *Server) stopFlightRecorder() {
	s.frMu.Lock()
	defer s.frMu.Unlock()
	if s.fr != nil && s.fr.Enabled() {
		s.fr.Stop()
	}
}

func (s *Server) handleDebugIndex(w http.ResponseWriter, _ *http.Request) {
	var b strings.Builder
	b.WriteString("zego diagnostics endpoints:\n")
	b.WriteString("  GET  /debug/pprof/\n")
	if s.cfg.FlightRecorderEnabled {
		b.WriteString("  GET  /debug/flightrecorder\n")
	} else {
		b.WriteString("  GET  /debug/flightrecorder (disabled)\n")
	}
	b.WriteString("  GET  /debug/buildinfo\n")
	b.WriteString("  GET  /debug/runtime\n")
	b.WriteString("  GET  /debug/vars\n")
	if s.hasLogLevel.Load() {
		b.WriteString("  GET/PUT /debug/log/level\n")
	}
	b.WriteString("  GET  /healthz\n")
	b.WriteString("  GET  /livez\n")
	b.WriteString("  GET  /readyz\n")
	b.WriteString("  GET  /readyz?verbose\n")

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, b.String())
}

func (s *Server) handleFlightRecorder(w http.ResponseWriter, _ *http.Request) {
	var buf bytes.Buffer
	if err := s.DumpTrace(&buf); err != nil {
		if errors.Is(err, ErrFlightRecorderDisabled) {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		http.Error(w, fmt.Sprintf("dump flight recorder: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="flightrecord.trace"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) handleBuildInfo(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, buildinfo.Get(), "marshal build info")
}

func (s *Server) handleRuntime(w http.ResponseWriter, _ *http.Request) {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	var lastPause uint64
	if ms.NumGC > 0 {
		lastPause = ms.PauseNs[(ms.NumGC+255)%256]
	}

	snap := runtimeSnapshot{
		GoVersion:       runtime.Version(),
		GOOS:            runtime.GOOS,
		GOARCH:          runtime.GOARCH,
		NumCPU:          runtime.NumCPU(),
		GOMAXPROCS:      runtime.GOMAXPROCS(0),
		NumGoroutine:    runtime.NumGoroutine(),
		GoMemLimitBytes: debug.SetMemoryLimit(-1),
		HeapAllocBytes:  ms.HeapAlloc,
		HeapInuseBytes:  ms.HeapInuse,
		HeapSysBytes:    ms.HeapSys,
		StackInuseBytes: ms.StackInuse,
		NumGC:           ms.NumGC,
		LastGCPauseNs:   lastPause,
	}
	writeJSON(w, http.StatusOK, snap, "marshal runtime snapshot")
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	s.liveChecksMu.RLock()
	checks := maps.Clone(s.liveChecks)
	s.liveChecksMu.RUnlock()

	report, fails, ok := s.evalChecks(r.Context(), checks, &s.liveCacheMu, &s.liveCache, shouldBypassCache(r))
	writeProbeResponse(w, r, report, fails, ok)
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	// Always honor explicit SetReady(false) immediately, even when check caching is enabled.
	if !s.ready.Load() {
		if r.URL.Query().Has("verbose") {
			writeJSON(w, http.StatusServiceUnavailable, probeReport{Status: "not_ready"}, "marshal readyz report")
			return
		}
		http.Error(w, "not ready", http.StatusServiceUnavailable)
		return
	}

	s.checksMu.RLock()
	checks := maps.Clone(s.checks)
	s.checksMu.RUnlock()

	report, fails, ok := s.evalChecks(r.Context(), checks, &s.readyCacheMu, &s.readyCache, shouldBypassCache(r))
	writeProbeResponse(w, r, report, fails, ok)
}

func shouldBypassCache(r *http.Request) bool {
	q := r.URL.Query()
	if !q.Has("nocache") {
		return false
	}
	val := strings.TrimSpace(q.Get("nocache"))
	return val == "" || val == "1" || strings.EqualFold(val, "true")
}

func (s *Server) evalChecks(
	ctx context.Context,
	checks map[string]func(context.Context) error,
	cacheMu *sync.Mutex,
	cacheSlot **cachedProbe,
	bypassCache bool,
) (probeReport, []string, bool) {
	if len(checks) == 0 {
		return probeReport{Status: "ok"}, nil, true
	}

	ttl := s.cfg.CheckCacheTTL
	if ttl > 0 && !bypassCache {
		cacheMu.Lock()
		entry := *cacheSlot
		cacheMu.Unlock()
		if entry != nil && time.Since(entry.at) < ttl {
			return entry.report, entry.fails, entry.ok
		}
	}

	report, fails := s.runChecks(ctx, checks)
	ok := len(fails) == 0

	if ttl > 0 {
		cacheMu.Lock()
		*cacheSlot = &cachedProbe{
			at:     time.Now(),
			report: report,
			fails:  fails,
			ok:     ok,
		}
		cacheMu.Unlock()
	}

	return report, fails, ok
}

func (s *Server) runChecks(parentCtx context.Context, checks map[string]func(context.Context) error) (probeReport, []string) {
	results := make(map[string]CheckResult, len(checks))
	var (
		mu    sync.Mutex
		wg    sync.WaitGroup
		fails []string
	)

	timeout := s.checkTimeout()
	for name, fn := range checks {
		wg.Add(1)
		go func(name string, fn func(context.Context) error) {
			defer wg.Done()
			start := time.Now()
			checkCtx, cancel := context.WithTimeout(parentCtx, timeout)
			defer cancel()

			err := runSingleCheck(checkCtx, fn)
			dur := time.Since(start)

			res := CheckResult{
				Status:   "ok",
				Duration: dur.String(),
			}
			if err != nil {
				res.Status = "fail"
				res.Error = err.Error()
			}

			mu.Lock()
			results[name] = res
			if err != nil {
				fails = append(fails, fmt.Sprintf("check %s failed: %v", name, err))
			}
			mu.Unlock()
		}(name, fn)
	}
	wg.Wait()
	slices.Sort(fails)

	status := "ok"
	if len(fails) > 0 {
		status = "fail"
	}
	return probeReport{
		Status: status,
		Checks: results,
	}, fails
}

func runSingleCheck(ctx context.Context, fn func(context.Context) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return fn(ctx)
}

func writeProbeResponse(w http.ResponseWriter, r *http.Request, report probeReport, fails []string, ok bool) {
	statusCode := http.StatusOK
	if !ok {
		statusCode = http.StatusServiceUnavailable
	}
	if r.URL.Query().Has("verbose") {
		writeJSON(w, statusCode, report, "marshal probe report")
		return
	}
	if ok {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
		return
	}
	http.Error(w, strings.Join(fails, "; "), http.StatusServiceUnavailable)
}

func writeJSON(w http.ResponseWriter, statusCode int, v any, errPrefix string) {
	payload, err := json.Marshal(v)
	if err != nil {
		http.Error(w, fmt.Sprintf("%s: %v", errPrefix, err), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(statusCode)
	_, _ = w.Write(append(payload, '\n'))
}
