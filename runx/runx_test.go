package runx

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oklog/run"
)

func TestRecover(t *testing.T) {
	if err := Recover(nil); err != nil {
		t.Fatalf("Recover(nil) = %v, want nil", err)
	}
	if err := Recover(func() error { return nil }); err != nil {
		t.Fatalf("Recover(ok) = %v, want nil", err)
	}

	sentinel := errors.New("boom")
	if err := Recover(func() error { return sentinel }); !errors.Is(err, sentinel) {
		t.Fatalf("Recover(err) = %v, want %v", err, sentinel)
	}

	err := Recover(func() error {
		panic("unexpected failure")
	})
	var panicErr *PanicError
	if !errors.As(err, &panicErr) {
		t.Fatalf("Recover(panic) = %T (%v), want *PanicError", err, err)
	}
	if panicErr.Value != "unexpected failure" {
		t.Fatalf("PanicError.Value = %v, want %q", panicErr.Value, "unexpected failure")
	}
	if len(panicErr.Stack) == 0 || !strings.Contains(panicErr.Error(), "unexpected failure") {
		t.Fatalf("unexpected PanicError formatting/stack: %q", panicErr.Error())
	}
}

func TestContextCancel(t *testing.T) {
	var g run.Group
	var siblingCleaned atomic.Bool

	Context(&g, func(ctx context.Context) error {
		<-ctx.Done()
		siblingCleaned.Store(true)
		return nil
	})
	sentinel := errors.New("stop")
	Context(&g, func(context.Context) error {
		return sentinel
	})

	err := g.Run()
	if !errors.Is(err, sentinel) {
		t.Fatalf("g.Run() = %v, want %v", err, sentinel)
	}
	if !siblingCleaned.Load() {
		t.Fatal("expected sibling Context actor to observe cancellation and clean up")
	}
}

func TestContextPanicRecovery(t *testing.T) {
	var g run.Group
	var siblingCleaned atomic.Bool

	Context(&g, func(ctx context.Context) error {
		<-ctx.Done()
		siblingCleaned.Store(true)
		return nil
	})
	Context(&g, func(context.Context) error {
		panic("actor panic")
	})

	err := g.Run()
	var panicErr *PanicError
	if !errors.As(err, &panicErr) {
		t.Fatalf("g.Run() = %T (%v), want *PanicError", err, err)
	}
	if panicErr.Value != "actor panic" {
		t.Fatalf("PanicError.Value = %v, want %q", panicErr.Value, "actor panic")
	}
	if !siblingCleaned.Load() {
		t.Fatal("expected sibling actor to receive ctx.Done() and clean up after panic")
	}
}

func TestShutdown(t *testing.T) {
	if err := Shutdown(time.Second, func(ctx context.Context) error {
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("expected deadline on shutdown context")
		}
		return nil
	}); err != nil {
		t.Fatalf("Shutdown(ok) = %v, want nil", err)
	}

	err := Shutdown(15*time.Millisecond, func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown(timeout) = %v, want context.DeadlineExceeded", err)
	}

	err = Shutdown(time.Second, func(context.Context) error {
		panic("shutdown panic")
	})
	var panicErr *PanicError
	if !errors.As(err, &panicErr) {
		t.Fatalf("Shutdown(panic) = %T (%v), want *PanicError", err, err)
	}
}

func TestHTTPServerActors(t *testing.T) {
	t.Run("nil checks", func(t *testing.T) {
		exec1, int1 := HTTPServer(nil, time.Second)
		int1(nil)
		if err := exec1(); err == nil {
			t.Fatal("expected error for nil http.Server")
		}

		exec2, int2 := HTTPServerListener(nil, nil, time.Second)
		int2(nil)
		if err := exec2(); err == nil {
			t.Fatal("expected error for nil http.Server")
		}

		exec3, int3 := HTTPServerListener(&http.Server{}, nil, time.Second)
		int3(nil)
		if err := exec3(); err == nil {
			t.Fatal("expected error for nil listener")
		}
	})

	t.Run("pre-interrupted listener closes cleanly", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		exec, interrupt := HTTPServerListener(&http.Server{}, ln, time.Second)
		interrupt(errors.New("pre-stop"))
		if err := exec(); err != nil {
			t.Fatalf("pre-interrupted execute() = %v, want nil", err)
		}
	})

	t.Run("listener serve and drain in-flight request", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}

		inFlight := make(chan struct{})
		release := make(chan struct{})
		mux := http.NewServeMux()
		mux.HandleFunc("GET /ping", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "pong")
		})
		mux.HandleFunc("GET /slow", func(w http.ResponseWriter, _ *http.Request) {
			close(inFlight)
			<-release
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "drained")
		})

		srv := &http.Server{Handler: mux, ReadHeaderTimeout: time.Second}
		exec, interrupt := HTTPServerListener(srv, ln, 2*time.Second)

		done := make(chan error, 1)
		go func() {
			done <- exec()
		}()

		client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
		defer client.CloseIdleConnections()

		resp, err := client.Get("http://" + ln.Addr().String() + "/ping")
		if err != nil {
			close(release)
			t.Fatalf("GET /ping: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			close(release)
			t.Fatalf("GET /ping status = %d, want 200", resp.StatusCode)
		}

		slowCode := make(chan int, 1)
		slowErr := make(chan error, 1)
		go func() {
			r, getErr := client.Get("http://" + ln.Addr().String() + "/slow")
			if getErr != nil {
				slowErr <- getErr
				return
			}
			_ = r.Body.Close()
			slowCode <- r.StatusCode
		}()

		<-inFlight
		start := time.Now()
		interrupt(errors.New("stop"))
		if elapsed := time.Since(start); elapsed >= 200*time.Millisecond {
			close(release)
			t.Fatalf("interrupt() blocked for %v; expected non-blocking", elapsed)
		}

		select {
		case err := <-done:
			close(release)
			t.Fatalf("execute() exited while request in flight: %v", err)
		case <-time.After(50 * time.Millisecond):
		}

		close(release)

		select {
		case err := <-slowErr:
			t.Fatalf("in-flight /slow failed: %v", err)
		case code := <-slowCode:
			if code != http.StatusOK {
				t.Fatalf("in-flight /slow status = %d, want 200", code)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for in-flight request")
		}

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("execute() = %v, want nil", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for server shutdown")
		}
	})

	t.Run("HTTPServer ListenAndServe with group", func(t *testing.T) {
		probeLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := probeLn.Addr().String()
		_ = probeLn.Close()

		srv := &http.Server{
			Addr:              addr,
			Handler:           http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }),
			ReadHeaderTimeout: time.Second,
		}
		var g run.Group
		g.Add(HTTPServer(srv, time.Second))
		Context(&g, func(ctx context.Context) error {
			client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
			defer client.CloseIdleConnections()

			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				resp, getErr := client.Get("http://" + addr)
				if getErr == nil {
					_ = resp.Body.Close()
					if resp.StatusCode == http.StatusOK {
						return nil
					}
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(15 * time.Millisecond):
				}
			}
			return errors.New("timed out hitting HTTPServer")
		})

		if err := g.Run(); err != nil {
			t.Fatalf("g.Run() = %v, want nil", err)
		}
	})
}

func TestEvery(t *testing.T) {
	t.Run("invalid options", func(t *testing.T) {
		if err := Every(context.Background(), EveryOptions{Interval: 0}, func(context.Context) error { return nil }); err == nil {
			t.Fatal("expected error for non-positive interval")
		}
		if err := Every(context.Background(), EveryOptions{Interval: time.Millisecond, Jitter: -time.Millisecond}, func(context.Context) error { return nil }); err == nil {
			t.Fatal("expected error for negative jitter")
		}
		if err := Every(context.Background(), EveryOptions{Interval: time.Millisecond}, nil); err == nil {
			t.Fatal("expected error for nil fn")
		}
	})

	t.Run("immediate ticks and cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var count atomic.Int32
		err := Every(ctx, EveryOptions{Interval: 10 * time.Millisecond, Jitter: 5 * time.Millisecond, Immediate: true}, func(context.Context) error {
			if count.Add(1) >= 3 {
				cancel()
			}
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Every() = %v, want context.Canceled", err)
		}
		if count.Load() != 3 {
			t.Fatalf("count = %d, want 3", count.Load())
		}
	})

	t.Run("delayed start waits interval", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		start := time.Now()
		var firstElapsed time.Duration
		err := Every(ctx, EveryOptions{Interval: 30 * time.Millisecond, Immediate: false}, func(context.Context) error {
			firstElapsed = time.Since(start)
			cancel()
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Every() = %v, want context.Canceled", err)
		}
		if firstElapsed < 20*time.Millisecond {
			t.Fatalf("first tick elapsed = %v, expected delay around 30ms", firstElapsed)
		}
	})

	t.Run("error and panic recovery", func(t *testing.T) {
		sentinel := errors.New("tick failed")
		err := Every(context.Background(), EveryOptions{Interval: 10 * time.Millisecond, Immediate: true}, func(context.Context) error {
			return sentinel
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("Every(err) = %v, want %v", err, sentinel)
		}

		err = Every(context.Background(), EveryOptions{Interval: 10 * time.Millisecond, Immediate: true}, func(context.Context) error {
			panic("tick boom")
		})
		var panicErr *PanicError
		if !errors.As(err, &panicErr) || panicErr.Value != "tick boom" {
			t.Fatalf("Every(panic) = %v, want *PanicError", err)
		}
	})
}

func TestSignalHandlerDrainDelay(t *testing.T) {
	sigCh := make(chan os.Signal, 1)
	var stopCalled atomic.Bool
	var onSignalCalled atomic.Bool
	var stopAt time.Time
	var onSignalAt time.Time
	var gotSig os.Signal

	const drainDelay = 60 * time.Millisecond
	execute, interrupt := signalHandler(
		context.Background(),
		sigCh,
		func() {
			if stopCalled.CompareAndSwap(false, true) {
				stopAt = time.Now()
			}
		},
		SignalOptions{
			DrainDelay: drainDelay,
			OnSignal: func(sig os.Signal) {
				onSignalAt = time.Now()
				gotSig = sig
				onSignalCalled.Store(true)
			},
		},
	)
	defer interrupt(nil)

	start := time.Now()
	errCh := make(chan error, 1)
	go func() {
		errCh <- execute()
	}()

	sigCh <- os.Interrupt
	err := <-errCh
	elapsed := time.Since(start)

	if !stopCalled.Load() {
		t.Fatal("expected stop() to be called")
	}
	if !onSignalCalled.Load() || gotSig != os.Interrupt {
		t.Fatalf("expected OnSignal(%v), got called=%t sig=%v", os.Interrupt, onSignalCalled.Load(), gotSig)
	}
	if stopAt.After(onSignalAt) {
		t.Fatalf("expected stop() (%v) to run before OnSignal (%v)", stopAt, onSignalAt)
	}
	if elapsed < drainDelay {
		t.Fatalf("elapsed %v < DrainDelay %v", elapsed, drainDelay)
	}
	if time.Since(stopAt) < drainDelay/2 {
		t.Fatalf("expected stop() to be invoked before DrainDelay elapsed")
	}
	if !errors.Is(err, run.ErrSignal) {
		t.Fatalf("execute() = %v, want errors.Is(run.ErrSignal)", err)
	}
	var sigErr *run.SignalError
	if !errors.As(err, &sigErr) || sigErr == nil || sigErr.Signal != os.Interrupt {
		t.Fatalf("expected *run.SignalError{Signal: os.Interrupt}, got %v", err)
	}
}

func TestSignalHandlerInterruptedDuringDrain(t *testing.T) {
	sigCh := make(chan os.Signal, 1)
	onSignalStarted := make(chan struct{})

	execute, interrupt := signalHandler(
		context.Background(),
		sigCh,
		func() {},
		SignalOptions{
			DrainDelay: 5 * time.Second,
			OnSignal: func(os.Signal) {
				close(onSignalStarted)
			},
		},
	)

	errCh := make(chan error, 1)
	go func() {
		errCh <- execute()
	}()

	sigCh <- os.Interrupt
	<-onSignalStarted

	start := time.Now()
	interrupt(errors.New("sibling boom"))

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("execute() = %v, want context.Canceled", err)
		}
		if elapsed := time.Since(start); elapsed >= time.Second {
			t.Fatalf("interrupted drain took too long: %v", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SignalHandler to abort drain on interrupt")
	}
}

func TestSignalHandlerInterruptedBeforeSignal(t *testing.T) {
	sigCh := make(chan os.Signal, 1)
	var onSignalCalled atomic.Bool

	execute, interrupt := signalHandler(
		context.Background(),
		sigCh,
		func() {},
		SignalOptions{
			DrainDelay: time.Second,
			OnSignal: func(os.Signal) {
				onSignalCalled.Store(true)
			},
		},
	)

	interrupt(errors.New("pre-canceled"))
	err := execute()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("execute() = %v, want context.Canceled", err)
	}
	if onSignalCalled.Load() {
		t.Fatal("OnSignal must not run when interrupted before receiving a signal")
	}
}
