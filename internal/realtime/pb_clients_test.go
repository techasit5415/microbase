package realtime

import (
	"errors"
	"testing"
)

func TestPocketBaseClientSubscriptionsAndSecurity(t *testing.T) {
	hub := NewHub()
	sess, cleanup, err := hub.RegisterClient("10.0.0.1")
	if err != nil {
		t.Fatalf("register failed: %v", err)
	}
	defer cleanup()

	// Cross-IP hijacking must be rejected.
	if err := hub.SetSubscriptions(sess.ID, "10.0.0.2", []string{"bookings/*"}, nil); !errors.Is(err, ErrClientIPMismatch) {
		t.Fatalf("expected ErrClientIPMismatch, got %v", err)
	}

	// Valid owner IP succeeds.
	if err := hub.SetSubscriptions(sess.ID, "10.0.0.1", []string{"bookings/*", "requests/rec123?expand=user"}, "claims-obj"); err != nil {
		t.Fatalf("SetSubscriptions failed: %v", err)
	}

	topics, claims := sess.Snapshot()
	if claims != "claims-obj" {
		t.Fatalf("expected claims attached, got %v", claims)
	}
	if m := MatchingTopics(topics, "bookings", "any-id"); len(m) != 1 || m[0] != "bookings/*" {
		t.Fatalf("expected bookings/* match, got %v", m)
	}
	if m := MatchingTopics(topics, "requests", "rec123"); len(m) != 1 || m[0] != "requests/rec123?expand=user" {
		t.Fatalf("expected record topic match, got %v", m)
	}
	if m := MatchingTopics(topics, "requests", "other"); len(m) != 0 {
		t.Fatalf("expected no match for other record, got %v", m)
	}

	// Exceeding max subscriptions must fail.
	tooMany := make([]string, maxSubscriptionsPerClient+1)
	for i := range tooMany {
		tooMany[i] = "col/*"
	}
	if err := hub.SetSubscriptions(sess.ID, "10.0.0.1", tooMany, nil); !errors.Is(err, ErrTooManySubscriptions) {
		t.Fatalf("expected ErrTooManySubscriptions, got %v", err)
	}
}

func TestBroadcastAndPresence(t *testing.T) {
	hub := NewHub()
	sess, cleanup, err := hub.RegisterClient("127.0.0.1")
	if err != nil {
		t.Fatalf("register failed: %v", err)
	}
	defer cleanup()

	if err := hub.SetSubscriptions(sess.ID, "127.0.0.1", []string{"broadcast:room-1"}, nil); err != nil {
		t.Fatalf("subscribe failed: %v", err)
	}
	hub.PublishBroadcast(BroadcastMessage{
		Channel:  "room-1",
		Event:    "typing",
		Payload:  map[string]any{"user": "alice"},
		SenderID: "u1",
	})
	select {
	case msg := <-sess.Broadcasts:
		if msg.Channel != "room-1" || msg.Event != "typing" {
			t.Fatalf("unexpected broadcast: %+v", msg)
		}
	default:
		t.Fatal("expected broadcast message in channel")
	}

	hub.TrackPresence("room-1", "u1", map[string]any{"status": "online"})
	if list := hub.ListPresence("room-1"); len(list) != 1 || list["u1"]["status"] != "online" {
		t.Fatalf("unexpected presence state: %+v", list)
	}
	hub.UntrackPresence("room-1", "u1")
	if list := hub.ListPresence("room-1"); len(list) != 0 {
		t.Fatalf("expected empty presence after untrack, got %+v", list)
	}
}
