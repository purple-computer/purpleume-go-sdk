package rtc

import (
	"slices"
	"time"

	"github.com/pion/webrtc/v4"
)

const (
	offerTimeout   = 10 * time.Second
	iceGrace       = 3 * time.Second
	maxEarlyStatus = 16
)

// mediaConnectTimeout is how long media may take to connect after an answer,
// or to come back after it was lost, before the session is made anew (Python's
// CONNECT_TIMEOUT). A variable for the tests.
var mediaConnectTimeout = 20 * time.Second

func (r *Room) run(conn *signalConn) {
	for conn != nil {
		conn = r.reconnect(r.serve(conn))
	}
}

// serve works on one connection until it ends.
func (r *Room) serve(conn *signalConn) ending {
	p := r.peer // written by this goroutine only
	ping := time.NewTicker(r.pingInterval)
	defer ping.Stop()
	var offerDue, iceDue, drain, mediaDue <-chan time.Time
	lost := func(message string) ending {
		conn.close()
		return ending{kind: actResume, reason: ReasonReconnectFailed, err: errf(CodeConnectionFailed, "%s", message)}
	}
	// A session whose media never got through counts towards giving up: a
	// server or a network that always breaks it right after joining must not
	// be joined again and again without end.
	noteMediaFailure := func() {
		if !p.everConnected {
			r.mediaFailures++
		}
	}
	// Nothing in this PeerConnection can be relied on any more.
	broken := func(message string, err error) ending {
		r.log.Warn(message, "err", err)
		noteMediaFailure()
		conn.leave()
		return ending{kind: actFresh, reason: ReasonReconnectFailed, err: wrapErr(CodeInternal, message, err)}
	}
	// observe follows the media connection: the event, the failure count, and
	// the deadline for media that is not connected after an answer.
	observe := func() {
		up := p.pc.ConnectionState() == webrtc.PeerConnectionStateConnected
		if up {
			p.everConnected, r.mediaFailures, mediaDue = true, 0, nil
		} else if mediaDue == nil && p.pc.RemoteDescription() != nil {
			mediaDue = time.After(mediaConnectTimeout)
		}
		if up != r.mediaUp {
			r.mediaUp = up
			r.emit(MediaConnectionChanged{Connected: up})
		}
	}
	for {
		r.flush()
		observe()
		if p.offer == nil || p.offer.again {
			offerDue = nil
			sent, err := r.sendOffer(conn, p)
			if err != nil {
				return broken("could not create an offer", err)
			}
			if sent {
				offerDue = time.After(offerTimeout)
			}
		}
		select {
		case <-r.ctx.Done():
			conn.leave()
			return ending{reason: ReasonClosed}
		case <-r.kick:
		case m, ok := <-conn.in:
			if !ok {
				return classify(conn.closed, "the connection was lost")
			}
			if m.Type == "serverRestart" {
				if drain == nil && !r.opts.DisableReconnect {
					// Everybody moves at a moment of their own.
					half := time.Duration(m.GraceMs) * time.Millisecond / 2
					drain = time.After(backoff(1, half, half))
				}
				continue
			}
			if err := r.handle(conn, p, m); err != nil {
				return broken("could not apply an answer", err)
			}
		case <-drain:
			conn.leave()
			return ending{kind: actFresh, now: true, reason: ReasonServerRestart}
		case <-ping.C:
			if conn.silentFor() >= 2*r.pingInterval {
				return lost("the server went silent")
			}
			conn.send(map[string]any{"type": "ping", "ts": time.Now().UnixMilli()})
		case <-offerDue:
			return lost("the server did not answer an offer")
		case <-p.changed:
			switch p.pc.ICEConnectionState() {
			case webrtc.ICEConnectionStateFailed:
				iceDue = nil
				r.restartICE()
			case webrtc.ICEConnectionStateDisconnected:
				if iceDue == nil {
					iceDue = time.After(iceGrace)
				}
			default:
				iceDue = nil
			}
			if p.pc.ConnectionState() == webrtc.PeerConnectionStateClosed {
				return broken("the media connection was closed", errClosedByServer)
			}
		case <-iceDue:
			iceDue = nil
			if p.pc.ICEConnectionState() == webrtc.ICEConnectionStateDisconnected {
				r.restartICE()
			}
		case <-mediaDue:
			mediaDue = nil
			if p.pc.ConnectionState() == webrtc.PeerConnectionStateConnected {
				continue
			}
			r.log.Info("the media connection could not be made", "everConnected", p.everConnected)
			noteMediaFailure()
			conn.leave()
			return ending{kind: actFresh, now: p.everConnected, reason: ReasonReconnectFailed, err: errf(CodeConnectionFailed, "the media connection could not be made")}
		}
	}
}

var errClosedByServer = errf(CodeConnectionFailed, "the media connection was closed by the server")

func (r *Room) restartICE() {
	r.mu.Lock()
	r.dirty, r.iceRestart = true, true
	r.mu.Unlock()
}

// flush sends what was posted.
func (r *Room) flush() {
	r.mu.Lock()
	out := r.outbox
	r.outbox = nil
	r.mu.Unlock()
	for _, f := range out {
		f()
	}
}

func (r *Room) sendCandidate(p *peer, c webrtc.ICECandidateInit) {
	r.mu.Lock()
	conn := r.conn
	if r.peer != p {
		conn = nil
	}
	r.mu.Unlock()
	if conn != nil {
		conn.send(map[string]any{"type": "candidate", "candidate": c})
	}
}

// sendOffer offers what is wanted now, if that has changed.
func (r *Room) sendOffer(conn *signalConn, p *peer) (bool, error) {
	if p.offer != nil {
		r.postOffer(conn, p.offer)
		return true, nil
	}
	r.mu.Lock()
	if !r.dirty {
		r.mu.Unlock()
		return false, nil
	}
	restart := r.iceRestart
	r.dirty, r.iceRestart = false, false
	subs, locals := slices.Clone(r.subs), slices.Clone(r.locals)
	runs := map[*LocalTrack]chan struct{}{}
	for _, t := range locals {
		runs[t] = t.done
	}
	r.mu.Unlock()

	bySub, byLocal := map[*subscription]bool{}, map[*LocalTrack]bool{}
	for _, s := range p.sections {
		switch {
		case s.sub != nil && slices.Contains(subs, s.sub):
			bySub[s.sub] = true
		case s.local != nil && runs[s.local] == s.run:
			byLocal[s.local] = true
		case !s.idle():
			p.release(s)
		}
	}
	for _, t := range locals {
		if !byLocal[t] {
			if err := p.bindLocal(t, runs[t]); err != nil {
				return false, err
			}
		}
	}
	for _, s := range subs {
		if !bySub[s] {
			if err := p.bindSub(s); err != nil {
				return false, err
			}
		}
	}
	if len(p.sections) == 0 {
		return false, nil
	}
	o, err := p.createOffer(restart)
	if err != nil {
		return false, err
	}
	// Set first: candidates that overtake the answer wait for it.
	p.offer = o
	r.postOffer(conn, o)
	return true, nil
}

func (r *Room) postOffer(conn *signalConn, o *pendingOffer) {
	pubs, subs := []map[string]any{}, []map[string]any{}
	r.mu.Lock()
	// The server serves subscriptions in the order given when bandwidth is short.
	list := slices.Clone(o.carried)
	slices.SortStableFunc(list, func(a, b carried) int { return slices.Index(r.subs, a.sub) - slices.Index(r.subs, b.sub) })
	for _, c := range list {
		if t := c.local; t != nil {
			e := map[string]any{"mid": c.mid, "source": t.source}
			if t.Simulcast() {
				layers := []map[string]any{}
				for _, l := range t.layers {
					le := map[string]any{"rid": l.rid}
					if l.width > 0 {
						le["width"], le["height"] = l.width, l.height
					}
					layers = append(layers, le)
				}
				e["layers"] = layers
			}
			pubs = append(pubs, e)
			continue
		}
		e := map[string]any{"mid": c.mid, "trackSid": c.sub.pub.sid}
		if c.sub.pub.quality != QualityAuto {
			e["quality"] = c.sub.pub.quality
		}
		c.sub.sentQ = c.sub.pub.quality
		subs = append(subs, e)
	}
	r.mu.Unlock()
	o.again = false
	o.id = conn.send(map[string]any{"type": "offer", "sdp": o.sdp, "publications": pubs, "subscriptions": subs})
}

// handleAnswer applies the reply to the pending offer.
func (r *Room) handleAnswer(conn *signalConn, p *peer, m *wireMessage) error {
	o := p.offer
	if m.Type == "error" {
		return r.offerRefused(o, wireErr(m))
	}
	if err := p.answer(m.SDP); err != nil {
		return err
	}
	accepted, rejected := map[string]string{}, map[string]*wireRejected{}
	for _, a := range m.Publications {
		accepted[a.Mid] = a.TrackSID
	}
	for i := range m.Rejected {
		rejected[m.Rejected[i].Mid] = &m.Rejected[i]
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range o.carried {
		refusal := rejected[c.mid]
		if t := c.local; t != nil {
			if !r.publishing(c) { // unpublished meanwhile
				continue
			}
			if sid := accepted[c.mid]; refusal == nil && sid != "" {
				r.establish(conn, t, sid)
				continue
			}
			e := refusedErr(refusal, "publishing the "+string(t.source), "publish_tracks")
			r.noteLimit(e)
			r.dropLocal(t, e)
			r.dirty = true
			continue
		}
		sub := c.sub
		if r.subscription(sub.pub) != sub {
			continue
		}
		if refusal != nil {
			e := refusedErr(refusal, "the subscription", "subscribe_tracks")
			r.noteLimit(e)
			r.failSub(sub, e)
			r.dirty = true
			continue
		}
		if !sub.answered {
			sub.answered = true
			r.emit(TrackSubscribed{sub.part, sub.pub, sub.track})
			sub.settle(nil)
		}
		// A quality set while the offer was out.
		r.syncQuality(sub)
	}
	// After a resume: what the server has not named as paused is not.
	for _, s := range r.subs {
		if s.unsure {
			s.unsure = false
			r.emit(TrackPaused{s.part, s.pub, false})
		}
	}
	return nil
}

// offerRefused gives up what the offer was to add. The rest goes on in a new
// session, because pion cannot take an offer back.
func (r *Room) offerRefused(o *pendingOffer, e *Error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range o.carried {
		if c.local != nil && c.local.pub == nil && r.publishing(c) {
			r.dropLocal(c.local, e)
		}
		if c.sub != nil && !c.sub.answered && r.subscription(c.sub.pub) == c.sub {
			r.failSub(c.sub, e)
		}
	}
	return e
}

// publishing reports whether the publication c was offered for still goes on.
func (r *Room) publishing(c carried) bool {
	return slices.Contains(r.locals, c.local) && c.local.done == c.run
}

func (r *Room) failSub(s *subscription, e *Error) {
	r.endSub(s.pub, e)
	r.emit(SubscriptionFailed{s.part, s.pub, e})
}

// noteLimit reports a refusal for a limit as LimitExceeded as well.
func (r *Room) noteLimit(e *Error) {
	if e.Code == CodeLimitExceeded {
		r.emit(LimitExceeded{Limit: e.Limit, Message: e.Message})
	}
}

// notePushback reports a non-fatal rate_limited or limit_exceeded that answers
// no request of this program as an event. It returns false for other codes.
func (r *Room) notePushback(m *wireMessage) bool {
	switch m.Code {
	case string(CodeRateLimited):
		r.emit(RateLimited{RetryAfter: wireErr(m).RetryAfter})
	case string(CodeLimitExceeded):
		limit, message := m.Limit, m.Message
		if limit == "" {
			limit = "unknown"
		}
		if message == "" {
			message = "a limit was exceeded"
		}
		r.emit(LimitExceeded{Limit: limit, Message: message})
	default:
		return false
	}
	return true
}

func refusedErr(w *wireRejected, what, limit string) *Error {
	if w == nil {
		return errf(CodeInternal, "%s was not accepted", what)
	}
	e := errf(publicCode(w.Code), "%s was refused (%s)", what, w.Code)
	if e.Code == CodeLimitExceeded {
		if e.Limit = w.Limit; e.Limit == "" {
			e.Limit = limit
		}
	}
	return e
}

// establish makes t the track sid.
func (r *Room) establish(conn *signalConn, t *LocalTrack, sid string) {
	if t.pub != nil {
		if t.pub.sid == sid {
			return
		}
		r.forgetPub(t)
		// A mute by the server was about the old track; the server says so
		// again for the new one if it still holds one.
		t.serverMuted = false
	}
	pub := &Publication{room: r, owner: r.local, sid: sid, kind: t.kind, source: t.source, quality: QualityAuto}
	pub.mod.State = ModerationOff
	if t.kind == KindVideo && r.moderated {
		pub.mod.State = ModerationClear
		if !r.modStatus.Available {
			pub.mod.State = ModerationUnavailable
		}
		if early, ok := r.earlyStatus[sid]; ok {
			pub.mod = early
		}
	}
	delete(r.earlyStatus, sid)
	t.pub = pub
	r.applyMute(t)
	r.local.pubs = append(r.local.pubs, pub)
	if t.muted { // the new session does not know
		r.post(func() { conn.send(map[string]any{"type": "mute", "trackSid": sid, "muted": true}) })
	}
	t.settle()
}

// handle applies a message. An error means that the session cannot go on.
func (r *Room) handle(conn *signalConn, p *peer, m *wireMessage) error {
	if o := p.offer; o != nil && m.ReplyTo == o.id && (m.Type == "answer" || m.Type == "error") {
		return r.handleAnswer(conn, p, m)
	}
	switch m.Type {
	case "candidate":
		if c := m.Candidate; c != nil {
			p.addCandidate(webrtc.ICECandidateInit{Candidate: c.Candidate, SDPMid: c.SDPMid, SDPMLineIndex: c.SDPMLineIndex, UsernameFragment: c.UsernameFragment})
		}
		return nil
	case "negotiate":
		if m.ICEServers != nil {
			r.applyICEServers(p, m.ICEServers)
		}
		r.mu.Lock()
		r.dirty, r.iceRestart = true, r.iceRestart || m.ICERestart
		r.mu.Unlock()
		return nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	switch m.Type {
	case "participantJoined":
		if w := &m.Participant; w.SID != "" && w.Identity != "" && r.bySID(w.SID) == nil {
			r.addParticipant(w)
		}
	case "participantLeft":
		if part := r.bySID(m.ParticipantSID); part != nil && !part.local {
			r.removeParticipant(part, m.Reason)
		}
	case "trackPublished":
		if part := r.bySID(m.ParticipantSID); part != nil && !part.local && m.Track.ok() {
			r.addPublication(part, &m.Track, nil)
		}
	case "trackUnpublished":
		if part, pub := r.find(m); pub != nil && !part.local {
			r.removePublication(part, pub)
		}
	case "trackMuted":
		part, pub := r.find(m)
		if pub == nil {
			return nil
		}
		if t := r.localTrack(pub); t != nil {
			r.ownTrackMuted(conn, t, m.Muted)
			return nil
		}
		if pub.muted != m.Muted {
			pub.muted = m.Muted
			r.emit(TrackMuted{part, pub, m.Muted})
		}
	case "subscriptionPaused", "subscriptionResumed":
		paused := m.Type == "subscriptionPaused"
		for _, s := range r.subs {
			if s.pub.sid != m.TrackSID {
				continue
			}
			was := s.pub.paused || s.unsure
			s.pub.paused, s.unsure = paused, false
			if was != paused {
				r.emit(TrackPaused{s.part, s.pub, paused})
			}
		}
	case "moderation":
		r.handleModeration(m)
	case "moderationStatus":
		r.modStatus = ModerationStatus{Available: m.Available == nil || *m.Available, FailMode: parseFailMode(m.FailMode), ProcessedIn: m.ProcessedIn}
		// A recovery covers every track. Those that are still not analysed for
		// a reason of their own are named again right behind this message.
		r.settleModeration(true)
		r.emit(ModerationStatusChanged{r.modStatus})
	case "trackModerationStatus":
		r.handleTrackStatus(m)
	case "error":
		if pm, ok := r.pendingMutes[m.ReplyTo]; ok && m.ReplyTo != 0 {
			delete(r.pendingMutes, m.ReplyTo)
			if t := pm.track; slices.Contains(r.locals, t) && t.muted != pm.previous {
				t.muted = pm.previous
				if r.applyMute(t) {
					r.emit(TrackMuted{r.local, t.pub, t.pub.muted})
				}
			}
			return nil
		}
		if !m.Fatal && !r.notePushback(m) {
			r.log.Info("server error", "code", m.Code, "message", m.Message)
		}
	}
	return nil
}

// ownTrackMuted applies trackMuted for an own track. Only the server reports
// own tracks, and only when its own mute changed (the REST API); muted is the
// effective state. So a message while the server mutes the track is the lift,
// even with muted true: the server then still holds the publisher's mute.
func (r *Room) ownTrackMuted(conn *signalConn, t *LocalTrack, muted bool) {
	if !muted || t.serverMuted {
		t.serverMuted = false
		// The server still holds a mute of the publisher's that the program
		// has lifted since (an unmute refused while the server muted the
		// track, or lost with a connection): what the program chose stands.
		if muted && !t.muted {
			sid := t.pub.sid
			r.post(func() { conn.send(map[string]any{"type": "mute", "trackSid": sid, "muted": false}) })
		}
	} else {
		t.serverMuted = true
	}
	if r.applyMute(t) {
		r.emit(TrackMuted{r.local, t.pub, t.pub.muted})
	}
}

func (r *Room) find(m *wireMessage) (*Participant, *Publication) {
	part := r.bySID(m.ParticipantSID)
	if part == nil {
		return nil, nil
	}
	return part, part.find(m.TrackSID)
}

func (r *Room) localTrack(pub *Publication) *LocalTrack {
	for _, t := range r.locals {
		if t.pub == pub {
			return t
		}
	}
	return nil
}

func (r *Room) handleModeration(m *wireMessage) {
	part, pub := r.find(m)
	switch state := ModerationState(m.State); state {
	case ModerationFlagged, ModerationClear:
		if pub == nil {
			return
		}
		action := parseAction(m.Action)
		pub.mod = Moderation{State: state}
		if state == ModerationFlagged {
			pub.mod.Action = action
		}
		r.emit(ModerationChanged{Participant: part, Publication: pub, State: state, Category: m.Category, Action: action, IncidentID: m.IncidentID})
	case ModerationPaused:
		// Not analysed: nothing to conceal here. With fail mode "open" the
		// video flows on; with "closed" the server holds it back.
		pause := (&wirePause{Reason: m.Reason, ResumesAt: m.ResumesAt}).pause()
		mod := Moderation{State: ModerationPaused, Pause: pause}
		if pub == nil {
			// About an own track whose sid the answer has not told us yet.
			if part == r.local && len(r.earlyStatus) < maxEarlyStatus {
				r.earlyStatus[m.TrackSID] = mod
			}
			return
		}
		pub.mod = mod
		r.emit(ModerationChanged{Participant: part, Publication: pub, State: state, Reason: pause.Reason, ResumesAt: pause.ResumesAt})
	case ModerationResumed:
		if pub == nil {
			if part == r.local {
				delete(r.earlyStatus, m.TrackSID)
			}
			return
		}
		// A track that was flagged when the pause began stays flagged until
		// a verdict clears it.
		if pub.mod.State != ModerationFlagged {
			pub.mod = Moderation{State: ModerationClear}
		}
		r.emit(ModerationChanged{Participant: part, Publication: pub, State: state})
	}
}

func (r *Room) handleTrackStatus(m *wireMessage) {
	mod := Moderation{State: ModerationState(m.trackModeration())}
	switch mod.State {
	case ModerationUnavailable:
		mod.Reason, mod.FailMode = m.Reason, parseFailMode(m.FailMode)
	case ModerationClear, ModerationFlagged:
	case ModerationOff:
		// A change of the project's settings: the track is not moderated any more.
	default:
		return
	}
	part, pub := r.find(m)
	if pub == nil {
		// About an own track whose sid the answer has not told us yet.
		if part == r.local && len(r.earlyStatus) < maxEarlyStatus {
			r.earlyStatus[m.TrackSID] = mod
		}
		return
	}
	if pub.kind != KindVideo {
		return
	}
	if mod.State == ModerationFlagged {
		mod.Action = pub.mod.Action // comes with "moderation" only
	}
	pub.mod = mod
	r.emit(TrackModerationChanged{part, pub, mod})
}

// settleModeration brings tracks in line with the moderation service. With
// all, a service that is available covers every track; without, only own
// tracks that have no reason of their own (after joined, the tracks of others
// carry the server's word).
func (r *Room) settleModeration(all bool) {
	settle := func(pub *Publication) {
		switch {
		case !r.modStatus.Available && pub.mod.State == ModerationClear:
			pub.mod = Moderation{State: ModerationUnavailable}
		case r.modStatus.Available && pub.mod.State == ModerationUnavailable && (all || pub.mod.FailMode == ""):
			pub.mod = Moderation{State: ModerationClear}
		}
	}
	for _, pub := range r.local.pubs {
		settle(pub)
	}
	if !all {
		return
	}
	for _, part := range r.parts {
		for _, pub := range part.pubs {
			settle(pub)
		}
	}
}
