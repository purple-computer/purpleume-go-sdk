package rtc

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
)

func testTrack(kind Kind, codec Codec) *RemoteTrack {
	t := newRemoteTrack(&Publication{kind: kind})
	t.media.Store(&mediaSource{codec: codec})
	return t
}

func packet(seq uint16, ts uint32, marker bool, payload ...byte) *rtp.Packet {
	return &rtp.Packet{Header: rtp.Header{Version: 2, SequenceNumber: seq, Timestamp: ts, Marker: marker}, Payload: payload}
}

func readAll(t *testing.T, tr *RemoteTrack) (out []*Sample) {
	t.Helper()
	tr.end()
	for {
		s, err := tr.ReadSample(context.Background())
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
}

func TestAudioOrder(t *testing.T) {
	tr := testTrack(KindAudio, CodecOpus)
	// Around the wrap of the sequence number: swapped, doubled, one lost, an
	// old one sent again, padding.
	for _, seq := range []int{65533, 65535, 65534, 65534, 65536, 65538, 65530, 65539} {
		tr.deliver(packet(uint16(seq), uint32(seq)*960, false, 0xf8, byte(seq)))
	}
	tr.deliver(packet(4, 0, false))
	tr.deliver(packet(5, 65541*960, false, 0xf8, byte(65541%256)))
	got := readAll(t, tr)
	want := []struct {
		seq, lost int
	}{{65533, 0}, {65534, 0}, {65535, 0}, {65536, 0}, {65538, 1}, {65539, 0}, {65541, 0}}
	if len(got) != len(want) {
		t.Fatalf("%d samples", len(got))
	}
	for i, w := range want {
		if got[i].Data[1] != byte(w.seq) || got[i].Lost != w.lost || got[i].Duration != 20*time.Millisecond {
			t.Errorf("%d: %+v, want %+v", i, got[i], w)
		}
	}
}

func TestAudioIsNotHeldBack(t *testing.T) {
	tr := testTrack(KindAudio, CodecOpus)
	ctx := context.Background()
	tr.deliver(packet(1, 0, false, 0xf8, 1))
	start := time.Now()
	if _, err := tr.ReadSample(ctx); err != nil || time.Since(start) > audioReorderWait/2 {
		t.Fatalf("%v after %v", err, time.Since(start))
	}
	tr.deliver(packet(3, 0, false, 0xf8, 3))
	start = time.Now()
	s, err := tr.ReadSample(ctx)
	if err != nil || s.Lost != 1 || time.Since(start) < audioReorderWait/2 || time.Since(start) > 10*audioReorderWait {
		t.Fatalf("%+v %v after %v", s, err, time.Since(start))
	}
	short, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	if _, err := tr.ReadSample(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}

func TestSequenceJump(t *testing.T) {
	var o orderer
	now := time.Now()
	o.push(packet(50000, 0, false, 1), now)
	o.pop(now, false)
	for i := range uint16(maxLatePackets + 10) {
		o.push(packet(30000+i, 0, false, 1), now)
	}
	if p, _, _ := o.pop(now, false); p == nil || p.SequenceNumber < 30000 || p.SequenceNumber > 30000+maxLatePackets {
		t.Fatalf("stuck: %v", p)
	}
}

// Frames survive reordering, repeats and padding; a frame with a missing
// packet is left out and counted.
func TestVideoFrames(t *testing.T) {
	for _, codec := range []Codec{CodecVP8, CodecH264} {
		var payloader rtp.Payloader = &codecs.VP8Payloader{EnablePictureID: true}
		if codec == CodecH264 {
			payloader = &codecs.H264Payloader{}
		}
		pk := rtp.NewPacketizer(1212, 96, 1, payloader, rtp.NewFixedSequencer(65500), 90000)
		var frames [][]byte
		var packets []*rtp.Packet
		lostFrame := map[int]bool{}
		for i := range 60 {
			f := bytes.Repeat([]byte{byte(i + 1)}, 100+i*97)
			if codec == CodecVP8 {
				f[0] = 1
				if i%10 == 0 {
					f[0] = 0x10
				}
			} else if i%10 == 0 {
				f = append([]byte{0, 0, 0, 1, 0x67, 9, 9, 9, 0, 0, 0, 1, 0x68, 9, 9, 0, 0, 0, 1, 0x65}, f...)
			} else {
				f = append([]byte{0, 0, 0, 1, 0x41}, f...)
			}
			frames = append(frames, f)
			ps := pk.Packetize(f, 3000)
			if i%15 == 7 {
				ps = append(ps[:i%len(ps)], ps[i%len(ps)+1:]...)
				lostFrame[i] = true
			}
			packets = append(packets, ps...)
		}
		rng := rand.New(rand.NewPCG(1, 2))
		for i := 0; i+4 < len(packets); i += 4 {
			// The first stays first: nothing is known of what came before.
			rng.Shuffle(4, func(a, b int) { packets[i+1+a], packets[i+1+b] = packets[i+1+b], packets[i+1+a] })
		}
		tr := testTrack(KindVideo, codec)
		for i, p := range packets {
			tr.deliver(p)
			if i > 20 && i%7 == 0 {
				tr.deliver(packets[i-20])
			}
		}
		got := readAll(t, tr)
		if len(got) != len(frames)-len(lostFrame) {
			t.Fatalf("%s: %d frames of %d", codec, len(got), len(frames)-len(lostFrame))
		}
		n := 0
		for i, f := range frames {
			if lostFrame[i] {
				continue
			}
			s := got[n]
			if !bytes.Equal(s.Data, f) || s.Keyframe != (i%10 == 0) || (s.Lost > 0) != lostFrame[i-1] {
				t.Fatalf("%s frame %d: %d bytes, key %v, lost %d", codec, i, len(s.Data), s.Keyframe, s.Lost)
			}
			n++
		}
	}
}

func TestOpusDuration(t *testing.T) {
	for _, c := range []struct {
		b    []byte
		want time.Duration
	}{
		{[]byte{0xf8}, 20 * time.Millisecond},
		{[]byte{0xfb, 3}, 60 * time.Millisecond},
		{[]byte{0x18}, 60 * time.Millisecond},   // SILK
		{[]byte{0x79}, 40 * time.Millisecond},   // hybrid, two frames
		{[]byte{0x80}, 2500 * time.Microsecond}, // CELT
		{nil, 0},
		{[]byte{0xfb}, 0},
	} {
		if got := OpusDuration(c.b); got != c.want {
			t.Errorf("%x: %v, want %v", c.b, got, c.want)
		}
	}
}

// A frame that never ends (the same timestamp, no marker) is given up at
// maxFrameBytes: nothing more of it is kept, and the next frame says Lost.
func TestFrameSizeLimit(t *testing.T) {
	for _, codec := range []Codec{CodecVP8, CodecH264} {
		tr := testTrack(KindVideo, codec)
		chunk := bytes.Repeat([]byte{7}, 1000)
		head := func(start bool) []byte {
			if codec == CodecVP8 {
				if start {
					return append([]byte{0x10}, chunk...) // S=1, PID 0
				}
				return append([]byte{0x00}, chunk...)
			}
			// FU-A of an IDR slice: start bit on the first, no end bit ever.
			if start {
				return append([]byte{0x7c, 0x85}, chunk...)
			}
			return append([]byte{0x7c, 0x05}, chunk...)
		}
		seq := uint16(1)
		n := maxFrameBytes/len(chunk) + 50
		for i := range n {
			tr.assemble(packet(seq, 1000, false, head(i == 0)...), 0)
			seq++
		}
		if f := &tr.frame; f.open || !f.skipping || len(f.data) != 0 {
			t.Fatalf("%s: open %v, skipping %v, %d bytes held", codec, f.open, f.skipping, len(f.data))
		}
		// The next frame comes out and says that something was lost.
		var next []byte
		if codec == CodecVP8 {
			next = []byte{0x10, 0x00, 1, 2, 3}
		} else {
			next = []byte{0x65, 1, 2, 3}
		}
		s := tr.assemble(packet(seq, 4000, true, next...), 0)
		if s == nil || s.Lost == 0 {
			t.Fatalf("%s: next frame %+v", codec, s)
		}
	}
}
