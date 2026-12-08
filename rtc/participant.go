package rtc

import (
	"slices"
	"sync"
)

// Participant is somebody in the room. The program itself is one too
// (Room.LocalParticipant). It is safe for concurrent use.
type Participant struct {
	room  *Room
	local bool

	// guarded by room.mu
	sid, identity, name, metadata string
	pubs                          []*Publication // in the order they were published
}

// SID is the id of this session. It changes when the participant joins again.
func (p *Participant) SID() string {
	p.room.mu.Lock()
	defer p.room.mu.Unlock()
	return p.sid
}

// Identity is the identity from the connection token, unique in the room.
func (p *Participant) Identity() string { return p.identity }

// Name is the display name from the token, or empty.
func (p *Participant) Name() string {
	p.room.mu.Lock()
	defer p.room.mu.Unlock()
	return p.name
}

// Metadata is the opaque string from the token, or empty.
func (p *Participant) Metadata() string {
	p.room.mu.Lock()
	defer p.room.mu.Unlock()
	return p.metadata
}

// IsLocal reports whether this is the program itself.
func (p *Participant) IsLocal() bool { return p.local }

// Publications are the tracks the participant publishes now.
func (p *Participant) Publications() []*Publication {
	p.room.mu.Lock()
	defer p.room.mu.Unlock()
	return slices.Clone(p.pubs)
}

func (p *Participant) find(sid string) *Publication {
	for _, pub := range p.pubs {
		if pub.sid == sid {
			return pub
		}
	}
	return nil
}

func (p *Participant) removePub(pub *Publication) {
	p.pubs = slices.DeleteFunc(p.pubs, func(x *Publication) bool { return x == pub })
}

// Publication is a track that a participant publishes. It is safe for
// concurrent use.
type Publication struct {
	room   *Room
	owner  *Participant
	sid    string
	kind   Kind
	source Source

	// guarded by room.mu
	muted bool
	// own tracks only: who holds the mute
	mutedByServer, mutedByPublisher bool
	paused                          bool
	gone                            bool
	layers                          []Layer
	quality                         Quality
	mod                             Moderation
}

// SID is the id of the track.
func (p *Publication) SID() string { return p.sid }

// Kind is the kind of media.
func (p *Publication) Kind() Kind { return p.kind }

// Source says what the track captures.
func (p *Publication) Source() Source { return p.source }

// Muted reports whether the track is muted, by its publisher or by the server.
func (p *Publication) Muted() bool {
	p.room.mu.Lock()
	defer p.room.mu.Unlock()
	return p.muted
}

// MutedByServer reports whether the server has muted this own track (the
// REST API, for example a host muting a participant). Only the server can
// lift it: Room.SetMuted(track, false) fails with CodeForbidden meanwhile.
// Muted is true as well. Always false for the tracks of others.
func (p *Publication) MutedByServer() bool {
	p.room.mu.Lock()
	defer p.room.mu.Unlock()
	return p.mutedByServer
}

// MutedByPublisher reports whether the program has muted this own track
// itself (Room.SetMuted). It is kept apart from MutedByServer: an own track
// the server has muted can be muted too, and then stays muted when the
// server lifts its mute. Muted is MutedByPublisher || MutedByServer. Always
// false for the tracks of others.
func (p *Publication) MutedByPublisher() bool {
	p.room.mu.Lock()
	defer p.room.mu.Unlock()
	return p.mutedByPublisher
}

// Paused reports whether the server holds back this subscribed video because
// the connection of this participant cannot carry it.
func (p *Publication) Paused() bool {
	p.room.mu.Lock()
	defer p.room.mu.Unlock()
	return p.paused
}

// Layers are the simulcast layers of a video track, lowest first; empty for a
// track with a single encoding.
func (p *Publication) Layers() []Layer {
	p.room.mu.Lock()
	defer p.room.mu.Unlock()
	return slices.Clone(p.layers)
}

// Moderation is the moderation state of the track.
func (p *Publication) Moderation() Moderation {
	p.room.mu.Lock()
	defer p.room.mu.Unlock()
	return p.mod
}

// ModerationPause says why the account's moderation is paused; nil unless
// Moderation().State is ModerationPaused. A paused track is not analysed and
// not concealed: its video flows.
func (p *Publication) ModerationPause() *ModerationPause {
	p.room.mu.Lock()
	defer p.room.mu.Unlock()
	if p.mod.Pause == nil {
		return nil
	}
	c := *p.mod.Pause
	return &c
}

// Concealed reports whether the picture must not be shown as it is now: it was
// flagged with the action blur or block, or it is not analysed while the
// project wants unanalysed video held back. With blur the media keeps
// arriving, and whoever shows, records or forwards it has to hide it. A
// program that does so checks this for every frame.
func (p *Publication) Concealed() bool {
	p.room.mu.Lock()
	defer p.room.mu.Unlock()
	if p.kind != KindVideo {
		return false
	}
	switch p.mod.State {
	case ModerationFlagged:
		return p.mod.Action != ActionNotify
	case ModerationUnavailable:
		mode := p.mod.FailMode
		if mode == "" {
			mode = p.room.modStatus.FailMode
		}
		return mode == FailClosed
	}
	return false
}

// SetQuality sets the highest quality wanted of a video that is published in
// several layers. A lower one saves bandwidth and decoding.
func (p *Publication) SetQuality(q Quality) error {
	switch q {
	case "":
		q = QualityAuto
	case QualityAuto, QualityLow, QualityMedium, QualityHigh:
	default:
		return errf(CodeInvalidRequest, "unknown quality %q", q)
	}
	return p.room.setQuality(p, q)
}

func parseAction(s string) ModerationAction {
	switch a := ModerationAction(s); a {
	case ActionBlur, ActionBlock, ActionDisconnect:
		return a
	}
	return ActionNotify
}

func parseFailMode(s string) FailMode {
	if s == string(FailClosed) {
		return FailClosed
	}
	return FailOpen
}

// parseModeration reads the moderation of a track object.
func parseModeration(t *wireTrack) Moderation {
	m := Moderation{State: ModerationState(t.Moderation)}
	switch m.State {
	case ModerationFlagged:
		m.Action = parseAction(t.ModerationAction)
	case ModerationPaused:
		m.Pause = t.ModerationPause.pause()
	case ModerationClear, ModerationUnavailable:
	default:
		m.State = ModerationOff
	}
	return m
}

// subscription is a track that is received, or is going to be.
type subscription struct {
	part  *Participant
	pub   *Publication
	track *RemoteTrack

	// guarded by room.mu
	answered bool    // the server has bound it
	sentQ    Quality // the quality the server knows
	unsure   bool    // paused before a resume; the server has not said so again

	once sync.Once
	done chan struct{} // closed when settled
	err  error
}

func newSubscription(part *Participant, pub *Publication) *subscription {
	s := &subscription{part: part, pub: pub, done: make(chan struct{})}
	s.track = newRemoteTrack(pub)
	return s
}

func (s *subscription) settle(err *Error) {
	s.once.Do(func() {
		if err != nil {
			s.err = err
		}
		close(s.done)
	})
}
