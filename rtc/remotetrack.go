package rtc

import (
	"context"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// Codec is an encoding of media.
type Codec string

// The codecs of a room. All audio is Opus, 48 kHz.
const (
	CodecOpus Codec = "opus"
	CodecVP8  Codec = "vp8"
	CodecH264 Codec = "h264"
)

// ClockRate is the number of RTP timestamp units per second.
func (c Codec) ClockRate() uint32 {
	if c == CodecOpus {
		return 48000
	}
	return 90000
}

func codecOf(mime string) Codec {
	switch {
	case strings.EqualFold(mime, webrtc.MimeTypeOpus):
		return CodecOpus
	case strings.EqualFold(mime, webrtc.MimeTypeVP8):
		return CodecVP8
	case strings.EqualFold(mime, webrtc.MimeTypeH264):
		return CodecH264
	}
	return ""
}

// About a second of 1080p video, or 20 seconds of audio.
const trackBuffer = 1024

// RemoteTrack is the media of a subscribed track. Read it with ReadSample (or
// ReadRTP, not both) from one goroutine. A reader that stops loses media once
// the buffer is full; nobody else is affected.
type RemoteTrack struct {
	pub     *Publication
	packets chan *rtp.Packet
	done    chan struct{}
	once    sync.Once
	dropped atomic.Int64
	media   atomic.Pointer[mediaSource]
	report  atomic.Pointer[senderReport]

	// used by the reader only
	order   orderer
	frame   videoFrame
	lost    int  // packets since the last sample
	drained bool // everything that came in is in order
}

// mediaSource is where the packets of a track come from.
type mediaSource struct {
	codec Codec
	ssrc  uint32
	pc    *webrtc.PeerConnection
}

type senderReport struct {
	at  time.Time
	rtp uint32
}

func newRemoteTrack(pub *Publication) *RemoteTrack {
	return &RemoteTrack{pub: pub, packets: make(chan *rtp.Packet, trackBuffer), done: make(chan struct{})}
}

// Publication is the publication the media belongs to.
func (t *RemoteTrack) Publication() *Publication { return t.pub }

// Kind is the kind of media.
func (t *RemoteTrack) Kind() Kind { return t.pub.kind }

// Codec is the codec of the media. For video it is empty until the first
// packet has arrived; it does not change after that.
func (t *RemoteTrack) Codec() Codec {
	if s := t.media.Load(); s != nil {
		return s.codec
	}
	if t.pub.kind == KindAudio {
		return CodecOpus
	}
	return ""
}

// Dropped is how many packets were lost because nobody read them in time.
func (t *RemoteTrack) Dropped() int64 { return t.dropped.Load() }

// RequestKeyframe asks the publisher for a picture that can be decoded on its
// own. Ask when a decoder starts or has lost its way, not more than about
// once a second: every request costs everybody in the room bandwidth.
func (t *RemoteTrack) RequestKeyframe() error {
	s := t.media.Load()
	if t.pub.kind != KindVideo || s == nil {
		return nil // the first media starts with a keyframe anyway
	}
	return s.pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: s.ssrc}})
}

// ReadRTP returns the next packet as it arrived; retransmissions can be out of
// order. It returns io.EOF when the track has ended: it was unpublished or
// unsubscribed, its publisher left, or the room ended.
func (t *RemoteTrack) ReadRTP(ctx context.Context) (*rtp.Packet, error) {
	select {
	case p := <-t.packets:
		return p, nil
	default:
	}
	select {
	case p := <-t.packets:
		return p, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-t.done:
		select { // what came in before the end
		case p := <-t.packets:
			return p, nil
		default:
			return nil, io.EOF
		}
	}
}

// CaptureTime converts an RTP timestamp of this track to the wall clock of
// its publisher. Use it to line up the audio and video of one participant.
// It reports false until the publisher has said how the two relate, usually
// within the first seconds.
func (t *RemoteTrack) CaptureTime(timestamp uint32) (time.Time, bool) {
	r := t.report.Load()
	if r == nil {
		return time.Time{}, false
	}
	units := int64(int32(timestamp - r.rtp))
	return r.at.Add(time.Duration(units * int64(time.Second) / int64(t.Codec().ClockRate()))), true
}

func (t *RemoteTrack) deliver(p *rtp.Packet) {
	select {
	case <-t.done:
		return
	default:
	}
	select {
	case t.packets <- p:
	default:
		t.dropped.Add(1)
	}
}

func (t *RemoteTrack) setReport(sr *rtcp.SenderReport) {
	if sr.NTPTime != 0 {
		t.report.Store(&senderReport{at: ntpTime(sr.NTPTime), rtp: sr.RTPTime})
	}
}

// ntpTime converts a 64-bit NTP timestamp (seconds since 1900, 32.32 bits).
func ntpTime(v uint64) time.Time {
	const toUnix = 2208988800
	return time.Unix(int64(v>>32)-toUnix, int64((v&0xffffffff)*uint64(time.Second)>>32))
}

func (t *RemoteTrack) end() { t.once.Do(func() { close(t.done) }) }
