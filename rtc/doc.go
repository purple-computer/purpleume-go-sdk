// Package rtc lets a Go program join a purpleUMe room as a participant: an AI
// voice agent, a recorder, a transcriber, a bridge to another system.
//
// The program receives the encoded audio and video of the others (Opus, VP8,
// H.264), publishes encoded media of its own, and exchanges messages with
// everyone in the room:
//
//	room, err := rtc.Connect(ctx, token, &rtc.Options{
//		Subscribe: rtc.SubscribeAudio,
//		OnEvent: func(room *rtc.Room, ev rtc.Event) {
//			if e, ok := ev.(rtc.TrackSubscribed); ok {
//				go transcribe(e.Participant.Identity(), e.Track)
//			}
//		},
//	})
//	if err != nil {
//		return err
//	}
//	defer room.Close()
//
// Mint the token on the same server with the server SDK
// (github.com/purple-computer/purpleume-go-sdk). To the room, the program is
// an ordinary participant: it is listed, counted and billed like one, and can
// be removed like one.
//
// The package does not encode or decode media. Bring your own Opus or video
// codec when you need PCM or pictures.
package rtc

// Version is the version of this module.
const Version = "0.1.0-beta.2"
