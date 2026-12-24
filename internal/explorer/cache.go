package explorer

import (
	"context"
	"errors"
	"sync"
	"time"
)

// shared is one answer built for every visitor: whoever comes while it is fresh gets it as it is,
// and whoever comes while it is being built waits for that build instead of starting another. The
// explorer is public and the node behind it is not, so what one page can cost the node must not
// depend on how many people open it.
type shared[T any] struct {
	mu     sync.Mutex
	val    T
	err    error
	until  time.Time     // the answer is fresh until then; zero = there is none
	flight chan struct{} // closed when the build in progress ends; nil = none
}

// failedFor is how long a failure is answered as it is: long enough that a node that does not
// answer is not asked again by every visitor in turn, short enough that nobody notices.
const failedFor = 2 * time.Second

var errBuild = errors.New("the answer could not be built")

// get returns the shared answer, building it when there is no fresh one. The build runs under its
// own deadline and not the visitor's: one who leaves does not take the answer away from the others
// waiting for it.
func (c *shared[T]) get(ctx context.Context, ttl, timeout time.Duration, build func(context.Context) (T, error)) (T, error) {
	c.mu.Lock()
	if time.Now().Before(c.until) {
		defer c.mu.Unlock()
		return c.val, c.err
	}
	if done := c.flight; done != nil {
		c.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			var none T
			return none, ctx.Err()
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.val, c.err
	}
	done := make(chan struct{})
	c.flight = done
	c.mu.Unlock()

	var val T
	err := errBuild
	// Deferred, so that a build that panics (net/http recovers it) does not leave the others waiting.
	defer func() {
		c.mu.Lock()
		if err != nil {
			ttl = failedFor
		}
		c.val, c.err, c.until, c.flight = val, err, time.Now().Add(ttl), nil
		c.mu.Unlock()
		close(done)
	}()
	bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	val, err = build(bctx)
	return val, err
}

// keep remembers values that never change, by key, and forgets them all when there are too many.
type keep struct {
	mu sync.Mutex
	m  map[string]int64
}

const keepMax = 4096

func (k *keep) get(key string) (int64, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	v, ok := k.m[key]
	return v, ok
}

func (k *keep) put(key string, v int64) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.m == nil || len(k.m) >= keepMax {
		k.m = map[string]int64{}
	}
	k.m[key] = v
}
