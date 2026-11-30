package purpleume

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

type tokenVector struct {
	Name         string `json:"name"`
	Secret       string `json:"secret"`
	VerifyKeyHex string `json:"verifyKeyHex,omitempty"`
	SeedHex      string `json:"ed25519SeedHex,omitempty"`
	PublicKey    string `json:"publicKey,omitempty"`
	Claims       Claims `json:"claims"`
	HeaderJSON   string `json:"headerJson,omitempty"`
	PayloadJSON  string `json:"payloadJson"`
	Token        string `json:"token"`
	HS256Header  string `json:"hs256HeaderJson,omitempty"`
	HS256Token   string `json:"hs256Token,omitempty"`
}

type tokenVectorFile struct {
	Description string        `json:"description"`
	Vectors     []tokenVector `json:"vectors"`
}

func loadTokenVectors(t *testing.T, name string) tokenVectorFile {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	var f tokenVectorFile
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Vectors) == 0 {
		t.Fatalf("%s has no vectors", name)
	}
	return f
}

// checkVector asserts that the SDK reproduces a vector byte for byte.
func checkVector(t *testing.T, v tokenVector) {
	t.Helper()
	if v.VerifyKeyHex != "" {
		if got := hex.EncodeToString(DeriveVerifyKey(v.Secret)); got != v.VerifyKeyHex {
			t.Errorf("verify key = %s, want %s", got, v.VerifyKeyHex)
		}
	}
	if v.SeedHex != "" {
		if got := hex.EncodeToString(DeriveSigningKey(v.Secret).Seed()); got != v.SeedHex {
			t.Errorf("ed25519 seed = %s, want %s", got, v.SeedHex)
		}
	}
	m := NewTokenMinter(v.Secret)
	if m.KeyID() != v.Claims.KeyID {
		t.Errorf("key id = %q, want %q", m.KeyID(), v.Claims.KeyID)
	}
	if v.PublicKey != "" && b64.EncodeToString(m.PublicKey()) != v.PublicKey {
		t.Errorf("public key = %s, want %s", b64.EncodeToString(m.PublicKey()), v.PublicKey)
	}
	got, err := m.Sign(v.Claims)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if got != v.Token {
		t.Errorf("token mismatch\n got %s\nwant %s", got, v.Token)
	}
	parts := strings.Split(got, ".")
	payload, _ := b64.DecodeString(parts[1])
	if string(payload) != v.PayloadJSON {
		t.Errorf("payload mismatch\n got %s\nwant %s", payload, v.PayloadJSON)
	}
	if v.HeaderJSON != "" {
		header, _ := b64.DecodeString(parts[0])
		if string(header) != v.HeaderJSON {
			t.Errorf("header mismatch\n got %s\nwant %s", header, v.HeaderJSON)
		}
	}
	// The signature verifies with the public key (what media servers hold).
	sig, _ := b64.DecodeString(parts[2])
	if !ed25519.Verify(m.PublicKey(), []byte(parts[0]+"."+parts[1]), sig) {
		t.Errorf("signature does not verify with the public key")
	}
	if v.HS256Token != "" {
		hs, err := m.WithAlgorithm(AlgHS256).Sign(v.Claims)
		if err != nil {
			t.Fatalf("Sign HS256: %v", err)
		}
		if hs != v.HS256Token {
			t.Errorf("hs256 token mismatch\n got %s\nwant %s", hs, v.HS256Token)
		}
	}
	d, err := DecodeToken(got)
	if err != nil {
		t.Fatalf("DecodeToken: %v", err)
	}
	if d.Header.Alg != "EdDSA" || d.Header.Typ != "JWT" || d.Header.Kid != v.Claims.KeyID {
		t.Errorf("decoded header = %+v", d.Header)
	}
	if d.Claims.Identity != v.Claims.Identity || d.Claims.Room != v.Claims.Room || d.Claims.ExpiresAt != v.Claims.ExpiresAt {
		t.Errorf("decoded claims = %+v", d.Claims)
	}
}

// The canonical vectors of the main implementation (internal/token).
func TestTokenVectors(t *testing.T) {
	for _, v := range loadTokenVectors(t, "token_vectors.json").Vectors {
		t.Run(v.Name, func(t *testing.T) { checkVector(t, v) })
	}
}

// Mint (not just Sign) reproduces the vectors whose nbf equals iat.
func TestMintMatchesVectors(t *testing.T) {
	n := 0
	for _, v := range loadTokenVectors(t, "token_vectors.json").Vectors {
		c := v.Claims
		if c.NotBefore != c.IssuedAt {
			continue
		}
		n++
		got, err := CreateToken(v.Secret, TokenOptions{
			Room: c.Room, Identity: c.Identity, Region: c.Region, Name: c.Name, Metadata: c.Metadata,
			TTL:    time.Duration(c.ExpiresAt-c.IssuedAt) * time.Second,
			Grants: c.Grants, Moderation: c.Moderation, MaxResolution: c.MaxResolution,
			ModerationMode: c.ModerationMode,
			JTI:            c.ID, Now: time.Unix(c.IssuedAt, 0),
		})
		if err != nil {
			t.Fatalf("%s: %v", v.Name, err)
		}
		if got != v.Token {
			t.Errorf("%s: token mismatch\n got %s\nwant %s", v.Name, got, v.Token)
		}
	}
	if n < 3 {
		t.Fatalf("only %d vectors exercised Mint", n)
	}
}

const extraSecret = "pum_sk_01JCM4T8Z2Q0V7N3K5R9XB6DYE_AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"

// extraCases cover the JSON escaping corners the canonical vectors leave
// out. This SDK uses the same encoder as the server (encoding/json with HTML
// escaping off), so its output is the reference the Node and Python SDKs are
// checked against (testdata/extra_token_vectors.json).
func extraCases() []tokenVector {
	base := func(name string, mut func(*Claims)) tokenVector {
		c := Claims{
			KeyID: "key_01JCM4T8Z2Q0V7N3K5R9XB6DYE", Audience: "rtc", Identity: "user-42",
			ID: "01JCM4TA1B8F3H6J9M2P5S7VWX", IssuedAt: 1794700800, NotBefore: 1794700800,
			ExpiresAt: 1794704400, Room: "standup", Region: "sjc",
		}
		mut(&c)
		return tokenVector{Name: name, Secret: extraSecret, Claims: c}
	}
	return []tokenVector{
		base("line-and-paragraph-separators", func(c *Claims) {
			c.Name = "a\u2028b\u2029c"
			c.Metadata = "\u2028\u2029"
		}),
		base("control-characters", func(c *Claims) {
			c.Metadata = "\x00\x01\x07\b\t\n\v\f\r\x1b\x1f\x7f end"
		}),
		base("html-and-slash", func(c *Claims) {
			c.Name = "<script>&'\"/\\</script>"
			c.Metadata = "a=1&b=<2>&c=/"
		}),
		base("astral-and-combining", func(c *Claims) {
			c.Name = "\U0001F9D1\u200d\U0001F4BB e\u0301 \ufffd \ufeff"
			c.Metadata = strings.Repeat("\U0001F600", 8)
		}),
		base("empty-grants-and-false-flags", func(c *Claims) {
			c.Grants = &Grants{}
			c.Moderation = Ptr(false)
		}),
		base("subscribe-only-screen", func(c *Claims) {
			c.Grants = &Grants{Publish: Ptr(true), Subscribe: Ptr(false), Sources: []TrackSource{SourceScreen}}
		}),
	}
}

func TestExtraTokenVectors(t *testing.T) {
	path := filepath.Join("testdata", "extra_token_vectors.json")
	if os.Getenv("PURPLEUME_UPDATE_VECTORS") == "1" {
		f := tokenVectorFile{
			Description: "Extra connection token vectors for JSON escaping corners (U+2028/U+2029 are written as \\u2028/\\u2029, control characters as \\b \\t \\n \\f \\r or \\u00xx, 0x7f and < > & / raw). Generated by sdk/go (PURPLEUME_UPDATE_VECTORS=1 go test -run TestExtraTokenVectors), which uses the server's encoder. Same format as token_vectors.json.",
		}
		for _, v := range extraCases() {
			tok, err := NewTokenMinter(v.Secret).Sign(v.Claims)
			if err != nil {
				t.Fatalf("%s: %v", v.Name, err)
			}
			hs, err := NewTokenMinter(v.Secret).WithAlgorithm(AlgHS256).Sign(v.Claims)
			if err != nil {
				t.Fatalf("%s: %v", v.Name, err)
			}
			payload, _ := b64.DecodeString(strings.Split(tok, ".")[1])
			v.Token, v.PayloadJSON, v.HS256Token = tok, string(payload), hs
			f.Vectors = append(f.Vectors, v)
		}
		out, err := json.MarshalIndent(f, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(out, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f := loadTokenVectors(t, "extra_token_vectors.json")
	if len(f.Vectors) != len(extraCases()) {
		t.Fatalf("extra_token_vectors.json has %d vectors, the test defines %d: regenerate it", len(f.Vectors), len(extraCases()))
	}
	for _, v := range f.Vectors {
		t.Run(v.Name, func(t *testing.T) { checkVector(t, v) })
	}
	// Spot-check the escapes themselves, so a regenerated file cannot hide a change.
	byName := map[string]string{}
	for _, v := range f.Vectors {
		byName[v.Name] = v.PayloadJSON
	}
	for name, want := range map[string]string{
		"line-and-paragraph-separators": `"name":"a\u2028b\u2029c","metadata":"\u2028\u2029"`,
		"control-characters":            `"metadata":"\u0000\u0001\u0007\b\t\n\u000b\f\r\u001b\u001f` + "\x7f" + ` end"`,
		"html-and-slash":                `"name":"<script>&'\"/\\</script>","metadata":"a=1&b=<2>&c=/"`,
		"empty-grants-and-false-flags":  `"grants":{},"moderation":false}`,
	} {
		if !strings.Contains(byName[name], want) {
			t.Errorf("%s: payload %s does not contain %s", name, byName[name], want)
		}
	}
}

// The vector files are copies. When the main repository is around (this SDK
// is developed inside it), the copies must not have drifted.
func TestVectorCopiesMatchCanonical(t *testing.T) {
	for local, canonical := range map[string]string{
		"token_vectors.json":     filepath.Join("..", "..", "internal", "token", "testdata", "vectors.json"),
		"signature_vectors.json": filepath.Join("..", "..", "internal", "webhook", "testdata", "signature_vectors.json"),
	} {
		want, err := os.ReadFile(canonical)
		if err != nil {
			t.Logf("%s: canonical file not reachable (%v); skipping", local, err)
			continue
		}
		got, err := os.ReadFile(filepath.Join("testdata", local))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("testdata/%s differs from %s: copy the canonical file again", local, canonical)
		}
	}
}

func TestMintDefaults(t *testing.T) {
	before := time.Now().Unix()
	tok, err := NewTokenMinter(extraSecret).Mint(TokenOptions{Room: "standup", Identity: "user-42", Region: "sjc"})
	if err != nil {
		t.Fatal(err)
	}
	d, err := DecodeToken(tok)
	if err != nil {
		t.Fatal(err)
	}
	c := d.Claims
	if c.KeyID != "key_01JCM4T8Z2Q0V7N3K5R9XB6DYE" || c.Audience != "rtc" || d.Header.Kid != c.KeyID {
		t.Errorf("iss/aud/kid = %q/%q/%q", c.KeyID, c.Audience, d.Header.Kid)
	}
	if c.IssuedAt < before || c.IssuedAt > time.Now().Unix() || c.NotBefore != c.IssuedAt || c.ExpiresAt != c.IssuedAt+3600 {
		t.Errorf("iat/nbf/exp = %d/%d/%d", c.IssuedAt, c.NotBefore, c.ExpiresAt)
	}
	if !regexp.MustCompile(`^[0-7][0-9A-HJKMNP-TV-Z]{25}$`).MatchString(c.ID) {
		t.Errorf("jti %q is not a ULID", c.ID)
	}
	if c.Grants != nil || c.Moderation != nil || c.Name != "" {
		t.Errorf("optional claims set: %+v", c)
	}
	tok2, _ := NewTokenMinter(extraSecret).Mint(TokenOptions{Room: "standup", Identity: "user-42", Region: "sjc"})
	d2, _ := DecodeToken(tok2)
	if d2.Claims.ID == c.ID {
		t.Error("two tokens share a jti")
	}
}

func TestULIDEncodesTime(t *testing.T) {
	// 2026-11-15T00:00:00Z in milliseconds; the first 10 characters encode it.
	at := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	id, err := newULID(at)
	if err != nil {
		t.Fatal(err)
	}
	var ms uint64
	for _, ch := range id[:10] {
		ms = ms<<5 | uint64(strings.IndexRune(crockford, ch))
	}
	if ms != uint64(at.UnixMilli()) {
		t.Errorf("timestamp part decodes to %d, want %d", ms, at.UnixMilli())
	}
}

func TestMintValidation(t *testing.T) {
	ok := TokenOptions{Room: "standup", Identity: "user-42", Region: "sjc"}
	long := strings.Repeat("a", 129)
	cases := []struct {
		name  string
		mut   func(*TokenOptions)
		field string // "" = must succeed
	}{
		{"baseline", func(o *TokenOptions) {}, ""},
		{"room empty", func(o *TokenOptions) { o.Room = "" }, "room"},
		{"room with space", func(o *TokenOptions) { o.Room = "my room" }, "room"},
		{"room with @", func(o *TokenOptions) { o.Room = "a@b" }, "room"},
		{"room too long", func(o *TokenOptions) { o.Room = long }, "room"},
		{"room 128", func(o *TokenOptions) { o.Room = long[:128] }, ""},
		{"identity empty", func(o *TokenOptions) { o.Identity = "" }, "identity"},
		{"identity with slash", func(o *TokenOptions) { o.Identity = "a/b" }, "identity"},
		{"identity with @", func(o *TokenOptions) { o.Identity = "a@b.example" }, ""},
		{"identity too long", func(o *TokenOptions) { o.Identity = long }, "identity"},
		{"region missing (defaults to global)", func(o *TokenOptions) { o.Region = "" }, ""},
		{"region global", func(o *TokenOptions) { o.Region = "global" }, ""},
		{"region glob", func(o *TokenOptions) { o.Region = "glob" }, "region"},
		{"region globals", func(o *TokenOptions) { o.Region = "globals" }, "region"},
		{"region Global", func(o *TokenOptions) { o.Region = "Global" }, "region"},
		{"region global newline", func(o *TokenOptions) { o.Region = "global\n" }, "region"},
		{"region uppercase", func(o *TokenOptions) { o.Region = "SJC" }, "region"},
		{"region with digit", func(o *TokenOptions) { o.Region = "ams1" }, ""},
		{"ttl 59s", func(o *TokenOptions) { o.TTL = 59 * time.Second }, "ttl"},
		{"ttl 60s", func(o *TokenOptions) { o.TTL = 60 * time.Second }, ""},
		{"ttl 24h", func(o *TokenOptions) { o.TTL = 24 * time.Hour }, ""},
		{"ttl 24h+1s", func(o *TokenOptions) { o.TTL = 24*time.Hour + time.Second }, "ttl"},
		{"ttl fractional", func(o *TokenOptions) { o.TTL = 90*time.Second + time.Millisecond }, "ttl"},
		{"ttl negative", func(o *TokenOptions) { o.TTL = -time.Hour }, "ttl"},
		{"name 128 code points", func(o *TokenOptions) { o.Name = strings.Repeat("\U0001F600", 128) }, ""},
		{"name 129", func(o *TokenOptions) { o.Name = strings.Repeat("\u3042", 129) }, "name"},
		{"name invalid utf-8", func(o *TokenOptions) { o.Name = "a\xffb" }, "name"},
		{"metadata 1024", func(o *TokenOptions) { o.Metadata = strings.Repeat("\u3042", 1024) }, ""},
		{"metadata 1025", func(o *TokenOptions) { o.Metadata = strings.Repeat("m", 1025) }, "metadata"},
		{"unknown source", func(o *TokenOptions) { o.Grants = &Grants{Sources: []TrackSource{"webcam"}} }, "grants.sources"},
		{"repeated source", func(o *TokenOptions) {
			o.Grants = &Grants{Sources: []TrackSource{SourceCamera, SourceCamera}}
		}, "grants.sources"},
		{"jti with space", func(o *TokenOptions) { o.JTI = "a b" }, "jti"},
		{"jti non-ascii", func(o *TokenOptions) { o.JTI = "\u3042" }, "jti"},
		{"jti too long", func(o *TokenOptions) { o.JTI = long }, "jti"},
		{"moderation mode fixed", func(o *TokenOptions) { o.ModerationMode = ModerationModeFixed }, ""},
		{"moderation mode auto", func(o *TokenOptions) { o.ModerationMode = ModerationModeAuto }, ""},
		{"moderation mode unknown", func(o *TokenOptions) { o.ModerationMode = "adaptive" }, "moderationMode"},
	}
	m := NewTokenMinter(extraSecret)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := ok
			tc.mut(&o)
			_, err := m.Mint(o)
			if tc.field == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			var ve *ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("error = %v, want a *ValidationError", err)
			}
			if ve.Field != tc.field {
				t.Errorf("field = %q, want %q", ve.Field, tc.field)
			}
		})
	}
}

func TestSignRejectsForeignKeyAndBadTimes(t *testing.T) {
	m := NewTokenMinter(extraSecret)
	good := Claims{
		Identity: "u", ID: "j", IssuedAt: 1794700800, NotBefore: 1794700800, ExpiresAt: 1794704400,
		Room: "r", Region: "sjc",
	}
	if _, err := m.Sign(good); err != nil {
		t.Fatalf("baseline: %v", err)
	}
	for name, mut := range map[string]func(*Claims){
		"other key":       func(c *Claims) { c.KeyID = "key_01JCM4W0X1Y2Z3A4B5C6D7E8F9" },
		"other audience":  func(c *Claims) { c.Audience = "api" },
		"exp before iat":  func(c *Claims) { c.ExpiresAt = c.IssuedAt },
		"lifetime > 24 h": func(c *Claims) { c.ExpiresAt = c.IssuedAt + 86401 },
		"nbf after exp":   func(c *Claims) { c.NotBefore = c.ExpiresAt + 1 },
		"no iat":          func(c *Claims) { c.IssuedAt = 0 },
	} {
		c := good
		mut(&c)
		if _, err := m.Sign(c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestBadSecretNeverEchoed(t *testing.T) {
	for _, secret := range []string{
		"", "whsec_abc", "pum_sk_", "pum_sk_01JCM4T8Z2Q0V7N3K5R9XB6DYE", "pum_sk_01JCM4T8Z2Q0V7N3K5R9XB6DYE_",
		"pum_sk_81JCM4T8Z2Q0V7N3K5R9XB6DYE_SUPERSECRETVALUE", // ULID overflow (first char > 7)
		"pum_sk_01JCM4T8Z2Q0V7N3K5R9XB6DY_SUPERSECRETVALUE",  // ULID too short
		"pum_sk_01JCM4T8Z2Q0V7N3K5R9XB6DYE_SUPER SECRET",
	} {
		m := NewTokenMinter(secret)
		_, err := m.Mint(TokenOptions{Room: "r", Identity: "u", Region: "sjc"})
		var ve *ValidationError
		if !errors.As(err, &ve) || ve.Field != "apiSecret" {
			t.Errorf("secret %q: error = %v", secret, err)
			continue
		}
		if strings.Contains(err.Error(), "SUPER") {
			t.Errorf("error echoes the secret: %v", err)
		}
		if _, err := NewClient(secret); err == nil {
			t.Errorf("NewClient accepted %q", secret)
		}
	}
	// Printing a minter or a client must not reveal the secret either.
	c, err := NewClient(extraSecret)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []any{NewTokenMinter(extraSecret), c} {
		for _, format := range []string{"%v", "%+v", "%#v", "%s"} {
			if s := fmt.Sprintf(format, v); strings.Contains(s, "AAECAwQF") || strings.Contains(s, "42ac82fd") {
				t.Errorf("%s of %T reveals key material: %s", format, v, s)
			}
		}
	}
}

func TestMaxResolution2160p(t *testing.T) {
	tok, err := CreateToken(extraSecret, TokenOptions{Room: "r", Identity: "u", Region: "sjc", MaxResolution: Resolution2160p})
	if err != nil {
		t.Fatal(err)
	}
	d, err := DecodeToken(tok)
	if err != nil || d.Claims.MaxResolution != "2160p" {
		t.Fatalf("maxResolution = %v, %v", d, err)
	}
	if _, err := CreateToken(extraSecret, TokenOptions{Room: "r", Identity: "u", Region: "sjc", MaxResolution: "4k"}); err == nil {
		t.Fatal("4k was accepted")
	}
}

func TestDecodeTokenMalformed(t *testing.T) {
	for _, tok := range []string{"", "a.b", "a.b.c.d", "!!!.e30.sig", "e30.bm90LWpzb24.sig", strings.Repeat("a", maxTokenLen+1)} {
		if _, err := DecodeToken(tok); !errors.Is(err, ErrMalformedToken) {
			t.Errorf("DecodeToken(%.20q) = %v", tok, err)
		}
	}
}

func TestWithAlgorithm(t *testing.T) {
	m := NewTokenMinter(extraSecret)
	if m.Algorithm() != AlgEdDSA {
		t.Fatalf("default algorithm = %s", m.Algorithm())
	}
	hs := m.WithAlgorithm(AlgHS256)
	if hs.Algorithm() != AlgHS256 || m.Algorithm() != AlgEdDSA {
		t.Fatal("WithAlgorithm must return a copy")
	}
	opts := TokenOptions{Room: "standup", Identity: "user-42", Region: "sjc", JTI: "j1", Now: time.Unix(1794700800, 0)}
	tok, err := hs.Mint(opts)
	if err != nil {
		t.Fatal(err)
	}
	if d, _ := DecodeToken(tok); d == nil || d.Header.Alg != "HS256" {
		t.Fatalf("legacy header: %+v", d)
	}
	if _, err := m.WithAlgorithm("none").Mint(opts); err == nil {
		t.Fatal("alg none accepted")
	}
	if _, err := m.WithAlgorithm("RS256").Mint(opts); err == nil {
		t.Fatal("alg RS256 accepted")
	}
	if NewTokenMinter("nope").PublicKey() != nil {
		t.Fatal("public key of a malformed secret")
	}
}

func TestMintRegionDefaultsToGlobal(t *testing.T) {
	m := NewTokenMinter(extraSecret)
	tok, err := m.Mint(TokenOptions{Room: "r", Identity: "u"})
	if err != nil {
		t.Fatal(err)
	}
	d, err := DecodeToken(tok)
	if err != nil {
		t.Fatal(err)
	}
	if d.Claims.Region != "global" || DefaultRegion != "global" {
		t.Fatalf("region = %q, want global", d.Claims.Region)
	}
	if !ValidRegion("global") || ValidRegion("glob") || ValidRegion("globals") || ValidRegion("Global") {
		t.Fatal("ValidRegion does not match ^([a-z]{3}[0-9]?|global)$")
	}
}
