package rtc

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/pion/webrtc/v4"
)

func TestDecodeToken(t *testing.T) {
	jwt := func(claims string) string {
		return "h." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".secret"
	}
	c, err := decodeToken(jwt(`{"region":"sjc","exp":1000}`))
	if err != nil || c.Region != "sjc" || !c.expired(time.Unix(1000, 0)) || c.expired(time.Unix(999, 0)) {
		t.Fatalf("%+v %v", c, err)
	}
	for _, bad := range []string{"", "a.b", "a.!.c", jwt(`{}`), jwt(`{"region":"evil.example/"}`)} {
		var e *Error
		if _, err := decodeToken(bad); !errors.As(err, &e) || e.Code != CodeInvalidToken || strings.Contains(err.Error(), "secret") {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func TestURLs(t *testing.T) {
	for in, want := range map[string]string{
		"https://x.example":         "wss://x.example/rtc?v=1",
		"http://127.0.0.1:8080/":    "ws://127.0.0.1:8080/rtc?v=1",
		"wss://x.example/rtc?v=1":   "wss://x.example/rtc?v=1",
		"wss://x.example/a/rtc?v=1": "wss://x.example/a/rtc?v=1",
	} {
		got, err := signalingURL(in)
		if err != nil || got != want {
			t.Errorf("%s: %s %v", in, got, err)
		}
		if d := dataURL(got); d != strings.Replace(want, "/rtc", "/data", 1) {
			t.Errorf("%s: messages at %s", in, d)
		}
	}
	for _, bad := range []string{"", "ftp://x", "x.example"} {
		if _, err := signalingURL(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestClassify(t *testing.T) {
	for code, want := range map[int]actionKind{
		1000: actFinal, 1001: actResume, closeAbnormal: actResume, 1011: actResume,
		4000: actFinal, 4001: actFinal, 4002: actFresh, 4003: actFinal, 4400: actFinal, 4401: actToken,
		4403: actFinal, 4408: actResume, 4429: actRateLimit, 4503: actCapacity, 4999: actFinal,
	} {
		if got := classify(closeInfo{code: code}, "x"); got.kind != want || got.err == nil || got.reason == "" {
			t.Errorf("%d: %+v, want %v", code, got, want)
		}
	}
	for n := 1; n < 100; n++ {
		if d := backoff(n, time.Second, 8*time.Second); d < 0 || d > 8*time.Second || (n == 1 && d > time.Second) {
			t.Fatalf("attempt %d: %v", n, d)
		}
	}
}

func TestMarkInactive(t *testing.T) {
	sdp := strings.Join([]string{"v=0", "a=group:BUNDLE 0 1", "m=audio 9 x", "a=mid:0", "a=sendonly", "m=video 9 x", "a=recvonly", "a=mid:1", ""}, "\r\n")
	want := strings.Replace(sdp, "a=recvonly", "a=inactive", 1)
	if got := markInactive(sdp, map[string]bool{"1": true}); got != want {
		t.Fatalf("%q", got)
	}
	if markInactive(sdp, nil) != sdp {
		t.Fatal("changed for nothing")
	}
}

// Sequence numbers go on when another track takes over a media section.
func TestOutletContinues(t *testing.T) {
	static, err := webrtc.NewTrackLocalStaticRTP(opusCodec, "a", "b")
	if err != nil {
		t.Fatal(err)
	}
	o := &outlet{static: static}
	send := func(tr *stream, seq uint16) uint16 {
		p := packet(seq, 0, false, 1)
		if err := o.write(p, tr); err != nil {
			t.Fatal(err)
		}
		return p.SequenceNumber
	}
	a, b := &stream{}, &stream{}
	o.attach(a)
	send(a, 65534)
	if got := send(a, 65535); got != 65535 {
		t.Fatal(got)
	}
	o.detach()
	if a.out.Load() != nil {
		t.Fatal("still attached")
	}
	o.attach(b)
	for i := range uint16(5) {
		if got := send(b, 40000+i); got != i {
			t.Fatalf("%d after the change, want %d", got, i)
		}
	}
	if got := send(a, 9); got != 9 || o.next != 5 {
		t.Fatal("a detached track was sent")
	}
}

// TestPacerHoldsNoGoroutineWhenIdle: a pacer that is never closed (its room
// ended, the program forgot Close) leaves no goroutine behind once it has
// sent what it held (O3 S-20).
func TestPacerHoldsNoGoroutineWhenIdle(t *testing.T) {
	track, err := NewLocalTrack(LocalTrackOptions{Codec: CodecOpus})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	before := runtime.NumGoroutine()
	pacers := make([]*Pacer, 50)
	for i := range pacers {
		p := NewPacer(track, 0)
		if err := p.Push(ctx, []byte{0xf8}, time.Millisecond); err != nil {
			t.Fatal(err)
		}
		pacers[i] = p
	}
	for _, p := range pacers {
		if err := p.Drain(ctx); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > before+2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before+2 {
		t.Fatalf("%d goroutines after 50 idle pacers, %d before", n, before)
	}
	// An idle pacer still sends what is pushed later.
	p := pacers[0]
	if err := p.Push(ctx, []byte{0xf8}, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := p.Drain(ctx); err != nil || p.Queued() != 0 {
		t.Fatalf("drain after idle: %v, %v queued", err, p.Queued())
	}
}

func TestPacer(t *testing.T) {
	track, err := NewLocalTrack(LocalTrackOptions{Codec: CodecOpus})
	if err != nil {
		t.Fatal(err)
	}
	p := NewPacer(track, 100*time.Millisecond)
	ctx := t.Context()
	start := time.Now()
	for range 20 {
		if err := p.Push(ctx, []byte{0xf8}, 20*time.Millisecond); err != nil {
			t.Fatal(err)
		}
	}
	if d := time.Since(start); d < 200*time.Millisecond {
		t.Fatalf("a full buffer did not hold back: %v", d)
	}
	if err := p.Drain(ctx); err != nil || time.Since(start) < 350*time.Millisecond {
		t.Fatalf("drained after %v: %v", time.Since(start), err)
	}
	// After a cancel and Clear nothing old gets in, however empty the buffer is.
	speaking, stop := context.WithCancel(ctx)
	stop()
	p.Clear()
	if err := p.Push(speaking, []byte{0xf8}, 20*time.Millisecond); !errors.Is(err, context.Canceled) || p.Queued() != 0 {
		t.Fatalf("push after the cancel: %v, %v queued", err, p.Queued())
	}
	p.Close()
	if err := p.Push(ctx, []byte{0xf8}, 20*time.Millisecond); err == nil {
		t.Fatal("pushed to a closed pacer")
	}
}

func TestQueueKeepsOrder(t *testing.T) {
	var mu sync.Mutex
	var got []int
	done := make(chan struct{})
	q := newQueue(func(i int) {
		mu.Lock()
		defer mu.Unlock()
		if got = append(got, i); i == 999 {
			close(done)
		}
	})
	for i := range 1000 {
		q.push(i)
	}
	q.close()
	<-done
	for i, v := range got {
		if i != v {
			t.Fatalf("%d at %d", v, i)
		}
	}
}

// A fatal error whose close frame never arrives ends the session as the close
// code would have, instead of being resumed.
func TestFatalWithoutCloseFrame(t *testing.T) {
	for code, want := range map[string]int{
		"forbidden": 4403, "account_suspended": 4403, "banned": 4403, "limit_exceeded": 4403,
		"unauthorized": 4401, "token_expired": 4401, "region_mismatch": 4401,
		"invalid_request": 4400, "rate_limited": 4429, "region_at_capacity": 4503, "new_one": 1011,
	} {
		c := closeInfo{code: closeAbnormal, fatal: &wireMessage{Type: "error", Code: code, Fatal: true}}
		c.settle()
		if c.code != want {
			t.Errorf("%s: %d, want %d", code, c.code, want)
		}
	}
	c := closeInfo{code: 4000, fatal: &wireMessage{Code: "forbidden"}}
	if c.settle(); c.code != 4000 {
		t.Errorf("a close frame was overridden: %d", c.code)
	}
	c = closeInfo{code: closeAbnormal}
	if c.settle(); c.code != closeAbnormal {
		t.Errorf("no fatal error: %d", c.code)
	}

	// Over a real WebSocket: refused at join, and cut off during the session.
	for _, joined := range []bool{false, true} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ws, err := websocket.Accept(w, req, nil)
			if err != nil {
				return
			}
			ctx := req.Context()
			if _, _, err := ws.Read(ctx); err != nil {
				return
			}
			if joined {
				_ = ws.Write(ctx, websocket.MessageText, []byte(`{"type":"joined","participant":{"sid":"PA_1","identity":"a"}}`))
			}
			_ = ws.Write(ctx, websocket.MessageText, []byte(`{"type":"error","code":"account_suspended","message":"suspended","fatal":true}`))
			_ = ws.CloseNow() // no close frame
		}))
		r := &Room{}
		conn, _, err := r.dialAndJoin(t.Context(), "ws"+strings.TrimPrefix(srv.URL, "http"), "t", nil)
		var info closeInfo
		if joined {
			if err != nil {
				t.Fatal(err)
			}
			for range conn.in {
			}
			info = conn.closed
		} else {
			var je *joinError
			if !errors.As(err, &je) {
				t.Fatalf("%v", err)
			}
			if je.unavailable() || je.err.Code != CodeAccountSuspended {
				t.Errorf("join: unavailable %v, %v", je.unavailable(), je.err)
			}
			info = je.info
		}
		srv.Close()
		e := classify(info, "lost")
		if e.kind != actFinal || e.reason != ReasonForbidden || e.err.Code != CodeAccountSuspended {
			t.Errorf("joined %v: %+v", joined, e)
		}
	}
}

func TestKickedReason(t *testing.T) {
	for reason, code := range map[string]int{"banned": 4000, "moderation": 4000, "free_allowance_exhausted": 4403, "account_suspended": 4403} {
		e := classify(closeInfo{code: code, kicked: &wireMessage{Type: "kicked", Reason: reason, Message: "bye"}}, "lost")
		if e.err.Reason != reason || e.err.Code != CodeForbidden || !strings.HasPrefix(e.err.Message, "bye") {
			t.Errorf("%s: %+v", reason, e.err)
		}
	}
	if e := classify(closeInfo{code: 4403}, "lost"); e.err.Reason != "" {
		t.Errorf("a reason without kicked: %q", e.err.Reason)
	}
}

func TestPushbackEvents(t *testing.T) {
	ch := make(chan Event, 32)
	r := &Room{log: slog.New(slog.DiscardHandler), pendingMutes: map[int64]pendingMute{}}
	r.events = newQueue(func(ev Event) { ch <- ev })
	defer r.events.close()
	for _, m := range []*wireMessage{
		{Type: "error", Code: "limit_exceeded", Limit: "video_resolution", Message: "too large"},
		{Type: "error", Code: "limit_exceeded"},
		{Type: "error", Code: "rate_limited", RetryAfter: 2},
		{Type: "error", Code: "internal"},
		{Type: "error", Code: "limit_exceeded", Fatal: true}, // the close that follows tells
	} {
		if err := r.handle(nil, &peer{}, m); err != nil {
			t.Fatal(err)
		}
	}
	r.noteLimit(refusedErr(&wireRejected{Code: "limit_exceeded"}, "publishing the camera", "publish_tracks"))
	r.noteLimit(refusedErr(&wireRejected{Code: "forbidden"}, "publishing the camera", "publish_tracks"))
	r.emit(Reconnected{}) // the end
	var got []Event
	for ev := range ch {
		if _, end := ev.(Reconnected); end {
			break
		}
		got = append(got, ev)
	}
	want := []Event{
		LimitExceeded{Limit: "video_resolution", Message: "too large"},
		LimitExceeded{Limit: "unknown", Message: "a limit was exceeded"},
		RateLimited{RetryAfter: 2 * time.Second},
		LimitExceeded{Limit: "publish_tracks", Message: "publishing the camera was refused (limit_exceeded)"},
	}
	if len(got) != len(want) {
		t.Fatalf("%+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%d: %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestAudioRoomRefusesVideo(t *testing.T) {
	r := &Room{state: StateConnected, perms: Permissions{CanPublish: true, Sources: []Source{SourceCamera, SourceMicrophone}}, limits: Limits{MaxResolution: "audio"}}
	video, _ := NewLocalTrack(LocalTrackOptions{Codec: CodecVP8})
	audio, _ := NewLocalTrack(LocalTrackOptions{Codec: CodecOpus})
	var e *Error
	if err := r.checkPublish(video); !errors.As(err, &e) || e.Code != CodeForbidden {
		t.Fatalf("video: %v", err)
	}
	if video.inUse.Load() {
		t.Fatal("a refused track stays claimed")
	}
	if err := r.checkPublish(audio); err != nil {
		t.Fatalf("audio: %v", err)
	}
	r.limits.MaxResolution = "720p"
	if err := r.checkPublish(video); err != nil {
		t.Fatalf("video in a 720p room: %v", err)
	}
}

// The layers follow docs/protocol.md, section 4.10.
func TestSimulcastLayers(t *testing.T) {
	type want struct {
		rid  string
		w, h int
	}
	for _, c := range []struct {
		w, h int
		want []want
	}{
		{1280, 720, []want{{"q", 320, 180}, {"h", 640, 360}, {"f", 1280, 720}}},
		{640, 360, []want{{"h", 320, 180}, {"f", 640, 360}}},
		{854, 480, []want{{"h", 426, 240}, {"f", 854, 480}}},
		{720, 1280, []want{{"q", 180, 320}, {"h", 360, 640}, {"f", 720, 1280}}},
		{1366, 1080, []want{{"q", 340, 270}, {"h", 682, 540}, {"f", 1366, 1080}}},
		{7, 540, []want{{"", 0, 0}}},
		{480, 269, []want{{"", 0, 0}}},
		{0, 0, []want{{"q", 0, 0}, {"h", 0, 0}, {"f", 0, 0}}},
		{1280, 0, []want{{"q", 0, 0}, {"h", 0, 0}, {"f", 0, 0}}},
	} {
		tr, err := NewLocalTrack(LocalTrackOptions{Codec: CodecH264, Simulcast: &SimulcastOptions{Width: c.w, Height: c.h}})
		if err != nil {
			t.Fatal(err)
		}
		var got []want
		for _, l := range tr.Layers() {
			got = append(got, want{l.RID(), l.Width(), l.Height()})
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%dx%d: %v, want %v", c.w, c.h, got, c.want)
		}
		if tr.Simulcast() != (len(c.want) > 1) {
			t.Errorf("%dx%d: Simulcast() = %v", c.w, c.h, tr.Simulcast())
		}
	}
	if l := layerSide(3, 2); l != 2 {
		t.Fatalf("a side of %d", l)
	}
	for _, o := range []LocalTrackOptions{
		{Codec: CodecVP8, Source: SourceScreen, Simulcast: &SimulcastOptions{}},
		{Codec: CodecOpus, Simulcast: &SimulcastOptions{}},
		{Codec: CodecVP8, Simulcast: &SimulcastOptions{Width: -1}},
		{Codec: CodecVP8, Simulcast: &SimulcastOptions{MaxBitrate: -1}},
	} {
		if _, err := NewLocalTrack(o); err == nil {
			t.Errorf("%+v was accepted", o)
		}
	}
}

func TestSimulcastBitrates(t *testing.T) {
	rates := func(tr *LocalTrack) (r []int) {
		for _, l := range tr.Layers() {
			r = append(r, l.MaxBitrate())
		}
		return r
	}
	for _, c := range []struct {
		o    SimulcastOptions
		want []int
	}{
		{SimulcastOptions{Width: 1280, Height: 720, MaxBitrate: 2_000_000}, []int{133_333, 400_000, 1_466_667}},
		{SimulcastOptions{Width: 1920, Height: 1080, MaxBitrate: 4_500_000}, []int{300_000, 900_000, 3_300_000}},
		{SimulcastOptions{Width: 3840, Height: 2160}, []int{533_333, 1_600_000, 5_866_667}},
		{SimulcastOptions{Width: 1920, Height: 1080}, []int{166_666, 500_000, 1_833_334}},
		{SimulcastOptions{Width: 640, Height: 360}, []int{200_000, 600_000}},
		{SimulcastOptions{Width: 480, Height: 240}, []int{400_000}},
		{SimulcastOptions{}, []int{100_000, 300_000, 1_100_000}},
	} {
		tr, err := NewLocalTrack(LocalTrackOptions{Codec: CodecVP8, Simulcast: &c.o})
		if err != nil {
			t.Fatal(err)
		}
		if got := rates(tr); !slices.Equal(got, c.want) {
			t.Errorf("%+v: %v, want %v", c.o, got, c.want)
		}
	}
	// Capped by the room once published.
	tr, _ := NewLocalTrack(LocalTrackOptions{Codec: CodecVP8, Simulcast: &SimulcastOptions{Width: 1920, Height: 1080, MaxBitrate: 9_000_000}})
	tr.roomCap.Store(4_500_000)
	if got := rates(tr); !slices.Equal(got, []int{300_000, 900_000, 3_300_000}) {
		t.Fatalf("capped: %v", got)
	}
	plain, _ := NewLocalTrack(LocalTrackOptions{Codec: CodecVP8})
	if got := rates(plain); !slices.Equal(got, []int{0}) || plain.Simulcast() || plain.Layers()[0].RID() != "" {
		t.Fatalf("a track that is not simulcast: %v", got)
	}
}

// A token of the old region "sjc" picks among the edges of "global" when the
// list has no "sjc" entry (the server lists only "global"); a list that still
// has "sjc" is used as it is (O3 S-15).
func TestSJCTokenUsesGlobalEdges(t *testing.T) {
	list := func(ids ...string) string {
		var data []string
		for _, id := range ids {
			data = append(data, `{"id":"`+id+`","rtcUrl":"wss://`+id+`.example","edges":[{"rtcUrl":"wss://`+id+`-e1.example","pingUrl":"https://`+id+`-e1.example/ping","status":"available"}],"cores":[]}`)
		}
		return `{"data":[` + strings.Join(data, ",") + `]}`
	}
	for name, c := range map[string]struct {
		body, region, home, edge string
	}{
		"sjc, only global listed": {list("global"), "sjc", "wss://global.example/rtc?v=1", "wss://global-e1.example/rtc?v=1"},
		"sjc, sjc listed":         {list("global", "sjc"), "sjc", "wss://sjc.example/rtc?v=1", "wss://sjc-e1.example/rtc?v=1"},
		"global":                  {list("global"), "global", "wss://global.example/rtc?v=1", "wss://global-e1.example/rtc?v=1"},
		"other region":            {list("global"), "fra", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				_, _ = w.Write([]byte(c.body))
			}))
			defer srv.Close()
			r := &Room{opts: Options{APIURL: srv.URL}, log: slog.New(slog.DiscardHandler)}
			cands, home := r.listEndpoints(context.Background(), c.region)
			if home != c.home {
				t.Errorf("home = %q, want %q", home, c.home)
			}
			if c.edge == "" {
				if len(cands) != 0 {
					t.Errorf("candidates = %+v, want none", cands)
				}
			} else if len(cands) != 1 || cands[0].url != c.edge {
				t.Errorf("candidates = %+v, want %s", cands, c.edge)
			}
		})
	}
}
