package retriever

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/models/api"
	"github.com/Tencent/WeKnora/internal/models/embedding"
)

func TestEmbeddingRateLimitWait(t *testing.T) {
	tests := []struct {
		name  string
		err   error
		delay time.Duration
		want  time.Duration
		ok    bool
	}{
		{
			name:  "rate limit without Retry-After waits the local rate-limit delay",
			err:   &api.HTTPError{StatusCode: http.StatusTooManyRequests},
			delay: 5 * time.Second,
			want:  5 * time.Second,
			ok:    true,
		},
		{
			name: "longer Retry-After wins",
			err: &api.HTTPError{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"Retry-After": {"12"}},
			},
			delay: 5 * time.Second,
			want:  12 * time.Second,
			ok:    true,
		},
		{
			name: "shorter Retry-After does not shorten the local floor",
			err: &api.HTTPError{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"Retry-After": {"2"}},
			},
			delay: 5 * time.Second,
			want:  5 * time.Second,
			ok:    true,
		},
		{
			name:  "wrapped rate limit is recognised",
			err:   fmt.Errorf("batch: %w", &api.HTTPError{StatusCode: http.StatusTooManyRequests}),
			delay: 3 * time.Second,
			want:  3 * time.Second,
			ok:    true,
		},
		{
			name:  "non-rate-limit failure is not a rate-limit wait",
			err:   &api.HTTPError{StatusCode: http.StatusInternalServerError},
			delay: 5 * time.Second,
			ok:    false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := embeddingRateLimitWait(tc.err, tc.delay)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("got (%v, %v), want (%v, %v)", got, ok, tc.want, tc.ok)
			}
		})
	}
}

type flaky429Embedder struct {
	embedding.Embedder
	calls int
	fail  int
}

func (e *flaky429Embedder) BatchEmbedWithPool(
	_ context.Context, _ embedding.Embedder, texts []string,
) ([][]float32, error) {
	e.calls++
	if e.calls <= e.fail {
		return nil, &api.HTTPError{StatusCode: http.StatusTooManyRequests}
	}
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = []float32{1}
	}
	return out, nil
}

func TestBatchEmbedWithBackoffRetriesRateLimitLongerThanTransient(t *testing.T) {
	oldBase, oldMax := embedRateLimitRetryBaseDelay, embedRateLimitRetryMaxDelay
	embedRateLimitRetryBaseDelay = 60 * time.Millisecond
	embedRateLimitRetryMaxDelay = 60 * time.Millisecond
	t.Cleanup(func() {
		embedRateLimitRetryBaseDelay, embedRateLimitRetryMaxDelay = oldBase, oldMax
	})

	model := &flaky429Embedder{fail: 1}
	start := time.Now()
	got, err := batchEmbedWithBackoff(context.Background(), model, []string{"a"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || model.calls != 2 {
		t.Fatalf("got %d vectors after %d calls, want 1 after 2", len(got), model.calls)
	}
	if elapsed := time.Since(start); elapsed < 50*time.Millisecond {
		t.Fatalf("rate-limited retry returned after %v, want >= 50ms", elapsed)
	}
}

func TestBatchEmbedWithBackoffStopsOnCancelDuringRateLimitWait(t *testing.T) {
	oldBase, oldMax := embedRateLimitRetryBaseDelay, embedRateLimitRetryMaxDelay
	embedRateLimitRetryBaseDelay = 5 * time.Second
	embedRateLimitRetryMaxDelay = 5 * time.Second
	t.Cleanup(func() {
		embedRateLimitRetryBaseDelay, embedRateLimitRetryMaxDelay = oldBase, oldMax
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := batchEmbedWithBackoff(ctx, &flaky429Embedder{fail: 1}, []string{"a"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want deadline exceeded", err)
	}
}
