package e2e_test

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"antigravity-mobile/internal/auth"
	"antigravity-mobile/internal/config"
	"antigravity-mobile/internal/hub"
	"antigravity-mobile/internal/proxy"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"
)

type testWSNetConn struct {
	ws     *websocket.Conn
	readMu sync.Mutex
	wMu    sync.Mutex
	reader io.Reader
}

func (c *testWSNetConn) Read(p []byte) (int, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	for {
		if c.reader == nil {
			_, r, err := c.ws.NextReader()
			if err != nil {
				return 0, err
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

func (c *testWSNetConn) Write(p []byte) (int, error) {
	c.wMu.Lock()
	defer c.wMu.Unlock()
	if err := c.ws.WriteMessage(websocket.BinaryMessage, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *testWSNetConn) Close() error                       { return c.ws.Close() }
func (c *testWSNetConn) LocalAddr() net.Addr                { return c.ws.LocalAddr() }
func (c *testWSNetConn) RemoteAddr() net.Addr               { return c.ws.RemoteAddr() }
func (c *testWSNetConn) SetDeadline(t time.Time) error      { return nil }
func (c *testWSNetConn) SetReadDeadline(t time.Time) error  { return c.ws.SetReadDeadline(t) }
func (c *testWSNetConn) SetWriteDeadline(t time.Time) error { return c.ws.SetWriteDeadline(t) }

func serveRawTunnelClient(t *testing.T, wsConn *websocket.Conn, nodeName string) {
	t.Helper()
	sess, err := yamux.Client(&testWSNetConn{ws: wsConn}, nil)
	if err != nil {
		t.Fatalf("yamux.Client: %v", err)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/gateway/status" {
				writeJSONResp(w, http.StatusOK, map[string]any{"status": "connected", "gatewayName": nodeName})
				return
			}
			writeJSONResp(w, http.StatusOK, map[string]any{"ok": true})
		}),
	}
	go func() {
		_ = srv.Serve(sess)
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = sess.Close()
		_ = wsConn.Close()
	})
}

// =========================================================================
// F1: Reverse WSS/yamux Tunnel & Agent Lifecycle (5 Tier 1 Tests)
// =========================================================================

func TestTier1_F1_TunnelRegisterAndYamuxConnect(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F1-TLS-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "f1-sec",
		ProbeTimeout:  600 * time.Millisecond,
	})

	tunEnv := NewNodeEnv(t)
	tunLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: tunEnv.WorkspaceRoot, NodeTag: "f1t"})
	tunLS.AddCascade("cid-f1-1", "Tunnel Session", "", nil)
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{
		Env:    tunEnv,
		Name:   "F1-TunNode",
		MockLS: tunLS,
	})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F1-Phone", "ios", false)

	var hubStatus hub.HubStatusResponse
	code, body, err := client.DoJSON(http.MethodGet, "/gateway/hub/status?probe=1", nil, &hubStatus)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET /gateway/hub/status failed: code=%d err=%v body=%s", code, err, string(body))
	}

	var matched *hub.NodeStatus
	for i := range hubStatus.Nodes {
		if hubStatus.Nodes[i].ID == tunNode.NodeID {
			matched = &hubStatus.Nodes[i]
			break
		}
	}
	if matched == nil {
		t.Fatalf("node %q missing from hub status: %+v", tunNode.NodeID, hubStatus.Nodes)
	}
	wantBase := hub.TunnelBaseURL(tunNode.NodeID)
	if !matched.Online || matched.Transport != hub.TransportTunnel || !matched.TunnelConnected || matched.BaseURL != wantBase {
		t.Fatalf("unexpected tunnel node status: %+v (want Online, TransportTunnel, TunnelConnected, BaseURL=%q)", *matched, wantBase)
	}

	parsedID, ok := hub.ParseTunnelHost(strings.TrimPrefix(matched.BaseURL, "http://"))
	if !ok || !strings.EqualFold(parsedID, tunNode.NodeID) {
		t.Fatalf("ParseTunnelHost(%q) = (%q, %v), want (%q, true)", matched.BaseURL, parsedID, ok, tunNode.NodeID)
	}

	// Warm cascade index, then verify RPC routes through yamux tunnel.
	code, body, err = client.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", map[string]any{}, nil)
	if err != nil || code != http.StatusOK || !strings.Contains(string(body), "cid-f1-1") {
		t.Fatalf("GetAllCascadeTrajectories failed: code=%d err=%v body=%s", code, err, string(body))
	}

	tunLS.ResetRequests()
	code, body, err = client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		map[string]any{"cascadeId": "cid-f1-1", "items": []map[string]any{{"text": "hello yamux"}}},
		nil,
	)
	if err != nil || code != http.StatusOK {
		t.Fatalf("SendUserCascadeMessage over tunnel failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if got := len(tunLS.RequestsFor("SendUserCascadeMessage")); got != 1 {
		t.Fatalf("expected 1 SendUserCascadeMessage on tunnel MockLS, got %d", got)
	}
}

func TestTier1_F1_TunnelJoinCodeOnboardingAndAssignedToken(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F1-Join-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "f1-join-sec",
	})

	nodeEnv := NewNodeEnv(t)
	tunLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "f1jc"})
	tunLS.AddCascade("cid-f1-join", "Join Session", "", nil)

	// Onboard via interactive JoinCode only (no HubSecret passed to node).
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{
		Env:      nodeEnv,
		Name:     "JoinCodeNode",
		JoinCode: hubStack.Hub.JoinCode(),
		MockLS:   tunLS,
	})

	rawCreds, err := os.ReadFile(filepath.Join(nodeEnv.DataDir, "hub_node.json"))
	if err != nil {
		t.Fatalf("read hub_node.json: %v", err)
	}
	var creds struct {
		NodeID    string `json:"node_id"`
		NodeToken string `json:"node_token"`
	}
	if err := json.Unmarshal(rawCreds, &creds); err != nil {
		t.Fatalf("unmarshal hub_node.json: %v", err)
	}
	if creds.NodeToken == "" || creds.NodeID != tunNode.NodeID {
		t.Fatalf("unexpected persisted hub_node.json: %s", string(rawCreds))
	}

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F1-Join-Phone", "ios", false)
	code, body, err := client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories",
		map[string]any{},
		nil,
	)
	if err != nil || code != http.StatusOK || !strings.Contains(string(body), "cid-f1-join") {
		t.Fatalf("GetAllCascadeTrajectories failed: code=%d err=%v body=%s", code, err, string(body))
	}
}

func TestTier1_F1_TunnelHTTPStreamAndHeaderScrubbing(t *testing.T) {
	var (
		mu      sync.Mutex
		capHdrs http.Header
	)
	recSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway/status":
			writeJSONResp(w, http.StatusOK, map[string]any{"status": "connected", "gatewayName": "RecTun"})
		case "/gateway/cascade/send":
			mu.Lock()
			capHdrs = r.Header.Clone()
			mu.Unlock()
			writeJSONResp(w, http.StatusOK, map[string]any{"ok": true})
		default:
			writeJSONResp(w, http.StatusOK, map[string]any{"ok": true})
		}
	}))
	defer recSrv.Close()

	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F1-Scrub-Hub",
		Headless:      true,
		TunnelEnabled: true,
		HubSecret:     "f1-scrub",
	})

	nodeEnv := NewNodeEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "f1scrub"})
	st := StartNodeStack(t, GatewayStackOptions{
		Env:    nodeEnv,
		Name:   "RecTunNode",
		MockLS: ls,
		NodeAgentOpts: &hub.NodeAgentOptions{
			DataDir:          nodeEnv.DataDir,
			NodeName:         "RecTunNode",
			HubURL:           hubStack.URL(),
			HubSecret:        "f1-scrub",
			UseTunnel:        true,
			DisableDiscovery: true,
			LocalTarget:      strings.TrimPrefix(recSrv.URL, "http://"),
		},
	})
	nid := st.NodeAgent.NodeID()
	WaitForNodeOnline(t, hubStack, nid, true, 8*time.Second)

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F1-Scrub-Phone", "ios", false)

	code, body, err := client.DoJSON(
		http.MethodPost,
		"/gateway/cascade/send?node="+url.QueryEscape(nid),
		map[string]any{"cascadeId": "c1", "text": "ping"},
		nil,
		map[string]string{
			"X-Forwarded-For": "203.0.113.9",
			"Origin":          "https://evil.example",
			"Cookie":          "agy_dt=leak",
		},
	)
	if err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/cascade/send failed: code=%d err=%v body=%s", code, err, string(body))
	}

	mu.Lock()
	h := capHdrs.Clone()
	mu.Unlock()
	if h == nil {
		t.Fatalf("recorder did not receive /gateway/cascade/send")
	}
	if h.Get("User-Agent") != "mgy-hub" || h.Get(hub.HeaderHubForwarded) != "1" || h.Get(hub.HeaderHubToken) == "" {
		t.Fatalf("missing expected hub forward headers: %+v", h)
	}
	for _, forbidden := range []string{"X-Forwarded-For", "Origin", "Cookie"} {
		if got := h.Get(forbidden); got != "" {
			t.Fatalf("expected header %s stripped before node forward, got %q", forbidden, got)
		}
	}
}

func TestTier1_F1_TunnelWebSocketBridge(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F1-WS-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "f1-ws",
	})
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "F1-WS-Node"})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F1-WS-Phone", "ios", false)

	conn, _, err := client.DialWS("/connect-websocket?node="+url.QueryEscape(tunNode.NodeID), nil, nil)
	if err != nil {
		t.Fatalf("DialWS /connect-websocket over tunnel failed: %v", err)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte("ws-connect-ok")); err != nil {
		_ = conn.Close()
		t.Fatalf("WriteMessage /connect-websocket: %v", err)
	}
	mt, msg, err := conn.ReadMessage()
	_ = conn.Close()
	if err != nil || mt != websocket.BinaryMessage || string(msg) != "ws-connect-ok" {
		t.Fatalf("/connect-websocket echo mismatch: mt=%d msg=%q err=%v", mt, string(msg), err)
	}

	vConn, _, err := client.DialWS("/voice/ws?node="+url.QueryEscape(tunNode.NodeID), []string{"jetski-voice-proto"}, nil)
	if err != nil {
		t.Fatalf("DialWS /voice/ws over tunnel failed: %v", err)
	}
	if vConn.Subprotocol() != "jetski-voice-proto" {
		_ = vConn.Close()
		t.Fatalf("expected subprotocol jetski-voice-proto, got %q", vConn.Subprotocol())
	}
	if err := vConn.WriteMessage(websocket.BinaryMessage, []byte("voice-ok")); err != nil {
		_ = vConn.Close()
		t.Fatalf("WriteMessage /voice/ws: %v", err)
	}
	mt, msg, err = vConn.ReadMessage()
	_ = vConn.Close()
	if err != nil || mt != websocket.BinaryMessage || string(msg) != "voice-ok" {
		t.Fatalf("/voice/ws echo mismatch: mt=%d msg=%q err=%v", mt, string(msg), err)
	}
}

func TestTier1_F1_TunnelDisconnectAndReconnectRecovery(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F1-Reconn-Hub",
		Headless:      true,
		TunnelEnabled: true,
		HubSecret:     "f1-reconn",
		ProbeTimeout:  400 * time.Millisecond,
	})

	nodeEnv := NewNodeEnv(t)
	tunLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "f1rc"})
	tunLS.AddCascade("cid-reconn", "Reconn", "", nil)
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{
		Env:    nodeEnv,
		Name:   "ReconnNode",
		MockLS: tunLS,
	})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F1-Reconn-Phone", "ios", false)

	// Warm cascadeIndex before disconnect.
	code, _, err := client.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", map[string]any{}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("warm trajectories failed: code=%d err=%v", code, err)
	}

	tunNode.Stack.Stop()

	deadline := time.Now().Add(3 * time.Second)
	offlineObserved := false
	for time.Now().Before(deadline) {
		var st hub.HubStatusResponse
		sc, _, err := client.DoJSON(http.MethodGet, "/gateway/hub/status", nil, &st)
		if err == nil && sc == http.StatusOK {
			for _, n := range st.Nodes {
				if n.ID == tunNode.NodeID && !n.Online && !n.TunnelConnected {
					offlineObserved = true
					break
				}
			}
		}
		if offlineObserved {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !offlineObserved {
		t.Fatalf("expected disconnected tunnel node %s to report Online=false && TunnelConnected=false", tunNode.NodeID)
	}

	code, _, err = client.DoJSON(http.MethodPost, "/gateway/cascade/new?node="+url.QueryEscape(tunNode.NodeID), map[string]any{}, nil)
	if err != nil || code != http.StatusBadGateway {
		t.Fatalf("expected 502 while tunnel disconnected, got code=%d err=%v", code, err)
	}

	// Reconnect node reusing persisted nodeEnv credentials.
	_ = StartNodeStack(t, GatewayStackOptions{
		Env:    nodeEnv,
		Name:   "ReconnNode",
		MockLS: tunLS,
		NodeAgentOpts: &hub.NodeAgentOptions{
			DataDir:          nodeEnv.DataDir,
			NodeName:         "ReconnNode",
			HubURL:           hubStack.URL(),
			HubSecret:        "f1-reconn",
			UseTunnel:        true,
			DisableDiscovery: true,
		},
	})
	stOnline := WaitForNodeOnline(t, hubStack, tunNode.NodeID, true, 6*time.Second)
	if !stOnline.Online || !stOnline.TunnelConnected {
		t.Fatalf("expected reconnected node online & TunnelConnected, got %+v", stOnline)
	}

	tunLS.ResetRequests()
	code, body, err := client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		map[string]any{"cascadeId": "cid-reconn", "items": []map[string]any{{"text": "after reconn"}}},
		nil,
	)
	if err != nil || code != http.StatusOK {
		t.Fatalf("SendUserCascadeMessage after reconnect failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if len(tunLS.RequestsFor("SendUserCascadeMessage")) != 1 {
		t.Fatalf("expected SendUserCascadeMessage routed to reconnected node")
	}
}

// =========================================================================
// F2: Public Tunnel & handleNodeRegister Security Hardening (5 Tier 1 Tests)
// =========================================================================

func TestTier1_F2_TunnelRegisterBypassProxiedWithSecretAndJoinCode(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F2-Reg-Hub",
		Headless:  true,
		HubSecret: "f2-sec",
	})

	c1 := hubStack.NewClient()
	c1.ForwardedHeaders["X-Forwarded-For"] = "198.51.100.10"
	var respA hub.RegisterNodeResponse
	code, body, err := c1.DoJSON(http.MethodPost, "/api/v1/hub/register", hub.RegisterNodeRequest{
		NodeID:    "TunSecA",
		Name:      "TunSecA",
		Transport: "tunnel",
		BaseURL:   "http://169.254.169.254/latest",
		NodeToken: "weak-caller-tok",
		Secret:    "f2-sec",
	}, &respA)
	if err != nil || code != http.StatusOK {
		t.Fatalf("proxied tunnel register with secret failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if respA.NodeToken == "" || respA.NodeToken == "weak-caller-tok" {
		t.Fatalf("expected server-issued token ignoring weak caller token, got %q", respA.NodeToken)
	}

	// Proxied 6-char join_code must be rejected on public reverse proxies.
	cBadJC := hubStack.NewClient()
	cBadJC.ForwardedHeaders["X-Forwarded-For"] = "198.51.100.12"
	code, body, err = cBadJC.DoJSON(http.MethodPost, "/api/v1/hub/register", hub.RegisterNodeRequest{
		NodeID:    "TunBadJC",
		Name:      "TunBadJC",
		Transport: "tunnel",
		JoinCode:  hubStack.Hub.JoinCode(),
	}, nil)
	if err != nil || code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for proxied 6-char join_code, got code=%d err=%v body=%s", code, err, string(body))
	}

	// Proxied one-time enroll_token succeeds once and rejects replay.
	ticket := hubStack.Hub.IssueEnrollToken(hub.EnrollOptions{NodeName: "TunCodeB"})
	c2 := hubStack.NewClient()
	c2.ForwardedHeaders["X-Forwarded-For"] = "198.51.100.11"
	var respB hub.RegisterNodeResponse
	code, body, err = c2.DoJSON(http.MethodPost, "/api/v1/hub/register", hub.RegisterNodeRequest{
		NodeID:      "TunCodeB",
		Name:        "TunCodeB",
		Transport:   "tunnel",
		EnrollToken: ticket.Token,
	}, &respB)
	if err != nil || code != http.StatusOK || !hub.IsRandomNodeToken(respB.NodeToken) {
		t.Fatalf("proxied tunnel register with enroll_token failed: code=%d err=%v body=%s", code, err, string(body))
	}
	code, body, err = c2.DoJSON(http.MethodPost, "/api/v1/hub/register", hub.RegisterNodeRequest{
		NodeID:      "TunCodeBReplay",
		Name:        "TunCodeBReplay",
		Transport:   "tunnel",
		EnrollToken: ticket.Token,
	}, nil)
	if err != nil || code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on replayed one-time enroll_token, got code=%d err=%v body=%s", code, err, string(body))
	}

	adminClient := hubStack.NewClient()
	adminClient.PairViaSessionAndCode(t, hubEnv.AdminToken, "F2-Admin", "ios", false)
	var st hub.HubStatusResponse
	code, body, err = adminClient.DoJSON(http.MethodGet, "/gateway/hub/status", nil, &st)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET /gateway/hub/status failed: code=%d err=%v body=%s", code, err, string(body))
	}
	found := map[string]hub.NodeStatus{}
	for _, n := range st.Nodes {
		found[n.ID] = n
	}
	for _, id := range []string{respA.NodeID, respB.NodeID} {
		n, ok := found[id]
		if !ok {
			t.Fatalf("registered node %q missing from status", id)
		}
		if n.Transport != hub.TransportTunnel || n.BaseURL != hub.TunnelBaseURL(id) {
			t.Fatalf("node %q expected tunnel BaseURL %q, got transport=%q base=%q", id, hub.TunnelBaseURL(id), n.Transport, n.BaseURL)
		}
	}
}

func TestTier1_F2_DirectLANRegisterSucceeds(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F2-LAN-Hub",
		Headless:  true,
		HubSecret: "f2-lan",
	})

	loopbackClient := hubStack.NewClient()
	var regResp hub.RegisterNodeResponse
	code, body, err := loopbackClient.DoJSON(http.MethodPost, "/api/v1/hub/register", hub.RegisterNodeRequest{
		NodeID:    "lan-node-1",
		Name:      "LAN1",
		Transport: "lan",
		BaseURL:   "http://192.168.10.20:58900",
		Secret:    "f2-lan",
	}, &regResp)
	if err != nil || code != http.StatusOK {
		t.Fatalf("direct LAN register failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if regResp.NodeID != "lan-node-1" || regResp.NodeToken == "" {
		t.Fatalf("unexpected LAN register response: %+v", regResp)
	}

	loopbackClient.PairViaSessionAndCode(t, hubEnv.AdminToken, "F2-LAN-Phone", "ios", false)
	var st hub.HubStatusResponse
	code, body, err = loopbackClient.DoJSON(http.MethodGet, "/gateway/hub/status", nil, &st)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET /gateway/hub/status failed: code=%d err=%v body=%s", code, err, string(body))
	}
	var found bool
	for _, n := range st.Nodes {
		if n.ID == "lan-node-1" {
			found = true
			if n.Transport != hub.TransportLAN || n.BaseURL != "http://192.168.10.20:58900" {
				t.Fatalf("unexpected LAN node config in status: %+v", n)
			}
		}
	}
	if !found {
		t.Fatalf("lan-node-1 not found in status: %+v", st.Nodes)
	}
}

func TestTier1_F2_LegitimateTunnelReconnectWithNodeToken(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F2-Hub",
		Headless:      true,
		TunnelEnabled: true,
		HubSecret:     "f2-tok",
	})

	regClient := hubStack.NewClient()
	regClient.ForwardedHeaders["X-Forwarded-For"] = "198.51.100.19"
	var regResp hub.RegisterNodeResponse
	code, body, err := regClient.DoJSON(http.MethodPost, "/api/v1/hub/register", hub.RegisterNodeRequest{
		NodeID:    "TunReconn",
		Name:      "TunReconn",
		Transport: "tunnel",
		Secret:    "f2-tok",
	}, &regResp)
	if err != nil || code != http.StatusOK || regResp.NodeToken == "" {
		t.Fatalf("pre-register failed: code=%d err=%v body=%s", code, err, string(body))
	}

	wsURL := hub.NormalizeHubTunnelURL(hubStack.URL())
	hdr := make(http.Header)
	hdr.Set("User-Agent", "mgy-node")
	hdr.Set(hub.HeaderHubNodeID, regResp.NodeID)
	hdr.Set(hub.HeaderHubToken, regResp.NodeToken)
	hdr.Set("X-Forwarded-For", "198.51.100.20")

	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
	conn, resp, err := dialer.Dial(wsURL, hdr)
	if err != nil {
		t.Fatalf("WS tunnel reconnect failed: err=%v resp=%v", err, resp)
	}
	defer conn.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("expected 101 Switching Protocols, got %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Mgy-Hub-Id") == "" ||
		resp.Header.Get("X-Mgy-Hub-Name") != "F2-Hub" ||
		resp.Header.Get(hub.HeaderHubNodeID) != regResp.NodeID {
		t.Fatalf("unexpected tunnel handshake headers: %+v", resp.Header)
	}
}

func TestTier1_F2_TunnelReRegistrationWithMatchingNodeToken(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F2-ReReg-Hub",
		Headless:  true,
		HubSecret: "f2-rereg",
	})

	c := hubStack.NewClient()
	c.ForwardedHeaders["X-Forwarded-For"] = "198.51.100.25"
	var first hub.RegisterNodeResponse
	code, body, err := c.DoJSON(http.MethodPost, "/api/v1/hub/register", hub.RegisterNodeRequest{
		NodeID:    "TunCaseNode",
		Name:      "TunCaseNode",
		Transport: "tunnel",
		Secret:    "f2-rereg",
	}, &first)
	if err != nil || code != http.StatusOK || first.NodeToken == "" {
		t.Fatalf("first register failed: code=%d err=%v body=%s", code, err, string(body))
	}

	var second hub.RegisterNodeResponse
	code, body, err = c.DoJSON(http.MethodPost, "/api/v1/hub/register", hub.RegisterNodeRequest{
		NodeID:    "tuncasenode",
		Name:      "TunCaseNode",
		Transport: "tunnel",
		Secret:    "f2-rereg",
		NodeToken: first.NodeToken,
	}, &second)
	if err != nil || code != http.StatusOK {
		t.Fatalf("re-register with matching token failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if second.NodeID != first.NodeID || second.NodeToken != first.NodeToken {
		t.Fatalf("expected canonical NodeID %q and preserved token, got %+v", first.NodeID, second)
	}
}

func TestTier1_F2_HandleTunnelAcceptsNonBrowserNodeClientWithJoinCode(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F2-DialJoin-Hub",
		Headless:      true,
		TunnelEnabled: true,
		HubSecret:     "f2-jc",
	})

	wsURL := hub.NormalizeHubTunnelURL(hubStack.URL())
	// Proxied 6-char JoinCode must be rejected.
	badHdr := make(http.Header)
	badHdr.Set("User-Agent", "mgy-node")
	badHdr.Set("X-Mgy-Hub-Node-Name", "DialBadJC")
	badHdr.Set("X-Mgy-Hub-Join-Code", hubStack.Hub.JoinCode())
	badHdr.Set("X-Forwarded-For", "198.51.100.27")
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
	if cBad, rBad, errBad := dialer.Dial(wsURL, badHdr); errBad == nil {
		_ = cBad.Close()
		t.Fatalf("expected proxied JoinCode tunnel dial to be rejected")
	} else if rBad != nil && rBad.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for proxied JoinCode tunnel dial, got %d", rBad.StatusCode)
	}

	// Non-browser node client with one-time EnrollToken succeeds over proxied public tunnel.
	ticket := hubStack.Hub.IssueEnrollToken(hub.EnrollOptions{NodeName: "DialJoinNode"})
	hdr := make(http.Header)
	hdr.Set("User-Agent", "mgy-node")
	hdr.Set("X-Mgy-Hub-Node-Name", "DialJoinNode")
	hdr.Set(hub.HeaderHubEnrollToken, ticket.Token)
	hdr.Set("X-Forwarded-For", "198.51.100.28")

	conn, resp, err := dialer.Dial(wsURL, hdr)
	if err != nil {
		t.Fatalf("Dial tunnel with EnrollToken failed: err=%v resp=%v", err, resp)
	}
	defer conn.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("expected 101 Switching Protocols, got %d", resp.StatusCode)
	}
	if !hub.IsRandomNodeToken(resp.Header.Get("X-Mgy-Hub-Assigned-Token")) {
		t.Fatalf("expected random X-Mgy-Hub-Assigned-Token header on enroll dial, got %q", resp.Header.Get("X-Mgy-Hub-Assigned-Token"))
	}
	assignedID := resp.Header.Get(hub.HeaderHubNodeID)
	if assignedID == "" {
		t.Fatalf("expected X-Mgy-Hub-Node-Id header")
	}
	serveRawTunnelClient(t, conn, "DialJoinNode")
	st := WaitForNodeOnline(t, hubStack, assignedID, true, 5*time.Second)
	if !st.TunnelConnected {
		t.Fatalf("expected TunnelConnected=true, got %+v", st)
	}
}

// =========================================================================
// F3: E2EE & Auth Core Path Allowance (5 Tier 1 Tests)
// =========================================================================

func TestTier1_F3_RelayCorePathAllowsHubRegisterUnderForceE2EE(t *testing.T) {
	t.Setenv("MGY_FORCE_E2EE", "")
	t.Setenv("MULTIGRAVITY_FORCE_E2EE", "0")
	if config.GetForceE2EE() {
		t.Fatalf("expected config.GetForceE2EE() == false when MULTIGRAVITY_FORCE_E2EE=0")
	}
	t.Setenv("MULTIGRAVITY_FORCE_E2EE", "1")
	if !config.GetForceE2EE() {
		t.Fatalf("expected config.GetForceE2EE() == true when MULTIGRAVITY_FORCE_E2EE=1")
	}
	t.Setenv("MULTIGRAVITY_FORCE_E2EE", "")
	t.Setenv("MGY_FORCE_E2EE", "1")
	if !config.GetForceE2EE() {
		t.Fatalf("expected config.GetForceE2EE() == true when MGY_FORCE_E2EE=1")
	}

	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F3-Reg-Hub",
		Headless:      true,
		ForceE2EE:     config.GetForceE2EE(),
		SimulateRelay: true,
		HubSecret:     "f3-reg",
	})

	rc := hubStack.NewClient()
	rc.ForwardedHeaders["X-Forwarded-For"] = "198.51.100.30"

	var regResp hub.RegisterNodeResponse
	code, body, err := rc.DoJSON(http.MethodPost, "/api/v1/hub/register", hub.RegisterNodeRequest{
		NodeID:    "e2ee-tun-1",
		Name:      "E2EETun",
		Transport: "tunnel",
		Secret:    "f3-reg",
	}, &regResp)
	if err != nil || code != http.StatusOK {
		t.Fatalf("expected 200 (not 426) for /api/v1/hub/register under ForceE2EE+SimulateRelay, got code=%d err=%v body=%s", code, err, string(body))
	}
	if regResp.NodeToken == "" {
		t.Fatalf("expected non-empty NodeToken, got %+v", regResp)
	}
}

func TestTier1_F3_RelayCorePathAllowsHubTunnelUnderForceE2EE(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F3-Tun-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		ForceE2EE:     true,
		SimulateRelay: true,
		HubSecret:     "f3-tun",
	})

	tunEnv := NewNodeEnv(t)
	tunLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: tunEnv.WorkspaceRoot, NodeTag: "f3tun"})
	tunLS.AddCascade("cid-f3-tun", "F3 Tunnel", "", nil)
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{
		Env:    tunEnv,
		Name:   "F3-TunNode",
		MockLS: tunLS,
	})
	if tunNode.NodeID == "" {
		t.Fatalf("expected tunnel node online under ForceE2EE+SimulateRelay")
	}

	pairCode, err := hubStack.IssuePairingCode()
	if err != nil {
		t.Fatalf("IssuePairingCode: %v", err)
	}
	rc := hubStack.NewClient()
	if _, err := rc.PairEncrypted(pairCode, "F3-Phone", "ios", ""); err != nil {
		t.Fatalf("PairEncrypted: %v", err)
	}

	status, _, respBody, err := rc.DoE2EE(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories",
		map[string]string{"Content-Type": "application/json"},
		[]byte(`{}`),
		true,
		true,
	)
	if err != nil || status != http.StatusOK || !strings.Contains(string(respBody), "cid-f3-tun") {
		t.Fatalf("E2EE GetAllCascadeTrajectories over ForceE2EE+Tunnel failed: status=%d err=%v body=%s", status, err, string(respBody))
	}
}

func TestTier1_F3_RelayCorePathAllowsInternalEventWithNodeToken(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F3-Ev-Hub",
		Headless:      true,
		ForceE2EE:     true,
		SimulateRelay: true,
		HubSecret:     "f3-ev",
	})

	regClient := hubStack.NewClient()
	regClient.ForwardedHeaders["X-Forwarded-For"] = "198.51.100.31"
	var regResp hub.RegisterNodeResponse
	code, body, err := regClient.DoJSON(http.MethodPost, "/api/v1/hub/register", hub.RegisterNodeRequest{
		NodeID:    "f3-ev-node",
		Name:      "F3EvNode",
		Transport: "tunnel",
		Secret:    "f3-ev",
	}, &regResp)
	if err != nil || code != http.StatusOK || regResp.NodeToken == "" {
		t.Fatalf("register failed: code=%d err=%v body=%s", code, err, string(body))
	}

	pairCode, err := hubStack.IssuePairingCode()
	if err != nil {
		t.Fatalf("IssuePairingCode: %v", err)
	}
	rc := hubStack.NewClient()
	if _, err := rc.PairEncrypted(pairCode, "F3-Ev-Phone", "ios", ""); err != nil {
		t.Fatalf("PairEncrypted: %v", err)
	}
	wsConn, _, err := rc.DialE2EEWS("/gateway/events", nil, true, false)
	if err != nil {
		t.Fatalf("DialE2EEWS: %v", err)
	}
	defer wsConn.Close()
	if _, _, err := wsConn.ReadMessage(); err != nil {
		t.Fatalf("expected initial hello frame on E2EE WS: %v", err)
	}

	code, body, err = regClient.DoJSON(
		http.MethodPost,
		"/api/v1/hub/internal/event",
		hub.NodeEventPayload{
			NodeID:    regResp.NodeID,
			Type:      "list_changed",
			CascadeID: "cid-ev-1",
		},
		nil,
		map[string]string{hub.HeaderHubToken: regResp.NodeToken},
	)
	if err != nil || code != http.StatusOK || !strings.Contains(string(body), `"status":"ok"`) {
		t.Fatalf("POST /api/v1/hub/internal/event failed: code=%d err=%v body=%s", code, err, string(body))
	}
}

func TestTier1_F3_RelayCorePathAllowsHealthzAndE2EEEndpoints(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: hubEnv.WorkspaceRoot})
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F3-E2EE-Hub",
		ForceE2EE:     true,
		SimulateRelay: true,
		MockLS:        ls,
	})

	rc := hubStack.NewClient()

	var hz map[string]any
	code, body, err := rc.DoJSON(http.MethodGet, "/healthz", nil, &hz)
	if err != nil || code != http.StatusOK || hz["e2ee"] != true || hz["e2ee_required"] != true || hz["e2ee_pub"] == "" {
		t.Fatalf("GET /healthz unexpected: code=%d err=%v body=%s", code, err, string(body))
	}

	resp, _, err := rc.Do(http.MethodHead, "/healthz", nil, nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD /healthz failed: resp=%v err=%v", resp, err)
	}

	resp, _, err = rc.Do(http.MethodGet, "/", nil, nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / static web with RelayDisableWeb=false failed: resp=%v err=%v", resp, err)
	}

	pairCode, err := hubStack.IssuePairingCode()
	if err != nil {
		t.Fatalf("IssuePairingCode: %v", err)
	}
	if _, err := rc.PairEncrypted(pairCode, "F3-Core-Phone", "ios", ""); err != nil {
		t.Fatalf("PairEncrypted: %v", err)
	}

	status, _, respBody, err := rc.DoE2EE(http.MethodGet, "/gateway/status", nil, nil, false, false)
	if err != nil || status != http.StatusOK || !strings.Contains(string(respBody), `"connected"`) {
		t.Fatalf("DoE2EE /gateway/status failed: status=%d err=%v body=%s", status, err, string(respBody))
	}

	wsConn, _, err := rc.DialE2EEWS("/gateway/events", nil, true, true)
	if err != nil {
		t.Fatalf("DialE2EEWS /gateway/events failed: %v", err)
	}
	defer wsConn.Close()
	mt, frame, err := wsConn.ReadMessage()
	if err != nil || mt != websocket.TextMessage || !strings.Contains(string(frame), "hello") {
		t.Fatalf("expected hello frame over E2EE WS, got mt=%d frame=%q err=%v", mt, string(frame), err)
	}
}

func TestTier1_F3_WhitelistedPathsAndUnproxiedLoopbackAllowed(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: hubEnv.WorkspaceRoot})
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:            hubEnv,
		Name:           "F3-Loop-Hub",
		ListenLoopback: true,
		MockLS:         ls,
	})

	localClient := hubStack.NewClient()
	code, body, err := localClient.DoJSON(http.MethodGet, "/gateway/status", nil, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("unproxied loopback /gateway/status should return 200, got code=%d err=%v body=%s", code, err, string(body))
	}

	proxied := hubStack.NewClient()
	proxied.ForwardedHeaders["X-Forwarded-For"] = "203.0.113.5"
	for _, p := range []string{"/healthz", "/readyz", "/api/v1/version"} {
		if !auth.IsWhitelistedPath(p) {
			t.Fatalf("expected %s to be whitelisted", p)
		}
		sc, b, e := proxied.DoJSON(http.MethodGet, p, nil, nil)
		if e != nil || sc != http.StatusOK {
			t.Fatalf("whitelisted path %s failed without token: code=%d err=%v body=%s", p, sc, e, string(b))
		}
	}

	code, _, err = proxied.DoJSON(http.MethodGet, "/gateway/status", nil, nil)
	if err != nil || code != http.StatusUnauthorized {
		t.Fatalf("proxied unauthenticated /gateway/status must return 401, got code=%d err=%v", code, err)
	}
}

// =========================================================================
// F4: WS Bridge Accept-Language & Subprotocols (5 Tier 1 Tests)
// =========================================================================

func TestTier1_F4_WSBridgeForwardsAcceptLanguageOverLAN(t *testing.T) {
	var (
		mu      sync.Mutex
		capHdrs http.Header
	)
	recSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway/status":
			writeJSONResp(w, http.StatusOK, map[string]any{"status": "connected", "gatewayName": "LANRec"})
		case "/connect-websocket":
			mu.Lock()
			capHdrs = r.Header.Clone()
			mu.Unlock()
			up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			c, err := up.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer c.Close()
			for {
				mt, msg, err := c.ReadMessage()
				if err != nil {
					return
				}
				if err := c.WriteMessage(mt, msg); err != nil {
					return
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer recSrv.Close()

	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:         hubEnv,
		Name:        "F4-LAN-Hub",
		Headless:    true,
		StaticNodes: []string{"lan-rec=" + recSrv.URL},
	})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F4-LAN-Phone", "ios", false)
	client.AcceptLanguage = "ja-JP,ja;q=0.9"

	conn, _, err := client.DialWS("/connect-websocket?node=lan-rec", nil, nil)
	if err != nil {
		t.Fatalf("DialWS /connect-websocket?node=lan-rec failed: %v", err)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte("hello-lan")); err != nil {
		_ = conn.Close()
		t.Fatalf("WriteMessage: %v", err)
	}
	mt, msg, err := conn.ReadMessage()
	_ = conn.Close()
	if err != nil || mt != websocket.BinaryMessage || string(msg) != "hello-lan" {
		t.Fatalf("echo mismatch: mt=%d msg=%q err=%v", mt, string(msg), err)
	}

	mu.Lock()
	h := capHdrs.Clone()
	mu.Unlock()
	if h.Get("Accept-Language") != "ja-JP,ja;q=0.9" || h.Get("User-Agent") != "mgy-hub" || h.Get(hub.HeaderHubForwarded) != "1" {
		t.Fatalf("unexpected WS headers forwarded to LAN node: %+v", h)
	}
}

func TestTier1_F4_WSBridgeForwardsAcceptLanguageOverTunnel(t *testing.T) {
	var (
		mu      sync.Mutex
		capHdrs http.Header
	)
	recSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway/status":
			writeJSONResp(w, http.StatusOK, map[string]any{"status": "connected", "gatewayName": "TunRec"})
		case "/voice/ws":
			mu.Lock()
			capHdrs = r.Header.Clone()
			mu.Unlock()
			up := websocket.Upgrader{
				CheckOrigin:  func(*http.Request) bool { return true },
				Subprotocols: []string{"jetski-voice-proto"},
			}
			c, err := up.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer c.Close()
			for {
				mt, msg, err := c.ReadMessage()
				if err != nil {
					return
				}
				if err := c.WriteMessage(mt, msg); err != nil {
					return
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer recSrv.Close()

	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F4-Tun-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "f4-tun",
	})

	nodeEnv := NewNodeEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot})
	st := StartNodeStack(t, GatewayStackOptions{
		Env:    nodeEnv,
		Name:   "F4-TunRec",
		MockLS: ls,
		NodeAgentOpts: &hub.NodeAgentOptions{
			DataDir:            nodeEnv.DataDir,
			NodeName:           "F4-TunRec",
			HubURL:             hubStack.URL(),
			HubSecret:          "f4-tun",
			UseTunnel:          true,
			InsecureSkipVerify: true,
			DisableDiscovery:   true,
			LocalTarget:        strings.TrimPrefix(recSrv.URL, "http://"),
		},
	})
	nid := st.NodeAgent.NodeID()
	WaitForNodeOnline(t, hubStack, nid, true, 8*time.Second)

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F4-Tun-Phone", "ios", false)
	client.AcceptLanguage = "zh-Hant,zh;q=0.9"

	conn, _, err := client.DialWS("/voice/ws?node="+url.QueryEscape(nid), []string{"jetski-voice-proto"}, nil)
	if err != nil {
		t.Fatalf("DialWS /voice/ws over tunnel failed: %v", err)
	}
	if conn.Subprotocol() != "jetski-voice-proto" {
		_ = conn.Close()
		t.Fatalf("expected jetski-voice-proto, got %q", conn.Subprotocol())
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte("voice-zh")); err != nil {
		_ = conn.Close()
		t.Fatalf("WriteMessage: %v", err)
	}
	mt, msg, err := conn.ReadMessage()
	_ = conn.Close()
	if err != nil || mt != websocket.BinaryMessage || string(msg) != "voice-zh" {
		t.Fatalf("voice echo mismatch: mt=%d msg=%q err=%v", mt, string(msg), err)
	}

	mu.Lock()
	h := capHdrs.Clone()
	mu.Unlock()
	if h.Get("Accept-Language") != "zh-Hant,zh;q=0.9" || h.Get("Sec-WebSocket-Protocol") != "jetski-voice-proto" {
		t.Fatalf("unexpected tunnel WS headers on remote node: %+v", h)
	}
}

func TestTier1_F4_VoiceWSAndConnectWSFullStackOverLANAndTunnel(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F4-Full-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "f4-full",
	})

	lanNode := StartLANNode(t, hubStack, NodeStackOptions{Name: "F4-LAN"})
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "F4-Tun"})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F4-Full-Phone", "ios", false)

	for _, tc := range []struct {
		label string
		nid   string
	}{
		{"lan", lanNode.NodeID},
		{"tunnel", tunNode.NodeID},
	} {
		cConn, _, err := client.DialWS("/connect-websocket?node="+url.QueryEscape(tc.nid), nil, nil)
		if err != nil {
			t.Fatalf("%s /connect-websocket DialWS failed: %v", tc.label, err)
		}
		if err := cConn.WriteMessage(websocket.TextMessage, []byte("msg-"+tc.label)); err != nil {
			_ = cConn.Close()
			t.Fatalf("%s /connect-websocket WriteMessage: %v", tc.label, err)
		}
		mt, got, err := cConn.ReadMessage()
		_ = cConn.Close()
		if err != nil || mt != websocket.TextMessage || string(got) != "msg-"+tc.label {
			t.Fatalf("%s /connect-websocket echo mismatch: mt=%d got=%q err=%v", tc.label, mt, string(got), err)
		}

		vConn, _, err := client.DialWS("/voice/ws?node="+url.QueryEscape(tc.nid), []string{"jetski-voice-proto"}, nil)
		if err != nil {
			t.Fatalf("%s /voice/ws DialWS failed: %v", tc.label, err)
		}
		if vConn.Subprotocol() != "jetski-voice-proto" {
			_ = vConn.Close()
			t.Fatalf("%s /voice/ws subprotocol = %q", tc.label, vConn.Subprotocol())
		}
		if err := vConn.WriteMessage(websocket.BinaryMessage, []byte("v-"+tc.label)); err != nil {
			_ = vConn.Close()
			t.Fatalf("%s /voice/ws WriteMessage: %v", tc.label, err)
		}
		mt, got, err = vConn.ReadMessage()
		_ = vConn.Close()
		if err != nil || mt != websocket.BinaryMessage || string(got) != "v-"+tc.label {
			t.Fatalf("%s /voice/ws echo mismatch: mt=%d got=%q err=%v", tc.label, mt, string(got), err)
		}
	}
}

func TestTier1_F4_AllowedOriginsAndDefaultPortsForWSBridge(t *testing.T) {
	t.Setenv("MULTIGRAVITY_ALLOWED_ORIGINS", "https://hub.example.com:443")
	t.Setenv("ALLOWED_ORIGINS", "http://lan-proxy.example.com:80")

	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F4-Orig-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "f4-orig",
	})
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "F4-Orig-Node"})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F4-Orig-Phone", "ios", false)

	cHTTPS := client.Clone()
	cHTTPS.OriginHeader = "https://hub.example.com"
	vConn, resp, err := cHTTPS.DialWS("/voice/ws?node="+url.QueryEscape(tunNode.NodeID), []string{"jetski-voice-proto"}, nil)
	if err != nil {
		t.Fatalf("expected implicit :443 allowed origin WS success, got err=%v resp=%v", err, resp)
	}
	if err := vConn.WriteMessage(websocket.BinaryMessage, []byte("ok-443")); err != nil {
		_ = vConn.Close()
		t.Fatalf("WriteMessage: %v", err)
	}
	_, msg, err := vConn.ReadMessage()
	_ = vConn.Close()
	if err != nil || string(msg) != "ok-443" {
		t.Fatalf("echo mismatch: msg=%q err=%v", string(msg), err)
	}

	cHTTP := client.Clone()
	cHTTP.OriginHeader = "http://lan-proxy.example.com"
	cConn, resp, err := cHTTP.DialWS("/connect-websocket?node="+url.QueryEscape(tunNode.NodeID), nil, nil)
	if err != nil {
		t.Fatalf("expected implicit :80 allowed origin WS success, got err=%v resp=%v", err, resp)
	}
	if err := cConn.WriteMessage(websocket.BinaryMessage, []byte("ok-80")); err != nil {
		_ = cConn.Close()
		t.Fatalf("WriteMessage: %v", err)
	}
	_, msg, err = cConn.ReadMessage()
	_ = cConn.Close()
	if err != nil || string(msg) != "ok-80" {
		t.Fatalf("echo mismatch: msg=%q err=%v", string(msg), err)
	}

	if !proxy.IsAllowedOrigin("https://hub.example.com", "127.0.0.1:58900") {
		t.Fatalf("expected proxy.IsAllowedOrigin implicit :443 match")
	}
	if !proxy.IsAllowedOrigin("http://lan-proxy.example.com:80", "127.0.0.1:58900") {
		t.Fatalf("expected proxy.IsAllowedOrigin explicit :80 match")
	}
}

func TestTier1_F4_WSBridgeStripsClientAuthQueryAndSensitiveHeaders(t *testing.T) {
	var (
		mu       sync.Mutex
		capQuery string
		capHdrs  http.Header
	)
	recSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway/status":
			writeJSONResp(w, http.StatusOK, map[string]any{"status": "connected", "gatewayName": "QRec"})
		case "/connect-websocket":
			mu.Lock()
			capQuery = r.URL.RawQuery
			capHdrs = r.Header.Clone()
			mu.Unlock()
			up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			c, err := up.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer c.Close()
			for {
				mt, msg, err := c.ReadMessage()
				if err != nil {
					return
				}
				_ = c.WriteMessage(mt, msg)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer recSrv.Close()

	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:         hubEnv,
		Name:        "F4-Strip-Hub",
		Headless:    true,
		StaticNodes: []string{"lan-q=" + recSrv.URL},
	})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F4-Strip-Phone", "ios", false)

	var ticketResp struct {
		Ticket string `json:"ticket"`
	}
	code, body, err := client.DoJSON(http.MethodPost, "/api/v1/auth/ws-ticket", nil, &ticketResp)
	if err != nil || code != http.StatusOK || ticketResp.Ticket == "" {
		t.Fatalf("POST /api/v1/auth/ws-ticket failed: code=%d err=%v body=%s", code, err, string(body))
	}

	wsClient := client.Clone()
	wsClient.Token = ""
	wsClient.OriginHeader = hubStack.URL()
	wsClient.ForwardedHeaders["X-Forwarded-For"] = "203.0.113.8"

	conn, _, err := wsClient.DialWS(
		"/connect-websocket?node=lan-q&mgy_node=lan-q&ticket="+url.QueryEscape(ticketResp.Ticket)+"&session=keep",
		nil,
		nil,
	)
	if err != nil {
		t.Fatalf("DialWS with ticket failed: %v", err)
	}
	_ = conn.Close()

	mu.Lock()
	q := capQuery
	h := capHdrs.Clone()
	mu.Unlock()
	if q != "session=keep" {
		t.Fatalf("expected RawQuery=session=keep (stripped ticket/node/mgy_node), got %q", q)
	}
	for _, forbidden := range []string{"Origin", "Cookie", "X-Forwarded-For"} {
		if got := h.Get(forbidden); got != "" {
			t.Fatalf("expected WS header %s stripped, got %q", forbidden, got)
		}
	}
}

// =========================================================================
// F5: Offline Snapshots ([节点名·离线]) & hub_routes.json (6 Tier 1 Tests)
// =========================================================================

func TestTier1_F5_OfflineTrajectorySnapshotMarker(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "F5-Traj-Hub",
		Headless:     true,
		HubSecret:    "f5-traj",
		ProbeTimeout: 300 * time.Millisecond,
		ListTimeout:  600 * time.Millisecond,
	})

	alphaEnv := NewNodeEnv(t)
	alphaLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: alphaEnv.WorkspaceRoot, NodeTag: "fa"})
	alphaLS.AddCascade("cid-alpha-1", "Alpha Session", "", map[string]any{"workspaceName": "AlphaRepo"})
	alphaNode := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-Alpha", Env: alphaEnv, MockLS: alphaLS})

	betaEnv := NewNodeEnv(t)
	betaLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: betaEnv.WorkspaceRoot, NodeTag: "fb"})
	betaLS.AddCascade("cid-beta-1", "Beta Session", "", map[string]any{"workspaceName": "BetaRepo"})
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-Beta", Env: betaEnv, MockLS: betaLS})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F5-Phone", "ios", false)

	var warm map[string]any
	code, body, err := client.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", map[string]any{}, &warm)
	if err != nil || code != http.StatusOK || !strings.Contains(string(body), "cid-alpha-1") {
		t.Fatalf("warm trajectories failed: code=%d err=%v body=%s", code, err, string(body))
	}

	alphaNode.Stack.Stop()

	var after struct {
		TrajectorySummaries map[string]map[string]any `json:"trajectorySummaries"`
	}
	code, body, err = client.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", map[string]any{}, &after)
	if err != nil || code != http.StatusOK {
		t.Fatalf("offline GetAllCascadeTrajectories failed: code=%d err=%v body=%s", code, err, string(body))
	}
	aSum, ok := after.TrajectorySummaries["cid-alpha-1"]
	if !ok {
		t.Fatalf("expected cid-alpha-1 offline snapshot in %s", string(body))
	}
	if aSum["hubOffline"] != true {
		t.Fatalf("expected hubOffline=true on cid-alpha-1, got %+v", aSum)
	}
	aWS, _ := aSum["workspaceName"].(string)
	if !strings.Contains(aWS, "[Node-Alpha·离线]") {
		t.Fatalf("expected workspaceName containing [Node-Alpha·离线], got %q", aWS)
	}

	bSum, ok := after.TrajectorySummaries["cid-beta-1"]
	if !ok {
		t.Fatalf("expected cid-beta-1 online in %s", string(body))
	}
	if off, _ := bSum["hubOffline"].(bool); off {
		t.Fatalf("did not expect hubOffline on online cid-beta-1: %+v", bSum)
	}
	bWS, _ := bSum["workspaceName"].(string)
	if strings.Contains(bWS, "·离线") {
		t.Fatalf("did not expect offline marker on online cid-beta-1: %q", bWS)
	}
}

func TestTier1_F5_OfflineProjectsSnapshotMarker(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "F5-Proj-Hub",
		Headless:     true,
		HubSecret:    "f5-proj",
		ProbeTimeout: 300 * time.Millisecond,
		ListTimeout:  600 * time.Millisecond,
	})

	alphaEnv := NewNodeEnv(t)
	alphaLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: alphaEnv.WorkspaceRoot, NodeTag: "pa"})
	alphaLS.AddCascade("cid-pa-1", "Alpha Proj", alphaEnv.WorkspaceRoot, nil)
	alphaNode := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-Alpha", Env: alphaEnv, MockLS: alphaLS})

	betaEnv := NewNodeEnv(t)
	betaLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: betaEnv.WorkspaceRoot, NodeTag: "pb"})
	betaLS.AddCascade("cid-pb-1", "Beta Proj", betaEnv.WorkspaceRoot, nil)
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-Beta", Env: betaEnv, MockLS: betaLS})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F5-Proj-Phone", "ios", false)

	code, body, err := client.DoJSON(http.MethodGet, "/gateway/projects", nil, nil)
	if err != nil || code != http.StatusOK || !strings.Contains(string(body), "Node-Alpha") {
		t.Fatalf("warm /gateway/projects failed: code=%d err=%v body=%s", code, err, string(body))
	}

	alphaNode.Stack.Stop()

	var projects []proxy.ProjectItem
	code, body, err = client.DoJSON(http.MethodGet, "/gateway/projects", nil, &projects)
	if err != nil || code != http.StatusOK {
		t.Fatalf("offline /gateway/projects failed: code=%d err=%v body=%s", code, err, string(body))
	}
	var sawAlphaOff, sawBetaOn bool
	for _, p := range projects {
		if strings.HasPrefix(p.Name, "[Node-Alpha·离线] ") {
			sawAlphaOff = true
		}
		if strings.HasPrefix(p.Name, "[Node-Beta] ") && !strings.Contains(p.Name, "·离线") {
			sawBetaOn = true
		}
	}
	if !sawAlphaOff || !sawBetaOn {
		t.Fatalf("expected offline Node-Alpha and online Node-Beta projects, got %s", string(body))
	}
}

func TestTier1_F5_HubRoutesDebounceAutoFlush(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F5-Deb-Hub",
		Headless:  true,
		HubSecret: "f5-deb",
	})

	nodeEnv := NewNodeEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "deb"})
	ls.AddCascade("cid-deb-1", "Deb Session", "", nil)
	node := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-Deb", Env: nodeEnv, MockLS: ls})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F5-Deb-Phone", "ios", false)

	for _, ep := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", map[string]any{}},
		{http.MethodGet, "/gateway/terminals", nil},
		{http.MethodGet, "/gateway/automations", nil},
	} {
		code, respBody, err := client.DoJSON(ep.method, ep.path, ep.body, nil)
		if err != nil || code != http.StatusOK {
			t.Fatalf("%s %s failed: code=%d err=%v body=%s", ep.method, ep.path, code, err, string(respBody))
		}
	}

	routesPath := filepath.Join(hubEnv.DataDir, "hub_routes.json")
	deadline := time.Now().Add(3 * time.Second)
	var routes struct {
		Cascades    map[string]string `json:"cascades"`
		Terminals   map[string]string `json:"terminals"`
		Sidecars    map[string]string `json:"sidecars"`
		Automations map[string]string `json:"automations"`
	}
	var flushed bool
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(routesPath)
		if err == nil && json.Unmarshal(raw, &routes) == nil {
			if routes.Cascades["cid-deb-1"] == node.NodeID &&
				routes.Terminals["term-deb-1"] == node.NodeID &&
				routes.Sidecars["schedule-deb-1"] == node.NodeID &&
				routes.Automations["schedule-deb-1"] == node.NodeID {
				flushed = true
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !flushed {
		raw, _ := os.ReadFile(routesPath)
		t.Fatalf("expected hub_routes.json auto-flush with all 4 maps for %s, got %s", node.NodeID, string(raw))
	}
	if _, err := os.Stat(routesPath + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("expected no lingering .tmp file after atomic rename, err=%v", err)
	}
}

func TestTier1_F5_RestartHubStackReloadsRoutes(t *testing.T) {
	var (
		mu   sync.Mutex
		hits = map[string]int{}
	)
	nodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.Path]++
		mu.Unlock()
		switch r.URL.Path {
		case "/gateway/status":
			writeJSONResp(w, http.StatusOK, map[string]any{"status": "connected", "gatewayName": "NodeS"})
		case "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"trajectorySummaries": map[string]any{
					"cid-s1": map[string]any{"summary": "S1", "workspaceName": "RepoS"},
				},
			})
		case "/gateway/terminals":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"terminals": []map[string]any{{"terminalId": "term-s1", "title": "zsh"}},
			})
		case "/gateway/automations":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"automations": []map[string]any{{"sidecarId": "auto-s1", "name": "AutoS"}},
				"events":      []any{},
			})
		default:
			writeJSONResp(w, http.StatusOK, map[string]any{"ok": true})
		}
	}))
	defer nodeSrv.Close()

	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:         hubEnv,
		Name:        "F5-Reload-Hub",
		Headless:    true,
		StaticNodes: []string{"NodeS=" + nodeSrv.URL},
	})
	WaitForNodeOnline(t, hubStack, "NodeS", false, 5*time.Second)

	c1 := hubStack.NewClient()
	c1.PairViaSessionAndCode(t, hubEnv.AdminToken, "F5-R1", "ios", false)
	for _, p := range []struct {
		m, path string
		b       any
	}{
		{http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", map[string]any{}},
		{http.MethodGet, "/gateway/terminals", nil},
		{http.MethodGet, "/gateway/automations", nil},
	} {
		code, body, err := c1.DoJSON(p.m, p.path, p.b, nil)
		if err != nil || code != http.StatusOK {
			t.Fatalf("warm %s failed: code=%d err=%v body=%s", p.path, code, err, string(body))
		}
	}

	restarted := RestartHubStack(t, hubStack, GatewayStackOptions{
		Headless:    true,
		StaticNodes: []string{"NodeS=" + nodeSrv.URL},
	})
	WaitForNodeOnline(t, restarted, "NodeS", false, 5*time.Second)

	mu.Lock()
	hits = map[string]int{}
	mu.Unlock()

	c2 := restarted.NewClient()
	c2.PairViaSessionAndCode(t, hubEnv.AdminToken, "F5-R2", "ios", false)

	for _, call := range []struct {
		m, path string
		b       any
		hitPath string
	}{
		{http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage", map[string]any{"cascadeId": "cid-s1", "items": []map[string]any{{"text": "hi"}}}, "/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage"},
		{http.MethodPost, "/gateway/terminal/input", map[string]any{"terminalId": "term-s1", "input": "ls\n"}, "/gateway/terminal/input"},
		{http.MethodPost, "/gateway/automations/manage", map[string]any{"sidecarId": "auto-s1", "action": "restart"}, "/gateway/automations/manage"},
		{http.MethodGet, "/gateway/sidecar-ui/auto-s1/", nil, "/gateway/sidecar-ui/auto-s1/"},
	} {
		code, body, err := c2.DoJSON(call.m, call.path, call.b, nil)
		if err != nil || code != http.StatusOK {
			t.Fatalf("post-restart %s %s failed: code=%d err=%v body=%s", call.m, call.path, code, err, string(body))
		}
		mu.Lock()
		n := hits[call.hitPath]
		mu.Unlock()
		if n != 1 {
			t.Fatalf("expected reloaded route %s to hit NodeS once, got %d", call.hitPath, n)
		}
	}
}

func TestTier1_F5_LocalAndRemoteSnapshotCoexistence(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	localLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: hubEnv.WorkspaceRoot, NodeTag: "loc5"})
	localLS.AddCascade("cid-local-1", "Local Session", "", map[string]any{"workspaceName": "LocalRepo"})

	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "F5-Coexist-Hub",
		Headless:     false,
		MockLS:       localLS,
		HubSecret:    "f5-coexist",
		ProbeTimeout: 300 * time.Millisecond,
		ListTimeout:  600 * time.Millisecond,
	})

	remEnv := NewNodeEnv(t)
	remLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: remEnv.WorkspaceRoot, NodeTag: "rem5"})
	remLS.AddCascade("cid-rem-1", "Remote Session", "", map[string]any{"workspaceName": "RemRepo"})
	remNode := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-Remote", Env: remEnv, MockLS: remLS})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F5-Coexist-Phone", "ios", false)

	if code, _, err := client.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", map[string]any{}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("warm trajectories failed: %d %v", code, err)
	}
	if code, _, err := client.DoJSON(http.MethodGet, "/gateway/projects", nil, nil); err != nil || code != http.StatusOK {
		t.Fatalf("warm projects failed: %d %v", code, err)
	}

	remNode.Stack.Stop()

	var traj struct {
		TrajectorySummaries map[string]map[string]any `json:"trajectorySummaries"`
	}
	code, body, err := client.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", map[string]any{}, &traj)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GetAllCascadeTrajectories failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if locSum := traj.TrajectorySummaries["cid-local-1"]; locSum == nil || locSum["hubOffline"] == true || strings.Contains(locSum["workspaceName"].(string), "·离线") {
		t.Fatalf("local session should remain online without offline marker: %+v", locSum)
	}
	if remSum := traj.TrajectorySummaries["cid-rem-1"]; remSum == nil || remSum["hubOffline"] != true || !strings.Contains(remSum["workspaceName"].(string), "[Node-Remote·离线]") {
		t.Fatalf("remote session should carry offline snapshot marker: %+v", remSum)
	}

	var projects []proxy.ProjectItem
	code, body, err = client.DoJSON(http.MethodGet, "/gateway/projects", nil, &projects)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET /gateway/projects failed: code=%d err=%v body=%s", code, err, string(body))
	}
	var sawLocal, sawRemOff bool
	for _, p := range projects {
		if !strings.Contains(p.Name, "·离线") && strings.Contains(p.Name, filepath.Base(hubEnv.WorkspaceRoot)) {
			sawLocal = true
		}
		if strings.HasPrefix(p.Name, "[Node-Remote·离线] ") {
			sawRemOff = true
		}
	}
	if !sawLocal || !sawRemOff {
		t.Fatalf("expected local online + remote offline project in %s", string(body))
	}
}

func TestTier1_F5_OfflineNodeRecoveryClearsMarker(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "F5-Rec-Hub",
		Headless:     true,
		HubSecret:    "rec-sec",
		ProbeTimeout: 300 * time.Millisecond,
		ListTimeout:  600 * time.Millisecond,
	})

	recEnv := NewNodeEnv(t)
	recLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: recEnv.WorkspaceRoot, NodeTag: "rec5"})
	recLS.AddCascade("cid-rec-1", "Rec Session", "", map[string]any{"workspaceName": "RecRepo"})
	recNode := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-Rec", Env: recEnv, MockLS: recLS})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F5-Rec-Phone", "ios", false)

	_, _, _ = client.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", map[string]any{}, nil)
	_, _, _ = client.DoJSON(http.MethodGet, "/gateway/projects", nil, nil)

	recNode.Stack.Stop()

	var offTraj struct {
		TrajectorySummaries map[string]map[string]any `json:"trajectorySummaries"`
	}
	if code, _, err := client.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", map[string]any{}, &offTraj); err != nil || code != http.StatusOK {
		t.Fatalf("offline traj call failed: %d %v", code, err)
	}
	if offTraj.TrajectorySummaries["cid-rec-1"]["hubOffline"] != true {
		t.Fatalf("expected hubOffline=true while stopped: %+v", offTraj.TrajectorySummaries["cid-rec-1"])
	}

	// Bring the same node back online reusing recEnv.
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-Rec", Env: recEnv, MockLS: recLS, HubSecret: "rec-sec"})

	var onTraj struct {
		TrajectorySummaries map[string]map[string]any `json:"trajectorySummaries"`
	}
	code, body, err := client.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", map[string]any{}, &onTraj)
	if err != nil || code != http.StatusOK {
		t.Fatalf("recovered traj failed: code=%d err=%v body=%s", code, err, string(body))
	}
	sum := onTraj.TrajectorySummaries["cid-rec-1"]
	if sum == nil || sum["hubOffline"] == true || strings.Contains(sum["workspaceName"].(string), "·离线") {
		t.Fatalf("expected offline marker cleared after recovery, got %+v", sum)
	}

	var projects []proxy.ProjectItem
	code, body, err = client.DoJSON(http.MethodGet, "/gateway/projects", nil, &projects)
	if err != nil || code != http.StatusOK {
		t.Fatalf("recovered /gateway/projects failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if len(projects) == 0 {
		t.Fatalf("expected non-empty recovered /gateway/projects, got %s", string(body))
	}
	var sawRecovered bool
	for _, p := range projects {
		if strings.Contains(p.Name, "·离线") {
			t.Fatalf("expected no offline marker in recovered projects, got %+v", projects)
		}
		if strings.Contains(p.Name, filepath.Base(recEnv.WorkspaceRoot)) {
			sawRecovered = true
		}
	}
	if !sawRecovered {
		t.Fatalf("expected recovered project for %s without offline marker, got %+v", filepath.Base(recEnv.WorkspaceRoot), projects)
	}
}

// =========================================================================
// F6: EncodeNodePath / DecodeNodePath Disambiguation (5 Tier 1 Tests)
// =========================================================================

func TestTier1_F6_EncodeDecodeRoundTripAndLocalPassthrough(t *testing.T) {
	enc := hub.EncodeNodePath("mac-studio", "/Users/dev/repo")
	if enc != "/Users/dev/repo [mac-studio]" {
		t.Fatalf("EncodeNodePath = %q, want %q", enc, "/Users/dev/repo [mac-studio]")
	}
	nid, clean, ok := hub.DecodeNodePath(enc)
	if !ok || nid != "mac-studio" || clean != "/Users/dev/repo" {
		t.Fatalf("DecodeNodePath(%q) = (%q, %q, %v)", enc, nid, clean, ok)
	}
	if doubleEnc := hub.EncodeNodePath("mac-studio", enc); doubleEnc != enc {
		t.Fatalf("expected idempotent double-encode %q, got %q", enc, doubleEnc)
	}
	if got := hub.EncodeNodePath(hub.LocalNodeID, "/Users/dev/repo"); got != "/Users/dev/repo" {
		t.Fatalf("LocalNodeID EncodeNodePath = %q, want unchanged", got)
	}
	if got := hub.EncodeNodePath("", "/Users/dev/repo"); got != "/Users/dev/repo" {
		t.Fatalf("empty nodeID EncodeNodePath = %q, want unchanged", got)
	}
}

func TestTier1_F6_CollidingProjectsDisambiguated(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	sharedDir := filepath.Join(hubEnv.WorkspaceRoot, "shared-app")
	if err := os.MkdirAll(sharedDir, 0o755); err != nil {
		t.Fatalf("mkdir sharedDir: %v", err)
	}

	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F6-Collide-Hub",
		Headless:  true,
		HubSecret: "f6-col",
	})

	lsA := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: sharedDir, NodeTag: "ca"})
	lsA.AddCascade("cid-col-a", "A Proj", sharedDir, nil)
	lsB := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: sharedDir, NodeTag: "cb"})
	lsB.AddCascade("cid-col-b", "B Proj", sharedDir, nil)
	nodeA := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-A", MockLS: lsA})
	nodeB := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-B", MockLS: lsB})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F6-Phone", "ios", false)

	var projects []proxy.ProjectItem
	code, body, err := client.DoJSON(http.MethodGet, "/gateway/projects", nil, &projects)
	if err != nil || code != http.StatusOK || len(projects) != 2 {
		t.Fatalf("GET /gateway/projects expected 2 disambiguated projects, got code=%d err=%v body=%s", code, err, string(body))
	}

	wantA := hub.EncodeNodePath(nodeA.NodeID, sharedDir)
	wantB := hub.EncodeNodePath(nodeB.NodeID, sharedDir)
	seenPaths := map[string]string{}
	for _, p := range projects {
		seenPaths[p.Path] = p.ID
	}
	if seenPaths[wantA] == "" || seenPaths[wantB] == "" || seenPaths[wantA] == seenPaths[wantB] {
		t.Fatalf("expected distinct disambiguated paths %q and %q with distinct IDs, got %+v", wantA, wantB, projects)
	}
}

func TestTier1_F6_WorkspaceCreationWithEncodedPath(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	sharedDir := filepath.Join(hubEnv.WorkspaceRoot, "shared-create")
	if err := os.MkdirAll(sharedDir, 0o755); err != nil {
		t.Fatalf("mkdir sharedDir: %v", err)
	}

	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F6-Create-Hub",
		Headless:  true,
		HubSecret: "f6-create",
	})

	lsA := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: sharedDir, NodeTag: "cra"})
	lsB := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: sharedDir, NodeTag: "crb"})
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-A", MockLS: lsA})
	nodeB := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-B", MockLS: lsB})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F6-Create-Phone", "ios", false)
	lsA.ResetRequests()
	lsB.ResetRequests()

	encPath := hub.EncodeNodePath(nodeB.NodeID, sharedDir)
	code, body, err := client.DoJSON(http.MethodPost, "/gateway/projects/create", map[string]any{
		"path": encPath,
		"name": "SharedCreate",
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/projects/create failed: code=%d err=%v body=%s", code, err, string(body))
	}

	code, body, err = client.DoJSON(http.MethodPost, "/gateway/cascade/new", map[string]any{
		"workspaceUri": encPath,
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/cascade/new failed: code=%d err=%v body=%s", code, err, string(body))
	}

	if len(lsA.RequestsFor("CreateProject")) != 0 || len(lsA.RequestsFor("StartCascade")) != 0 {
		t.Fatalf("expected 0 CreateProject/StartCascade hits on Node-A")
	}
	startReqs := lsB.RequestsFor("StartCascade")
	if len(lsB.RequestsFor("CreateProject")) != 1 || len(startReqs) != 1 {
		t.Fatalf("expected 1 CreateProject and 1 StartCascade on Node-B, got create=%d start=%d",
			len(lsB.RequestsFor("CreateProject")), len(startReqs))
	}
	if strings.Contains(string(startReqs[0].Body), "["+nodeB.NodeID+"]") {
		t.Fatalf("expected encoded node tag stripped before forwarding StartCascade, got %s", string(startReqs[0].Body))
	}
}

func TestTier1_F6_FSDirsAndMkdirWithEncodedPath(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	sharedDir := filepath.Join(hubEnv.WorkspaceRoot, "shared-fs")
	if err := os.MkdirAll(sharedDir, 0o755); err != nil {
		t.Fatalf("mkdir sharedDir: %v", err)
	}

	var (
		muA   sync.Mutex
		hitsA = map[string]int{}
	)
	nodeASrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		muA.Lock()
		hitsA[r.URL.Path]++
		muA.Unlock()
		switch r.URL.Path {
		case "/gateway/status":
			writeJSONResp(w, http.StatusOK, map[string]any{"status": "connected", "gatewayName": "Node-A"})
		case "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories":
			writeJSONResp(w, http.StatusOK, map[string]any{"trajectorySummaries": map[string]any{}})
		case "/gateway/fs/dirs", "/gateway/fs/mkdir":
			writeJSONResp(w, http.StatusInternalServerError, map[string]any{"error": "Node-A should not receive Node-B encoded FS request"})
		default:
			writeJSONResp(w, http.StatusNotFound, map[string]any{"error": "not found"})
		}
	}))
	defer nodeASrv.Close()

	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:         hubEnv,
		Name:        "F6-FS-Hub",
		Headless:    true,
		HubSecret:   "f6-fs",
		StaticNodes: []string{"Node-A=" + nodeASrv.URL},
	})
	WaitForNodeOnline(t, hubStack, "Node-A", false, 5*time.Second)

	lsB := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: sharedDir, NodeTag: "fsb"})
	nodeB := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-B", MockLS: lsB})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F6-FS-Phone", "ios", false)

	muA.Lock()
	hitsA = map[string]int{}
	muA.Unlock()

	encPath := hub.EncodeNodePath(nodeB.NodeID, sharedDir)
	var dirsResp struct {
		CurrentPath string `json:"currentPath"`
	}
	code, body, err := client.DoJSON(http.MethodGet, "/gateway/fs/dirs?path="+url.QueryEscape(encPath), nil, &dirsResp)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET /gateway/fs/dirs failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if strings.Contains(dirsResp.CurrentPath, "["+nodeB.NodeID+"]") {
		t.Fatalf("expected clean currentPath without node tag, got %q", dirsResp.CurrentPath)
	}

	code, body, err = client.DoJSON(http.MethodPost, "/gateway/fs/mkdir", map[string]any{
		"parentPath": encPath,
		"name":       "created-sub",
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/fs/mkdir failed: code=%d err=%v body=%s", code, err, string(body))
	}
	fi, err := os.Stat(filepath.Join(sharedDir, "created-sub"))
	if err != nil || !fi.IsDir() {
		t.Fatalf("expected created-sub directory on disk, err=%v", err)
	}
	muA.Lock()
	dirsHitsA := hitsA["/gateway/fs/dirs"]
	mkdirHitsA := hitsA["/gateway/fs/mkdir"]
	muA.Unlock()
	if dirsHitsA != 0 || mkdirHitsA != 0 {
		t.Fatalf("expected 0 /gateway/fs/* hits on Node-A when targeting Node-B encoded path, got dirs=%d mkdir=%d", dirsHitsA, mkdirHitsA)
	}
}

func TestTier1_F6_TerminalCreateAndCloneWithEncodedPath(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	sharedDir := filepath.Join(hubEnv.WorkspaceRoot, "shared-tc")
	if err := os.MkdirAll(sharedDir, 0o755); err != nil {
		t.Fatalf("mkdir sharedDir: %v", err)
	}

	// Offline git server returning 401 Basic challenge so GIT_TERMINAL_PROMPT=0 falls back cleanly to MockLS.CloneGitHubRepo.
	gitMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
		http.Error(w, "auth required", http.StatusUnauthorized)
	}))
	defer gitMock.Close()
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url."+gitMock.URL+"/.insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://github.com/")

	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F6-TC-Hub",
		Headless:  true,
		HubSecret: "f6-tc",
	})
	lsA := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: sharedDir, NodeTag: "tca"})
	lsB := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: sharedDir, NodeTag: "tcb"})
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-A", MockLS: lsA})
	nodeB := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-B", MockLS: lsB})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F6-TC-Phone", "ios", false)
	lsA.ResetRequests()
	lsB.ResetRequests()

	encPath := hub.EncodeNodePath(nodeB.NodeID, sharedDir)
	code, body, err := client.DoJSON(http.MethodPost, "/gateway/terminal/create", map[string]any{
		"cwd": encPath,
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/terminal/create failed: code=%d err=%v body=%s", code, err, string(body))
	}

	var cloneResp struct {
		JobID string `json:"jobId"`
	}
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/projects/clone", map[string]any{
		"repoSlug":  "e2e/app",
		"parentDir": encPath,
		"async":     true,
	}, &cloneResp)
	if err != nil || code != http.StatusOK || cloneResp.JobID == "" {
		t.Fatalf("POST /gateway/projects/clone failed: code=%d err=%v body=%s", code, err, string(body))
	}

	deadline := time.Now().Add(5 * time.Second)
	var done bool
	for time.Now().Before(deadline) {
		var st proxy.CloneJobStatusResponse
		sc, _, err := client.DoJSON(http.MethodGet, "/gateway/projects/clone/status?jobId="+url.QueryEscape(cloneResp.JobID), nil, &st)
		if err == nil && sc == http.StatusOK && (st.Status == "done" || st.Status == "failed") {
			if st.Status != "done" {
				t.Fatalf("expected clone status=done, got %+v", st)
			}
			done = true
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !done {
		t.Fatalf("timed out waiting for async clone job %s", cloneResp.JobID)
	}

	if len(lsA.RequestsFor("CreateTerminal")) != 0 || len(lsA.RequestsFor("CloneGitHubRepo")) != 0 {
		t.Fatalf("expected 0 terminal/clone hits on Node-A")
	}
	termReqs := lsB.RequestsFor("CreateTerminal")
	if len(termReqs) != 1 || strings.Contains(string(termReqs[0].Body), "["+nodeB.NodeID+"]") {
		t.Fatalf("expected 1 clean CreateTerminal on Node-B, got %+v", termReqs)
	}
}

// =========================================================================
// F7: Layer-2 Aggregated Routes (extensions.go) (7 Tier 1 Tests)
// =========================================================================

func TestTier1_F7_AggregatedTerminalsAndLifecycle(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F7-Term-Hub",
		Headless:  true,
		HubSecret: "f7-term",
	})

	envA := NewNodeEnv(t)
	lsA := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envA.WorkspaceRoot, NodeTag: "ta"})
	nodeA := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-A", Env: envA, MockLS: lsA})

	envB := NewNodeEnv(t)
	lsB := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envB.WorkspaceRoot, NodeTag: "tb"})
	nodeB := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-B", Env: envB, MockLS: lsB})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F7-Term-Phone", "ios", false)

	var listResp struct {
		Terminals []map[string]any `json:"terminals"`
	}
	code, body, err := client.DoJSON(http.MethodGet, "/gateway/terminals", nil, &listResp)
	if err != nil || code != http.StatusOK || len(listResp.Terminals) != 2 {
		t.Fatalf("GET /gateway/terminals failed: code=%d err=%v body=%s", code, err, string(body))
	}
	byNode := map[string]map[string]any{}
	for _, item := range listResp.Terminals {
		nid, _ := item["nodeId"].(string)
		byNode[nid] = item
	}
	if titleA, _ := byNode[nodeA.NodeID]["title"].(string); !strings.HasPrefix(titleA, "[Node-A] ") {
		t.Fatalf("expected [Node-A] prefix on terminal title, got %+v", byNode[nodeA.NodeID])
	}
	if titleB, _ := byNode[nodeB.NodeID]["title"].(string); !strings.HasPrefix(titleB, "[Node-B] ") {
		t.Fatalf("expected [Node-B] prefix on terminal title, got %+v", byNode[nodeB.NodeID])
	}

	var createResp struct {
		TerminalID string `json:"terminalId"`
	}
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/terminal/create?node="+url.QueryEscape(nodeB.NodeID), map[string]any{
		"cwd": envB.WorkspaceRoot,
	}, &createResp)
	if err != nil || code != http.StatusOK || createResp.TerminalID == "" {
		t.Fatalf("POST /gateway/terminal/create failed: code=%d err=%v body=%s", code, err, string(body))
	}

	wsConn, _, err := client.DialWS("/gateway/terminal/stream?terminalId="+url.QueryEscape(createResp.TerminalID), nil, nil)
	if err != nil {
		t.Fatalf("DialWS /gateway/terminal/stream failed: %v", err)
	}
	var frames []string
	for i := 0; i < 4; i++ {
		_, msg, rErr := wsConn.ReadMessage()
		if rErr != nil {
			break
		}
		frames = append(frames, string(msg))
		if strings.Contains(string(msg), `"end"`) {
			break
		}
	}
	_ = wsConn.Close()
	joined := strings.Join(frames, "\n")
	if !strings.Contains(joined, "hello from tb") || !strings.Contains(joined, `"type":"end"`) {
		t.Fatalf("expected stream output from tb and end event, got %q", joined)
	}

	lsA.ResetRequests()
	lsB.ResetRequests()

	code, body, err = client.DoJSON(http.MethodPost, "/gateway/terminal/input", map[string]any{
		"terminalId": createResp.TerminalID,
		"input":      "pwd\n",
	}, nil)
	if err != nil || code != http.StatusOK || !strings.Contains(string(body), `"ok":true`) {
		t.Fatalf("POST /gateway/terminal/input failed: code=%d err=%v body=%s", code, err, string(body))
	}

	code, body, err = client.DoJSON(http.MethodPost, "/gateway/terminal/close", map[string]any{
		"terminalId": createResp.TerminalID,
	}, nil)
	if err != nil || code != http.StatusOK || !strings.Contains(string(body), `"ok":true`) {
		t.Fatalf("POST /gateway/terminal/close failed: code=%d err=%v body=%s", code, err, string(body))
	}

	if len(lsB.RequestsFor("SendTerminalInput")) != 1 || len(lsB.RequestsFor("CloseTerminal")) != 1 {
		t.Fatalf("expected input/close routed to nodeB")
	}
	if len(lsA.RequestsFor("SendTerminalInput")) != 0 || len(lsA.RequestsFor("CloseTerminal")) != 0 {
		t.Fatalf("expected 0 terminal input/close on nodeA")
	}
}

func TestTier1_F7_AggregatedAutomationsAndActions(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F7-Auto-Hub",
		Headless:  true,
		HubSecret: "f7-auto",
	})

	envA := NewNodeEnv(t)
	lsA := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envA.WorkspaceRoot, NodeTag: "sa"})
	nodeA := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-A", Env: envA, MockLS: lsA})

	envB := NewNodeEnv(t)
	lsB := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envB.WorkspaceRoot, NodeTag: "sb"})
	nodeB := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-B", Env: envB, MockLS: lsB})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F7-Auto-Phone", "ios", false)

	var autoResp struct {
		Automations []map[string]any `json:"automations"`
	}
	code, body, err := client.DoJSON(http.MethodGet, "/gateway/automations", nil, &autoResp)
	if err != nil || code != http.StatusOK || len(autoResp.Automations) != 2 {
		t.Fatalf("GET /gateway/automations failed: code=%d err=%v body=%s", code, err, string(body))
	}
	byID := map[string]map[string]any{}
	for _, item := range autoResp.Automations {
		sid, _ := item["id"].(string)
		if sid == "" {
			sid, _ = item["sidecarId"].(string)
		}
		byID[sid] = item
	}
	if byID["schedule-sa-1"]["nodeId"] != nodeA.NodeID || !strings.HasPrefix(byID["schedule-sa-1"]["name"].(string), "[Node-A] ") {
		t.Fatalf("unexpected Node-A automation item: %+v", byID["schedule-sa-1"])
	}
	if byID["schedule-sb-1"]["nodeId"] != nodeB.NodeID || !strings.HasPrefix(byID["schedule-sb-1"]["name"].(string), "[Node-B] ") {
		t.Fatalf("unexpected Node-B automation item: %+v", byID["schedule-sb-1"])
	}

	lsA.ResetRequests()
	lsB.ResetRequests()

	code, body, err = client.DoJSON(http.MethodPost, "/gateway/automations/manage", map[string]any{
		"sidecarId": "schedule-sb-1",
		"action":    "restart",
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/automations/manage failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if len(lsB.RequestsFor("ManageSidecar")) != 1 || len(lsA.RequestsFor("ManageSidecar")) != 0 {
		t.Fatalf("expected ManageSidecar routed only to Node-B, got A=%d B=%d", len(lsA.RequestsFor("ManageSidecar")), len(lsB.RequestsFor("ManageSidecar")))
	}

	lsB.ResetRequests()
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/automations/create?node="+url.QueryEscape(nodeB.NodeID), map[string]any{
		"name":   "nightly",
		"cron":   "0 0 * * *",
		"prompt": "check",
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/automations/create failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if len(lsB.RequestsFor("ManageSidecar")) == 0 || len(lsA.RequestsFor("ManageSidecar")) != 0 {
		t.Fatalf("expected automations/create ManageSidecar on Node-B only")
	}
}

func TestTier1_F7_SidecarUIRouteAndStickyCookie(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F7-Sidecar-Hub",
		Headless:  true,
		HubSecret: "f7-sidecar",
	})

	envA := NewNodeEnv(t)
	lsA := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envA.WorkspaceRoot, NodeTag: "sca"})
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-A", Env: envA, MockLS: lsA})

	envB := NewNodeEnv(t)
	lsB := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envB.WorkspaceRoot, NodeTag: "scb"})
	nodeB := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-B", Env: envB, MockLS: lsB})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F7-Sidecar-Phone", "ios", false)

	resp, body, err := client.Do(http.MethodGet, "/gateway/sidecar-ui/schedule-scb-1/?node="+url.QueryEscape(nodeB.NodeID), nil, nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /gateway/sidecar-ui/schedule-scb-1/ failed: resp=%v err=%v body=%s", resp, err, string(body))
	}
	var scOut map[string]any
	if err := json.Unmarshal(body, &scOut); err != nil || scOut["path"] != "/" {
		t.Fatalf("unexpected sidecar UI response: %s", string(body))
	}

	var sticky *http.Cookie
	for _, ck := range resp.Cookies() {
		if ck.Name == "mgy_sidecar_node" {
			sticky = ck
		}
	}
	if sticky == nil || sticky.Value != nodeB.NodeID || sticky.Path != "/gateway/sidecar-ui/" || !sticky.HttpOnly || sticky.SameSite != http.SameSiteLaxMode {
		t.Fatalf("unexpected mgy_sidecar_node cookie: %+v", sticky)
	}

	lsA.ResetRequests()
	resp2, body2, err := client.Do(
		http.MethodGet,
		"/gateway/sidecar-ui/schedule-scb-1/sub/asset.json",
		nil,
		map[string]string{"Cookie": sticky.Name + "=" + sticky.Value},
	)
	if err != nil || resp2.StatusCode != http.StatusOK {
		t.Fatalf("follow-up sidecar-ui with sticky cookie failed: resp=%v err=%v body=%s", resp2, err, string(body2))
	}
	var scOut2 map[string]any
	if err := json.Unmarshal(body2, &scOut2); err != nil || scOut2["path"] != "/sub/asset.json" {
		t.Fatalf("expected path=/sub/asset.json from nodeB sidecar, got %s", string(body2))
	}
	if len(lsA.RequestsFor("GetSidecars")) != 0 {
		t.Fatalf("expected sticky cookie request routed to Node-B, not Node-A")
	}
}

func TestTier1_F7_ProjectCreateAndAsyncCloneStatus(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	nodeEnv := NewNodeEnv(t)
	projDir := filepath.Join(nodeEnv.WorkspaceRoot, "my-proj")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatalf("mkdir projDir: %v", err)
	}

	gitMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
		http.Error(w, "auth required", http.StatusUnauthorized)
	}))
	defer gitMock.Close()
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url."+gitMock.URL+"/.insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://github.com/")

	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F7-Clone-Hub",
		Headless:  true,
		HubSecret: "f7-clone",
	})
	lsB := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "clb"})
	nodeB := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-B", Env: nodeEnv, MockLS: lsB})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F7-Clone-Phone", "ios", false)

	var createResp struct {
		OK      bool              `json:"ok"`
		Project proxy.ProjectItem `json:"project"`
	}
	code, body, err := client.DoJSON(http.MethodPost, "/gateway/projects/create", map[string]any{
		"nodeId": nodeB.NodeID,
		"path":   projDir,
		"name":   "MyProj",
	}, &createResp)
	if err != nil || code != http.StatusOK || !createResp.OK || createResp.Project.Name != "MyProj" {
		t.Fatalf("POST /gateway/projects/create failed: code=%d err=%v body=%s", code, err, string(body))
	}

	var cloneResp struct {
		JobID string `json:"jobId"`
	}
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/projects/clone", map[string]any{
		"nodeId":    nodeB.NodeID,
		"repoSlug":  "e2e/demo",
		"parentDir": nodeEnv.WorkspaceRoot,
		"async":     true,
	}, &cloneResp)
	if err != nil || code != http.StatusOK || cloneResp.JobID == "" {
		t.Fatalf("POST /gateway/projects/clone failed: code=%d err=%v body=%s", code, err, string(body))
	}

	deadline := time.Now().Add(5 * time.Second)
	var final proxy.CloneJobStatusResponse
	for time.Now().Before(deadline) {
		sc, _, err := client.DoJSON(http.MethodGet, "/gateway/projects/clone/status?jobId="+url.QueryEscape(cloneResp.JobID), nil, &final)
		if err == nil && sc == http.StatusOK && (final.Status == "done" || final.Status == "failed") {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if final.Status != "done" || !final.OK {
		t.Fatalf("expected clone status done, got %+v", final)
	}
	if len(lsB.RequestsFor("CloneGitHubRepo")) == 0 {
		t.Fatalf("expected MockLS CloneGitHubRepo fallback invoked")
	}
}

func TestTier1_F7_ProjectCloneCancel(t *testing.T) {
	closedCh := make(chan struct{})
	slowGit := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-closedCh:
		}
	}))
	t.Cleanup(func() {
		close(closedCh)
		slowGit.Close()
	})

	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url."+slowGit.URL+"/.insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://github.com/")

	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F7-Cancel-Hub",
		Headless:  true,
		HubSecret: "f7-cancel",
	})
	nodeEnv := NewNodeEnv(t)
	lsB := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "cnc"})
	nodeB := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-B", Env: nodeEnv, MockLS: lsB})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F7-Cancel-Phone", "ios", false)

	var cloneResp struct {
		JobID string `json:"jobId"`
	}
	code, body, err := client.DoJSON(http.MethodPost, "/gateway/projects/clone", map[string]any{
		"nodeId":    nodeB.NodeID,
		"repoSlug":  "e2e/slow",
		"parentDir": nodeEnv.WorkspaceRoot,
		"async":     true,
	}, &cloneResp)
	if err != nil || code != http.StatusOK || cloneResp.JobID == "" {
		t.Fatalf("POST /gateway/projects/clone failed: code=%d err=%v body=%s", code, err, string(body))
	}

	var stResp proxy.CloneJobStatusResponse
	code, body, err = client.DoJSON(http.MethodGet, "/gateway/projects/clone/status?jobId="+url.QueryEscape(cloneResp.JobID), nil, &stResp)
	if err != nil || code != http.StatusOK || stResp.Status != "cloning" {
		t.Fatalf("expected status=cloning, got code=%d err=%v body=%s", code, err, string(body))
	}

	var cancelResp proxy.CloneJobStatusResponse
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/projects/clone/cancel", map[string]any{
		"jobId": cloneResp.JobID,
	}, &cancelResp)
	if err != nil || code != http.StatusOK || cancelResp.Status != "cancelled" || cancelResp.OK {
		t.Fatalf("expected cancelled job status with ok=false, got code=%d err=%v body=%s", code, err, string(body))
	}
}

func TestTier1_F7_FSDirsAndMkdir(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F7-FS-Hub",
		Headless:  true,
		HubSecret: "f7-fs",
	})
	nodeEnv := NewNodeEnv(t)
	if err := os.MkdirAll(filepath.Join(nodeEnv.WorkspaceRoot, "existingSub"), 0o755); err != nil {
		t.Fatalf("mkdir existingSub: %v", err)
	}
	lsB := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "fs7"})
	nodeB := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-B", Env: nodeEnv, MockLS: lsB})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F7-FS-Phone", "ios", false)

	var dirsResp struct {
		Entries []struct {
			Name string `json:"name"`
		} `json:"entries"`
	}
	code, body, err := client.DoJSON(http.MethodGet, "/gateway/fs/dirs?node="+url.QueryEscape(nodeB.NodeID)+"&path="+url.QueryEscape(nodeEnv.WorkspaceRoot), nil, &dirsResp)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET /gateway/fs/dirs failed: code=%d err=%v body=%s", code, err, string(body))
	}
	var sawExisting bool
	for _, e := range dirsResp.Entries {
		if e.Name == "existingSub" {
			sawExisting = true
		}
	}
	if !sawExisting {
		t.Fatalf("expected existingSub in /gateway/fs/dirs entries: %s", string(body))
	}

	var mkdirResp struct {
		OK bool `json:"ok"`
	}
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/fs/mkdir", map[string]any{
		"nodeId":     nodeB.NodeID,
		"parentPath": nodeEnv.WorkspaceRoot,
		"name":       "made-by-e2e",
	}, &mkdirResp)
	if err != nil || code != http.StatusOK || !mkdirResp.OK {
		t.Fatalf("POST /gateway/fs/mkdir failed: code=%d err=%v body=%s", code, err, string(body))
	}
	fi, err := os.Stat(filepath.Join(nodeEnv.WorkspaceRoot, "made-by-e2e"))
	if err != nil || !fi.IsDir() {
		t.Fatalf("expected made-by-e2e dir on disk, err=%v", err)
	}
}

func TestTier1_F7_SubagentStopAndHiddenProbe(t *testing.T) {
	var (
		muA   sync.Mutex
		hitsA = map[string]int{}
	)
	nodeASrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		muA.Lock()
		hitsA[r.URL.Path]++
		muA.Unlock()
		switch r.URL.Path {
		case "/gateway/status":
			writeJSONResp(w, http.StatusOK, map[string]any{"status": "connected", "gatewayName": "Node-A"})
		case "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories":
			writeJSONResp(w, http.StatusOK, map[string]any{"trajectorySummaries": map[string]any{}})
		case "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory":
			writeJSONResp(w, http.StatusNotFound, map[string]any{"code": "not_found"})
		default:
			writeJSONResp(w, http.StatusNotFound, map[string]any{"error": "not found"})
		}
	}))
	defer nodeASrv.Close()

	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "F7-Sub-Hub",
		Headless:     true,
		HubSecret:    "f7-sub",
		StaticNodes:  []string{"Node-A=" + nodeASrv.URL},
		ProbeTimeout: 500 * time.Millisecond,
	})
	WaitForNodeOnline(t, hubStack, "Node-A", false, 5*time.Second)

	envB := NewNodeEnv(t)
	lsB := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envB.WorkspaceRoot, NodeTag: "subb"})
	lsB.AddSubagent("sub-vis-1", "cid-parent-b", "Visible Sub", "")
	lsB.AddHiddenSubagent("sub-hid-1", "cid-parent-b", "Hidden Sub", "")
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-B", Env: envB, MockLS: lsB})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F7-Sub-Phone", "ios", false)

	muA.Lock()
	hitsA = map[string]int{}
	muA.Unlock()
	lsB.ResetRequests()

	var stopResp struct {
		Success bool     `json:"success"`
		Stopped []string `json:"stopped"`
	}
	code, body, err := client.DoJSON(http.MethodPost, "/gateway/subagent/stop", map[string]any{
		"conversationId": "sub-vis-1",
	}, &stopResp)
	if err != nil || code != http.StatusOK || !stopResp.Success || len(stopResp.Stopped) != 1 || stopResp.Stopped[0] != "sub-vis-1" {
		t.Fatalf("POST /gateway/subagent/stop failed: code=%d err=%v body=%s (lsB=%+v)", code, err, string(body), lsB.Requests())
	}
	muA.Lock()
	stopHitsA := hitsA["/gateway/subagent/stop"]
	forceStopHitsA := hitsA["/api/exa.language_server_pb.LanguageServerService/ForceStopCascadeTree"]
	muA.Unlock()
	if len(lsB.RequestsFor("ForceStopCascadeTree")) != 1 || stopHitsA != 0 || forceStopHitsA != 0 {
		t.Fatalf("expected ForceStopCascadeTree on Node-B only, got stopHitsA=%d forceStopHitsA=%d", stopHitsA, forceStopHitsA)
	}

	muA.Lock()
	hitsA = map[string]int{}
	muA.Unlock()
	lsB.ResetRequests()

	code, body, err = client.DoJSON(http.MethodGet, "/gateway/artifacts/snapshots?cascadeId=sub-hid-1", nil, nil)
	if err != nil || code != http.StatusOK || !strings.Contains(string(body), "plan.md") {
		t.Fatalf("GET /gateway/artifacts/snapshots for hidden subagent failed: code=%d err=%v body=%s", code, err, string(body))
	}
	muA.Lock()
	probeHitsA := hitsA["/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory"]
	snapHitsA := hitsA["/gateway/artifacts/snapshots"]
	lsSnapHitsA := hitsA["/api/exa.language_server_pb.LanguageServerService/GetArtifactSnapshots"]
	forceStopHitsA2 := hitsA["/api/exa.language_server_pb.LanguageServerService/ForceStopCascadeTree"]
	muA.Unlock()
	if probeHitsA < 1 {
		t.Fatalf("expected Node-A to receive GetCascadeTrajectory probe (>=1), got %d", probeHitsA)
	}
	if len(lsB.RequestsFor("GetCascadeTrajectory")) < 1 {
		t.Fatalf("expected Node-B lsB to receive GetCascadeTrajectory probe (>=1), got %d", len(lsB.RequestsFor("GetCascadeTrajectory")))
	}
	if len(lsB.RequestsFor("GetArtifactSnapshots")) != 1 || snapHitsA != 0 || lsSnapHitsA != 0 || forceStopHitsA2 != 0 {
		t.Fatalf("expected GetArtifactSnapshots on Node-B only after hidden probe, got snapHitsA=%d lsSnapHitsA=%d forceStopHitsA=%d B=%d",
			snapHitsA, lsSnapHitsA, forceStopHitsA2, len(lsB.RequestsFor("GetArtifactSnapshots")))
	}
}

// =========================================================================
// F8: Node Permission Policies & Default Split (6 Tier 1 Tests)
// =========================================================================

func TestTier1_F8_ReadOnlyAllowsReadRPCsAndBlocksWrites(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F8-RO-Hub",
		Headless:  true,
		HubSecret: "f8-ro",
	})
	nodeEnv := NewNodeEnv(t)
	lsRO := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "ro1"})
	lsRO.AddCascade("cid-ro-1", "RO Session", "", nil)
	nodeRO := StartLANNode(t, hubStack, NodeStackOptions{
		Name:     "Node-RO",
		Env:      nodeEnv,
		MockLS:   lsRO,
		ReadOnly: true,
	})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F8-RO-Phone", "ios", false)

	// Reads must succeed (200 OK).
	for _, rCall := range []struct {
		m, p string
		b    any
	}{
		{http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", map[string]any{}},
		{http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory", map[string]any{"cascadeId": "cid-ro-1"}},
		{http.MethodGet, "/gateway/fs/dirs?node=" + url.QueryEscape(nodeRO.NodeID) + "&path=" + url.QueryEscape(nodeEnv.WorkspaceRoot), nil},
		{http.MethodGet, "/gateway/terminals", nil},
	} {
		code, body, err := client.DoJSON(rCall.m, rCall.p, rCall.b, nil)
		if err != nil || code != http.StatusOK {
			t.Fatalf("ReadOnly read %s %s failed: code=%d err=%v body=%s", rCall.m, rCall.p, code, err, string(body))
		}
	}

	lsRO.ResetRequests()

	// Writes must return 403 Forbidden with "read-only" and zero MockLS write hits.
	for _, wCall := range []struct {
		p string
		b any
	}{
		{"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage", map[string]any{"cascadeId": "cid-ro-1", "items": []map[string]any{{"text": "blocked"}}}},
		{"/gateway/fs/mkdir", map[string]any{"nodeId": nodeRO.NodeID, "parentPath": nodeEnv.WorkspaceRoot, "name": "ro-dir"}},
		{"/gateway/terminal/create?node=" + url.QueryEscape(nodeRO.NodeID), map[string]any{"cwd": nodeEnv.WorkspaceRoot}},
		{"/gateway/projects/create", map[string]any{"nodeId": nodeRO.NodeID, "path": nodeEnv.WorkspaceRoot}},
		{"/gateway/automations/create?node=" + url.QueryEscape(nodeRO.NodeID), map[string]any{"name": "ro-job", "cron": "0 * * * *", "prompt": "hi"}},
		{"/gateway/subagent/stop?node=" + url.QueryEscape(nodeRO.NodeID), map[string]any{"conversationId": "cid-ro-1"}},
	} {
		code, body, err := client.DoJSON(http.MethodPost, wCall.p, wCall.b, nil)
		if err != nil || code != http.StatusForbidden || !strings.Contains(strings.ToLower(string(body)), "read-only") {
			t.Fatalf("expected 403 read-only for %s, got code=%d err=%v body=%s", wCall.p, code, err, string(body))
		}
	}

	for _, rpc := range []string{"SendUserCascadeMessage", "CreateTerminal", "CreateProject", "ManageSidecar", "ForceStopCascadeTree"} {
		if got := len(lsRO.RequestsFor(rpc)); got != 0 {
			t.Fatalf("expected 0 %s calls on ReadOnly MockLS, got %d", rpc, got)
		}
	}
}

func TestTier1_F8_ReadOnlyDefaultVsWriteDefaultSplit(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	envRO := NewNodeEnv(t)
	envRW := NewNodeEnv(t)

	lsRO := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envRO.WorkspaceRoot, NodeTag: "sro"})
	lsRW := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envRW.WorkspaceRoot, NodeTag: "srw"})

	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F8-Split-Hub",
		Headless:  true,
		HubSecret: "f8-split",
	})
	nodeRO := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-RO", Env: envRO, MockLS: lsRO, ReadOnly: true})
	nodeRW := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-RW", Env: envRW, MockLS: lsRW, ReadOnly: false})

	// Configure ReadOnlyDefault / WriteDefault via restart on the same persisted nodes.
	hubStack = RestartHubStack(t, hubStack, GatewayStackOptions{
		Headless:        true,
		HubSecret:       "f8-split",
		ReadOnlyDefault: nodeRO.NodeID,
		WriteDefault:    nodeRW.NodeID,
	})
	WaitForNodeOnline(t, hubStack, nodeRO.NodeID, false, 5*time.Second)
	WaitForNodeOnline(t, hubStack, nodeRW.NodeID, false, 5*time.Second)

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F8-Split-Phone", "ios", false)

	lsRO.ResetRequests()
	lsRW.ResetRequests()

	for _, rCall := range []struct {
		m, p string
		b    any
	}{
		{http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectorySteps", map[string]any{}},
		{http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/ListBackgroundTasks", map[string]any{}},
	} {
		code, body, err := client.DoJSON(rCall.m, rCall.p, rCall.b, nil)
		if err != nil || code != http.StatusOK {
			t.Fatalf("unscoped read %s failed: code=%d err=%v body=%s", rCall.p, code, err, string(body))
		}
	}
	if len(lsRO.RequestsFor("GetCascadeTrajectorySteps")) != 1 || len(lsRO.RequestsFor("ListBackgroundTasks")) != 1 {
		t.Fatalf("expected unscoped reads routed to ReadOnlyDefault nodeRO (RO=%v RW=%v)", lsRO.Requests(), lsRW.Requests())
	}
	if len(lsRW.RequestsFor("GetCascadeTrajectorySteps")) != 0 || len(lsRW.RequestsFor("ListBackgroundTasks")) != 0 {
		t.Fatalf("expected 0 unscoped read hits on nodeRW")
	}

	lsRO.ResetRequests()
	lsRW.ResetRequests()

	for _, wCall := range []struct {
		p string
		b any
	}{
		{"/gateway/cascade/new", map[string]any{}},
		{"/gateway/terminal/create", map[string]any{}},
	} {
		code, body, err := client.DoJSON(http.MethodPost, wCall.p, wCall.b, nil)
		if err != nil || code != http.StatusOK {
			t.Fatalf("unscoped write %s failed: code=%d err=%v body=%s", wCall.p, code, err, string(body))
		}
	}
	if len(lsRW.RequestsFor("StartCascade")) != 1 || len(lsRW.RequestsFor("CreateTerminal")) != 1 {
		t.Fatalf("expected unscoped writes routed to WriteDefault nodeRW")
	}
	if len(lsRO.RequestsFor("StartCascade")) != 0 || len(lsRO.RequestsFor("CreateTerminal")) != 0 {
		t.Fatalf("expected 0 unscoped write hits on nodeRO")
	}
}

func TestTier1_F8_DenyPathsBlocksTargetedOpsAndAllowsSibling(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F8-Deny-Hub",
		Headless:  true,
		HubSecret: "f8-deny",
	})
	nodeEnv := NewNodeEnv(t)
	secretDir := filepath.Join(nodeEnv.WorkspaceRoot, "secret")
	publicDir := filepath.Join(nodeEnv.WorkspaceRoot, "public")
	secret2Dir := filepath.Join(nodeEnv.WorkspaceRoot, "secret2")
	for _, d := range []string{secretDir, publicDir, secret2Dir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "dn1"})
	node := StartLANNode(t, hubStack, NodeStackOptions{
		Name:      "Node-Deny",
		Env:       nodeEnv,
		MockLS:    ls,
		DenyPaths: []string{secretDir},
	})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F8-Deny-Phone", "ios", false)

	deniedTarget := filepath.Join(secretDir, "file.txt")
	for _, call := range []struct {
		m, p string
		b    any
	}{
		{http.MethodGet, "/gateway/fs/dirs?node=" + url.QueryEscape(node.NodeID) + "&path=" + url.QueryEscape(deniedTarget), nil},
		{http.MethodPost, "/gateway/fs/mkdir", map[string]any{"nodeId": node.NodeID, "parentPath": secretDir, "name": "sub"}},
		{http.MethodPost, "/gateway/terminal/create?node=" + url.QueryEscape(node.NodeID), map[string]any{"cwd": deniedTarget}},
		{http.MethodPost, "/gateway/projects/create", map[string]any{"nodeId": node.NodeID, "path": deniedTarget}},
	} {
		code, body, err := client.DoJSON(call.m, call.p, call.b, nil)
		if err != nil || code != http.StatusForbidden || !strings.Contains(string(body), "denied by node policy") {
			t.Fatalf("expected 403 denied by node policy for %s %s, got code=%d err=%v body=%s", call.m, call.p, code, err, string(body))
		}
	}

	for _, allowed := range []string{publicDir, secret2Dir} {
		code, body, err := client.DoJSON(http.MethodGet, "/gateway/fs/dirs?node="+url.QueryEscape(node.NodeID)+"&path="+url.QueryEscape(allowed), nil, nil)
		if err != nil || code != http.StatusOK {
			t.Fatalf("expected 200 on sibling path %s, got code=%d err=%v body=%s", allowed, code, err, string(body))
		}
		code, body, err = client.DoJSON(http.MethodPost, "/gateway/terminal/create?node="+url.QueryEscape(node.NodeID), map[string]any{"cwd": allowed}, nil)
		if err != nil || code != http.StatusOK {
			t.Fatalf("expected 200 terminal/create on %s, got code=%d err=%v body=%s", allowed, code, err, string(body))
		}
	}
	code, body, err := client.DoJSON(http.MethodPost, "/gateway/fs/mkdir", map[string]any{"nodeId": node.NodeID, "parentPath": publicDir, "name": "ok-sub"}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("expected 200 mkdir on publicDir, got code=%d err=%v body=%s", code, err, string(body))
	}
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/projects/create", map[string]any{"nodeId": node.NodeID, "path": publicDir}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("expected 200 projects/create on publicDir, got code=%d err=%v body=%s", code, err, string(body))
	}
}

func TestTier1_F8_ActiveFilterOverridesDefaultSplit(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	envRO := NewNodeEnv(t)
	envRW := NewNodeEnv(t)

	lsRO := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envRO.WorkspaceRoot, NodeTag: "fro"})
	lsRW := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envRW.WorkspaceRoot, NodeTag: "frw"})

	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F8-Filter-Hub",
		Headless:  true,
		HubSecret: "f8-filter",
	})
	nodeRO := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-RO", Env: envRO, MockLS: lsRO, ReadOnly: true})
	nodeRW := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-RW", Env: envRW, MockLS: lsRW, ReadOnly: false})

	hubStack = RestartHubStack(t, hubStack, GatewayStackOptions{
		Headless:        true,
		HubSecret:       "f8-filter",
		ReadOnlyDefault: nodeRO.NodeID,
		WriteDefault:    nodeRW.NodeID,
	})
	WaitForNodeOnline(t, hubStack, nodeRO.NodeID, false, 5*time.Second)
	WaitForNodeOnline(t, hubStack, nodeRW.NodeID, false, 5*time.Second)

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F8-Filter-Phone", "ios", false)

	code, body, err := client.DoJSON(http.MethodPost, "/gateway/hub/filter", map[string]any{"node_id": nodeRW.NodeID}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/hub/filter failed: code=%d err=%v body=%s", code, err, string(body))
	}
	lsRO.ResetRequests()
	lsRW.ResetRequests()

	code, body, err = client.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/ListBackgroundTasks", map[string]any{}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("ListBackgroundTasks under filter failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if len(lsRW.RequestsFor("ListBackgroundTasks")) != 1 || len(lsRO.RequestsFor("ListBackgroundTasks")) != 0 {
		t.Fatalf("expected ListBackgroundTasks routed to filtered nodeRW, got RO=%d RW=%d",
			len(lsRO.RequestsFor("ListBackgroundTasks")), len(lsRW.RequestsFor("ListBackgroundTasks")))
	}

	code, body, err = client.DoJSON(http.MethodPost, "/gateway/hub/filter", map[string]any{"node_id": "all"}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("reset filter failed: code=%d err=%v body=%s", code, err, string(body))
	}
	lsRO.ResetRequests()
	lsRW.ResetRequests()

	code, body, err = client.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/ListBackgroundTasks", map[string]any{}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("ListBackgroundTasks after reset failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if len(lsRO.RequestsFor("ListBackgroundTasks")) != 1 || len(lsRW.RequestsFor("ListBackgroundTasks")) != 0 {
		t.Fatalf("expected ListBackgroundTasks back on ReadOnlyDefault nodeRO, got RO=%d RW=%d",
			len(lsRO.RequestsFor("ListBackgroundTasks")), len(lsRW.RequestsFor("ListBackgroundTasks")))
	}
}

func TestTier1_F8_ToggleReadOnlyViaSetNodePolicy(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F8-Tog-Hub",
		Headless:  true,
		HubSecret: "f8-tog",
	})
	nodeEnv := NewNodeEnv(t)
	secretDir := filepath.Join(nodeEnv.WorkspaceRoot, "secret")
	_ = os.MkdirAll(secretDir, 0o755)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "tog"})
	ls.AddCascade("cid-tog-1", "Toggle Session", "", nil)
	nodeA := StartLANNode(t, hubStack, NodeStackOptions{
		Name:      "Node-A",
		Env:       nodeEnv,
		MockLS:    ls,
		ReadOnly:  true,
		DenyPaths: []string{secretDir},
	})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F8-Tog-Phone", "ios", false)

	code, _, err := client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		map[string]any{"cascadeId": "cid-tog-1", "items": []map[string]any{{"text": "blocked"}}},
		nil,
	)
	if err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 while ReadOnly=true, got code=%d err=%v", code, err)
	}

	SetNodePolicy(t, hubStack, nodeA.NodeID, false, []string{secretDir})

	code, body, err := client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		map[string]any{"cascadeId": "cid-tog-1", "items": []map[string]any{{"text": "allowed"}}},
		nil,
	)
	if err != nil || code != http.StatusOK {
		t.Fatalf("expected 200 after clearing ReadOnly, got code=%d err=%v body=%s", code, err, string(body))
	}

	code, _, err = client.DoJSON(
		http.MethodGet,
		"/gateway/fs/dirs?node="+url.QueryEscape(nodeA.NodeID)+"&path="+url.QueryEscape(secretDir),
		nil,
		nil,
	)
	if err != nil || code != http.StatusForbidden {
		t.Fatalf("expected DenyPaths still 403 after clearing ReadOnly, got code=%d err=%v", code, err)
	}
}

func TestTier1_F8_ExplicitNodePolicyCheck(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F8-Exp-Hub",
		Headless:  true,
		HubSecret: "f8-exp",
	})
	envRW := NewNodeEnv(t)
	lsRW := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envRW.WorkspaceRoot, NodeTag: "exrw"})
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-RW", Env: envRW, MockLS: lsRW})

	envRO := NewNodeEnv(t)
	secretDir := filepath.Join(envRO.WorkspaceRoot, "secret")
	_ = os.MkdirAll(secretDir, 0o755)
	lsRO := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envRO.WorkspaceRoot, NodeTag: "exro"})
	nodeRO := StartLANNode(t, hubStack, NodeStackOptions{
		Name:      "Node-RO",
		Env:       envRO,
		MockLS:    lsRO,
		ReadOnly:  true,
		DenyPaths: []string{secretDir},
	})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F8-Exp-Phone", "ios", false)
	lsRW.ResetRequests()

	code, _, err := client.DoJSON(http.MethodPost, "/gateway/terminal/create?node="+url.QueryEscape(nodeRO.NodeID), map[string]any{"cwd": envRO.WorkspaceRoot}, nil)
	if err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 on explicit ReadOnly node terminal/create, got code=%d err=%v", code, err)
	}
	code, _, err = client.DoJSON(http.MethodPost, "/gateway/projects/create", map[string]any{"nodeId": nodeRO.NodeID, "path": secretDir}, nil)
	if err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 on explicit ReadOnly+DenyPaths projects/create, got code=%d err=%v", code, err)
	}
	if len(lsRW.RequestsFor("CreateTerminal")) != 0 || len(lsRW.RequestsFor("CreateProject")) != 0 {
		t.Fatalf("expected 0 fallback hits on writable nodeRW")
	}
}

// =========================================================================
// F9: Reverse Proxy Polish & Push Redact Label (6 Tier 1 Tests)
// =========================================================================

func TestTier1_F9_HostcheckPort80And443Normalization(t *testing.T) {
	t.Setenv("MULTIGRAVITY_ALLOWED_ORIGINS", "https://hub.example.com:443,http://lan-proxy.example.com:80")
	t.Setenv("ALLOWED_ORIGINS", "https://alt.example.com")

	for _, tc := range []struct {
		origin string
		host   string
	}{
		{"https://hub.example.com", "127.0.0.1:58900"},
		{"https://hub.example.com:443", "127.0.0.1:58900"},
		{"http://lan-proxy.example.com", "127.0.0.1:58900"},
		{"http://lan-proxy.example.com:80", "127.0.0.1:58900"},
		{"https://alt.example.com:443", "127.0.0.1:58900"},
	} {
		rPost := httptest.NewRequest(http.MethodPost, "/gateway/hub/filter", nil)
		rPost.Host = tc.host
		rPost.Header.Set("Origin", tc.origin)
		if !auth.ImplicitTrustRequestOK(rPost) {
			t.Fatalf("ImplicitTrustRequestOK(%q) = false, want true", tc.origin)
		}
		if !auth.CookieWriteCSRFOK(rPost) {
			t.Fatalf("CookieWriteCSRFOK(%q) = false, want true", tc.origin)
		}
		rWS := httptest.NewRequest(http.MethodGet, "/gateway/events", nil)
		rWS.Host = tc.host
		rWS.Header.Set("Origin", tc.origin)
		if !auth.CookieWSOriginOK(rWS) {
			t.Fatalf("CookieWSOriginOK(%q) = false, want true", tc.origin)
		}
		if !proxy.IsAllowedOrigin(tc.origin, tc.host) {
			t.Fatalf("proxy.IsAllowedOrigin(%q, %q) = false, want true", tc.origin, tc.host)
		}
	}
}

func TestTier1_F9_CookieCSRFSameOriginViaReverseProxy(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: hubEnv.WorkspaceRoot})
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:    hubEnv,
		Name:   "F9-CSRF-Hub",
		MockLS: ls,
	})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F9-Cookie-Browser", "web", false)

	for _, tc := range []struct {
		host   string
		origin string
	}{
		{"rp.example.com", "https://rp.example.com:443"},
		{"rp.example.com:443", "https://rp.example.com"},
	} {
		cc := client.Clone()
		cc.Token = ""
		cc.HostHeader = tc.host
		cc.OriginHeader = tc.origin

		code, body, err := cc.DoJSON(http.MethodPost, "/gateway/hub/filter", map[string]any{"node_id": "all"}, nil)
		if err != nil || code != http.StatusOK {
			t.Fatalf("expected 200 same-origin :443 normalized CSRF check for host=%q origin=%q, got code=%d err=%v body=%s",
				tc.host, tc.origin, code, err, string(body))
		}
	}
}

func TestTier1_F9_CookieWSOriginWithDynamicAllowedOrigins(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: hubEnv.WorkspaceRoot})
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:    hubEnv,
		Name:   "F9-DynWS-Hub",
		MockLS: ls,
	})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F9-DynWS-Browser", "web", false)

	// Set env var dynamically AFTER StartHubStack to verify runtime reading.
	t.Setenv("MULTIGRAVITY_ALLOWED_ORIGINS", "https://dyn-rp.example.com:443")

	cc := client.Clone()
	cc.Token = ""
	wsConn, resp, err := cc.DialWS("/gateway/events", nil, map[string]string{
		"Origin": "https://dyn-rp.example.com",
	})
	if err != nil {
		t.Fatalf("DialWS with dynamic allowed origin failed: err=%v resp=%v", err, resp)
	}
	defer wsConn.Close()
	mt, frame, err := wsConn.ReadMessage()
	if err != nil || mt != websocket.TextMessage || !strings.Contains(string(frame), "hello") {
		t.Fatalf("expected hello frame, got mt=%d frame=%q err=%v", mt, string(frame), err)
	}
}

func TestTier1_F9_HeaderStrippingOnHubForward(t *testing.T) {
	var (
		mu      sync.Mutex
		capHdrs http.Header
	)
	spySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway/status":
			writeJSONResp(w, http.StatusOK, map[string]any{"status": "connected", "gatewayName": "SpyNode"})
		case "/gateway/models":
			mu.Lock()
			capHdrs = r.Header.Clone()
			mu.Unlock()
			writeJSONResp(w, http.StatusOK, map[string]any{"models": []any{}})
		default:
			writeJSONResp(w, http.StatusOK, map[string]any{})
		}
	}))
	defer spySrv.Close()

	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:         hubEnv,
		Name:        "F9-Strip-Hub",
		Headless:    true,
		HubSecret:   "hdr-sec",
		StaticNodes: []string{"SpyNode=" + spySrv.URL},
	})
	WaitForNodeOnline(t, hubStack, "SpyNode", false, 5*time.Second)

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F9-Strip-Phone", "ios", false)

	code, body, err := client.DoJSON(http.MethodGet, "/gateway/models?node=SpyNode", nil, nil, map[string]string{
		"Cookie":            "c=1",
		"X-Forwarded-For":   "203.0.113.9",
		"X-Forwarded-Host":  "evil.com",
		"X-Forwarded-Proto": "https",
		"X-Forwarded-Port":  "443",
		"X-Real-IP":         "203.0.113.9",
		"CF-Connecting-IP":  "203.0.113.9",
		"True-Client-IP":    "203.0.113.9",
		"Forwarded":         "for=203.0.113.9",
		"Origin":            "https://evil.com",
		"Referer":           "https://evil.com/",
		"Sec-Fetch-Site":    "cross-site",
		"Sec-Fetch-Mode":    "cors",
		"Sec-Fetch-Dest":    "empty",
		"X-Mgy-Hub-Token":   "spoofed",
		"Accept-Language":   "ja-JP",
	})
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET /gateway/models?node=SpyNode failed: code=%d err=%v body=%s", code, err, string(body))
	}

	mu.Lock()
	h := capHdrs.Clone()
	mu.Unlock()

	if h.Get("User-Agent") != "mgy-hub" || h.Get(hub.HeaderHubForwarded) != "1" || h.Get("Accept-Language") != "ja-JP" {
		t.Fatalf("missing expected preserved/hub headers: %+v", h)
	}
	hubTok := h.Get(hub.HeaderHubToken)
	if hubTok == "" || hubTok == "spoofed" || hubTok == client.Token || h.Get("Authorization") != "Bearer "+hubTok {
		t.Fatalf("expected authentic node token in X-Mgy-Hub-Token/Authorization, got hubTok=%q auth=%q", hubTok, h.Get("Authorization"))
	}
	for _, stripped := range []string{
		"Cookie", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Forwarded-Port",
		"X-Real-IP", "CF-Connecting-IP", "True-Client-IP", "Forwarded", "Origin", "Referer",
		"Sec-Fetch-Site", "Sec-Fetch-Mode", "Sec-Fetch-Dest",
	} {
		if got := h.Get(stripped); got != "" {
			t.Fatalf("expected header %s stripped on hub forward, got %q", stripped, got)
		}
	}
}

func TestTier1_F9_PushRedactDefaultOmitsGatewayLabel(t *testing.T) {
	apns := NewMockAPNsServer(t)
	t.Setenv("MGY_PUSH_REDACT", "1")
	t.Setenv("MGY_PUSH_REDACT_KEEP_LABEL", "")

	if cfg := config.GetNotificationConfig(); cfg.PushRedactKeepLabel {
		t.Fatalf("expected PushRedactKeepLabel=false by default")
	}

	hubEnv := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: hubEnv.WorkspaceRoot})
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "Secret-Studio",
		MockLS:       ls,
		APNsRelayURL: apns.Server.URL,
	})

	client := hubStack.NewClient()
	pr := client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F9-Redact-Phone", "ios", false)

	code, body, err := client.DoJSON(http.MethodPost, "/api/v1/device/push-token", map[string]any{
		"platform":              "ios",
		"token_type":            "alert",
		"token":                 strings.Repeat("ab", 32),
		"device_id":             pr.DeviceID,
		"notifications_enabled": true,
		"show_gateway_label":    true,
		"gateway_label":         "Secret-Studio",
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("register push token failed: code=%d err=%v body=%s", code, err, string(body))
	}

	if err := hubStack.Notifier.NotifyAction("cid-1", "Confidential Repo", &proxy.PendingInteraction{
		Type:      "run_command",
		StepIndex: 1,
		Target:    "cat /etc/passwd",
	}); err != nil {
		t.Fatalf("NotifyAction: %v", err)
	}

	alerts := apns.Alerts()
	if len(alerts) == 0 {
		t.Fatalf("expected APNs alert captured")
	}
	got := alerts[0]
	if got.Subtitle != "" {
		t.Fatalf("expected Subtitle omitted when MGY_PUSH_REDACT_KEEP_LABEL is unset, got %q", got.Subtitle)
	}
	if strings.Contains(got.Title, "Confidential") || strings.Contains(got.Body, "passwd") {
		t.Fatalf("expected sensitive content redacted, got title=%q body=%q", got.Title, got.Body)
	}
}

func TestTier1_F9_PushRedactKeepLabelOptInAlertAndLiveActivity(t *testing.T) {
	apns := NewMockAPNsServer(t)
	t.Setenv("MGY_PUSH_REDACT", "1")
	t.Setenv("MGY_PUSH_REDACT_KEEP_LABEL", "1")

	hubEnv := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: hubEnv.WorkspaceRoot})
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:              hubEnv,
		Name:             "Work-Hub",
		MockLS:           ls,
		APNsRelayURL:     apns.Server.URL,
		LiveActivityPush: true,
	})

	client := hubStack.NewClient()
	pr := client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F9-KeepLabel-Phone", "ios", false)

	for _, tok := range []struct {
		tokType string
		hexTok  string
	}{
		{"alert", strings.Repeat("cd", 32)},
		{"live_activity_start", strings.Repeat("ef", 32)},
	} {
		code, body, err := client.DoJSON(http.MethodPost, "/api/v1/device/push-token", map[string]any{
			"platform":                "ios",
			"token_type":              tok.tokType,
			"token":                   tok.hexTok,
			"device_id":               pr.DeviceID,
			"notifications_enabled":   true,
			"live_activities_enabled": true,
			"show_gateway_label":      true,
			"gateway_label":           "Work-Hub",
		}, nil)
		if err != nil || code != http.StatusOK {
			t.Fatalf("register %s push token failed: code=%d err=%v body=%s", tok.tokType, code, err, string(body))
		}
	}

	if err := hubStack.Notifier.NotifyCompleted("cid-sec", "Confidential Title", 2); err != nil {
		t.Fatalf("NotifyCompleted: %v", err)
	}
	hubStack.Notifier.LiveActivity().EnqueueLatest(&proxy.TrajectoryDetails{
		CascadeID: "cid-sec",
		Title:     "Confidential Title",
		Status:    "CASCADE_RUN_STATUS_RUNNING",
	})

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(apns.Alerts()) > 0 && len(apns.LiveActivities()) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	alerts := apns.Alerts()
	las := apns.LiveActivities()
	if len(alerts) == 0 || len(las) == 0 {
		t.Fatalf("expected both alert and live activity pushes, got alerts=%d las=%d", len(alerts), len(las))
	}
	if alerts[0].Subtitle != "Work-Hub" {
		t.Fatalf("expected alert Subtitle=Work-Hub, got %q", alerts[0].Subtitle)
	}
	if strings.Contains(alerts[0].Title, "Confidential") || strings.Contains(alerts[0].Body, "Confidential") {
		t.Fatalf("expected alert Title/Body redacted, got title=%q body=%q", alerts[0].Title, alerts[0].Body)
	}
	if las[0].Attributes == nil || las[0].Attributes.GatewayLabel != "Work-Hub" {
		t.Fatalf("expected LiveActivity Attributes.GatewayLabel=Work-Hub, got %+v", las[0].Attributes)
	}
	if strings.Contains(las[0].Attributes.ConversationTitle, "Confidential") || strings.Contains(las[0].ContentState.ConversationTitle, "Confidential") {
		t.Fatalf("expected LiveActivity ConversationTitle redacted, got attr=%+v state=%+v", las[0].Attributes, las[0].ContentState)
	}
}
