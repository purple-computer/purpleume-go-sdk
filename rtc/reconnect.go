package rtc

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"
)

type actionKind int

const (
	actFinal     actionKind = iota // the session is over
	actResume                      // connect again and resume the session
	actFresh                       // join as a new session: this server is going away
	actToken                       // the token was rejected: get a new one and try once
	actRateLimit                   // wait as long as the server says
	actCapacity                    // no room now: be patient
)

// ending is why a connection ended and what comes next.
type ending struct {
	kind       actionKind
	reason     DisconnectReason // with actFinal, or when nothing may be tried again
	err        *Error
	retryAfter time.Duration
	now        bool // the first attempt needs no delay
}

// classify says what a close code asks for (docs/protocol.md, section 6).
func classify(c closeInfo, message string) ending {
	// After a kicked notice the server is done with this session, whatever
	// code the close then carries (a dropped socket gives 1006): the notice's
	// reason says which code it meant.
	if c.kicked != nil && classifyCode(c, message).kind != actFinal {
		c.code = closeCodeForKicked(c.kicked.Reason)
	}
	return classifyCode(c, message)
}

// closeCodeForKicked is the close code that follows a kicked notice with
// reason. An unknown reason counts as kicked (4000).
func closeCodeForKicked(reason string) int {
	switch reason {
	case "room_closed":
		return 4001
	case "replaced":
		return 4003
	case "account_suspended", "free_allowance_exhausted", "spending_limit":
		return 4403
	}
	return 4000
}

func classifyCode(c closeInfo, message string) ending {
	e := ending{err: c.error(message), retryAfter: c.retryAfter()}
	final := func(r DisconnectReason) ending {
		e.kind, e.reason = actFinal, r
		return e
	}
	switch c.code {
	case 1000:
		return final(ReasonUnknown)
	case 4000:
		return final(ReasonKicked)
	case 4001:
		return final(ReasonRoomClosed)
	case 4003:
		return final(ReasonReplaced)
	case 4400:
		return final(ReasonProtocolError)
	case 4403:
		return final(ReasonForbidden)
	case 4002:
		e.kind, e.reason = actFresh, ReasonServerRestart
	case 4401:
		e.kind, e.reason = actToken, ReasonUnauthorized
	case 4408:
		e.kind, e.reason = actResume, ReasonIdleTimeout
	case 4429:
		e.kind, e.reason = actRateLimit, ReasonRateLimited
	case 4503:
		e.kind, e.reason = actCapacity, ReasonRegionAtCapacity
	default:
		if c.code >= 4000 && c.code <= 4999 {
			return final(ReasonUnknown)
		}
		e.kind, e.reason = actResume, ReasonReconnectFailed
	}
	return e
}

// backoff is the delay before attempt n (from 1): full jitter over an
// exponentially growing span.
func backoff(n int, initial, limit time.Duration) time.Duration {
	span := limit
	if n-1 < 20 {
		span = min(limit, initial<<(n-1))
	}
	return time.Duration(rand.Float64() * float64(span))
}

func (e ending) delay(attempt int, p ReconnectPolicy) time.Duration {
	if attempt == 1 && e.now {
		return 0
	}
	switch e.kind {
	case actFresh:
		return time.Duration(rand.Float64() * float64(250*time.Millisecond))
	case actCapacity:
		return backoff(attempt, max(p.InitialDelay, 2*time.Second), max(p.MaxDelay, 30*time.Second))
	case actRateLimit:
		return max(e.retryAfter, time.Second) + backoff(attempt, p.InitialDelay, p.MaxDelay)
	}
	return backoff(attempt, p.InitialDelay, p.MaxDelay)
}

func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// reconnect brings the room back after e. It returns nil when the room has
// ended instead.
func (r *Room) reconnect(e ending) *signalConn {
	if r.ctx.Err() != nil {
		r.finish(ReasonClosed, nil)
		return nil
	}
	if e.kind == actFinal || r.opts.DisableReconnect || (e.kind == actToken && r.opts.GetToken == nil) {
		r.finish(e.reason, e.err)
		return nil
	}
	// Session after session joined, and the media never got through.
	if r.mediaFailures > r.opts.Reconnect.withDefaults().MaxAttempts {
		r.finish(ReasonReconnectFailed, e.err)
		return nil
	}
	r.setReconnecting()
	conn, reason, err := r.reconnectLoop(e)
	if conn == nil {
		if r.ctx.Err() != nil {
			reason, err = ReasonClosed, nil
		}
		r.finish(reason, err)
	}
	return conn
}

func (r *Room) reconnectLoop(e ending) (*signalConn, DisconnectReason, *Error) {
	var (
		policy       = r.opts.Reconnect.withDefaults()
		droppedAt    = time.Now()
		tokenRetried bool
		tokenFetched bool
		reselected   bool
		next         int
		// A core taken directly covers for edges that did not answer. When it
		// is lost the room may have moved to another core, and the edges may be
		// back: choose again and join as a new session. An edge follows the
		// room by itself.
		direct = r.endpoints[r.current].core
		fresh  bool
	)
	for attempt := 1; attempt <= policy.MaxAttempts; attempt++ {
		if e.kind == actFresh || (direct && e.kind == actResume) {
			fresh = true
		}
		d := e.delay(attempt, policy)
		if r.mediaFailures > 0 {
			// Joining works but the media does not: back off over the sessions.
			d = max(d, backoff(r.mediaFailures, policy.InitialDelay, policy.MaxDelay))
		}
		r.emit(Reconnecting{Attempt: attempt, Delay: d})
		if sleep(r.ctx, d) != nil {
			return nil, ReasonClosed, nil
		}

		rejected := e.kind == actToken
		if rejected && (tokenRetried || r.opts.GetToken == nil) {
			return nil, ReasonUnauthorized, e.err
		}
		if r.opts.GetToken != nil && (rejected || r.claims.expired(time.Now()) || (fresh && !tokenFetched)) {
			tokenRetried = tokenRetried || rejected
			if err := r.renewToken(); err != nil {
				if r.ctx.Err() != nil {
					return nil, ReasonClosed, nil
				}
				r.log.Warn("GetToken failed", "err", err)
				terr := wrapErr(CodeUnauthorized, "GetToken failed", err)
				if rejected {
					return nil, ReasonUnauthorized, terr
				}
				e = ending{kind: actResume, err: terr}
				continue
			}
			tokenFetched = true
		}
		if fresh && !reselected {
			reselected = true
			list, err := r.chooseEndpoints(r.ctx, r.claims, r.endpoints[r.current].url)
			if err == nil {
				r.endpoints, r.current, next = list, 0, 0
			}
		}

		var resume *resumeRef
		if !fresh && r.peer != nil && r.resumeToken != "" && time.Since(droppedAt) < r.resumeWindow {
			resume = &resumeRef{ParticipantSID: r.local.SID(), ResumeToken: r.resumeToken}
		}
		conn, joined, err := r.dialAndJoin(r.ctx, r.endpoints[r.current].url, r.token, resume)
		if err == nil {
			if err = r.adopt(conn, joined, resume != nil); err == nil {
				return conn, "", nil
			}
			conn.leave()
			return nil, ReasonReconnectFailed, wrapErr(CodeInternal, "could not rejoin", err)
		}
		var je *joinError
		if !errors.As(err, &je) {
			return nil, ReasonClosed, nil
		}
		r.log.Info("could not reconnect", "attempt", attempt, "err", je.err)
		if reselected && je.unavailable() && next+1 < len(r.endpoints) {
			next++
			r.current = next
		}
		e = classify(je.info, "")
		e.err = je.err
		e.retryAfter = max(e.retryAfter, je.err.RetryAfter)
		if e.kind == actFinal {
			return nil, e.reason, e.err
		}
	}
	return nil, ReasonReconnectFailed, e.err
}

func (r *Room) renewToken() error {
	token, err := r.opts.GetToken(r.ctx)
	if err != nil {
		return err
	}
	claims, err := decodeToken(token)
	if err != nil {
		return err
	}
	if claims.Region != r.claims.Region {
		list, err := r.chooseEndpoints(r.ctx, claims, "")
		if err != nil {
			return err
		}
		r.endpoints, r.current = list, 0
	}
	r.token, r.claims = token, claims
	return nil
}
