package purpleume

import (
	"encoding/json"
	"fmt"
	"time"
)

// Event is the envelope delivered to webhook endpoints and listed by
// GET /v1/events. The shape of Data depends on Type; use the typed accessors
// (RoomData, ParticipantData, ...).
type Event struct {
	ID   string    `json:"id"`
	Type EventType `json:"type"`
	// Created is in Unix seconds.
	Created int64 `json:"created"`
	// Region is nil for project-wide events such as usage.free_tier_threshold.
	Region     *string         `json:"region"`
	Project    string          `json:"project"`
	APIVersion string          `json:"apiVersion"`
	Data       json.RawMessage `json:"data"`
}

// CreatedTime returns Created as a time.
func (e *Event) CreatedTime() time.Time { return time.Unix(e.Created, 0).UTC() }

// RoomUsage is RoomEventData.usage, present on room.finished.
type RoomUsage struct {
	DurationSeconds    int64 `json:"durationSeconds"`
	ParticipantMinutes int64 `json:"participantMinutes"`
	ModerationMinutes  int64 `json:"moderationMinutes"`
	PeakParticipants   int64 `json:"peakParticipants"`
}

// RoomEventData is the data of room.started and room.finished.
type RoomEventData struct {
	Room RoomRef `json:"room"`
	// Usage is set on room.finished.
	Usage *RoomUsage `json:"usage,omitempty"`
}

// ParticipantEventData is the data of participant.joined and participant.left.
type ParticipantEventData struct {
	Room        RoomRef        `json:"room"`
	Participant ParticipantRef `json:"participant"`
	// Reason is set on participant.left: left, kicked, banned, replaced,
	// timeout, room_closed, account_suspended, moderation, server_restart,
	// free_allowance_exhausted (a Free account's allowance is used up and
	// its room was closed). Newer servers may send reasons this SDK does not know yet.
	Reason string `json:"reason,omitempty"`
	// DurationSeconds is set on participant.left.
	DurationSeconds *int64 `json:"durationSeconds,omitempty"`
}

// TrackEventData is the data of track.published and track.unpublished.
type TrackEventData struct {
	Room        RoomRef        `json:"room"`
	Participant ParticipantRef `json:"participant"`
	Track       TrackRef       `json:"track"`
}

// ModerationFlaggedData is the data of moderation.flagged.
type ModerationFlaggedData struct {
	IncidentID  string             `json:"incidentId"`
	Room        RoomRef            `json:"room"`
	Participant ParticipantRef     `json:"participant"`
	Track       TrackRef           `json:"track"`
	Category    ModerationCategory `json:"category"`
	Score       float64            `json:"score"`
	Action      ModerationAction   `json:"action"`
	ProcessedIn string             `json:"processedIn,omitempty"`
}

// ModerationAvailabilityData is the data of moderation.unavailable and
// moderation.recovered.
type ModerationAvailabilityData struct {
	FailMode      FailMode `json:"failMode"`
	AffectedRooms *int64   `json:"affectedRooms,omitempty"`
}

// FreeTierThresholdData is the data of usage.free_tier_threshold.
type FreeTierThresholdData struct {
	// Meter is "free_allowance" (the free tier, an amount: Used and
	// Included are then micro-dollars), "spending_limit" (Pro and Business
	// plans: Used is the billed usage and Included the spending limit, both
	// micro-dollars) or a meter name.
	Meter string `json:"meter"`
	// Percent is 80 or 100.
	Percent  int   `json:"percent"`
	Used     int64 `json:"used"`
	Included int64 `json:"included"`
	// UsedUSD and AllowanceUSD are the dollars of a "free_allowance" event
	// (usage and allowance, "80.00", "300.00") or of a "spending_limit"
	// event (billed usage and the limit).
	UsedUSD      string `json:"usedUsd,omitempty"`
	AllowanceUSD string `json:"allowanceUsd,omitempty"`
	// PeriodStart is the start of the billing period the free tier is
	// counted in (UTC, inclusive).
	PeriodStart time.Time `json:"periodStart"`
	// PeriodEnd is the end of that billing period (UTC, exclusive).
	PeriodEnd time.Time `json:"periodEnd"`
}

// WebhookTestData is the data of webhook.test.
type WebhookTestData struct {
	Message string `json:"message,omitempty"`
}

// dataAs decodes e.Data when e.Type is one of types.
func dataAs[T any](e *Event, types ...EventType) (*T, error) {
	for _, t := range types {
		if e.Type == t {
			var v T
			if err := json.Unmarshal(e.Data, &v); err != nil {
				return nil, fmt.Errorf("purpleume: decode %s data: %w", e.Type, err)
			}
			return &v, nil
		}
	}
	return nil, fmt.Errorf("purpleume: event %s is of type %q, which does not carry this data", e.ID, e.Type)
}

// RoomData returns the data of a room.started or room.finished event.
func (e *Event) RoomData() (*RoomEventData, error) {
	return dataAs[RoomEventData](e, EventRoomStarted, EventRoomFinished)
}

// ParticipantData returns the data of a participant.joined or participant.left event.
func (e *Event) ParticipantData() (*ParticipantEventData, error) {
	return dataAs[ParticipantEventData](e, EventParticipantJoined, EventParticipantLeft)
}

// TrackData returns the data of a track.published or track.unpublished event.
func (e *Event) TrackData() (*TrackEventData, error) {
	return dataAs[TrackEventData](e, EventTrackPublished, EventTrackUnpublished)
}

// ModerationFlaggedData returns the data of a moderation.flagged event.
func (e *Event) ModerationFlaggedData() (*ModerationFlaggedData, error) {
	return dataAs[ModerationFlaggedData](e, EventModerationFlagged)
}

// ModerationAvailabilityData returns the data of a moderation.unavailable or
// moderation.recovered event.
func (e *Event) ModerationAvailabilityData() (*ModerationAvailabilityData, error) {
	return dataAs[ModerationAvailabilityData](e, EventModerationUnavailable, EventModerationRecovered)
}

// FreeTierThresholdData returns the data of a usage.free_tier_threshold event.
func (e *Event) FreeTierThresholdData() (*FreeTierThresholdData, error) {
	return dataAs[FreeTierThresholdData](e, EventFreeTierThreshold)
}

// WebhookTestData returns the data of a webhook.test event.
func (e *Event) WebhookTestData() (*WebhookTestData, error) {
	return dataAs[WebhookTestData](e, EventWebhookTest)
}
