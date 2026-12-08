package rtc

import (
	"encoding/json"
	"time"
)

// Messages of the signaling protocol (docs/protocol.md), as far as a
// participant reads them.

type wireTrack struct {
	SID              string  `json:"sid"`
	Kind             string  `json:"kind"`
	Source           string  `json:"source"`
	Muted            bool    `json:"muted"`
	Moderation       string  `json:"moderation"`
	ModerationAction string  `json:"moderationAction"`
	Layers           []Layer `json:"layers"`
	// With moderation "paused".
	ModerationPause *wirePause `json:"moderationPause"`
	// Only in joined.participant.tracks.
	MutedBy            string `json:"mutedBy"`
	ModerationFailMode string `json:"moderationFailMode"`
	ModerationReason   string `json:"moderationReason"`
}

func (t *wireTrack) ok() bool {
	return t.SID != "" && t.Source != "" && (t.Kind == string(KindAudio) || t.Kind == string(KindVideo))
}

type wirePause struct {
	Reason    string `json:"reason"`
	ResumesAt string `json:"resumesAt"`
}

// pause returns the pause it describes. A resumesAt that is not RFC 3339 is
// left out.
func (w *wirePause) pause() *ModerationPause {
	p := &ModerationPause{}
	if w != nil {
		p.Reason = w.Reason
		if at, err := time.Parse(time.RFC3339, w.ResumesAt); err == nil {
			p.ResumesAt = at
		}
	}
	return p
}

type wireParticipant struct {
	SID      string      `json:"sid"`
	Identity string      `json:"identity"`
	Name     string      `json:"name"`
	Metadata string      `json:"metadata"`
	Tracks   []wireTrack `json:"tracks"`
	Grants   struct {
		Publish   bool     `json:"publish"`
		Subscribe bool     `json:"subscribe"`
		Sources   []string `json:"sources"`
		Message   *bool    `json:"message"`
	} `json:"grants"`
}

type wireICEServer struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username"`
	Credential string   `json:"credential"`
}

type wireRejected struct {
	Mid   string `json:"mid"`
	Code  string `json:"code"`
	Limit string `json:"limit"`
}

type wireData struct {
	Ticket          string `json:"ticket"`
	MaxPayloadBytes int    `json:"maxPayloadBytes"`
}

// wireMessage is any server message: the union of their fields. "moderation"
// is an object in joined and a string in trackModerationStatus.
type wireMessage struct {
	Type    string `json:"type"`
	ReplyTo int64  `json:"replyTo"`

	// joined
	Resumed          bool              `json:"resumed"`
	Participant      wireParticipant   `json:"participant"`
	Room             wireRoom          `json:"room"`
	Region           string            `json:"region"`
	ICEServers       []wireICEServer   `json:"iceServers"`
	Participants     []wireParticipant `json:"participants"`
	Limits           Limits            `json:"limits"`
	ResumeToken      string            `json:"resumeToken"`
	ResumeWindowMs   int64             `json:"resumeWindowMs"`
	PingIntervalMs   int64             `json:"pingIntervalMs"`
	Data             *wireData         `json:"data"`
	RawModeration    json.RawMessage   `json:"moderation"`
	JoinedModeration wireModeration    `json:"-"`

	// answer
	SDP          string `json:"sdp"`
	Publications []struct {
		Mid      string `json:"mid"`
		TrackSID string `json:"trackSid"`
	} `json:"publications"`
	Rejected []wireRejected `json:"rejected"`

	// candidate
	Candidate *struct {
		Candidate        string  `json:"candidate"`
		SDPMid           *string `json:"sdpMid"`
		SDPMLineIndex    *uint16 `json:"sdpMLineIndex"`
		UsernameFragment *string `json:"usernameFragment"`
	} `json:"candidate"`

	ICERestart bool `json:"iceRestart"`

	// room events
	ParticipantSID string    `json:"participantSid"`
	TrackSID       string    `json:"trackSid"`
	Track          wireTrack `json:"track"`
	Muted          bool      `json:"muted"`
	Mid            string    `json:"mid"`
	Reason         string    `json:"reason"`
	State          string    `json:"state"`
	Category       string    `json:"category"`
	Action         string    `json:"action"`
	IncidentID     string    `json:"incidentId"`
	Available      *bool     `json:"available"`
	FailMode       string    `json:"failMode"`
	ProcessedIn    string    `json:"processedIn"`
	GraceMs        int64     `json:"graceMs"`
	ResumesAt      string    `json:"resumesAt"`

	// error, kicked
	Code       string  `json:"code"`
	Message    string  `json:"message"`
	Fatal      bool    `json:"fatal"`
	RetryAfter float64 `json:"retryAfter"`
	Limit      string  `json:"limit"`
}

type wireRoom struct {
	Name string `json:"name"`
	SID  string `json:"sid"`
}

type wireModeration struct {
	Enabled           bool   `json:"enabled"`
	Available         *bool  `json:"available"`
	FailMode          string `json:"failMode"`
	ProcessedIn       string `json:"processedIn"`
	UnmoderatedReason string `json:"unmoderatedReason"`
}

// trackModeration is the "moderation" of trackModerationStatus.
func (m *wireMessage) trackModeration() string {
	var s string
	_ = json.Unmarshal(m.RawModeration, &s)
	return s
}

// parseMessage returns nil for a frame that is not a message. A field of a
// type this version does not expect is left out, not a reason to drop the rest.
func parseMessage(data []byte) *wireMessage {
	m := &wireMessage{}
	if err := json.Unmarshal(data, m); err != nil {
		if _, ok := err.(*json.UnmarshalTypeError); !ok {
			return nil
		}
	}
	if m.Type == "" {
		return nil
	}
	if m.Type == "joined" {
		_ = json.Unmarshal(m.RawModeration, &m.JoinedModeration)
	}
	return m
}
