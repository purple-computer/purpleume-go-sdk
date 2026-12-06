package rtc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/pion/webrtc/v4"
)

// fakeSFU accepts every join (with one other participant who has an audio
// track, so that there is something to subscribe to) and answers offers the
// way the test asks: with an answer that cannot be applied, or with one of a
// peer that is gone at once, so the media never connects.
type fakeSFU struct {
	srv       *httptest.Server
	joins     atomic.Int32
	badAnswer bool
}

func newFakeSFU(t *testing.T, badAnswer bool) *fakeSFU {
	f := &fakeSFU{badAnswer: badAnswer}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ws, err := websocket.Accept(w, req, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		ctx := req.Context()
		for {
			_, data, err := ws.Read(ctx)
			if err != nil {
				return
			}
			var m struct {
				Type string `json:"type"`
				ID   int64  `json:"id"`
				SDP  string `json:"sdp"`
			}
			if json.Unmarshal(data, &m) != nil {
				return
			}
			var reply map[string]any
			switch m.Type {
			case "join":
				n := f.joins.Add(1)
				reply = map[string]any{
					"type": "joined", "replyTo": m.ID,
					"participant":  map[string]any{"sid": "PA_me", "identity": "me", "grants": map[string]any{"publish": true, "subscribe": true}},
					"room":         map[string]any{"sid": "RM_1", "name": "r"},
					"participants": []any{map[string]any{"sid": "PA_other", "identity": "other", "tracks": []any{map[string]any{"sid": "TR_a", "kind": "audio", "source": "microphone"}}}},
					"resumeToken":  "rt" + string(rune('0'+n%10)), "resumeWindowMs": 60000, "pingIntervalMs": 10000,
				}
			case "offer":
				sdp := "not an sdp"
				if !f.badAnswer {
					sdp = goneAnswer(t, m.SDP)
				}
				reply = map[string]any{"type": "answer", "replyTo": m.ID, "sdp": sdp}
			case "leave":
				return
			default:
				continue
			}
			out, _ := json.Marshal(reply)
			if ws.Write(ctx, websocket.MessageText, out) != nil {
				return
			}
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// goneAnswer answers offer from a peer that is closed right away.
func goneAnswer(t *testing.T, offer string) string {
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Error(err)
		return ""
	}
	defer pc.Close()
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		t.Error(err)
		return ""
	}
	a, err := pc.CreateAnswer(nil)
	if err != nil {
		t.Error(err)
		return ""
	}
	return a.SDP
}

func fakeToken() string {
	claims := base64.RawURLEncoding.EncodeToString([]byte(`{"region":"global","exp":` + "9999999999" + `}`))
	return "h." + claims + ".s"
}

// A session whose media never gets through is not joined again without end:
// the failures in a row are counted over the sessions, the waits grow, and the
// room ends with ReasonReconnectFailed after MaxAttempts (O3 S-01, S-02).
func TestMediaFailuresEndTheRoom(t *testing.T) {
	defer func(d time.Duration) { mediaConnectTimeout = d }(mediaConnectTimeout)
	mediaConnectTimeout = 300 * time.Millisecond
	for name, bad := range map[string]bool{"answer cannot be applied": true, "media never connects": false} {
		t.Run(name, func(t *testing.T) {
			sfu := newFakeSFU(t, bad)
			var (
				mu         sync.Mutex
				reconnects []time.Duration
				up         bool
				ended      = make(chan Disconnected, 1)
			)
			opts := &Options{
				URL:       "ws" + strings.TrimPrefix(sfu.srv.URL, "http") + "/rtc?v=1",
				Reconnect: ReconnectPolicy{MaxAttempts: 3, InitialDelay: 20 * time.Millisecond, MaxDelay: 40 * time.Millisecond},
				OnEvent: func(_ *Room, ev Event) {
					mu.Lock()
					defer mu.Unlock()
					switch e := ev.(type) {
					case Reconnecting:
						reconnects = append(reconnects, e.Delay)
					case MediaConnectionChanged:
						up = up || e.Connected
					case Disconnected:
						ended <- e
					}
				},
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			room, err := Connect(ctx, fakeToken(), opts)
			if err != nil {
				t.Fatal(err)
			}
			defer room.Close()
			select {
			case d := <-ended:
				if d.Reason != ReasonReconnectFailed {
					t.Errorf("reason = %s, err %v", d.Reason, d.Err)
				}
			case <-time.After(15 * time.Second):
				t.Fatalf("the room did not end; %d joins", sfu.joins.Load())
			}
			mu.Lock()
			defer mu.Unlock()
			if up {
				t.Error("media was reported connected")
			}
			// The first session and one per failure until MaxAttempts is passed.
			if n := sfu.joins.Load(); n != 4 {
				t.Errorf("%d joins, want 4", n)
			}
			if len(reconnects) != 3 {
				t.Errorf("Reconnecting %d times, want 3: %v", len(reconnects), reconnects)
			}
		})
	}
}
