package purpleume

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testSecret = "pum_sk_01JCM4T8Z2Q0V7N3K5R9XB6DYE_AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"

// recorded is one request the stub server saw.
type recorded struct {
	Method string
	Path   string // escaped form, as sent
	Query  string
	Auth   string
	UA     string
	CT     string
	Body   string
}

// stub is an API stand-in: it records requests and answers from a queue of
// canned responses (the last one repeats).
type stub struct {
	t   *testing.T
	srv *httptest.Server
	mu  sync.Mutex
	got []recorded
	q   []reply
}

type reply struct {
	status int
	body   string
	header map[string]string
}

func newStub(t *testing.T, replies ...reply) (*stub, *Client) {
	t.Helper()
	s := &stub{t: t, q: replies}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.got = append(s.got, recorded{
			Method: r.Method, Path: r.URL.EscapedPath(), Query: r.URL.RawQuery,
			Auth: r.Header.Get("Authorization"), UA: r.Header.Get("User-Agent"),
			CT: r.Header.Get("Content-Type"), Body: string(body),
		})
		rp := reply{status: 500, body: `{"error":{"code":"internal","message":"no reply queued"}}`}
		if len(s.q) > 0 {
			rp = s.q[0]
			if len(s.q) > 1 {
				s.q = s.q[1:]
			}
		}
		s.mu.Unlock()
		for k, v := range rp.header {
			w.Header().Set(k, v)
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(rp.status)
		io.WriteString(w, rp.body)
	}))
	t.Cleanup(s.srv.Close)
	c, err := NewClient(testSecret, WithBaseURL(s.srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	return s, c
}

func (s *stub) requests() []recorded {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]recorded(nil), s.got...)
}

func (s *stub) only() recorded {
	s.t.Helper()
	got := s.requests()
	if len(got) != 1 {
		s.t.Fatalf("server saw %d requests, want 1: %+v", len(got), got)
	}
	return got[0]
}

// noWait makes retries immediate and records the waits that were asked for.
func noWait(c *Client) *[]time.Duration {
	var waits []time.Duration
	c.sleep = func(ctx context.Context, d time.Duration) error {
		waits = append(waits, d)
		return ctx.Err()
	}
	c.jitter = func() float64 { return 1 } // the full step, so waits are exact
	return &waits
}

func errEnvelope(code, msg string) string {
	return `{"error":{"code":"` + code + `","message":"` + msg + `","requestId":"req_01"}}`
}

var ctx = context.Background()

func TestRequestBasics(t *testing.T) {
	s, c := newStub(t, reply{status: 200, body: `{"name":"standup","region":"sjc","sid":"rm_1","createdAt":"2026-11-15T01:02:03Z","participantCount":2,"moderated":true}`})
	room, err := c.Rooms.Get(ctx, "standup", &RegionParams{Region: "sjc"})
	if err != nil {
		t.Fatal(err)
	}
	if room.Name != "standup" || room.SID != "rm_1" || room.ParticipantCount != 2 || !room.Moderated ||
		!room.CreatedAt.Equal(time.Date(2026, 11, 15, 1, 2, 3, 0, time.UTC)) {
		t.Errorf("room = %+v", room)
	}
	r := s.only()
	if r.Method != "GET" || r.Path != "/v1/rooms/standup" || r.Query != "region=sjc" {
		t.Errorf("request = %+v", r)
	}
	if r.Auth != "Bearer "+testSecret {
		t.Errorf("Authorization = %q", r.Auth)
	}
	if r.UA != "purpleume-go/"+Version {
		t.Errorf("User-Agent = %q", r.UA)
	}
	if r.CT != "" || r.Body != "" {
		t.Errorf("a GET carried a body: %+v", r)
	}
}

// Every operation of api/openapi.yaml: method, path, query and body.
func TestOperations(t *testing.T) {
	since := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	page := `{"data":[],"nextCursor":null}`
	endpoint := `{"id":"wh_1","url":"https://example.com/h","events":[],"description":"","enabled":true,"disabledReason":null,"createdAt":"2026-11-15T00:00:00Z","lastSuccessAt":null,"lastFailureAt":null}`
	delivery := `{"id":"whd_1","eventId":"evt_1","eventType":"webhook.test","status":"pending","attempts":0,"responseStatus":null,"durationMs":null,"error":null,"createdAt":"2026-11-15T00:00:00Z","nextAttemptAt":null}`
	settings := `{"enabled":true,"actions":{"sexual":"block"},"thresholds":{"sexual":0.9},"sources":["camera","screen"],"failMode":"open","allowTokenOverride":true,"allowRemoteProcessing":false}`
	cases := []struct {
		name   string
		status int
		reply  string
		run    func(c *Client) error
		method string
		path   string
		query  string
		body   string
	}{
		{"createToken", 201, `{"token":"a.b.c","expiresAt":"2026-11-15T01:00:00Z","region":"sjc","rtcUrl":"wss://sjc.rtc.purpleume.com/rtc"}`,
			func(c *Client) error {
				out, err := c.Tokens.Create(ctx, TokenRequest{
					Room: "standup", Identity: "user-42", Region: "sjc", Name: "Aiko", Metadata: "m", TTL: 600,
					Grants: &Grants{Publish: Ptr(false), Sources: []TrackSource{}}, Moderation: Ptr(true),
				})
				if err == nil && (out.Token != "a.b.c" || out.Region != "sjc" || out.RTCURL == "" || out.ExpiresAt.IsZero()) {
					t.Errorf("token response = %+v", out)
				}
				return err
			},
			"POST", "/v1/tokens", "",
			`{"room":"standup","identity":"user-42","region":"sjc","name":"Aiko","metadata":"m","ttl":600,"grants":{"publish":false,"sources":[]},"moderation":true}`},
		{"createToken minimal", 201, `{}`,
			func(c *Client) error {
				_, err := c.Tokens.Create(ctx, TokenRequest{Room: "r", Identity: "u"})
				return err
			},
			"POST", "/v1/tokens", "", `{"room":"r","identity":"u"}`},
		{"revokeAllTokens", 200, `{"tokensValidFrom":"2026-12-20T05:37:51Z"}`,
			func(c *Client) error {
				out, err := c.Tokens.RevokeAll(ctx)
				if err == nil && !out.TokensValidFrom.Equal(time.Date(2026, 12, 20, 5, 37, 51, 0, time.UTC)) {
					t.Errorf("revoked = %+v", out)
				}
				return err
			},
			"POST", "/v1/tokens/revoke-all", "", ""},
		{"listRooms", 200, page,
			func(c *Client) error {
				_, err := c.Rooms.List(ctx, &ListRoomsParams{Region: "ams1", Cursor: "c 1", Limit: 10})
				return err
			},
			"GET", "/v1/rooms", "cursor=c+1&limit=10&region=ams1", ""},
		{"listRooms defaults", 200, page,
			func(c *Client) error { _, err := c.Rooms.List(ctx, nil); return err },
			"GET", "/v1/rooms", "", ""},
		{"closeRoom", 204, "",
			func(c *Client) error { return c.Rooms.Close(ctx, "town.hall:2026-11_a", nil) },
			"DELETE", "/v1/rooms/town.hall:2026-11_a", "", ""},
		{"listParticipants", 200, `{"data":[{"sid":"pa_1","identity":"user-42","joinedAt":"2026-11-15T00:00:00Z","connection":"relay","tracks":[{"sid":"tr_1","kind":"video","source":"camera","muted":false,"moderation":"clear"}]}],"nextCursor":"pc2"}`,
			func(c *Client) error {
				pg, err := c.Participants.List(ctx, "standup", &ListParticipantsParams{Region: "sjc", Cursor: "pc1", Limit: 500})
				if err == nil && (len(pg.Data) != 1 || pg.NextCursor != "pc2" || pg.Data[0].Connection != "relay" || len(pg.Data[0].Tracks) != 1 || pg.Data[0].Tracks[0].Moderation != "clear") {
					t.Errorf("participants = %+v", pg)
				}
				return err
			},
			"GET", "/v1/rooms/standup/participants", "cursor=pc1&limit=500&region=sjc", ""},
		{"listParticipants defaults", 200, page,
			func(c *Client) error { _, err := c.Participants.List(ctx, "standup", nil); return err },
			"GET", "/v1/rooms/standup/participants", "", ""},
		{"removeParticipant", 204, "",
			func(c *Client) error { return c.Participants.Remove(ctx, "standup", "viewer:7@example.com", nil) },
			"DELETE", "/v1/rooms/standup/participants/viewer:7@example.com", "", ""},
		{"removeParticipant ban", 204, "",
			func(c *Client) error {
				return c.Participants.Remove(ctx, "standup", "user-42", &RemoveParticipantParams{Region: "sjc", Ban: true})
			},
			"DELETE", "/v1/rooms/standup/participants/user-42", "ban=true&region=sjc", ""},
		{"sendMessage", 204, "",
			func(c *Client) error {
				return c.Rooms.SendMessage(ctx, "standup", SendMessageRequest{Payload: "日本", Topic: "agent.state", To: []string{"user-42"}}, &RegionParams{Region: "sjc"})
			},
			"POST", "/v1/rooms/standup/messages", "region=sjc", `{"payload":"日本","topic":"agent.state","to":["user-42"]}`},
		{"muteParticipant", 204, "",
			func(c *Client) error {
				return c.Participants.Mute(ctx, "standup", "user-42",
					MuteParticipantRequest{Muted: true, Sources: []TrackSource{SourceMicrophone}}, &RegionParams{Region: "sjc"})
			},
			"POST", "/v1/rooms/standup/participants/user-42/mute", "region=sjc", `{"muted":true,"sources":["microphone"]}`},
		{"unmute all", 204, "",
			func(c *Client) error {
				return c.Participants.Mute(ctx, "standup", "user-42", MuteParticipantRequest{}, nil)
			},
			"POST", "/v1/rooms/standup/participants/user-42/mute", "", `{"muted":false}`},
		{"getUsage", 200, `{"from":"2026-11-01","to":"2026-11-15","granularity":"month","data":[{"period":"2026-11","participantMinutes":12,"moderationMinutes":3,"meters":{"participant_minutes":8,"participant_minutes_1080p":4,"moderation_minutes":3}}],"totals":{"participantMinutes":12,"moderationMinutes":3,"meters":{"participant_minutes":8,"participant_minutes_1080p":4,"moderation_minutes":3}},"freeTier":{"periodStart":"2026-10-31T09:30:00Z","periodEnd":"2026-11-30T09:30:00Z","participantMinutesIncluded":10000,"participantMinutesUsed":12,"moderationMinutesIncluded":1000,"moderationMinutesUsed":3}}`,
			func(c *Client) error {
				u, err := c.Usage.Get(ctx, UsageParams{From: "2026-11-01", To: "2026-11-15", Granularity: "month", Region: "sjc"})
				if err == nil && (u.Totals.ParticipantMinutes != 12 || len(u.Data) != 1 || u.Data[0].Meters["participant_minutes_1080p"] != 4 || u.Totals.Meters["participant_minutes"] != 8 || u.FreeTier == nil || u.FreeTier.ParticipantMinutesIncluded != 10000 ||
					!u.FreeTier.PeriodStart.Equal(time.Date(2026, 10, 31, 9, 30, 0, 0, time.UTC)) || !u.FreeTier.PeriodEnd.Equal(time.Date(2026, 11, 30, 9, 30, 0, 0, time.UTC))) {
					t.Errorf("usage = %+v", u)
				}
				return err
			},
			"GET", "/v1/usage", "from=2026-11-01&granularity=month&region=sjc&to=2026-11-15", ""},
		{"listWebhooks", 200, `{"data":[` + endpoint + `]}`,
			func(c *Client) error {
				eps, err := c.Webhooks.List(ctx)
				if err == nil && (len(eps) != 1 || eps[0].ID != "wh_1" || eps[0].DisabledReason != nil || eps[0].LastSuccessAt != nil) {
					t.Errorf("endpoints = %+v", eps)
				}
				return err
			},
			"GET", "/v1/webhooks", "", ""},
		{"createWebhook", 201, strings.TrimSuffix(endpoint, "}") + `,"secret":"whsec_x"}`,
			func(c *Client) error {
				ep, err := c.Webhooks.Create(ctx, WebhookEndpointInput{
					URL: "https://example.com/h", Events: []EventType{EventRoomStarted, EventModerationFlagged},
					Description: "prod", Enabled: Ptr(false),
				})
				if err == nil && (ep.Secret != "whsec_x" || ep.ID != "wh_1") {
					t.Errorf("created = %+v", ep)
				}
				return err
			},
			"POST", "/v1/webhooks", "", `{"url":"https://example.com/h","events":["room.started","moderation.flagged"],"description":"prod","enabled":false}`},
		{"getWebhook", 200, endpoint,
			func(c *Client) error { _, err := c.Webhooks.Get(ctx, "wh_1"); return err },
			"GET", "/v1/webhooks/wh_1", "", ""},
		{"updateWebhook", 200, endpoint,
			func(c *Client) error {
				_, err := c.Webhooks.Update(ctx, "wh_1", WebhookEndpointPatch{Events: &[]EventType{}, Enabled: Ptr(true)})
				return err
			},
			"PATCH", "/v1/webhooks/wh_1", "", `{"events":[],"enabled":true}`},
		{"deleteWebhook", 204, "",
			func(c *Client) error { return c.Webhooks.Delete(ctx, "wh_1") },
			"DELETE", "/v1/webhooks/wh_1", "", ""},
		{"rotateWebhookSecret", 200, strings.TrimSuffix(endpoint, "}") + `,"secret":"whsec_new"}`,
			func(c *Client) error {
				ep, err := c.Webhooks.RotateSecret(ctx, "wh_1")
				if err == nil && ep.Secret != "whsec_new" {
					t.Errorf("rotated = %+v", ep)
				}
				return err
			},
			"POST", "/v1/webhooks/wh_1/rotate-secret", "", ""},
		{"testWebhook", 202, delivery,
			func(c *Client) error {
				d, err := c.Webhooks.Test(ctx, "wh_1")
				if err == nil && (d.ID != "whd_1" || d.Status != DeliveryPending || d.ResponseStatus != nil) {
					t.Errorf("delivery = %+v", d)
				}
				return err
			},
			"POST", "/v1/webhooks/wh_1/test", "", ""},
		{"listWebhookDeliveries", 200, `{"data":[` + delivery + `],"nextCursor":"n1"}`,
			func(c *Client) error {
				p, err := c.Webhooks.ListDeliveries(ctx, "wh_1", &ListDeliveriesParams{Status: DeliveryFailed, Limit: 5})
				if err == nil && (len(p.Data) != 1 || p.NextCursor != "n1") {
					t.Errorf("deliveries = %+v", p)
				}
				return err
			},
			"GET", "/v1/webhooks/wh_1/deliveries", "limit=5&status=failed", ""},
		{"resendWebhookDelivery", 202, delivery,
			func(c *Client) error { _, err := c.Webhooks.ResendDelivery(ctx, "wh_1", "whd_1"); return err },
			"POST", "/v1/webhooks/wh_1/deliveries/whd_1/resend", "", ""},
		{"listEvents", 200, `{"data":[{"id":"evt_1","type":"participant.joined","created":1763164801,"region":"sjc","project":"prj_1","apiVersion":"2026-11-15","data":{"room":{"name":"standup","sid":"rm_1"},"participant":{"sid":"pa_1","identity":"user-42"}}}],"nextCursor":null}`,
			func(c *Client) error {
				p, err := c.Events.List(ctx, &ListEventsParams{Type: EventParticipantJoined, Since: since, Cursor: "abc", Limit: 200})
				if err != nil {
					return err
				}
				if len(p.Data) != 1 || p.NextCursor != "" {
					t.Fatalf("events = %+v", p)
				}
				d, err := p.Data[0].ParticipantData()
				if err != nil || d.Participant.Identity != "user-42" {
					t.Errorf("event data = %+v, %v", d, err)
				}
				return nil
			},
			"GET", "/v1/events", "cursor=abc&limit=200&since=2026-11-15T12%3A00%3A00Z&type=participant.joined", ""},
		{"getModerationSettings", 200, settings,
			func(c *Client) error {
				m, err := c.Moderation.GetSettings(ctx)
				if err == nil && (!m.Enabled || m.Actions[CategorySexual] != ActionBlock || m.Thresholds[CategorySexual] != 0.9 ||
					len(m.Sources) != 2 || m.FailMode != FailOpen || !m.AllowTokenOverride || m.AllowRemoteProcessing) {
					t.Errorf("settings = %+v", m)
				}
				return err
			},
			"GET", "/v1/moderation/settings", "", ""},
		{"updateModerationSettings", 200, settings,
			func(c *Client) error {
				_, err := c.Moderation.UpdateSettings(ctx, ModerationSettingsPatch{
					Enabled:    Ptr(true),
					Actions:    map[ModerationCategory]ModerationAction{CategoryViolence: ActionDisconnect},
					Thresholds: map[ModerationCategory]float64{CategoryViolence: 0.75},
					Sources:    &[]TrackSource{SourceCamera},
					FailMode:   Ptr(FailClosed), AllowRemoteProcessing: Ptr(false),
				})
				return err
			},
			"PATCH", "/v1/moderation/settings", "",
			`{"enabled":true,"actions":{"violence":"disconnect"},"thresholds":{"violence":0.75},"sources":["camera"],"failMode":"closed","allowRemoteProcessing":false}`},
		{"listModerationIncidents", 200, `{"data":[{"id":"inc_1","createdAt":"2026-11-15T00:00:00Z","region":"ams","room":{"name":"standup","sid":"rm_1"},"participant":{"sid":"pa_1","identity":"user-42"},"track":{"sid":"tr_1","source":"screen"},"category":"dangerous","score":0.81,"action":"notify","processedIn":"sjc"}],"nextCursor":null}`,
			func(c *Client) error {
				p, err := c.Moderation.ListIncidents(ctx, &ListIncidentsParams{Region: "ams", Room: "standup", Since: since, Limit: 1})
				if err == nil && (len(p.Data) != 1 || p.Data[0].Category != CategoryDangerous || p.Data[0].Track.Source != SourceScreen || p.Data[0].ProcessedIn != "sjc") {
					t.Errorf("incidents = %+v", p)
				}
				return err
			},
			"GET", "/v1/moderation/incidents", "limit=1&region=ams&room=standup&since=2026-11-15T12%3A00%3A00Z", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, c := newStub(t, reply{status: tc.status, body: tc.reply})
			if err := tc.run(c); err != nil {
				t.Fatal(err)
			}
			r := s.only()
			if r.Method != tc.method || r.Path != tc.path || r.Query != tc.query {
				t.Errorf("request = %s %s ?%s\n   want %s %s ?%s", r.Method, r.Path, r.Query, tc.method, tc.path, tc.query)
			}
			if r.Body != tc.body {
				t.Errorf("body = %s\nwant   %s", r.Body, tc.body)
			}
			wantCT := ""
			if tc.body != "" {
				wantCT = "application/json"
			}
			if r.CT != wantCT {
				t.Errorf("Content-Type = %q, want %q", r.CT, wantCT)
			}
			if r.Auth != "Bearer "+testSecret {
				t.Errorf("Authorization = %q", r.Auth)
			}
		})
	}
}

func TestRegionsArePublic(t *testing.T) {
	s, c := newStub(t, reply{status: 200, body: `{"data":[{"id":"sjc","name":"San Jose, US","status":"available","rtcUrl":"wss://sjc.rtc.purpleume.com/rtc","pingUrl":"https://sjc.rtc.purpleume.com/ping","moderation":{"mode":"local"}},{"id":"ams","name":"Amsterdam, NL","status":"degraded","rtcUrl":"wss://ams.rtc.purpleume.com/rtc","pingUrl":"https://ams.rtc.purpleume.com/ping","moderation":{"mode":"remote","processedIn":"sjc"}}]}`})
	regions, err := c.Regions.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(regions) != 2 || regions[0].Status != RegionAvailable || regions[0].Moderation.Mode != ModerationLocal ||
		regions[1].Moderation.Mode != ModerationRemote || regions[1].Moderation.ProcessedIn != "sjc" {
		t.Errorf("regions = %+v", regions)
	}
	if r := s.only(); r.Path != "/v1/regions" || r.Auth != "" {
		t.Errorf("request = %+v (the secret must not be sent to a public endpoint)", r)
	}
}

func TestRegionsCoresAndEdges(t *testing.T) {
	_, c := newStub(t, reply{status: 200, body: `{"data":[{"id":"global","name":"Global","status":"available","rtcUrl":"wss://global.rtc.purpleume.com/rtc","pingUrl":"https://sjc.rtc.purpleume.com/ping","moderation":{"mode":"local"},"cores":[{"id":"sjc","name":"Fremont","status":"available","rtcUrl":"wss://sjc.rtc.purpleume.com/rtc","pingUrl":"https://sjc.rtc.purpleume.com/ping"},{"id":"ams","name":"Amsterdam","status":"degraded","rtcUrl":"wss://ams.rtc.purpleume.com/rtc","pingUrl":"https://ams.rtc.purpleume.com/ping"}],"edges":[{"id":"nrt","name":"Tokyo, JP","rtcUrl":"wss://nrt.rtc.purpleume.com/rtc","pingUrl":"https://nrt.rtc.purpleume.com/ping"}]}]}`})
	regions, err := c.Regions.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(regions) != 1 {
		t.Fatalf("regions = %+v", regions)
	}
	g := regions[0]
	want := []RegionCore{
		{ID: "sjc", Name: "Fremont", Status: RegionAvailable, RTCURL: "wss://sjc.rtc.purpleume.com/rtc", PingURL: "https://sjc.rtc.purpleume.com/ping"},
		{ID: "ams", Name: "Amsterdam", Status: RegionDegraded, RTCURL: "wss://ams.rtc.purpleume.com/rtc", PingURL: "https://ams.rtc.purpleume.com/ping"},
	}
	if !slices.Equal(g.Cores, want) {
		t.Errorf("cores = %+v", g.Cores)
	}
	if len(g.Edges) != 1 || g.Edges[0].ID != "nrt" || g.Edges[0].PingURL != "https://nrt.rtc.purpleume.com/ping" {
		t.Errorf("edges = %+v", g.Edges)
	}
}

func TestPathValidation(t *testing.T) {
	s, c := newStub(t, reply{status: 204})
	var ve *ValidationError
	for name, err := range map[string]error{
		"room with slash":     c.Rooms.Close(ctx, "a/b", nil),
		"room traversal":      c.Rooms.Close(ctx, "..%2f", nil),
		"empty room":          func() error { _, err := c.Rooms.Get(ctx, "", nil); return err }(),
		"identity with space": c.Participants.Remove(ctx, "standup", "user 42", nil),
		"identity with ?":     c.Participants.Mute(ctx, "standup", "u?ban=true", MuteParticipantRequest{}, nil),
		"empty webhook id":    c.Webhooks.Delete(ctx, ""),
		"empty delivery id":   func() error { _, err := c.Webhooks.ResendDelivery(ctx, "wh_1", ""); return err }(),
		"usage without dates": func() error { _, err := c.Usage.Get(ctx, UsageParams{From: "2026-11-01"}); return err }(),
		"incident room": func() error {
			_, err := c.Moderation.ListIncidents(ctx, &ListIncidentsParams{Room: "a b"})
			return err
		}(),
	} {
		if !errors.As(err, &ve) {
			t.Errorf("%s: error = %v, want a *ValidationError", name, err)
		}
	}
	if n := len(s.requests()); n != 0 {
		t.Errorf("%d requests were sent for invalid input", n)
	}
	// An id with reserved characters is escaped, not interpreted.
	if err := c.Webhooks.Delete(ctx, "wh/../x?y"); err != nil {
		t.Fatal(err)
	}
	if r := s.only(); r.Path != "/v1/webhooks/wh%2F..%2Fx%3Fy" || r.Query != "" {
		t.Errorf("request = %+v", r)
	}
}

func TestPagination(t *testing.T) {
	room := func(name string) string {
		return `{"name":"` + name + `","region":"sjc","sid":"rm_` + name + `","createdAt":"2026-11-15T00:00:00Z","participantCount":1,"moderated":false}`
	}
	s, c := newStub(t,
		reply{status: 200, body: `{"data":[` + room("a") + `,` + room("b") + `],"nextCursor":"p2"}`},
		reply{status: 200, body: `{"data":[],"nextCursor":"p3"}`}, // an empty page is not the end
		reply{status: 200, body: `{"data":[` + room("c") + `],"nextCursor":null}`},
	)
	var names []string
	for r, err := range c.Rooms.ListAll(ctx, &ListRoomsParams{Region: "sjc", Limit: 2}) {
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, r.Name)
	}
	if strings.Join(names, ",") != "a,b,c" {
		t.Errorf("rooms = %v", names)
	}
	got := s.requests()
	if len(got) != 3 || got[0].Query != "limit=2&region=sjc" || got[1].Query != "cursor=p2&limit=2&region=sjc" || got[2].Query != "cursor=p3&limit=2&region=sjc" {
		t.Errorf("requests = %+v", got)
	}

	// Stopping early stops fetching.
	s, c = newStub(t, reply{status: 200, body: `{"data":[` + room("a") + `,` + room("b") + `],"nextCursor":"p2"}`})
	for range c.Rooms.ListAll(ctx, nil) {
		break
	}
	if n := len(s.requests()); n != 1 {
		t.Errorf("%d requests after an early break", n)
	}

	// An error mid-way is yielded once, after the items before it.
	s, c = newStub(t,
		reply{status: 200, body: `{"data":[{"id":"evt_1","type":"webhook.test","data":{}}],"nextCursor":"p2"}`},
		reply{status: 403, body: errEnvelope("account_suspended", "This account is suspended.")},
	)
	var ids []string
	var errs []error
	for ev, err := range c.Events.ListAll(ctx, nil) {
		if err != nil {
			errs = append(errs, err)
			continue
		}
		ids = append(ids, ev.ID)
	}
	var apiErr *APIError
	if len(ids) != 1 || len(errs) != 1 || !errors.As(errs[0], &apiErr) || apiErr.Code != CodeAccountSuspended {
		t.Errorf("ids = %v, errs = %v", ids, errs)
	}

	// A cursor that does not advance ends the iteration instead of looping forever.
	s, c = newStub(t, reply{status: 200, body: `{"data":[` + room("a") + `],"nextCursor":"same"}`})
	n := 0
	for range c.Rooms.ListAll(ctx, nil) {
		n++
	}
	if n != 2 || len(s.requests()) != 2 {
		t.Errorf("stuck cursor: %d items, %d requests", n, len(s.requests()))
	}

	// A cursor that comes back (A, B, A) ends it too.
	s, c = newStub(t,
		reply{status: 200, body: `{"data":[` + room("a") + `],"nextCursor":"A"}`},
		reply{status: 200, body: `{"data":[` + room("b") + `],"nextCursor":"B"}`},
		reply{status: 200, body: `{"data":[` + room("c") + `],"nextCursor":"A"}`},
	)
	n = 0
	for range c.Rooms.ListAll(ctx, nil) {
		n++
	}
	if n != 3 || len(s.requests()) != 3 {
		t.Errorf("cursor loop: %d items, %d requests", n, len(s.requests()))
	}

	// The other iterators page the same way.
	s, c = newStub(t,
		reply{status: 200, body: `{"data":[{"id":"whd_1"}],"nextCursor":"d2"}`},
		reply{status: 200, body: `{"data":[{"id":"whd_2"}],"nextCursor":null}`},
	)
	n = 0
	for _, err := range c.Webhooks.ListAllDeliveries(ctx, "wh_1", &ListDeliveriesParams{Status: DeliveryFailed}) {
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
	if got := s.requests(); n != 2 || len(got) != 2 || got[1].Query != "cursor=d2&status=failed" {
		t.Errorf("deliveries: %d items, requests %+v", n, got)
	}
	s, c = newStub(t,
		reply{status: 200, body: `{"data":[{"id":"inc_1"}],"nextCursor":"i2"}`},
		reply{status: 200, body: `{"data":[{"id":"inc_2"}],"nextCursor":null}`},
	)
	n = 0
	for _, err := range c.Moderation.ListAllIncidents(ctx, &ListIncidentsParams{Room: "standup"}) {
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
	if got := s.requests(); n != 2 || len(got) != 2 || got[1].Query != "cursor=i2&room=standup" {
		t.Errorf("incidents: %d items, requests %+v", n, got)
	}
}

func TestParticipantsListAll(t *testing.T) {
	p := func(id string) string {
		return `{"sid":"pa_` + id + `","identity":"` + id + `","joinedAt":"2026-11-15T00:00:00Z","connection":"udp","tracks":[]}`
	}
	s, c := newStub(t,
		reply{status: 200, body: `{"data":[` + p("a") + `,` + p("b") + `],"nextCursor":"q2"}`},
		reply{status: 200, body: `{"data":[` + p("c") + `],"nextCursor":null}`},
	)
	var ids []string
	for x, err := range c.Participants.ListAll(ctx, "standup", &ListParticipantsParams{Region: "sjc", Limit: 2}) {
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, x.Identity)
	}
	if strings.Join(ids, ",") != "a,b,c" {
		t.Errorf("participants = %v", ids)
	}
	got := s.requests()
	if len(got) != 2 || got[0].Path != "/v1/rooms/standup/participants" || got[0].Query != "limit=2&region=sjc" || got[1].Query != "cursor=q2&limit=2&region=sjc" {
		t.Errorf("requests = %+v", got)
	}
	// An invalid room is reported by the iterator, without a request.
	for _, err := range c.Participants.ListAll(ctx, "bad room", nil) {
		var v *ValidationError
		if !errors.As(err, &v) {
			t.Errorf("error = %v", err)
		}
	}
}

func TestErrorCodePassThrough(t *testing.T) {
	_, c := newStub(t, reply{status: 409, body: errEnvelope("webhook_disabled", "The endpoint is disabled.")})
	_, err := c.Webhooks.Test(ctx, "wh_1")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != CodeWebhookDisabled || apiErr.Status != 409 || !IsKnownErrorCode(apiErr.Code) {
		t.Errorf("APIError = %+v", apiErr)
	}
	_, c = newStub(t, reply{status: 403, body: errEnvelope("a_code_from_the_future", "New.")})
	_, err = c.Rooms.Get(ctx, "standup", nil)
	if !errors.As(err, &apiErr) || apiErr.Code != "a_code_from_the_future" || apiErr.Status != 403 || IsKnownErrorCode(apiErr.Code) {
		t.Errorf("APIError = %+v", apiErr)
	}
}

func TestErrorMapping(t *testing.T) {
	s, c := newStub(t, reply{status: 403, body: `{"error":{"code":"payment_method_required","message":"Add a payment method first.","requestId":"req_01ABC"}}`,
		header: map[string]string{"X-Request-Id": "req_header"}})
	_, err := c.Tokens.Create(ctx, TokenRequest{Room: "r", Identity: "u"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error = %v", err)
	}
	if apiErr.Code != CodePaymentMethodRequired || apiErr.Status != 403 || apiErr.Message != "Add a payment method first." ||
		apiErr.RequestID != "req_01ABC" || apiErr.RetryAfter != 0 {
		t.Errorf("APIError = %+v", apiErr)
	}
	if msg := err.Error(); !strings.Contains(msg, "payment_method_required") || !strings.Contains(msg, "req_01ABC") || strings.Contains(msg, "pum_sk_") {
		t.Errorf("message = %q", msg)
	}
	if n := len(s.requests()); n != 1 {
		t.Errorf("a 403 was retried: %d requests", n)
	}

	// 4xx are never retried, whatever the method.
	for _, status := range []int{400, 401, 404, 409, 422} {
		s, c := newStub(t, reply{status: status, body: errEnvelope("not_found", "Not found.")})
		noWait(c)
		if _, err := c.Rooms.Get(ctx, "standup", nil); err == nil {
			t.Errorf("status %d: no error", status)
		}
		if n := len(s.requests()); n != 1 {
			t.Errorf("status %d: %d requests", status, n)
		}
	}

	// No envelope (a proxy answered): the code comes from the status, the id from the header.
	_, c = newStub(t, reply{status: 404, body: "<html>not here</html>", header: map[string]string{"X-Request-Id": "req_proxy"}})
	_, err = c.Rooms.Get(ctx, "standup", nil)
	if !errors.As(err, &apiErr) || apiErr.Code != CodeNotFound || apiErr.Status != 404 || apiErr.RequestID != "req_proxy" || apiErr.Message != "Not Found" {
		t.Errorf("APIError = %+v", apiErr)
	}
	_, c = newStub(t, reply{status: 418, body: ""})
	_, err = c.Rooms.Get(ctx, "standup", nil)
	if !errors.As(err, &apiErr) || apiErr.Code != CodeUnknown {
		t.Errorf("APIError = %+v", apiErr)
	}

	// A 2xx that is not JSON is an error, not a zero value: an *APIError
	// with CodeInvalidResponse, as in the Node and Python SDKs.
	s, c = newStub(t, reply{status: 200, body: "<html>", header: map[string]string{"X-Request-Id": "req_html"}})
	_, err = c.Rooms.Get(ctx, "standup", nil)
	var syntax *json.SyntaxError
	if !errors.As(err, &apiErr) || apiErr.Code != CodeInvalidResponse || apiErr.Status != 200 || apiErr.RequestID != "req_html" || !errors.As(err, &syntax) {
		t.Errorf("undecodable body: %v", err)
	}
	if IsKnownErrorCode(CodeInvalidResponse) {
		t.Error("CodeInvalidResponse is not a code of the API")
	}
	if n := len(s.requests()); n != 1 {
		t.Errorf("undecodable body: %d requests, want 1", n)
	}
}

func TestResponseTooLarge(t *testing.T) {
	big := strings.Repeat("x", maxResponseBody+1)
	// Not retried, though a 503 of a GET otherwise is.
	s, c := newStub(t, reply{status: 503, body: big, header: map[string]string{"X-Request-Id": "req_big"}}, reply{status: 200, body: `{"name":"standup"}`})
	waits := noWait(c)
	_, err := c.Rooms.Get(ctx, "standup", nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != CodeInvalidResponse || apiErr.Status != 503 || apiErr.RequestID != "req_big" {
		t.Errorf("too large: %v", err)
	}
	if n := len(s.requests()); n != 1 || len(*waits) != 0 {
		t.Errorf("too large: %d requests, waits %v; want 1 and none", n, *waits)
	}
}

func TestCancelWhileWaitingForRetryAfter(t *testing.T) {
	// The caller's context ends during the 429 wait: the error is the
	// context's, as on the other paths, not the 429.
	limited := reply{status: 429, header: map[string]string{"Retry-After": "7"},
		body: `{"error":{"code":"rate_limited","message":"Too many requests."}}`}
	_, c := newStub(t, limited, limited)
	cctx, cancel := context.WithCancel(ctx)
	c.sleep = func(ctx context.Context, d time.Duration) error {
		cancel()
		return ctx.Err()
	}
	_, err := c.Rooms.Get(cctx, "standup", nil)
	var apiErr *APIError
	if !errors.Is(err, context.Canceled) || errors.As(err, &apiErr) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
}

func TestRateLimitRetry(t *testing.T) {
	limited := reply{status: 429, header: map[string]string{"Retry-After": "7"},
		body: `{"error":{"code":"rate_limited","message":"Too many requests.","retryAfter":7,"requestId":"req_1"}}`}
	ok := reply{status: 201, body: `{"id":"wh_1","secret":"whsec_x"}`}

	// 429 is retried for any method, even a POST that is otherwise unsafe to
	// repeat: the request was not processed. The wait is the server's.
	s, c := newStub(t, limited, limited, ok)
	waits := noWait(c)
	ep, err := c.Webhooks.Create(ctx, WebhookEndpointInput{URL: "https://example.com/h"})
	if err != nil || ep.Secret != "whsec_x" {
		t.Fatalf("create = %+v, %v", ep, err)
	}
	if n := len(s.requests()); n != 3 {
		t.Errorf("%d requests, want 3", n)
	}
	if len(*waits) != 2 || (*waits)[0] != 7*time.Second || (*waits)[1] != 7*time.Second {
		t.Errorf("waits = %v, want [7s 7s]", *waits)
	}

	// Out of retries: the error carries code, status and retryAfter.
	s, c = newStub(t, limited)
	noWait(c)
	_, err = c.Rooms.List(ctx, nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != CodeRateLimited || apiErr.Status != 429 || apiErr.RetryAfter != 7*time.Second || apiErr.RequestID != "req_1" {
		t.Errorf("APIError = %+v (%v)", apiErr, err)
	}
	if n := len(s.requests()); n != 1+DefaultMaxRetries {
		t.Errorf("%d requests, want %d", n, 1+DefaultMaxRetries)
	}

	// Without a header the body's retryAfter is used; without either, backoff.
	s, c = newStub(t, reply{status: 429, body: `{"error":{"code":"rate_limited","message":"x","retryAfter":3}}`},
		reply{status: 429, body: `{"error":{"code":"rate_limited","message":"x"}}`}, reply{status: 200, body: `{"data":[],"nextCursor":null}`})
	waits = noWait(c)
	if _, err := c.Rooms.List(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if len(*waits) != 2 || (*waits)[0] != 3*time.Second || (*waits)[1] != time.Second {
		t.Errorf("waits = %v, want [3s 1s]", *waits)
	}

	// A wait longer than a minute is not slept through.
	s, c = newStub(t, reply{status: 429, header: map[string]string{"Retry-After": "3600"}, body: errEnvelope("rate_limited", "x")})
	waits = noWait(c)
	_, err = c.Rooms.List(ctx, nil)
	if !errors.As(err, &apiErr) || apiErr.RetryAfter != time.Hour || len(*waits) != 0 || len(s.requests()) != 1 {
		t.Errorf("long Retry-After: err %v, waits %v, %d requests", err, *waits, len(s.requests()))
	}

	// WithMaxRetries(0) turns retries off.
	s, _ = newStub(t, limited)
	c, _ = NewClient(testSecret, WithBaseURL(s.srv.URL), WithMaxRetries(0))
	noWait(c)
	if _, err := c.Rooms.List(ctx, nil); err == nil || len(s.requests()) != 1 {
		t.Errorf("maxRetries 0: err %v, %d requests", err, len(s.requests()))
	}
}

func TestServerErrorRetryPolicy(t *testing.T) {
	down := reply{status: 503, body: errEnvelope("internal", "Internal error.")}
	cases := []struct {
		name     string
		run      func(c *Client) error
		requests int // with the server failing every time
	}{
		{"GET", func(c *Client) error { _, err := c.Rooms.List(ctx, nil); return err }, 3},
		{"DELETE", func(c *Client) error { return c.Rooms.Close(ctx, "standup", nil) }, 3},
		{"PATCH", func(c *Client) error {
			_, err := c.Moderation.UpdateSettings(ctx, ModerationSettingsPatch{Enabled: Ptr(true)})
			return err
		}, 3},
		{"POST tokens (safe)", func(c *Client) error {
			_, err := c.Tokens.Create(ctx, TokenRequest{Room: "r", Identity: "u"})
			return err
		}, 3},
		{"POST revoke tokens (safe)", func(c *Client) error {
			_, err := c.Tokens.RevokeAll(ctx)
			return err
		}, 3},
		{"POST message", func(c *Client) error {
			return c.Rooms.SendMessage(ctx, "r", SendMessageRequest{Payload: "x"}, nil)
		}, 1},
		{"POST mute (safe)", func(c *Client) error {
			return c.Participants.Mute(ctx, "r", "u", MuteParticipantRequest{Muted: true}, nil)
		}, 3},
		{"POST create webhook", func(c *Client) error {
			_, err := c.Webhooks.Create(ctx, WebhookEndpointInput{URL: "https://example.com/h"})
			return err
		}, 1},
		{"POST rotate secret", func(c *Client) error { _, err := c.Webhooks.RotateSecret(ctx, "wh_1"); return err }, 1},
		{"POST test", func(c *Client) error { _, err := c.Webhooks.Test(ctx, "wh_1"); return err }, 1},
		{"POST resend", func(c *Client) error { _, err := c.Webhooks.ResendDelivery(ctx, "wh_1", "whd_1"); return err }, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, c := newStub(t, down)
			waits := noWait(c)
			err := tc.run(c)
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.Status != 503 {
				t.Fatalf("error = %v", err)
			}
			if n := len(s.requests()); n != tc.requests {
				t.Errorf("%d requests, want %d", n, tc.requests)
			}
			if tc.requests == 3 {
				// Exponential: 0.5 s then 1 s (jitter pinned to the full step).
				if len(*waits) != 2 || (*waits)[0] != 500*time.Millisecond || (*waits)[1] != time.Second {
					t.Errorf("waits = %v", *waits)
				}
			} else if len(*waits) != 0 {
				t.Errorf("waited %v before giving up", *waits)
			}
		})
	}

	// Recovery: 500, 502, then success.
	s, c := newStub(t, reply{status: 500, body: errEnvelope("internal", "x")}, reply{status: 502, body: "bad gateway"},
		reply{status: 200, body: `{"data":[],"nextCursor":null}`})
	noWait(c)
	if _, err := c.Rooms.List(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if n := len(s.requests()); n != 3 {
		t.Errorf("%d requests, want 3", n)
	}

	// A 503 with Retry-After waits at least that long.
	s, c = newStub(t, reply{status: 503, header: map[string]string{"Retry-After": "5"}, body: errEnvelope("region_at_capacity", "x")},
		reply{status: 200, body: `{"data":[],"nextCursor":null}`})
	waits := noWait(c)
	if _, err := c.Rooms.List(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if len(*waits) != 1 || (*waits)[0] != 5*time.Second {
		t.Errorf("waits = %v, want [5s]", *waits)
	}
}

func TestBackoffIsCappedAndJittered(t *testing.T) {
	c, _ := NewClient(testSecret)
	c.jitter = func() float64 { return 1 }
	want := []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 8 * time.Second}
	for i, w := range want {
		if got := c.backoff(i); got != w {
			t.Errorf("backoff(%d) = %v, want %v", i, got, w)
		}
	}
	if got := c.backoff(62); got != 8*time.Second { // the shift overflows; still capped
		t.Errorf("backoff(62) = %v", got)
	}
	c.jitter = func() float64 { return 0 }
	if got := c.backoff(1); got != 500*time.Millisecond {
		t.Errorf("backoff(1) with jitter 0 = %v, want half the step", got)
	}
}

// failing is a transport that fails a number of times before passing through.
type failing struct {
	mu    sync.Mutex
	fails int
	calls int
	next  http.RoundTripper
}

func (f *failing) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	f.calls++
	fail := f.calls <= f.fails
	f.mu.Unlock()
	if fail {
		return nil, errors.New("connection reset by peer")
	}
	return f.next.RoundTrip(r)
}

// the first try may have been applied before the 5xx or the transport
// error; the 404 of the next one is that success.
func TestNotFoundAfterAnUncertainDelete(t *testing.T) {
	down := reply{status: 502, body: errEnvelope("internal", "x")}
	notFound := reply{status: 404, body: errEnvelope("not_found", "Not found.")}
	gone := map[string]func(c *Client) error{
		"close a room":              func(c *Client) error { return c.Rooms.Close(ctx, "standup", nil) },
		"remove a participant":      func(c *Client) error { return c.Participants.Remove(ctx, "standup", "u", nil) },
		"delete a webhook endpoint": func(c *Client) error { return c.Webhooks.Delete(ctx, "wh_1") },
	}
	isNotFound := func(err error) bool {
		var apiErr *APIError
		return errors.As(err, &apiErr) && apiErr.Code == CodeNotFound
	}
	for name, run := range gone {
		t.Run(name, func(t *testing.T) {
			s, c := newStub(t, down, notFound)
			noWait(c)
			if err := run(c); err != nil || len(s.requests()) != 2 {
				t.Fatalf("after a 5xx: %v, %d requests", err, len(s.requests()))
			}
			_, c = newStub(t, notFound)
			if err := run(c); !isNotFound(err) {
				t.Fatalf("a 404 at once: %v", err)
			}
		})
	}
	// After a 429 (not processed), and after a kick with a ban (the ban may not be written): still an error.
	_, c := newStub(t, reply{status: 429, body: errEnvelope("rate_limited", "x")}, notFound)
	noWait(c)
	if err := c.Rooms.Close(ctx, "standup", nil); !isNotFound(err) {
		t.Errorf("after a 429: %v", err)
	}
	_, c = newStub(t, down, notFound)
	noWait(c)
	if err := c.Participants.Remove(ctx, "standup", "u", &RemoveParticipantParams{Ban: true}); !isNotFound(err) {
		t.Errorf("a kick with a ban: %v", err)
	}
	// After a transport error.
	s, _ := newStub(t, notFound)
	c, err := NewClient(testSecret, WithBaseURL(s.srv.URL), WithHTTPClient(&http.Client{Transport: &failing{fails: 1, next: http.DefaultTransport}}))
	if err != nil {
		t.Fatal(err)
	}
	noWait(c)
	if err := c.Rooms.Close(ctx, "standup", nil); err != nil {
		t.Errorf("after a transport error: %v", err)
	}
}

func TestNetworkErrorRetryPolicy(t *testing.T) {
	s, _ := newStub(t, reply{status: 200, body: `{"data":[],"nextCursor":null}`})
	newClient := func(fails int) (*Client, *failing) {
		tr := &failing{fails: fails, next: http.DefaultTransport}
		c, err := NewClient(testSecret, WithBaseURL(s.srv.URL), WithHTTPClient(&http.Client{Transport: tr}))
		if err != nil {
			t.Fatal(err)
		}
		noWait(c)
		return c, tr
	}
	// An idempotent request survives two transport errors.
	c, tr := newClient(2)
	if _, err := c.Rooms.List(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if tr.calls != 3 {
		t.Errorf("%d attempts, want 3", tr.calls)
	}
	// Three in a row exhaust the retries; the cause is kept and the secret is not in the message.
	c, tr = newClient(3)
	_, err := c.Rooms.List(ctx, nil)
	if err == nil || !strings.Contains(err.Error(), "connection reset by peer") || strings.Contains(err.Error(), "pum_sk_") {
		t.Errorf("error = %v", err)
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		t.Error("a transport error must not look like an API error")
	}
	// An unsafe POST is not repeated: the server may have processed it.
	before := len(s.requests())
	c, tr = newClient(1)
	if _, err := c.Webhooks.RotateSecret(ctx, "wh_1"); err == nil {
		t.Error("rotate after a transport error succeeded")
	}
	if tr.calls != 1 || len(s.requests()) != before {
		t.Errorf("unsafe POST: %d attempts", tr.calls)
	}
}

func TestTimeoutAndCancellation(t *testing.T) {
	release := make(chan struct{})
	arrived := make(chan struct{}, 16)
	var hits int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		arrived <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	// Each attempt is bounded by the timeout, and a timeout is retried like
	// any transport error (for an idempotent request).
	c, err := NewClient(testSecret, WithBaseURL(srv.URL), WithTimeout(30*time.Millisecond), WithMaxRetries(1))
	if err != nil {
		t.Fatal(err)
	}
	noWait(c)
	_, err = c.Rooms.List(ctx, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want a deadline error", err)
	}
	mu.Lock()
	if hits != 2 {
		t.Errorf("%d attempts, want 2", hits)
	}
	hits = 0
	mu.Unlock()
	for len(arrived) > 0 {
		<-arrived
	}

	// The caller's context ends the call at once, without retries.
	c, _ = NewClient(testSecret, WithBaseURL(srv.URL), WithMaxRetries(5))
	noWait(c)
	cctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { _, err := c.Rooms.List(cctx, nil); done <- err }()
	<-arrived // the request is in flight
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if hits != 1 {
		t.Errorf("%d attempts after cancellation, want 1", hits)
	}
}

func TestClientOptions(t *testing.T) {
	var ve *ValidationError
	for name, opts := range map[string][]Option{
		"http to a public host":  {WithBaseURL("http://api.example.com")},
		"other scheme":           {WithBaseURL("ftp://api.example.com")},
		"relative":               {WithBaseURL("/v1")},
		"with query":             {WithBaseURL("https://api.example.com?x=1")},
		"with credentials":       {WithBaseURL("https://user:pw@api.example.com")},
		"zero timeout":           {WithTimeout(0)},
		"negative retries":       {WithMaxRetries(-1)},
		"nil http client":        {WithHTTPClient(nil)},
		"user agent with breaks": {WithUserAgent("x\r\nInjected: 1")},
	} {
		if _, err := NewClient(testSecret, opts...); !errors.As(err, &ve) {
			t.Errorf("%s: error = %v", name, err)
		}
	}
	for name, opts := range map[string][]Option{
		"default":            nil,
		"https":              {WithBaseURL("https://api.example.com/")},
		"loopback http":      {WithBaseURL("http://127.0.0.1:8080")},
		"localhost http":     {WithBaseURL("http://localhost:8080")},
		"ipv6 loopback http": {WithBaseURL("http://[::1]:8080")},
		"insecure opt-in":    {WithBaseURL("http://api.internal:8080"), WithInsecureHTTP()},
	} {
		if _, err := NewClient(testSecret, opts...); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	// A base URL with a path prefix and a trailing slash, and a custom User-Agent suffix.
	s, _ := newStub(t, reply{status: 200, body: `{"data":[]}`})
	c, err := NewClient(testSecret, WithBaseURL(s.srv.URL+"/proxy/"), WithUserAgent("my-app/1.2"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Webhooks.List(ctx); err != nil {
		t.Fatal(err)
	}
	if r := s.only(); r.Path != "/proxy/v1/webhooks" || r.UA != "purpleume-go/"+Version+" my-app/1.2" {
		t.Errorf("request = %+v", r)
	}
	if c.KeyID() != "key_01JCM4T8Z2Q0V7N3K5R9XB6DYE" {
		t.Errorf("KeyID = %q", c.KeyID())
	}
}

func TestRetryAfterParsing(t *testing.T) {
	now := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	for in, want := range map[string]time.Duration{
		"7": 7 * time.Second, " 12 ": 12 * time.Second, "0": 0,
		"Sun, 15 Nov 2026 00:00:30 GMT": 30 * time.Second,
		"Sun, 15 Nov 2026 00:00:00 GMT": 0,
		"Sat, 14 Nov 2026 00:00:00 GMT": 0, // in the past
	} {
		if got, ok := parseRetryAfter(in, now); !ok || got != want {
			t.Errorf("parseRetryAfter(%q) = %v, %v; want %v", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "soon", "-1", "1.5"} {
		if _, ok := parseRetryAfter(in, now); ok {
			t.Errorf("parseRetryAfter(%q) accepted", in)
		}
	}
}

// The request bodies the SDK sends must be accepted by a strict decoder of
// the server's shape (the server rejects unknown fields).
func TestTokenRequestMatchesServerShape(t *testing.T) {
	raw, err := json.Marshal(TokenRequest{Room: "r", Identity: "u", TTL: 60, Grants: &Grants{Sources: []TrackSource{SourceCamera}},
		MaxResolution: Resolution1080p, ModerationMode: ModerationModeFixed})
	if err != nil {
		t.Fatal(err)
	}
	var server struct {
		Room       string  `json:"room"`
		Identity   string  `json:"identity"`
		Region     string  `json:"region"`
		Name       string  `json:"name"`
		Metadata   string  `json:"metadata"`
		TTL        *int    `json:"ttl"`
		Grants     *Grants `json:"grants"`
		Moderation *bool   `json:"moderation"`
		// internal/publicapi tokenRequest
		MaxResolution  string `json:"maxResolution"`
		ModerationMode string `json:"moderationMode"`
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&server); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	if server.TTL == nil || *server.TTL != 60 || server.Grants == nil || len(server.Grants.Sources) != 1 ||
		server.MaxResolution != "1080p" || server.ModerationMode != "fixed" {
		t.Errorf("decoded = %+v", server)
	}
}

func TestDecodeNewServerFields(t *testing.T) {
	var p Participant
	if err := json.Unmarshal([]byte(`{"sid":"pa_1","identity":"u","joinedAt":"2026-11-15T10:00:00Z","tracks":[
		{"sid":"tr_1","kind":"video","source":"camera","muted":false,"layers":[{"rid":"q","width":320,"height":180,"active":true},{"rid":"f","active":false}]},
		{"sid":"tr_2","kind":"audio","source":"microphone","muted":false}]}`), &p); err != nil {
		t.Fatal(err)
	}
	if l := p.Tracks[0].Layers; len(l) != 2 || l[0] != (TrackLayer{RID: "q", Width: 320, Height: 180, Active: true}) || l[1] != (TrackLayer{RID: "f"}) {
		t.Errorf("layers = %+v", l)
	}
	if p.Tracks[1].Layers != nil {
		t.Errorf("audio layers = %+v", p.Tracks[1].Layers)
	}

	var f FreeTier
	if err := json.Unmarshal([]byte(`{"participantMinutesUsed":1,"moderationMinutesUsed":0,"usedUsd":"350.00","allowanceUsd":"300.00",
		"baseAllowanceUsd":"100.00","alphaCreditUsd":"200.00","creditsAvailableUsd":"50.00","creditsUsedUsd":"0.00",
		"billableUsd":"0.00","spendingLimitUsd":"500.00","spendingLimitReached":true,"allowanceExceeded":false,
		"pro":true,"plan":"business","planCreditUsd":"200.00","planCreditUsedUsd":"50.00"}`), &f); err != nil {
		t.Fatal(err)
	}
	want := FreeTier{ParticipantMinutesUsed: 1, UsedUSD: "350.00", AllowanceUSD: "300.00", BaseAllowanceUSD: "100.00",
		AlphaCreditUSD: "200.00", CreditsAvailableUSD: "50.00", CreditsUsedUSD: "0.00", BillableUSD: "0.00",
		SpendingLimitUSD: "500.00", SpendingLimitReached: true, Pro: true, Plan: "business",
		PlanCreditUSD: "200.00", PlanCreditUsedUSD: "50.00"}
	if f != want {
		t.Errorf("free tier = %+v", f)
	}

	var s ModerationSettings
	if err := json.Unmarshal([]byte(`{"enabled":true,"mode":"auto","actions":{},"failMode":"open","allowTokenOverride":false,
		"allowRemoteProcessing":true,"allowDistillation":true,"allowExternalProcessing":true}`), &s); err != nil {
		t.Fatal(err)
	}
	if !s.AllowDistillation {
		t.Errorf("settings = %+v", s)
	}
	b, err := json.Marshal(ModerationSettingsPatch{AllowDistillation: Ptr(false)})
	if err != nil || string(b) != `{"allowDistillation":false}` {
		t.Errorf("patch = %s, %v", b, err)
	}
}

// A 3xx is returned as an error and not followed: net/http would send the
// Authorization header on to the same host or a subdomain, over plain http too.
// The same holds for a client given with WithHTTPClient, which is not changed.
func TestRedirectsAreNotFollowed(t *testing.T) {
	var leaked atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			leaked.Add(1)
		}
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"data":[],"nextCursor":null}`))
	}))
	t.Cleanup(target.Close)
	for _, status := range []int{301, 302, 307, 308} {
		redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+r.URL.Path, status)
		}))
		given := &http.Client{}
		for name, opts := range map[string][]Option{
			"default":        {WithBaseURL(redirector.URL)},
			"WithHTTPClient": {WithBaseURL(redirector.URL), WithHTTPClient(given)},
		} {
			c, err := NewClient(testSecret, opts...)
			if err != nil {
				t.Fatal(err)
			}
			noWait(c)
			if _, err := c.Rooms.List(ctx, nil); err == nil {
				t.Errorf("%d %s: a redirect was followed to a 200", status, name)
			} else if apiErr := (*APIError)(nil); !errors.As(err, &apiErr) || apiErr.Status != status {
				t.Errorf("%d %s: error = %v", status, name, err)
			}
		}
		if given.CheckRedirect != nil {
			t.Errorf("%d: WithHTTPClient changed the given client", status)
		}
		redirector.Close()
	}
	if n := leaked.Load(); n != 0 {
		t.Errorf("the API secret reached the redirect target %d times", n)
	}
}
