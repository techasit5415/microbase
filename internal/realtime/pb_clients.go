package realtime

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	maxSubscriptionsPerClient = 64
	redisRealtimeChannel      = "microbase:realtime:v1"
)

var (
	ErrClientNotFound       = errors.New("realtime client not found")
	ErrClientIPMismatch     = errors.New("realtime client ownership mismatch")
	ErrTooManySubscriptions = errors.New("too many realtime subscriptions")
)

// BroadcastMessage is an ephemeral Supabase-style channel message (not persisted to DB).
type BroadcastMessage struct {
	Channel   string         `json:"channel"`
	Event     string         `json:"event"`
	Payload   map[string]any `json:"payload"`
	SenderID  string         `json:"sender_id,omitempty"`
	Timestamp time.Time      `json:"timestamp"`
}

// ClientSession represents an active PocketBase-compatible / Broadcast SSE client.
type ClientSession struct {
	ID          string
	IP          string
	Events      chan Event
	Broadcasts  chan BroadcastMessage
	mu          sync.RWMutex
	topics      []string
	claims      any
	presenceRef map[string]string // channel -> key
}

// Snapshot returns a safe copy of the client's current subscriptions and auth claims.
func (s *ClientSession) Snapshot() ([]string, any) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, len(s.topics))
	copy(out, s.topics)
	return out, s.claims
}

// SetInitialClaims attaches auth claims captured when GET /api/realtime opened.
func (s *ClientSession) SetInitialClaims(claims any) {
	s.mu.Lock()
	s.claims = claims
	s.mu.Unlock()
}

type redisWireEnvelope struct {
	Origin    string            `json:"origin"`
	Kind      string            `json:"kind"` // "record" | "broadcast"
	Event     *Event            `json:"event,omitempty"`
	Broadcast *BroadcastMessage `json:"broadcast,omitempty"`
}

func randomClientID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// AttachRedis enables multi-node realtime fanout via Redis Pub/Sub.
func (h *Hub) AttachRedis(ctx context.Context, rdb *redis.Client) {
	if rdb == nil {
		return
	}
	h.mu.Lock()
	h.redis = rdb
	if h.instanceID == "" {
		h.instanceID = randomClientID()
	}
	origin := h.instanceID
	h.mu.Unlock()

	sub := rdb.Subscribe(ctx, redisRealtimeChannel)
	go func() {
		defer sub.Close()
		ch := sub.Channel()
		for {
			select {
			case <-ctx.Done():
				return
			case msg, ok := <-ch:
				if !ok {
					return
				}
				var env redisWireEnvelope
				if err := json.Unmarshal([]byte(msg.Payload), &env); err != nil {
					continue
				}
				if env.Origin == origin {
					continue
				}
				switch env.Kind {
				case "record":
					if env.Event != nil {
						h.publishLocal(*env.Event)
					}
				case "broadcast":
					if env.Broadcast != nil {
						h.publishBroadcastLocal(*env.Broadcast)
					}
				}
			}
		}
	}()
}

// RegisterClient creates a PocketBase-compatible SSE client session with per-IP limits.
func (h *Hub) RegisterClient(ip string) (*ClientSession, func(), error) {
	h.mu.Lock()
	total := len(h.subscribers) + len(h.clients)
	if total >= maxTotalSubscribers {
		h.mu.Unlock()
		return nil, nil, ErrTooManyConnections
	}
	if ip != "" && h.ipCounts[ip] >= maxPerIPSubscribers {
		h.mu.Unlock()
		return nil, nil, ErrTooManyConnections
	}
	id := randomClientID()
	sess := &ClientSession{
		ID:          id,
		IP:          ip,
		Events:      make(chan Event, 32),
		Broadcasts:  make(chan BroadcastMessage, 32),
		presenceRef: make(map[string]string),
	}
	if h.clients == nil {
		h.clients = make(map[string]*ClientSession)
	}
	h.clients[id] = sess
	if ip != "" {
		h.ipCounts[ip]++
	}
	h.mu.Unlock()

	cleanup := func() {
		h.mu.Lock()
		if existing, ok := h.clients[id]; ok {
			delete(h.clients, id)
			if existing.IP != "" {
				h.ipCounts[existing.IP]--
				if h.ipCounts[existing.IP] <= 0 {
					delete(h.ipCounts, existing.IP)
				}
			}
			close(existing.Events)
			close(existing.Broadcasts)
		}
		h.mu.Unlock()
	}
	return sess, cleanup, nil
}

// SetSubscriptions updates a registered SSE client's topic list and auth claims.
// Caller IP must match the IP that opened the SSE stream to prevent session hijacking.
func (h *Hub) SetSubscriptions(clientID, callerIP string, topics []string, claims any) error {
	if len(topics) > maxSubscriptionsPerClient {
		return ErrTooManySubscriptions
	}
	h.mu.RLock()
	sess, ok := h.clients[clientID]
	h.mu.RUnlock()
	if !ok {
		return ErrClientNotFound
	}
	if sess.IP != "" && callerIP != "" && sess.IP != callerIP {
		return ErrClientIPMismatch
	}
	clean := make([]string, 0, len(topics))
	for _, t := range topics {
		t = strings.TrimSpace(t)
		if t != "" {
			clean = append(clean, t)
		}
	}
	sess.mu.Lock()
	sess.topics = clean
	if claims != nil {
		sess.claims = claims
	}
	sess.mu.Unlock()
	return nil
}

// MatchingTopics returns all subscribed topics that match a collection + recordID event.
func MatchingTopics(topics []string, collection, recordID string) []string {
	var matched []string
	for _, raw := range topics {
		base := raw
		if idx := strings.IndexByte(base, '?'); idx >= 0 {
			base = base[:idx]
		}
		if base == "*" || base == collection || base == collection+"/*" || (recordID != "" && base == collection+"/"+recordID) {
			matched = append(matched, raw)
		}
	}
	return matched
}

// MatchingBroadcastTopics returns all subscribed broadcast topics matching channel.
func MatchingBroadcastTopics(topics []string, channel string) []string {
	var matched []string
	target := "broadcast:" + channel
	for _, raw := range topics {
		if raw == target || raw == "broadcast:*" {
			matched = append(matched, raw)
		}
	}
	return matched
}

// PublishBroadcast sends an ephemeral message to broadcast:<channel> subscribers (and Redis if attached).
func (h *Hub) PublishBroadcast(msg BroadcastMessage) {
	if msg.Timestamp.IsZero() {
		msg.Timestamp = time.Now().UTC()
	}
	h.publishBroadcastLocal(msg)

	h.mu.RLock()
	rdb := h.redis
	origin := h.instanceID
	h.mu.RUnlock()
	if rdb != nil {
		if raw, err := json.Marshal(redisWireEnvelope{Origin: origin, Kind: "broadcast", Broadcast: &msg}); err == nil {
			_ = rdb.Publish(context.Background(), redisRealtimeChannel, raw).Err()
		}
	}
}

func (h *Hub) publishBroadcastLocal(msg BroadcastMessage) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, sess := range h.clients {
		topics, _ := sess.Snapshot()
		if len(MatchingBroadcastTopics(topics, msg.Channel)) == 0 {
			continue
		}
		select {
		case sess.Broadcasts <- msg:
		default:
		}
	}
}

// TrackPresence registers or updates an ephemeral presence state entry for a channel.
func (h *Hub) TrackPresence(channel, key string, state map[string]any) {
	h.mu.Lock()
	if h.presence == nil {
		h.presence = make(map[string]map[string]map[string]any)
	}
	if h.presence[channel] == nil {
		h.presence[channel] = make(map[string]map[string]any)
	}
	cp := make(map[string]any, len(state)+1)
	for k, v := range state {
		cp[k] = v
	}
	cp["updated_at"] = time.Now().UTC()
	h.presence[channel][key] = cp
	h.mu.Unlock()
}

// UntrackPresence removes a presence entry from a channel.
func (h *Hub) UntrackPresence(channel, key string) {
	h.mu.Lock()
	if chMap, ok := h.presence[channel]; ok {
		delete(chMap, key)
		if len(chMap) == 0 {
			delete(h.presence, channel)
		}
	}
	h.mu.Unlock()
}

// ListPresence returns a snapshot of all tracked presence entries for a channel.
func (h *Hub) ListPresence(channel string) map[string]map[string]any {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make(map[string]map[string]any)
	for k, v := range h.presence[channel] {
		cp := make(map[string]any, len(v))
		for fk, fv := range v {
			cp[fk] = fv
		}
		out[k] = cp
	}
	return out
}
