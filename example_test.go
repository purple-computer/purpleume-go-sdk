package purpleume_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"time"

	purpleume "github.com/purple-computer/purpleume-go-sdk"
)

// A made-up secret in the real format; yours comes from the dashboard.
const exampleSecret = "pum_sk_01JCM4T8Z2Q0V7N3K5R9XB6DYE_AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"

func ExampleTokenMinter_Mint() {
	minter := purpleume.NewTokenMinter(exampleSecret)
	token, err := minter.Mint(purpleume.TokenOptions{
		Room:     "standup",
		Identity: "user-42",
		Region:   "sjc",
		TTL:      10 * time.Minute,
		Name:     "Aiko",
	})
	if err != nil {
		log.Fatal(err)
	}
	// DecodeToken is for debugging only: it verifies nothing.
	decoded, _ := purpleume.DecodeToken(token)
	c := decoded.Claims
	fmt.Println(c.KeyID, c.Room, c.Identity, c.Region, c.Name, c.ExpiresAt-c.IssuedAt)
	// Output: key_01JCM4T8Z2Q0V7N3K5R9XB6DYE standup user-42 sjc Aiko 600
}

// A token for a WHIP encoder (OBS, GStreamer, FFmpeg): publish only, camera
// and microphone, valid for the length of the event.
func ExampleCreateToken_whip() {
	region := "sjc"
	token, err := purpleume.CreateToken(exampleSecret, purpleume.TokenOptions{
		Room:     "keynote",
		Identity: "studio-encoder",
		Region:   region,
		TTL:      4 * time.Hour,
		Grants: &purpleume.Grants{
			Publish:   purpleume.Ptr(true),
			Subscribe: purpleume.Ptr(false),
			Sources:   []purpleume.TrackSource{purpleume.SourceCamera, purpleume.SourceMicrophone},
		},
	})
	if err != nil {
		log.Fatal(err)
	}
	decoded, _ := purpleume.DecodeToken(token)
	fmt.Println("https://"+region+".rtc.purpleume.com/whip", decoded.Claims.Grants.Sources)
	// Output: https://sjc.rtc.purpleume.com/whip [camera microphone]
}

func ExampleTokenMinter_Mint_invalid() {
	_, err := purpleume.NewTokenMinter(exampleSecret).Mint(purpleume.TokenOptions{
		Room: "my room", Identity: "user-42", Region: "sjc",
	})
	var invalid *purpleume.ValidationError
	if errors.As(err, &invalid) {
		fmt.Println(invalid.Field)
	}
	// Output: room
}

func ExampleVerifyWebhook() {
	secret := "whsec_example"
	body := []byte(`{"id":"evt_01JCM4T8Z2Q0V7N3K5R9XB6DYE","type":"participant.left","created":1763164800,"region":"sjc","project":"prj_01JCM4T8Z2Q0V7N3K5R9XB6DYE","apiVersion":"2026-11-15","data":{"room":{"name":"standup","sid":"rm_1"},"participant":{"sid":"pa_1","identity":"user-42"},"reason":"kicked","durationSeconds":61}}`)
	// purpleUMe sends this header; SignWebhook builds one for tests.
	header := purpleume.SignWebhook(time.Now(), body, secret)

	ev, err := purpleume.VerifyWebhook(body, header, secret, nil)
	if err != nil {
		log.Fatal(err)
	}
	if ev.Type == purpleume.EventParticipantLeft {
		d, _ := ev.ParticipantData()
		fmt.Println(d.Participant.Identity, "left", d.Room.Name, "reason:", d.Reason)
	}

	_, err = purpleume.VerifyWebhook(append(body, ' '), header, secret, nil)
	fmt.Println(errors.Is(err, purpleume.ErrSignatureMismatch))
	// Output:
	// user-42 left standup reason: kicked
	// true
}

// Compiled, not run: it would call the real API.
func ExampleClient() {
	ctx := context.Background()
	client, err := purpleume.NewClient(os.Getenv("PURPLEUME_API_SECRET"))
	if err != nil {
		log.Fatal(err)
	}

	for room, err := range client.Rooms.ListAll(ctx, &purpleume.ListRoomsParams{Region: "sjc"}) {
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(room.Name, room.ParticipantCount)
	}

	err = client.Participants.Remove(ctx, "standup", "user-42", &purpleume.RemoveParticipantParams{Region: "sjc", Ban: true})
	var apiErr *purpleume.APIError
	switch {
	case errors.As(err, &apiErr) && apiErr.Code == purpleume.CodeNotFound:
		fmt.Println("not in the room")
	case errors.As(err, &apiErr):
		fmt.Println(apiErr.Code, apiErr.Status, apiErr.RequestID, apiErr.RetryAfter)
	case err != nil:
		log.Fatal(err)
	}
}

// Compiled, not run.
func ExampleWebhookHandler() {
	secret := os.Getenv("PURPLEUME_WEBHOOK_SECRET")
	http.Handle("POST /webhooks/purpleume", purpleume.WebhookHandler(secret,
		func(ctx context.Context, ev *purpleume.Event) error {
			switch ev.Type {
			case purpleume.EventModerationFlagged:
				d, err := ev.ModerationFlaggedData()
				if err != nil {
					return err
				}
				log.Println(d.Category, d.Score, d.Action)
			default:
				// Keep a default: new event types can appear.
			}
			return nil
		}, nil))
}

// Compiled, not run: verification inside your own handler.
func ExampleVerifyWebhook_handler() {
	secret := os.Getenv("PURPLEUME_WEBHOOK_SECRET")
	http.HandleFunc("POST /webhooks/purpleume", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			http.Error(w, "cannot read body", http.StatusBadRequest)
			return
		}
		ev, err := purpleume.VerifyWebhook(body, r.Header.Get(purpleume.SignatureHeader), secret, nil)
		switch {
		case errors.Is(err, purpleume.ErrWebhookSecret):
			http.Error(w, "receiver misconfigured", http.StatusInternalServerError)
			return
		case err != nil:
			http.Error(w, "invalid signature", http.StatusBadRequest)
			return
		}
		log.Println(ev.ID, ev.Type)
		w.WriteHeader(http.StatusNoContent)
	})
}
