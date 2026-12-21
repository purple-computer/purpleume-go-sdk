# Changelog

The website's changelog (https://purpleume.com/docs/changelog/) lists the changes that need action.

This repository holds two Go modules with tags of their own: the server client
(`github.com/purple-computer/purpleume-go-sdk`, tags `v0.1.0-beta.N`) and the package that joins
rooms (`github.com/purple-computer/purpleume-go-sdk/rtc`, tags `rtc/v0.1.0-beta.N`).

## Server client

### v0.1.0-beta.4 (2026-12-21)

- `client.Tokens.RevokeAll` ends every connection token of the project issued
  so far (`POST /v1/tokens/revoke-all`), tokens signed locally included. Participants who are
  already connected stay connected. It is safe to repeat, so a server error or a broken
  connection is retried.

### v0.1.0-beta.3 (2026-12-09)

- The usage report's rows and totals carry `Meters`, the minutes by meter, as `GET /v1/usage`
  returns them.

### v0.1.0-beta.2 (2026-12-08)

- The webhook types `moderation.paused` and `moderation.resumed` (`ModerationPausedData()`,
  `ModerationResumedData()`).
- The region list type gives each edge's location in `Pop`.
- `Rooms.Close`, `Participants.Remove` (without `Ban`) and `Webhooks.Delete` return nil when a
  retry gets 404 after a server error or a broken connection: the first attempt did the work.
- Listing every page stops when a cursor comes back a second time.
- A webhook request with more than one `Purpleume-Signature` header is refused, as in the Node.js
  SDK.

### v0.1.0-beta.1 (2026-12-07)

- Messages: `client.Rooms.SendMessage` (`POST /v1/rooms/{room}/messages`) and the token grant
  `Grants.Message`.
- Tokens are signed with EdDSA only; the service no longer accepts HS256 tokens.
- New fields `ModerationSettings.AllowDistillation`, `Track.Layers` and `UsageReport.FreeTier`.
- An empty `MaxResolution` or `ModerationMode` means "not set".

### v0.1.0-beta.0 (2026-11-30)

- First public release.
- Server SDK for Go: mint connection tokens locally, call the REST API (rooms, participants,
  usage, webhooks, events, moderation) and verify webhook deliveries.

## rtc

### rtc/v0.1.0-beta.2 (2026-12-11)

- When the signaling connection never opens, the error names the host and says that a proxy or a
  firewall may be blocking WebSocket connections. The code stays `CodeConnectionFailed`.
- A message sent while the message connection is still being opened waits until it is ready.

### rtc/v0.1.0-beta.1 (2026-12-08)

- Paused moderation: while the account's moderation is paused (the Free plan's monthly limit, or a
  sign-up under review), `ModerationChanged` comes with the state `ModerationPaused`, `Reason`
  and, for the monthly limit, `ResumesAt`; `ModerationResumed` when video is analysed again. A
  track's moderation is `ModerationPaused` meanwhile, with `Publication.ModerationPause()` set.
- A track that the project's moderation settings stop moderating gets the moderation state
  `ModerationOff`.
- The program's own mute and the server's are kept apart, with `Publication.MutedByServer()` and
  `MutedByPublisher()`. While the server mutes a track, `SetMuted(track, false)` fails at once
  with `CodeForbidden`; when the server lifts its mute, a track the program muted itself stays
  muted.
- After the server removes the program, a connection that breaks no longer leads to a rejoin; the
  room ends with the reason the server gave. A room closed because the account reached its
  spending limit ends with the reason `spending_limit`.
- When one location has several edge nodes, every participant of a room joins the same one of
  them, chosen from the room name.
- `ws://` and `http://` are accepted only for loopback hosts.
- `go.mod` asks for Go 1.26.0 (before: 1.24.0), with `golang.org/x/net` v0.62.0.

### rtc/v0.1.0-beta.0 (2026-12-07)

- First public release.
- Join a purpleUMe room from a Go program, for voice agents, recorders and transcribers: receive
  and publish encoded audio and video (Opus, VP8, H.264), publish a camera as simulcast, and
  exchange messages.
