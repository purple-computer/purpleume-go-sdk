package rtc

import (
	"encoding/base64"
	"encoding/json"
	"net"
	"net/url"
	"regexp"
	"strings"
	"time"
)

type tokenClaims struct {
	Region string  `json:"region"`
	Room   string  `json:"room"`
	Exp    float64 `json:"exp"`
}

var regionShape = regexp.MustCompile(`^([a-z]{3}[0-9]?|global)$`)

// decodeToken reads what the client needs from a connection token. Nothing is
// verified here: only the server can. Errors never quote the token.
func decodeToken(token string) (tokenClaims, error) {
	var c tokenClaims
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return c, errf(CodeInvalidToken, "the connection token is not a JWT")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil || json.Unmarshal(raw, &c) != nil {
		return c, errf(CodeInvalidToken, "the payload of the connection token cannot be decoded")
	}
	if !regionShape.MatchString(c.Region) {
		return c, errf(CodeInvalidToken, "the connection token carries no region")
	}
	return c, nil
}

func (c tokenClaims) expired(now time.Time) bool {
	return c.Exp > 0 && float64(now.Unix()) >= c.Exp
}

func regionURL(region string) string { return "wss://" + region + ".rtc.purpleume.com/rtc?v=1" }

// signalingURL is a server address in the form that is dialled (wss://host/rtc?v=1).
// Plain ws:// (or http://) is accepted for a loopback host only: the join
// message carries the token. The REST client draws the same line.
func signalingURL(s string) (string, error) {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return "", errf(CodeInvalidRequest, "the server URL is not valid")
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", errf(CodeInvalidRequest, "the server URL must start with wss:// or https://")
	}
	if u.Scheme == "ws" && !isLoopback(u.Hostname()) {
		return "", errf(CodeInvalidRequest, "the server URL must use wss:// (ws:// is accepted for loopback hosts only)")
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/rtc"
	}
	q := u.Query()
	q.Set("v", "1")
	u.RawQuery = q.Encode()
	u.Fragment = ""
	return u.String(), nil
}

// dataURL is the address for messages on the same host (docs/data.md, section 2).
func dataURL(signaling string) string {
	u, err := url.Parse(signaling)
	if err != nil {
		return ""
	}
	u.Path = strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), "/rtc") + "/data"
	u.RawQuery = "v=1"
	return u.String()
}

// isLoopback reports whether host is localhost or a loopback address.
func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
