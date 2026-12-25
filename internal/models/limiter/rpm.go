package limiter

import (
	"context"
	"sync"
	"time"
)

// rpmEntry spaces outbound requests for one model. next is the earliest time
// the next request may leave; each caller reserves the following slot so
// concurrent callers queue without ever bursting past the configured RPM.
type rpmEntry struct {
	mu   sync.Mutex
	rpm  int
	next time.Time
}

var rpmLimiters sync.Map // model ID -> *rpmEntry

// WaitRPM blocks until one outbound request for key fits the configured
// requests-per-minute budget, or ctx is done. A non-positive rpm disables the
// limiter. Slots are spaced by 60s/rpm so the long-run request rate never
// exceeds the provider limit.
func WaitRPM(ctx context.Context, key string, rpm int) error {
	if rpm <= 0 || key == "" {
		return nil
	}
	entryAny, _ := rpmLimiters.LoadOrStore(key, &rpmEntry{})
	entry := entryAny.(*rpmEntry)

	entry.mu.Lock()
	now := time.Now()
	if entry.rpm != rpm {
		entry.rpm = rpm
		entry.next = now
	}
	slot := now
	if entry.next.After(slot) {
		slot = entry.next
	}
	entry.next = slot.Add(time.Minute / time.Duration(rpm))
	entry.mu.Unlock()

	wait := time.Until(slot)
	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
