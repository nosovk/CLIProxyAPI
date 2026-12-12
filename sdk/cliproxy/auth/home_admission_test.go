package auth

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type admissionDispatcher struct {
	calls        int
	stillCooling bool
}

func (*admissionDispatcher) HeartbeatOK() bool       { return true }
func (*admissionDispatcher) AbortAmbiguousDispatch() {}
func (d *admissionDispatcher) RPopAuth(context.Context, string, string, http.Header, int) ([]byte, error) {
	d.calls++
	if d.calls == 1 || d.stillCooling {
		return []byte(`{"error":{"type":"model_cooldown","message":"cooling","retryable":true,"retry_after_ms":53025,"request_retry":4}}`), nil
	}
	return []byte(`{"auth":{"id":"ready","provider":"home-retry-contract","status":"active"}}`), nil
}

func TestHomeAdmissionRedispatch(t *testing.T) {
	t.Setenv("HOME_ADMISSION_QUEUE_MODEL", "sol")
	for _, stream := range []bool{false, true} {
		for _, stillCooling := range []bool{false, true} {
			m := NewManager(nil, nil, nil)
			m.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
			m.SetRetryConfig(4, 10*time.Second, 0)
			start := time.Now()
			clock := newFakeContinuityClock(start)
			m.SetContinuityClockForTest(clock)
			d := &admissionDispatcher{stillCooling: stillCooling}
			m.PublishHomeDispatch(d, executionregistry.New(), 1)
			e := &retryContractHomeExecutor{}
			m.RegisterExecutor(e)
			req := cliproxyexecutor.Request{Model: "sol"}
			var err error
			if stream {
				var result *cliproxyexecutor.StreamResult
				result, err = m.ExecuteStream(context.Background(), []string{"home"}, req, cliproxyexecutor.Options{Stream: true})
				if result != nil {
					for range result.Chunks {
					}
				}
			} else {
				_, err = m.Execute(context.Background(), []string{"home"}, req, cliproxyexecutor.Options{})
			}
			elapsed := clock.Now().Sub(start)
			if d.calls != 2 || elapsed < 53025*time.Millisecond || elapsed > time.Minute || len(m.homeAdmissionSlots) != 0 {
				t.Fatalf("stream=%v dispatches=%d elapsed=%v err=%v", stream, d.calls, elapsed, err)
			}
			if stillCooling {
				if statusCodeFromError(err) != 429 || SafeResponseHeaders(err).Get("Retry-After") != "54" || len(e.Calls()) != 0 {
					t.Fatalf("expected 429 without execution: %v %v", err, e.Calls())
				}
			} else if err != nil || len(e.Calls()) != 1 {
				t.Fatalf("expected exactly one execution: %v %v", err, e.Calls())
			}
		}
	}
}

func TestHomeAdmissionLimits(t *testing.T) {
	t.Setenv("HOME_ADMISSION_QUEUE_MODEL", "sol")
	m := NewManager(nil, nil, nil)
	m.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
	clock := newFakeContinuityClock(time.Now())
	m.SetContinuityClockForTest(clock)
	wait := func(ctx context.Context, model string, delay time.Duration, limit int) error {
		t.Helper()
		cooldown := &homeDispatchRetryAfterError{retryAfter: delay, cause: &Error{Code: "model_cooldown", HTTPStatus: 429}, hasRequestRetry: true, requestRetry: limit}
		queued, err := m.waitHomeAdmission(ctx, &continuitySession{}, model, cliproxyexecutor.Options{}, cooldown, 0, 4, 10*time.Second)
		if queued || len(m.homeAdmissionSlots) != 0 {
			t.Fatal("unexpected admission or leaked slot")
		}
		return err
	}
	ctx := context.Background()
	wait(ctx, "other", time.Minute, 4)
	wait(ctx, "sol", time.Minute+time.Millisecond, 4)
	wait(ctx, "sol", time.Minute, 0)
	wait(ctx, "sol", time.Second, 4)
	short, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if statusCodeFromError(wait(short, "sol", time.Minute, 4)) != 429 {
		t.Fatal("deadline should preserve 429")
	}
	canceled, stop := context.WithCancel(ctx)
	stop()
	if !errors.Is(wait(canceled, "sol", time.Minute, 4), context.Canceled) {
		t.Fatal("cancellation lost")
	}
}

func TestHomeAdmissionConcurrentCancellation(t *testing.T) {
	t.Setenv("HOME_ADMISSION_QUEUE_MODEL", "sol")
	synctest.Test(t, func(t *testing.T) {
		m := NewManager(nil, nil, nil)
		m.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		wait := func() error {
			cooldown := &homeDispatchRetryAfterError{retryAfter: time.Minute, cause: &Error{Code: "model_cooldown", HTTPStatus: 429}}
			_, err := m.waitHomeAdmission(ctx, &continuitySession{}, "sol", cliproxyexecutor.Options{}, cooldown, 0, 4, 10*time.Second)
			return err
		}
		done := make(chan error, 8)
		for range 8 {
			go func() { done <- wait() }()
		}
		synctest.Wait()
		if len(m.homeAdmissionSlots) != 8 || statusCodeFromError(wait()) != 429 {
			t.Fatal("ninth request must return 429 immediately")
		}
		cancel()
		for range 8 {
			if !errors.Is(<-done, context.Canceled) {
				t.Fatal("wait survived cancellation")
			}
		}
		if len(m.homeAdmissionSlots) != 0 {
			t.Fatal("cancellation leaked admission slots")
		}
	})
}
