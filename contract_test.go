package purpleume

import (
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The contract tests read api/openapi.yaml from the repository. The module
// has no YAML dependency, so the few facts they need are read from the text.
// They are skipped when the file is not there (a copy of the module outside
// the repository).

func readSpec(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "api", "openapi.yaml"))
	if err != nil {
		t.Skipf("api/openapi.yaml not reachable: %v", err)
	}
	return strings.ReplaceAll(string(b), "\r\n", "\n")
}

// specErrorCodes returns the values of components.schemas.ErrorCode.enum.
func specErrorCodes(t *testing.T, spec string) []string {
	t.Helper()
	start := strings.Index(spec, "\n    ErrorCode:\n")
	if start < 0 {
		t.Fatal("ErrorCode schema not found")
	}
	block := spec[start+1:]
	at := strings.Index(block, "\n      enum:\n")
	if at < 0 {
		t.Fatal("ErrorCode enum not found")
	}
	item := regexp.MustCompile(`^ {8}- ([a-z_]+)\s*$`)
	var codes []string
	for _, line := range strings.Split(block[at+len("\n      enum:\n"):], "\n") {
		m := item.FindStringSubmatch(line)
		if m == nil {
			break
		}
		codes = append(codes, m[1])
	}
	return codes
}

// specPagedOperations returns the operationIds whose response carries nextCursor.
func specPagedOperations(t *testing.T, spec string) []string {
	t.Helper()
	from, to := strings.Index(spec, "\npaths:\n"), strings.Index(spec, "\ncomponents:\n")
	if from < 0 || to < from {
		t.Fatal("paths section not found")
	}
	parts := regexp.MustCompile(`\n\s+operationId: `).Split(spec[from:to], -1)[1:]
	var ops []string
	for _, part := range parts {
		if strings.Contains(part, "nextCursor") {
			ops = append(ops, strings.TrimSpace(strings.SplitN(part, "\n", 2)[0]))
		}
	}
	return ops
}

func TestContractErrorCodes(t *testing.T) {
	spec := readSpec(t)
	codes := specErrorCodes(t, spec)
	if len(codes) < 5 {
		t.Fatalf("parsed only %v", codes)
	}
	for _, code := range codes {
		if !slices.Contains(ErrorCodes(), code) {
			t.Errorf("ErrorCode %q of the API has no Code constant in ErrorCodes()", code)
		}
	}
}

func TestContractPagedOperations(t *testing.T) {
	spec := readSpec(t)
	// The paged method of the SDK for each paged operation of the API.
	paged := map[string]func(c *Client, cursor string, limit int) (int, string, error){
		"listRooms": func(c *Client, cursor string, limit int) (int, string, error) {
			p, err := c.Rooms.List(ctx, &ListRoomsParams{Cursor: cursor, Limit: limit})
			if err != nil {
				return 0, "", err
			}
			return len(p.Data), p.NextCursor, nil
		},
		"listParticipants": func(c *Client, cursor string, limit int) (int, string, error) {
			p, err := c.Participants.List(ctx, "standup", &ListParticipantsParams{Cursor: cursor, Limit: limit})
			if err != nil {
				return 0, "", err
			}
			return len(p.Data), p.NextCursor, nil
		},
		"listWebhookDeliveries": func(c *Client, cursor string, limit int) (int, string, error) {
			p, err := c.Webhooks.ListDeliveries(ctx, "wh_1", &ListDeliveriesParams{Cursor: cursor, Limit: limit})
			if err != nil {
				return 0, "", err
			}
			return len(p.Data), p.NextCursor, nil
		},
		"listEvents": func(c *Client, cursor string, limit int) (int, string, error) {
			p, err := c.Events.List(ctx, &ListEventsParams{Cursor: cursor, Limit: limit})
			if err != nil {
				return 0, "", err
			}
			return len(p.Data), p.NextCursor, nil
		},
		"listModerationIncidents": func(c *Client, cursor string, limit int) (int, string, error) {
			p, err := c.Moderation.ListIncidents(ctx, &ListIncidentsParams{Cursor: cursor, Limit: limit})
			if err != nil {
				return 0, "", err
			}
			return len(p.Data), p.NextCursor, nil
		},
	}
	ops := specPagedOperations(t, spec)
	if !slices.Contains(ops, "listParticipants") {
		t.Fatalf("parsed paged operations %v", ops)
	}
	for _, op := range ops {
		run, ok := paged[op]
		if !ok {
			t.Errorf("paginated operation %s has no paged method in the SDK", op)
			continue
		}
		s, c := newStub(t, reply{status: 200, body: `{"data":[],"nextCursor":"next"}`})
		n, next, err := run(c, "c1", 7)
		if err != nil || n != 0 || next != "next" {
			t.Errorf("%s: n=%d next=%q err=%v", op, n, next, err)
			continue
		}
		q, _ := url.ParseQuery(s.only().Query)
		if q.Get("cursor") != "c1" || q.Get("limit") != "7" {
			t.Errorf("%s: query %v does not carry cursor and limit", op, q)
		}
	}
}
