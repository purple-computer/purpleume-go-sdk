package rtc

import (
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/nack"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
)

var (
	videoFeedback = []webrtc.RTCPFeedback{{Type: "goog-remb"}, {Type: "ccm", Parameter: "fir"}}
	opusCodec     = webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2, SDPFmtpLine: "minptime=10;useinbandfec=1"}
	vp8Codec      = webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000, RTCPFeedback: videoFeedback}
	h264Codec     = webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, RTCPFeedback: videoFeedback,
		SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f"}
)

// The header extensions that tell the layers of a simulcast section apart.
const (
	midURI = "urn:ietf:params:rtp-hdrext:sdes:mid"
	ridURI = "urn:ietf:params:rtp-hdrext:sdes:rtp-stream-id"
)

func rtxFor(pt webrtc.PayloadType) webrtc.RTPCodecParameters {
	return webrtc.RTPCodecParameters{PayloadType: pt + 1, RTPCodecCapability: webrtc.RTPCodecCapability{
		MimeType: webrtc.MimeTypeRTX, ClockRate: 90000, SDPFmtpLine: "apt=" + strconv.Itoa(int(pt))}}
}

// codecParameters are exactly the codecs of a room (docs/protocol.md, section
// 7). More would only make the offers longer, which have a size limit.
func codecParameters(c Codec) []webrtc.RTPCodecParameters {
	switch c {
	case CodecOpus:
		return []webrtc.RTPCodecParameters{{RTPCodecCapability: opusCodec, PayloadType: 111}}
	case CodecVP8:
		return []webrtc.RTPCodecParameters{{RTPCodecCapability: vp8Codec, PayloadType: 96}, rtxFor(96)}
	default:
		return []webrtc.RTPCodecParameters{{RTPCodecCapability: h264Codec, PayloadType: 102}, rtxFor(102)}
	}
}

func newWebRTC(o *Options) (*webrtc.API, error) {
	me := &webrtc.MediaEngine{}
	for _, c := range []Codec{CodecOpus, CodecVP8, CodecH264} {
		kind := webrtc.RTPCodecTypeVideo
		if c == CodecOpus {
			kind = webrtc.RTPCodecTypeAudio
		}
		for _, p := range codecParameters(c) {
			if err := me.RegisterCodec(p, kind); err != nil {
				return nil, err
			}
		}
	}
	ir := &interceptor.Registry{}
	// A packet is asked for a few times, then a keyframe makes up for it.
	// Without the bound, retransmissions can use up a poor connection.
	if err := webrtc.ConfigureNackWithOptions(me, ir, []nack.GeneratorOption{nack.GeneratorMaxNacksPerPacket(5)}); err != nil {
		return nil, err
	}
	if err := webrtc.ConfigureRTCPReports(ir); err != nil {
		return nil, err
	}
	if err := webrtc.ConfigureStatsInterceptor(ir); err != nil {
		return nil, err
	}
	if err := webrtc.ConfigureTWCCSender(me, ir); err != nil {
		return nil, err
	}
	for _, uri := range []string{midURI, ridURI} {
		if err := me.RegisterHeaderExtension(webrtc.RTPHeaderExtensionCapability{URI: uri}, webrtc.RTPCodecTypeVideo); err != nil {
			return nil, err
		}
	}
	se := webrtc.SettingEngine{}
	// The track is known as soon as the answer is: do not wait for media.
	se.SetFireOnTrackBeforeFirstRTP(true)
	if o.ConfigureWebRTC != nil {
		o.ConfigureWebRTC(&se)
	}
	return webrtc.NewAPI(webrtc.WithMediaEngine(me), webrtc.WithInterceptorRegistry(ir), webrtc.WithSettingEngine(se)), nil
}

// section is one media section of the PeerConnection. pion can stop a
// transceiver but not turn it off for a while, so to pion a section is always
// in use; in the offer that is sent, an unused one is "inactive". That way a
// section is used again and the offers of a program that stays for days do
// not grow with everybody who comes and goes.
type section struct {
	tr   *webrtc.RTPTransceiver
	kind Kind
	// Sending sections are used again for the same codec and rids only.
	codec Codec
	rids  string
	outs  []*outlet // one per layer of the track

	// What the section carries; used by the room's loop only.
	sub   *subscription
	local *LocalTrack
	run   chan struct{} // LocalTrack.done: which publication of local it is
	// seenIdle: the server has answered the section as inactive, so it may
	// be given something else.
	seenIdle bool

	// The same for the goroutines that read from the network.
	remote atomic.Pointer[RemoteTrack]
	sender atomic.Pointer[LocalTrack] // asked for keyframes
}

// attach makes t's layers the users of the section's outlets.
func (s *section) attach(t *LocalTrack) {
	s.sender.Store(t)
	for i, o := range s.outs {
		o.attach(&t.layers[i].stream)
	}
}

func (s *section) detach() {
	for _, o := range s.outs {
		o.detach()
	}
}

func (s *section) idle() bool { return s.sub == nil && s.local == nil }

// peer is the PeerConnection of one session. Except for what the callbacks
// use (mu), it belongs to the room's loop.
type peer struct {
	pc      *webrtc.PeerConnection
	log     func(msg string, args ...any)
	changed chan struct{} // the ICE or connection state has changed

	mu       sync.Mutex
	sections []*section

	remoteSet  bool
	candidates []webrtc.ICECandidateInit
	offer      *pendingOffer

	// Used by run only: the connection has been connected at least once.
	everConnected bool
}

// close ends the connection. Its tracks can go on elsewhere.
func (p *peer) close() {
	for _, s := range p.sections {
		s.detach()
	}
	_ = p.pc.Close()
}

// pendingOffer is an offer that waits for its answer.
type pendingOffer struct {
	id      int64
	sdp     string
	again   bool // has to be sent again: the connection was lost
	carried []carried
	idle    []*section
}

// carried is what a section was offered with.
type carried struct {
	mid   string
	sub   *subscription
	local *LocalTrack
	run   chan struct{}
}

func iceServers(list []wireICEServer) []webrtc.ICEServer {
	out := make([]webrtc.ICEServer, 0, len(list))
	for _, s := range list {
		srv := webrtc.ICEServer{URLs: s.URLs, Username: s.Username}
		if s.Credential != "" {
			srv.Credential = s.Credential
		}
		out = append(out, srv)
	}
	return out
}

func (r *Room) peerConfig(servers []wireICEServer) webrtc.Configuration {
	c := webrtc.Configuration{ICEServers: iceServers(servers), BundlePolicy: webrtc.BundlePolicyMaxBundle, RTCPMuxPolicy: webrtc.RTCPMuxPolicyRequire}
	if r.opts.RelayOnly {
		c.ICETransportPolicy = webrtc.ICETransportPolicyRelay
	}
	return c
}

func (r *Room) newPeer(servers []wireICEServer) (*peer, error) {
	pc, err := r.api.NewPeerConnection(r.peerConfig(servers))
	if err != nil {
		return nil, wrapErr(CodeInternal, "could not create a PeerConnection", err)
	}
	p := &peer{pc: pc, changed: make(chan struct{}, 1), log: func(m string, a ...any) { r.log.Debug(m, a...) }}
	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c != nil {
			r.sendCandidate(p, c.ToJSON())
		}
	})
	pc.OnICEConnectionStateChange(func(s webrtc.ICEConnectionState) {
		r.log.Debug("ICE " + s.String())
		signal(p.changed)
	})
	pc.OnConnectionStateChange(func(webrtc.PeerConnectionState) { signal(p.changed) })
	pc.OnTrack(p.onTrack)
	return p, nil
}

// onTrack reads the media of a section. It is called again for the same
// section after that was inactive.
func (p *peer) onTrack(remote *webrtc.TrackRemote, receiver *webrtc.RTPReceiver) {
	var sec *section
	p.mu.Lock()
	for _, s := range p.sections {
		if s.tr.Receiver() == receiver {
			sec = s
		}
	}
	p.mu.Unlock()
	if sec == nil {
		return
	}
	go func() {
		for {
			pkts, _, err := receiver.ReadRTCP()
			if err != nil {
				return
			}
			for _, pkt := range pkts {
				if sr, ok := pkt.(*rtcp.SenderReport); ok {
					if t := sec.remote.Load(); t != nil {
						t.setReport(sr)
					}
				}
			}
		}
	}()
	go func() {
		for {
			pkt, _, err := remote.ReadRTP()
			if err != nil {
				return
			}
			t := sec.remote.Load()
			if t == nil {
				continue
			}
			if m := t.media.Load(); m == nil || m.ssrc != uint32(remote.SSRC()) {
				codec := codecOf(remote.Codec().MimeType)
				if codec == "" {
					continue
				}
				t.media.Store(&mediaSource{codec: codec, ssrc: uint32(remote.SSRC()), pc: p.pc})
			}
			t.deliver(pkt)
		}
	}()
}

// bindSub gives sub a section to arrive on.
func (p *peer) bindSub(sub *subscription) error {
	for _, s := range p.sections {
		if s.codec == "" && s.kind == sub.pub.kind && s.idle() && s.seenIdle {
			s.sub, s.seenIdle = sub, false
			s.remote.Store(sub.track)
			return nil
		}
	}
	kind := webrtc.RTPCodecTypeAudio
	if sub.pub.kind == KindVideo {
		kind = webrtc.RTPCodecTypeVideo
	}
	tr, err := p.pc.AddTransceiverFromKind(kind, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
	if err != nil {
		return err
	}
	s := &section{tr: tr, kind: sub.pub.kind, sub: sub}
	s.remote.Store(sub.track)
	p.add(s)
	return nil
}

// bindLocal gives t a section to be sent on.
func (p *peer) bindLocal(t *LocalTrack, run chan struct{}) error {
	rids := t.rids()
	for _, s := range p.sections {
		if s.codec == t.codec && s.rids == rids && s.idle() && s.seenIdle {
			s.local, s.run, s.seenIdle = t, run, false
			s.attach(t)
			return nil
		}
	}
	capability := codecParameters(t.codec)[0].RTPCodecCapability
	id := string(t.kind) + strconv.Itoa(len(p.sections))
	outs := make([]*outlet, len(t.layers))
	for i, l := range t.layers {
		var opts []func(*webrtc.TrackLocalStaticRTP)
		if l.rid != "" {
			opts = append(opts, webrtc.WithRTPStreamID(l.rid))
		}
		static, err := webrtc.NewTrackLocalStaticRTP(capability, id, "purpleume", opts...)
		if err != nil {
			return err
		}
		outs[i] = &outlet{static: static, rid: l.rid}
	}
	tr, err := p.pc.AddTransceiverFromTrack(outs[0].static, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
	if err != nil {
		return err
	}
	for _, o := range outs[1:] {
		if err := tr.Sender().AddEncoding(o.static); err != nil {
			return err
		}
	}
	codecs := codecParameters(t.codec)
	if rids != "" {
		// Without RTX: pion copies the header extensions of a packet into its
		// retransmission, so the RTX of a layer would carry the layer's rid
		// instead of a repaired-rid, and the server's pion would take the
		// RTX for the layer. The server answers simulcast without RTX anyway.
		codecs = codecs[:1]
	}
	if err := tr.SetCodecPreferences(codecs); err != nil {
		return err
	}
	s := &section{tr: tr, kind: t.kind, codec: t.codec, rids: rids, outs: outs, local: t, run: run}
	s.attach(t)
	p.add(s)
	sender := tr.Sender()
	for _, o := range outs {
		read := func() ([]rtcp.Packet, error) { pkts, _, err := sender.ReadRTCP(); return pkts, err }
		if rid := o.rid; rid != "" {
			read = func() ([]rtcp.Packet, error) { pkts, _, err := sender.ReadSimulcastRTCP(rid); return pkts, err }
		}
		go s.readRTCP(o.rid, read)
	}
	return nil
}

// readRTCP reads what receivers say about one layer. Reading also drives the
// interceptors (retransmission).
func (s *section) readRTCP(rid string, read func() ([]rtcp.Packet, error)) {
	for {
		pkts, err := read()
		if err != nil {
			return
		}
		for _, pkt := range pkts {
			switch pkt.(type) {
			case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
				if t := s.sender.Load(); t != nil {
					t.keyframe(rid)
				}
			}
		}
	}
}

// identifyLayers gives the outlets of simulcast sections the header extension
// ids the answer has settled.
func (p *peer) identifyLayers() {
	for _, s := range p.sections {
		if s.rids == "" {
			continue
		}
		var midID, ridID uint8
		for _, ext := range s.tr.Sender().GetParameters().HeaderExtensions {
			switch ext.URI {
			case midURI:
				midID = uint8(ext.ID)
			case ridURI:
				ridID = uint8(ext.ID)
			}
		}
		for _, o := range s.outs {
			o.identify(s.tr.Mid(), midID, ridID)
		}
	}
}

func (p *peer) add(s *section) {
	p.mu.Lock()
	p.sections = append(p.sections, s)
	p.mu.Unlock()
}

// release frees a section. It can be used again once the server has answered
// it as inactive.
func (p *peer) release(s *section) {
	if s.local != nil {
		s.detach()
	}
	s.sub, s.local, s.run, s.seenIdle = nil, nil, nil, false
	s.remote.Store(nil)
	s.sender.Store(nil)
}

// createOffer makes an offer of what the sections carry now and makes it the
// local description. The caller sends it.
func (p *peer) createOffer(iceRestart bool) (*pendingOffer, error) {
	// Without an answer so far there is nothing to restart.
	iceRestart = iceRestart && p.remoteSet
	offer, err := p.pc.CreateOffer(&webrtc.OfferOptions{ICERestart: iceRestart})
	if err != nil {
		return nil, err
	}
	if err := p.pc.SetLocalDescription(offer); err != nil {
		return nil, err
	}
	o := &pendingOffer{}
	inactive := map[string]bool{}
	for _, s := range p.sections {
		if s.idle() {
			o.idle = append(o.idle, s)
			inactive[s.tr.Mid()] = true
		} else {
			o.carried = append(o.carried, carried{s.tr.Mid(), s.sub, s.local, s.run})
		}
	}
	o.sdp = markInactive(offer.SDP, inactive)
	return o, nil
}

// answer applies the answer to the pending offer.
func (p *peer) answer(sdp string) error {
	if err := p.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: sdp}); err != nil {
		return err
	}
	for _, s := range p.offer.idle {
		if s.idle() {
			s.seenIdle = true
		}
	}
	p.offer = nil
	p.identifyLayers()
	p.remoteReady()
	return nil
}

func (p *peer) remoteReady() {
	p.remoteSet = true
	held := p.candidates
	p.candidates = nil
	for _, c := range held {
		p.addCandidate(c)
	}
}

// addCandidate takes a candidate of the server. While an offer is out, it may
// belong to the answer.
func (p *peer) addCandidate(c webrtc.ICECandidateInit) {
	if !p.remoteSet || p.offer != nil {
		p.candidates = append(p.candidates, c)
		return
	}
	if err := p.pc.AddICECandidate(c); err != nil {
		p.log("a candidate of the server was not usable", "err", err)
	}
}

// markInactive rewrites the direction of the given sections.
func markInactive(sdp string, mids map[string]bool) string {
	if len(mids) == 0 {
		return sdp
	}
	sections := strings.Split(sdp, "\r\nm=")
	for i := 1; i < len(sections); i++ {
		lines := strings.Split(sections[i], "\r\n")
		hit := false
		for _, l := range lines {
			if mid, ok := strings.CutPrefix(l, "a=mid:"); ok && mids[mid] {
				hit = true
			}
		}
		if !hit {
			continue
		}
		for j, l := range lines {
			if l == "a=sendonly" || l == "a=recvonly" || l == "a=sendrecv" {
				lines[j] = "a=inactive"
			}
		}
		sections[i] = strings.Join(lines, "\r\n")
	}
	return strings.Join(sections, "\r\nm=")
}
