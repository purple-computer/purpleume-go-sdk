// A token server and a webhook receiver on net/http.
//
//	PURPLEUME_API_SECRET=pum_sk_... PURPLEUME_WEBHOOK_SECRET=whsec_... go run ./examples/server
//
//	GET  /token?room=standup&identity=user-42   -> {"token": "...", "region": "global"}   (for the browser SDK)
//	GET  /whip-token?room=standup&identity=obs  -> {"token": "...", "url": "https://global.rtc.purpleume.com/whip"}
//	POST /webhooks/purpleume                    <- purpleUMe delivers events here
//
// In a real application, authenticate the caller of /token and /whip-token
// and decide the room and identity yourself: whoever gets a token can join.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"sync"
	"time"

	purpleume "github.com/purple-computer/purpleume-go-sdk"
)

func main() {
	apiSecret := os.Getenv("PURPLEUME_API_SECRET")
	webhookSecret := os.Getenv("PURPLEUME_WEBHOOK_SECRET")
	if apiSecret == "" || webhookSecret == "" {
		log.Fatal("Set PURPLEUME_API_SECRET and PURPLEUME_WEBHOOK_SECRET.")
	}
	region := os.Getenv("PURPLEUME_REGION")
	if region == "" {
		region = purpleume.DefaultRegion
	}
	addr := os.Getenv("ADDR")
	if addr == "" {
		addr = "localhost:3000"
	}

	// Signing is local: no request to purpleUMe is made when a token is minted.
	minter := purpleume.NewTokenMinter(apiSecret)
	if minter.KeyID() == "" {
		log.Fatal("PURPLEUME_API_SECRET is not an API key secret (pum_sk_...).")
	}

	mux := http.NewServeMux()

	mux.HandleFunc("GET /token", func(w http.ResponseWriter, r *http.Request) {
		token, err := minter.Mint(purpleume.TokenOptions{
			Room:     r.URL.Query().Get("room"),
			Identity: r.URL.Query().Get("identity"),
			Region:   region,
			// Long enough to join; a participant who joined is not disconnected at expiry.
			TTL: 10 * time.Minute,
		})
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"token": token, "region": region})
	})

	mux.HandleFunc("GET /whip-token", func(w http.ResponseWriter, r *http.Request) {
		// The token is the stream key of a WHIP encoder (OBS, GStreamer,
		// FFmpeg). It is checked on every (re)connect, so it must outlive the
		// stream: event length plus a margin, 24 hours at most.
		token, err := minter.Mint(purpleume.TokenOptions{
			Room:     r.URL.Query().Get("room"),
			Identity: r.URL.Query().Get("identity"),
			Region:   region,
			TTL:      4 * time.Hour,
			Name:     "Studio encoder",
			Grants: &purpleume.Grants{
				Publish:   purpleume.Ptr(true),
				Subscribe: purpleume.Ptr(false),
				Sources:   []purpleume.TrackSource{purpleume.SourceCamera, purpleume.SourceMicrophone},
			},
		})
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"token": token, "url": "https://" + region + ".rtc.purpleume.com/whip"})
	})

	// Deliveries can repeat; remember the ids already handled. Use your
	// database in production (a unique index on the event id is enough).
	var (
		mu   sync.Mutex
		seen = map[string]bool{}
	)
	// WebhookHandler reads the raw body, verifies Purpleume-Signature and
	// answers 204 / 400 / 500 for us.
	mux.Handle("POST /webhooks/purpleume", purpleume.WebhookHandler(webhookSecret, func(ctx context.Context, ev *purpleume.Event) error {
		mu.Lock()
		dup := seen[ev.ID]
		seen[ev.ID] = true
		mu.Unlock()
		if dup {
			return nil
		}
		return handleEvent(ev)
	}, nil))

	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	log.Printf("listening on http://%s", addr)
	log.Fatal(srv.ListenAndServe())
}

// handleEvent must return quickly: a delivery has to be answered within 10
// seconds. Queue slow work instead of doing it here.
func handleEvent(ev *purpleume.Event) error {
	switch ev.Type {
	case purpleume.EventParticipantJoined, purpleume.EventParticipantLeft:
		d, err := ev.ParticipantData()
		if err != nil {
			return err
		}
		log.Printf("%s: %s in %s %s", ev.Type, d.Participant.Identity, d.Room.Name, d.Reason)
	case purpleume.EventRoomFinished:
		d, err := ev.RoomData()
		if err != nil {
			return err
		}
		if d.Usage != nil {
			log.Printf("room %s finished: %d participant minutes", d.Room.Name, d.Usage.ParticipantMinutes)
		}
	case purpleume.EventModerationFlagged:
		d, err := ev.ModerationFlaggedData()
		if err != nil {
			return err
		}
		log.Printf("flagged %s (%.2f) in %s: %s", d.Category, d.Score, d.Room.Name, d.Action)
	case purpleume.EventWebhookTest:
		log.Printf("test event received")
	default:
		// Other types, including ones added after this SDK was released.
		log.Printf("event %s", ev.Type)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, err error) {
	var invalid *purpleume.ValidationError
	if errors.As(err, &invalid) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": invalid.Error()})
		return
	}
	log.Printf("mint: %v", err)
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
}
