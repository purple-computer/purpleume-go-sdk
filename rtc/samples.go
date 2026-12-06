package rtc

import (
	"context"
	"errors"
	"io"
	"slices"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
)

const (
	// How long a missing packet is waited for. Audio is played at once, and
	// one lost packet can be concealed; a video frame is worth a retransmission.
	audioReorderWait = 60 * time.Millisecond
	videoReorderWait = 200 * time.Millisecond
	// This many packets in a row from before the expected one are not late:
	// the numbering has jumped.
	maxLatePackets = 200
	// The most payload one video frame may bring. A 4K keyframe is well under
	// it; a sender that never ends a frame (no marker, the same timestamp)
	// cannot make a reader hold more than this.
	maxFrameBytes = 8 << 20
)

// Sample is one Opus packet or one complete video frame. H.264 is an access
// unit in Annex B format (with start codes), VP8 a frame as in IVF or WebM.
type Sample struct {
	Data []byte
	// Duration is how long the sample lasts. For video it is an estimate: the
	// time since the frame before.
	Duration time.Duration
	// Timestamp is the RTP timestamp, in units of Codec.ClockRate. It wraps
	// around; see also RemoteTrack.CaptureTime.
	Timestamp uint32
	// Lost is how many packets are missing before this sample. A video decoder
	// needs a keyframe then (RemoteTrack.RequestKeyframe).
	Lost int
	// Keyframe: the frame can be decoded on its own. Always true for audio.
	Keyframe bool
}

// ReadSample returns the next Opus packet or video frame, in order and as soon
// as it is complete. Frames with missing packets are left out after a short
// wait. It returns io.EOF like ReadRTP.
func (t *RemoteTrack) ReadSample(ctx context.Context) (*Sample, error) {
	if t.order.wait == 0 {
		t.order.wait = videoReorderWait
		if t.pub.kind == KindAudio {
			t.order.wait = audioReorderWait
		}
	}
	for {
		p, lost, due := t.order.pop(time.Now(), t.drained)
		if p != nil {
			if s := t.assemble(p, lost); s != nil {
				return s, nil
			}
			continue
		}
		if t.drained {
			return nil, io.EOF
		}
		p, err := t.readUntil(ctx, due)
		switch {
		case errors.Is(err, io.EOF):
			t.drained = true
		case err != nil:
			return nil, err
		case p != nil:
			t.order.push(p, time.Now())
		}
	}
}

// readUntil is ReadRTP that returns nothing once due (if any) has come.
func (t *RemoteTrack) readUntil(ctx context.Context, due time.Time) (*rtp.Packet, error) {
	if due.IsZero() {
		return t.ReadRTP(ctx)
	}
	dctx, cancel := context.WithDeadline(ctx, due)
	defer cancel()
	p, err := t.ReadRTP(dctx)
	if err != nil && !errors.Is(err, io.EOF) && ctx.Err() == nil {
		return nil, nil
	}
	return p, err
}

// assemble takes the packets in order and returns a sample when p completes one.
func (t *RemoteTrack) assemble(p *rtp.Packet, lost int) *Sample {
	t.lost += lost
	if len(p.Payload) == 0 { // padding of the bandwidth estimation
		return nil
	}
	codec := t.Codec()
	if codec == CodecOpus {
		s := &Sample{Data: p.Payload, Duration: OpusDuration(p.Payload), Timestamp: p.Timestamp, Lost: t.lost, Keyframe: true}
		t.lost = 0
		return s
	}
	f := &t.frame
	if p.Timestamp != f.timestamp {
		f.open, f.skipping = false, false
	} else if f.skipping || (f.open && lost > 0) {
		f.open, f.skipping = false, true
		t.lost++ // of no use without the rest of its frame
		return nil
	}
	var (
		data []byte
		err  error
		head bool
	)
	if codec == CodecVP8 {
		var d codecs.VP8Packet
		data, err = d.Unmarshal(p.Payload)
		head = err == nil && d.S == 1 && d.PID == 0
	} else {
		head = f.h264.IsPartitionHead(p.Payload)
		if !f.open {
			f.h264 = codecs.H264Packet{} // no fragments of a frame before
		}
		data, err = f.h264.Unmarshal(p.Payload)
	}
	if !f.open {
		f.timestamp, f.data, f.size = p.Timestamp, nil, 0
		f.open, f.skipping = head, !head
	}
	// Counted before depacketizing: an H.264 fragment that never ends is
	// held inside f.h264, not in f.data.
	if f.size += len(p.Payload); f.open && f.size > maxFrameBytes {
		// Dropped as if lost: Lost of the next sample says a keyframe is needed.
		f.open, f.skipping, f.data, f.h264 = false, true, nil, codecs.H264Packet{}
		t.lost++
		return nil
	}
	if err != nil {
		f.open, f.skipping = false, true
	}
	if !f.open {
		t.lost++
		return nil
	}
	f.data = append(f.data, data...)
	if !p.Marker {
		return nil
	}
	f.open = false
	if len(f.data) == 0 {
		return nil
	}
	s := &Sample{Data: f.data, Timestamp: f.timestamp, Lost: t.lost, Keyframe: isKeyframe(codec, f.data, t.lost > 0)}
	if f.emitted {
		s.Duration = time.Duration(f.timestamp-f.last) * time.Second / time.Duration(codec.ClockRate())
	}
	f.last, f.emitted, f.data, t.lost = f.timestamp, true, nil, 0
	return s
}

// videoFrame is a frame in the making.
type videoFrame struct {
	open      bool // the beginning is there and nothing is missing so far
	skipping  bool // the beginning is missing
	timestamp uint32
	data      []byte
	size      int // payload bytes of this frame so far
	h264      codecs.H264Packet
	emitted   bool
	last      uint32
}

// isKeyframe: after a loss, an H.264 frame must have brought its parameter
// sets along to count.
func isKeyframe(c Codec, data []byte, lost bool) bool {
	if c == CodecVP8 {
		return len(data) > 0 && data[0]&1 == 0
	}
	idr, sps := false, false
	for i := 0; i+3 < len(data); i++ {
		if data[i] == 0 && data[i+1] == 0 && data[i+2] == 1 {
			switch data[i+3] & 0x1f {
			case 5:
				idr = true
			case 7:
				sps = true
			}
			i += 3
		}
	}
	return idr && (sps || !lost)
}

// OpusDuration is how much audio an Opus packet holds (RFC 6716, section 3.1),
// zero if it is not a valid packet.
func OpusDuration(b []byte) time.Duration {
	if len(b) == 0 {
		return 0
	}
	var frame time.Duration
	switch config := b[0] >> 3; {
	case config < 12: // SILK
		frame = []time.Duration{10, 20, 40, 60}[config&3] * time.Millisecond
	case config < 16: // hybrid
		frame = []time.Duration{10, 20}[config&1] * time.Millisecond
	default: // CELT
		frame = 2500 * time.Microsecond << (config & 3)
	}
	switch b[0] & 3 {
	case 0:
		return frame
	case 1, 2:
		return 2 * frame
	}
	if len(b) < 2 {
		return 0
	}
	return time.Duration(b[1]&0x3f) * frame
}

// orderer puts packets back in order. Packets from before the last one it gave
// out are dropped: the server repeats old ones to measure the bandwidth.
type orderer struct {
	wait    time.Duration
	started bool
	next    uint16
	held    []heldPacket // from next on, sorted
	late    int
}

type heldPacket struct {
	p  *rtp.Packet
	at time.Time
}

func (o *orderer) push(p *rtp.Packet, now time.Time) {
	if !o.started {
		o.started, o.next = true, p.SequenceNumber
	}
	off := func(q *rtp.Packet) int { return int(int16(q.SequenceNumber - o.next)) }
	d := off(p)
	if d < 0 {
		if o.late++; o.late < maxLatePackets {
			return
		}
		o.held, o.next, d = nil, p.SequenceNumber, 0
	}
	o.late = 0
	i, dup := slices.BinarySearchFunc(o.held, d, func(h heldPacket, d int) int { return off(h.p) - d })
	if !dup {
		o.held = slices.Insert(o.held, i, heldPacket{p, now})
	}
}

// pop returns the next packet and how many are missing before it, or when it
// is time to stop waiting for a missing one.
func (o *orderer) pop(now time.Time, flush bool) (p *rtp.Packet, lost int, due time.Time) {
	if len(o.held) == 0 {
		return nil, 0, time.Time{}
	}
	h := o.held[0]
	if h.p.SequenceNumber != o.next && !flush {
		// The first to arrive after the gap is not always the lowest.
		first := h.at
		for _, x := range o.held {
			if x.at.Before(first) {
				first = x.at
			}
		}
		if due = first.Add(o.wait); now.Before(due) {
			return nil, 0, due
		}
	}
	lost = int(h.p.SequenceNumber - o.next)
	o.held = slices.Delete(o.held, 0, 1)
	o.next = h.p.SequenceNumber + 1
	return h.p, lost, time.Time{}
}
