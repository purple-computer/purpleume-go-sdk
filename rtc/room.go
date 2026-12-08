package rtc

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"
)

const maxPendingMutes = 32

// Room is a joined room. It is safe for concurrent use.
//
// Everything that talks to the server happens on one goroutine (run in
// loop.go). Other methods change what is wanted (tracks, subscriptions) under
// mu and wake it.
type Room struct {
	opts     Options
	log      *slog.Logger
	api      *webrtc.API
	ctx      context.Context // ends with Close
	cancel   context.CancelFunc
	kick     chan struct{} // something changed that may need an offer
	finished chan struct{} // the room has ended; events may still be being delivered
	ended    chan struct{} // ... and OnEvent has returned for the last of them
	events   *queue[Event]
	msgs     *messages

	// Used by run only (and by Connect before it starts).
	token        string
	claims       tokenClaims
	endpoints    []endpoint
	current      int
	resumeToken  string
	resumeWindow time.Duration
	pingInterval time.Duration
	// Sessions in a row whose media connection broke or timed out before it
	// was ever connected (Python's _media_failures). Reset once media flows.
	mediaFailures int
	mediaUp       bool // what MediaConnectionChanged last said

	mu           sync.Mutex
	state        State
	conn         *signalConn
	peer         *peer
	name, sid    string
	local        *Participant
	perms        Permissions
	limits       Limits
	parts        []*Participant // in the order they were seen
	locals       []*LocalTrack
	subs         []*subscription // in order of priority
	moderated    bool
	unmoderated  string
	modStatus    ModerationStatus
	earlyStatus  map[string]Moderation
	pendingMutes map[int64]pendingMute
	outbox       []func() // messages for the loop to send, in order
	dirty        bool     // what is wanted differs from what was last offered
	iceRestart   bool
	err          error
}

type pendingMute struct {
	track    *LocalTrack
	previous bool
}

// Connect joins the room that token is for and returns once the server has
// let the program in. ctx bounds the connecting only; end the session with
// Room.Close.
func Connect(ctx context.Context, token string, opts *Options) (*Room, error) {
	if opts == nil {
		opts = &Options{}
	}
	claims, err := decodeToken(token)
	if err != nil {
		return nil, err
	}
	r := &Room{
		opts: *opts, log: opts.Logger, token: token, claims: claims,
		kick: make(chan struct{}, 1), ended: make(chan struct{}), finished: make(chan struct{}),
		modStatus: ModerationStatus{Available: true, FailMode: FailOpen},
	}
	if r.log == nil {
		r.log = slog.New(slog.DiscardHandler)
	}
	if r.api, err = newWebRTC(&r.opts); err != nil {
		return nil, wrapErr(CodeInternal, "could not set up WebRTC", err)
	}
	if r.endpoints, err = r.chooseEndpoints(ctx, claims, ""); err != nil {
		return nil, err
	}
	conn, joined, err := r.joinFirst(ctx)
	if err != nil {
		return nil, err
	}
	r.ctx, r.cancel = context.WithCancel(context.Background())
	r.events = newQueue(func(ev Event) {
		if r.opts.OnEvent != nil {
			r.opts.OnEvent(r, ev)
		}
	})
	if r.opts.Messages {
		r.msgs = newMessages(r)
	}
	if err := r.adopt(conn, joined, false); err != nil {
		conn.leave()
		e := wrapErr(CodeInternal, "could not join", err)
		r.finish(ReasonUnknown, e)
		return nil, e
	}
	go r.run(conn)
	return r, nil
}

// joinFirst passes over servers that cannot be used now.
func (r *Room) joinFirst(ctx context.Context) (*signalConn, *wireMessage, error) {
	for {
		conn, joined, err := r.dialAndJoin(ctx, r.endpoints[r.current].url, r.token, nil)
		var je *joinError
		if !errors.As(err, &je) {
			return conn, joined, err
		}
		if !je.unavailable() || r.current+1 >= len(r.endpoints) {
			return nil, nil, je.err
		}
		r.log.Info("a server is unavailable, trying the next", "url", r.endpoints[r.current].url, "err", je.err)
		r.current++
	}
}

// Close leaves the room and waits until that is done and OnEvent has
// returned for every event, Disconnected last. Everything published ends. It
// may be called more than once. Called from OnEvent, it returns once the room
// has ended, without waiting for the events still to be delivered (that
// would wait for itself).
func (r *Room) Close() error {
	r.cancel()
	<-r.finished
	if r.events.delivering() {
		return nil
	}
	<-r.ended
	return nil
}

// Done is closed when the room has ended, for whatever reason, and OnEvent
// has returned for every event, Disconnected last: after it, OnEvent is not
// called any more. Do not wait for it inside OnEvent.
func (r *Room) Done() <-chan struct{} { return r.ended }

// Err says why the room ended: nil while it has not, and when it ended by Close.
func (r *Room) Err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

// Name is the name of the room.
func (r *Room) Name() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.name
}

// SID is the id of this session of the room.
func (r *Room) SID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sid
}

// State is the state of the connection.
func (r *Room) State() State {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state
}

// LocalParticipant is this program as a participant.
func (r *Room) LocalParticipant() *Participant { return r.local }

// Permissions are what the token allows.
func (r *Room) Permissions() Permissions {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.perms
	p.Sources = slices.Clone(p.Sources)
	return p
}

// Limits are what the server allows this participant.
func (r *Room) Limits() Limits {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.limits
}

// ModerationStatus is the state of the moderation service for this room.
func (r *Room) ModerationStatus() ModerationStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.modStatus
}

// UnmoderatedReason says why video of this program is not moderated although
// the project asks for it, or is empty.
func (r *Room) UnmoderatedReason() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.unmoderated
}

// Participants are the others in the room.
func (r *Room) Participants() []*Participant {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.parts)
}

// Participant returns the other participant with an identity, or nil.
func (r *Room) Participant(identity string) *Participant {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.byIdentity(identity)
}

// Stats are the statistics of the WebRTC connection, nil without one.
func (r *Room) Stats() webrtc.StatsReport {
	r.mu.Lock()
	p := r.peer
	r.mu.Unlock()
	if p == nil {
		return nil
	}
	return p.pc.GetStats()
}

// Publish makes track a track of this participant and waits until the server
// has accepted it. While the room is reconnecting it waits for that too. If ctx
// ends first, the track is not published.
func (r *Room) Publish(ctx context.Context, track *LocalTrack) (*Publication, error) {
	r.mu.Lock()
	if err := r.checkPublish(track); err != nil {
		r.mu.Unlock()
		return nil, err
	}
	done := make(chan struct{})
	track.pub, track.err, track.done = nil, nil, done
	r.locals = append(r.locals, track)
	r.dirty = true
	r.mu.Unlock()
	signal(r.kick)
	select {
	case <-done:
		r.mu.Lock()
		defer r.mu.Unlock()
		return track.pub, track.err
	case <-ctx.Done():
		_ = r.Unpublish(track)
		return nil, ctx.Err()
	}
}

func (r *Room) checkPublish(t *LocalTrack) error {
	switch {
	case r.state == StateDisconnected:
		return errf(CodeNotConnected, "the room has ended")
	case !r.perms.CanPublish || !slices.Contains(r.perms.Sources, t.source):
		return errf(CodeForbidden, "the token does not allow publishing the %s", t.source)
	case t.kind == KindVideo && r.limits.MaxResolution == "audio":
		return errf(CodeForbidden, "video cannot be published in an audio-only room")
	case !t.claim():
		return errf(CodeInvalidRequest, "the track is already published")
	}
	if t.source == SourceCamera {
		t.roomCap.Store(int64(r.limits.MaxCameraBitrate))
	}
	for _, o := range r.locals {
		if o.source == t.source && o.kind == t.kind {
			t.inUse.Store(false)
			return errf(CodeInvalidRequest, "a %s %s track is already published", t.source, t.kind)
		}
	}
	return nil
}

// Unpublish ends the publication of track. The track can be published again.
func (r *Room) Unpublish(track *LocalTrack) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.Contains(r.locals, track) {
		return errf(CodeInvalidRequest, "the track is not published in this room")
	}
	r.dropLocal(track, errf(CodeNotConnected, "the track was unpublished"))
	r.dirty = true
	signal(r.kick)
	return nil
}

// dropLocal forgets a track; err is for a Publish that still waits.
func (r *Room) dropLocal(t *LocalTrack, err *Error) {
	r.locals = slices.DeleteFunc(r.locals, func(x *LocalTrack) bool { return x == t })
	if t.pub != nil {
		r.forgetPub(t)
	} else {
		t.err = err
	}
	t.settle()
	t.muted, t.serverMuted = false, false
	t.silent.Store(false)
	t.inUse.Store(false)
}

// forgetPub ends the publication of an own track, not the track.
func (r *Room) forgetPub(t *LocalTrack) {
	t.pub.gone = true
	r.local.removePub(t.pub)
	t.pub = nil
}

// SetMuted mutes or unmutes an own track. While it is muted nothing written to
// it is sent. A track that the server has muted can only be unmuted there:
// unmuting it fails with CodeForbidden and changes nothing. Muting works
// while the server mutes the track too, and the track then stays muted when
// the server lifts its mute (Publication.MutedByPublisher).
func (r *Room) SetMuted(track *LocalTrack, muted bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.Contains(r.locals, track) {
		return errf(CodeInvalidRequest, "the track is not published in this room")
	}
	if track.serverMuted && !muted {
		return errf(CodeForbidden, "the track was muted by the server")
	}
	if track.muted == muted {
		return nil
	}
	track.muted = muted
	r.applyMute(track)
	if track.pub != nil && r.conn != nil {
		// Without a connection it is said again after reconnecting.
		conn, sid := r.conn, track.pub.sid
		r.post(func() {
			// The reply is read by the goroutine that runs this.
			id := conn.send(map[string]any{"type": "mute", "trackSid": sid, "muted": muted})
			r.mu.Lock()
			defer r.mu.Unlock()
			if len(r.pendingMutes) >= maxPendingMutes {
				clear(r.pendingMutes) // there is no reply on success
			}
			r.pendingMutes[id] = pendingMute{track, !muted}
		})
	}
	return nil
}

// applyMute makes an own track send, and its publication report, what the
// publisher's mute and the server's together call for. It reports whether
// the publication changed: muted, or who holds the mute. mu must be held.
func (r *Room) applyMute(t *LocalTrack) bool {
	muted := t.muted || t.serverMuted
	t.silent.Store(muted)
	pub := t.pub
	if pub == nil {
		return false
	}
	changed := pub.muted != muted || pub.mutedByServer != t.serverMuted || pub.mutedByPublisher != t.muted
	pub.muted, pub.mutedByServer, pub.mutedByPublisher = muted, t.serverMuted, t.muted
	return changed
}

// post leaves something to send to the loop. mu must be held.
func (r *Room) post(f func()) {
	r.outbox = append(r.outbox, f)
	signal(r.kick)
}

// Subscribe asks for the media of a publication and waits until the server
// has bound it. If the publication is subscribed already, it returns its track.
func (r *Room) Subscribe(ctx context.Context, pub *Publication) (*RemoteTrack, error) {
	r.mu.Lock()
	var err error
	switch {
	case pub.room != r || pub.owner.local:
		err = errf(CodeInvalidRequest, "not a track of another participant of this room")
	case r.state == StateDisconnected || pub.gone:
		err = errf(CodeNotConnected, "the track is gone")
	case !r.perms.CanSubscribe:
		err = errf(CodeForbidden, "the token does not allow subscribing")
	}
	if err != nil {
		r.mu.Unlock()
		return nil, err
	}
	s := r.subscription(pub)
	if s == nil {
		s = r.startSub(pub)
	}
	r.mu.Unlock()
	select {
	case <-s.done:
		if s.err != nil {
			return nil, s.err
		}
		return s.track, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Unsubscribe stops receiving a publication. Its track ends.
func (r *Room) Unsubscribe(pub *Publication) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if pub.room == r && r.endSub(pub, errf(CodeNotConnected, "the track was unsubscribed")) {
		r.dirty = true
		signal(r.kick)
	}
}

func (r *Room) subscription(pub *Publication) *subscription {
	for _, s := range r.subs {
		if s.pub == pub {
			return s
		}
	}
	return nil
}

func (r *Room) startSub(pub *Publication) *subscription {
	s := newSubscription(pub.owner, pub)
	r.subs = append(r.subs, s)
	r.dirty = true
	signal(r.kick)
	return s
}

func (r *Room) endSub(pub *Publication, err *Error) bool {
	s := r.subscription(pub)
	if s == nil {
		return false
	}
	r.subs = slices.DeleteFunc(r.subs, func(x *subscription) bool { return x == s })
	pub.paused = false
	s.track.end()
	s.settle(err)
	return true
}

func (r *Room) setQuality(pub *Publication, q Quality) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if pub.gone || r.state == StateDisconnected {
		return errf(CodeNotConnected, "the track is gone")
	}
	pub.quality = q
	if s := r.subscription(pub); s != nil {
		r.syncQuality(s)
	}
	return nil
}

// syncQuality tells the server a quality it does not know. Before the answer
// to the offer that binds the subscription it must not be told.
func (r *Room) syncQuality(s *subscription) {
	q, conn, p := s.pub.quality, r.conn, r.peer
	if !s.answered || s.sentQ == q || conn == nil || p == nil {
		return
	}
	s.sentQ = q
	r.post(func() {
		for _, sec := range p.sections {
			if sec.sub == s {
				conn.send(map[string]any{"type": "subscriptionQuality", "mid": sec.tr.Mid(), "quality": q})
			}
		}
	})
}

func (r *Room) byIdentity(identity string) *Participant {
	for _, p := range r.parts {
		if p.identity == identity {
			return p
		}
	}
	return nil
}

func (r *Room) bySID(sid string) *Participant {
	if r.local.sid == sid {
		return r.local
	}
	for _, p := range r.parts {
		if p.sid == sid {
			return p
		}
	}
	return nil
}

func (r *Room) emit(ev Event) { r.events.push(ev) }
