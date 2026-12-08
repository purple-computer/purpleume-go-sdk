# Join purpleUMe rooms from Go

`github.com/purple-computer/purpleume-go-sdk/rtc` lets a Go program take part in a
[purpleUMe](https://purpleume.com) room: AI voice agents, recorders, transcribers, bridges to other
systems. It receives and publishes encoded audio and video (Opus, VP8, H.264) and exchanges messages
with everyone in the room.

It is a module of its own, so that programs that only mint tokens or call the REST API do not pull in
a WebRTC stack. Go 1.24 or later; pure Go, no cgo.

Preview release (`rtc/v0.1.0-beta.1`). The API may still change before `v1`.

```sh
go get github.com/purple-computer/purpleume-go-sdk
go get github.com/purple-computer/purpleume-go-sdk/rtc
```

## Join

```go
minter := purpleume.NewTokenMinter(os.Getenv("PURPLEUME_API_SECRET"))
mint := func(context.Context) (string, error) {
	return minter.Mint(purpleume.TokenOptions{Room: "standup", Identity: "agent", TTL: time.Hour})
}
token, err := mint(ctx)
if err != nil {
	return err
}
room, err := rtc.Connect(ctx, token, &rtc.Options{
	GetToken:  mint, // for programs that stay longer than one token is valid
	Subscribe: rtc.SubscribeAudio,
	OnEvent: func(room *rtc.Room, ev rtc.Event) {
		switch ev := ev.(type) {
		case rtc.ParticipantJoined:
			log.Printf("%s is here", ev.Participant.Identity())
		case rtc.TrackSubscribed:
			go listen(ev.Participant.Identity(), ev.Track)
		}
	},
})
if err != nil {
	return err
}
defer room.Close()
<-room.Done()
return room.Err()
```

Events arrive one at a time and in order. Participants and tracks that were there before the program
are reported like new ones, so this one function is enough.

The program is an ordinary participant: it is listed, counts towards the limits of the room, is
billed like any participant, and can be removed with the REST API. Restrict what it can do with the
grants of its token (a recorder needs no `Publish`).

## Receive

```go
func listen(who string, track *rtc.RemoteTrack) {
	for {
		s, err := track.ReadSample(context.Background())
		if err != nil {
			return // io.EOF: unpublished, left, or the room ended
		}
		decode(who, s.Data) // one Opus packet, or one complete video frame
	}
}
```

Samples are in order. `Sample.Lost` says how many packets are missing before one: let the Opus
decoder conceal them; for video ask for a new start with `track.RequestKeyframe()`. A video frame that
grows past 8 MiB without ending is dropped and counted in `Lost` of the next one. `ReadRTP` gives
the packets as they arrived instead.

The package does not decode or encode. Add an Opus library of your choice when you need PCM.

## Publish

```go
track, err := rtc.NewLocalTrack(rtc.LocalTrackOptions{Codec: rtc.CodecOpus})
if err != nil {
	return err
}
if _, err := room.Publish(ctx, track); err != nil {
	return err
}
pacer := rtc.NewPacer(track, 10*time.Second)
defer pacer.Close()
for _, packet := range speech { // as fast as it is synthesised
	if err := pacer.Push(ctx, packet, rtc.OpusDuration(packet)); err != nil {
		return err
	}
}
```

The pacer sends at the speed the sound is played. `pacer.Clear()` drops what is still waiting, which
is what an agent does when somebody talks over it; `pacer.Drain(ctx)` waits for the end. Live media
that arrives at its own pace goes to `track.WriteSample` directly.

For video write complete frames (H.264 in Annex B format) and make a keyframe when
`OnKeyframeRequest` is called.

A camera can also be sent as simulcast: up to three layers of the same picture, from which the
server forwards each subscriber the one that fits its screen and connection. The package does not
encode, so it decides the layers and your program encodes each of them:

```go
cam, err := rtc.NewLocalTrack(rtc.LocalTrackOptions{
	Codec: rtc.CodecVP8,
	Simulcast: &rtc.SimulcastOptions{
		Width: 1280, Height: 720, // of the full picture
		OnKeyframeRequest: func(rid string) { encoders[rid].ForceKeyframe() },
	},
})
if err != nil {
	return err
}
for _, l := range cam.Layers() { // q 320x180, h 640x360, f 1280x720
	encoders[l.RID()] = newEncoder(l.Width(), l.Height(), l.MaxBitrate())
}
if _, err := room.Publish(ctx, cam); err != nil {
	return err
}
// for every frame, each layer
err = layer.WriteSample(frame, 33*time.Millisecond)
```

The number of layers follows the shorter side, as in the other SDKs: three (`q`, `h`, `f`) from
540 px, two (`h`, `f`) from 270 px, and below that one encoding without a rid, written the same way.
`LocalLayer.MaxBitrate` splits `SimulcastOptions.MaxBitrate` (or the default for the size) 1 : 3 : 11,
capped by the room's `MaxCameraBitrate` once published. A simulcast track is written through its
layers only; `track.WriteSample` refuses it. Screen shares are never simulcast.

A video published without simulcast is a single stream: subscribers whose connection cannot carry it
get it paused instead of in a lower quality. Choose the size and bitrate with that in mind, within
`room.Limits()` (`MaxCameraBitrate`, `MaxScreenBitrate`, `MaxResolution`). In a room whose
`MaxResolution` is `"audio"`, `Publish` refuses video at once with `CodeForbidden`.

## Limits

The room stays connected when the server refuses something for a limit; `OnEvent` gets
`LimitExceeded` with the server's name for the limit (`publish_tracks`, `subscribe_tracks`, and
`video_resolution` or `video_bitrate` when a published video is larger or faster than the room's class
allows and is not forwarded in full). `RateLimited` means a request was dropped because the program
sent too many.

## Messages

Set `Options.Messages` and `OnMessage`, then:

```go
_, err := room.SendMessage(ctx, `{"text":"Hello","segment":"1","final":true}`, &rtc.MessageOptions{Topic: "transcript"})
```

A payload is text of at most 4096 bytes. Messages are not stored: whoever is not connected at that
moment does not get them.

## Moderated video

A program that shows, records or forwards video asks `Publication.Concealed()` for every frame and
leaves the picture out while it is true. With the action `blur` the media keeps arriving, because
viewers blur it on their screens; a recording has no such screen.

`TrackModerationChanged` with `ModerationOff` says that a change of the project's moderation
settings no longer moderates the track; `Concealed()` is then false.

When the account's moderation is paused (`reason` `quota`: a Free account has used the billing
period's free moderation; `review`: its sign-up is being reviewed), `ModerationChanged` comes with
`State` `ModerationPaused`, `Reason` and `ResumesAt` (zero when not known), and the track's
`Moderation().State` is `ModerationPaused` with `Publication.ModerationPause()` set and
`Concealed()` false. No video is analysed: with fail mode `open` it keeps flowing, and what to do
with it (hold it back from public view, show a notice, or let it play) is the program's choice;
with `closed` the server forwards no video that has not been analysed.
`ModerationChanged` with `ModerationResumed` ends the pause; the track is `ModerationClear` again.
Tracks of others that are paused when this program joins are `ModerationPaused` without an event.

## Interruptions

A lost connection comes back by itself (`Reconnecting`, `Reconnected`). Own tracks keep working. If
the server had to start a new session (`Reconnected.Resumed` is false), subscribed tracks end and
`TrackSubscribed` comes again with new ones. `Disconnected` is always the last event.

`MediaConnectionChanged` says when the media connection (WebRTC) is connected and when it is lost.
The room stays connected meanwhile and tries to bring the media back; if it is not connected 20
seconds after an answer (or after it was lost), the room joins as a new session. If session after
session joins but media never gets through (more than `ReconnectPolicy.MaxAttempts` in a row, for
example a network that blocks UDP without a TURN server), the waits grow and the room ends with
`ReasonReconnectFailed`.

When the server removed the participant, `Disconnected.Err` is an `*rtc.Error` whose `Reason` says
why: `kicked`, `banned` or `moderation`, `room_closed`, `replaced`, `account_suspended`, or
`free_allowance_exhausted` (a Free account has used up its allowance), or `spending_limit` (a Pro or
Business account stayed at its spending limit). Once the server has said so, a close that would
otherwise be retried (the connection dropping before the close frame) ends the room the same way.

## Mute

`room.SetMuted(track, true)` mutes an own track: nothing written to it is sent. When the server mutes
it (the REST API, for example a host), `Publication.MutedByServer()` is true and only the server can
lift it: `SetMuted(track, false)` fails with `CodeForbidden` and changes nothing. The program's own
mute is kept apart (`Publication.MutedByPublisher()`): muting works while the server mutes the
track, and the track then stays muted when the server lifts its mute. `Muted()` is true while either
holds. A new session (`Reconnected.Resumed` false) does not turn the server's mute into the
program's.

## Network

The program opens outgoing connections only: HTTPS to `*.purpleume.com`, and UDP for the media. Where
UDP is blocked, media goes through TURN; `Options.RelayOnly` forces that. `Options.ConfigureWebRTC`
gives access to the settings of [pion](https://github.com/pion/webrtc), for example to choose the
range of UDP ports.

## License

Apache-2.0, see `LICENSE`. Third-party modules (pion, coder/websocket) have licenses of their own.
