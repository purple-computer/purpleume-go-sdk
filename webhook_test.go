package purpleume

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type signatureVectors struct {
	HeaderName       string `json:"headerName"`
	ToleranceSeconds int    `json:"toleranceSeconds"`
	Vectors          []struct {
		Name      string   `json:"name"`
		Secrets   []string `json:"secrets"`
		Timestamp int64    `json:"timestamp"`
		Body      string   `json:"body"`
		Header    string   `json:"header"`
	} `json:"vectors"`
	Invalid []struct {
		Name      string `json:"name"`
		Secret    string `json:"secret"`
		Timestamp int64  `json:"timestamp"`
		VerifyAt  int64  `json:"verifyAt"`
		Body      string `json:"body"`
		Header    string `json:"header"`
		Error     string `json:"error"`
	} `json:"invalid"`
}

func loadSignatureVectors(t *testing.T) signatureVectors {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "signature_vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f signatureVectors
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Vectors) == 0 || len(f.Invalid) == 0 {
		t.Fatal("signature_vectors.json is empty")
	}
	return f
}

func at(unix int64) *VerifyOptions { return &VerifyOptions{Now: time.Unix(unix, 0)} }

func TestSignatureVectors(t *testing.T) {
	f := loadSignatureVectors(t)
	if f.HeaderName != SignatureHeader {
		t.Errorf("header name = %q, vectors say %q", SignatureHeader, f.HeaderName)
	}
	if time.Duration(f.ToleranceSeconds)*time.Second != DefaultWebhookTolerance {
		t.Errorf("default tolerance = %v, vectors say %d s", DefaultWebhookTolerance, f.ToleranceSeconds)
	}
	for _, v := range f.Vectors {
		t.Run(v.Name, func(t *testing.T) {
			body := []byte(v.Body)
			if got := SignWebhook(time.Unix(v.Timestamp, 0), body, v.Secrets...); got != v.Header {
				t.Errorf("SignWebhook = %s, want %s", got, v.Header)
			}
			for _, secret := range v.Secrets {
				if err := VerifyWebhookSignature(body, v.Header, secret, at(v.Timestamp)); err != nil {
					t.Errorf("secret %.12s...: %v", secret, err)
				}
				// The edges of the window are inside it.
				for _, now := range []int64{v.Timestamp + 300, v.Timestamp - 300} {
					if err := VerifyWebhookSignature(body, v.Header, secret, at(now)); err != nil {
						t.Errorf("at %+d s: %v", now-v.Timestamp, err)
					}
				}
			}
		})
	}
}

func TestSignatureVectorsInvalid(t *testing.T) {
	want := map[string]error{"mismatch": ErrSignatureMismatch, "expired": ErrSignatureExpired, "format": ErrSignatureFormat}
	for _, v := range loadSignatureVectors(t).Invalid {
		t.Run(v.Name, func(t *testing.T) {
			now := v.VerifyAt
			if now == 0 {
				now = v.Timestamp
			}
			err := VerifyWebhookSignature([]byte(v.Body), v.Header, v.Secret, at(now))
			if want[v.Error] == nil {
				t.Fatalf("unknown expectation %q", v.Error)
			}
			if !errors.Is(err, want[v.Error]) {
				t.Errorf("error = %v, want %v", err, want[v.Error])
			}
			if ev, err := VerifyWebhook([]byte(v.Body), v.Header, v.Secret, at(now)); err == nil || ev != nil {
				t.Errorf("VerifyWebhook accepted it")
			}
		})
	}
}

const (
	whSecret = "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSwXz0oG5uT1vE"
	whOld    = "whsec_dGhpcy1pcy1hLXRlc3Qtb25seS1zZWNyZXQtMDAwMDE"
	whTime   = int64(1763164800)
)

func TestVerifySignatureHeaderForms(t *testing.T) {
	body := []byte(`{"id":"evt_1","type":"webhook.test"}`)
	good := SignWebhook(time.Unix(whTime, 0), body, whSecret)
	v1 := strings.TrimPrefix(good, "t=1763164800,")
	zeros := "v1=" + strings.Repeat("0", 64)
	cases := []struct {
		name   string
		header string
		want   error
	}{
		{"canonical", good, nil},
		{"spaces after commas", strings.ReplaceAll(good, ",", ", "), nil},
		{"v1 first", v1 + ",t=1763164800", nil},
		{"unknown scheme ignored", good + ",v2=abc", nil},
		{"wrong v1 before the right one", "t=1763164800," + zeros + "," + v1, nil},
		// "V1" is an unknown key, so nothing usable remains.
		{"uppercase key", "t=1763164800,V1=" + v1[3:], ErrSignatureFormat},
		{"empty", "", ErrSignatureFormat},
		{"garbage", "hello", ErrSignatureFormat},
		{"two timestamps", good + ",t=1763164800", ErrSignatureFormat},
		{"timestamp not a number", "t=abc," + v1, ErrSignatureFormat},
		{"timestamp fractional", "t=1763164800.5," + v1, ErrSignatureFormat},
		{"v1 not hex", "t=1763164800,v1=zz", ErrSignatureFormat},
		{"v1 too short", "t=1763164800,v1=abcd", ErrSignatureFormat},
		{"only wrong v1", "t=1763164800," + zeros, ErrSignatureMismatch},
		{"only an unknown scheme", "t=1763164800,v2=abc", ErrSignatureFormat},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := VerifyWebhookSignature(body, tc.header, whSecret, at(whTime))
			if !errors.Is(err, tc.want) {
				t.Errorf("error = %v, want %v", err, tc.want)
			}
		})
	}
	// Uppercase hex digits in the value itself are accepted (hex is case-insensitive).
	if err := VerifyWebhookSignature(body, "t=1763164800,v1="+strings.ToUpper(v1[3:]), whSecret, at(whTime)); err != nil {
		t.Errorf("uppercase digits: %v", err)
	}
	// Only the first 8 candidates are examined.
	many := "t=1763164800" + strings.Repeat(","+zeros, 8) + "," + v1
	if err := VerifyWebhookSignature(body, many, whSecret, at(whTime)); !errors.Is(err, ErrSignatureMismatch) {
		t.Errorf("ninth candidate: %v", err)
	}
}

func TestVerifyWebhookOptions(t *testing.T) {
	body := []byte(`{"id":"evt_1","type":"webhook.test","created":1,"region":null,"project":"prj_1","apiVersion":"2026-11-15","data":{}}`)
	header := SignWebhook(time.Unix(whTime, 0), body, whSecret)
	// A custom tolerance narrows the window in both directions.
	opts := &VerifyOptions{Tolerance: 10 * time.Second, Now: time.Unix(whTime+11, 0)}
	if err := VerifyWebhookSignature(body, header, whSecret, opts); !errors.Is(err, ErrSignatureExpired) {
		t.Errorf("11 s late with 10 s tolerance: %v", err)
	}
	opts.Now = time.Unix(whTime-10, 0)
	if err := VerifyWebhookSignature(body, header, whSecret, opts); err != nil {
		t.Errorf("10 s early with 10 s tolerance: %v", err)
	}
	// The default clock is the real one: a 2025 timestamp is stale today.
	if _, err := VerifyWebhook(body, header, whSecret, nil); !errors.Is(err, ErrSignatureExpired) {
		t.Errorf("real clock: %v", err)
	}
	fresh := SignWebhook(time.Now(), body, whSecret)
	if _, err := VerifyWebhook(body, fresh, whSecret, nil); err != nil {
		t.Errorf("fresh signature: %v", err)
	}
	// An empty secret never verifies, even against a signature made with it.
	forged := SignWebhook(time.Now(), body, "")
	if _, err := VerifyWebhook(body, forged, "", nil); !errors.Is(err, ErrWebhookSecret) {
		t.Errorf("empty secret: %v", err)
	}
	// A good signature over something that is not an event.
	for _, junk := range []string{"", "[]", `{"type":"webhook.test"}`, "not json"} {
		h := SignWebhook(time.Unix(whTime, 0), []byte(junk), whSecret)
		if _, err := VerifyWebhook([]byte(junk), h, whSecret, at(whTime)); !errors.Is(err, ErrWebhookPayload) {
			t.Errorf("body %q: %v", junk, err)
		}
	}
}

func TestVerifyWebhookRotation(t *testing.T) {
	body := []byte(`{"id":"evt_1","type":"webhook.test","data":{}}`)
	header := SignWebhook(time.Unix(whTime, 0), body, whSecret, whOld) // new first, then old
	for _, secret := range []string{whSecret, whOld} {
		if _, err := VerifyWebhook(body, header, secret, at(whTime)); err != nil {
			t.Errorf("secret %.12s...: %v", secret, err)
		}
	}
	if _, err := VerifyWebhook(body, header, "whsec_other", at(whTime)); !errors.Is(err, ErrSignatureMismatch) {
		t.Errorf("third secret: %v", err)
	}
}

func TestEventTypedData(t *testing.T) {
	sign := func(body string) *Event {
		t.Helper()
		ev, err := VerifyWebhook([]byte(body), SignWebhook(time.Unix(whTime, 0), []byte(body), whSecret), whSecret, at(whTime))
		if err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		return ev
	}
	env := func(typ, region, data string) string {
		return `{"id":"evt_01JCM4T8Z2Q0V7N3K5R9XB6DYE","type":"` + typ + `","created":1763164800,"region":` + region +
			`,"project":"prj_01JCM4T8Z2Q0V7N3K5R9XB6DYE","apiVersion":"2026-11-15","data":` + data + `}`
	}

	ev := sign(env("room.finished", `"sjc"`, `{"room":{"name":"standup","sid":"rm_1","createdAt":"2026-11-15T00:00:00Z"},"usage":{"durationSeconds":600,"participantMinutes":20,"moderationMinutes":10,"peakParticipants":3}}`))
	if ev.Region == nil || *ev.Region != "sjc" || ev.APIVersion != "2026-11-15" || ev.Project == "" || !ev.CreatedTime().Equal(time.Unix(1763164800, 0)) {
		t.Errorf("envelope = %+v", ev)
	}
	room, err := ev.RoomData()
	if err != nil || room.Room.Name != "standup" || room.Room.CreatedAt == nil || room.Usage == nil || room.Usage.PeakParticipants != 3 {
		t.Errorf("RoomData = %+v, %v", room, err)
	}
	if _, err := ev.ParticipantData(); err == nil {
		t.Error("ParticipantData on a room event succeeded")
	}

	ev = sign(env("participant.left", `"sjc"`, `{"room":{"name":"standup","sid":"rm_1"},"participant":{"sid":"pa_1","identity":"user-42","name":"Aiko","metadata":"m"},"reason":"kicked","durationSeconds":61}`))
	part, err := ev.ParticipantData()
	if err != nil || part.Participant.Identity != "user-42" || part.Reason != "kicked" || part.DurationSeconds == nil || *part.DurationSeconds != 61 {
		t.Errorf("ParticipantData = %+v, %v", part, err)
	}

	ev = sign(env("track.published", `"sjc"`, `{"room":{"name":"standup","sid":"rm_1"},"participant":{"sid":"pa_1","identity":"user-42"},"track":{"sid":"tr_1","kind":"video","source":"camera"}}`))
	track, err := ev.TrackData()
	if err != nil || track.Track.Kind != KindVideo || track.Track.Source != SourceCamera {
		t.Errorf("TrackData = %+v, %v", track, err)
	}

	ev = sign(env("moderation.flagged", `"ams"`, `{"incidentId":"inc_1","room":{"name":"standup","sid":"rm_1"},"participant":{"sid":"pa_1","identity":"user-42"},"track":{"sid":"tr_1","source":"camera"},"category":"violence","score":0.93,"action":"blur","processedIn":"sjc"}`))
	flag, err := ev.ModerationFlaggedData()
	if err != nil || flag.IncidentID != "inc_1" || flag.Category != CategoryViolence || flag.Score != 0.93 || flag.Action != ActionBlur || flag.ProcessedIn != "sjc" {
		t.Errorf("ModerationFlaggedData = %+v, %v", flag, err)
	}

	ev = sign(env("moderation.unavailable", `"sjc"`, `{"failMode":"closed","affectedRooms":4}`))
	avail, err := ev.ModerationAvailabilityData()
	if err != nil || avail.FailMode != FailClosed || avail.AffectedRooms == nil || *avail.AffectedRooms != 4 {
		t.Errorf("ModerationAvailabilityData = %+v, %v", avail, err)
	}

	ev = sign(env("moderation.paused", `null`, `{"account":"acct_1","reason":"quota","room":{"name":"standup","sid":"rm_1"},"resumesAt":"2027-01-07T00:00:00Z","usedMinutes":60,"limitMinutes":60}`))
	paused, err := ev.ModerationPausedData()
	if err != nil || paused.Account != "acct_1" || paused.Reason != "quota" || paused.Room == nil || paused.Room.SID != "rm_1" ||
		paused.ResumesAt == nil || !paused.ResumesAt.Equal(time.Date(2027, 1, 7, 0, 0, 0, 0, time.UTC)) ||
		paused.UsedMinutes == nil || *paused.UsedMinutes != 60 || paused.LimitMinutes == nil || *paused.LimitMinutes != 60 {
		t.Errorf("ModerationPausedData = %+v, %v", paused, err)
	}
	ev = sign(env("moderation.paused", `null`, `{"account":"acct_1","reason":"something_new","room":null,"resumesAt":null}`))
	paused, err = ev.ModerationPausedData()
	if err != nil || paused.Reason != "something_new" || paused.Room != nil || paused.ResumesAt != nil || paused.UsedMinutes != nil {
		t.Errorf("ModerationPausedData without a room = %+v, %v", paused, err)
	}
	if _, err := ev.ModerationResumedData(); err == nil {
		t.Error("ModerationResumedData on moderation.paused succeeded")
	}
	ev = sign(env("moderation.resumed", `null`, `{"account":"acct_1","reason":"review","room":null}`))
	resumed, err := ev.ModerationResumedData()
	if err != nil || resumed.Account != "acct_1" || resumed.Reason != "review" || resumed.Room != nil {
		t.Errorf("ModerationResumedData = %+v, %v", resumed, err)
	}

	ev = sign(env("usage.free_tier_threshold", `null`, `{"meter":"participant_minutes","percent":80,"used":8000,"included":10000,"periodStart":"2026-10-31T09:30:00Z","periodEnd":"2026-11-30T09:30:00Z"}`))
	if ev.Region != nil {
		t.Errorf("region = %v, want nil", *ev.Region)
	}
	free, err := ev.FreeTierThresholdData()
	if err != nil || free.Meter != "participant_minutes" || free.Percent != 80 || free.Used != 8000 || free.Included != 10000 ||
		!free.PeriodStart.Equal(time.Date(2026, 10, 31, 9, 30, 0, 0, time.UTC)) || !free.PeriodEnd.Equal(time.Date(2026, 11, 30, 9, 30, 0, 0, time.UTC)) {
		t.Errorf("FreeTierThresholdData = %+v, %v", free, err)
	}

	ev = sign(env("webhook.test", `null`, `{"message":"hi"}`))
	test, err := ev.WebhookTestData()
	if err != nil || test.Message != "hi" {
		t.Errorf("WebhookTestData = %+v, %v", test, err)
	}

	// A type this SDK does not know still verifies; only the accessors refuse it.
	ev = sign(env("recording.finished", `"sjc"`, `{"x":1}`))
	if ev.Type != "recording.finished" || string(ev.Data) != `{"x":1}` {
		t.Errorf("unknown type = %+v", ev)
	}
	if _, err := ev.RoomData(); err == nil {
		t.Error("RoomData on an unknown type succeeded")
	}
}

func TestWebhookHandler(t *testing.T) {
	var got []*Event
	fail := false
	h := WebhookHandler(whSecret, func(ctx context.Context, ev *Event) error {
		if fail {
			return errors.New("database down")
		}
		got = append(got, ev)
		return nil
	}, nil)
	body := `{"id":"evt_1","type":"webhook.test","created":1,"region":null,"project":"prj_1","apiVersion":"2026-11-15","data":{"message":"hi"}}`
	post := func(method, body, sig string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/webhooks/purpleume", strings.NewReader(body))
		if sig != "" {
			req.Header.Set(SignatureHeader, sig)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	sig := SignWebhook(time.Now(), []byte(body), whSecret)

	if rec := post(http.MethodPost, body, sig); rec.Code != http.StatusNoContent {
		t.Fatalf("good delivery: %d %s", rec.Code, rec.Body)
	}
	if len(got) != 1 || got[0].ID != "evt_1" || got[0].Type != EventWebhookTest {
		t.Fatalf("handler got %+v", got)
	}
	if rec := post(http.MethodPost, body+" ", sig); rec.Code != http.StatusBadRequest {
		t.Errorf("tampered body: %d", rec.Code)
	}
	if rec := post(http.MethodPost, body, ""); rec.Code != http.StatusBadRequest {
		t.Errorf("no signature: %d", rec.Code)
	}
	// The header twice, even with a good signature first: refused.
	twice := httptest.NewRequest(http.MethodPost, "/webhooks/purpleume", strings.NewReader(body))
	twice.Header.Add(SignatureHeader, sig)
	twice.Header.Add(SignatureHeader, "t=1,v1=00")
	twiceRec := httptest.NewRecorder()
	h.ServeHTTP(twiceRec, twice)
	if twiceRec.Code != http.StatusBadRequest {
		t.Errorf("two signature headers: %d", twiceRec.Code)
	}
	stale := SignWebhook(time.Now().Add(-10*time.Minute), []byte(body), whSecret)
	if rec := post(http.MethodPost, body, stale); rec.Code != http.StatusBadRequest {
		t.Errorf("stale signature: %d", rec.Code)
	}
	if rec := post(http.MethodGet, "", ""); rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "POST" {
		t.Errorf("GET: %d", rec.Code)
	}
	big := strings.Repeat("x", maxWebhookBody+1)
	if rec := post(http.MethodPost, big, SignWebhook(time.Now(), []byte(big), whSecret)); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body: %d", rec.Code)
	}
	if len(got) != 1 {
		t.Errorf("handler ran for a rejected delivery: %d calls", len(got))
	}
	fail = true
	if rec := post(http.MethodPost, body, sig); rec.Code != http.StatusInternalServerError {
		t.Errorf("failing handler: %d", rec.Code)
	}
	// A receiver without a secret answers 500 (so the delivery is retried), never 2xx.
	unconfigured := WebhookHandler("", func(context.Context, *Event) error { return nil }, nil)
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(SignatureHeader, SignWebhook(time.Now(), []byte(body), ""))
	rec := httptest.NewRecorder()
	unconfigured.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("unconfigured receiver: %d", rec.Code)
	}
}
