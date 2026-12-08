package purpleume

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Header names of a webhook delivery.
const (
	SignatureHeader = "Purpleume-Signature"
	EventIDHeader   = "Purpleume-Event-Id"
)

// DefaultWebhookTolerance is how old (or how far in the future) a signature
// timestamp may be.
const DefaultWebhookTolerance = 5 * time.Minute

// Webhook verification failures. Test with errors.Is.
var (
	// ErrSignatureFormat: the header is missing or not "t=<unix>,v1=<hex>".
	ErrSignatureFormat = errors.New("purpleume: malformed webhook signature header")
	// ErrSignatureMismatch: no v1 value matches the body and secret.
	ErrSignatureMismatch = errors.New("purpleume: no matching webhook signature")
	// ErrSignatureExpired: the timestamp is outside the tolerance window.
	ErrSignatureExpired = errors.New("purpleume: webhook signature timestamp outside the tolerance window")
	// ErrWebhookPayload: the signature is good but the body is not an event.
	ErrWebhookPayload = errors.New("purpleume: webhook body is not an event")
	// ErrWebhookSecret: the signing secret passed to the SDK is empty.
	ErrWebhookSecret = errors.New("purpleume: webhook signing secret is empty")
)

// Cap on v1 values examined, so a hostile header cannot make verification do
// unbounded HMAC comparisons. A rotation produces two.
const maxSignatures = 8

// maxWebhookBody bounds what WebhookHandler reads.
const maxWebhookBody = 1 << 20

// VerifyOptions tunes webhook verification. The zero value (or nil) is right
// for production.
type VerifyOptions struct {
	// Tolerance is the accepted age of the signature in either direction.
	// Zero or negative means DefaultWebhookTolerance.
	Tolerance time.Duration
	// Now is the time to verify at. Zero means time.Now(). For tests.
	Now time.Time
}

func webhookMAC(secret string, t int64, body []byte) []byte {
	// The key is the whole secret string as shown ("whsec_..."); no decoding.
	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte(strconv.FormatInt(t, 10)))
	h.Write([]byte{'.'})
	h.Write(body)
	return h.Sum(nil)
}

// SignWebhook returns the Purpleume-Signature header value for body at time
// t, with one v1 per secret. It is what the server sends; use it to test
// your own receiver.
func SignWebhook(t time.Time, body []byte, secrets ...string) string {
	ts := t.Unix()
	var b strings.Builder
	b.WriteString("t=")
	b.WriteString(strconv.FormatInt(ts, 10))
	for _, s := range secrets {
		b.WriteString(",v1=")
		b.WriteString(hex.EncodeToString(webhookMAC(s, ts, body)))
	}
	return b.String()
}

// VerifyWebhookSignature checks a Purpleume-Signature header against the raw
// request body. Pass the body exactly as received: re-encoded JSON does not
// match. It returns nil when any v1 value matches secret (two are sent while
// a secret rotation overlaps) and the timestamp is within the tolerance.
func VerifyWebhookSignature(body []byte, signatureHeader, secret string, opts *VerifyOptions) error {
	if secret == "" {
		// An empty key would still "verify" a signature made with an empty
		// key, so a missing environment variable must fail loudly.
		return ErrWebhookSecret
	}
	tolerance, now := DefaultWebhookTolerance, time.Time{}
	if opts != nil {
		if opts.Tolerance > 0 {
			tolerance = opts.Tolerance
		}
		now = opts.Now
	}
	if now.IsZero() {
		now = time.Now()
	}
	var (
		ts    int64
		hasTS bool
		sigs  [][]byte
	)
	for _, part := range strings.Split(signatureHeader, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			return ErrSignatureFormat
		}
		switch k {
		case "t":
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || hasTS {
				return ErrSignatureFormat
			}
			ts, hasTS = n, true
		case "v1":
			raw, err := hex.DecodeString(v)
			if err != nil || len(raw) != sha256.Size {
				return ErrSignatureFormat
			}
			if len(sigs) < maxSignatures {
				sigs = append(sigs, raw)
			}
		default:
			// Unknown keys (a future v2) are ignored so old receivers keep working.
		}
	}
	if !hasTS || len(sigs) == 0 {
		return ErrSignatureFormat
	}
	want := webhookMAC(secret, ts, body)
	matched := false
	for _, s := range sigs {
		// No early exit: compare every candidate in constant time.
		if hmac.Equal(s, want) {
			matched = true
		}
	}
	if !matched {
		return ErrSignatureMismatch
	}
	// Checked after the MAC, so a sender without the secret learns nothing about our clock.
	if d := now.Sub(time.Unix(ts, 0)); d > tolerance || d < -tolerance {
		return ErrSignatureExpired
	}
	return nil
}

// VerifyWebhook verifies the signature of a delivery and returns the event.
// body is the raw request body, signatureHeader the Purpleume-Signature
// header, secret the endpoint's signing secret ("whsec_..."). Refuse a
// request that carries the header more than once (len(r.Header.Values(
// SignatureHeader)) != 1) instead of passing r.Header.Get: WebhookHandler does.
//
// Deliveries may repeat: de-duplicate on Event.ID.
func VerifyWebhook(body []byte, signatureHeader, secret string, opts *VerifyOptions) (*Event, error) {
	if err := VerifyWebhookSignature(body, signatureHeader, secret, opts); err != nil {
		return nil, err
	}
	var ev Event
	if err := json.Unmarshal(body, &ev); err != nil || ev.ID == "" || ev.Type == "" {
		return nil, ErrWebhookPayload
	}
	return &ev, nil
}

// WebhookHandler returns an http.Handler that reads the raw body, verifies
// the signature and calls handle with the event. It answers 204 when handle
// returns nil, 500 when it returns an error (purpleUMe then retries the
// delivery), 400 for a bad signature and 405 for anything but POST.
//
// Do slow work outside handle: a delivery must be answered within 10 seconds.
func WebhookHandler(secret string, handle func(ctx context.Context, ev *Event) error, opts *VerifyOptions) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhookBody))
		if err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "cannot read body", http.StatusBadRequest)
			return
		}
		// Sent more than once, the header is refused like a missing one, as
		// the Node and Python SDKs do: Header.Get would pick the first.
		var header string
		if values := r.Header.Values(SignatureHeader); len(values) == 1 {
			header = values[0]
		}
		ev, err := VerifyWebhook(body, header, secret, opts)
		if err != nil {
			if errors.Is(err, ErrWebhookSecret) {
				// Our misconfiguration, not the sender's fault: ask for a retry.
				http.Error(w, "webhook receiver is not configured", http.StatusInternalServerError)
				return
			}
			// One answer for every verification failure: do not tell a
			// forger which check failed.
			http.Error(w, "invalid signature", http.StatusBadRequest)
			return
		}
		if err := handle(r.Context(), ev); err != nil {
			http.Error(w, "handler failed", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}
