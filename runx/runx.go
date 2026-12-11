package runx

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/oklog/run"
)

// PanicError wraps a recovered panic value together with its goroutine stack trace.
type PanicError struct {
	Value any
	Stack []byte
}

func (e *PanicError) Error() string {
	return fmt.Sprintf("panic: %v\n%s", e.Value, e.Stack)
}

// Recover executes fn and converts any panic into a *PanicError.
func Recover(fn func() error) (err error) {
	if fn == nil {
		return nil
	}
	defer func() {
		if r := recover(); r != nil {
			err = &PanicError{
				Value: r,
				Stack: debug.Stack(),
			}
		}
	}()
	return fn()
}

// Context registers a context-aware actor with g.
// When the group interrupts, ctx is canceled; when fn returns or panics, the group begins shutdown.
func Context(g *run.Group, fn func(ctx context.Context) error) {
	ctx, cancel := context.WithCancel(context.Background())
	g.Add(
		func() error {
			defer cancel()
			return Recover(func() error {
				if fn == nil {
					return nil
				}
				return fn(ctx)
			})
		},
		func(error) {
			cancel()
		},
	)
}

// Shutdown executes fn under a bounded context (or context.Background() when timeout <= 0)
// and recovers any panic into a *PanicError.
func Shutdown(timeout time.Duration, fn func(ctx context.Context) error) error {
	ctx := context.Background()
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	return Recover(func() error {
		if fn == nil {
			return nil
		}
		return fn(ctx)
	})
}

// HTTPServer returns an oklog/run actor that runs srv.ListenAndServe and gracefully
// shuts down the server with shutdownTimeout when interrupted without blocking interrupt().
func HTTPServer(srv *http.Server, shutdownTimeout time.Duration) (execute func() error, interrupt func(error)) {
	if srv == nil {
		return func() error {
			return errors.New("http server is nil")
		}, func(error) {}
	}
	return httpServerActor(srv, nil, shutdownTimeout, srv.ListenAndServe)
}

// HTTPServerListener returns an oklog/run actor that serves ln with srv and gracefully
// shuts down the server with shutdownTimeout when interrupted without blocking interrupt().
func HTTPServerListener(srv *http.Server, ln net.Listener, shutdownTimeout time.Duration) (execute func() error, interrupt func(error)) {
	if srv == nil {
		return func() error {
			return errors.New("http server is nil")
		}, func(error) {}
	}
	if ln == nil {
		return func() error {
			return errors.New("listener is nil")
		}, func(error) {}
	}
	return httpServerActor(srv, ln, shutdownTimeout, func() error {
		return srv.Serve(ln)
	})
}

func httpServerActor(
	srv *http.Server,
	ln net.Listener,
	shutdownTimeout time.Duration,
	serve func() error,
) (execute func() error, interrupt func(error)) {
	var stopOnce sync.Once
	stopCh := make(chan struct{})
	triggerStop := func() {
		stopOnce.Do(func() {
			close(stopCh)
		})
	}

	execute = func() error {
		select {
		case <-stopCh:
			if ln != nil {
				_ = ln.Close()
			}
			return nil
		default:
		}

		shutCh := make(chan error, 1)
		go func() {
			<-stopCh
			shutCh <- Shutdown(shutdownTimeout, srv.Shutdown)
		}()

		serveErr := Recover(serve)
		triggerStop()
		shutErr := <-shutCh

		if errors.Is(serveErr, http.ErrServerClosed) {
			serveErr = nil
		}
		if serveErr != nil && shutErr != nil {
			return errors.Join(serveErr, shutErr)
		}
		if serveErr != nil {
			return serveErr
		}
		return shutErr
	}

	interrupt = func(error) {
		triggerStop()
	}

	return execute, interrupt
}

// EveryOptions configures periodic execution in Every.
type EveryOptions struct {
	Interval  time.Duration
	Jitter    time.Duration
	Immediate bool
}

// Every runs fn periodically at Interval plus uniform random jitter in [0, Jitter)
// until ctx is canceled, fn returns an error, or fn panics (converted to *PanicError).
func Every(ctx context.Context, opts EveryOptions, fn func(context.Context) error) error {
	if opts.Interval <= 0 {
		return errors.New("interval must be positive")
	}
	if opts.Jitter < 0 {
		return errors.New("jitter must not be negative")
	}
	if fn == nil {
		return errors.New("task function is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if opts.Immediate {
		if err := Recover(func() error { return fn(ctx) }); err != nil {
			return err
		}
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		delay := opts.Interval
		if opts.Jitter > 0 {
			delay += rand.N(opts.Jitter)
		}

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}

		if err := Recover(func() error { return fn(ctx) }); err != nil {
			return err
		}
	}
}

// SignalOptions configures OS signal handling and pre-shutdown readiness draining.
type SignalOptions struct {
	// Signals specifies OS signals to catch. Defaults to os.Interrupt and syscall.SIGTERM.
	Signals []os.Signal
	// DrainDelay waits after receiving the first signal (and calling OnSignal)
	// before interrupting the run.Group, giving load balancers or Kubernetes time
	// to stop routing traffic after readiness probes flip to 503.
	DrainDelay time.Duration
	// OnSignal runs synchronously upon receiving the first signal, before DrainDelay.
	OnSignal func(sig os.Signal)
}

// SignalHandler returns an oklog/run actor that listens for OS signals, releases OS signal
// handling immediately upon the first signal (so a second signal forces exit), runs OnSignal,
// optionally waits DrainDelay, and then returns *run.SignalError to stop the group.
func SignalHandler(ctx context.Context, opts SignalOptions) (execute func() error, interrupt func(error)) {
	if ctx == nil {
		ctx = context.Background()
	}
	signals := slices.Clone(opts.Signals)
	if len(signals) == 0 {
		signals = []os.Signal{os.Interrupt, syscall.SIGTERM}
	}

	ctx, cancel := context.WithCancel(ctx)
	execute = func() error {
		defer cancel()
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, signals...)
		stop := sync.OnceFunc(func() {
			signal.Stop(sigCh)
		})
		defer stop()
		return waitSignal(ctx, sigCh, stop, opts)
	}
	interrupt = func(error) {
		cancel()
	}
	return execute, interrupt
}

func signalHandler(ctx context.Context, sigCh <-chan os.Signal, stop func(), opts SignalOptions) (execute func() error, interrupt func(error)) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithCancel(ctx)
	execute = func() error {
		defer cancel()
		if stop != nil {
			defer stop()
		}
		return waitSignal(ctx, sigCh, stop, opts)
	}
	interrupt = func(error) {
		cancel()
	}
	return execute, interrupt
}

func waitSignal(ctx context.Context, sigCh <-chan os.Signal, stop func(), opts SignalOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case sig := <-sigCh:
		if stop != nil {
			stop()
		}
		if opts.OnSignal != nil {
			opts.OnSignal(sig)
		}
		if opts.DrainDelay > 0 {
			timer := time.NewTimer(opts.DrainDelay)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return &run.SignalError{Signal: sig}
	case <-ctx.Done():
		return ctx.Err()
	}
}
