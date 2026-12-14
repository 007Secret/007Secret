package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/007Secret/007Secret/config"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

const (
	maxSignalingRooms        = 10000
	maxSignalingConnsPerIP   = 10
	maxSignalingSession      = 30 * time.Minute
	signalingWriteTimeout    = 10 * time.Second
	signalingAuthReadTimeout = 10 * time.Second
	signalingPongTimeout     = 60 * time.Second

	roleSender   = "sender"
	roleReceiver = "receiver"

	signalTypeAuth      = "auth"
	signalTypeOffer     = "offer"
	signalTypeAnswer    = "answer"
	signalTypeCandidate = "candidate"
	signalTypeReady     = "ready"
)

type addPeerStatus int

const (
	peerAdded addPeerStatus = iota
	peerRoleTaken
	peerCapacityExceeded
)

type signalingMessage struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

// authMessage is the first frame a peer sends so the extraction code stays out
// of the WebSocket URL (and therefore out of proxy / access logs).
type authMessage struct {
	Type     string `json:"type"`
	Key      string `json:"key"`
	Password string `json:"password"`
	Role     string `json:"role"`
}

type signalingRoom struct {
	sender        *websocket.Conn
	receiver      *websocket.Conn
	receiverReady bool
	writeMu       sync.Mutex
}

type SignalingHub struct {
	mu             sync.Mutex
	rooms          map[string]*signalingRoom
	ipConns        map[string]int
	upgrader       websocket.Upgrader
	pingInterval   time.Duration
	maxConnsPerIP  int
	maxRooms       int
	sessionTimeout time.Duration
}

func NewSignalingHub() *SignalingHub {
	return &SignalingHub{
		rooms:          make(map[string]*signalingRoom),
		ipConns:        make(map[string]int),
		pingInterval:   20 * time.Second,
		maxConnsPerIP:  maxSignalingConnsPerIP,
		maxRooms:       maxSignalingRooms,
		sessionTimeout: maxSignalingSession,
		upgrader: websocket.Upgrader{
			CheckOrigin: checkWebSocketOrigin,
		},
	}
}

// checkWebSocketOrigin enforces same-origin for browser WebSocket handshakes
// (while still honoring explicit CORS_ALLOW_ORIGINS and non-browser clients
// that omit Origin).
func checkWebSocketOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Host == "" {
		return false
	}
	if strings.EqualFold(parsed.Host, r.Host) {
		return true
	}
	for _, allowed := range config.AppConfig.CORSAllowOrigins {
		if strings.EqualFold(allowed, origin) {
			return true
		}
	}
	return false
}

func hashRoomKey(key, password string) string {
	h := sha256.New()
	h.Write([]byte("007secret:signal:"))
	h.Write([]byte(key))
	h.Write([]byte{0})
	h.Write([]byte(password))
	return hex.EncodeToString(h.Sum(nil))
}

func (h *SignalingHub) acquireIPSlot(ipKey string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ipConns[ipKey] >= h.maxConnsPerIP {
		return false
	}
	h.ipConns[ipKey]++
	return true
}

func (h *SignalingHub) releaseIPSlot(ipKey string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ipConns[ipKey] <= 1 {
		delete(h.ipConns, ipKey)
		return
	}
	h.ipConns[ipKey]--
}

func (h *SignalingHub) Handle(c *gin.Context) {
	ipKey := normalizeRateLimitIP(c.ClientIP())
	if !h.acquireIPSlot(ipKey) {
		c.AbortWithStatusJSON(http.StatusTooManyRequests, ErrorResponse{Error: "Too many active signaling connections"})
		return
	}
	defer h.releaseIPSlot(ipKey)

	connection, err := h.upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return
	}

	// Cap the frame size before any authentication so an unauthenticated peer
	// cannot exhaust server memory with an oversized frame. 64 KiB comfortably
	// fits auth and SDP signal frames.
	connection.SetReadLimit(64 * 1024)

	// The extraction code is never placed in the URL; the peer must authenticate
	// in its first frame so credentials do not appear in logs or browser history.
	_ = connection.SetReadDeadline(time.Now().Add(signalingAuthReadTimeout))
	_, authPayload, err := connection.ReadMessage()
	if err != nil {
		_ = connection.Close()
		return
	}
	var auth authMessage
	if err := json.Unmarshal(authPayload, &auth); err != nil ||
		auth.Type != signalTypeAuth ||
		auth.Key == "" || len(auth.Key) > maxCredentialLength ||
		auth.Password == "" || len(auth.Password) > maxCredentialLength ||
		(auth.Role != roleSender && auth.Role != roleReceiver) {
		_ = connection.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "invalid signaling auth"), time.Now().Add(time.Second))
		_ = connection.Close()
		return
	}

	roomKey := hashRoomKey(auth.Key, auth.Password)
	role := auth.Role
	room, receiverReady, status := h.addPeer(roomKey, role, connection)
	if status != peerAdded {
		reason := "role already connected"
		if status == peerCapacityExceeded {
			reason = "signaling capacity exceeded"
		}
		_ = connection.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.ClosePolicyViolation, reason), time.Now().Add(time.Second))
		_ = connection.Close()
		return
	}

	// Browser WebSockets answer ping frames automatically. Keep an idle sender's
	// connection alive through reverse proxies while it waits for the recipient,
	// up to sessionTimeout so abandoned rooms cannot stay open forever.
	_ = connection.SetReadDeadline(time.Now().Add(signalingPongTimeout))
	connection.SetPongHandler(func(string) error {
		return connection.SetReadDeadline(time.Now().Add(signalingPongTimeout))
	})
	heartbeatDone := make(chan struct{})
	go func() {
		ticker := time.NewTicker(h.pingInterval)
		defer ticker.Stop()
		sessionTimer := time.NewTimer(h.sessionTimeout)
		defer sessionTimer.Stop()
		for {
			select {
			case <-heartbeatDone:
				return
			case <-sessionTimer.C:
				_ = connection.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "signaling session expired"), time.Now().Add(time.Second))
				_ = connection.Close()
				return
			case <-ticker.C:
				if err := connection.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second)); err != nil {
					_ = connection.Close()
					return
				}
			}
		}
	}()
	defer close(heartbeatDone)
	if role == roleSender && receiverReady {
		h.write(room, connection, []byte(`{"type":"ready"}`))
	}
	defer func() {
		h.removePeer(roomKey, role, connection)
		_ = connection.Close()
	}()

	for {
		messageType, message, err := connection.ReadMessage()
		if err != nil {
			return
		}
		if messageType != websocket.TextMessage {
			continue
		}

		var signal signalingMessage
		if err := json.Unmarshal(message, &signal); err != nil || !isSignalType(signal.Type) || (signal.Type != signalTypeReady && len(signal.Payload) == 0) {
			continue
		}
		if signal.Type == signalTypeReady && role != roleReceiver {
			continue
		}
		h.forward(roomKey, role, signal.Type, message)
	}
}

func isSignalType(messageType string) bool {
	return messageType == signalTypeOffer || messageType == signalTypeAnswer || messageType == signalTypeCandidate || messageType == signalTypeReady
}

func (h *SignalingHub) addPeer(roomKey, role string, connection *websocket.Conn) (*signalingRoom, bool, addPeerStatus) {
	h.mu.Lock()
	defer h.mu.Unlock()

	room := h.rooms[roomKey]
	if room == nil {
		if len(h.rooms) >= h.maxRooms {
			return nil, false, peerCapacityExceeded
		}
		room = &signalingRoom{}
		h.rooms[roomKey] = room
	}
	if role == roleSender {
		if room.sender != nil {
			return nil, false, peerRoleTaken
		}
		room.sender = connection
		return room, room.receiverReady, peerAdded
	}
	if room.receiver != nil {
		return nil, false, peerRoleTaken
	}
	room.receiver = connection
	return room, false, peerAdded
}

func (h *SignalingHub) removePeer(roomKey, role string, connection *websocket.Conn) {
	h.mu.Lock()
	defer h.mu.Unlock()

	room := h.rooms[roomKey]
	if room == nil {
		return
	}
	if role == roleSender && room.sender == connection {
		room.sender = nil
	}
	if role == roleReceiver && room.receiver == connection {
		room.receiver = nil
		room.receiverReady = false
	}
	if room.sender == nil && room.receiver == nil {
		delete(h.rooms, roomKey)
	}
}

func (h *SignalingHub) forward(roomKey, role, signalType string, message []byte) {
	h.mu.Lock()
	room := h.rooms[roomKey]
	if room == nil {
		h.mu.Unlock()
		return
	}
	if signalType == signalTypeReady {
		room.receiverReady = true
	}
	var peer *websocket.Conn
	if role == roleSender {
		peer = room.receiver
	} else {
		peer = room.sender
	}
	h.mu.Unlock()
	if peer != nil {
		h.write(room, peer, message)
	}
}

func (h *SignalingHub) write(room *signalingRoom, peer *websocket.Conn, message []byte) {
	room.writeMu.Lock()
	defer room.writeMu.Unlock()
	_ = peer.SetWriteDeadline(time.Now().Add(signalingWriteTimeout))
	if err := peer.WriteMessage(websocket.TextMessage, message); err != nil {
		_ = peer.Close()
	}
}
