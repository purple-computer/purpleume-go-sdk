package purpleume

import "time"

// Ptr returns a pointer to v. It is handy for the optional fields:
// purpleume.Ptr(false).
func Ptr[T any](v T) *T { return &v }

// Page is one page of a list. NextCursor is empty on the last page.
type Page[T any] struct {
	Data       []T    `json:"data"`
	NextCursor string `json:"nextCursor"`
}

// TokenRequest is the body of POST /v1/tokens.
type TokenRequest struct {
	Room     string `json:"room"`
	Identity string `json:"identity"`
	// Region defaults to the project's default region.
	Region   string `json:"region,omitempty"`
	Name     string `json:"name,omitempty"`
	Metadata string `json:"metadata,omitempty"`
	// TTL in seconds, 60 to 86400. Zero means the default (3600).
	TTL        int     `json:"ttl,omitempty"`
	Grants     *Grants `json:"grants,omitempty"`
	Moderation *bool   `json:"moderation,omitempty"`
	// MaxResolution is the room's maximum resolution ("" = 720p). "1080p" needs
	// the Business plan and "2160p" (4K) the Enterprise plan; a value above
	// the project's plan is refused (403 plan_resolution_limit).
	MaxResolution Resolution `json:"maxResolution,omitempty"`
	// ModerationMode is the room's moderation mode ("" = the project's
	// mode). Honoured only with allowTokenOverride; the first participant
	// fixes the room's mode.
	ModerationMode ModerationMode `json:"moderationMode,omitempty"`
}

// TokenResponse is the reply of POST /v1/tokens.
type TokenResponse struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expiresAt"`
	Region    string    `json:"region"`
	// RTCURL is informational; the client SDK derives it from the token's region.
	RTCURL string `json:"rtcUrl"`
}

// RegionStatus is the state of a region.
type RegionStatus string

// Region states.
const (
	RegionAvailable   RegionStatus = "available"
	RegionDegraded    RegionStatus = "degraded"
	RegionUnavailable RegionStatus = "unavailable"
	RegionPlanned     RegionStatus = "planned"
)

// RegionModerationMode says where a region's video moderation runs.
type RegionModerationMode string

// Moderation modes of a region.
const (
	ModerationLocal  RegionModerationMode = "local"
	ModerationRemote RegionModerationMode = "remote"
	ModerationNone   RegionModerationMode = "none"
)

// RegionModeration is Region.moderation.
type RegionModeration struct {
	Mode RegionModerationMode `json:"mode"`
	// ProcessedIn is the region frames are analysed in when Mode is "remote".
	ProcessedIn string `json:"processedIn,omitempty"`
}

// RegionEdge is an edge media node of a region. Users normally connect
// through an edge.
type RegionEdge struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	RTCURL  string `json:"rtcUrl"`
	PingURL string `json:"pingUrl"`
}

// RegionCore is a core of a region (global: Fremont, Amsterdam), where rooms
// live. Users normally connect through an edge; the client SDKs connect to a
// core directly only as a cover when no edge can be used.
type RegionCore struct {
	ID      string       `json:"id"`
	Name    string       `json:"name"`
	Status  RegionStatus `json:"status"`
	RTCURL  string       `json:"rtcUrl"`
	PingURL string       `json:"pingUrl"`
}

// Region is one entry of GET /v1/regions.
type Region struct {
	ID         string           `json:"id"`
	Name       string           `json:"name"`
	Status     RegionStatus     `json:"status"`
	RTCURL     string           `json:"rtcUrl"`
	PingURL    string           `json:"pingUrl"`
	Moderation RegionModeration `json:"moderation"`
	// Edges are the edge media nodes users normally connect through.
	Edges []RegionEdge `json:"edges,omitempty"`
	// Cores are the cores of the region, a cover for when no edge can be
	// used. Empty when the server lists none (older servers).
	Cores []RegionCore `json:"cores,omitempty"`
}

// Room is an active room.
type Room struct {
	Name   string `json:"name"`
	Region string `json:"region"`
	// SID is unique per room session: a room that empties and is joined again gets a new one.
	SID              string    `json:"sid"`
	CreatedAt        time.Time `json:"createdAt"`
	ParticipantCount int       `json:"participantCount"`
	Moderated        bool      `json:"moderated"`
}

// TrackKind is "audio" or "video".
type TrackKind string

// Track kinds.
const (
	KindAudio TrackKind = "audio"
	KindVideo TrackKind = "video"
)

// Track is a published track of a participant.
type Track struct {
	SID    string      `json:"sid"`
	Kind   TrackKind   `json:"kind"`
	Source TrackSource `json:"source"`
	Muted  bool        `json:"muted"`
	// Moderation is "off", "clear", "flagged" or "unavailable"; empty when not reported.
	Moderation string `json:"moderation,omitempty"`
}

// Participant is a participant of an active room.
type Participant struct {
	SID      string    `json:"sid"`
	Identity string    `json:"identity"`
	Name     string    `json:"name,omitempty"`
	Metadata string    `json:"metadata,omitempty"`
	JoinedAt time.Time `json:"joinedAt"`
	// Connection is how media reaches the server: "udp", "tcp" or "relay" (via TURN).
	Connection string  `json:"connection,omitempty"`
	Tracks     []Track `json:"tracks"`
}

// MuteParticipantRequest is the body of POST .../participants/{identity}/mute.
type MuteParticipantRequest struct {
	Muted bool `json:"muted"`
	// Sources limits the change to these sources. Empty means all.
	Sources []TrackSource `json:"sources,omitempty"`
}

// UsagePoint is one period of a usage report.
type UsagePoint struct {
	// Period is "2026-11-15" (day) or "2026-11" (month).
	Period             string `json:"period"`
	ParticipantMinutes int64  `json:"participantMinutes"`
	ModerationMinutes  int64  `json:"moderationMinutes"`
}

// UsageTotals sums a usage report.
type UsageTotals struct {
	ParticipantMinutes int64 `json:"participantMinutes"`
	ModerationMinutes  int64 `json:"moderationMinutes"`
}

// FreeTier is the free allowance of the account in its current billing
// period, all regions and all projects of the account. The billing period is
// the account's Stripe subscription period (before a subscription exists:
// monthly steps from the account's creation).
type FreeTier struct {
	// PeriodStart is the start of the current billing period (UTC,
	// inclusive). Zero if the server did not send it.
	PeriodStart time.Time `json:"periodStart,omitzero"`
	// PeriodEnd is the end of the current billing period (UTC, exclusive);
	// the free tier resets at this instant. Zero if the server did not send it.
	PeriodEnd time.Time `json:"periodEnd,omitzero"`

	// The per-meter included minutes are zero: the free tier is an amount
	// (AllowanceUSD) against which every meter counts at its price.
	ParticipantMinutesIncluded int64 `json:"participantMinutesIncluded"`
	// ParticipantMinutesUsed counts every room class (audio, 720p, 1080p).
	ParticipantMinutesUsed    int64 `json:"participantMinutesUsed"`
	ModerationMinutesIncluded int64 `json:"moderationMinutesIncluded"`
	ModerationMinutesUsed     int64 `json:"moderationMinutesUsed"`

	// UsedUSD is the period's usage at the published prices, in US dollars
	// with cents ("12.34"); empty if the server did not send it.
	UsedUSD string `json:"usedUsd,omitempty"`
	// AllowanceUSD is the free allowance of the period ("100.00").
	AllowanceUSD string `json:"allowanceUsd,omitempty"`
	// AllowanceExceeded: the account is on the Free plan and used up the
	// allowance; new joins are refused until PeriodEnd or a payment card.
	AllowanceExceeded bool `json:"allowanceExceeded,omitempty"`
	// Pro: the account has a payment card on file; no allowance applies.
	Pro bool `json:"pro,omitempty"`
}

// UsageReport is the reply of GET /v1/usage.
type UsageReport struct {
	From        string       `json:"from"`
	To          string       `json:"to"`
	Granularity string       `json:"granularity"`
	Data        []UsagePoint `json:"data"`
	Totals      UsageTotals  `json:"totals"`
	FreeTier    *FreeTier    `json:"freeTier,omitempty"`
}

// EventType is the `type` of an event.
type EventType string

// Event types.
const (
	EventRoomStarted           EventType = "room.started"
	EventRoomFinished          EventType = "room.finished"
	EventParticipantJoined     EventType = "participant.joined"
	EventParticipantLeft       EventType = "participant.left"
	EventTrackPublished        EventType = "track.published"
	EventTrackUnpublished      EventType = "track.unpublished"
	EventModerationFlagged     EventType = "moderation.flagged"
	EventModerationUnavailable EventType = "moderation.unavailable"
	EventModerationRecovered   EventType = "moderation.recovered"
	EventFreeTierThreshold     EventType = "usage.free_tier_threshold"
	EventWebhookTest           EventType = "webhook.test"
)

// WebhookEndpointInput creates a webhook endpoint.
type WebhookEndpointInput struct {
	// URL must be https:// and resolve to a public address.
	URL string `json:"url"`
	// Events to deliver. Empty means all.
	Events      []EventType `json:"events,omitempty"`
	Description string      `json:"description,omitempty"`
	// Enabled defaults to true.
	Enabled *bool `json:"enabled,omitempty"`
}

// WebhookEndpointPatch changes the fields that are set.
type WebhookEndpointPatch struct {
	URL *string `json:"url,omitempty"`
	// Events: a pointer to an empty slice subscribes to all events.
	Events      *[]EventType `json:"events,omitempty"`
	Description *string      `json:"description,omitempty"`
	Enabled     *bool        `json:"enabled,omitempty"`
}

// WebhookEndpoint is a webhook receiver.
type WebhookEndpoint struct {
	ID  string `json:"id"`
	URL string `json:"url"`
	// Events is empty when the endpoint receives every event type.
	Events      []EventType `json:"events"`
	Description string      `json:"description,omitempty"`
	Enabled     bool        `json:"enabled"`
	// DisabledReason is "manual" or "repeated_failures"; nil while enabled.
	DisabledReason *string    `json:"disabledReason"`
	CreatedAt      time.Time  `json:"createdAt"`
	LastSuccessAt  *time.Time `json:"lastSuccessAt"`
	LastFailureAt  *time.Time `json:"lastFailureAt"`
}

// WebhookEndpointWithSecret is an endpoint plus its signing secret
// ("whsec_..."), returned only by create and rotate. Store the secret: it is
// shown once.
type WebhookEndpointWithSecret struct {
	WebhookEndpoint
	Secret string `json:"secret"`
}

// DeliveryStatus is the state of a webhook delivery.
type DeliveryStatus string

// Delivery states.
const (
	DeliveryPending   DeliveryStatus = "pending"
	DeliverySucceeded DeliveryStatus = "succeeded"
	DeliveryFailed    DeliveryStatus = "failed"
	DeliveryRetrying  DeliveryStatus = "retrying"
)

// WebhookDelivery is one delivery of an event to an endpoint.
type WebhookDelivery struct {
	ID             string         `json:"id"`
	EventID        string         `json:"eventId"`
	EventType      EventType      `json:"eventType"`
	Status         DeliveryStatus `json:"status"`
	Attempts       int            `json:"attempts"`
	ResponseStatus *int           `json:"responseStatus"`
	DurationMs     *int           `json:"durationMs"`
	// Error is a short reason when the last attempt failed (timeout, tls, dns, http_5xx, ...).
	Error         *string    `json:"error"`
	CreatedAt     time.Time  `json:"createdAt"`
	NextAttemptAt *time.Time `json:"nextAttemptAt"`
}

// ModerationCategory is what a frame was flagged for.
type ModerationCategory string

// Moderation categories.
const (
	CategorySexual    ModerationCategory = "sexual"
	CategoryViolence  ModerationCategory = "violence"
	CategoryDangerous ModerationCategory = "dangerous"
)

// ModerationAction is what happens to a flagged track.
type ModerationAction string

// Moderation actions: notify (event only), blur (clients blur the track),
// block (the server stops forwarding it), disconnect (the participant is removed).
const (
	ActionNotify     ModerationAction = "notify"
	ActionBlur       ModerationAction = "blur"
	ActionBlock      ModerationAction = "block"
	ActionDisconnect ModerationAction = "disconnect"
)

// FailMode says what happens to moderated video while moderation is unavailable.
type FailMode string

// Fail modes: open keeps forwarding, closed stops until moderation recovers.
const (
	FailOpen   FailMode = "open"
	FailClosed FailMode = "closed"
)

// ModerationSettings are the project's moderation settings.
type ModerationSettings struct {
	// Enabled: moderate video tracks by default.
	Enabled bool `json:"enabled"`
	// Mode is the moderation mode of the project's rooms: auto (one frame
	// every 1-5 seconds) or fixed (one frame every second). Empty when the
	// server did not send it (an older server): auto.
	Mode ModerationMode `json:"mode,omitempty"`
	// Actions per category; categories that are absent use notify.
	Actions map[ModerationCategory]ModerationAction `json:"actions"`
	// Thresholds per category (0.5-0.99); absent means 0.8.
	Thresholds map[ModerationCategory]float64 `json:"thresholds,omitempty"`
	// Sources that are moderated: camera and/or screen.
	Sources               []TrackSource `json:"sources,omitempty"`
	FailMode              FailMode      `json:"failMode"`
	AllowTokenOverride    bool          `json:"allowTokenOverride"`
	AllowRemoteProcessing bool          `json:"allowRemoteProcessing"`
	// AllowExternalProcessing lets frames the first stage finds suspicious
	// go to the external moderation service of the second stage (default
	// true). Nil when the server did not send it (an older server).
	AllowExternalProcessing *bool `json:"allowExternalProcessing,omitempty"`
}

// ModerationSettingsPatch changes the fields that are set. Actions and
// Thresholds merge per category; Sources, when set, replaces the list.
type ModerationSettingsPatch struct {
	Enabled               *bool                                   `json:"enabled,omitempty"`
	Actions               map[ModerationCategory]ModerationAction `json:"actions,omitempty"`
	Thresholds            map[ModerationCategory]float64          `json:"thresholds,omitempty"`
	Sources               *[]TrackSource                          `json:"sources,omitempty"`
	FailMode              *FailMode                               `json:"failMode,omitempty"`
	Mode                  *ModerationMode                         `json:"mode,omitempty"`
	AllowTokenOverride    *bool                                   `json:"allowTokenOverride,omitempty"`
	AllowRemoteProcessing *bool                                   `json:"allowRemoteProcessing,omitempty"`
	// AllowExternalProcessing: false keeps every frame in-house (the first
	// stage alone decides, which is less accurate).
	AllowExternalProcessing *bool `json:"allowExternalProcessing,omitempty"`
}

// RoomRef identifies a room session in events and incidents.
type RoomRef struct {
	Name string `json:"name,omitempty"`
	SID  string `json:"sid,omitempty"`
	// CreatedAt is set on room.started and room.finished.
	CreatedAt *time.Time `json:"createdAt,omitempty"`
}

// ParticipantRef identifies a participant in events and incidents. Name and
// Metadata are set on participant.joined and participant.left only.
type ParticipantRef struct {
	SID      string `json:"sid,omitempty"`
	Identity string `json:"identity,omitempty"`
	Name     string `json:"name,omitempty"`
	Metadata string `json:"metadata,omitempty"`
}

// TrackRef identifies a track in events and incidents. Kind is set on track
// events only.
type TrackRef struct {
	SID    string      `json:"sid,omitempty"`
	Kind   TrackKind   `json:"kind,omitempty"`
	Source TrackSource `json:"source,omitempty"`
}

// ModerationIncident is one flagged moment. Metadata only: purpleUMe does not
// store video frames.
type ModerationIncident struct {
	ID          string             `json:"id"`
	CreatedAt   time.Time          `json:"createdAt"`
	Region      string             `json:"region"`
	Room        RoomRef            `json:"room"`
	Participant ParticipantRef     `json:"participant"`
	Track       TrackRef           `json:"track"`
	Category    ModerationCategory `json:"category"`
	Score       float64            `json:"score"`
	Action      ModerationAction   `json:"action"`
	ProcessedIn string             `json:"processedIn,omitempty"`
}
