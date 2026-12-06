package rtc

import (
	"bytes"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
)

// queue delivers values in order on one goroutine. It has no bound: what goes
// through it is limited by what happens in a room.
type queue[T any] struct {
	mu     sync.Mutex
	items  []T
	wake   chan struct{}
	closed bool

	done chan struct{} // closed when everything has been delivered after close
	gid  atomic.Uint64 // the delivering goroutine
}

func newQueue[T any](deliver func(T)) *queue[T] {
	q := &queue[T]{wake: make(chan struct{}, 1), done: make(chan struct{})}
	ready := make(chan struct{})
	go func() {
		defer close(q.done)
		q.gid.Store(goroutineID())
		close(ready)
		for range q.wake {
			for {
				q.mu.Lock()
				if len(q.items) == 0 {
					done := q.closed
					q.items = nil
					q.mu.Unlock()
					if done {
						return
					}
					break
				}
				v := q.items[0]
				q.items = q.items[1:]
				q.mu.Unlock()
				deliver(v)
			}
		}
	}()
	<-ready
	return q
}

// delivering reports whether the caller is the goroutine that delivers, that
// is, runs inside deliver.
func (q *queue[T]) delivering() bool { return q.gid.Load() == goroutineID() }

// goroutineID is the id of the calling goroutine (from its stack header,
// "goroutine 42 [running]:"), 0 if it cannot be read.
func goroutineID() uint64 {
	var buf [64]byte
	b := buf[:runtime.Stack(buf[:], false)]
	b = bytes.TrimPrefix(b, []byte("goroutine "))
	if i := bytes.IndexByte(b, ' '); i > 0 {
		b = b[:i]
	}
	id, err := strconv.ParseUint(string(b), 10, 64)
	if err != nil {
		return 0
	}
	return id
}

func (q *queue[T]) push(v T) {
	q.mu.Lock()
	if !q.closed {
		q.items = append(q.items, v)
	}
	q.mu.Unlock()
	signal(q.wake)
}

// close lets the goroutine end once everything has been delivered.
func (q *queue[T]) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	signal(q.wake)
}

// signal wakes whoever waits on a channel of capacity one.
func signal(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}
