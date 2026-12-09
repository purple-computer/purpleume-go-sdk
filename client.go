// Package purpleume is the server-side SDK for purpleUMe, a real-time video
// service with built-in video moderation.
//
// It does three things, none of which touch media:
//
//   - mint connection tokens locally (TokenMinter, CreateToken),
//   - call the REST API (Client),
//   - verify webhook deliveries (VerifyWebhook, WebhookHandler).
//
// Use it on your server only: the API key secret must never reach a browser
// or a mobile app.
package purpleume

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Version is the version of this SDK.
const Version = "0.1.0-beta.3"

// Client defaults.
const (
	DefaultBaseURL    = "https://api.purpleume.com"
	DefaultTimeout    = 30 * time.Second
	DefaultMaxRetries = 2

	retryBaseDelay = 500 * time.Millisecond
	retryMaxDelay  = 8 * time.Second
	// A Retry-After longer than this is not waited for; the error is returned instead.
	maxRetryAfter   = 60 * time.Second
	maxResponseBody = 16 << 20
)

// Client calls the purpleUMe REST API. It is safe for concurrent use.
type Client struct {
	secret     string
	keyID      string
	baseURL    string
	hc         *http.Client
	timeout    time.Duration
	maxRetries int
	userAgent  string
	insecure   bool

	// Replaced in tests so retries do not wait.
	sleep  func(ctx context.Context, d time.Duration) error
	jitter func() float64

	Tokens       *TokensService
	Regions      *RegionsService
	Rooms        *RoomsService
	Participants *ParticipantsService
	Usage        *UsageService
	Webhooks     *WebhooksService
	Events       *EventsService
	Moderation   *ModerationService
}

// Option configures a Client.
type Option func(*Client) error

// WithBaseURL sets the API base URL (default https://api.purpleume.com).
// Plain http:// is accepted for loopback hosts only, unless WithInsecureHTTP is given.
func WithBaseURL(base string) Option {
	return func(c *Client) error { c.baseURL = base; return nil }
}

// WithHTTPClient sets the http.Client used for every request (default: a new
// client with default transport). Its Timeout, if set, applies in addition to WithTimeout.
// The client is copied and the copy does not follow redirects (its CheckRedirect
// is replaced), so the API secret is never sent on to another URL; hc itself is
// not changed.
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) error {
		if hc == nil {
			return invalid("httpClient", "must not be nil")
		}
		cp := *hc
		c.hc = &cp
		return nil
	}
}

// noRedirect makes the client return a 3xx response as it is instead of
// following it: net/http would send the Authorization header on to the same
// host or a subdomain, over plain http too. The Node and Python SDKs do the same.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// WithTimeout sets the time limit of one attempt (default 30 s). The context
// passed to a call bounds the whole call including retries.
func WithTimeout(d time.Duration) Option {
	return func(c *Client) error {
		if d <= 0 {
			return invalid("timeout", "must be positive")
		}
		c.timeout = d
		return nil
	}
}

// WithMaxRetries sets how often a failed request is retried (default 2; 0 disables retries).
func WithMaxRetries(n int) Option {
	return func(c *Client) error {
		if n < 0 || n > 10 {
			return invalid("maxRetries", "must be between 0 and 10")
		}
		c.maxRetries = n
		return nil
	}
}

// WithUserAgent appends a product token for your application to the User-Agent header.
func WithUserAgent(suffix string) Option {
	return func(c *Client) error {
		if strings.ContainsAny(suffix, "\r\n") {
			return invalid("userAgent", "must not contain line breaks")
		}
		if suffix != "" {
			c.userAgent += " " + suffix
		}
		return nil
	}
}

// WithInsecureHTTP allows an http:// base URL for a host that is not
// loopback. The API key secret then travels unencrypted: for test setups only.
func WithInsecureHTTP() Option {
	return func(c *Client) error { c.insecure = true; return nil }
}

// NewClient returns a client that authenticates with an API key secret ("pum_sk_...").
func NewClient(apiSecret string, opts ...Option) (*Client, error) {
	keyID, err := KeyIDFromSecret(apiSecret)
	if err != nil {
		return nil, err
	}
	c := &Client{
		secret:     apiSecret,
		keyID:      keyID,
		baseURL:    DefaultBaseURL,
		timeout:    DefaultTimeout,
		maxRetries: DefaultMaxRetries,
		userAgent:  "purpleume-go/" + Version,
		sleep:      sleepCtx,
		jitter:     rand.Float64,
	}
	for _, o := range opts {
		if err := o(c); err != nil {
			return nil, err
		}
	}
	if c.hc == nil {
		c.hc = &http.Client{}
	}
	c.hc.CheckRedirect = noRedirect
	u, err := url.Parse(c.baseURL)
	if err != nil || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return nil, invalid("baseURL", "must be an absolute URL without query, fragment or credentials")
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !c.insecure && !isLoopback(u.Hostname()) {
			return nil, invalid("baseURL", "must use https (http is accepted for loopback hosts only)")
		}
	default:
		return nil, invalid("baseURL", "must use https")
	}
	c.baseURL = strings.TrimRight(u.String(), "/")

	c.Tokens = &TokensService{c}
	c.Regions = &RegionsService{c}
	c.Rooms = &RoomsService{c}
	c.Participants = &ParticipantsService{c}
	c.Usage = &UsageService{c}
	c.Webhooks = &WebhooksService{c}
	c.Events = &EventsService{c}
	c.Moderation = &ModerationService{c}
	return c, nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// String hides the secret from accidental logging.
func (c *Client) String() string { return "purpleume.Client(" + c.keyID + ", " + c.baseURL + ")" }

// GoString hides the secret from %#v.
func (c *Client) GoString() string { return c.String() }

// KeyID returns the id of the API key the client authenticates with.
func (c *Client) KeyID() string { return c.keyID }

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// call describes one API request.
type call struct {
	method string
	path   string // starts with "/v1/"; segments already escaped
	query  url.Values
	body   any // JSON request body, or nil
	out    any // decoded from a 2xx body, or nil
	// safePost marks a POST that may be repeated after a 5xx or a transport
	// error because repeating it changes nothing (minting a token, setting a
	// mute state). Other POSTs are retried only on 429, where the server did
	// not process the request.
	safePost bool
	// public requests carry no Authorization header.
	public bool
	// goneIsDone marks a DELETE whose end state is "it is not there": a 404
	// after a try that may have gone through (a 5xx, a transport error) means
	// that try did it.
	goneIsDone bool
}

func (cl call) repeatable() bool { return cl.method != http.MethodPost || cl.safePost }

// backoff returns the wait before retry number attempt+1: capped exponential
// with jitter (50-100 % of the step).
func (c *Client) backoff(attempt int) time.Duration {
	d := retryBaseDelay << attempt
	if d > retryMaxDelay || d <= 0 {
		d = retryMaxDelay
	}
	return time.Duration(float64(d) * (0.5 + 0.5*c.jitter()))
}

func (c *Client) do(ctx context.Context, cl call) error {
	var payload []byte
	if cl.body != nil {
		var err error
		if payload, err = json.Marshal(cl.body); err != nil {
			return fmt.Errorf("purpleume: encode request: %w", err)
		}
	}
	target := c.baseURL + cl.path
	if len(cl.query) > 0 {
		target += "?" + cl.query.Encode()
	}
	uncertain := false // an earlier try may have been applied
	for attempt := 0; ; attempt++ {
		status, header, body, err := c.attempt(ctx, cl, target, payload)
		last := attempt >= c.maxRetries
		if errors.Is(err, errResponseTooLarge) {
			// Not retried: the same request gets the same answer.
			return invalidResponse(status, header, fmt.Sprintf("the response of %s %s is larger than %d bytes", cl.method, cl.path, maxResponseBody), nil)
		}
		if err != nil {
			if ctx.Err() != nil {
				// The caller gave up; do not dress it up as a network error.
				return fmt.Errorf("purpleume: %s %s: %w", cl.method, cl.path, ctx.Err())
			}
			if last || !cl.repeatable() {
				return fmt.Errorf("purpleume: %s %s: %w", cl.method, cl.path, err)
			}
			uncertain = true
			if err := c.sleep(ctx, c.backoff(attempt)); err != nil {
				return fmt.Errorf("purpleume: %s %s: %w", cl.method, cl.path, err)
			}
			continue
		}
		if status == http.StatusNotFound && uncertain && cl.goneIsDone {
			return nil
		}
		if status >= 200 && status < 300 {
			if cl.out == nil || status == http.StatusNoContent || len(body) == 0 {
				return nil
			}
			if err := json.Unmarshal(body, cl.out); err != nil {
				return invalidResponse(status, header, fmt.Sprintf("the response of %s %s is not the JSON the API documents", cl.method, cl.path), err)
			}
			return nil
		}
		apiErr := parseAPIError(status, header, body)
		if last {
			return apiErr
		}
		var wait time.Duration
		switch {
		case status == http.StatusTooManyRequests:
			// Not processed, so any method may be repeated.
			wait = apiErr.RetryAfter
			if wait <= 0 {
				wait = c.backoff(attempt)
			}
		case status >= 500 && cl.repeatable():
			uncertain = true
			wait = max(c.backoff(attempt), apiErr.RetryAfter)
		default:
			return apiErr
		}
		if wait > maxRetryAfter {
			return apiErr
		}
		if err := c.sleep(ctx, wait); err != nil {
			// The caller gave up while waiting: report that, as the other paths do.
			return fmt.Errorf("purpleume: %s %s: %w", cl.method, cl.path, err)
		}
	}
}

// attempt sends the request once and returns the whole response.
func (c *Client) attempt(ctx context.Context, cl call, target string, payload []byte) (int, http.Header, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	var rd io.Reader
	if payload != nil {
		rd = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, cl.method, target, rd)
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.userAgent)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if !cl.public {
		req.Header.Set("Authorization", "Bearer "+c.secret)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody+1))
	if err != nil {
		return 0, nil, nil, err
	}
	if len(body) > maxResponseBody {
		return resp.StatusCode, resp.Header, nil, errResponseTooLarge
	}
	return resp.StatusCode, resp.Header, body, nil
}

// errResponseTooLarge is what attempt returns for a body over maxResponseBody.
var errResponseTooLarge = errors.New("response body is too large")

// invalidResponse is the error for a response the SDK cannot read: a 2xx
// that is not the documented JSON, or a body over maxResponseBody. It is an
// *APIError with CodeInvalidResponse, as in the Node and Python SDKs.
func invalidResponse(status int, header http.Header, message string, cause error) *APIError {
	return &APIError{Code: CodeInvalidResponse, Message: message, Status: status, RequestID: header.Get("X-Request-Id"), cause: cause}
}

func parseAPIError(status int, header http.Header, body []byte) *APIError {
	e := &APIError{Status: status, RequestID: header.Get("X-Request-Id")}
	var env struct {
		Error struct {
			Code       string `json:"code"`
			Message    string `json:"message"`
			RetryAfter int64  `json:"retryAfter"`
			RequestID  string `json:"requestId"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &env) == nil && env.Error.Code != "" {
		e.Code, e.Message = env.Error.Code, env.Error.Message
		if env.Error.RequestID != "" {
			e.RequestID = env.Error.RequestID
		}
		if env.Error.RetryAfter > 0 {
			e.RetryAfter = time.Duration(env.Error.RetryAfter) * time.Second
		}
	} else {
		// Not our envelope: a proxy or load balancer answered.
		e.Code, e.Message = codeForStatus(status), http.StatusText(status)
		if e.Message == "" {
			e.Message = "HTTP " + strconv.Itoa(status)
		}
	}
	if d, ok := parseRetryAfter(header.Get("Retry-After"), time.Now()); ok {
		e.RetryAfter = d
	}
	return e
}

func codeForStatus(status int) string {
	switch {
	case status == http.StatusBadRequest:
		return CodeInvalidRequest
	case status == http.StatusUnauthorized:
		return CodeUnauthorized
	case status == http.StatusForbidden:
		return CodeForbidden
	case status == http.StatusNotFound:
		return CodeNotFound
	case status == http.StatusTooManyRequests:
		return CodeRateLimited
	case status >= 500:
		return CodeInternal
	}
	return CodeUnknown
}

// parseRetryAfter reads a Retry-After header: seconds or an HTTP date.
func parseRetryAfter(v string, now time.Time) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		if n < 0 || n > 86400*365 {
			return 0, false
		}
		return time.Duration(n) * time.Second, true
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(t.Sub(now), 0), true
	}
	return 0, false
}
