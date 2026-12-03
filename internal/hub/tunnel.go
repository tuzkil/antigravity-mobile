package hub

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"time"

	"antigravity-mobile/internal/auth"
	"antigravity-mobile/internal/proxy"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"
)

const (
	// TunnelPath is the Hub WebSocket endpoint that accepts reverse yamux node tunnels.
	TunnelPath = "/api/v1/hub/tunnel"

	// TransportLAN marks a direct LAN-reachable node.
	TransportLAN = "lan"

	// TransportTunnel marks a node reachable via a reverse WSS/yamux tunnel.
	TransportTunnel = "tunnel"

	// TunnelHostSuffix is the virtual internal hostname suffix dialed for reverse-tunneled nodes.
	TunnelHostSuffix = ".tunnel.mgy.local"

	// HeaderHubSecret carries the cluster shared secret on reverse-tunnel handshakes.
	HeaderHubSecret = "X-Mgy-Hub-Secret"
	// HeaderHubJoinCode carries the interactive join code on reverse-tunnel handshakes.
	HeaderHubJoinCode = "X-Mgy-Hub-Join-Code"
	// HeaderHubEnrollToken carries a short-lived single-use enrollment token on reverse-tunnel handshakes.
	HeaderHubEnrollToken = "X-Mgy-Hub-Enroll-Token"
	// HeaderHubNodeName carries the node's display name during tunnel handshake.
	HeaderHubNodeName = "X-Mgy-Hub-Node-Name"
	// HeaderHubNodeOS carries the node's runtime OS during tunnel handshake.
	HeaderHubNodeOS = "X-Mgy-Hub-Node-Os"
	// HeaderHubNodeVersion carries the node binary version during tunnel handshake.
	HeaderHubNodeVersion = "X-Mgy-Hub-Node-Version"

	// Response metadata headers echoed back to tunnel nodes upon successful upgrade.
	headerTunnelHubID     = "X-Mgy-Hub-Id"
	headerTunnelHubName   = "X-Mgy-Hub-Name"
	headerTunnelNodeToken = "X-Mgy-Hub-Assigned-Token"

	tunnelWSMaxFrameBytes = 4 << 20 // 4 MiB; yamux frames are <= 256 KiB + 12 B header
	authFailWindow        = 5 * time.Minute
	authFailMaxAttempts   = 10
	authFailMaxEntries    = 10000
)

var tunnelWSUpgrader = websocket.Upgrader{
	ReadBufferSize:    65536,
	WriteBufferSize:   65536,
	HandshakeTimeout:  10 * time.Second,
	EnableCompression: false,
	// Strict non-browser gate: Go node tunnel clients never send an Origin or browser Fetch headers.
	CheckOrigin: func(r *http.Request) bool {
		return strings.TrimSpace(r.Header.Get("Origin")) == "" && !proxy.HasBrowserFingerprint(r)
	},
}

// TunnelHostForNode returns the virtual internal hostname used to address a tunneled node.
func TunnelHostForNode(nodeID string) string {
	return SanitizeNodeID(nodeID) + TunnelHostSuffix
}

// TunnelBaseURL returns the canonical internal base URL for a reverse-tunneled node.
func TunnelBaseURL(nodeID string) string {
	return "http://" + TunnelHostForNode(nodeID)
}

// ParseTunnelHost extracts nodeID if hostOrAddr targets a virtual tunnel node host.
func ParseTunnelHost(hostOrAddr string) (string, bool) {
	host := strings.TrimSpace(hostOrAddr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(strings.ToLower(host), "[]")
	if !strings.HasSuffix(host, TunnelHostSuffix) {
		return "", false
	}
	id := strings.TrimSuffix(host, TunnelHostSuffix)
	if id == "" {
		return "", false
	}
	return id, true
}

// NormalizeHubHTTPURL converts http(s)/ws(s) Hub URLs into a normalized http(s) base URL.
func NormalizeHubHTTPURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.TrimSuffix(strings.TrimRight(s, "/"), TunnelPath)
	u, err := url.Parse(s)
	if err != nil {
		return strings.TrimRight(s, "/")
	}
	switch strings.ToLower(u.Scheme) {
	case "ws":
		u.Scheme = "http"
	case "wss":
		u.Scheme = "https"
	}
	u.RawQuery = ""
	u.Fragment = ""
	return strings.TrimRight(u.String(), "/")
}

// NormalizeHubTunnelURL converts an http(s)/ws(s) Hub URL into its reverse-tunnel WebSocket endpoint URL.
func NormalizeHubTunnelURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil {
		return strings.TrimRight(s, "/") + TunnelPath
	}
	switch strings.ToLower(u.Scheme) {
	case "https", "wss":
		u.Scheme = "wss"
	default:
		u.Scheme = "ws"
	}
	p := strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(p, TunnelPath) {
		u.Path = p + TunnelPath
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

// IsRemoteHubURL reports whether raw points to an external/TLS Hub rather than a plain LAN HTTP host.
func IsRemoteHubURL(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "https" || scheme == "wss" {
		return true
	}
	host := strings.ToLower(strings.Trim(u.Hostname(), "[]"))
	if host == "localhost" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".localhost") {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return !ip.IsLoopback() && !ip.IsPrivate() && !ip.IsLinkLocalUnicast()
	}
	return true
}

func tunnelYamuxConfig() *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.EnableKeepAlive = true
	cfg.KeepAliveInterval = 20 * time.Second
	cfg.ConnectionWriteTimeout = 15 * time.Second
	cfg.LogOutput = io.Discard
	return cfg
}

// wsNetConn adapts a gorilla *websocket.Conn into a stream-oriented net.Conn for yamux.
type wsNetConn struct {
	conn    *websocket.Conn
	readMu  sync.Mutex
	reader  io.Reader
	writeMu sync.Mutex
}

func newWSNetConn(conn *websocket.Conn) *wsNetConn {
	return &wsNetConn{conn: conn}
}

func (c *wsNetConn) Read(p []byte) (int, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	for {
		if c.reader == nil {
			mt, r, err := c.conn.NextReader()
			if err != nil {
				return 0, err
			}
			if mt != websocket.BinaryMessage && mt != websocket.TextMessage {
				continue
			}
			c.reader = r
		}
		n, err := c.reader.Read(p)
		if err == io.EOF {
			c.reader = nil
			if n > 0 {
				return n, nil
			}
			continue
		}
		return n, err
	}
}

func (c *wsNetConn) Write(p []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.conn.WriteMessage(websocket.BinaryMessage, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *wsNetConn) Close() error         { return c.conn.Close() }
func (c *wsNetConn) LocalAddr() net.Addr  { return c.conn.LocalAddr() }
func (c *wsNetConn) RemoteAddr() net.Addr { return c.conn.RemoteAddr() }
func (c *wsNetConn) SetDeadline(t time.Time) error {
	_ = c.conn.SetReadDeadline(t)
	return c.conn.SetWriteDeadline(t)
}
func (c *wsNetConn) SetReadDeadline(t time.Time) error  { return c.conn.SetReadDeadline(t) }
func (c *wsNetConn) SetWriteDeadline(t time.Time) error { return c.conn.SetWriteDeadline(t) }

type tunnelEntry struct {
	sess *yamux.Session
	conn *websocket.Conn
}

type authFailEntry struct {
	count     int
	windowEnd time.Time
}

type authFailTracker struct {
	mu      sync.Mutex
	entries map[string]authFailEntry
	window  time.Duration
	maxFail int
}

func newAuthFailTracker(window time.Duration, maxFail int) *authFailTracker {
	return &authFailTracker{
		entries: make(map[string]authFailEntry),
		window:  window,
		maxFail: maxFail,
	}
}

func (t *authFailTracker) isThrottled(key string) bool {
	if t == nil || key == "" {
		return false
	}
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.entries[key]
	if !ok {
		return false
	}
	if !now.Before(e.windowEnd) {
		delete(t.entries, key)
		return false
	}
	return e.count >= t.maxFail
}

func (t *authFailTracker) recordFailure(key string) bool {
	if t == nil || key == "" {
		return false
	}
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, exists := t.entries[key]; !exists && len(t.entries) >= authFailMaxEntries {
		for k, v := range t.entries {
			if !now.Before(v.windowEnd) {
				delete(t.entries, k)
			}
		}
		if len(t.entries) >= authFailMaxEntries {
			for k := range t.entries {
				delete(t.entries, k)
				break
			}
		}
	}
	e, ok := t.entries[key]
	if !ok || !now.Before(e.windowEnd) {
		e = authFailEntry{count: 1, windowEnd: now.Add(t.window)}
	} else {
		e.count++
	}
	t.entries[key] = e
	return e.count >= t.maxFail
}

func (t *authFailTracker) clear(key string) {
	if t == nil || key == "" {
		return
	}
	t.mu.Lock()
	delete(t.entries, key)
	t.mu.Unlock()
}

// tunnelRegistry manages live reverse yamux sessions indexed by nodeID.
type tunnelRegistry struct {
	mu        sync.RWMutex
	sessions  map[string]tunnelEntry
	rl        *auth.RateLimiter
	authFails *authFailTracker
}

func newTunnelRegistry() *tunnelRegistry {
	return &tunnelRegistry{
		sessions:  make(map[string]tunnelEntry),
		rl:        auth.NewRateLimiter(),
		authFails: newAuthFailTracker(authFailWindow, authFailMaxAttempts),
	}
}

func (r *tunnelRegistry) isAuthThrottled(rateKey string) bool {
	if r == nil || r.authFails == nil {
		return false
	}
	return r.authFails.isThrottled(rateKey)
}

func (r *tunnelRegistry) recordAuthFailure(rateKey string) bool {
	if r == nil || r.authFails == nil {
		return false
	}
	return r.authFails.recordFailure(rateKey)
}

func (r *tunnelRegistry) clearAuthFailure(rateKey string) {
	if r == nil || r.authFails == nil {
		return
	}
	r.authFails.clear(rateKey)
}

func tunnelKey(nodeID string) string {
	return strings.ToLower(strings.TrimSpace(nodeID))
}

func (r *tunnelRegistry) Attach(nodeID string, sess *yamux.Session, conn *websocket.Conn) {
	key := tunnelKey(nodeID)
	r.mu.Lock()
	prev, hadPrev := r.sessions[key]
	r.sessions[key] = tunnelEntry{sess: sess, conn: conn}
	r.mu.Unlock()
	if hadPrev {
		if prev.sess != nil {
			_ = prev.sess.Close()
		}
		if prev.conn != nil {
			_ = prev.conn.Close()
		}
	}
}

func (r *tunnelRegistry) Detach(nodeID string, sess *yamux.Session) bool {
	key := tunnelKey(nodeID)
	r.mu.Lock()
	defer r.mu.Unlock()
	cur, ok := r.sessions[key]
	if !ok || cur.sess != sess {
		return false
	}
	delete(r.sessions, key)
	return true
}

func (r *tunnelRegistry) Disconnect(nodeID string) bool {
	if r == nil {
		return false
	}
	key := tunnelKey(nodeID)
	r.mu.Lock()
	cur, ok := r.sessions[key]
	if ok {
		delete(r.sessions, key)
	}
	r.mu.Unlock()
	if !ok {
		return false
	}
	if cur.sess != nil {
		_ = cur.sess.Close()
	}
	if cur.conn != nil {
		_ = cur.conn.Close()
	}
	return true
}

func (r *tunnelRegistry) IsConnected(nodeID string) bool {
	if r == nil {
		return false
	}
	key := tunnelKey(nodeID)
	r.mu.RLock()
	entry, ok := r.sessions[key]
	r.mu.RUnlock()
	return ok && entry.sess != nil && !entry.sess.IsClosed()
}

func (r *tunnelRegistry) OpenStream(ctx context.Context, nodeID string) (net.Conn, error) {
	if r == nil {
		return nil, fmt.Errorf("tunnel registry unavailable")
	}
	key := tunnelKey(nodeID)
	r.mu.RLock()
	entry, ok := r.sessions[key]
	r.mu.RUnlock()
	if !ok || entry.sess == nil || entry.sess.IsClosed() {
		return nil, fmt.Errorf("node %s reverse tunnel disconnected", nodeID)
	}

	type streamRes struct {
		conn net.Conn
		err  error
	}
	ch := make(chan streamRes, 1)
	go func() {
		s, err := entry.sess.Open()
		ch <- streamRes{conn: s, err: err}
	}()

	select {
	case res := <-ch:
		return res.conn, res.err
	case <-ctx.Done():
		go func() {
			if res := <-ch; res.conn != nil {
				_ = res.conn.Close()
			}
		}()
		return nil, ctx.Err()
	}
}

func (r *tunnelRegistry) CloseAll() {
	if r == nil {
		return
	}
	if r.rl != nil {
		r.rl.Close()
	}
	r.mu.Lock()
	all := make([]tunnelEntry, 0, len(r.sessions))
	for id, entry := range r.sessions {
		all = append(all, entry)
		delete(r.sessions, id)
	}
	r.mu.Unlock()
	for _, entry := range all {
		if entry.sess != nil {
			_ = entry.sess.Close()
		}
		if entry.conn != nil {
			_ = entry.conn.Close()
		}
	}
}

// dialTunnelOrDirect routes virtual *.tunnel.mgy.local addresses through active yamux sessions,
// falling back to baseDialer for regular LAN TCP connections.
func (h *Hub) dialTunnelOrDirect(baseDialer *net.Dialer) func(ctx context.Context, network, addr string) (net.Conn, error) {
	if baseDialer == nil {
		baseDialer = &net.Dialer{Timeout: DefaultProbeTimeout, KeepAlive: 30 * time.Second}
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if nodeID, ok := ParseTunnelHost(addr); ok {
			return h.tunnels.OpenStream(ctx, nodeID)
		}
		return baseDialer.DialContext(ctx, network, addr)
	}
}

// HandleTunnel accepts inbound reverse WSS/yamux connections at GET /api/v1/hub/tunnel from mgy node agents.
func (h *Hub) HandleTunnel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if strings.TrimSpace(r.Header.Get("Origin")) != "" || proxy.HasBrowserFingerprint(r) {
		writeJSONError(w, http.StatusForbidden, "browser requests are not allowed on node tunnel")
		return
	}

	clientIP := auth.ExtractClientIP(r)
	rateKey := auth.RateLimitKeyIP(clientIP)
	if h.tunnels != nil && h.tunnels.rl != nil && !h.tunnels.rl.Allow("tunnel_ip:"+rateKey, 30, time.Minute) {
		w.Header().Set("Retry-After", "60")
		writeJSONError(w, http.StatusTooManyRequests, "too many tunnel connection attempts")
		return
	}
	if h.tunnels != nil && h.tunnels.isAuthThrottled(rateKey) {
		w.Header().Set("Retry-After", "300")
		writeJSONError(w, http.StatusTooManyRequests, "too many failed tunnel authentication attempts")
		return
	}

	reqNodeID := SanitizeNodeID(r.Header.Get(HeaderHubNodeID))
	reqName := strings.TrimSpace(r.Header.Get(HeaderHubNodeName))
	reqOS := strings.TrimSpace(r.Header.Get(HeaderHubNodeOS))
	reqVersion := strings.TrimSpace(r.Header.Get(HeaderHubNodeVersion))

	token := strings.TrimSpace(r.Header.Get(HeaderHubToken))
	if token == "" {
		if authHdr := r.Header.Get("Authorization"); strings.HasPrefix(strings.ToLower(authHdr), "bearer ") {
			token = strings.TrimSpace(authHdr[7:])
		}
	}
	secret := strings.TrimSpace(r.Header.Get(HeaderHubSecret))
	joinCode := strings.TrimSpace(r.Header.Get(HeaderHubJoinCode))
	enrollToken := strings.TrimSpace(r.Header.Get(HeaderHubEnrollToken))
	isDirectLAN := isDirectLANOrLoopback(r)

	var cfg NodeConfig
	if explicitEnroll := ExtractExplicitEnrollToken(enrollToken, secret, joinCode); explicitEnroll != "" {
		var (
			status    int
			errMsg    string
			throttled bool
		)
		cfg, status, errMsg, throttled = h.authenticateExplicitEnroll(explicitEnrollParams{
			EnrollToken:  explicitEnroll,
			ReqNodeID:    reqNodeID,
			ReqName:      reqName,
			ReqOS:        reqOS,
			ReqVersion:   reqVersion,
			ReqToken:     token,
			Transport:    TransportTunnel,
			IsTunnelDial: true,
			ClientIP:     clientIP,
			RecordFailure: func() bool {
				slog.Warn("[HubTunnel] Rejected unauthorized enroll tunnel connection", "ip", clientIP, "node_id", reqNodeID)
				return h.tunnels != nil && h.tunnels.recordAuthFailure(rateKey)
			},
			ClearFailure: func() {
				if h.tunnels != nil {
					h.tunnels.clearAuthFailure(rateKey)
				}
			},
		})
		if status != 0 {
			if throttled {
				w.Header().Set("Retry-After", "300")
			}
			writeJSONError(w, status, errMsg)
			return
		}
	} else if node, ok := h.store.ValidateNodeToken(token); ok {
		if reqNodeID != "" && !strings.EqualFold(reqNodeID, node.ID) {
			if h.tunnels != nil {
				h.tunnels.recordAuthFailure(rateKey)
			}
			slog.Warn("[HubTunnel] Rejected tunnel connection with mismatched node_id for token", "ip", clientIP, "req_node_id", reqNodeID, "token_node_id", node.ID)
			writeJSONError(w, http.StatusForbidden, "node_id does not match node token")
			return
		}
		if !node.Enabled {
			slog.Warn("[HubTunnel] Rejected tunnel connection for disabled node", "ip", clientIP, "node_id", node.ID)
			writeJSONError(w, http.StatusForbidden, "node is disabled")
			return
		}
		if h.tunnels != nil {
			h.tunnels.clearAuthFailure(rateKey)
		}
		cfg = node
		changed := false
		if IsLegacyDerivedNodeToken(cfg.Token, h.store.Secret(), cfg.ID) {
			cfg.Token = MintRandomNodeToken()
			changed = true
			slog.Info("[HubTunnel] Rotated legacy derived node token to independent random token", "node_id", cfg.ID)
		}
		if cfg.Transport != TransportTunnel {
			cfg.Transport = TransportTunnel
			changed = true
		}
		wantBase := TunnelBaseURL(cfg.ID)
		if cfg.BaseURL != wantBase {
			cfg.BaseURL = wantBase
			changed = true
		}
		if reqName != "" && cfg.Name != reqName {
			cfg.Name = reqName
			changed = true
		}
		if reqOS != "" && cfg.OS != reqOS {
			cfg.OS = reqOS
			changed = true
		}
		if reqVersion != "" && cfg.Version != reqVersion {
			cfg.Version = reqVersion
			changed = true
		}
		if changed {
			if updated, err := h.store.UpsertNode(cfg); err == nil {
				cfg = updated
			}
		}
	} else if joinRes, ok := h.store.AuthorizeJoinRequest(secret, joinCode, "", reqNodeID, isDirectLAN); ok {
		nodeID := reqNodeID
		if joinRes.Ticket != nil && joinRes.Ticket.NodeID != "" {
			nodeID = joinRes.Ticket.NodeID
		}
		if nodeID == "" || strings.EqualFold(nodeID, LocalNodeID) {
			nodeID = SanitizeNodeID(reqName)
		}
		if nodeID == "" || strings.EqualFold(nodeID, LocalNodeID) {
			if joinRes.Ticket != nil && joinRes.Ticket.NodeName != "" {
				nodeID = SanitizeNodeID(joinRes.Ticket.NodeName)
			}
		}
		if nodeID == "" || strings.EqualFold(nodeID, LocalNodeID) {
			nodeID = "node-" + randomHex(4)
		}
		var preSeeded *NodeConfig
		if existing, exists := h.findNodeByID(nodeID); exists {
			if !existing.Enabled {
				slog.Warn("[HubTunnel] Rejected tunnel connection for disabled node", "ip", clientIP, "node_id", existing.ID)
				writeJSONError(w, http.StatusForbidden, "node is disabled")
				return
			}
			if existing.PendingEnroll {
				slog.Warn("[HubTunnel] Rejected tunnel connection for revoked node without node-pinned ticket", "ip", clientIP, "node_id", existing.ID)
				writeJSONError(w, http.StatusForbidden, "node token revoked; re-enroll with a node-pinned ticket")
				return
			}
			if existing.Token != "" {
				slog.Warn("[HubTunnel] Rejected tunnel takeover attempt without matching node token", "ip", clientIP, "node_id", existing.ID)
				writeJSONError(w, http.StatusConflict, "node_id already registered; matching node_token required")
				return
			}
			// Pre-seeded policy entry in hub_nodes.json (Token == "" && !PendingEnroll): allow first-time authenticated enrollment
			// while preserving its ReadOnly and DenyPaths policy.
			nodeID = existing.ID
			cp := existing
			preSeeded = &cp
		}
		if h.tunnels != nil && h.tunnels.IsConnected(nodeID) {
			slog.Warn("[HubTunnel] Rejected tunnel connection for already connected node_id", "ip", clientIP, "node_id", nodeID)
			writeJSONError(w, http.StatusConflict, "tunnel already connected for node_id")
			return
		}
		if h.tunnels != nil {
			h.tunnels.clearAuthFailure(rateKey)
		}

		name := reqName
		if name == "" && joinRes.Ticket != nil && joinRes.Ticket.NodeName != "" {
			name = joinRes.Ticket.NodeName
		}
		if name == "" && preSeeded != nil && preSeeded.Name != "" {
			name = preSeeded.Name
		}
		if name == "" {
			name = nodeID
		}
		assignedToken := MintRandomNodeToken()
		readOnly, denyPaths := MergeNodePolicy(preSeeded, joinRes.Ticket)
		upserted, err := h.store.UpsertNode(NodeConfig{
			ID:        nodeID,
			Name:      name,
			BaseURL:   TunnelBaseURL(nodeID),
			Token:     assignedToken,
			OS:        reqOS,
			Version:   reqVersion,
			Transport: TransportTunnel,
			ReadOnly:  readOnly,
			DenyPaths: denyPaths,
			Static:    false,
			Enabled:   true,
		})
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		cfg = upserted
	} else {
		throttled := h.tunnels != nil && h.tunnels.recordAuthFailure(rateKey)
		slog.Warn("[HubTunnel] Rejected unauthorized node tunnel connection", "ip", clientIP, "node_id", reqNodeID)
		if throttled {
			w.Header().Set("Retry-After", "300")
			writeJSONError(w, http.StatusTooManyRequests, "too many failed tunnel authentication attempts")
			return
		}
		writeJSONError(w, http.StatusUnauthorized, "unauthorized tunnel credentials")
		return
	}

	respHdr := make(http.Header)
	respHdr.Set(headerTunnelHubID, h.hubID)
	respHdr.Set(headerTunnelHubName, h.hubName)
	respHdr.Set(HeaderHubNodeID, cfg.ID)
	if cfg.Token != "" {
		respHdr.Set(headerTunnelNodeToken, cfg.Token)
	}

	wsConn, err := tunnelWSUpgrader.Upgrade(w, r, respHdr)
	if err != nil {
		slog.Warn("[HubTunnel] WebSocket upgrade failed", "node", cfg.ID, "err", err)
		return
	}
	wsConn.SetReadLimit(tunnelWSMaxFrameBytes)

	sess, err := yamux.Server(newWSNetConn(wsConn), tunnelYamuxConfig())
	if err != nil {
		_ = wsConn.Close()
		slog.Warn("[HubTunnel] Failed to initialize yamux server", "node", cfg.ID, "err", err)
		return
	}

	h.tunnels.Attach(cfg.ID, sess, wsConn)
	if h.transport != nil {
		h.transport.CloseIdleConnections()
	}
	// Reset any sleeping event-watcher backoff so the Hub subscribes to /gateway/events over the new tunnel immediately.
	h.stopRemoteEventWatcher(cfg.ID)
	slog.Info("[HubTunnel] Reverse tunnel connected", "node_id", cfg.ID, "name", cfg.Name, "ip", clientIP)

	go h.probeNodeAndRefresh(cfg)
	h.BumpEvents()

	select {
	case <-sess.CloseChan():
	case <-r.Context().Done():
	case <-h.rootCtx.Done():
	}

	_ = sess.Close()
	_ = wsConn.Close()
	if h.tunnels.Detach(cfg.ID, sess) {
		h.stopRemoteEventWatcher(cfg.ID)
		h.markNodeError(cfg.ID, fmt.Errorf("tunnel disconnected"))
		h.BumpEvents()
		slog.Info("[HubTunnel] Reverse tunnel disconnected", "node_id", cfg.ID, "name", cfg.Name)
	}
}

// =========================================================================
// NodeAgent Reverse-Tunnel Client (mgy node -> mgy hub)
// =========================================================================

func newNodeAgentHTTPClient(insecureSkipVerify bool) *http.Client {
	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	if insecureSkipVerify {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	return &http.Client{Transport: tr, Timeout: 10 * time.Second, CheckRedirect: strictNoCrossOriginRedirect}
}

// IsTunnelEnabled reports whether this NodeAgent uses an outbound reverse WSS/yamux tunnel.
func (a *NodeAgent) IsTunnelEnabled() bool {
	if a == nil {
		return false
	}
	return a.shouldUseTunnel()
}

func (a *NodeAgent) shouldUseTunnel() bool {
	if a.opts.PassiveStandalone {
		return false
	}
	if a.opts.UseTunnel {
		return true
	}
	a.mu.RLock()
	hubURL := a.hubURL
	a.mu.RUnlock()
	if hubURL == "" {
		hubURL = a.opts.HubURL
	}
	return strings.TrimSpace(a.opts.AdvertiseBaseURL) == "" && IsRemoteHubURL(hubURL)
}

func (a *NodeAgent) runTunnelLoop(ctx context.Context) {
	backoff := 1 * time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		a.mu.RLock()
		hubURL := a.hubURL
		a.mu.RUnlock()
		if hubURL == "" {
			hubURL = NormalizeHubHTTPURL(a.opts.HubURL)
		}
		if hubURL == "" {
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
				continue
			}
		}

		start := time.Now()
		err := a.connectAndServeTunnel(ctx, hubURL)
		uptime := time.Since(start)
		if uptime >= 15*time.Second {
			backoff = 1 * time.Second
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			slog.Warn("[HubNode] Reverse tunnel disconnected, reconnecting", "hub", hubURL, "retry_in", backoff, "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 15*time.Second {
			backoff *= 2
			if backoff > 15*time.Second {
				backoff = 15 * time.Second
			}
		}
	}
}

func (a *NodeAgent) connectAndServeTunnel(ctx context.Context, rawHubURL string) error {
	normHubURL := NormalizeHubHTTPURL(rawHubURL)
	if normHubURL == "" {
		return fmt.Errorf("empty hub url")
	}
	if a.pinnedHubURL != "" && normHubURL != a.pinnedHubURL {
		return fmt.Errorf("refusing to send node credentials to unconfigured hub %s (pinned to %s)", normHubURL, a.pinnedHubURL)
	}
	wsURL := NormalizeHubTunnelURL(rawHubURL)
	if wsURL == "" {
		return fmt.Errorf("empty tunnel url")
	}

	a.mu.RLock()
	creds := a.creds
	hubMatchesCreds := creds.HubURL != "" && NormalizeHubHTTPURL(creds.HubURL) == normHubURL
	token := ""
	if hubMatchesCreds {
		token = a.nodeToken
	}
	secret := strings.TrimSpace(a.opts.HubSecret)
	if secret == "" && hubMatchesCreds {
		secret = creds.HubSecret
	}
	enroll := strings.TrimSpace(a.enrollToken)
	if enroll == "" && IsEnrollToken(secret) {
		enroll = secret
		secret = ""
	}
	code := strings.TrimSpace(a.opts.JoinCode)
	a.mu.RUnlock()

	if token == "" && secret == "" && code == "" && enroll == "" {
		return fmt.Errorf("hub secret, enroll token, join code, or node token is required for reverse tunnel")
	}

	hdr := make(http.Header)
	hdr.Set("User-Agent", "mgy-node")
	hdr.Set(HeaderHubNodeID, creds.NodeID)
	hdr.Set(HeaderHubNodeName, creds.NodeName)
	hdr.Set(HeaderHubNodeOS, runtime.GOOS)
	if a.opts.Version != "" {
		hdr.Set(HeaderHubNodeVersion, a.opts.Version)
	}
	if token != "" {
		hdr.Set(HeaderHubToken, token)
		hdr.Set("Authorization", "Bearer "+token)
	}
	if secret != "" {
		hdr.Set(HeaderHubSecret, secret)
	}
	if enroll != "" {
		hdr.Set(HeaderHubEnrollToken, enroll)
	}
	if code != "" {
		hdr.Set(HeaderHubJoinCode, code)
	}

	dialer := websocket.Dialer{
		Proxy:             http.ProxyFromEnvironment,
		HandshakeTimeout:  15 * time.Second,
		ReadBufferSize:    65536,
		WriteBufferSize:   65536,
		EnableCompression: false,
	}
	if a.opts.InsecureSkipVerify {
		dialer.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}

	wsConn, resp, err := dialer.DialContext(ctx, wsURL, hdr)
	if err != nil {
		if resp != nil {
			defer resp.Body.Close()
			return fmt.Errorf("dial %s (HTTP %d): %w", wsURL, resp.StatusCode, err)
		}
		return fmt.Errorf("dial %s: %w", wsURL, err)
	}
	wsConn.SetReadLimit(tunnelWSMaxFrameBytes)
	defer wsConn.Close()

	activeNodeID := creds.NodeID
	// Persist Hub metadata & assigned token BEFORE clearing single-use enrollToken.
	if resp != nil {
		a.mu.RLock()
		nextCreds := a.creds
		changed := false
		if normHubURL != "" && (a.hubURL != normHubURL || nextCreds.HubURL != normHubURL) {
			nextCreds.HubURL = normHubURL
			changed = true
		}
		assignedID := SanitizeNodeID(resp.Header.Get(HeaderHubNodeID))
		if assignedID != "" && nextCreds.NodeID != assignedID {
			nextCreds.NodeID = assignedID
			changed = true
		}
		assignedTok := strings.TrimSpace(resp.Header.Get(headerTunnelNodeToken))
		if assignedTok != "" && (a.nodeToken != assignedTok || nextCreds.NodeToken != assignedTok) {
			nextCreds.NodeToken = assignedTok
			changed = true
		}
		a.mu.RUnlock()

		if changed {
			if err := SaveNodeCredentials(a.opts.DataDir, nextCreds); err != nil {
				return fmt.Errorf("persist node credentials after tunnel handshake: %w", err)
			}
		}

		a.mu.Lock()
		if normHubURL != "" {
			a.hubURL = normHubURL
			a.creds.HubURL = normHubURL
		}
		if hn := strings.TrimSpace(resp.Header.Get(headerTunnelHubName)); hn != "" {
			a.hubName = hn
		}
		if assignedID != "" {
			a.creds.NodeID = assignedID
		}
		if assignedTok != "" && a.nodeToken != assignedTok {
			if a.nodeToken != "" {
				a.prevNodeToken = a.nodeToken
				a.prevTokenUntil = time.Now().Add(15 * time.Second)
			}
			a.nodeToken = assignedTok
			a.creds.NodeToken = assignedTok
		}
		if a.enrollToken != "" {
			// Single-use enrollment token has been redeemed and new credentials persisted.
			a.enrollToken = ""
		}
		a.joined = true
		activeNodeID = a.creds.NodeID
		a.mu.Unlock()
	}

	sess, err := yamux.Client(newWSNetConn(wsConn), tunnelYamuxConfig())
	if err != nil {
		return fmt.Errorf("yamux client init: %w", err)
	}
	defer sess.Close()

	localAddr := strings.TrimSpace(a.opts.LocalTarget)
	if localAddr == "" {
		port := a.opts.HTTPPort
		if port <= 0 {
			port = 58900
		}
		localAddr = fmt.Sprintf("127.0.0.1:%d", port)
	}

	slog.Info("[HubNode] Reverse WSS/yamux tunnel active", "hub", wsURL, "node_id", activeNodeID, "local", localAddr)

	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = sess.Close()
			_ = wsConn.Close()
		case <-done:
		}
	}()
	defer close(done)

	for {
		stream, err := sess.Accept()
		if err != nil {
			return err
		}
		go proxyTunnelStream(ctx, stream, localAddr)
	}
}

func proxyTunnelStream(ctx context.Context, stream net.Conn, localAddr string) {
	defer stream.Close()
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	localConn, err := dialer.DialContext(ctx, "tcp", localAddr)
	if err != nil {
		return
	}
	defer localConn.Close()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if _, copyErr := io.Copy(localConn, stream); copyErr != nil {
			_ = localConn.Close()
			return
		}
		if tc, ok := localConn.(interface{ CloseWrite() error }); ok {
			_ = tc.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(stream, localConn)
		_ = stream.Close()
	}()
	wg.Wait()
}
