package modem

import (
	"log"
	"sync"
	"time"
)

// rxDropWarnInterval is the least time between warnings about dropped samples.
const rxDropWarnInterval = 10 * time.Second

// rxQueue carries samples from the goroutine that receives them to the one
// that runs a receive chain over them. The reader takes everything waiting in
// one go, so the cost of the handover doesn't depend on the number of samples.
// It is for one writer and one reader.
type rxQueue[T any] struct {
	name  string // for warnings
	rate  int    // samples per second, for warnings
	limit int    // most samples to hold

	mu      sync.Mutex
	changed *sync.Cond // samples were added or taken, or the queue closed
	waiting []T
	closed  bool
	reading bool // the reader has started

	dropped  int // samples dropped since the last warning
	lastWarn time.Time
}

// newRXQueue returns a queue that holds up to length of signal at rate samples
// per second.
func newRXQueue[T any](name string, rate int, length time.Duration) *rxQueue[T] {
	limit := max(1, int(int64(rate)*int64(length)/int64(time.Second)))
	q := &rxQueue[T]{name: name, rate: rate, limit: limit}
	q.changed = sync.NewCond(&q.mu)
	return q
}

// put adds a copy of samples to the queue, waiting for room as needed.
func (q *rxQueue[T]) put(samples []T) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(samples) > 0 {
		for len(q.waiting) >= q.limit {
			q.changed.Wait()
		}
		n := min(len(samples), q.limit-len(q.waiting))
		q.waiting = append(q.waiting, samples[:n]...)
		samples = samples[n:]
		q.changed.Broadcast()
	}
}

// offer adds a copy of samples to the queue, or drops them all if there isn't
// room. It never waits for the reader, so a receive chain that can't keep up
// doesn't hold up the hardware. Drops are logged, except those before the
// reader has started.
func (q *rxQueue[T]) offer(samples []T) {
	q.mu.Lock()
	if len(q.waiting)+len(samples) <= q.limit {
		q.waiting = append(q.waiting, samples...)
		q.changed.Broadcast()
	} else if q.reading {
		q.dropped += len(samples)
	}
	dropped := 0
	if q.dropped > 0 && time.Since(q.lastWarn) >= rxDropWarnInterval {
		dropped = q.dropped
		q.dropped, q.lastWarn = 0, time.Now()
	}
	q.mu.Unlock()
	if dropped > 0 {
		log.Printf("[WARN] %s receiver can't keep up: dropped %v of signal",
			q.name, time.Duration(dropped)*time.Second/time.Duration(q.rate))
	}
}

// close marks the end of the samples. Nothing may be added after it.
func (q *rxQueue[T]) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	q.changed.Broadcast()
}

// run passes samples to process as they arrive, until the queue is closed and
// empty. process must not keep the slice.
func (q *rxQueue[T]) run(process func([]T)) {
	var block []T
	for {
		q.mu.Lock()
		q.reading = true
		for len(q.waiting) == 0 && !q.closed {
			q.changed.Wait()
		}
		block, q.waiting = q.waiting, block[:0]
		q.changed.Broadcast()
		q.mu.Unlock()
		if len(block) == 0 {
			return
		}
		process(block)
	}
}
