package rtc

import (
	"slices"
	"time"
)

// kept is what the program wanted of a track before the session was lost.
type kept struct {
	subscribed bool
	quality    Quality
}

// trackKey is what a track is, whatever its id.
type trackKey struct{ identity, source, kind string }

func (r *Room) addParticipant(w *wireParticipant) {
	if stale := r.byIdentity(w.Identity); stale != nil {
		r.removeParticipant(stale, "")
	}
	part := &Participant{room: r, sid: w.SID, identity: w.Identity, name: w.Name, metadata: w.Metadata}
	r.parts = append(r.parts, part)
	r.emit(ParticipantJoined{part})
	r.addPublications(part, w, nil)
}

func (r *Room) addPublications(part *Participant, w *wireParticipant, keep map[trackKey]kept) {
	for i := range w.Tracks {
		t := &w.Tracks[i]
		if !t.ok() {
			continue
		}
		if k, ok := keep[trackKey{w.Identity, t.Source, t.Kind}]; ok {
			r.addPublication(part, t, &k)
		} else {
			r.addPublication(part, t, nil)
		}
	}
}

func (r *Room) removeParticipant(part *Participant, reason string) {
	for _, pub := range slices.Clone(part.pubs) {
		r.removePublication(part, pub)
	}
	r.parts = slices.DeleteFunc(r.parts, func(x *Participant) bool { return x == part })
	r.emit(ParticipantLeft{part, reason})
}

func (r *Room) addPublication(part *Participant, t *wireTrack, k *kept) {
	if part.find(t.SID) != nil {
		return
	}
	pub := &Publication{
		room: r, owner: part, sid: t.SID, kind: Kind(t.Kind), source: Source(t.Source),
		muted: t.Muted, layers: t.Layers, quality: QualityAuto, mod: parseModeration(t),
	}
	want := r.opts.Subscribe == SubscribeAll || (r.opts.Subscribe == SubscribeAudio && pub.kind == KindAudio)
	if k != nil {
		want, pub.quality = k.subscribed, k.quality
	}
	part.pubs = append(part.pubs, pub)
	r.emit(TrackPublished{part, pub})
	if want && r.perms.CanSubscribe {
		r.startSub(pub)
	}
}

func (r *Room) removePublication(part *Participant, pub *Publication) {
	pub.gone = true
	if r.endSub(pub, errf(CodeNotConnected, "the track is gone")) {
		r.dirty = true // frees its section
	}
	part.removePub(pub)
	r.emit(TrackUnpublished{part, pub})
}

// adopt makes conn the room's connection and applies what joined says.
func (r *Room) adopt(conn *signalConn, m *wireMessage, askedResume bool) error {
	r.resumeToken = m.ResumeToken
	r.resumeWindow = time.Duration(m.ResumeWindowMs) * time.Millisecond
	r.pingInterval = time.Duration(m.PingIntervalMs) * time.Millisecond
	if r.pingInterval <= 0 {
		r.pingInterval = 10 * time.Second
	}
	first := r.local == nil
	resumed := askedResume && m.Resumed && r.peer != nil && m.Participant.SID == r.local.sid

	var fresh *peer
	if !resumed {
		var err error
		if fresh, err = r.newPeer(m.ICEServers); err != nil {
			return err
		}
	}

	r.mu.Lock()
	old := r.peer
	r.earlyStatus, r.pendingMutes, r.outbox = map[string]Moderation{}, map[int64]pendingMute{}, nil
	r.conn, r.state = conn, StateConnected
	r.limits = m.Limits
	g := &m.Participant.Grants
	r.perms = Permissions{CanPublish: g.Publish, CanSubscribe: g.Subscribe, CanSendMessage: m.Data != nil && (g.Message == nil || *g.Message)}
	for _, s := range g.Sources {
		r.perms.Sources = append(r.perms.Sources, Source(s))
	}
	before, mod := r.modStatus, &m.JoinedModeration
	r.moderated, r.unmoderated = mod.Enabled, ""
	if !mod.Enabled {
		r.unmoderated = mod.UnmoderatedReason
	}
	r.modStatus = ModerationStatus{Available: mod.Available == nil || *mod.Available, FailMode: parseFailMode(mod.FailMode), ProcessedIn: mod.ProcessedIn}
	if resumed {
		r.applyResumed(conn, m)
	} else {
		r.peer = fresh
		r.applyFresh(m)
	}
	r.settleModeration(false)
	if !first {
		if before != r.modStatus {
			r.emit(ModerationStatusChanged{r.modStatus})
		}
		r.emit(Reconnected{Resumed: resumed})
	}
	sid := r.local.sid
	r.mu.Unlock()

	if resumed {
		// pion cannot take an offer back, so one without an answer is sent
		// again as it was. What is different by now follows in the next.
		if o := r.peer.offer; o != nil {
			o.again = true
		}
		r.applyICEServers(r.peer, m.ICEServers)
	} else if old != nil {
		old.close()
	}
	if r.msgs != nil {
		r.msgs.update(conn.url, sid, m.Data)
	}
	return nil
}

func (r *Room) applyICEServers(p *peer, servers []wireICEServer) {
	if err := p.pc.SetConfiguration(r.peerConfig(servers)); err != nil {
		r.log.Warn("could not apply new ICE servers", "err", err)
	}
}

// applyFresh sets up a new session: what the program had published and
// subscribed to is wanted again.
func (r *Room) applyFresh(m *wireMessage) {
	w := &m.Participant
	if r.local == nil {
		r.local = &Participant{room: r, local: true, identity: w.Identity}
	}
	r.local.sid, r.local.name, r.local.metadata = w.SID, w.Name, w.Metadata
	r.name, r.sid = m.Room.Name, m.Room.SID

	keep := map[trackKey]kept{}
	for _, part := range r.parts {
		for _, pub := range part.pubs {
			keep[trackKey{part.identity, string(pub.source), string(pub.kind)}] = kept{r.subscription(pub) != nil, pub.quality}
		}
	}
	for _, part := range slices.Clone(r.parts) {
		if !slices.ContainsFunc(m.Participants, func(w wireParticipant) bool { return w.Identity == part.identity }) {
			r.removeParticipant(part, "")
			continue
		}
		for _, pub := range slices.Clone(part.pubs) {
			r.removePublication(part, pub)
		}
	}
	for _, t := range r.locals {
		if t.pub != nil {
			r.forgetPub(t)
		}
		// A mute by the server was about the old track, and is not the
		// publisher's: the publisher's own mute stands and is said with the
		// new publication.
		t.serverMuted = false
		r.applyMute(t)
	}
	for i := range m.Participants {
		w := &m.Participants[i]
		if w.SID == "" || w.Identity == "" {
			continue
		}
		part := r.byIdentity(w.Identity)
		if part == nil {
			r.addParticipant(w)
			continue
		}
		part.sid, part.name, part.metadata = w.SID, w.Name, w.Metadata
		r.addPublications(part, w, keep)
	}
	r.iceRestart = false
	r.dirty = len(r.locals) > 0 || len(r.subs) > 0
}

// applyResumed brings the room in line with what happened while the
// connection was away: events are not sent again.
func (r *Room) applyResumed(conn *signalConn, m *wireMessage) {
	r.local.name, r.local.metadata = m.Participant.Name, m.Participant.Metadata
	for i := range m.Participant.Tracks {
		r.reconcileLocal(conn, &m.Participant.Tracks[i])
	}
	for _, part := range slices.Clone(r.parts) {
		if !slices.ContainsFunc(m.Participants, func(w wireParticipant) bool { return w.SID == part.sid }) {
			r.removeParticipant(part, "")
		}
	}
	for i := range m.Participants {
		w := &m.Participants[i]
		if w.SID == "" || w.Identity == "" {
			continue
		}
		part := r.bySID(w.SID)
		if part == nil {
			r.addParticipant(w)
			continue
		}
		part.name, part.metadata = w.Name, w.Metadata
		for _, pub := range slices.Clone(part.pubs) {
			i := slices.IndexFunc(w.Tracks, func(t wireTrack) bool { return t.SID == pub.sid })
			if i < 0 {
				r.removePublication(part, pub)
				continue
			}
			t := &w.Tracks[i]
			if pub.muted != t.Muted {
				pub.muted = t.Muted
				r.emit(TrackMuted{part, pub, t.Muted})
			}
			pub.layers, pub.mod = t.Layers, parseModeration(t)
		}
		r.addPublications(part, w, nil) // leaves out the ones it knows
	}
	// Nothing is paused unless the server says so again, right behind this.
	for _, s := range r.subs {
		if s.pub.paused {
			s.pub.paused, s.unsure = false, true
		}
	}
	r.dirty, r.iceRestart = true, true
}

// reconcileLocal applies what the server says about an own track after a resume.
func (r *Room) reconcileLocal(conn *signalConn, w *wireTrack) {
	pub := r.local.find(w.SID)
	if pub == nil {
		return
	}
	t := r.localTrack(pub)
	if t == nil {
		return
	}
	// A mute by the server is the server's to lift; the publisher's own is
	// the program's to state, and is kept apart from the server's.
	muted, sid := t.muted, w.SID
	if w.Muted && w.MutedBy == "server" {
		t.serverMuted = true
		// The server takes the publisher's mute while it mutes the track too;
		// ours may have been lost with the connection.
		if muted {
			r.post(func() { conn.send(map[string]any{"type": "mute", "trackSid": sid, "muted": true}) })
		}
	} else {
		// An unknown mutedBy counts as the publisher's. A server mute from
		// before the drop was lifted during it.
		t.serverMuted = false
		if muted != w.Muted {
			// Our last word was lost with the connection: say it again.
			r.post(func() { conn.send(map[string]any{"type": "mute", "trackSid": sid, "muted": muted}) })
		}
	}
	if r.applyMute(t) {
		r.emit(TrackMuted{r.local, pub, pub.muted})
	}
	if pub.kind != KindVideo || w.Moderation == "" {
		return
	}
	mod := parseModeration(w)
	if mod.State == ModerationUnavailable && w.ModerationFailMode != "" {
		mod.FailMode, mod.Reason = parseFailMode(w.ModerationFailMode), w.ModerationReason
	}
	was := pub.mod
	pub.mod = mod
	if was != mod && (mod.FailMode != "" || (was.FailMode != "" && mod.State == ModerationClear)) {
		r.emit(TrackModerationChanged{r.local, pub, mod})
	}
}

func (r *Room) setReconnecting() {
	r.mu.Lock()
	r.state, r.conn = StateReconnecting, nil
	r.mu.Unlock()
	if r.msgs != nil {
		r.msgs.pause()
	}
}

// finish ends the room.
func (r *Room) finish(reason DisconnectReason, err *Error) {
	r.cancel()
	if r.msgs != nil {
		r.msgs.stop()
	}
	r.mu.Lock()
	r.state, r.conn = StateDisconnected, nil
	if err != nil {
		r.err = err
	}
	gone := errf(CodeNotConnected, "the room has ended")
	for _, s := range slices.Clone(r.subs) {
		r.endSub(s.pub, gone)
	}
	for _, t := range slices.Clone(r.locals) {
		r.dropLocal(t, gone)
	}
	p := r.peer
	r.peer = nil
	ev := Disconnected{Reason: reason, Err: r.err}
	r.mu.Unlock()
	if p != nil {
		p.close()
	}
	r.emit(ev)
	r.events.close()
	close(r.finished)
	// Done (and Close) wait until OnEvent has seen every event, Disconnected
	// last, so a program that waits for them gets no event afterwards.
	go func() {
		<-r.events.done
		close(r.ended)
	}()
}
