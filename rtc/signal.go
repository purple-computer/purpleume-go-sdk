package rtc

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const (
	dialTimeout  = 10 * time.Second
	joinTimeout  = 15 * time.Second
	writeTimeout = 10 * time.Second
	maxFrame     = 4 << 20
)

// signalConn is one signaling WebSocket.
type signalConn struct {
	ws     *websocket.Conn
	url    string
	sendMu sync.Mutex // ids go out in order
	nextID int64
	// in delivers the server's messages; it is closed when the connection
	// has ended, and closed says how.
	in     chan *wireMessage
	closed closeInfo
	quit   chan struct{}
	once   sync.Once
	// lastSeen is when something last arrived, in Unix nanoseconds.
	lastSeen atomic.Int64
}

type joinError struct {
	info closeInfo
	err  *Error
}

func (e *joinError) Error() string { return e.err.Error() }

// unavailable: this server cannot be used now, another one may.
func (e *joinError) unavailable() bool {
	return e.info.code == closeAbnormal || e.info.code == 4503 || (e.info.code >= 1001 && e.info.code <= 1014)
}

type resumeRef struct {
	ParticipantSID string `json:"participantSid"`
	ResumeToken    string `json:"resumeToken"`
}

// dialAndJoin opens a connection and joins with token. Except for the
// context's, errors are *joinError.
func (r *Room) dialAndJoin(ctx context.Context, url, token string, resume *resumeRef) (*signalConn, *wireMessage, error) {
	dctx, cancel := context.WithTimeout(ctx, dialTimeout)
	ws, resp, err := websocket.Dial(dctx, url, &websocket.DialOptions{HTTPClient: r.opts.HTTPClient})
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		info, e := dialFailure(url, resp, err)
		return nil, nil, &joinError{info, e}
	}
	ws.SetReadLimit(maxFrame)
	c := &signalConn{ws: ws, url: url, in: make(chan *wireMessage, 256), quit: make(chan struct{})}
	c.lastSeen.Store(time.Now().UnixNano())
	join := map[string]any{
		"type": "join", "token": token,
		"client": map[string]any{"sdk": "go", "version": Version, "platform": platform},
	}
	if resume != nil {
		join["resume"] = resume
	}
	c.send(join)
	go c.readLoop()
	timeout := time.NewTimer(joinTimeout)
	defer timeout.Stop()
	select {
	case <-ctx.Done():
		c.leave()
		return nil, nil, ctx.Err()
	case <-timeout.C:
		c.close()
		return nil, nil, &joinError{closeInfo{code: closeAbnormal}, errf(CodeTimeout, "the server did not answer in time")}
	case m, ok := <-c.in:
		if ok && m.Type == "joined" {
			return c, m, nil
		}
		// The close code is authoritative; it follows the error at once.
		select {
		case <-c.drained():
		case <-timeout.C:
		}
		c.close()
		for range c.in { // the read loop has ended when in is closed
		}
		return nil, nil, &joinError{c.closed, c.closed.error("the server refused the connection")}
	}
}

// drained is closed once the server has closed the connection.
func (c *signalConn) drained() <-chan struct{} {
	done := make(chan struct{})
	go func() {
		for range c.in {
		}
		close(done)
	}()
	return done
}

func (c *signalConn) readLoop() {
	defer close(c.in)
	var fatal, kicked *wireMessage
	for {
		typ, data, err := c.ws.Read(context.Background())
		if err != nil {
			c.closed = closeInfoOf(err)
			c.closed.fatal, c.closed.kicked = fatal, kicked
			c.closed.settle()
			_ = c.ws.CloseNow()
			return
		}
		c.lastSeen.Store(time.Now().UnixNano())
		if typ != websocket.MessageText {
			continue
		}
		m := parseMessage(data)
		if m == nil || m.Type == "pong" {
			continue
		}
		if m.Type == "error" && m.Fatal {
			fatal = m
		}
		if m.Type == "kicked" {
			kicked = m
		}
		select {
		case c.in <- m:
		case <-c.quit:
		}
	}
}

// send writes a message and returns the id it was given. A failed write ends
// the connection, which the read loop reports.
func (c *signalConn) send(m map[string]any) int64 {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	c.nextID++
	id := c.nextID
	m["id"] = id
	data, err := json.Marshal(m)
	if err != nil {
		return id
	}
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	_ = c.ws.Write(ctx, websocket.MessageText, data)
	return id
}

// silentFor is how long nothing has arrived.
func (c *signalConn) silentFor() time.Duration {
	return time.Since(time.Unix(0, c.lastSeen.Load()))
}

// close lets go of the connection; the session can still be resumed.
func (c *signalConn) close() {
	c.once.Do(func() {
		close(c.quit)
		_ = c.ws.CloseNow()
	})
}

// leave ends the session.
func (c *signalConn) leave() {
	c.once.Do(func() {
		c.send(map[string]any{"type": "leave"})
		close(c.quit)
		// Waits for the server's close, so that the leave is known to have
		// arrived, but not for long.
		_ = c.ws.Close(websocket.StatusNormalClosure, "")
	})
}
