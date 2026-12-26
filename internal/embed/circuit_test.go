package embed

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestCircuitBreakerAllowOnFirstCall(t *testing.T) {
	cb := newCircuitBreaker(3, time.Minute)
	ok, _ := cb.allow()
	if !ok {
		t.Error("expected allow on fresh circuit breaker")
	}
}

func TestCircuitBreakerSuccessResets(t *testing.T) {
	cb := newCircuitBreaker(3, time.Minute)

	cb.recordFailure()
	cb.recordFailure()
	cb.recordSuccess() // resets to 0

	if ok, _ := cb.allow(); !ok {
		t.Error("expected allow after success resets failures")
	}
}

func TestCircuitBreakerBlocksAfterThreshold(t *testing.T) {
	cb := newCircuitBreaker(3, time.Minute)

	cb.recordFailure()
	cb.recordFailure()
	cb.recordFailure()

	if ok, _ := cb.allow(); ok {
		t.Error("expected block after 3 consecutive failures")
	}
}

func TestCircuitBreakerHalfOpenAfterCooldown(t *testing.T) {
	// Keep scheduler delays on busy runners from consuming the cooldown.
	synctest.Test(t, func(t *testing.T) {
		const cooldown = time.Millisecond
		cb := newCircuitBreaker(3, cooldown)
		for range 3 {
			cb.recordFailure()
		}
		if ok, remaining := cb.allow(); ok || remaining != cooldown {
			t.Fatalf("after trip: allow=%v, remaining=%v, want false and %v", ok, remaining, cooldown)
		}
		time.Sleep(cooldown - time.Nanosecond)
		if ok, remaining := cb.allow(); ok || remaining != time.Nanosecond {
			t.Fatalf("before expiry: allow=%v, remaining=%v, want false and 1ns", ok, remaining)
		}
		time.Sleep(time.Nanosecond)
		if ok, remaining := cb.allow(); !ok || remaining != 0 {
			t.Fatalf("at expiry: allow=%v, remaining=%v, want true and zero", ok, remaining)
		}
	})
}

func TestCircuitBreakerReopensAfterFailedProbe(t *testing.T) {
	cb := newCircuitBreaker(3, 50*time.Millisecond)

	// Trip the circuit.
	for i := 0; i < 3; i++ {
		cb.recordFailure()
	}

	// Wait for cooldown.
	time.Sleep(80 * time.Millisecond)

	// Half-open probe: allow succeeds.
	if ok, _ := cb.allow(); !ok {
		t.Fatal("expected half-open probe to be allowed")
	}
	// Probe fails -> circuit reopens.
	cb.recordFailure()

	// Should be blocked again (failures = 4 >= 3, openUntil reset).
	if ok, _ := cb.allow(); ok {
		t.Error("expected circuit to reopen after failed probe")
	}
}

func TestCircuitBreakerClosesAfterSuccessfulProbe(t *testing.T) {
	cb := newCircuitBreaker(3, 50*time.Millisecond)

	// Trip the circuit.
	for i := 0; i < 3; i++ {
		cb.recordFailure()
	}

	// Wait for cooldown.
	time.Sleep(80 * time.Millisecond)

	// Half-open probe succeeds.
	if ok, _ := cb.allow(); !ok {
		t.Fatal("expected half-open probe to be allowed")
	}
	cb.recordSuccess()

	// Circuit should be closed now — allow succeeds.
	if ok, _ := cb.allow(); !ok {
		t.Error("expected circuit to close after successful probe")
	}
}

func TestCircuitBreakerUnderThreshold(t *testing.T) {
	cb := newCircuitBreaker(3, time.Minute)

	cb.recordFailure()
	cb.recordFailure()

	// 2 failures < 3 threshold -> still allowed.
	if ok, _ := cb.allow(); !ok {
		t.Error("expected allow with 2 failures (under threshold)")
	}
}

func TestCircuitBreakerDefaultThreshold(t *testing.T) {
	cb := newCircuitBreaker(0, 0)
	if cb.threshold != defaultFailureThreshold {
		t.Errorf("threshold = %d, want %d", cb.threshold, defaultFailureThreshold)
	}
	if cb.cooldown != defaultCooldown {
		t.Errorf("cooldown = %v, want %v", cb.cooldown, defaultCooldown)
	}
}

// --- circuitEmbedder integration tests ---------------------------------------

// errEmbedder always fails on every method.
type errEmbedder struct{}

func (e *errEmbedder) ModelInfo(_ context.Context, model string) (*ModelInfo, error) {
	return nil, errors.New("always fails")
}
func (e *errEmbedder) Embed(_ context.Context, _ string, _ ...string) ([][]float32, error) {
	return nil, errors.New("always fails")
}
func (e *errEmbedder) EmbedSingle(_ context.Context, _, _ string) ([]float32, error) {
	return nil, errors.New("always fails")
}
func (e *errEmbedder) ListModels(_ context.Context) ([]string, error) {
	return nil, errors.New("always fails")
}

func TestCircuitEmbedderOpensOnFailure(t *testing.T) {
	// Use a short cooldown to avoid waiting too long if the test fails.
	ce := wrapWithCircuit("test", &errEmbedder{}, 2, time.Minute)

	// First call: fails, failure count = 1.
	_, err := ce.Embed(context.Background(), "m", "x")
	if err == nil {
		t.Fatal("expected error from errEmbedder")
	}

	// Second call: fails, failure count = 2 >= threshold -> circuit opens.
	_, err = ce.Embed(context.Background(), "m", "x")
	if err == nil {
		t.Fatal("expected error from errEmbedder")
	}

	// Third call: circuit breaker open.
	_, err = ce.Embed(context.Background(), "m", "x")
	if err == nil {
		t.Fatal("expected circuit breaker open error")
	}
	if !strings.Contains(err.Error(), "circuit breaker open") {
		t.Errorf("error = %q, want 'circuit breaker open'", err)
	}
}

// okEmbedder always succeeds.
type okEmbedder struct {
	name string
}

func (e *okEmbedder) ModelInfo(_ context.Context, model string) (*ModelInfo, error) {
	return &ModelInfo{Name: model, Dims: 3}, nil
}
func (e *okEmbedder) Embed(_ context.Context, _ string, inputs ...string) ([][]float32, error) {
	out := make([][]float32, len(inputs))
	for i := range inputs {
		out[i] = []float32{1}
	}
	return out, nil
}
func (e *okEmbedder) EmbedSingle(_ context.Context, _, _ string) ([]float32, error) {
	return []float32{1}, nil
}
func (e *okEmbedder) ListModels(_ context.Context) ([]string, error) {
	return []string{e.name + "-model"}, nil
}

func TestCircuitEmbedderClosesOnSuccess(t *testing.T) {
	ce := wrapWithCircuit("test", &okEmbedder{name: "good"}, 3, time.Minute)

	// Succeed multiple times — circuit stays closed.
	for i := 0; i < 5; i++ {
		vec, err := ce.EmbedSingle(context.Background(), "m", "hello")
		if err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
		if len(vec) != 1 || vec[0] != 1 {
			t.Fatalf("call %d: unexpected vector %v", i, vec)
		}
	}

	// ModelInfo and ListModels also work.
	info, err := ce.ModelInfo(context.Background(), "m")
	if err != nil || info.Dims != 3 {
		t.Fatalf("ModelInfo = %+v, err %v", info, err)
	}
	models, err := ce.ListModels(context.Background())
	if err != nil || len(models) != 1 {
		t.Fatalf("ListModels = %v, err %v", models, err)
	}
}

func TestCircuitEmbedderModelInfoRespectsBreaker(t *testing.T) {
	ce := wrapWithCircuit("test", &errEmbedder{}, 1, time.Minute)

	// First failure opens the circuit.
	_, err := ce.ModelInfo(context.Background(), "m")
	if err == nil || strings.Contains(err.Error(), "circuit breaker open") {
		t.Fatal("expected inner error, not circuit breaker")
	}

	// Circuit is open now.
	_, err = ce.ModelInfo(context.Background(), "m")
	if err == nil {
		t.Fatal("expected circuit breaker open error")
	}
	if !strings.Contains(err.Error(), "circuit breaker open") {
		t.Errorf("error = %q, want circuit breaker open", err)
	}
}

func TestCircuitEmbedderListModelsRespectsBreaker(t *testing.T) {
	ce := wrapWithCircuit("test", &errEmbedder{}, 1, time.Minute)

	_, err := ce.ListModels(context.Background())
	if err == nil || strings.Contains(err.Error(), "circuit breaker open") {
		t.Fatal("expected inner error, not circuit breaker")
	}

	_, err = ce.ListModels(context.Background())
	if err == nil {
		t.Fatal("expected circuit breaker open error")
	}
}

func TestCircuitEmbedderRecoversAfterCooldown(t *testing.T) {
	ce := wrapWithCircuit("test", &errEmbedder{}, 2, 30*time.Millisecond)

	// Trip the circuit.
	_, _ = ce.Embed(context.Background(), "m", "x")
	_, err := ce.Embed(context.Background(), "m", "x")
	if err == nil {
		t.Fatal("expected error")
	}

	// Circuit is open — should get circuit breaker error.
	_, err = ce.Embed(context.Background(), "m", "x")
	if !strings.Contains(err.Error(), "circuit breaker open") {
		t.Fatalf("expected circuit breaker open, got %v", err)
	}

	// Wait for cooldown then replace inner with a working embedder.
	time.Sleep(60 * time.Millisecond)

	// Replace inner so the probe succeeds.
	if cew, ok := ce.(*circuitEmbedder); ok {
		cew.inner = &okEmbedder{}
	}

	// Half-open probe should succeed now.
	vec, err := ce.EmbedSingle(context.Background(), "m", "hello")
	if err != nil {
		t.Fatalf("expected recovery after cooldown, got %v", err)
	}
	if len(vec) == 0 {
		t.Fatal("expected embedding vector")
	}
}

// unknownModelEmbedder returns UnknownModelError from ModelInfo (a
// deterministic catalog miss) while every other method succeeds.
type unknownModelEmbedder struct{ okEmbedder }

func (u *unknownModelEmbedder) ModelInfo(_ context.Context, model string) (*ModelInfo, error) {
	return nil, &UnknownModelError{Provider: "test", Model: model, Reason: "not in catalog"}
}

func TestCircuitEmbedderModelInfoUnknownModelIsNeutral(t *testing.T) {
	// Regression: repeated deterministic dims-catalog misses must NOT open the
	// breaker — they say nothing about provider health, and opening it would
	// degrade embedding for every other model/project on this provider.
	ce := wrapWithCircuit("test", &unknownModelEmbedder{}, 2, time.Minute)

	for i := 0; i < 10; i++ {
		_, err := ce.ModelInfo(context.Background(), "mystery-model")
		var ume *UnknownModelError
		if !errors.As(err, &ume) {
			t.Fatalf("call %d: err = %v, want UnknownModelError (breaker must stay closed)", i, err)
		}
	}

	// The breaker stayed closed: embeds still reach the provider.
	if _, err := ce.EmbedSingle(context.Background(), "m", "hello"); err != nil {
		t.Fatalf("EmbedSingle after unknown-model lookups: %v (breaker opened?)", err)
	}
}

// transientRetryEmbedder fails with a transient error N times before succeeding.
type transientRetryEmbedder struct {
	failuresRemaining int
	calls             int
}

func (tr *transientRetryEmbedder) Embed(_ context.Context, _ string, _ ...string) ([][]float32, error) {
	tr.calls++
	if tr.failuresRemaining > 0 {
		tr.failuresRemaining--
		return nil, errors.New("HTTP 429: Too Many Requests (rate limited)")
	}
	return [][]float32{{0.1, 0.2}}, nil
}

func (tr *transientRetryEmbedder) EmbedSingle(ctx context.Context, model, text string) ([]float32, error) {
	vecs, err := tr.Embed(ctx, model, text)
	if err != nil {
		return nil, err
	}
	return vecs[0], nil
}

func (tr *transientRetryEmbedder) ModelInfo(_ context.Context, _ string) (*ModelInfo, error) {
	return &ModelInfo{Dims: 2}, nil
}

func (tr *transientRetryEmbedder) ListModels(_ context.Context) ([]string, error) {
	return []string{"m"}, nil
}

func TestCircuitEmbedderExhaustedTransientTripsBreaker(t *testing.T) {
	inner := &transientRetryEmbedder{failuresRemaining: 10}
	ce := wrapWithCircuit("t", inner, 1, time.Minute)

	_, err := ce.Embed(context.Background(), "m", "x")
	if err == nil {
		t.Fatal("expected exhausted transient retries to fail")
	}
	if inner.calls != 1+len(quickRetryBackoffs) {
		t.Errorf("calls = %d, want %d (initial + backoffs)", inner.calls, 1+len(quickRetryBackoffs))
	}

	_, err = ce.Embed(context.Background(), "m", "x")
	if err == nil || !strings.Contains(err.Error(), "circuit breaker open") {
		t.Errorf("expected open circuit after exhausted retries, got %v", err)
	}
}

func TestCircuitEmbedderQuickRetryOnTransientSuccess(t *testing.T) {
	inner := &transientRetryEmbedder{failuresRemaining: 1}
	ce := wrapWithCircuit("transient-test", inner, 2, time.Minute)

	// EmbedSingle should retry internally on transient 429 and succeed on attempt 2.
	vec, err := ce.EmbedSingle(context.Background(), "m", "hello")
	if err != nil {
		t.Fatalf("expected retry success, got %v", err)
	}
	if len(vec) != 2 {
		t.Fatalf("expected 2 dims vector, got %v", vec)
	}
	if inner.calls != 2 {
		t.Errorf("expected 2 calls, got %d", inner.calls)
	}

	// Circuit should still be closed.
	ceImpl := ce.(*circuitEmbedder)
	if ceImpl.cb.failures != 0 {
		t.Errorf("expected 0 failures on circuit, got %d", ceImpl.cb.failures)
	}
}

func TestCircuitEmbedderContextCancelDoesNotTripBreaker(t *testing.T) {
	ce := wrapWithCircuit("cancel-test", &errEmbedder{}, 2, time.Minute)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately

	for i := 0; i < 5; i++ {
		_, err := ce.EmbedSingle(ctx, "m", "hello")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	}

	// Breaker should not have counted context cancellations as provider failures.
	ceImpl := ce.(*circuitEmbedder)
	if ceImpl.cb.failures != 0 {
		t.Errorf("expected 0 failures from context cancellations, got %d", ceImpl.cb.failures)
	}
}

func TestIsTransient(t *testing.T) {
	tests := []struct {
		err  error
		want bool
	}{
		{nil, false},
		{context.Canceled, false},
		{errors.New("i/o timeout"), true},
		{errors.New("connection refused"), true},
		{errors.New("HTTP 429 Too Many Requests"), true},
		{errors.New("503 Service Unavailable"), true},
		{errors.New("502 Bad Gateway"), true},
		{errors.New("504 Gateway Timeout"), true},
		{errors.New("temporarily unavailable"), true},
		{errors.New("401 Unauthorized"), false},
		{errors.New("400 Bad Request"), false},
		{errors.New("model not found"), false},
	}

	for _, tt := range tests {
		got := isTransient(tt.err)
		if got != tt.want {
			t.Errorf("isTransient(%v) = %v, want %v", tt.err, got, tt.want)
		}
	}
}
