package rtc

import (
	"context"
	"encoding/json"
	"regexp"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
)

// Messages travel on a connection of their own (docs/data.md). Nothing that
// goes wrong or takes long here may reach the call: mu is never held while
// the network is used.

const (
	helloTimeout      = 10 * time.Second
	ackTimeout        = 10 * time.Second
	probeTimeout      = 5 * time.Second
	messageFirstDelay = 500 * time.Millisecond
	messageMaxDelay   = 30 * time.Second
	stableAfter       = 10 * time.Second
	defaultMaxPayload = 4096
	maxRecipients     = 16
	incomingBuffer    = 1024
	outgoingBuffer    = 256
)

var topicShape = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,64}$`)

// openWait is how long a send waits for the connection of a session that is
// being opened for the first time (#234). A variable so tests can shorten it.
var openWait = 10 * time.Second

// MessagesState is the state of the connection for messages.
type MessagesState string

// States of the connection for messages.
const (
	MessagesOff         MessagesState = "off"         // Options.Messages is not set, or the room has ended
	MessagesConnecting  MessagesState = "connecting"  // opening, or trying again
	MessagesOpen        MessagesState = "open"        // sending works
	MessagesUnavailable MessagesState = "unavailable" // the server does not offer messages for this session
)

// Message is a message that somebody in the room sent.
type Message struct {
	Payload string
	Topic   string
	// From is the sender, filled in by the server. It is nil for a message
	// from your own backend (the REST API).
	From   *MessageSender
	SentAt time.Time
}

// MessageSender identifies who sent a message.
type MessageSender struct {
	SID      string `json:"sid"`
	Identity string `json:"identity"`
}

// MessageOptions are the optional parts of a message.
type MessageOptions struct {
	// Topic lets receivers tell kinds of messages apart: 1 to 64 letters,
	// digits or _ . : -
	Topic string
	// To are the identities to send to, at most 16. Empty: everybody else.
	To []string
}

// SentMessage is the server's confirmation.
type SentMessage struct {
	// Recipients is how many participants the message is on its way to. Zero:
	// nobody addressed has messages open.
	Recipients int
}

// SendMessage sends text to the others in the room. It needs Options.Messages
// and returns when the server has accepted the message, which says nothing
// about who has read it. Messages are not stored: whoever is not connected
// does not get them. After an error with CodeTimeout or CodeConnectionFailed
// the message may have been delivered.
//
// Without an open connection for messages it fails with CodeNotConnected,
// with one exception: while the connection is being opened for the first time
// after joining, it waits for it, at most 10 s or until ctx is done.
func (r *Room) SendMessage(ctx context.Context, payload string, opts *MessageOptions) (SentMessage, error) {
	if r.msgs == nil {
		return SentMessage{}, errf(CodeNotConnected, "messages are off; set Options.Messages")
	}
	if opts == nil {
		opts = &MessageOptions{}
	}
	return r.msgs.send(ctx, payload, opts)
}

// MessagesState is the state of the connection for messages.
func (r *Room) MessagesState() MessagesState {
	if r.msgs == nil {
		return MessagesOff
	}
	r.msgs.mu.Lock()
	defer r.msgs.mu.Unlock()
	return r.msgs.state
}

type messages struct {
	room  *Room
	inbox chan Message
	quit  chan struct{}

	mu      sync.Mutex
	state   MessagesState
	session *messageSession
	stopped bool
	// active is closed while the call is connected. New attempts wait for it.
	active chan struct{}
	paused bool
	// changed is closed and replaced whenever state, paused or stopped
	// changes. Sends that wait for the connection to open watch it.
	changed chan struct{}
}

// messageSession is the message connection of one participant session, over
// as many sockets as it takes.
type messageSession struct {
	m        *messages
	url      string
	sid      string
	ctx      context.Context
	cancel   context.CancelFunc
	probe    chan struct{}
	lastSeen atomic.Int64

	// guarded by messages.mu
	ticket     string
	maxPayload int
	canSend    bool
	out        chan []byte // only while a socket is open
	nextID     int64
	pending    map[int64]chan messageReply
	opened     bool // a socket of this session has been open once
}

type messageReply struct {
	sent SentMessage
	err  error
}

type wireDataMessage struct {
	Type           string         `json:"type"`
	ReplyTo        int64          `json:"replyTo"`
	CanSend        *bool          `json:"canSend"`
	PingIntervalMs int64          `json:"pingIntervalMs"`
	Payload        *string        `json:"payload"`
	Topic          string         `json:"topic"`
	From           *MessageSender `json:"from"`
	SentAt         time.Time      `json:"sentAt"`
	Recipients     int            `json:"recipients"`
	Code           string         `json:"code"`
	Message        string         `json:"message"`
	RetryAfter     float64        `json:"retryAfter"`
}

func newMessages(r *Room) *messages {
	m := &messages{
		room: r, state: MessagesOff, inbox: make(chan Message, incomingBuffer),
		quit: make(chan struct{}), active: make(chan struct{}), paused: true,
		changed: make(chan struct{}),
	}
	go func() {
		for {
			select {
			case msg := <-m.inbox:
				if r.opts.OnMessage != nil {
					r.opts.OnMessage(r, msg)
				}
			case <-m.quit:
				return
			}
		}
	}()
	return m
}

// setState must be called with mu held.
func (m *messages) setState(s MessagesState) {
	if m.state != s && !m.stopped {
		m.state = s
		m.room.emit(MessagesStateChanged{s})
		m.wake()
	}
}

// wake tells sends that wait for the connection to look again. mu must be held.
func (m *messages) wake() {
	close(m.changed)
	m.changed = make(chan struct{})
}

// opening: the connection of this session is being opened for the first
// time (right after joined), and the call is there. mu must be held.
func (m *messages) opening() bool {
	s := m.session
	return s != nil && !s.opened && s.out == nil && m.state == MessagesConnecting && !m.stopped && !m.paused
}

// update: the call is (again) connected at signalingURL as participant sid.
func (m *messages) update(signalingURL, sid string, offer *wireData) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped {
		return
	}
	if m.paused {
		m.paused = false
		close(m.active)
	}
	if offer == nil || offer.Ticket == "" {
		m.endSession()
		m.setState(MessagesUnavailable)
		return
	}
	limit := offer.MaxPayloadBytes
	if limit <= 0 {
		limit = defaultMaxPayload
	}
	url := dataURL(signalingURL)
	if s := m.session; s != nil && s.url == url && s.sid == sid && s.ctx.Err() == nil {
		// Resumed: the network has probably changed under the socket.
		s.ticket, s.maxPayload = offer.Ticket, limit
		signal(s.probe)
		return
	}
	m.endSession()
	s := &messageSession{
		m: m, url: url, sid: sid, ticket: offer.Ticket, maxPayload: limit,
		probe: make(chan struct{}, 1), pending: map[int64]chan messageReply{},
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	m.session = s
	m.setState(MessagesConnecting)
	go s.run()
}

// pause: the call is away. An open socket is kept, it may outlive that.
func (m *messages) pause() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.paused {
		m.paused = true
		m.active = make(chan struct{})
		m.wake()
	}
}

func (m *messages) stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped {
		return
	}
	m.endSession()
	m.state, m.stopped = MessagesOff, true
	m.wake()
	close(m.quit)
}

func (m *messages) endSession() {
	if m.session != nil {
		m.session.cancel()
		m.session.detach()
		m.session = nil
	}
}

// detach lets go of the socket and of everybody who waits for it. mu must be held.
func (s *messageSession) detach() {
	s.out = nil
	for id, c := range s.pending {
		delete(s.pending, id)
		c <- messageReply{err: errf(CodeConnectionFailed, "the connection for messages was lost; the message may have been delivered")}
	}
}

func (m *messages) send(ctx context.Context, payload string, o *MessageOptions) (SentMessage, error) {
	switch {
	case payload == "" || !utf8.ValidString(payload):
		return SentMessage{}, errf(CodeInvalidRequest, "the payload must be text and not empty")
	case o.Topic != "" && !topicShape.MatchString(o.Topic):
		return SentMessage{}, errf(CodeInvalidRequest, "a topic has 1 to 64 letters, digits or _ . : -")
	case len(o.To) > maxRecipients:
		return SentMessage{}, errf(CodeInvalidRequest, "at most %d identities can be addressed", maxRecipients)
	}
	msg := map[string]any{"type": "message", "payload": payload}
	if o.Topic != "" {
		msg["topic"] = o.Topic
	}
	if len(o.To) > 0 {
		msg["to"] = o.To
	}
	reply := make(chan messageReply, 1)
	m.mu.Lock()
	// Being opened for the first time in this session (right after joined):
	// wait for it a moment rather than fail. After a break the send fails at
	// once, as before (docs/data.md 6). Nothing was sent yet, so this cannot
	// deliver a message twice.
	if m.opening() {
		wait := time.NewTimer(openWait)
		defer wait.Stop()
		for m.opening() {
			changed := m.changed
			m.mu.Unlock()
			select {
			case <-changed:
			case <-ctx.Done():
				return SentMessage{}, ctx.Err()
			case <-wait.C:
				return SentMessage{}, errf(CodeNotConnected, "messages are not connected")
			}
			m.mu.Lock()
		}
	}
	s := m.session
	var (
		id  int64
		err error
	)
	switch {
	case s != nil && len(payload) > s.maxPayload:
		err = errf(CodeInvalidRequest, "the payload is longer than %d bytes", s.maxPayload)
	case s == nil || s.out == nil:
		err = errf(CodeNotConnected, "messages are not connected")
	case !s.canSend:
		err = errf(CodeForbidden, "the token does not allow sending messages")
	default:
		if id = s.queue(msg); id == 0 {
			err = errf(CodeRateLimited, "too many messages are waiting to be sent")
		} else {
			s.pending[id] = reply
		}
	}
	m.mu.Unlock()
	if err != nil {
		return SentMessage{}, err
	}

	timeout := time.NewTimer(ackTimeout)
	defer timeout.Stop()
	select {
	case rep := <-reply:
		return rep.sent, rep.err
	case <-ctx.Done():
		err = ctx.Err()
	case <-timeout.C:
		err = errf(CodeTimeout, "the server did not confirm the message; it may have been delivered")
	}
	m.mu.Lock()
	delete(s.pending, id)
	m.mu.Unlock()
	return SentMessage{}, err
}

// queue gives a message an id and to the writer; 0 when that is far behind.
// mu must be held, and out be set.
func (s *messageSession) queue(m map[string]any) int64 {
	s.nextID++
	m["id"] = s.nextID
	data, err := json.Marshal(m)
	if err != nil {
		return 0
	}
	select {
	case s.out <- data:
		return s.nextID
	default:
		return 0
	}
}

func (s *messageSession) ping() {
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	if s.out != nil {
		s.queue(map[string]any{"type": "ping"})
	}
}

func (s *messageSession) run() {
	for attempt := 0; ; {
		s.m.mu.Lock()
		active := s.m.active
		s.m.mu.Unlock()
		select {
		case <-s.ctx.Done():
			return
		case <-active:
		}
		code, openFor := s.connect()
		if s.ctx.Err() != nil {
			return
		}
		s.m.room.log.Info("messages: the connection ended", "code", code)
		again := retriesMessages(code)
		s.m.mu.Lock()
		if s.ctx.Err() != nil {
			s.m.mu.Unlock()
			return
		}
		s.detach()
		if again {
			s.m.setState(MessagesConnecting)
		} else {
			// The next joined brings a new ticket, or the call is ending.
			s.cancel()
			s.m.setState(MessagesUnavailable)
		}
		s.m.mu.Unlock()
		if !again {
			return
		}
		if openFor >= stableAfter {
			attempt = 0
		}
		attempt++
		if sleep(s.ctx, backoff(attempt, messageFirstDelay, messageMaxDelay)) != nil {
			return
		}
	}
}

// retriesMessages: connect again after this close code (docs/data.md, section 6).
func retriesMessages(code int) bool {
	switch code {
	case 4002, 4404, 4408, 4413, 4503:
		return true
	}
	return code < 4000 || code > 4999
}

// connect opens one socket and serves it until it closes.
func (s *messageSession) connect() (code int, openFor time.Duration) {
	dctx, cancel := context.WithTimeout(s.ctx, helloTimeout)
	defer cancel()
	ws, _, err := websocket.Dial(dctx, s.url, &websocket.DialOptions{HTTPClient: s.m.room.opts.HTTPClient})
	if err != nil {
		return closeAbnormal, 0
	}
	defer ws.CloseNow()
	ws.SetReadLimit(1 << 20)
	s.m.mu.Lock()
	hello, _ := json.Marshal(map[string]any{"type": "hello", "participantSid": s.sid, "ticket": s.ticket})
	s.m.mu.Unlock()
	if err := ws.Write(dctx, websocket.MessageText, hello); err != nil {
		return closeAbnormal, 0
	}
	ready, err := s.read(dctx, ws)
	for err == nil && ready.Type != "ready" {
		ready, err = s.read(dctx, ws)
	}
	if err != nil {
		return closeInfoOf(err).code, 0
	}
	interval := time.Duration(ready.PingIntervalMs) * time.Millisecond
	if interval <= 0 {
		interval = 25 * time.Second
	}
	out := make(chan []byte, outgoingBuffer)
	s.m.mu.Lock()
	if s.ctx.Err() != nil {
		s.m.mu.Unlock()
		return closeAbnormal, 0
	}
	s.out, s.nextID = out, 0
	s.canSend = ready.CanSend == nil || *ready.CanSend
	s.opened = true
	s.m.setState(MessagesOpen)
	s.m.mu.Unlock()

	opened := time.Now()
	done := make(chan struct{})
	defer close(done)
	go write(ws, out, done)
	go s.keepalive(ws, interval, done)
	for {
		m, err := s.read(s.ctx, ws)
		if err != nil {
			return closeInfoOf(err).code, time.Since(opened)
		}
		s.handle(m)
	}
}

func write(ws *websocket.Conn, out <-chan []byte, done <-chan struct{}) {
	for {
		select {
		case <-done:
			return
		case data := <-out:
			ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
			err := ws.Write(ctx, websocket.MessageText, data)
			cancel()
			if err != nil {
				_ = ws.CloseNow() // the reader notices
				return
			}
		}
	}
}

// read returns an empty message for a frame it does not understand.
func (s *messageSession) read(ctx context.Context, ws *websocket.Conn) (*wireDataMessage, error) {
	typ, data, err := ws.Read(ctx)
	if err != nil {
		return nil, err
	}
	s.lastSeen.Store(time.Now().UnixNano())
	m := &wireDataMessage{}
	if typ != websocket.MessageText || json.Unmarshal(data, m) != nil {
		return &wireDataMessage{}, nil
	}
	return m, nil
}

func (s *messageSession) handle(m *wireDataMessage) {
	switch m.Type {
	case "message":
		if m.Payload == nil {
			return
		}
		if m.SentAt.IsZero() {
			m.SentAt = time.Now()
		}
		select {
		case s.m.inbox <- Message{Payload: *m.Payload, Topic: m.Topic, From: m.From, SentAt: m.SentAt}:
		case <-s.ctx.Done():
		}
	case "ack":
		s.settle(m.ReplyTo, messageReply{sent: SentMessage{m.Recipients}})
	case "error":
		e := wireErr(&wireMessage{Code: m.Code, Message: m.Message, RetryAfter: m.RetryAfter})
		if m.Code == "not_found" { // here: nobody addressed is in the room
			e.Code = CodeNotFound
		}
		s.settle(m.ReplyTo, messageReply{err: e})
	}
}

func (s *messageSession) settle(id int64, rep messageReply) {
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	if c, ok := s.pending[id]; ok {
		delete(s.pending, id)
		c <- rep
	}
}

// keepalive closes a socket that has gone silent.
func (s *messageSession) keepalive(ws *websocket.Conn, interval time.Duration, done <-chan struct{}) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	var probeDue <-chan time.Time
	var probedAt int64
	for {
		select {
		case <-done:
			return
		case <-tick.C:
			if time.Since(time.Unix(0, s.lastSeen.Load())) >= 2*interval {
				_ = ws.CloseNow()
				return
			}
			s.ping()
		case <-s.probe:
			probedAt = time.Now().UnixNano()
			probeDue = time.After(probeTimeout)
			s.ping()
		case <-probeDue:
			probeDue = nil
			if s.lastSeen.Load() < probedAt {
				_ = ws.CloseNow()
				return
			}
		}
	}
}
