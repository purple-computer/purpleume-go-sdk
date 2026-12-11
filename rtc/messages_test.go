package rtc

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// dataServer is a message server that answers the hello of its first socket
// with ready only when told to (later sockets never get ready), acks every
// message, and closes the socket when told to.
type dataServer struct {
	ready   chan struct{} // closed: send ready
	drop    chan struct{} // closed: close the socket after ready
	sockets atomic.Int32
}

func newDataServer(t *testing.T) (*dataServer, string) {
	t.Helper()
	d := &dataServer{ready: make(chan struct{}), drop: make(chan struct{})}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ws, err := websocket.Accept(w, req, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		ctx := req.Context()
		if _, _, err := ws.Read(ctx); err != nil { // hello
			return
		}
		if d.sockets.Add(1) > 1 {
			<-ctx.Done()
			return
		}
		select {
		case <-d.ready:
		case <-ctx.Done():
			return
		}
		if ws.Write(ctx, websocket.MessageText, []byte(`{"type":"ready","pingIntervalMs":25000}`)) != nil {
			return
		}
		go func() {
			select {
			case <-d.drop:
				_ = ws.Close(websocket.StatusInternalError, "gone")
			case <-ctx.Done():
			}
		}()
		for {
			_, data, err := ws.Read(ctx)
			if err != nil {
				return
			}
			var m struct {
				Type string `json:"type"`
				ID   int64  `json:"id"`
			}
			if json.Unmarshal(data, &m) == nil && m.Type == "message" {
				ack, _ := json.Marshal(map[string]any{"type": "ack", "replyTo": m.ID, "recipients": 2})
				_ = ws.Write(ctx, websocket.MessageText, ack)
			}
		}
	}))
	t.Cleanup(srv.Close)
	return d, "ws" + strings.TrimPrefix(srv.URL, "http") + "/rtc?v=1"
}

// joinedRoom: a room whose call has just joined with a data offer.
func joinedRoom(t *testing.T, signaling string) *Room {
	t.Helper()
	r := &Room{log: slog.New(slog.DiscardHandler)}
	r.events = newQueue(func(Event) {})
	t.Cleanup(r.events.close)
	r.msgs = newMessages(r)
	t.Cleanup(r.msgs.stop)
	r.msgs.update(signaling, "PA_1", &wireData{Ticket: "t"})
	return r
}

func shortenOpenWait(t *testing.T, d time.Duration) {
	t.Helper()
	old := openWait
	openWait = d
	t.Cleanup(func() { openWait = old })
}

type sendResult struct {
	sent SentMessage
	err  error
}

func sendAsync(ctx context.Context, r *Room) <-chan sendResult {
	c := make(chan sendResult, 1)
	go func() {
		sent, err := r.SendMessage(ctx, "hi", nil)
		c <- sendResult{sent, err}
	}()
	return c
}

func TestSendWaitsForFirstReady(t *testing.T) {
	d, url := newDataServer(t)
	r := joinedRoom(t, url)
	if st := r.MessagesState(); st != MessagesConnecting {
		t.Fatalf("state %s", st)
	}
	res := sendAsync(context.Background(), r)
	select {
	case got := <-res:
		t.Fatalf("returned before ready: %+v", got)
	case <-time.After(200 * time.Millisecond):
	}
	close(d.ready)
	select {
	case got := <-res:
		if got.err != nil || got.sent.Recipients != 2 {
			t.Fatalf("%+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("not sent after ready")
	}
}

func TestSendGivesUpWaitingForReady(t *testing.T) {
	shortenOpenWait(t, 150*time.Millisecond)
	_, url := newDataServer(t) // never ready
	r := joinedRoom(t, url)
	start := time.Now()
	_, err := r.SendMessage(context.Background(), "hi", nil)
	if !isCode(err, CodeNotConnected) {
		t.Fatalf("%v", err)
	}
	if took := time.Since(start); took < 150*time.Millisecond || took > 3*time.Second {
		t.Fatalf("took %s", took)
	}
}

func TestSendWaitingEnds(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(r *Room, cancel context.CancelFunc)
		want func(error) bool
	}{
		{"the call ends", func(r *Room, _ context.CancelFunc) { r.msgs.stop() }, func(err error) bool { return isCode(err, CodeNotConnected) }},
		{"the call is lost", func(r *Room, _ context.CancelFunc) { r.msgs.pause() }, func(err error) bool { return isCode(err, CodeNotConnected) }},
		{"the context is done", func(_ *Room, cancel context.CancelFunc) { cancel() }, func(err error) bool { return errors.Is(err, context.Canceled) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, url := newDataServer(t) // never ready
			r := joinedRoom(t, url)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			res := sendAsync(ctx, r)
			time.Sleep(100 * time.Millisecond)
			tc.end(r, cancel)
			select {
			case got := <-res:
				if !tc.want(got.err) {
					t.Fatalf("%+v", got)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("still waiting")
			}
		})
	}
}

func TestSendFailsAtOnceAfterBreak(t *testing.T) {
	d, url := newDataServer(t)
	r := joinedRoom(t, url)
	close(d.ready)
	waitState(t, r, MessagesOpen)
	close(d.drop) // the next socket is never ready
	waitState(t, r, MessagesConnecting)
	start := time.Now()
	_, err := r.SendMessage(context.Background(), "hi", nil)
	if !isCode(err, CodeNotConnected) || time.Since(start) > 100*time.Millisecond {
		t.Fatalf("%v after %s", err, time.Since(start))
	}
}

func waitState(t *testing.T, r *Room, want MessagesState) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); r.MessagesState() != want; {
		if time.Now().After(deadline) {
			t.Fatalf("state %s, want %s", r.MessagesState(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
