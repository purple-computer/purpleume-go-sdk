package rtc

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/pion/webrtc/v4"
)

// Kind is the kind of media of a track.
type Kind string

// Kinds of media.
const (
	KindAudio Kind = "audio"
	KindVideo Kind = "video"
)

// Source says what a track captures.
type Source string

// Track sources. SourceScreen goes with both kinds (the picture and its sound).
const (
	SourceCamera     Source = "camera"
	SourceMicrophone Source = "microphone"
	SourceScreen     Source = "screen"
)

// Layer is one simulcast layer of a video track.
type Layer struct {
	RID    string `json:"rid"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

// Quality is the highest quality wanted of a video track that is sent in
// several layers.
type Quality string

// Qualities. The server picks a lower layer when the network needs it.
const (
	QualityAuto   Quality = "auto"
	QualityLow    Quality = "low"
	QualityMedium Quality = "medium"
	QualityHigh   Quality = "high"
)

// SubscribeMode says which tracks of others are received without being asked for.
type SubscribeMode int

// Subscribe modes.
const (
	SubscribeAll   SubscribeMode = iota // audio and video, as in the browser SDK
	SubscribeAudio                      // audio only
	SubscribeNone                       // nothing; call Room.Subscribe
)

// Options configure Connect. The zero value is ready to use.
type Options struct {
	// Subscribe says which tracks are received automatically. Default SubscribeAll.
	Subscribe SubscribeMode
	// Messages opens the connection for Room.SendMessage and OnMessage.
	Messages bool

	// OnEvent is called for everything that happens in the room, one event at
	// a time and in order, on a goroutine of its own. It may call every method
	// of the room. While it runs, later events wait; start a goroutine for
	// work that takes long. Participants and tracks that were there first are
	// reported like new ones.
	OnEvent func(room *Room, ev Event)
	// OnMessage is called for every message received, one at a time and in
	// order, on a goroutine of its own. If it is so slow that the server has
	// to hold back too much, the connection for messages breaks and opens
	// again (MessagesStateChanged), and messages are missed.
	OnMessage func(room *Room, msg Message)

	// GetToken supplies a fresh connection token for the same room and
	// identity. It is called when the room has to connect again after the
	// token has expired, and after a server restart. Set it for a program
	// that stays longer than its token is valid: without it such a session
	// ends with ReasonUnauthorized at the next interruption.
	GetToken func(ctx context.Context) (string, error)

	// Reconnect changes how often and how fast a lost connection is tried
	// again. DisableReconnect ends the room instead.
	Reconnect        ReconnectPolicy
	DisableReconnect bool

	// URL overrides the server, for local development: wss:// or https://,
	// or ws:// and http:// to a loopback host. The default is the nearest
	// server of the token's region.
	URL string
	// DisableEdges connects to the region's URL without looking for a nearer server.
	DisableEdges bool
	// APIURL is where the list of servers comes from. Default https://api.purpleume.com.
	APIURL string

	// RelayOnly sends all media through a TURN server, for networks without
	// direct UDP.
	RelayOnly bool
	// Logger receives diagnostics. Tokens, addresses of messages and payloads
	// are never logged. Default: nothing is logged.
	Logger *slog.Logger
	// HTTPClient is used for the list of servers and to open WebSockets.
	HTTPClient *http.Client
	// ConfigureWebRTC is called with the settings of the WebRTC stack before
	// it is created, for port ranges, interfaces and the like.
	ConfigureWebRTC func(*webrtc.SettingEngine)
}

// ReconnectPolicy says how a lost connection is tried again. Delays grow from
// InitialDelay to MaxDelay, with jitter. Zero values mean the defaults.
type ReconnectPolicy struct {
	MaxAttempts  int           // default 10
	InitialDelay time.Duration // default 300 ms
	MaxDelay     time.Duration // default 5 s
}

func (p ReconnectPolicy) withDefaults() ReconnectPolicy {
	if p.MaxAttempts <= 0 {
		p.MaxAttempts = 10
	}
	if p.InitialDelay <= 0 {
		p.InitialDelay = 300 * time.Millisecond
	}
	if p.MaxDelay <= 0 {
		p.MaxDelay = 5 * time.Second
	}
	p.MaxDelay = max(p.MaxDelay, p.InitialDelay)
	return p
}

// Limits are what the server allows this participant.
type Limits struct {
	MaxPublishTracks   int `json:"maxPublishTracks"`
	MaxSubscribeTracks int `json:"maxSubscribeTracks"`
	MaxParticipants    int `json:"maxParticipants"`
	// Highest bitrates, in bits per second. Media above them is not accepted.
	MaxCameraBitrate int `json:"maxCameraBitrate"`
	MaxScreenBitrate int `json:"maxScreenBitrate"`
	// MaxResolution is "audio", "720p", "1080p" or "2160p". In an "audio"
	// room video cannot be published.
	MaxResolution string `json:"maxResolution"`
	// MaxMessageBytes is the largest signaling message the server takes.
	MaxMessageBytes int `json:"maxMessageBytes"`
}

// Permissions are what the connection token allows.
type Permissions struct {
	CanPublish     bool
	CanSubscribe   bool
	CanSendMessage bool
	Sources        []Source
}

// State is the state of the room's connection.
type State string

// Room states.
const (
	StateConnected    State = "connected"
	StateReconnecting State = "reconnecting"
	StateDisconnected State = "disconnected"
)

// DisconnectReason says why a room ended.
type DisconnectReason string

// Disconnect reasons.
const (
	ReasonClosed           DisconnectReason = "client_initiated"   // Close was called
	ReasonKicked           DisconnectReason = "kicked"             // removed by the REST API or by moderation
	ReasonRoomClosed       DisconnectReason = "room_closed"        // the room was closed by the REST API
	ReasonReplaced         DisconnectReason = "replaced"           // the same identity joined somewhere else
	ReasonUnauthorized     DisconnectReason = "unauthorized"       // the token was rejected
	ReasonForbidden        DisconnectReason = "forbidden"          // suspended account, banned identity, or a limit
	ReasonRateLimited      DisconnectReason = "rate_limited"       // only without reconnection
	ReasonRegionAtCapacity DisconnectReason = "region_at_capacity" // only without reconnection
	ReasonServerRestart    DisconnectReason = "server_restart"     // only without reconnection
	ReasonIdleTimeout      DisconnectReason = "idle_timeout"       // only without reconnection
	ReasonProtocolError    DisconnectReason = "protocol_error"     // client and server disagree; the SDK may be outdated
	ReasonReconnectFailed  DisconnectReason = "reconnect_failed"   // every attempt to connect again failed
	ReasonUnknown          DisconnectReason = "unknown"
)

// ModerationState is the moderation state of a track. Audio is always ModerationOff.
type ModerationState string

// Moderation states.
const (
	ModerationOff         ModerationState = "off" // not moderated (audio, or not by the project's settings)
	ModerationClear       ModerationState = "clear"
	ModerationFlagged     ModerationState = "flagged"
	ModerationUnavailable ModerationState = "unavailable" // not analysed now
	// ModerationPaused: the account's moderation is paused (Moderation.Pause
	// says why). The video flows and is not analysed; nothing is concealed.
	ModerationPaused ModerationState = "paused"
	// ModerationResumed is only the State of a ModerationChanged event: the
	// pause has ended and the track is ModerationClear again.
	ModerationResumed ModerationState = "resumed"
)

// ModerationPause says why the account's moderation is paused.
type ModerationPause struct {
	// Reason is "quota" (a Free account has used the billing period's free
	// moderation) or "review" (its sign-up is being reviewed). Newer servers
	// may send reasons this SDK does not know yet.
	Reason string
	// ResumesAt is when moderation is expected to resume (usually with
	// "quota"); zero when not known.
	ResumesAt time.Time
}

// ModerationAction is what the project does with a flagged track.
type ModerationAction string

// Moderation actions.
const (
	ActionNotify     ModerationAction = "notify"     // nothing but the event
	ActionBlur       ModerationAction = "blur"       // media keeps arriving; viewers must not see it clearly
	ActionBlock      ModerationAction = "block"      // the server withholds the media
	ActionDisconnect ModerationAction = "disconnect" // the publisher is removed
)

// FailMode is what happens to video that should be analysed but is not.
type FailMode string

// Fail modes.
const (
	FailOpen   FailMode = "open"   // it keeps flowing
	FailClosed FailMode = "closed" // the server withholds it
)

// Moderation is the moderation state of one publication.
type Moderation struct {
	State  ModerationState
	Action ModerationAction // while flagged
	// Reason and FailMode are set while this track, and not the service as a
	// whole, is not analysed.
	Reason   string
	FailMode FailMode
	// Pause is set exactly while State is ModerationPaused.
	Pause *ModerationPause
}

// ModerationStatus is the state of the moderation service for this room.
type ModerationStatus struct {
	Available   bool
	FailMode    FailMode
	ProcessedIn string // region where frames are analysed, if any
}

// Event is something that happened in the room. Use a type switch:
//
//	switch ev := ev.(type) {
//	case rtc.ParticipantJoined:
//	case rtc.TrackSubscribed:
//	case rtc.Disconnected:
//	}
//
// More event types may be added; ignore the ones you do not know.
type Event interface{ event() }

// ParticipantJoined reports somebody who entered, or was in the room first.
type ParticipantJoined struct{ Participant *Participant }

// ParticipantLeft reports that a participant is gone. Reason is the server's
// word (left, kicked, timeout, server_restart, ...), empty when it left while
// this room was reconnecting.
type ParticipantLeft struct {
	Participant *Participant
	Reason      string
}

// TrackPublished reports a new track of another participant.
type TrackPublished struct {
	Participant *Participant
	Publication *Publication
}

// TrackUnpublished reports that a track of another participant has ended.
type TrackUnpublished struct {
	Participant *Participant
	Publication *Publication
}

// TrackSubscribed reports that media of a track will arrive on Track. Read it
// until it returns io.EOF. After a server restart everything is subscribed
// again: the old track ends and this event comes again with a new one.
type TrackSubscribed struct {
	Participant *Participant
	Publication *Publication
	Track       *RemoteTrack
}

// SubscriptionFailed reports that the server refused a subscription, for
// example because Limits.MaxSubscribeTracks was reached.
type SubscriptionFailed struct {
	Participant *Participant
	Publication *Publication
	Err         error
}

// TrackMuted reports a mute or unmute, of others by anyone or of an own track
// by the server (Participant.IsLocal). For an own track it also fires when who
// holds the mute changes (Publication.MutedByServer, MutedByPublisher) while
// Muted stays the same.
type TrackMuted struct {
	Participant *Participant
	Publication *Publication
	Muted       bool
}

// TrackPaused reports that the server stopped or resumed a subscribed video
// because this participant's connection cannot carry it.
type TrackPaused struct {
	Participant *Participant
	Publication *Publication
	Paused      bool
}

// ModerationChanged reports that a video track was flagged or cleared, or
// that the account's moderation was paused or resumed for it. See
// Publication.Concealed for what a program that shows or records video has to do.
//
// With ModerationPaused the video is not analysed (with fail mode "open" it
// keeps flowing, with "closed" the server holds it back) and is not
// concealed; what to do with it (hold it back from public view, show
// a notice, or let it play) is the program's choice. Category, Action and
// IncidentID are empty for ModerationPaused and ModerationResumed.
type ModerationChanged struct {
	Participant *Participant
	Publication *Publication
	State       ModerationState // ModerationFlagged, ModerationClear, ModerationPaused or ModerationResumed
	Category    string          // sexual, violence, dangerous
	Action      ModerationAction
	IncidentID  string
	// Reason (quota, review, ...) and ResumesAt (zero when not known) are
	// set with ModerationPaused.
	Reason    string
	ResumesAt time.Time
}

// TrackModerationChanged reports that one video track is not analysed any
// more, or is again, or that a change of the project's moderation settings
// made it moderated or no longer moderated (ModerationOff).
type TrackModerationChanged struct {
	Participant *Participant
	Publication *Publication
	Moderation  Moderation
}

// ModerationStatusChanged reports a change of the moderation service.
type ModerationStatusChanged struct{ Status ModerationStatus }

// Reconnecting reports that the connection was lost and attempt Attempt to
// connect again starts after Delay.
type Reconnecting struct {
	Attempt int
	Delay   time.Duration
}

// Reconnected reports that the room is connected again. Own tracks keep
// working either way. Without Resumed the server started a new session:
// subscribed tracks have ended and are subscribed again.
type Reconnected struct{ Resumed bool }

// MediaConnectionChanged reports that the media connection (WebRTC) became
// connected, or stopped being connected. The room stays StateConnected while
// it is down: the SDK restarts ICE, and if media is not connected within 20
// seconds of an answer (or of being lost) it joins as a new session, with
// Reconnecting and Reconnected. When session after session joins but media
// never connects (more than ReconnectPolicy.MaxAttempts in a row), the room
// ends with ReasonReconnectFailed.
type MediaConnectionChanged struct{ Connected bool }

// MessagesStateChanged reports the state of the connection for messages.
// Messages sent by others while it was not MessagesOpen are missed.
type MessagesStateChanged struct{ State MessagesState }

// LimitExceeded reports that a limit of the plan or the room stopped
// something; the room stays connected. Limit is the server's name for it:
// "publish_tracks" or "subscribe_tracks" when a publication or a subscription
// was refused, "video_resolution" or "video_bitrate" when the server does not
// forward all of a published video because the room's class does not allow
// it, "unknown" when the server names none. Treat other values as opaque.
type LimitExceeded struct {
	Limit   string
	Message string
}

// RateLimited reports that the server dropped a request because this program
// sent too many; the room stays connected. RetryAfter is how long the server
// asks to wait, or zero.
type RateLimited struct{ RetryAfter time.Duration }

// Disconnected is the last event. Err is nil when the room ended on request,
// otherwise an *Error. When the server removed this participant, its Reason is
// the server's word for why: kicked, banned or moderation (with
// ReasonKicked), room_closed, replaced, account_suspended or
// free_allowance_exhausted.
type Disconnected struct {
	Reason DisconnectReason
	Err    error
}

func (ParticipantJoined) event()       {}
func (ParticipantLeft) event()         {}
func (TrackPublished) event()          {}
func (TrackUnpublished) event()        {}
func (TrackSubscribed) event()         {}
func (SubscriptionFailed) event()      {}
func (TrackMuted) event()              {}
func (TrackPaused) event()             {}
func (ModerationChanged) event()       {}
func (TrackModerationChanged) event()  {}
func (ModerationStatusChanged) event() {}
func (Reconnecting) event()            {}
func (Reconnected) event()             {}
func (MediaConnectionChanged) event()  {}
func (MessagesStateChanged) event()    {}
func (LimitExceeded) event()           {}
func (RateLimited) event()             {}
func (Disconnected) event()            {}
