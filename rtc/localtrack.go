package rtc

import (
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
)

const (
	// The largest payload of a packet (docs/protocol.md, section 7).
	maxPayload = 1200
	// A pause longer than this between samples shows in the timestamps, so
	// that receivers do not take what follows for late.
	gapThreshold = 100 * time.Millisecond
)

// LocalTrackOptions describe a track to publish.
type LocalTrackOptions struct {
	// Source is what others see the track as. Default: SourceMicrophone for
	// Opus, SourceCamera for video.
	Source Source
	// Codec of the samples. Required.
	Codec Codec
	// OnKeyframeRequest is called when a receiver needs a keyframe of a video
	// track, for example because somebody has just subscribed. Have the encoder
	// make one; until then those receivers see nothing. Must not block. For a
	// simulcast track, see SimulcastOptions.OnKeyframeRequest.
	OnKeyframeRequest func()
	// Simulcast sends a camera track in up to three layers of the same
	// picture, so that each receiver gets the size it can use
	// (docs/protocol.md, section 4.10). The SDK decides the layers from the
	// size of the picture; the program encodes each of them and writes it to
	// LocalTrack.Layers. Camera only, VP8 or H.264.
	Simulcast *SimulcastOptions
}

// SimulcastOptions describe the layers of a simulcast track.
type SimulcastOptions struct {
	// Width and Height of the full picture in pixels. They decide the number
	// of layers: a shorter side under 270 gives one (no simulcast), under 540
	// two, otherwise three. Zero means unknown: three layers whose size is
	// not announced.
	Width, Height int
	// MaxBitrate is the budget of all layers together in bits per second; it
	// is split among them as LocalLayer.MaxBitrate says. Zero: the SDKs'
	// default for the size (1 500 000 when the size is unknown). Never more
	// than the room's Limits.MaxCameraBitrate once published.
	MaxBitrate int
	// OnKeyframeRequest is called with the rid of the layer a receiver needs
	// a keyframe of. Without it, LocalTrackOptions.OnKeyframeRequest is called
	// for every layer. Must not block.
	OnKeyframeRequest func(rid string)
}

// Simulcast rids, lowest resolution first (docs/protocol.md, section 4.10).
const (
	RIDQuarter = "q"
	RIDHalf    = "h"
	RIDFull    = "f"
)

// LocalTrack is a track of this program. Create it once, publish it with
// Room.Publish and write encoded media to it. It keeps working when the room
// reconnects; what is written meanwhile is not sent. Safe for concurrent use.
type LocalTrack struct {
	source     Source
	codec      Codec
	kind       Kind
	onKeyframe func()
	onLayerKey func(rid string)
	layers     []*LocalLayer // one without a rid unless simulcast
	budget     int           // SimulcastOptions.MaxBitrate or the default
	roomCap    atomic.Int64  // Limits.MaxCameraBitrate of the room, 0: none
	silent     atomic.Bool   // muted
	inUse      atomic.Bool   // published, or about to be

	// guarded by the room's mu
	pub         *Publication
	muted       bool
	serverMuted bool
	done        chan struct{} // closed when the publication is settled
	err         error
}

// LocalLayer is one encoding of a track: the only one of an ordinary track,
// or one simulcast layer. Write the frames of that encoding to it.
type LocalLayer struct {
	track         *LocalTrack
	rid           string
	width, height int
	scale         int
	stream        stream
}

// NewLocalTrack creates a track.
func NewLocalTrack(o LocalTrackOptions) (*LocalTrack, error) {
	t := &LocalTrack{source: o.Source, codec: o.Codec, kind: KindVideo, onKeyframe: o.OnKeyframeRequest}
	switch o.Codec {
	case CodecOpus:
		t.kind = KindAudio
	case CodecVP8, CodecH264:
	default:
		return nil, errf(CodeInvalidRequest, "unknown codec %q", o.Codec)
	}
	if t.source == "" {
		t.source = SourceCamera
		if t.kind == KindAudio {
			t.source = SourceMicrophone
		}
	}
	if t.source != SourceScreen && (t.kind == KindAudio) != (t.source == SourceMicrophone) {
		return nil, errf(CodeInvalidRequest, "%s cannot be the source of %s", t.source, t.kind)
	}
	plan := []layerPlan{{scale: 1}}
	if s := o.Simulcast; s != nil {
		switch {
		case t.source != SourceCamera:
			return nil, errf(CodeInvalidRequest, "only a camera track can be simulcast")
		case s.Width < 0 || s.Height < 0 || s.MaxBitrate < 0:
			return nil, errf(CodeInvalidRequest, "the simulcast size and bitrate cannot be negative")
		}
		plan = simulcastPlan(s.Width, s.Height)
		t.budget = s.MaxBitrate
		if t.budget == 0 {
			t.budget = defaultBitrate(s.Width, s.Height)
		}
		t.onLayerKey = s.OnKeyframeRequest
	}
	for _, p := range plan {
		l := &LocalLayer{track: t, rid: p.rid, width: p.width, height: p.height, scale: p.scale}
		l.stream.init(t.codec, &t.silent)
		t.layers = append(t.layers, l)
	}
	return t, nil
}

// layerPlan is what a layer will be.
type layerPlan struct {
	rid           string
	width, height int
	scale         int
}

// simulcastPlan decides the layers of a picture of w x h (0: unknown).
func simulcastPlan(w, h int) []layerPlan {
	rids, scales := []string{RIDQuarter, RIDHalf, RIDFull}, []int{4, 2, 1}
	if w > 0 && h > 0 {
		switch s := min(w, h); {
		case s < 270:
			return []layerPlan{{scale: 1}}
		case s < 540:
			rids, scales = rids[1:], scales[1:]
		}
	} else {
		w, h = 0, 0
	}
	plan := make([]layerPlan, len(rids))
	for i, rid := range rids {
		plan[i] = layerPlan{rid: rid, scale: scales[i]}
		if w > 0 {
			plan[i].width, plan[i].height = layerSide(w, scales[i]), layerSide(h, scales[i])
		}
	}
	return plan
}

// layerSide is a side divided by scale, rounded down to an even number, at least 2.
func layerSide(n, scale int) int { return max(2, n/scale&^1) }

// defaultBitrate is the SDKs' budget for a picture of w x h (docs/protocol.md, section 4.10).
func defaultBitrate(w, h int) int {
	switch a := w * h; {
	case w <= 0 || h <= 0:
		return 1_500_000
	case a >= 3840*2160:
		return 8_000_000
	case a >= 1920*1080:
		return 2_500_000
	case a >= 1280*720:
		return 1_500_000
	case a >= 640*360:
		return 800_000
	default:
		return 400_000
	}
}

// claim takes the track for one publication.
func (t *LocalTrack) claim() bool { return t.inUse.CompareAndSwap(false, true) }

// settle wakes the Publish that waits for the track. The room's mu must be held.
func (t *LocalTrack) settle() {
	select {
	case <-t.done:
	default:
		close(t.done)
	}
}

// Kind is the kind of media.
func (t *LocalTrack) Kind() Kind { return t.kind }

// Source says what others see the track as.
func (t *LocalTrack) Source() Source { return t.source }

// Codec is the codec of the samples.
func (t *LocalTrack) Codec() Codec { return t.codec }

// Layers are the encodings to write, lowest resolution first: one without a
// rid unless the track is simulcast. They do not change.
func (t *LocalTrack) Layers() []*LocalLayer { return slices.Clone(t.layers) }

// Simulcast reports whether the track is sent in more than one layer.
func (t *LocalTrack) Simulcast() bool { return len(t.layers) > 1 }

// rids names the rids of the layers; a section is used again for the same ones only.
func (t *LocalTrack) rids() string {
	var b strings.Builder
	for _, l := range t.layers {
		b.WriteString(l.rid)
	}
	return b.String()
}

// keyframe asks the program for a keyframe of the layer rid.
func (t *LocalTrack) keyframe(rid string) {
	if t.onLayerKey != nil {
		t.onLayerKey(rid)
	} else if t.onKeyframe != nil {
		t.onKeyframe()
	}
}

// WriteSample sends one Opus packet or one complete video frame (H.264: an
// access unit in Annex B format). duration is the time until the next one.
// Samples leave at once: write them at the pace they are to be played, or use
// a Pacer. After a pause simply go on. A simulcast track is written to
// through its Layers.
//
// Nothing is sent while the track is muted, not published or the room is
// reconnecting; that is not an error.
func (t *LocalTrack) WriteSample(data []byte, duration time.Duration) error {
	if t.Simulcast() {
		return errf(CodeInvalidRequest, "write the samples of a simulcast track to its layers")
	}
	return t.layers[0].stream.writeSample(data, duration)
}

// WriteRTP sends a packet made elsewhere, for example one received from
// another track of the same codec. SSRC and payload type are filled in; the
// payload must not be longer than 1200 bytes. Do not mix it with WriteSample.
// A simulcast track is written to through its Layers.
func (t *LocalTrack) WriteRTP(p *rtp.Packet) error {
	if t.Simulcast() {
		return errf(CodeInvalidRequest, "write the packets of a simulcast track to its layers")
	}
	return t.layers[0].stream.writeRTP(p)
}

// RID is the rid of the layer: "q", "h" or "f", or empty for the only
// encoding of a track that is not simulcast.
func (l *LocalLayer) RID() string { return l.rid }

// Width is the intended width of the layer's frames in pixels, 0 if unknown.
func (l *LocalLayer) Width() int { return l.width }

// Height is the intended height of the layer's frames in pixels, 0 if unknown.
func (l *LocalLayer) Height() int { return l.height }

// ScaleDown is what the full picture is divided by for this layer: 4, 2 or 1.
func (l *LocalLayer) ScaleDown() int { return l.scale }

// MaxBitrate is the bitrate in bits per second the layer's encoder should
// keep under: the budget of the track split 1:3:11 among three layers and
// 1:3 between two, so that the parts add up to the budget. Zero for a track
// that is not simulcast. Once published, the budget is capped by the room's
// Limits.MaxCameraBitrate.
func (l *LocalLayer) MaxBitrate() int {
	t := l.track
	if t.budget == 0 {
		return 0
	}
	total := t.budget
	if c := int(t.roomCap.Load()); c > 0 && c < total {
		total = c
	}
	parts := map[int][]int{1: {total}, 2: {total / 4}, 3: {total / 15, 3 * total / 15}}[len(t.layers)]
	i := slices.Index(t.layers, l)
	if i < len(parts) {
		return parts[i]
	}
	for _, p := range parts {
		total -= p
	}
	return total
}

// WriteSample sends one complete frame of this layer, as LocalTrack.WriteSample.
func (l *LocalLayer) WriteSample(data []byte, duration time.Duration) error {
	return l.stream.writeSample(data, duration)
}

// WriteRTP sends a packet of this layer made elsewhere, as LocalTrack.WriteRTP.
func (l *LocalLayer) WriteRTP(p *rtp.Packet) error { return l.stream.writeRTP(p) }

// stream turns the samples of one encoding into packets.
type stream struct {
	codec  Codec
	audio  bool
	silent *atomic.Bool           // the track's
	out    atomic.Pointer[outlet] // where packets go now, if anywhere

	mu        sync.Mutex
	packetize rtp.Packetizer
	elapsed   time.Duration // total duration written
	units     int64         // the same in timestamp units
	nextAt    time.Time     // when the next sample is due if there is no pause
}

func (s *stream) init(c Codec, silent *atomic.Bool) {
	s.codec, s.silent = c, silent
	var payloader rtp.Payloader
	switch c {
	case CodecOpus:
		s.audio, payloader = true, &codecs.OpusPayloader{}
	case CodecVP8:
		payloader = &codecs.VP8Payloader{EnablePictureID: true}
	default:
		payloader = &codecs.H264Payloader{}
	}
	// The packetizer's MTU includes the 12 bytes of the RTP header.
	s.packetize = rtp.NewPacketizer(maxPayload+12, 0, 0, payloader, rtp.NewRandomSequencer(), c.ClockRate())
}

func (s *stream) writeSample(data []byte, duration time.Duration) error {
	if len(data) == 0 || duration <= 0 {
		return errf(CodeInvalidRequest, "a sample needs data and a duration")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rate := int64(s.codec.ClockRate())
	now := time.Now()
	start := s.nextAt.IsZero()
	if !start {
		if gap := now.Sub(s.nextAt); gap > gapThreshold {
			s.packetize.SkipSamples(uint32(gap.Microseconds() * rate / 1e6))
			s.nextAt = now
			start = true
		}
	} else {
		s.nextAt = now
	}
	s.nextAt = s.nextAt.Add(duration)
	// Rounded over the whole, so that 1/30 s frames do not drift.
	s.elapsed += duration
	total := s.elapsed.Microseconds() * rate / 1e6
	n := uint32(total - s.units)
	s.units = total
	if s.silent.Load() {
		s.packetize.SkipSamples(n)
		return nil
	}
	for _, p := range s.packetize.Packetize(data, n) {
		if s.audio {
			p.Marker = start // the first packet after silence
		}
		if err := s.send(p); err != nil {
			return err
		}
	}
	return nil
}

func (s *stream) writeRTP(p *rtp.Packet) error {
	if len(p.Payload) > maxPayload {
		return errf(CodeInvalidRequest, "the payload is longer than %d bytes", maxPayload)
	}
	// Extension ids are negotiated per connection; others' mean nothing here.
	q := rtp.Packet{Header: p.Header, Payload: p.Payload}
	q.Extension, q.Extensions, q.ExtensionProfile = false, nil, 0
	if s.silent.Load() {
		return nil
	}
	return s.send(&q)
}

func (s *stream) send(p *rtp.Packet) error {
	o := s.out.Load()
	if o == nil {
		return nil
	}
	if err := o.write(p, s); err != nil && !errors.Is(err, io.ErrClosedPipe) {
		return wrapErr(CodeConnectionFailed, "the packet could not be sent", err)
	}
	return nil
}

// outlet is the sending end of a media section. One track after the other can
// use it. To the receiver they are one stream, so the sequence numbers have to
// go on; otherwise encryption breaks.
type outlet struct {
	static *webrtc.TrackLocalStaticRTP
	rid    string // of the simulcast layer, if it is one

	mu      sync.Mutex
	user    *stream
	started bool
	offset  uint16 // added to the sequence numbers of user
	next    uint16
	joining bool // user has not sent anything yet
	// The header extensions that tell the layers of a simulcast section
	// apart, once the answer has said their ids. pion does not add them.
	mid          string
	midID, ridID uint8
}

// identify sets what the packets of a simulcast layer carry.
func (o *outlet) identify(mid string, midID, ridID uint8) {
	o.mu.Lock()
	o.mid, o.midID, o.ridID = mid, midID, ridID
	o.mu.Unlock()
}

func (o *outlet) attach(t *stream) {
	o.mu.Lock()
	o.user, o.joining = t, true
	o.mu.Unlock()
	t.out.Store(o)
}

func (o *outlet) detach() {
	o.mu.Lock()
	t := o.user
	o.user = nil
	o.mu.Unlock()
	if t != nil {
		t.out.CompareAndSwap(o, nil)
	}
}

func (o *outlet) write(p *rtp.Packet, t *stream) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.user != t {
		return nil
	}
	if o.joining {
		o.joining, o.offset = false, 0
		if o.started {
			o.offset = o.next - p.SequenceNumber
		}
	}
	p.SequenceNumber += o.offset
	if o.rid != "" && o.midID != 0 && o.ridID != 0 {
		if err := p.Header.SetExtension(o.midID, []byte(o.mid)); err != nil {
			return err
		}
		if err := p.Header.SetExtension(o.ridID, []byte(o.rid)); err != nil {
			return err
		}
	}
	if n := p.SequenceNumber + 1; !o.started || int16(n-o.next) > 0 {
		o.started, o.next = true, n
	}
	return o.static.WriteRTP(p)
}
