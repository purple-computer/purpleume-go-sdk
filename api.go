package purpleume

import (
	"context"
	"iter"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// RegionParams selects the region of a room. The zero value (or nil) means
// the project's default region.
type RegionParams struct {
	Region string
}

func (p *RegionParams) query() url.Values {
	q := url.Values{}
	if p != nil {
		setIf(q, "region", p.Region)
	}
	return q
}

func setIf(q url.Values, key, value string) {
	if value != "" {
		q.Set(key, value)
	}
}

func setPage(q url.Values, cursor string, limit int) {
	setIf(q, "cursor", cursor)
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
}

func setSince(q url.Values, t time.Time) {
	if !t.IsZero() {
		q.Set("since", t.UTC().Format(time.RFC3339Nano))
	}
}

func roomPath(room string) (string, error) {
	if !ValidRoom(room) {
		return "", invalid("room", "must be 1-128 characters of A-Z a-z 0-9 _ . : -")
	}
	return "/v1/rooms/" + url.PathEscape(room), nil
}

func participantPath(room, identity string) (string, error) {
	p, err := roomPath(room)
	if err != nil {
		return "", err
	}
	if !ValidIdentity(identity) {
		return "", invalid("identity", "must be 1-128 characters of A-Z a-z 0-9 _ . : @ -")
	}
	return p + "/participants/" + url.PathEscape(identity), nil
}

func idPath(prefix, field, id string) (string, error) {
	if id == "" || len(id) > 128 {
		return "", invalid(field, "is required")
	}
	return prefix + url.PathEscape(id), nil
}

// paginate turns a page fetcher into an iterator over every item. It stops
// at the first error, which it yields with the zero item.
func paginate[T any](cursor string, fetch func(cursor string) (*Page[T], error)) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		// Every cursor already followed: one that comes back (A, B, A) would
		// go round for ever.
		seen := map[string]bool{cursor: true}
		for {
			page, err := fetch(cursor)
			if err != nil {
				var zero T
				yield(zero, err)
				return
			}
			for _, item := range page.Data {
				if !yield(item, nil) {
					return
				}
			}
			if page.NextCursor == "" || seen[page.NextCursor] {
				return
			}
			seen[page.NextCursor] = true
			cursor = page.NextCursor
		}
	}
}

// list wraps the {"data": [...]} envelope of the lists that are not paged.
type list[T any] struct {
	Data []T `json:"data"`
}

// ------------------------------------------------------------------ tokens

// TokensService mints connection tokens on the server (POST /v1/tokens).
// TokenMinter does the same locally without a network call.
type TokensService struct{ c *Client }

// Create mints a connection token. Unlike local signing, the server fills in
// the project's default region and checks the account and the region.
func (s *TokensService) Create(ctx context.Context, req TokenRequest) (*TokenResponse, error) {
	var out TokenResponse
	// Safe to repeat: minting has no side effect on the server.
	err := s.c.do(ctx, call{method: http.MethodPost, path: "/v1/tokens", body: req, out: &out, safePost: true})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// RevokeAll ends every connection token of the project issued so far,
// whichever key signed it and whether the server or TokenMinter made it: a
// join with a token issued before the returned TokensValidFrom is refused.
// Participants already connected stay; close their rooms to end those
// sessions too. Mint the next tokens at or after TokensValidFrom.
func (s *TokensService) RevokeAll(ctx context.Context) (*TokensRevoked, error) {
	var out TokensRevoked
	// Safe to repeat: a repeat only returns the same or a later instant.
	err := s.c.do(ctx, call{method: http.MethodPost, path: "/v1/tokens/revoke-all", out: &out, safePost: true})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ----------------------------------------------------------------- regions

// RegionsService lists regions.
type RegionsService struct{ c *Client }

// List returns every region. The endpoint is public: no API key is sent.
func (s *RegionsService) List(ctx context.Context) ([]Region, error) {
	var out list[Region]
	if err := s.c.do(ctx, call{method: http.MethodGet, path: "/v1/regions", out: &out, public: true}); err != nil {
		return nil, err
	}
	return out.Data, nil
}

// ------------------------------------------------------------------- rooms

// RoomsService inspects and closes active rooms.
type RoomsService struct{ c *Client }

// ListRoomsParams filters Rooms.List.
type ListRoomsParams struct {
	// Region defaults to the project's default region.
	Region string
	Cursor string
	// Limit is the page size, 1-200 (default 50).
	Limit int
}

// List returns one page of active rooms.
func (s *RoomsService) List(ctx context.Context, p *ListRoomsParams) (*Page[Room], error) {
	q := url.Values{}
	if p != nil {
		setIf(q, "region", p.Region)
		setPage(q, p.Cursor, p.Limit)
	}
	var out Page[Room]
	if err := s.c.do(ctx, call{method: http.MethodGet, path: "/v1/rooms", query: q, out: &out}); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListAll iterates over every active room, fetching pages as needed:
//
//	for room, err := range client.Rooms.ListAll(ctx, nil) {
//		if err != nil { return err }
//		...
//	}
func (s *RoomsService) ListAll(ctx context.Context, p *ListRoomsParams) iter.Seq2[Room, error] {
	var base ListRoomsParams
	if p != nil {
		base = *p
	}
	return paginate(base.Cursor, func(cursor string) (*Page[Room], error) {
		next := base
		next.Cursor = cursor
		return s.List(ctx, &next)
	})
}

// SendMessage sends a small message to the participants who have messages
// open. They receive it without a sender. It is not stored: nobody gets it
// later. The code is CodeNotFound when the room is not open or none of req.To
// is in it. After CodeUnavailable or a network error the message may have been
// delivered, so it is not sent again automatically.
func (s *RoomsService) SendMessage(ctx context.Context, room string, req SendMessageRequest, p *RegionParams) error {
	path, err := roomPath(room)
	if err != nil {
		return err
	}
	return s.c.do(ctx, call{method: http.MethodPost, path: path + "/messages", query: p.query(), body: req})
}

// Get returns an active room.
func (s *RoomsService) Get(ctx context.Context, room string, p *RegionParams) (*Room, error) {
	path, err := roomPath(room)
	if err != nil {
		return nil, err
	}
	var out Room
	if err := s.c.do(ctx, call{method: http.MethodGet, path: path, query: p.query(), out: &out}); err != nil {
		return nil, err
	}
	return &out, nil
}

// Close disconnects every participant. The room can be re-created by joining again.
func (s *RoomsService) Close(ctx context.Context, room string, p *RegionParams) error {
	path, err := roomPath(room)
	if err != nil {
		return err
	}
	return s.c.do(ctx, call{method: http.MethodDelete, path: path, query: p.query(), goneIsDone: true})
}

// ------------------------------------------------------------ participants

// ParticipantsService inspects and controls the participants of a room.
type ParticipantsService struct{ c *Client }

// ListParticipantsParams selects a page of Participants.List.
type ListParticipantsParams struct {
	// Region defaults to the project's default region.
	Region string
	Cursor string
	// Limit is the page size, 1-500 (default 100).
	Limit int
}

// List returns one page of the participants of a room, earliest join first.
func (s *ParticipantsService) List(ctx context.Context, room string, p *ListParticipantsParams) (*Page[Participant], error) {
	path, err := roomPath(room)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	if p != nil {
		setIf(q, "region", p.Region)
		setPage(q, p.Cursor, p.Limit)
	}
	var out Page[Participant]
	if err := s.c.do(ctx, call{method: http.MethodGet, path: path + "/participants", query: q, out: &out}); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListAll iterates over every participant of a room, fetching pages as needed.
func (s *ParticipantsService) ListAll(ctx context.Context, room string, p *ListParticipantsParams) iter.Seq2[Participant, error] {
	var base ListParticipantsParams
	if p != nil {
		base = *p
	}
	return paginate(base.Cursor, func(cursor string) (*Page[Participant], error) {
		next := base
		next.Cursor = cursor
		return s.List(ctx, room, &next)
	})
}

// RemoveParticipantParams tunes Participants.Remove.
type RemoveParticipantParams struct {
	Region string
	// Ban keeps the identity out of this room until its current tokens expire.
	Ban bool
}

// Remove disconnects (kicks) a participant.
func (s *ParticipantsService) Remove(ctx context.Context, room, identity string, p *RemoveParticipantParams) error {
	path, err := participantPath(room, identity)
	if err != nil {
		return err
	}
	q := url.Values{}
	ban := p != nil && p.Ban
	if p != nil {
		setIf(q, "region", p.Region)
		if ban {
			q.Set("ban", "true")
		}
	}
	// A 404 after an uncertain try means it did the kick, but not that a ban
	// was written: with Ban the 404 is returned as it is.
	return s.c.do(ctx, call{method: http.MethodDelete, path: path, query: q, goneIsDone: !ban})
}

// Mute stops (Muted true) or resumes forwarding a participant's tracks.
func (s *ParticipantsService) Mute(ctx context.Context, room, identity string, req MuteParticipantRequest, p *RegionParams) error {
	path, err := participantPath(room, identity)
	if err != nil {
		return err
	}
	// Safe to repeat: it sets a state.
	return s.c.do(ctx, call{method: http.MethodPost, path: path + "/mute", query: p.query(), body: req, safePost: true})
}

// ------------------------------------------------------------------- usage

// UsageService reads usage.
type UsageService struct{ c *Client }

// UsageParams is the query of Usage.Get.
type UsageParams struct {
	// From and To are inclusive UTC dates, "2026-11-01". To is at most 92 days after From.
	From string
	To   string
	// Granularity is "day" (default) or "month".
	Granularity string
	// Region limits the report to one region. Empty sums all regions.
	Region string
}

// Get returns the project's usage.
func (s *UsageService) Get(ctx context.Context, p UsageParams) (*UsageReport, error) {
	if p.From == "" || p.To == "" {
		return nil, invalid("from", "from and to are required (YYYY-MM-DD)")
	}
	q := url.Values{"from": {p.From}, "to": {p.To}}
	setIf(q, "granularity", p.Granularity)
	setIf(q, "region", p.Region)
	var out UsageReport
	if err := s.c.do(ctx, call{method: http.MethodGet, path: "/v1/usage", query: q, out: &out}); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---------------------------------------------------------------- webhooks

// WebhooksService manages webhook endpoints and their deliveries.
type WebhooksService struct{ c *Client }

func webhookPath(id string) (string, error) { return idPath("/v1/webhooks/", "webhookId", id) }

// List returns every webhook endpoint of the project.
func (s *WebhooksService) List(ctx context.Context) ([]WebhookEndpoint, error) {
	var out list[WebhookEndpoint]
	if err := s.c.do(ctx, call{method: http.MethodGet, path: "/v1/webhooks", out: &out}); err != nil {
		return nil, err
	}
	return out.Data, nil
}

// Create adds an endpoint. The signing secret is in this response only.
// It is not retried after a server or network error (a retry could create a
// second endpoint); on such an error, List before trying again.
func (s *WebhooksService) Create(ctx context.Context, in WebhookEndpointInput) (*WebhookEndpointWithSecret, error) {
	var out WebhookEndpointWithSecret
	if err := s.c.do(ctx, call{method: http.MethodPost, path: "/v1/webhooks", body: in, out: &out}); err != nil {
		return nil, err
	}
	return &out, nil
}

// Get returns one endpoint.
func (s *WebhooksService) Get(ctx context.Context, webhookID string) (*WebhookEndpoint, error) {
	path, err := webhookPath(webhookID)
	if err != nil {
		return nil, err
	}
	var out WebhookEndpoint
	if err := s.c.do(ctx, call{method: http.MethodGet, path: path, out: &out}); err != nil {
		return nil, err
	}
	return &out, nil
}

// Update changes the fields set in patch.
func (s *WebhooksService) Update(ctx context.Context, webhookID string, patch WebhookEndpointPatch) (*WebhookEndpoint, error) {
	path, err := webhookPath(webhookID)
	if err != nil {
		return nil, err
	}
	var out WebhookEndpoint
	if err := s.c.do(ctx, call{method: http.MethodPatch, path: path, body: patch, out: &out}); err != nil {
		return nil, err
	}
	return &out, nil
}

// Delete removes an endpoint.
func (s *WebhooksService) Delete(ctx context.Context, webhookID string) error {
	path, err := webhookPath(webhookID)
	if err != nil {
		return err
	}
	return s.c.do(ctx, call{method: http.MethodDelete, path: path, goneIsDone: true})
}

// RotateSecret returns a new signing secret. For 24 hours deliveries are
// signed with both the old and the new secret. Never retried after a server
// or network error: a second rotation would discard the secret of the first.
func (s *WebhooksService) RotateSecret(ctx context.Context, webhookID string) (*WebhookEndpointWithSecret, error) {
	path, err := webhookPath(webhookID)
	if err != nil {
		return nil, err
	}
	var out WebhookEndpointWithSecret
	if err := s.c.do(ctx, call{method: http.MethodPost, path: path + "/rotate-secret", out: &out}); err != nil {
		return nil, err
	}
	return &out, nil
}

// Test queues a webhook.test event for this endpoint.
func (s *WebhooksService) Test(ctx context.Context, webhookID string) (*WebhookDelivery, error) {
	path, err := webhookPath(webhookID)
	if err != nil {
		return nil, err
	}
	var out WebhookDelivery
	if err := s.c.do(ctx, call{method: http.MethodPost, path: path + "/test", out: &out}); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListDeliveriesParams filters Webhooks.ListDeliveries.
type ListDeliveriesParams struct {
	Status DeliveryStatus
	Cursor string
	Limit  int
}

// ListDeliveries returns one page of delivery attempts (kept 30 days).
func (s *WebhooksService) ListDeliveries(ctx context.Context, webhookID string, p *ListDeliveriesParams) (*Page[WebhookDelivery], error) {
	path, err := webhookPath(webhookID)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	if p != nil {
		setIf(q, "status", string(p.Status))
		setPage(q, p.Cursor, p.Limit)
	}
	var out Page[WebhookDelivery]
	if err := s.c.do(ctx, call{method: http.MethodGet, path: path + "/deliveries", query: q, out: &out}); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListAllDeliveries iterates over every delivery of an endpoint.
func (s *WebhooksService) ListAllDeliveries(ctx context.Context, webhookID string, p *ListDeliveriesParams) iter.Seq2[WebhookDelivery, error] {
	var base ListDeliveriesParams
	if p != nil {
		base = *p
	}
	return paginate(base.Cursor, func(cursor string) (*Page[WebhookDelivery], error) {
		next := base
		next.Cursor = cursor
		return s.ListDeliveries(ctx, webhookID, &next)
	})
}

// ResendDelivery queues a delivery again. The event keeps its id, so
// receivers can de-duplicate.
func (s *WebhooksService) ResendDelivery(ctx context.Context, webhookID, deliveryID string) (*WebhookDelivery, error) {
	path, err := webhookPath(webhookID)
	if err != nil {
		return nil, err
	}
	path, err = idPath(path+"/deliveries/", "deliveryId", deliveryID)
	if err != nil {
		return nil, err
	}
	var out WebhookDelivery
	if err := s.c.do(ctx, call{method: http.MethodPost, path: path + "/resend", out: &out}); err != nil {
		return nil, err
	}
	return &out, nil
}

// ------------------------------------------------------------------ events

// EventsService lists recent events, to recover what a webhook endpoint missed.
type EventsService struct{ c *Client }

// ListEventsParams filters Events.List.
type ListEventsParams struct {
	Type EventType
	// Since: only events created at or after this time.
	Since  time.Time
	Cursor string
	Limit  int
}

// List returns one page of events (kept 30 days), oldest first.
func (s *EventsService) List(ctx context.Context, p *ListEventsParams) (*Page[Event], error) {
	q := url.Values{}
	if p != nil {
		setIf(q, "type", string(p.Type))
		setSince(q, p.Since)
		setPage(q, p.Cursor, p.Limit)
	}
	var out Page[Event]
	if err := s.c.do(ctx, call{method: http.MethodGet, path: "/v1/events", query: q, out: &out}); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListAll iterates over every event that matches.
func (s *EventsService) ListAll(ctx context.Context, p *ListEventsParams) iter.Seq2[Event, error] {
	var base ListEventsParams
	if p != nil {
		base = *p
	}
	return paginate(base.Cursor, func(cursor string) (*Page[Event], error) {
		next := base
		next.Cursor = cursor
		return s.List(ctx, &next)
	})
}

// -------------------------------------------------------------- moderation

// ModerationService reads and changes moderation settings and lists incidents.
type ModerationService struct{ c *Client }

// GetSettings returns the project's moderation settings.
func (s *ModerationService) GetSettings(ctx context.Context) (*ModerationSettings, error) {
	var out ModerationSettings
	if err := s.c.do(ctx, call{method: http.MethodGet, path: "/v1/moderation/settings", out: &out}); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateSettings changes the fields set in patch and returns the result.
func (s *ModerationService) UpdateSettings(ctx context.Context, patch ModerationSettingsPatch) (*ModerationSettings, error) {
	var out ModerationSettings
	if err := s.c.do(ctx, call{method: http.MethodPatch, path: "/v1/moderation/settings", body: patch, out: &out}); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListIncidentsParams filters Moderation.ListIncidents.
type ListIncidentsParams struct {
	// Region defaults to the project's default region.
	Region string
	Room   string
	Since  time.Time
	Cursor string
	Limit  int
}

// ListIncidents returns one page of moderation incidents, newest first.
func (s *ModerationService) ListIncidents(ctx context.Context, p *ListIncidentsParams) (*Page[ModerationIncident], error) {
	q := url.Values{}
	if p != nil {
		if p.Room != "" && !ValidRoom(p.Room) {
			return nil, invalid("room", "must be 1-128 characters of A-Z a-z 0-9 _ . : -")
		}
		setIf(q, "region", p.Region)
		setIf(q, "room", p.Room)
		setSince(q, p.Since)
		setPage(q, p.Cursor, p.Limit)
	}
	var out Page[ModerationIncident]
	if err := s.c.do(ctx, call{method: http.MethodGet, path: "/v1/moderation/incidents", query: q, out: &out}); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListAllIncidents iterates over every incident that matches.
func (s *ModerationService) ListAllIncidents(ctx context.Context, p *ListIncidentsParams) iter.Seq2[ModerationIncident, error] {
	var base ListIncidentsParams
	if p != nil {
		base = *p
	}
	return paginate(base.Cursor, func(cursor string) (*Page[ModerationIncident], error) {
		next := base
		next.Cursor = cursor
		return s.ListIncidents(ctx, &next)
	})
}
