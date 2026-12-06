package rtc

import (
	"context"
	"sync"
	"time"
)

// Pacer sends samples at the pace they are to be played, so that a program
// can hand over speech as fast as it is synthesised. Safe for concurrent use.
//
// It sends from a goroutine of its own that runs only while something is
// queued, so a pacer left behind (its room closed, Close never called) holds
// no goroutine once what it held has been sent; when the room has ended the
// first failed write closes the pacer and drops the rest.
type Pacer struct {
	track  *LocalTrack
	buffer time.Duration

	mu      sync.Mutex
	queue   []pacedSample
	queued  time.Duration
	playing bool // the last sample taken is still being played
	running bool // the sending goroutine is running
	closed  bool
	err     error

	changed chan struct{} // closed and replaced whenever the queue shrinks

	due time.Time // when the last sample sent ends; only the sending goroutine uses it
}

type pacedSample struct {
	data     []byte
	duration time.Duration
}

// A pacer that is further behind than this starts over instead of catching up
// with a burst.
const maxCatchUp = 100 * time.Millisecond

// NewPacer returns a pacer for track that holds at most buffer of media;
// Push waits while it is full. Zero means 10 seconds. Close it when done.
func NewPacer(track *LocalTrack, buffer time.Duration) *Pacer {
	if buffer <= 0 {
		buffer = 10 * time.Second
	}
	return &Pacer{track: track, buffer: buffer, changed: make(chan struct{})}
}

// Push queues a sample. It waits while the buffer is full. data must not be
// changed afterwards. Nothing is queued once ctx is done: to stop talking,
// cancel it and then call Clear.
func (p *Pacer) Push(ctx context.Context, data []byte, duration time.Duration) error {
	if len(data) == 0 || duration <= 0 {
		return errf(CodeInvalidRequest, "a sample needs data and a duration")
	}
	for {
		p.mu.Lock()
		// Under the lock: once ctx is cancelled and Clear has returned, nothing
		// can be added to the queue any more.
		if err := ctx.Err(); err != nil {
			p.mu.Unlock()
			return err
		}
		if p.closed {
			err := p.err
			p.mu.Unlock()
			if err == nil {
				err = errf(CodeNotConnected, "the pacer is closed")
			}
			return err
		}
		if p.queued == 0 || p.queued+duration <= p.buffer {
			p.queue = append(p.queue, pacedSample{data, duration})
			p.queued += duration
			if !p.running {
				p.running = true
				go p.run()
			}
			p.mu.Unlock()
			return nil
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

// Clear drops everything that has not been sent yet, for example because the
// user has started to talk over the agent.
func (p *Pacer) Clear() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.queue, p.queued = nil, 0
	p.notify()
}

// Queued is how much media waits to be sent.
func (p *Pacer) Queued() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.queued
}

// Drain waits until everything has been played or cleared.
func (p *Pacer) Drain(ctx context.Context) error {
	for {
		p.mu.Lock()
		if p.closed || (len(p.queue) == 0 && !p.playing) {
			err := p.err
			p.mu.Unlock()
			return err
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

// Close stops the pacer and drops what it holds. The track stays published.
func (p *Pacer) Close() {
	p.stop(nil)
}

func (p *Pacer) stop(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	p.closed, p.err = true, err
	p.queue, p.queued, p.playing = nil, 0, false
	p.notify()
}

func (p *Pacer) notify() {
	close(p.changed)
	p.changed = make(chan struct{})
}

// run sends what is queued and returns when the queue is empty.
func (p *Pacer) run() {
	for {
		p.mu.Lock()
		if p.closed {
			p.running = false
			p.mu.Unlock()
			return
		}
		if len(p.queue) == 0 {
			if p.playing {
				p.playing = false
				p.notify()
			}
			p.running = false
			p.mu.Unlock()
			return
		}
		s := p.queue[0]
		p.queue = p.queue[1:]
		p.queued -= s.duration
		p.playing = true
		p.notify()
		p.mu.Unlock()

		if now := time.Now(); p.due.Before(now.Add(-maxCatchUp)) {
			p.due = now
		}
		if err := p.track.WriteSample(s.data, s.duration); err != nil {
			p.stop(err)
			p.mu.Lock()
			p.running = false
			p.mu.Unlock()
			return
		}
		p.due = p.due.Add(s.duration)
		time.Sleep(time.Until(p.due))
	}
}
