# purpleUMe server SDK for Go

Server SDK for [purpleUMe](https://purpleume.com), real-time video with built-in video moderation.

It does three things, none of which touches media:

- **mint connection tokens** locally, without a network call,
- **call the REST API** (rooms, participants, usage, webhooks, events, moderation),
- **verify webhook deliveries** and give you typed events.

To join a room from Go and send and receive audio and video there, use the module
[`rtc`](rtc/README.md) next to it.

Use it on your server only. The API key secret (`pum_sk_...`) must never reach a browser or a
mobile app; those use the client SDKs with a token minted here.

- Go 1.24 or later. Standard library only.
- The first published version already supports the region `global` (the default for locally
  signed tokens).
- Every call takes a `context.Context`; the `http.Client` is injectable.

## Status

Preview release (`v0.1.0-beta.4`). The API may still change before `v1`; breaking changes are
listed in the release notes.

## Install

```sh
go get github.com/purple-computer/purpleume-go-sdk
```

```go
import purpleume "github.com/purple-computer/purpleume-go-sdk"
```

## Mint a token for a browser client

A connection token lets one participant join one room in one region. Signing is local: the SDK
derives the signing key from your API key secret and makes no request.

```go
minter := purpleume.NewTokenMinter(os.Getenv("PURPLEUME_API_SECRET"))

// In your own, authenticated handler:
token, err := minter.Mint(purpleume.TokenOptions{
	Room:     "standup",           // 1-128 characters of A-Z a-z 0-9 _ . : -
	Identity: "user-42",           // your id for the participant; A-Z a-z 0-9 _ . : @ -
	TTL:      10 * time.Minute,    // 60 s to 24 h; zero means 1 h
	Name:     "Aiko",              // optional display name (at most 128 characters)
	Metadata: `{"role":"host"}`,   // optional opaque string (at most 1024 characters)
})
if err != nil {
	return err // *purpleume.ValidationError: the input (or the secret) is malformed
}
// Send token to the browser; there: await room.connect(token).
```

`purpleume.CreateToken(secret, opts)` is a one-line form of the same. A malformed secret is
reported by `Mint` (and `minter.KeyID()` is empty), so the constructor can be chained.

| Field | Meaning |
| --- | --- |
| `Room`, `Identity` | Required |
| `Region` | Normally left empty: it then is `purpleume.DefaultRegion` (`"global"`), purpleUMe places the room, and the client connects to `wss://global.rtc.purpleume.com/rtc`. A locally signed token never falls back to the project's default region. `client.Regions.List` lists the regions, each with its `Edges` (users normally connect through one) and its `Cores` (`global`: Fremont, Amsterdam; a cover the client SDKs connect to only when no edge can be used) |
| `TTL` | Lifetime, whole seconds. Expiry does not disconnect a participant who already joined |
| `Grants` | `Publish`, `Subscribe`, `Message` (`*bool`) and `Sources`. Everything omitted is allowed. A non-nil empty `Sources` allows no source at all. `Message` allows sending messages to the room (receiving needs no grant) |
| `Moderation` | Overrides the project's moderation default for this participant's video, if the project allows overrides |
| `MaxResolution` | The room's maximum resolution: `ResolutionAudio`, `Resolution720p` (the default when empty), `Resolution1080p` (Business plan) or `Resolution2160p` (4K, Enterprise plan). The first participant fixes the room's class; a value above the project's plan is refused when joining |
| `ModerationMode` | The room's moderation mode: `ModerationModeAuto` (one frame every 1-5 seconds) or `ModerationModeFixed` (one frame every second, paid plans). Empty keeps the project's setting. Honoured only if the project allows token overrides; the first participant fixes the room's mode |
| `JTI`, `Now` | Token id and issue time. For tests; by default a fresh ULID and the current time |

A viewer who may watch but not publish:

```go
minter.Mint(purpleume.TokenOptions{
	Room: "town-hall", Identity: "viewer-7",
	Grants: &purpleume.Grants{Publish: purpleume.Ptr(false)},
})
```

The checks are the server's own, so the SDK never produces a token the media server would refuse
for its shape. `purpleume.DecodeToken(token)` returns the header and claims for debugging. It
does **not** verify the signature or the expiry: never base a decision on it.

If you would rather have the server mint the token (it fills in the project's default region and
checks the account and the region), use `client.Tokens.Create(ctx, purpleume.TokenRequest{...})`.

## Mint a token for WHIP ingest

An encoder (OBS Studio, GStreamer, FFmpeg) publishes into a room over WHIP with the same kind of
token as its bearer token: the token is the stream key.

```go
region := purpleume.DefaultRegion // "global"
token, err := minter.Mint(purpleume.TokenOptions{
	Room:     "keynote",
	Identity: "studio-encoder",
	Region:   region,
	// Checked on every (re)connect of the encoder, never while a session
	// runs: cover the event plus a margin. The maximum is 24 hours.
	TTL:  4 * time.Hour,
	Name: "Studio",
	Grants: &purpleume.Grants{
		Publish:   purpleume.Ptr(true),
		Subscribe: purpleume.Ptr(false),
		Sources:   []purpleume.TrackSource{purpleume.SourceCamera, purpleume.SourceMicrophone},
	},
})

whipURL := "https://" + region + ".rtc.purpleume.com/whip"
// OBS: Service "WHIP", Server = whipURL, Bearer Token = token.
```

Mint one token per stream, treat it like a password, and to cut a stream off remove the
participant (`client.Participants.Remove` with `Ban: true`).

## List rooms and kick a participant

```go
client, err := purpleume.NewClient(os.Getenv("PURPLEUME_API_SECRET"))
if err != nil {
	return err
}

// One page...
page, err := client.Rooms.List(ctx, &purpleume.ListRoomsParams{Limit: 50})
// page.Data, page.NextCursor ("" on the last page)

// ...or every room, fetching pages as needed (range over func).
for room, err := range client.Rooms.ListAll(ctx, nil) {
	if err != nil {
		return err
	}
	fmt.Println(room.Name, room.ParticipantCount)
}

// Participants page the same way (default 100 per page, at most 500).
first, err := client.Participants.List(ctx, "standup", &purpleume.ListParticipantsParams{Limit: 500})
for p, err := range client.Participants.ListAll(ctx, "standup", nil) {
	if err != nil {
		return err
	}
	fmt.Println(p.Identity, p.Connection)
}

// Kick. With Ban the identity cannot rejoin until its current tokens expire.
err = client.Participants.Remove(ctx, "standup", "user-42", &purpleume.RemoveParticipantParams{Ban: true})

// Stop forwarding someone's microphone without removing them.
err = client.Participants.Mute(ctx, "standup", "user-7",
	purpleume.MuteParticipantRequest{Muted: true, Sources: []purpleume.TrackSource{purpleume.SourceMicrophone}}, nil)
```

A nil params pointer, or an empty `Region`, means the project's default region.

### All operations

| Call | HTTP |
| --- | --- |
| `client.Tokens.Create(ctx, req)` | `POST /v1/tokens` |
| `client.Tokens.RevokeAll(ctx)` | `POST /v1/tokens/revoke-all` |
| `client.Regions.List(ctx)` | `GET /v1/regions` (public: the secret is not sent) |
| `client.Rooms.List(ctx, params)`, `.ListAll(ctx, params)` | `GET /v1/rooms` |
| `client.Rooms.Get(ctx, room, params)` | `GET /v1/rooms/{room}` |
| `client.Rooms.Close(ctx, room, params)` | `DELETE /v1/rooms/{room}` |
| `client.Rooms.SendMessage(ctx, room, SendMessageRequest{Payload: …}, params)` | `POST /v1/rooms/{room}/messages` |
| `client.Participants.List(ctx, room, params)`, `.ListAll(ctx, room, params)` | `GET /v1/rooms/{room}/participants` |
| `client.Participants.Remove(ctx, room, identity, params)` | `DELETE /v1/rooms/{room}/participants/{identity}` |
| `client.Participants.Mute(ctx, room, identity, req, params)` | `POST .../participants/{identity}/mute` |
| `client.Usage.Get(ctx, params)` | `GET /v1/usage` (`FreeTier` is per billing period: `PeriodStart` / `PeriodEnd`) |
| `client.Webhooks.List`, `.Create`, `.Get`, `.Update`, `.Delete` | `/v1/webhooks`, `/v1/webhooks/{id}` |
| `client.Webhooks.RotateSecret(ctx, id)` | `POST /v1/webhooks/{id}/rotate-secret` |
| `client.Webhooks.Test(ctx, id)` | `POST /v1/webhooks/{id}/test` |
| `client.Webhooks.ListDeliveries(ctx, id, params)`, `.ListAllDeliveries(...)` | `GET /v1/webhooks/{id}/deliveries` |
| `client.Webhooks.ResendDelivery(ctx, id, deliveryID)` | `POST .../deliveries/{deliveryId}/resend` |
| `client.Events.List(ctx, params)`, `.ListAll(ctx, params)` | `GET /v1/events` |
| `client.Moderation.GetSettings(ctx)`, `.UpdateSettings(ctx, patch)` | `/v1/moderation/settings` |
| `client.Moderation.ListIncidents(ctx, params)`, `.ListAllIncidents(ctx, params)` | `GET /v1/moderation/incidents` |

`List...` returns one `*Page[T]`; `ListAll...` returns an `iter.Seq2[T, error]` that yields an
error once (with the zero item) and stops.

Client options:

| Option | Default | |
| --- | --- | --- |
| `WithBaseURL(url)` | `https://api.purpleume.com` | `http://` is accepted for loopback hosts only, unless `WithInsecureHTTP()` |
| `WithHTTPClient(hc)` | a new `http.Client` | Inject your own (proxy, instrumentation, transport). A copy is used and it does not follow redirects |
| `WithTimeout(d)` | 30 s | Time limit of one attempt; the context bounds the whole call |
| `WithMaxRetries(n)` | 2 | `0` disables retries |
| `WithUserAgent(s)` | | Appended to `purpleume-go/<version>` |

## Receive and verify a webhook

purpleUMe POSTs each event as JSON with a `Purpleume-Signature: t=<unix>,v1=<hex>` header.
`WebhookHandler` reads the raw body, checks the signature in constant time, rejects timestamps
more than 5 minutes old or in the future, accepts either secret while a rotation overlaps (two
`v1` values), and hands you the event:

```go
secret := os.Getenv("PURPLEUME_WEBHOOK_SECRET") // whsec_..., shown once when the endpoint is created

http.Handle("POST /webhooks/purpleume", purpleume.WebhookHandler(secret,
	func(ctx context.Context, ev *purpleume.Event) error {
		switch ev.Type {
		case purpleume.EventParticipantJoined:
			d, err := ev.ParticipantData()
			if err != nil {
				return err
			}
			log.Println(d.Participant.Identity, "joined", d.Room.Name)
		case purpleume.EventModerationFlagged:
			d, err := ev.ModerationFlaggedData()
			if err != nil {
				return err
			}
			log.Println(d.Category, d.Score, d.Action)
		default:
			// Keep a default: new event types can appear.
		}
		return nil // 204. An error answers 500 and purpleUMe retries the delivery.
	}, nil))
```

The handler answers `204` when your function returns nil, `500` when it returns an error, `400`
for a bad signature, `405` for anything but `POST`, `413` above 1 MiB.

With another router, or to control the response yourself, call `VerifyWebhook` with the raw body:

```go
body, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
ev, err := purpleume.VerifyWebhook(body, r.Header.Get(purpleume.SignatureHeader), secret, nil)
switch {
case errors.Is(err, purpleume.ErrSignatureFormat),   // header missing or malformed
	errors.Is(err, purpleume.ErrSignatureMismatch),   // no v1 matches body and secret
	errors.Is(err, purpleume.ErrSignatureExpired),    // timestamp outside the tolerance
	errors.Is(err, purpleume.ErrWebhookPayload):      // well signed, but not an event
	http.Error(w, "invalid signature", http.StatusBadRequest)
	return
case err != nil:
	http.Error(w, "receiver misconfigured", http.StatusInternalServerError) // ErrWebhookSecret: empty secret
	return
}
```

**The signature covers the raw bytes of the body.** Verify before decoding; re-encoded JSON does
not match. `VerifyOptions{Tolerance, Now}` changes the window and the clock (for tests);
`SignWebhook(t, body, secrets...)` produces a valid header, for tests of your own receiver.

Rules of the road:

- Answer `2xx` within 10 seconds; anything else is retried (up to 8 attempts over about a day).
  Queue slow work instead of doing it in the handler.
- Deliveries are not ordered and may repeat. De-duplicate on `Event.ID`, which never changes
  across retries and resends.
- Missed something? `client.Events.ListAll(ctx, &purpleume.ListEventsParams{Since: t})` lists the
  last 30 days.

Event types and their data accessors (each returns an error for an event of another type):

| `Event.Type` | Accessor |
| --- | --- |
| `room.started`, `room.finished` | `RoomData()` (`Usage` on `room.finished`) |
| `participant.joined`, `participant.left` | `ParticipantData()` (`Reason`, `DurationSeconds` on `participant.left`) |
| `track.published`, `track.unpublished` | `TrackData()` |
| `moderation.flagged` | `ModerationFlaggedData()` |
| `moderation.unavailable`, `moderation.recovered` | `ModerationAvailabilityData()` |
| `moderation.paused` | `ModerationPausedData()` (`Reason` `quota` / `review`, `ResumesAt` may be nil; no video is analysed; it keeps flowing with fail mode `open`) |
| `moderation.resumed` | `ModerationResumedData()` |
| `usage.free_tier_threshold` | `FreeTierThresholdData()` (billing period in `PeriodStart` / `PeriodEnd`; `Event.Region` is nil) |
| `webhook.test` | `WebhookTestData()` |

`Event.Data` is the raw JSON, for types this version of the SDK does not know yet.

## Error handling and retries

```go
room, err := client.Rooms.Get(ctx, "standup", nil)
var apiErr *purpleume.APIError
var invalid *purpleume.ValidationError
switch {
case errors.As(err, &apiErr):
	// apiErr.Code       stable, machine-readable: purpleume.CodeNotFound, CodeRateLimited, ...
	// apiErr.Status     HTTP status
	// apiErr.Message    for humans; may change
	// apiErr.RequestID  quote it when contacting support
	// apiErr.RetryAfter how long the server asked to wait (429, sometimes 503)
	if apiErr.Code == purpleume.CodeNotFound {
		// the room is not active
	}
case errors.As(err, &invalid):
	// invalid.Field: the argument the SDK rejected before sending anything
case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
	// timed out or cancelled
case err != nil:
	// transport error (wraps the *url.Error of net/http)
}
```

The documented REST codes are the `Code*` constants (`purpleume.ErrorCodes()` lists them):
`CodeInvalidRequest`, `CodeUnauthorized`, `CodeForbidden`, `CodeAccountSuspended`, `CodeNotFound`,
`CodeRateLimited`, `CodeLimitExceeded`, `CodeRegionUnknown`, `CodeRegionAtCapacity`,
`CodeModerationUnavailable`, `CodePaymentMethodRequired`, `CodeWebhookDisabled` (409: test send or
resend to a disabled endpoint) and `CodeInternal`. The API may add codes: `APIError.Code` keeps an
unknown code exactly as sent (`purpleume.IsKnownErrorCode` is then false), so decide on it by
`APIError.Status`. A response the SDK cannot read (a 2xx that is not the documented JSON, or a body
larger than 16 MiB) is an `*APIError` with `CodeInvalidResponse` and the response's status, as in the
Node and Python SDKs; it is not retried.

The API secret is never logged and never part of an error; printing a `*Client` or a
`*TokenMinter` (`%v`, `%+v`, `%#v`) shows the key id, not the secret.

What is retried automatically (at most `WithMaxRetries` times, default 2):

| Situation | Retried for | Wait |
| --- | --- | --- |
| `429` | every method (the request was not processed) | `Retry-After`; if it exceeds 60 s the error is returned instead |
| `5xx`, transport error, attempt timeout | `GET`, `DELETE`, `PATCH`, and the three `POST`s that are safe to repeat: `Tokens.Create`, `Tokens.RevokeAll` and `Participants.Mute` | 0.5 s, 1 s, 2 s ... capped at 8 s, with jitter; at least `Retry-After` if the response has one |
| other `4xx`, redirects (`3xx`) | never | |

`Webhooks.Create`, `Webhooks.RotateSecret`, `Webhooks.Test` and `Webhooks.ResendDelivery` are
**not** repeated after a `5xx` or a transport error, because the first attempt may have taken
effect (a second endpoint, a second rotation that discards the first new secret, a duplicate
delivery). After such an error, look before trying again (`Webhooks.List`, `ListDeliveries`).

`Rooms.Close`, `Participants.Remove` (without `Ban`) and `Webhooks.Delete` return nil when a retry
gets `404` after a `5xx` or a transport error: the first attempt did the work. A `404` at the first
attempt, or after a kick with `Ban` (the ban may not have been written), is returned as `not_found`.

Cancelling the context ends a call at once, including the waits between retries (also the wait
a `429` asked for): the error is then the context's.

## Example

[`examples/server`](examples/server/main.go) is a complete token server and webhook receiver on
`net/http`:

```sh
PURPLEUME_API_SECRET=pum_sk_... PURPLEUME_WEBHOOK_SECRET=whsec_... go run ./examples/server
curl 'http://localhost:3000/token?room=standup&identity=user-42'
```

## Notes on the token format

Tokens are EdDSA (Ed25519) JWTs. The signing key is not the API key secret but an Ed25519 key
derived from it: `keyMaterial = HMAC-SHA256(secret, "rtc-token-v1")` (`purpleume.DeriveTokenKeyMaterial`),
then the 32-byte seed `HMAC-SHA256(keyMaterial, "rtc-token-ed25519-v1")` (`purpleume.DeriveSigningKey`).
The key material signs tokens: keep it as secret as the API secret. `DeriveVerifyKey` is its
deprecated old name and will be removed in a later version. purpleUMe's media
servers hold only the public key (`minter.PublicKey()`), which verifies tokens but cannot create
them. The key id (`key_<ULID>`) in `kid` and `iss` is taken from the secret
(`pum_sk_<ULID>_<random>`). Ed25519 signatures are deterministic, so for a given input the SDK
produces exactly the bytes the purpleUMe server and the Node and Python SDKs produce (same claim
order, same JSON escaping). `Name` and `Metadata` must be valid UTF-8.

## Development

```sh
go vet ./...
go test ./...
```

`testdata/token_vectors.json` and `testdata/signature_vectors.json` are copies of the canonical
test vectors of the purpleUMe server; tokens and webhook signatures made by this SDK must match
them byte for byte. `testdata/extra_token_vectors.json` covers JSON escaping corners and is generated here
(`PURPLEUME_UPDATE_VECTORS=1 go test -run TestExtraTokenVectors`); the Node and Python SDKs are
checked against it.

## License

Apache License 2.0 (`Apache-2.0`). Copyright 2026 Purple Computer, Inc. See [`LICENSE`](LICENSE) and [`NOTICE`](NOTICE).
Copyright 2026 Purple Computer, Inc.
