package purpleume

import (
	"bytes"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// Limits of a connection token (api/openapi.yaml, TokenRequest).
const (
	// MinTTL, DefaultTTL and MaxTTL bound the lifetime of a token.
	MinTTL     = 60 * time.Second
	DefaultTTL = time.Hour
	MaxTTL     = 24 * time.Hour

	// DefaultRegion is the region of a locally signed token when
	// TokenOptions.Region is empty: purpleUme places the room.
	DefaultRegion = "global"

	// MaxNameLen and MaxMetadataLen are counted in characters (code points).
	MaxNameLen     = 128
	MaxMetadataLen = 1024

	tokenAudience   = "rtc"
	deriveLabel     = "rtc-token-v1"
	signingKeyLabel = "rtc-token-ed25519-v1"
	maxJTILen       = 128
	maxTokenLen     = 16 << 10
)

// Token signing algorithms (the JWS "alg").
const (
	// AlgEdDSA signs with the Ed25519 key derived from the API secret. The
	// default: media servers hold only the public key.
	AlgEdDSA = "EdDSA"
	// AlgHS256 is the legacy format (HMAC-SHA256 with the verify key). The
	// platform accepts it only during a transition period.
	AlgHS256 = "HS256"
)

// TrackSource names what a track carries.
type TrackSource string

// Track sources.
const (
	SourceCamera     TrackSource = "camera"
	SourceMicrophone TrackSource = "microphone"
	SourceScreen     TrackSource = "screen"
)

var (
	roomRe     = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)
	identityRe = regexp.MustCompile(`^[A-Za-z0-9_.:@-]{1,128}$`)
	regionRe   = regexp.MustCompile(`^([a-z]{3}[0-9]?|global)$`)
	// pum_sk_<ULID of the key id>_<random>. The random part is base64url and
	// may itself contain "_"; the ULID has a fixed length, so the split is unambiguous.
	secretRe = regexp.MustCompile(`^pum_sk_([0-7][0-9A-HJKMNP-TV-Z]{25})_[A-Za-z0-9_-]+$`)
)

// ValidRoom reports whether s is a legal room name.
func ValidRoom(s string) bool { return roomRe.MatchString(s) }

// ValidIdentity reports whether s is a legal participant identity.
func ValidIdentity(s string) bool { return identityRe.MatchString(s) }

// ValidRegion reports whether s has the shape of a region id ("global").
func ValidRegion(s string) bool { return regionRe.MatchString(s) }

func validSource(s TrackSource) bool {
	return s == SourceCamera || s == SourceMicrophone || s == SourceScreen
}

// Grants says what the participant may do. Every omitted member means "allowed".
type Grants struct {
	Publish   *bool `json:"publish,omitempty"`
	Subscribe *bool `json:"subscribe,omitempty"`
	// Sources the participant may publish. nil = every source. An empty,
	// non-nil slice = no source at all; it is kept on the wire.
	Sources []TrackSource `json:"sources,omitzero"`
}

// Claims is the payload of a connection token. The field order is the wire
// order: the same input always gives the same token as the purpleUMe server
// and the other server SDKs.
type Claims struct {
	KeyID      string  `json:"iss"` // API key id; equals the header kid
	Audience   string  `json:"aud"` // always "rtc"
	Identity   string  `json:"sub"`
	ID         string  `json:"jti"`
	IssuedAt   int64   `json:"iat"` // Unix seconds
	NotBefore  int64   `json:"nbf"`
	ExpiresAt  int64   `json:"exp"`
	Room       string  `json:"room"`
	Region     string  `json:"region"`
	Name       string  `json:"name,omitempty"`
	Metadata   string  `json:"metadata,omitempty"`
	Grants     *Grants `json:"grants,omitempty"`
	Moderation *bool   `json:"moderation,omitempty"`
	// MaxResolution is the room's maximum resolution (Resolution720p when
	// empty). See TokenOptions.MaxResolution.
	MaxResolution Resolution `json:"maxResolution,omitempty"`
	// ModerationMode is the room's moderation mode (the project's setting
	// when empty). See TokenOptions.ModerationMode.
	ModerationMode ModerationMode `json:"moderationMode,omitempty"`
}

// ModerationMode is a room's moderation mode (claim moderationMode,
// ModerationSettings.Mode).
type ModerationMode string

// Moderation modes.
const (
	// ModerationModeAuto analyses one frame every 1-5 seconds.
	ModerationModeAuto ModerationMode = "auto"
	// ModerationModeFixed analyses one frame every second (priced higher).
	ModerationModeFixed ModerationMode = "fixed"
)

// Resolution is a room's maximum resolution (claim maxResolution).
type Resolution string

// Room maximum resolutions.
const (
	ResolutionAudio Resolution = "audio"
	Resolution720p  Resolution = "720p"
	Resolution1080p Resolution = "1080p"
	// Resolution2160p is 4K, for the Enterprise plan.
	Resolution2160p Resolution = "2160p"
)

// Expiry returns exp as a time.
func (c *Claims) Expiry() time.Time { return time.Unix(c.ExpiresAt, 0).UTC() }

// TokenOptions is the input of TokenMinter.Mint.
type TokenOptions struct {
	// Room and Identity are required.
	Room     string
	Identity string
	// Region is the region the client connects to. Leave it empty: it then
	// is DefaultRegion ("global") and purpleUme places the room. A locally
	// signed token never falls back to the project's default region.
	Region string
	// Name is the display name shown to other participants (at most 128 characters).
	Name string
	// Metadata is an opaque string delivered to other participants and in
	// webhooks (at most 1024 characters).
	Metadata string
	// TTL is the lifetime in whole seconds, 60 s to 24 h. Zero means one hour.
	TTL time.Duration
	// Grants restricts what the participant may do. nil allows everything.
	Grants *Grants
	// Moderation overrides the project's moderation default for this
	// participant's video. nil leaves the default.
	Moderation *bool
	// MaxResolution is the room's maximum resolution: ResolutionAudio,
	// Resolution720p (the default when empty), Resolution1080p (Business plan)
	// or Resolution2160p (4K, Enterprise plan).
	// It sets the price of the room's participant minutes and its bitrate
	// caps. The first participant who opens the room fixes it; give every
	// token of the room the same value.
	MaxResolution Resolution
	// ModerationMode is the room's moderation mode: ModerationModeAuto or
	// ModerationModeFixed; empty keeps the project's setting. It is honoured
	// only when the project allows token overrides (allowTokenOverride),
	// and the first participant who opens the room fixes it.
	ModerationMode ModerationMode

	// JTI sets the token id. Empty means a fresh ULID.
	JTI string
	// Now sets the issue time. Zero means time.Now(). For tests.
	Now time.Time
}

// TokenMinter signs connection tokens locally, without a network call.
type TokenMinter struct {
	keyID      string
	alg        string
	verifyKey  []byte
	signingKey ed25519.PrivateKey
	err        error
}

// NewTokenMinter prepares a minter for an API key secret ("pum_sk_...").
// It signs with EdDSA (Ed25519); see WithAlgorithm for the legacy HS256.
// A malformed secret is reported by the first Mint or Sign call, so the
// constructor can be chained: purpleume.NewTokenMinter(secret).Mint(opts).
func NewTokenMinter(apiSecret string) *TokenMinter {
	keyID, err := KeyIDFromSecret(apiSecret)
	if err != nil {
		return &TokenMinter{err: err}
	}
	vk := DeriveVerifyKey(apiSecret)
	return &TokenMinter{keyID: keyID, alg: AlgEdDSA, verifyKey: vk, signingKey: deriveSigningKey(vk)}
}

// WithAlgorithm returns a copy of the minter that signs with alg: AlgEdDSA
// (the default) or AlgHS256 (legacy, accepted by the platform only during a
// transition period). Another value makes Mint and Sign fail.
func (m *TokenMinter) WithAlgorithm(alg string) *TokenMinter {
	c := *m
	if c.err == nil && alg != AlgEdDSA && alg != AlgHS256 {
		c.err = invalid("alg", `must be "EdDSA" or "HS256"`)
	}
	c.alg = alg
	return &c
}

// Algorithm returns the JWS algorithm the minter signs with.
func (m *TokenMinter) Algorithm() string { return m.alg }

// PublicKey returns the Ed25519 public key that verifies the minter's EdDSA
// tokens (what the platform's media servers hold), or nil for a malformed
// secret.
func (m *TokenMinter) PublicKey() ed25519.PublicKey {
	if m.signingKey == nil {
		return nil
	}
	return m.signingKey.Public().(ed25519.PublicKey)
}

// String hides the key material from accidental logging.
func (m *TokenMinter) String() string { return "purpleume.TokenMinter(" + m.keyID + ")" }

// GoString hides the key material from %#v.
func (m *TokenMinter) GoString() string { return m.String() }

// KeyID returns the id of the API key ("key_..."), or "" for a malformed secret.
func (m *TokenMinter) KeyID() string { return m.keyID }

// Mint returns a signed connection token for one participant in one room.
func (m *TokenMinter) Mint(o TokenOptions) (string, error) {
	if m.err != nil {
		return "", m.err
	}
	ttl := o.TTL
	if ttl == 0 {
		ttl = DefaultTTL
	}
	if ttl < MinTTL || ttl > MaxTTL || ttl%time.Second != 0 {
		return "", invalid("ttl", "must be a whole number of seconds between 60 and 86400")
	}
	now := o.Now
	if now.IsZero() {
		now = time.Now()
	}
	jti := o.JTI
	if jti == "" {
		var err error
		if jti, err = newULID(now); err != nil {
			return "", fmt.Errorf("purpleume: generate token id: %w", err)
		}
	}
	iat := now.Unix()
	region := o.Region
	if region == "" {
		region = DefaultRegion
	}
	return m.Sign(Claims{
		KeyID:      m.keyID,
		Audience:   tokenAudience,
		Identity:   o.Identity,
		ID:         jti,
		IssuedAt:   iat,
		NotBefore:  iat,
		ExpiresAt:  iat + int64(ttl/time.Second),
		Room:       o.Room,
		Region:     region,
		Name:       o.Name,
		Metadata:   o.Metadata,
		Grants:     o.Grants,
		Moderation: o.Moderation,

		MaxResolution:  o.MaxResolution,
		ModerationMode: o.ModerationMode,
	})
}

// Sign signs fully specified claims. Most callers want Mint; Sign exists for
// callers that need to control jti, iat, nbf and exp themselves. KeyID and
// Audience may be left empty; they are filled in from the secret.
func (m *TokenMinter) Sign(c Claims) (string, error) {
	if m.err != nil {
		return "", m.err
	}
	if c.KeyID == "" {
		c.KeyID = m.keyID
	}
	if c.Audience == "" {
		c.Audience = tokenAudience
	}
	if c.KeyID != m.keyID {
		return "", invalid("iss", "must be the key id of the API secret")
	}
	if err := c.validate(); err != nil {
		return "", err
	}
	// The key id is "key_" + ULID, so it needs no JSON escaping.
	header := `{"alg":"` + m.alg + `","typ":"JWT","kid":"` + c.KeyID + `"}`
	payload, err := encodeJSON(c)
	if err != nil {
		return "", fmt.Errorf("purpleume: encode claims: %w", err)
	}
	signingInput := b64.EncodeToString([]byte(header)) + "." + b64.EncodeToString(payload)
	var sig []byte
	if m.alg == AlgHS256 {
		mac := hmac.New(sha256.New, m.verifyKey)
		mac.Write([]byte(signingInput))
		sig = mac.Sum(nil)
	} else {
		sig = ed25519.Sign(m.signingKey, []byte(signingInput))
	}
	return signingInput + "." + b64.EncodeToString(sig), nil
}

// CreateToken mints one token: shorthand for NewTokenMinter(apiSecret).Mint(o).
func CreateToken(apiSecret string, o TokenOptions) (string, error) {
	return NewTokenMinter(apiSecret).Mint(o)
}

// KeyIDFromSecret returns the key id ("key_<ULID>") of an API key secret
// ("pum_sk_<ULID>_<random>"). The error never contains the secret.
func KeyIDFromSecret(apiSecret string) (string, error) {
	m := secretRe.FindStringSubmatch(apiSecret)
	if m == nil {
		return "", invalid("apiSecret", `is not an API key secret (expected "pum_sk_...")`)
	}
	return "key_" + m[1], nil
}

// DeriveVerifyKey returns HMAC-SHA256(key = secret, message = "rtc-token-v1"):
// the key of legacy HS256 tokens, and the input of DeriveSigningKey.
func DeriveVerifyKey(apiSecret string) []byte {
	m := hmac.New(sha256.New, []byte(apiSecret))
	m.Write([]byte(deriveLabel))
	return m.Sum(nil)
}

// DeriveSigningKey returns the Ed25519 private key connection tokens are
// signed with: its seed is HMAC-SHA256(key = DeriveVerifyKey(secret),
// message = "rtc-token-ed25519-v1") (docs/protocol.md 2.1).
func DeriveSigningKey(apiSecret string) ed25519.PrivateKey {
	return deriveSigningKey(DeriveVerifyKey(apiSecret))
}

func deriveSigningKey(verifyKey []byte) ed25519.PrivateKey {
	m := hmac.New(sha256.New, verifyKey)
	m.Write([]byte(signingKeyLabel))
	return ed25519.NewKeyFromSeed(m.Sum(nil))
}

// validate mirrors the server's checks, so the SDK never signs a token the
// media node would refuse.
func (c *Claims) validate() error {
	switch {
	case c.Audience != tokenAudience:
		return invalid("aud", `must be "rtc"`)
	case !ValidIdentity(c.Identity):
		return invalid("identity", "must be 1-128 characters of A-Z a-z 0-9 _ . : @ -")
	case c.ID == "" || len(c.ID) > maxJTILen || !printableASCII(c.ID):
		return invalid("jti", "must be 1-128 printable ASCII characters")
	case c.IssuedAt <= 0 || c.NotBefore <= 0 || c.ExpiresAt <= 0:
		return invalid("iat", "iat, nbf and exp are required")
	case c.ExpiresAt <= c.IssuedAt:
		return invalid("exp", "must be after iat")
	case c.ExpiresAt-c.IssuedAt > int64(MaxTTL/time.Second):
		return invalid("exp", "exp - iat must not exceed 86400 seconds")
	case c.NotBefore > c.ExpiresAt:
		return invalid("nbf", "must not be after exp")
	case !ValidRoom(c.Room):
		return invalid("room", "must be 1-128 characters of A-Z a-z 0-9 _ . : -")
	case !ValidRegion(c.Region):
		return invalid("region", `must be a region id such as "global"`)
	case !utf8.ValidString(c.Name) || utf8.RuneCountInString(c.Name) > MaxNameLen:
		return invalid("name", "must be valid UTF-8 of at most 128 characters")
	case !utf8.ValidString(c.Metadata) || utf8.RuneCountInString(c.Metadata) > MaxMetadataLen:
		return invalid("metadata", "must be valid UTF-8 of at most 1024 characters")
	case c.MaxResolution != "" && c.MaxResolution != ResolutionAudio && c.MaxResolution != Resolution720p && c.MaxResolution != Resolution1080p && c.MaxResolution != Resolution2160p:
		return invalid("maxResolution", `must be "audio", "720p", "1080p" or "2160p"`)
	case c.ModerationMode != "" && c.ModerationMode != ModerationModeAuto && c.ModerationMode != ModerationModeFixed:
		return invalid("moderationMode", `must be "auto" or "fixed"`)
	}
	if c.Grants != nil {
		seen := map[TrackSource]bool{}
		for _, s := range c.Grants.Sources {
			if !validSource(s) || seen[s] {
				return invalid("grants.sources", "has an unknown or repeated source")
			}
			seen[s] = true
		}
	}
	return nil
}

func printableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

var b64 = base64.RawURLEncoding

// encodeJSON is json.Marshal without HTML escaping: "<", ">" and "&" stay as
// they are, exactly like the server's encoder.
func encodeJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// newULID returns a ULID for t: 48 bits of milliseconds, 80 random bits.
func newULID(t time.Time) (string, error) {
	var b [16]byte
	ms := uint64(t.UnixMilli())
	for i := 0; i < 6; i++ {
		b[i] = byte(ms >> (40 - 8*i))
	}
	if _, err := rand.Read(b[6:]); err != nil {
		return "", err
	}
	// 128 bits in 26 characters of 5 bits: the first character holds 3 bits.
	var out [26]byte
	for i := range out {
		var v byte
		for k := 0; k < 5; k++ {
			bit := i*5 + k - 2
			v <<= 1
			if bit >= 0 && b[bit/8]&(0x80>>(bit%8)) != 0 {
				v |= 1
			}
		}
		out[i] = crockford[v]
	}
	return string(out[:]), nil
}

// TokenHeader is the JOSE header of a connection token.
type TokenHeader struct {
	Alg string `json:"alg"`
	Typ string `json:"typ"`
	Kid string `json:"kid"`
}

// DecodedToken is what DecodeToken returns.
type DecodedToken struct {
	Header TokenHeader
	Claims Claims
}

// ErrMalformedToken is returned by DecodeToken for a string that is not a
// connection token.
var ErrMalformedToken = errors.New("purpleume: malformed token")

// DecodeToken returns the header and claims of a token WITHOUT verifying the
// signature or the expiry. It is a debugging aid: never base a decision on
// its result.
func DecodeToken(token string) (*DecodedToken, error) {
	if token == "" || len(token) > maxTokenLen {
		return nil, ErrMalformedToken
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, ErrMalformedToken
	}
	var d DecodedToken
	for i, dst := range []any{&d.Header, &d.Claims} {
		raw, err := b64.DecodeString(parts[i])
		if err != nil || json.Unmarshal(raw, dst) != nil {
			return nil, ErrMalformedToken
		}
	}
	return &d, nil
}
