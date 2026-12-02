package e2e_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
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
	"antigravity-mobile/internal/e2ee"
	"antigravity-mobile/internal/hub"
	"antigravity-mobile/internal/proxy"

	"github.com/gorilla/websocket"
)

// =========================================================================
// F1: Reverse WSS/yamux Tunnel Boundary & Error Cases (6 Tier 2 Tests)
// =========================================================================

func TestTier2_F1_PassiveStandaloneIgnoresTunnelFlags(t *testing.T) {
	std := StartStandaloneNode(t, NodeStackOptions{Name: "PassiveStd"})
	if std.Stack.NodeAgent.IsTunnelEnabled() {
		t.Fatalf("expected StartStandaloneNode IsTunnelEnabled() == false")
	}

	passiveAgent, err := hub.NewNodeAgent(hub.NodeAgentOptions{
		DataDir:           t.TempDir(),
		NodeName:          "PassiveFlagged",
		HubURL:            "https://hub.example.com",
		UseTunnel:         true,
		PassiveStandalone: true,
		DisableDiscovery:  true,
	})
	if err != nil {
		t.Fatalf("NewNodeAgent: %v", err)
	}
	if passiveAgent.IsTunnelEnabled() {
		t.Fatalf("expected PassiveStandalone NodeAgent with UseTunnel=true to keep IsTunnelEnabled() == false")
	}
}

func TestTier2_F1_InsecureSkipVerifyRequiredForSelfSignedTLS(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F1-TLS-Verify-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "f1-tls-verify",
	})

	envStrict := NewNodeEnv(t)
	lsStrict := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envStrict.WorkspaceRoot, NodeTag: "strict"})
	stStrict := StartNodeStack(t, GatewayStackOptions{
		Env:    envStrict,
		Name:   "StrictTLSNode",
		MockLS: lsStrict,
		NodeAgentOpts: &hub.NodeAgentOptions{
			DataDir:            envStrict.DataDir,
			NodeName:           "StrictTLSNode",
			HubURL:             hubStack.URL(),
			HubSecret:          "f1-tls-verify",
			UseTunnel:          true,
			InsecureSkipVerify: false,
			DisableDiscovery:   true,
		},
	})
	time.Sleep(500 * time.Millisecond)
	status := hubStack.Hub.BuildStatusResponse(false)
	for _, n := range status.Nodes {
		if n.ID == stStrict.NodeAgent.NodeID() && n.TunnelConnected {
			t.Fatalf("expected self-signed TLS tunnel dial with InsecureSkipVerify=false to fail")
		}
	}
	stStrict.Stop()

	envInsecure := NewNodeEnv(t)
	lsInsecure := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envInsecure.WorkspaceRoot, NodeTag: "insec"})
	stInsecure := StartNodeStack(t, GatewayStackOptions{
		Env:    envInsecure,
		Name:   "InsecureTLSNode",
		MockLS: lsInsecure,
		NodeAgentOpts: &hub.NodeAgentOptions{
			DataDir:            envInsecure.DataDir,
			NodeName:           "InsecureTLSNode",
			HubURL:             hubStack.URL(),
			HubSecret:          "f1-tls-verify",
			UseTunnel:          true,
			InsecureSkipVerify: true,
			DisableDiscovery:   true,
		},
	})
	st := WaitForNodeOnline(t, hubStack, stInsecure.NodeAgent.NodeID(), true, 6*time.Second)
	if !st.TunnelConnected {
		t.Fatalf("expected TunnelConnected=true when InsecureSkipVerify=true, got %+v", st)
	}
}

func TestTier2_F1_AutoTunnelOnRemoteWSSURLAndNormalization(t *testing.T) {
	if got := hub.NormalizeHubTunnelURL("https://hub.example.com"); got != "wss://hub.example.com/api/v1/hub/tunnel" {
		t.Fatalf("NormalizeHubTunnelURL(https) = %q", got)
	}
	if got := hub.NormalizeHubTunnelURL("http://hub.example.com/"); got != "ws://hub.example.com/api/v1/hub/tunnel" {
		t.Fatalf("NormalizeHubTunnelURL(http) = %q", got)
	}
	if got := hub.NormalizeHubHTTPURL("wss://hub.example.com/api/v1/hub/tunnel"); got != "https://hub.example.com" {
		t.Fatalf("NormalizeHubHTTPURL(wss) = %q", got)
	}
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"https://127.0.0.1:58900", true},
		{"http://192.168.1.5:58900", false},
		{"http://localhost:58900", false},
		{"http://8.8.8.8:58900", true},
	} {
		if got := hub.IsRemoteHubURL(tc.raw); got != tc.want {
			t.Fatalf("IsRemoteHubURL(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}

	autoAgent, err := hub.NewNodeAgent(hub.NodeAgentOptions{
		DataDir:          t.TempDir(),
		HubURL:           "https://hub.example.com",
		UseTunnel:        false,
		AdvertiseBaseURL: "",
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewNodeAgent auto: %v", err)
	}
	if !autoAgent.IsTunnelEnabled() {
		t.Fatalf("expected IsTunnelEnabled() == true for remote hub URL with empty AdvertiseBaseURL")
	}

	advAgent, err := hub.NewNodeAgent(hub.NodeAgentOptions{
		DataDir:          t.TempDir(),
		HubURL:           "https://hub.example.com",
		UseTunnel:        false,
		AdvertiseBaseURL: "http://192.168.1.10:58900",
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewNodeAgent adv: %v", err)
	}
	if advAgent.IsTunnelEnabled() {
		t.Fatalf("expected IsTunnelEnabled() == false when AdvertiseBaseURL is set and UseTunnel=false")
	}
}

func TestTier2_F1_ParseTunnelHostAndSanitizeBoundary(t *testing.T) {
	base := hub.TunnelBaseURL("Node A/1")
	if !strings.HasPrefix(base, "http://") || !strings.HasSuffix(base, ".tunnel.mgy.local") {
		t.Fatalf("unexpected TunnelBaseURL: %q", base)
	}
	id, ok := hub.ParseTunnelHost("[node-1.tunnel.mgy.local]:443")
	if !ok || id != "node-1" {
		t.Fatalf("ParseTunnelHost([node-1.tunnel.mgy.local]:443) = (%q, %v), want (node-1, true)", id, ok)
	}
	for _, bad := range []string{"", ".tunnel.mgy.local", "node.example.com", "tunnel.mgy.local"} {
		if gotID, gotOK := hub.ParseTunnelHost(bad); gotOK || gotID != "" {
			t.Fatalf("ParseTunnelHost(%q) = (%q, %v), want (\"\", false)", bad, gotID, gotOK)
		}
	}
}

func TestTier2_F1_TunnelNodeMigratesFromLANOnTunnelConnect(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F1-Mig-Hub",
		Headless:      true,
		TunnelEnabled: true,
		HubSecret:     "f1-mig",
	})

	c := hubStack.NewClient()
	var regResp hub.RegisterNodeResponse
	code, body, err := c.DoJSON(http.MethodPost, "/api/v1/hub/register", hub.RegisterNodeRequest{
		NodeID:    "mig-node-1",
		Name:      "MigNode",
		Transport: "lan",
		BaseURL:   "http://192.168.1.50:58900",
		Secret:    "f1-mig",
	}, &regResp)
	if err != nil || code != http.StatusOK || regResp.NodeToken == "" {
		t.Fatalf("initial LAN register failed: code=%d err=%v body=%s", code, err, string(body))
	}

	wsURL := hub.NormalizeHubTunnelURL(hubStack.URL())
	hdr := make(http.Header)
	hdr.Set("User-Agent", "mgy-node")
	hdr.Set(hub.HeaderHubNodeID, regResp.NodeID)
	hdr.Set(hub.HeaderHubToken, regResp.NodeToken)

	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
	conn, resp, err := dialer.Dial(wsURL, hdr)
	if err != nil {
		t.Fatalf("WS tunnel migrate dial failed: err=%v resp=%v", err, resp)
	}
	defer conn.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("expected 101 Switching Protocols, got %d", resp.StatusCode)
	}
	serveRawTunnelClient(t, conn, "MigNode")

	st := WaitForNodeOnline(t, hubStack, regResp.NodeID, true, 5*time.Second)
	if st.Transport != hub.TransportTunnel || !st.TunnelConnected || st.BaseURL != hub.TunnelBaseURL(regResp.NodeID) {
		t.Fatalf("expected node migrated to tunnel transport, got %+v", st)
	}
}

func TestTier2_F1_DisconnectedTunnelFastFails502(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F1-FF-Hub",
		Headless:      true,
		TunnelEnabled: true,
		HubSecret:     "f1-ff",
		ProbeTimeout:  400 * time.Millisecond,
	})
	tunEnv := NewNodeEnv(t)
	tunLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: tunEnv.WorkspaceRoot, NodeTag: "ff"})
	tunLS.AddCascade("cid-ff", "FastFail", "", nil)
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "FFNode", Env: tunEnv, MockLS: tunLS})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F1-FF-Phone", "ios", false)

	// Warm cascadeIndex.
	if code, _, err := client.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", map[string]any{}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("warm trajectories failed: %d %v", code, err)
	}

	tunNode.Stack.Stop()
	// Wait briefly until tunnel detach completes.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st := hubStack.Hub.BuildStatusResponse(false)
		detached := false
		for _, n := range st.Nodes {
			if n.ID == tunNode.NodeID && !n.TunnelConnected {
				detached = true
				break
			}
		}
		if detached {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	start := time.Now()
	code, _, err := client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		map[string]any{"cascadeId": "cid-ff", "items": []map[string]any{{"text": "ping"}}},
		nil,
	)
	elapsed := time.Since(start)
	if err != nil || (code != http.StatusServiceUnavailable && code != http.StatusBadGateway) {
		t.Fatalf("expected 503/502 fast-fail on disconnected tunnel, got code=%d err=%v", code, err)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("expected fast fail <2s, took %v", elapsed)
	}
}

// =========================================================================
// F2: Tunnel & handleNodeRegister Security Hardening Boundary (6 Tier 2 Tests)
// =========================================================================

func TestTier2_F2_RegisterProxiedLANAndCaseVariantRejected403(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F2-Sec-Hub",
		Headless:  true,
		HubSecret: "f2-sec-1",
	})

	proxied := hubStack.NewClient()
	proxied.ForwardedHeaders["X-Forwarded-For"] = "203.0.113.10"
	for _, tr := range []string{"lan", "", "TUNNEL"} {
		code, body, err := proxied.DoJSON(http.MethodPost, "/api/v1/hub/register", hub.RegisterNodeRequest{
			NodeID:    "bad-" + tr,
			Name:      "Bad",
			Transport: tr,
			BaseURL:   "http://192.168.1.10:58900",
			Secret:    "f2-sec-1",
		}, nil)
		if err != nil || code != http.StatusForbidden {
			t.Fatalf("expected 403 for proxied transport=%q, got code=%d err=%v body=%s", tr, code, err, string(body))
		}
	}

	loopback := hubStack.NewClient()
	for _, ssrf := range []string{"http://169.254.169.254/latest", "http://8.8.8.8:80"} {
		code, body, err := loopback.DoJSON(http.MethodPost, "/api/v1/hub/register", hub.RegisterNodeRequest{
			NodeID:    "ssrf-lan",
			Name:      "SSRF",
			Transport: "lan",
			BaseURL:   ssrf,
			Secret:    "f2-sec-1",
		}, nil)
		if err != nil || code != http.StatusBadRequest {
			t.Fatalf("expected 400 SSRF rejection for %q, got code=%d err=%v body=%s", ssrf, code, err, string(body))
		}
	}

	code, _, err := loopback.DoJSON(http.MethodGet, "/api/v1/hub/register", nil, nil)
	if err != nil || code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for GET /api/v1/hub/register, got code=%d err=%v", code, err)
	}
}

func TestTier2_F2_RegisterPerIPRateLimitAndFailedAuthThrottle(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F2-RL-Hub",
		Headless:  true,
		HubSecret: "f2-rl",
	})

	// (a) 10 failed auth attempts from 198.51.100.77 -> 1..9: 401, 10: 429 Retry-After: 300, 11 (valid secret): 429.
	badClient := hubStack.NewClient()
	badClient.ForwardedHeaders["X-Forwarded-For"] = "198.51.100.77"
	for i := 1; i <= 10; i++ {
		raw, _ := json.Marshal(hub.RegisterNodeRequest{
			NodeID:    fmt.Sprintf("bad-auth-%d", i),
			Name:      "BadAuth",
			Transport: "tunnel",
			Secret:    "wrong",
		})
		resp, body, err := badClient.Do(http.MethodPost, "/api/v1/hub/register", raw, map[string]string{"Content-Type": "application/json"})
		if err != nil {
			t.Fatalf("attempt %d err: %v", i, err)
		}
		if i < 10 {
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("attempt %d expected 401, got %d (%s)", i, resp.StatusCode, string(body))
			}
		} else {
			if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") != "300" {
				t.Fatalf("attempt 10 expected 429 Retry-After: 300, got %d hdr=%q (%s)", resp.StatusCode, resp.Header.Get("Retry-After"), string(body))
			}
		}
	}
	rawValid, _ := json.Marshal(hub.RegisterNodeRequest{
		NodeID:    "valid-after-lock",
		Name:      "Valid",
		Transport: "tunnel",
		Secret:    "f2-rl",
	})
	respLock, _, err := badClient.Do(http.MethodPost, "/api/v1/hub/register", rawValid, map[string]string{"Content-Type": "application/json"})
	if err != nil || respLock.StatusCode != http.StatusTooManyRequests || respLock.Header.Get("Retry-After") != "300" {
		t.Fatalf("expected 429 Retry-After: 300 even with valid secret while throttled, got resp=%v err=%v", respLock, err)
	}

	// (b) 21 invalid-JSON requests across IPv6 /64 -> 1..20: 400, 21: 429 Retry-After: 60.
	for i := 1; i <= 21; i++ {
		c6 := hubStack.NewClient()
		c6.ForwardedHeaders["X-Forwarded-For"] = fmt.Sprintf("2001:db8:1:2::%x", i)
		resp, body, err := c6.Do(http.MethodPost, "/api/v1/hub/register", []byte("{bad-json"), map[string]string{"Content-Type": "application/json"})
		if err != nil {
			t.Fatalf("ipv6 attempt %d err: %v", i, err)
		}
		if i <= 20 {
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("ipv6 attempt %d expected 400, got %d (%s)", i, resp.StatusCode, string(body))
			}
		} else {
			if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") != "60" {
				t.Fatalf("ipv6 attempt 21 expected 429 Retry-After: 60, got %d hdr=%q (%s)", resp.StatusCode, resp.Header.Get("Retry-After"), string(body))
			}
		}
	}
}

func TestTier2_F2_RegisterExistingNodeTakeoverAndDisabled409_403(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F2-Take-Hub",
		Headless:  true,
		HubSecret: "f2-take",
	})

	c := hubStack.NewClient()
	c.ForwardedHeaders["X-Forwarded-For"] = "198.51.100.88"
	var regResp hub.RegisterNodeResponse
	code, body, err := c.DoJSON(http.MethodPost, "/api/v1/hub/register", hub.RegisterNodeRequest{
		NodeID:    "TunVictim",
		Name:      "TunVictim",
		Transport: "tunnel",
		Secret:    "f2-take",
	}, &regResp)
	if err != nil || code != http.StatusOK {
		t.Fatalf("register victim failed: code=%d err=%v body=%s", code, err, string(body))
	}

	// Takeover without node_token or wrong node_token -> 409 Conflict.
	for _, tok := range []string{"", "wrong-node-token"} {
		code, body, err = c.DoJSON(http.MethodPost, "/api/v1/hub/register", hub.RegisterNodeRequest{
			NodeID:    "tunvictim",
			Name:      "Hijack",
			Transport: "tunnel",
			Secret:    "f2-take",
			NodeToken: tok,
		}, nil)
		if err != nil || code != http.StatusConflict {
			t.Fatalf("expected 409 Conflict on takeover (tok=%q), got code=%d err=%v body=%s", tok, code, err, string(body))
		}
	}

	// Disabled node -> 403 Forbidden.
	if _, err := hubStack.Hub.Store().UpsertNode(hub.NodeConfig{
		ID:      "DisNode",
		Name:    "DisNode",
		BaseURL: "http://127.0.0.1:59999",
		Token:   "tok",
		Enabled: false,
	}); err != nil {
		t.Fatalf("UpsertNode DisNode: %v", err)
	}
	code, body, err = c.DoJSON(http.MethodPost, "/api/v1/hub/register", hub.RegisterNodeRequest{
		NodeID:    "disnode",
		Name:      "DisNode",
		Transport: "tunnel",
		Secret:    "f2-take",
	}, nil)
	if err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 for disabled node register, got code=%d err=%v body=%s", code, err, string(body))
	}
}

func TestTier2_F2_HandleTunnelBrowserFingerprintAndMethod403_405(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F2-BF-Hub",
		Headless:      true,
		TunnelEnabled: true,
		HubSecret:     "f2-bf",
	})

	c := hubStack.NewClient()
	code, _, err := c.DoJSON(http.MethodPost, "/api/v1/hub/tunnel", nil, nil)
	if err != nil || code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for POST /api/v1/hub/tunnel, got code=%d err=%v", code, err)
	}

	for _, hdr := range []map[string]string{
		{"Origin": "https://evil.example"},
		{"Sec-Fetch-Site": "cross-site"},
		{"Sec-Fetch-Mode": "cors"},
		{"User-Agent": "Mozilla/5.0 (Macintosh; Intel Mac OS X)"},
	} {
		resp, body, err := c.Do(http.MethodGet, "/api/v1/hub/tunnel", nil, hdr)
		if err != nil || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for browser fingerprint %+v, got resp=%v err=%v body=%s", hdr, resp, err, string(body))
		}
	}
}

func TestTier2_F2_HandleTunnelTakeoverMismatchAndDisabledNode(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F2-TunTake-Hub",
		Headless:      true,
		TunnelEnabled: true,
		HubSecret:     "f2-tun-take",
	})
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "NodeAlpha"})
	nodeCfg, ok := hubStack.Hub.Store().GetNode(tunNode.NodeID)
	if !ok {
		t.Fatalf("expected %q in hub store", tunNode.NodeID)
	}

	wsURL := hub.NormalizeHubTunnelURL(hubStack.URL())
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}

	// (a) Takeover existing node without matching node_token -> 409 Conflict.
	hdrTake := make(http.Header)
	hdrTake.Set("User-Agent", "mgy-node")
	hdrTake.Set(hub.HeaderHubNodeID, strings.ToUpper(tunNode.NodeID))
	hdrTake.Set("X-Mgy-Hub-Secret", "f2-tun-take")
	hdrTake.Set("X-Mgy-Hub-Join-Code", hubStack.Hub.JoinCode())
	hdrTake.Set("X-Forwarded-For", "198.51.100.150")
	connTake, respTake, errTake := dialer.Dial(wsURL, hdrTake)
	if connTake != nil {
		_ = connTake.Close()
	}
	if errTake == nil || respTake == nil {
		t.Fatalf("expected WS dial rejection on takeover, got conn=%v resp=%v err=%v", connTake, respTake, errTake)
	}
	_ = respTake.Body.Close()
	if respTake.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict on tunnel takeover, got %d", respTake.StatusCode)
	}
	// Legitimate node stays connected.
	st := WaitForNodeOnline(t, hubStack, tunNode.NodeID, true, 3*time.Second)
	if !st.TunnelConnected {
		t.Fatalf("expected legitimate node to remain TunnelConnected")
	}

	// (b) Token/node_id mismatch -> 403 Forbidden.
	hdrMis := make(http.Header)
	hdrMis.Set("User-Agent", "mgy-node")
	hdrMis.Set(hub.HeaderHubNodeID, "other-node")
	hdrMis.Set(hub.HeaderHubToken, nodeCfg.Token)
	hdrMis.Set("X-Forwarded-For", "198.51.100.151")
	connMis, respMis, errMis := dialer.Dial(wsURL, hdrMis)
	if connMis != nil {
		_ = connMis.Close()
	}
	if errMis == nil || respMis == nil {
		t.Fatalf("expected WS rejection on token mismatch")
	}
	_ = respMis.Body.Close()
	if respMis.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden on token/node_id mismatch, got %d", respMis.StatusCode)
	}

	// (c) Disabled node -> 403 Forbidden.
	if _, err := hubStack.Hub.Store().UpsertNode(hub.NodeConfig{
		ID:        "DisabledTun",
		Name:      "DisabledTun",
		BaseURL:   hub.TunnelBaseURL("DisabledTun"),
		Token:     "dis-tok",
		Transport: hub.TransportTunnel,
		Enabled:   false,
	}); err != nil {
		t.Fatalf("UpsertNode DisabledTun: %v", err)
	}
	hdrDis := make(http.Header)
	hdrDis.Set("User-Agent", "mgy-node")
	hdrDis.Set(hub.HeaderHubNodeID, "disabledtun")
	hdrDis.Set("X-Mgy-Hub-Secret", "f2-tun-take")
	hdrDis.Set("X-Forwarded-For", "198.51.100.152")
	connDis, respDis, errDis := dialer.Dial(wsURL, hdrDis)
	if connDis != nil {
		_ = connDis.Close()
	}
	if errDis == nil || respDis == nil {
		t.Fatalf("expected WS rejection on disabled node")
	}
	_ = respDis.Body.Close()
	if respDis.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden on disabled node tunnel dial, got %d", respDis.StatusCode)
	}
}

func TestTier2_F2_HandleTunnelRateLimitFailedAuthAnd4MiBFrameLimit(t *testing.T) {
	recSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway/status":
			writeJSONResp(w, http.StatusOK, map[string]any{"status": "connected", "gatewayName": "BigTun"})
		case "/gateway/big":
			b, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			writeJSONResp(w, http.StatusOK, map[string]any{"len": len(b)})
		default:
			writeJSONResp(w, http.StatusOK, map[string]any{"ok": true})
		}
	}))
	defer recSrv.Close()

	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F2-Lim-Hub",
		Headless:      true,
		TunnelEnabled: true,
		HubSecret:     "f2-lim",
	})

	nodeEnv := NewNodeEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot})
	st := StartNodeStack(t, GatewayStackOptions{
		Env:    nodeEnv,
		Name:   "BigTunNode",
		MockLS: ls,
		NodeAgentOpts: &hub.NodeAgentOptions{
			DataDir:          nodeEnv.DataDir,
			NodeName:         "BigTunNode",
			HubURL:           hubStack.URL(),
			HubSecret:        "f2-lim",
			UseTunnel:        true,
			DisableDiscovery: true,
			LocalTarget:      strings.TrimPrefix(recSrv.URL, "http://"),
		},
	})
	nid := st.NodeAgent.NodeID()
	WaitForNodeOnline(t, hubStack, nid, true, 8*time.Second)

	// (a) 10 bad-auth attempts from 198.51.100.200 -> 1..9: 401, 10: 429 Retry-After: 300.
	cBad := hubStack.NewClient()
	cBad.ForwardedHeaders["X-Forwarded-For"] = "198.51.100.200"
	for i := 1; i <= 10; i++ {
		resp, body, err := cBad.Do(http.MethodGet, "/api/v1/hub/tunnel", nil, map[string]string{
			"User-Agent":       "mgy-node",
			"X-Mgy-Hub-Secret": "wrong",
		})
		if err != nil {
			t.Fatalf("bad tunnel auth %d err: %v", i, err)
		}
		if i < 10 {
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("attempt %d expected 401, got %d (%s)", i, resp.StatusCode, string(body))
			}
		} else {
			if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") != "300" {
				t.Fatalf("attempt 10 expected 429 Retry-After: 300, got %d hdr=%q (%s)", resp.StatusCode, resp.Header.Get("Retry-After"), string(body))
			}
		}
	}

	// (b) 31 tunnel requests across IPv6 /64 -> 31st returns 429 Retry-After: 60.
	for i := 1; i <= 31; i++ {
		c6 := hubStack.NewClient()
		c6.ForwardedHeaders["X-Forwarded-For"] = fmt.Sprintf("2001:db8:9:8::%x", i)
		resp, body, err := c6.Do(http.MethodGet, "/api/v1/hub/tunnel", nil, map[string]string{
			"User-Agent":       "mgy-node",
			"X-Mgy-Hub-Secret": "wrong",
		})
		if err != nil {
			t.Fatalf("ipv6 tunnel attempt %d err: %v", i, err)
		}
		if i == 31 {
			if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") != "60" {
				t.Fatalf("ipv6 attempt 31 expected 429 Retry-After: 60, got %d hdr=%q (%s)", resp.StatusCode, resp.Header.Get("Retry-After"), string(body))
			}
		}
	}

	// (c) >4 MiB HTTP POST streamed over yamux succeeds (200 OK).
	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F2-Big-Phone", "ios", false)
	bigLen := (4 << 20) + 512*1024
	bigBody := bytes.Repeat([]byte("A"), bigLen)
	respBig, respBigBytes, err := client.Do(http.MethodPost, "/gateway/big?node="+url.QueryEscape(nid), bigBody, map[string]string{
		"Content-Type": "application/octet-stream",
	})
	if err != nil || respBig.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on >4MiB HTTP POST over yamux, got resp=%v err=%v body=%s", respBig, err, string(respBigBytes))
	}
	var bigOut struct {
		Len int `json:"len"`
	}
	if err := json.Unmarshal(respBigBytes, &bigOut); err != nil || bigOut.Len != bigLen {
		t.Fatalf("expected len=%d echoed, got %s", bigLen, string(respBigBytes))
	}

	// (d) Single >4 MiB WS binary frame on /api/v1/hub/tunnel hits SetReadLimit(4<<20) and closes connection.
	wsURL := hub.NormalizeHubTunnelURL(hubStack.URL())
	hdrRaw := make(http.Header)
	hdrRaw.Set("User-Agent", "mgy-node")
	hdrRaw.Set(hub.HeaderHubNodeID, "RawLimitNode")
	hdrRaw.Set("X-Mgy-Hub-Secret", "f2-lim")
	hdrRaw.Set("X-Forwarded-For", "198.51.100.201")
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
	wsConn, respRaw, err := dialer.Dial(wsURL, hdrRaw)
	if err != nil {
		t.Fatalf("Dial raw limit tunnel failed: err=%v resp=%v", err, respRaw)
	}
	defer wsConn.Close()
	_ = wsConn.SetReadDeadline(time.Now().Add(4 * time.Second))
	writeErr := wsConn.WriteMessage(websocket.BinaryMessage, make([]byte, (4<<20)+1024))
	if writeErr != nil {
		if ne, ok := writeErr.(net.Error); ok && ne.Timeout() {
			t.Fatalf("WriteMessage timed out unexpectedly: %v", writeErr)
		}
		if !errors.Is(writeErr, io.EOF) && !errors.Is(writeErr, io.ErrClosedPipe) && !errors.Is(writeErr, net.ErrClosed) &&
			!strings.Contains(strings.ToLower(writeErr.Error()), "broken pipe") &&
			!strings.Contains(strings.ToLower(writeErr.Error()), "connection reset") {
			t.Fatalf("unexpected WriteMessage error on >4MiB frame: %v", writeErr)
		}
	}
	var readErr error
	for {
		if _, _, rErr := wsConn.ReadMessage(); rErr != nil {
			readErr = rErr
			break
		}
	}
	if readErr == nil {
		t.Fatalf("expected ReadMessage error after >4MiB WS frame")
	}
	if ne, ok := readErr.(net.Error); ok && ne.Timeout() {
		t.Fatalf("ReadMessage hit 4s deadline instead of server SetReadLimit close: %v", readErr)
	}
	if !websocket.IsCloseError(readErr, websocket.CloseMessageTooBig, websocket.CloseAbnormalClosure) &&
		!errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		t.Fatalf("expected CloseMessageTooBig/CloseAbnormalClosure/EOF after >4MiB WS frame, got %T: %v", readErr, readErr)
	}
}

// =========================================================================
// F3: E2EE & Auth Core Path Allowance Boundary Cases (5 Tier 2 Tests)
// =========================================================================

func TestTier2_F3_RelayCorePathMethodMismatchReturns426(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F3-Method-Hub",
		Headless:      true,
		ForceE2EE:     true,
		SimulateRelay: true,
		HubSecret:     "f3-m",
	})

	rc := hubStack.NewClient()
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/hub/register"},
		{http.MethodDelete, "/api/v1/hub/register"},
		{http.MethodPost, "/api/v1/hub/tunnel"},
		{http.MethodGet, "/api/v1/hub/internal/event"},
		{http.MethodPost, "/healthz"},
		{http.MethodGet, "/api/v1/e2ee/rpc"},
		{http.MethodGet, "/api/v1/e2ee/pair"},
		{http.MethodPost, "/api/v1/e2ee/ws"},
	} {
		var out map[string]any
		code, body, err := rc.DoJSON(tc.method, tc.path, nil, &out)
		if err != nil || code != http.StatusUpgradeRequired || out["error"] != "e2ee_required" {
			t.Fatalf("expected 426 e2ee_required for %s %s, got code=%d err=%v body=%s", tc.method, tc.path, code, err, string(body))
		}
	}
}

func TestTier2_F3_PlaintextAPIsAndStaticWebDisabledBlockedUnderRelayGuard(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: hubEnv.WorkspaceRoot})
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:             hubEnv,
		Name:            "F3-WebDis-Hub",
		ForceE2EE:       true,
		SimulateRelay:   true,
		RelayDisableWeb: true,
		MockLS:          ls,
	})

	rc := hubStack.NewClient()
	for _, tc := range []struct {
		m, p string
	}{
		{http.MethodGet, "/gateway/status"},
		{http.MethodPost, "/api/v1/auth/session"},
		{http.MethodGet, "/readyz"},
		{http.MethodPost, "/api/v1/hub/pair-request"},
	} {
		var out map[string]any
		code, body, err := rc.DoJSON(tc.m, tc.p, nil, &out)
		if err != nil || code != http.StatusUpgradeRequired || out["error"] != "e2ee_required" {
			t.Fatalf("expected 426 e2ee_required on %s %s, got code=%d err=%v body=%s", tc.m, tc.p, code, err, string(body))
		}
	}

	for _, wp := range []string{"/", "/index.html", "/desktop"} {
		var out map[string]any
		code, body, err := rc.DoJSON(http.MethodGet, wp, nil, &out)
		if err != nil || code != http.StatusForbidden || out["error"] != "web_disabled_on_relay" {
			t.Fatalf("expected 403 web_disabled_on_relay on GET %s, got code=%d err=%v body=%s", wp, code, err, string(body))
		}
	}

	var hz map[string]any
	code, body, err := rc.DoJSON(http.MethodGet, "/healthz", nil, &hz)
	if err != nil || code != http.StatusOK || hz["e2ee_required"] != true || hz["e2ee"] != true {
		t.Fatalf("GET /healthz unexpected under RelayDisableWeb: code=%d err=%v body=%s", code, err, string(body))
	}
	if _, hasPub := hz["e2ee_pub"]; hasPub {
		t.Fatalf("expected e2ee_pub omitted when RelayDisableWeb=true, got %s", string(body))
	}
}

func TestTier2_F3_ProxiedHeadersBlockLoopbackAndAuthDisabledBypass(t *testing.T) {
	t.Setenv("MULTIGRAVITY_AUTH_DISABLED", "1")

	envA := NewIsolatedEnv(t)
	lsA := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envA.WorkspaceRoot})
	stackA := StartHubStack(t, GatewayStackOptions{
		Env:            envA,
		Name:           "F3-AuthDis-A",
		TunnelEnabled:  false,
		ListenLoopback: true,
		MockLS:         lsA,
	})

	envB := NewIsolatedEnv(t)
	lsB := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envB.WorkspaceRoot})
	stackB := StartHubStack(t, GatewayStackOptions{
		Env:            envB,
		Name:           "F3-AuthDis-B",
		TunnelEnabled:  true,
		ListenLoopback: true,
		MockLS:         lsB,
	})

	cA := stackA.NewClient()
	if code, body, err := cA.DoJSON(http.MethodGet, "/gateway/status", nil, nil); err != nil || code != http.StatusOK {
		t.Fatalf("unproxied loopback on Stack A failed: code=%d err=%v body=%s", code, err, string(body))
	}
	for _, hdr := range []map[string]string{
		{"X-Forwarded-For": "127.0.0.1"},
		{"X-Real-IP": "127.0.0.1"},
		{"Forwarded": "for=127.0.0.1"},
		{"X-Forwarded-Host": "localhost"},
		{"CF-Connecting-IP": "1.1.1.1"},
	} {
		code, _, err := cA.DoJSON(http.MethodGet, "/gateway/status", nil, nil, hdr)
		if err != nil || code != http.StatusUnauthorized {
			t.Fatalf("expected 401 on proxied header %+v, got code=%d err=%v", hdr, code, err)
		}
	}

	// DNS rebinding Host header rejected on TunnelEnabled Stack B even when AUTH_DISABLED=1.
	rebind := stackB.NewClient()
	rebind.HostHeader = "attacker.example.com"
	if code, _, err := rebind.DoJSON(http.MethodGet, "/gateway/status", nil, nil); err != nil || code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on untrusted HostHeader for Stack B, got code=%d err=%v", code, err)
	}

	// Stack B with TunnelEnabled=true: proxied blocked with 401, paired token succeeds 200.
	cB := stackB.NewClient()
	cB.ForwardedHeaders["X-Forwarded-For"] = "198.51.100.55"
	if code, _, err := cB.DoJSON(http.MethodGet, "/gateway/status", nil, nil); err != nil || code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on proxied Stack B even with AUTH_DISABLED=1, got code=%d err=%v", code, err)
	}
	localAdmin := stackB.NewClient()
	var sess struct {
		Code string `json:"code"`
	}
	if code, body, err := localAdmin.DoJSON(http.MethodPost, "/api/v1/auth/session", nil, &sess, map[string]string{
		"Authorization": "Bearer " + envB.AdminToken,
	}); err != nil || code != http.StatusOK {
		t.Fatalf("session failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if _, err := cB.PairDirect(sess.Code, "PairedB", "ios", false); err != nil {
		t.Fatalf("PairDirect on Stack B: %v", err)
	}
	if code, body, err := cB.DoJSON(http.MethodGet, "/gateway/status", nil, nil); err != nil || code != http.StatusOK {
		t.Fatalf("authenticated proxied request on Stack B failed: code=%d err=%v body=%s", code, err, string(body))
	}
}

func TestTier2_F3_InternalEventRejectsMissingInvalidOrMobileToken(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F3-EvAuth-Hub",
		Headless:      true,
		ForceE2EE:     true,
		SimulateRelay: true,
		HubSecret:     "f3-ev-auth",
	})

	pairCode, err := hubStack.IssuePairingCode()
	if err != nil {
		t.Fatalf("IssuePairingCode: %v", err)
	}
	mobile := hubStack.NewClient()
	pr, err := mobile.PairEncrypted(pairCode, "F3-Mobile", "ios", "")
	if err != nil {
		t.Fatalf("PairEncrypted: %v", err)
	}

	evBody := hub.NodeEventPayload{NodeID: "ghost", Type: "list_changed"}
	for _, hdr := range []map[string]string{
		{},
		{hub.HeaderHubToken: "bogus-token"},
		{"Authorization": "Bearer " + pr.DeviceToken},
	} {
		c := hubStack.NewClient()
		code, body, err := c.DoJSON(http.MethodPost, "/api/v1/hub/internal/event", evBody, nil, hdr)
		if err != nil || code != http.StatusUnauthorized {
			t.Fatalf("expected 401 (not 426) for /api/v1/hub/internal/event hdr=%+v, got code=%d err=%v body=%s",
				hdr, code, err, string(body))
		}
	}
}

func TestTier2_F3_RelayPathNormalizationAndE2EEReplayCrossDevice(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: hubEnv.WorkspaceRoot})
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "F3-Replay-Hub",
		ForceE2EE:    true,
		StrictReplay: true,
		MockLS:       ls,
	})

	// (a) Non-exact path variants must be rejected with 426 by RelayGuard.
	relay := hubStack.NewClient()
	relay.ForwardedHeaders["X-Forwarded-For"] = "198.51.100.40"
	for _, tc := range []struct {
		m, p string
	}{
		{http.MethodPost, "/api/v1/hub/register/"},
		{http.MethodGet, "/api/v1/hub/tunnel/extra"},
		{http.MethodPost, "/api/v1/hub/internal/event/"},
	} {
		code, body, err := relay.DoJSON(tc.m, tc.p, nil, nil)
		if err != nil || code != http.StatusUpgradeRequired {
			t.Fatalf("expected 426 on non-exact relay path %s %s, got code=%d err=%v body=%s", tc.m, tc.p, code, err, string(body))
		}
	}

	// Pair Device A and Device B.
	codeA, _ := hubStack.IssuePairingCode()
	devA := hubStack.NewClient()
	devA.ForwardedHeaders["X-Forwarded-For"] = "198.51.100.41"
	if _, err := devA.PairEncrypted(codeA, "DevA", "ios", ""); err != nil {
		t.Fatalf("PairEncrypted devA: %v", err)
	}
	codeB, _ := hubStack.IssuePairingCode()
	devB := hubStack.NewClient()
	devB.ForwardedHeaders["X-Forwarded-For"] = "198.51.100.42"
	if _, err := devB.PairEncrypted(codeB, "DevB", "ios", ""); err != nil {
		t.Fatalf("PairEncrypted devB: %v", err)
	}

	// (b) Replay exact ciphertext bytes under StrictReplay -> 200 then 409 e2ee_replay_detected.
	plainReq, _ := json.Marshal(e2ee.InnerHTTPRequest{
		Method:  http.MethodGet,
		Path:    "/gateway/status",
		Headers: map[string]string{"Authorization": "Bearer " + devA.Token},
		TSMs:    time.Now().UnixMilli(),
		ReqID:   "replay-req-1",
	})
	encReq, err := e2ee.Encrypt(devA.E2EEKey, plainReq, e2ee.FrameAAD(devA.DeviceID, "c2s"))
	if err != nil {
		t.Fatalf("Encrypt replay frame: %v", err)
	}
	outerHdr := map[string]string{
		e2ee.HeaderDeviceID: devA.DeviceID,
		"Content-Type":      "application/octet-stream",
	}
	r1, b1, err := devA.Do(http.MethodPost, "/api/v1/e2ee/rpc", encReq, outerHdr)
	if err != nil || r1.StatusCode != http.StatusOK {
		t.Fatalf("first E2EE RPC failed: resp=%v err=%v body=%s", r1, err, string(b1))
	}
	r2, b2, err := devA.Do(http.MethodPost, "/api/v1/e2ee/rpc", encReq, outerHdr)
	if err != nil || r2.StatusCode != http.StatusConflict || !strings.Contains(string(b2), "e2ee_replay_detected") {
		t.Fatalf("expected 409 e2ee_replay_detected on replay, got resp=%v err=%v body=%s", r2, err, string(b2))
	}

	// (c) Cross-device inner Bearer token mismatch -> 401 invalid_auth.
	crossPlain, _ := json.Marshal(e2ee.InnerHTTPRequest{
		Method:  http.MethodGet,
		Path:    "/gateway/status",
		Headers: map[string]string{"Authorization": "Bearer " + devB.Token},
		TSMs:    time.Now().UnixMilli(),
		ReqID:   "cross-req-1",
	})
	crossEnc, err := e2ee.Encrypt(devA.E2EEKey, crossPlain, e2ee.FrameAAD(devA.DeviceID, "c2s"))
	if err != nil {
		t.Fatalf("Encrypt cross frame: %v", err)
	}
	rCross, bCross, err := devA.Do(http.MethodPost, "/api/v1/e2ee/rpc", crossEnc, outerHdr)
	if err != nil || rCross.StatusCode != http.StatusUnauthorized || !strings.Contains(string(bCross), "invalid_auth") {
		t.Fatalf("expected 401 invalid_auth on cross-device token, got resp=%v err=%v body=%s", rCross, err, string(bCross))
	}
}

// =========================================================================
// F4: WS Bridge Accept-Language & Subprotocols Boundary (5 Tier 2 Tests)
// =========================================================================

func TestTier2_F4_WSBridgeRejectsUntrustedOrigin403(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F4-Origin-Hub",
		Headless:  true,
		HubSecret: "f4-orig-sec",
	})
	lanNode := StartLANNode(t, hubStack, NodeStackOptions{Name: "F4-Origin-LAN"})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F4-Orig-Phone", "ios", false)

	for _, evilOrig := range []string{"https://evil-cswsh.example", "null"} {
		bad := client.Clone()
		bad.OriginHeader = evilOrig

		c1, r1, err1 := bad.DialWS("/connect-websocket?node="+url.QueryEscape(lanNode.NodeID), nil, nil)
		if c1 != nil {
			_ = c1.Close()
		}
		if err1 == nil || r1 == nil {
			t.Fatalf("expected /connect-websocket rejection for origin=%q", evilOrig)
		}
		_ = r1.Body.Close()
		if r1.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for origin=%q on /connect-websocket, got %d", evilOrig, r1.StatusCode)
		}

		c2, r2, err2 := bad.DialWS("/voice/ws?node="+url.QueryEscape(lanNode.NodeID), []string{"jetski-voice-proto"}, nil)
		if c2 != nil {
			_ = c2.Close()
		}
		if err2 == nil || r2 == nil {
			t.Fatalf("expected /voice/ws rejection for origin=%q", evilOrig)
		}
		_ = r2.Body.Close()
		if r2.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for origin=%q on /voice/ws, got %d", evilOrig, r2.StatusCode)
		}
	}
}

func TestTier2_F4_CookieAuthenticatedWSRejectsMissingOrCrossOriginCSWSH(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F4-CSWSH-Hub",
		Headless:  true,
		HubSecret: "f4-cswsh",
	})
	lanNode := StartLANNode(t, hubStack, NodeStackOptions{Name: "F4-CSWSH-LAN"})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F4-CSWSH-Browser", "web", false)
	cookieOnly := client.Clone()
	cookieOnly.Token = ""
	cookieOnly.ForwardedHeaders["X-Forwarded-For"] = "203.0.113.20"

	for _, tc := range []struct {
		origin string
		sfs    string
	}{
		{"", ""},
		{"null", ""},
		{"https://evil.example", ""},
		{hubStack.URL(), "cross-site"},
	} {
		hdr := map[string]string{}
		if tc.sfs != "" {
			hdr["Sec-Fetch-Site"] = tc.sfs
		}
		cTry := cookieOnly.Clone()
		cTry.OriginHeader = tc.origin
		conn, resp, err := cTry.DialWS("/connect-websocket?node="+url.QueryEscape(lanNode.NodeID), nil, hdr)
		if conn != nil {
			_ = conn.Close()
		}
		if err == nil || resp == nil {
			t.Fatalf("expected cookie WS 403 for origin=%q sfs=%q", tc.origin, tc.sfs)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for origin=%q sfs=%q, got %d", tc.origin, tc.sfs, resp.StatusCode)
		}
	}

	cOK := cookieOnly.Clone()
	cOK.OriginHeader = hubStack.URL()
	conn, resp, err := cOK.DialWS("/connect-websocket?node="+url.QueryEscape(lanNode.NodeID), nil, map[string]string{
		"Sec-Fetch-Site": "same-origin",
	})
	if err != nil {
		t.Fatalf("expected same-origin cookie WS success, got err=%v resp=%v", err, resp)
	}
	defer conn.Close()
	if err := conn.WriteMessage(websocket.TextMessage, []byte("cswsh-ok")); err != nil {
		t.Fatalf("WriteMessage: %v", err)
	}
	_, msg, err := conn.ReadMessage()
	if err != nil || string(msg) != "cswsh-ok" {
		t.Fatalf("echo mismatch: msg=%q err=%v", string(msg), err)
	}
}

func TestTier2_F4_WSBridgeWhitespaceAcceptLanguageNotInjected(t *testing.T) {
	var (
		mu     sync.Mutex
		alVals []string
	)
	recSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway/status":
			writeJSONResp(w, http.StatusOK, map[string]any{"status": "connected", "gatewayName": "ALNode"})
		case "/connect-websocket":
			mu.Lock()
			alVals = append([]string(nil), r.Header.Values("Accept-Language")...)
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
		Name:        "F4-AL-Hub",
		Headless:    true,
		StaticNodes: []string{"lan-al=" + recSrv.URL},
	})
	WaitForNodeOnline(t, hubStack, "lan-al", false, 5*time.Second)

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F4-AL-Phone", "ios", false)

	conn, _, err := client.DialWS("/connect-websocket?node=lan-al", nil, map[string]string{
		"Accept-Language": "   ",
	})
	if err != nil {
		t.Fatalf("DialWS failed: %v", err)
	}
	_ = conn.Close()

	mu.Lock()
	got := append([]string(nil), alVals...)
	mu.Unlock()
	if len(got) != 0 {
		t.Fatalf("expected whitespace Accept-Language not injected on upstream dial, got %+v", got)
	}
}

func TestTier2_F4_VoiceWSSubprotocolDeclineAndUpstream404GracefulClose4404(t *testing.T) {
	// Part A: Upstream /voice/ws returns 404 -> binary failure frame + close code 4404.
	hubEnvA := NewIsolatedEnv(t)
	hubStackA := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnvA,
		Name:      "F4-4404-Hub",
		Headless:  true,
		HubSecret: "f4-4404",
	})
	lanNode := StartLANNode(t, hubStackA, NodeStackOptions{Name: "F4-4404-LAN"})
	lanNode.MockLS.SetHandler("/voice/ws", http.NotFound)

	cA := hubStackA.NewClient()
	cA.PairViaSessionAndCode(t, hubEnvA.AdminToken, "F4-4404-Phone", "ios", false)
	connA, _, err := cA.DialWS("/voice/ws?node="+url.QueryEscape(lanNode.NodeID), []string{"jetski-voice-proto"}, nil)
	if err != nil {
		t.Fatalf("DialWS /voice/ws part A failed: %v", err)
	}
	defer connA.Close()
	mt, payload, err := connA.ReadMessage()
	if err != nil || mt != websocket.BinaryMessage || len(payload) == 0 {
		t.Fatalf("expected binary failure frame before 4404 close, got mt=%d len=%d err=%v", mt, len(payload), err)
	}
	_, _, closeErr := connA.ReadMessage()
	if !websocket.IsCloseError(closeErr, 4404) {
		t.Fatalf("expected WebSocket close code 4404, got %v", closeErr)
	}

	// Part B: Remote node upgrades /voice/ws without subprotocol -> conn.Subprotocol() == "".
	noProtoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway/status":
			writeJSONResp(w, http.StatusOK, map[string]any{"status": "connected", "gatewayName": "NoProto"})
		case "/voice/ws":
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
	defer noProtoSrv.Close()

	hubEnvB := NewIsolatedEnv(t)
	hubStackB := StartHubStack(t, GatewayStackOptions{
		Env:         hubEnvB,
		Name:        "F4-NoProto-Hub",
		Headless:    true,
		StaticNodes: []string{"no-proto=" + noProtoSrv.URL},
	})
	WaitForNodeOnline(t, hubStackB, "no-proto", false, 5*time.Second)

	cB := hubStackB.NewClient()
	cB.PairViaSessionAndCode(t, hubEnvB.AdminToken, "F4-NoProto-Phone", "ios", false)
	connB, _, err := cB.DialWS("/voice/ws?node=no-proto", []string{"jetski-voice-proto"}, nil)
	if err != nil {
		t.Fatalf("DialWS /voice/ws part B failed: %v", err)
	}
	defer connB.Close()
	if connB.Subprotocol() != "" {
		t.Fatalf("expected empty Subprotocol when remote declines, got %q", connB.Subprotocol())
	}
}

func TestTier2_F4_WSBridgeToDisabledOrDisconnectedNodeFails403_502(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F4-Err-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "f4-err",
		ProbeTimeout:  400 * time.Millisecond,
	})
	lanNode := StartLANNode(t, hubStack, NodeStackOptions{Name: "F4-Err-LAN"})
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "F4-Err-Tun"})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F4-Err-Phone", "ios", false)

	cfg, ok := hubStack.Hub.Store().GetNode(lanNode.NodeID)
	if !ok {
		t.Fatalf("missing lanNode")
	}
	cfg.Enabled = false
	if _, err := hubStack.Hub.Store().UpsertNode(cfg); err != nil {
		t.Fatalf("disable lanNode: %v", err)
	}

	cDis, rDis, errDis := client.DialWS("/voice/ws?node="+url.QueryEscape(lanNode.NodeID), []string{"jetski-voice-proto"}, nil)
	if cDis != nil {
		_ = cDis.Close()
	}
	if errDis == nil || rDis == nil {
		t.Fatalf("expected WS rejection for disabled node")
	}
	_ = rDis.Body.Close()
	if rDis.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for disabled node WS, got %d", rDis.StatusCode)
	}

	tunNode.Stack.Stop()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st := hubStack.Hub.BuildStatusResponse(false)
		detached := false
		for _, n := range st.Nodes {
			if n.ID == tunNode.NodeID && !n.TunnelConnected {
				detached = true
				break
			}
		}
		if detached {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	cOff, rOff, errOff := client.DialWS("/connect-websocket?node="+url.QueryEscape(tunNode.NodeID), nil, nil)
	if cOff != nil {
		_ = cOff.Close()
	}
	if errOff == nil || rOff == nil {
		t.Fatalf("expected WS rejection for disconnected tunnel node")
	}
	_ = rOff.Body.Close()
	if rOff.StatusCode != http.StatusServiceUnavailable && rOff.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 503/502 for disconnected tunnel node WS, got %d", rOff.StatusCode)
	}
}

// =========================================================================
// F5: Offline Snapshots & hub_routes.json Boundary Cases (5 Tier 2 Tests)
// =========================================================================

func TestTier2_F5_CorruptHubRoutesJSONResilience(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:      hubEnv,
		Name:     "F5-Corrupt-Hub",
		Headless: true,
	})
	hubStack.Stop()

	if err := os.WriteFile(filepath.Join(hubEnv.DataDir, "hub_routes.json"), []byte("{not-json"), 0o600); err != nil {
		t.Fatalf("write corrupt hub_routes.json: %v", err)
	}

	restarted := RestartHubStack(t, hubStack, GatewayStackOptions{Headless: true})
	c := restarted.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "F5-Corrupt-Phone", "ios", false)
	code, body, err := c.DoJSON(http.MethodGet, "/gateway/hub/status", nil, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("expected 200 after corrupt hub_routes.json, got code=%d err=%v body=%s", code, err, string(body))
	}
}

func TestTier2_F5_EmptyOfflineCacheReturnsNoPhantomSnapshots(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "F5-Phantom-Hub",
		Headless:     true,
		StaticNodes:  []string{"DeadNode=http://127.0.0.1:1"},
		ProbeTimeout: 200 * time.Millisecond,
		ListTimeout:  300 * time.Millisecond,
	})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "F5-Phantom-Phone", "ios", false)

	var traj struct {
		TrajectorySummaries map[string]any `json:"trajectorySummaries"`
	}
	code, body, err := c.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", map[string]any{}, &traj)
	if err != nil || code != http.StatusOK || len(traj.TrajectorySummaries) != 0 {
		t.Fatalf("expected empty trajectorySummaries, got code=%d err=%v body=%s", code, err, string(body))
	}

	var projects []proxy.ProjectItem
	code, body, err = c.DoJSON(http.MethodGet, "/gateway/projects", nil, &projects)
	if err != nil || code != http.StatusOK || len(projects) != 0 {
		t.Fatalf("expected empty projects list, got code=%d err=%v body=%s", code, err, string(body))
	}
}

func TestTier2_F5_DeleteCascadeRemovesPersistedRoute(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F5-Del-Hub",
		Headless:  true,
		HubSecret: "f5-del",
	})
	nodeEnv := NewNodeEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "del5"})
	ls.AddCascade("cid-del-1", "Delete Me", "", nil)
	node := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-Del", Env: nodeEnv, MockLS: ls})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "F5-Del-Phone", "ios", false)

	if code, _, err := c.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", map[string]any{}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("warm trajectories failed: %d %v", code, err)
	}

	routesPath := filepath.Join(hubEnv.DataDir, "hub_routes.json")
	deadline := time.Now().Add(3 * time.Second)
	var indexed bool
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(routesPath); err == nil && strings.Contains(string(raw), "cid-del-1") {
			indexed = true
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !indexed {
		t.Fatalf("expected cid-del-1 persisted in hub_routes.json before delete")
	}

	code, body, err := c.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/DeleteCascadeTrajectory", map[string]any{
		"cascadeId": "cid-del-1",
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("DeleteCascadeTrajectory failed: code=%d err=%v body=%s", code, err, string(body))
	}

	_ = RestartHubStack(t, hubStack, GatewayStackOptions{Headless: true, HubSecret: "f5-del"})
	raw, err := os.ReadFile(routesPath)
	if err != nil {
		t.Fatalf("read hub_routes.json after restart: %v", err)
	}
	var routes struct {
		Cascades map[string]string `json:"cascades"`
	}
	if err := json.Unmarshal(raw, &routes); err != nil {
		t.Fatalf("unmarshal hub_routes.json: %v", err)
	}
	if _, exists := routes.Cascades["cid-del-1"]; exists {
		t.Fatalf("expected cid-del-1 removed from persisted cascades for %s, got %s", node.NodeID, string(raw))
	}
}

func TestTier2_F5_DisabledNodeOmittedFromOfflineSnapshots(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "F5-Dis-Hub",
		Headless:     true,
		HubSecret:    "f5-dis",
		ProbeTimeout: 300 * time.Millisecond,
		ListTimeout:  600 * time.Millisecond,
	})
	nodeEnv := NewNodeEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "dis5"})
	ls.AddCascade("cid-dis-1", "Dis Session", "", nil)
	node := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-Alpha", Env: nodeEnv, MockLS: ls})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "F5-Dis-Phone", "ios", false)
	_, _, _ = c.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", map[string]any{}, nil)
	_, _, _ = c.DoJSON(http.MethodGet, "/gateway/projects", nil, nil)

	cfg, ok := hubStack.Hub.Store().GetNode(node.NodeID)
	if !ok {
		t.Fatalf("missing node %q", node.NodeID)
	}
	cfg.Enabled = false
	if _, err := hubStack.Hub.Store().UpsertNode(cfg); err != nil {
		t.Fatalf("disable node: %v", err)
	}
	node.Stack.Stop()

	var traj struct {
		TrajectorySummaries map[string]any `json:"trajectorySummaries"`
	}
	code, body, err := c.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", map[string]any{}, &traj)
	if err != nil || code != http.StatusOK || len(traj.TrajectorySummaries) != 0 {
		t.Fatalf("expected disabled node omitted from offline trajectories, got code=%d err=%v body=%s", code, err, string(body))
	}

	var projects []proxy.ProjectItem
	code, body, err = c.DoJSON(http.MethodGet, "/gateway/projects", nil, &projects)
	if err != nil || code != http.StatusOK || len(projects) != 0 {
		t.Fatalf("expected disabled node omitted from offline projects, got code=%d err=%v body=%s", code, err, string(body))
	}
}

func TestTier2_F5_DebounceCoalescesRapidRouteUpdates(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F5-Coal-Hub",
		Headless:  true,
		HubSecret: "f5-coal",
	})
	nodeEnv := NewNodeEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "coal"})
	for i := 1; i <= 3; i++ {
		ls.AddCascade(fmt.Sprintf("cid-coal-%d", i), fmt.Sprintf("Coal %d", i), "", nil)
	}
	node := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-Coal", Env: nodeEnv, MockLS: ls})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "F5-Coal-Phone", "ios", false)

	if code, _, err := c.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", map[string]any{}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("warm cascades failed: %d %v", code, err)
	}
	var createdTerms []string
	for i := 1; i <= 5; i++ {
		var tr struct {
			TerminalID string `json:"terminalId"`
		}
		code, body, err := c.DoJSON(http.MethodPost, "/gateway/terminal/create?node="+url.QueryEscape(node.NodeID), map[string]any{"cwd": nodeEnv.WorkspaceRoot}, &tr)
		if err != nil || code != http.StatusOK || tr.TerminalID == "" {
			t.Fatalf("terminal/create %d failed: code=%d err=%v body=%s", i, code, err, string(body))
		}
		createdTerms = append(createdTerms, tr.TerminalID)
	}

	routesPath := filepath.Join(hubEnv.DataDir, "hub_routes.json")
	deadline := time.Now().Add(3 * time.Second)
	var okAll bool
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(routesPath)
		if err == nil {
			var parsed struct {
				Cascades  map[string]string `json:"cascades"`
				Terminals map[string]string `json:"terminals"`
			}
			if json.Unmarshal(raw, &parsed) == nil {
				allOK := true
				for i := 1; i <= 3; i++ {
					if parsed.Cascades[fmt.Sprintf("cid-coal-%d", i)] != node.NodeID {
						allOK = false
					}
				}
				for _, tid := range createdTerms {
					if parsed.Terminals[tid] != node.NodeID {
						allOK = false
					}
				}
				if allOK {
					okAll = true
					break
				}
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !okAll {
		raw, _ := os.ReadFile(routesPath)
		t.Fatalf("expected coalesced hub_routes.json containing all 3 cascades + 5 terminals, got %s", string(raw))
	}
	if _, err := os.Stat(routesPath + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("expected no leftover .tmp file")
	}
}

// =========================================================================
// F6: EncodeNodePath / DecodeNodePath Boundary & Invalid Inputs (5 Tier 2 Tests)
// =========================================================================

func TestTier2_F6_DecodeNodePathInvalidInputs(t *testing.T) {
	invalid := []string{
		"",
		"/plain",
		"/p []",
		"/p [a/b]",
		`/p [a\b]`,
		"/p [a b]",
		"/p [a\tb]",
		"/p [a\rb]",
		"/p [a\nb]",
		" [NodeA]",
		"[NodeA]",
		"/p [NodeA] extra",
	}
	for _, raw := range invalid {
		if nid, clean, ok := hub.DecodeNodePath(raw); ok {
			t.Fatalf("DecodeNodePath(%q) = (%q, %q, true), want ok=false", raw, nid, clean)
		}
	}
}

func TestTier2_F6_EncodeNodePathEdgeCases(t *testing.T) {
	if got := hub.EncodeNodePath("n1", ""); got != "" {
		t.Fatalf("EncodeNodePath(n1, \"\") = %q", got)
	}
	if got := hub.EncodeNodePath("", "/a"); got != "/a" {
		t.Fatalf("EncodeNodePath(\"\", /a) = %q", got)
	}
	if got := hub.EncodeNodePath("local", "/a"); got != "/a" {
		t.Fatalf("EncodeNodePath(local, /a) = %q", got)
	}
	if got := hub.EncodeNodePath("n1", " /a [n1] "); got != "/a [n1]" {
		t.Fatalf("EncodeNodePath(n1, \" /a [n1] \") = %q, want \"/a [n1]\"", got)
	}
}

func TestTier2_F6_DecodeNodePathRejectsUnknownEncodedNodeFailClosed(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F6-Ghost-Hub",
		Headless:  true,
		HubSecret: "f6-ghost",
	})
	nodeEnv := NewNodeEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "gh6"})
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "HealthyNode", Env: nodeEnv, MockLS: ls})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "F6-Ghost-Phone", "ios", false)
	ls.ResetRequests()

	ghostPath := hub.EncodeNodePath("ghost-node", "/tmp/x")
	for _, call := range []struct {
		m, p string
		b    any
	}{
		{http.MethodGet, "/gateway/fs/dirs?path=" + url.QueryEscape(ghostPath), nil},
		{http.MethodPost, "/gateway/fs/mkdir", map[string]any{"parentPath": ghostPath, "name": "x"}},
		{http.MethodPost, "/gateway/projects/create", map[string]any{"path": ghostPath}},
		{http.MethodPost, "/gateway/terminal/create", map[string]any{"cwd": ghostPath}},
		{http.MethodGet, "/gateway/artifacts/snapshots?artifactUri=" + url.QueryEscape(ghostPath), nil},
	} {
		code, body, err := c.DoJSON(call.m, call.p, call.b, nil)
		if err != nil || code != http.StatusNotFound {
			t.Fatalf("expected 404 fail-closed for unknown encoded node on %s %s, got code=%d err=%v body=%s",
				call.m, call.p, code, err, string(body))
		}
	}
	if len(ls.Requests()) != 0 {
		t.Fatalf("expected 0 requests forwarded to healthy fallback node, got %d", len(ls.Requests()))
	}
}

func TestTier2_F6_EncodedPathWithBracketedDirName(t *testing.T) {
	p := "/repo/[v2]/app"
	if nid, clean, ok := hub.DecodeNodePath(p); ok {
		t.Fatalf("DecodeNodePath(%q) = (%q, %q, true), want ok=false", p, nid, clean)
	}
	enc := hub.EncodeNodePath("node-1", p)
	if enc != "/repo/[v2]/app [node-1]" {
		t.Fatalf("EncodeNodePath = %q", enc)
	}
	nid, clean, ok := hub.DecodeNodePath(enc)
	if !ok || nid != "node-1" || clean != p {
		t.Fatalf("DecodeNodePath(%q) = (%q, %q, %v), want (node-1, %q, true)", enc, nid, clean, ok, p)
	}
}

func TestTier2_F6_EncodedPathWithDenyPathsEnforcement(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F6-Deny-Hub",
		Headless:  true,
		HubSecret: "f6-deny",
	})
	nodeEnv := NewNodeEnv(t)
	secretDir := filepath.Join(nodeEnv.WorkspaceRoot, "secret")
	_ = os.MkdirAll(secretDir, 0o755)
	lsB := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "f6d"})
	nodeB := StartLANNode(t, hubStack, NodeStackOptions{
		Name:      "Node-B",
		Env:       nodeEnv,
		MockLS:    lsB,
		DenyPaths: []string{secretDir},
	})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "F6-Deny-Phone", "ios", false)
	lsB.ResetRequests()

	encDenied := hub.EncodeNodePath(nodeB.NodeID, filepath.Join(secretDir, "k"))
	if code, _, err := c.DoJSON(http.MethodGet, "/gateway/fs/dirs?path="+url.QueryEscape(encDenied), nil, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 on encoded DenyPaths fs/dirs, got code=%d err=%v", code, err)
	}
	if code, _, err := c.DoJSON(http.MethodPost, "/gateway/projects/create", map[string]any{"path": encDenied}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 on encoded DenyPaths projects/create, got code=%d err=%v", code, err)
	}
	if len(lsB.RequestsFor("CreateProject")) != 0 {
		t.Fatalf("expected 0 CreateProject calls on denied encoded path")
	}
}

// =========================================================================
// F7: Layer-2 Aggregated Routes Boundary & Error Cases (6 Tier 2 Tests)
// =========================================================================

func TestTier2_F7_SidecarUIUnknownNodeAndMissingID(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F7-SC-Err-Hub",
		Headless:  true,
		HubSecret: "f7-sc-err",
	})
	nodeEnv := NewNodeEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "scerr"})
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-A", Env: nodeEnv, MockLS: ls})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "F7-SC-Phone", "ios", false)

	if code, _, err := c.DoJSON(http.MethodGet, "/gateway/sidecar-ui/", nil, nil); err != nil || code != http.StatusBadRequest {
		t.Fatalf("expected 400 on /gateway/sidecar-ui/, got code=%d err=%v", code, err)
	}

	ls.ResetRequests()
	for _, sel := range []string{"node=ghost", "mgy_node=ghost"} {
		if code, _, err := c.DoJSON(http.MethodGet, "/gateway/sidecar-ui/demo/?"+sel, nil, nil); err != nil || code != http.StatusNotFound {
			t.Fatalf("expected 404 fail-closed for %s, got code=%d err=%v", sel, code, err)
		}
	}
	if len(ls.RequestsFor("GetSidecars")) != 0 {
		t.Fatalf("expected 0 GetSidecars hits on online node for unknown explicit node")
	}
}

func TestTier2_F7_SidecarUIRedirectStripsTicketAndNoTrailingSlash(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F7-Redir-Hub",
		Headless:  true,
		HubSecret: "f7-redir",
	})
	nodeEnv := NewNodeEnv(t)
	lsB := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "redir"})
	nodeB := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-B", Env: nodeEnv, MockLS: lsB})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "F7-Redir-Phone", "ios", false)

	var tick struct {
		Ticket string `json:"ticket"`
	}
	if code, body, err := c.DoJSON(http.MethodPost, "/api/v1/auth/ws-ticket", nil, &tick); err != nil || code != http.StatusOK || tick.Ticket == "" {
		t.Fatalf("ws-ticket failed: code=%d err=%v body=%s", code, err, string(body))
	}

	noTok := c.Clone()
	noTok.Token = ""
	noTok.Cookie = nil
	resp, body, err := noTok.Do(
		http.MethodGet,
		"/gateway/sidecar-ui/schedule-redir-1?node="+url.QueryEscape(nodeB.NodeID)+"&ticket="+url.QueryEscape(tick.Ticket)+"&view=aux",
		nil,
		nil,
	)
	if err != nil || resp.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("expected 307 TemporaryRedirect, got resp=%v err=%v body=%s", resp, err, string(body))
	}
	loc := resp.Header.Get("Location")
	if loc != "/gateway/sidecar-ui/schedule-redir-1/?view=aux" || strings.Contains(loc, "ticket=") {
		t.Fatalf("unexpected redirect Location %q", loc)
	}
	var sawSticky bool
	for _, ck := range resp.Cookies() {
		if ck.Name == "mgy_sidecar_node" && ck.Value == nodeB.NodeID {
			sawSticky = true
		}
	}
	if !sawSticky {
		t.Fatalf("expected Set-Cookie mgy_sidecar_node=%s on redirect response", nodeB.NodeID)
	}
}

func TestTier2_F7_CloneUnknownJobAndOutsideAllowedRoots(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F7-ClErr-Hub",
		Headless:  true,
		HubSecret: "f7-clerr",
	})
	nodeEnv := NewNodeEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "clerr"})
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-B", Env: nodeEnv, MockLS: ls})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "F7-ClErr-Phone", "ios", false)

	if code, _, err := c.DoJSON(http.MethodGet, "/gateway/projects/clone/status?jobId=missing", nil, nil); err != nil || code != http.StatusNotFound {
		t.Fatalf("expected 404 on unknown clone status jobId, got code=%d err=%v", code, err)
	}
	if code, _, err := c.DoJSON(http.MethodPost, "/gateway/projects/clone/cancel", map[string]any{"jobId": "missing"}, nil); err != nil || code != http.StatusNotFound {
		t.Fatalf("expected 404 on unknown clone cancel jobId, got code=%d err=%v", code, err)
	}
	if code, _, err := c.DoJSON(http.MethodPost, "/gateway/projects/clone", map[string]any{
		"repoSlug":  "e2e/a",
		"parentDir": "/etc",
	}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 outside_allowed_roots on parentDir=/etc, got code=%d err=%v", code, err)
	}
}

func TestTier2_F7_FSDirsAndMkdirTraversalAndOutsideRoots(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F7-FSErr-Hub",
		Headless:  true,
		HubSecret: "f7-fserr",
	})
	nodeEnv := NewNodeEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "fserr"})
	nodeB := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-B", Env: nodeEnv, MockLS: ls})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "F7-FSErr-Phone", "ios", false)

	if code, _, err := c.DoJSON(http.MethodGet, "/gateway/fs/dirs?node="+url.QueryEscape(nodeB.NodeID)+"&path=/etc", nil, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 for /gateway/fs/dirs path=/etc, got code=%d err=%v", code, err)
	}
	if code, _, err := c.DoJSON(http.MethodPost, "/gateway/fs/mkdir", map[string]any{
		"nodeId":     nodeB.NodeID,
		"parentPath": nodeEnv.WorkspaceRoot,
		"name":       "../escape",
	}, nil); err != nil || code != http.StatusBadRequest {
		t.Fatalf("expected 400 for mkdir ../escape, got code=%d err=%v", code, err)
	}
	if code, _, err := c.DoJSON(http.MethodPost, "/gateway/fs/mkdir", map[string]any{
		"nodeId":     nodeB.NodeID,
		"parentPath": filepath.Join(nodeEnv.WorkspaceRoot, "no-such-parent"),
		"name":       "x",
	}, nil); err != nil || code != http.StatusBadRequest {
		t.Fatalf("expected 400 for mkdir missing parent, got code=%d err=%v", code, err)
	}
}

func TestTier2_F7_SubagentStopRejectsMainConversationAndMissingID(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F7-SubErr-Hub",
		Headless:  true,
		HubSecret: "f7-suberr",
	})
	nodeEnv := NewNodeEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "sube"})
	ls.AddCascade("cid-main-1", "Main Session", "", nil)
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-A", Env: nodeEnv, MockLS: ls})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "F7-SubErr-Phone", "ios", false)

	if code, _, err := c.DoJSON(http.MethodPost, "/gateway/subagent/stop", map[string]any{}, nil); err != nil || code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty subagent/stop, got code=%d err=%v", code, err)
	}
	if code, _, err := c.DoJSON(http.MethodPost, "/gateway/subagent/stop", map[string]any{"conversationId": "cid-main-1"}, nil); err != nil || code != http.StatusBadRequest {
		t.Fatalf("expected 400 for main conversation subagent/stop, got code=%d err=%v", code, err)
	}
	if code, _, err := c.DoJSON(http.MethodPost, "/gateway/subagent/stop", map[string]any{"conversationId": "nonexistent-sub"}, nil); err != nil || code != http.StatusNotFound {
		t.Fatalf("expected 404 for nonexistent subagent/stop, got code=%d err=%v", code, err)
	}
}

func TestTier2_F7_TerminalStreamMissingIDAndUnknownNode(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F7-TErr-Hub",
		Headless:  true,
		HubSecret: "f7-terr",
	})
	nodeEnv := NewNodeEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "terr"})
	nodeB := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-B", Env: nodeEnv, MockLS: ls})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "F7-TErr-Phone", "ios", false)

	wsConn, wsResp, wsErr := c.DialWS("/gateway/terminal/stream", nil, nil)
	if wsConn != nil {
		_ = wsConn.Close()
	}
	if wsErr == nil || wsResp == nil {
		t.Fatalf("expected WS rejection for missing terminalId")
	}
	_ = wsResp.Body.Close()
	if wsResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing terminalId on /gateway/terminal/stream, got %d", wsResp.StatusCode)
	}

	if code, _, err := c.DoJSON(http.MethodPost, "/gateway/terminal/create?node=ghost", map[string]any{}, nil); err != nil || code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown node terminal/create, got code=%d err=%v", code, err)
	}
	if code, _, err := c.DoJSON(http.MethodPost, "/gateway/terminal/input", map[string]any{"nodeId": nodeB.NodeID, "input": "ls"}, nil); err != nil || code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing terminalId on terminal/input, got code=%d err=%v", code, err)
	}
}

// =========================================================================
// F8: Node Permission Policies & Default Split Boundary (6 Tier 2 Tests)
// =========================================================================

func TestTier2_F8_DenyPathsTraversalAndBackslashAndFileURI(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F8-Trav-Hub",
		Headless:  true,
		HubSecret: "f8-trav",
	})
	nodeEnv := NewNodeEnv(t)
	secretDir := filepath.Join(nodeEnv.WorkspaceRoot, "secret")
	publicDir := filepath.Join(nodeEnv.WorkspaceRoot, "public")
	_ = os.MkdirAll(secretDir, 0o755)
	_ = os.MkdirAll(publicDir, 0o755)

	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "trav"})
	node := StartLANNode(t, hubStack, NodeStackOptions{
		Name:      "Node-Trav",
		Env:       nodeEnv,
		MockLS:    ls,
		DenyPaths: []string{secretDir},
	})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "F8-Trav-Phone", "ios", false)

	variants := []string{
		filepath.Join(publicDir, "..", "secret", "k"),
		"file://" + filepath.ToSlash(filepath.Join(secretDir, "k")),
		strings.ReplaceAll(filepath.Join(secretDir, "k"), "/", `\`),
		filepath.ToSlash(secretDir) + "/",
		hub.EncodeNodePath(node.NodeID, filepath.Join(secretDir, "k")),
	}
	for _, v := range variants {
		if code, _, err := c.DoJSON(http.MethodGet, "/gateway/fs/dirs?mgy_node="+url.QueryEscape(node.NodeID)+"&path="+url.QueryEscape(v), nil, nil); err != nil || code != http.StatusForbidden {
			t.Fatalf("expected 403 fs/dirs for variant %q, got code=%d err=%v", v, code, err)
		}
		if code, _, err := c.DoJSON(http.MethodPost, "/gateway/cascade/new?mgy_node="+url.QueryEscape(node.NodeID), map[string]any{"workspaceUri": v}, nil); err != nil || code != http.StatusForbidden {
			t.Fatalf("expected 403 cascade/new for variant %q, got code=%d err=%v", v, code, err)
		}
	}
	if code, _, err := c.DoJSON(http.MethodPost, "/gateway/fs/mkdir?mgy_node="+url.QueryEscape(node.NodeID), map[string]any{
		"parentPath": publicDir,
		"name":       "../secret",
	}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 fs/mkdir traversal into denied dir, got code=%d err=%v", code, err)
	}
}

func TestTier2_F8_DenyPathsSiblingPrefixAllowed(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F8-Sib-Hub",
		Headless:  true,
		HubSecret: "f8-sib",
	})
	nodeEnv := NewNodeEnv(t)
	secretDir := filepath.Join(nodeEnv.WorkspaceRoot, "secret")
	secret2Dir := filepath.Join(nodeEnv.WorkspaceRoot, "secret2")
	secretBakDir := filepath.Join(nodeEnv.WorkspaceRoot, "secret_bak")
	for _, d := range []string{secretDir, secret2Dir, secretBakDir} {
		_ = os.MkdirAll(d, 0o755)
	}

	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "sib"})
	node := StartLANNode(t, hubStack, NodeStackOptions{
		Name:      "Node-Sib",
		Env:       nodeEnv,
		MockLS:    ls,
		DenyPaths: []string{secretDir},
	})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "F8-Sib-Phone", "ios", false)

	for _, allowed := range []string{secret2Dir, secretBakDir} {
		if code, body, err := c.DoJSON(http.MethodGet, "/gateway/fs/dirs?node="+url.QueryEscape(node.NodeID)+"&path="+url.QueryEscape(allowed), nil, nil); err != nil || code != http.StatusOK {
			t.Fatalf("expected 200 on sibling prefix %q, got code=%d err=%v body=%s", allowed, code, err, string(body))
		}
	}
	if code, body, err := c.DoJSON(http.MethodPost, "/gateway/fs/mkdir", map[string]any{
		"nodeId":     node.NodeID,
		"parentPath": secret2Dir,
		"name":       "child",
	}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("expected 200 mkdir under secret2, got code=%d err=%v body=%s", code, err, string(body))
	}
}

func TestTier2_F8_WriteDefaultSkipsReadOnlyNode(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	envRO := NewNodeEnv(t)
	envRW := NewNodeEnv(t)
	lsRO := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envRO.WorkspaceRoot, NodeTag: "wro"})
	lsRW := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envRW.WorkspaceRoot, NodeTag: "wrw"})

	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F8-WSkip-Hub",
		Headless:  true,
		HubSecret: "f8-wskip",
	})
	nodeRO := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-RO", Env: envRO, MockLS: lsRO, ReadOnly: true})
	nodeRW := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-RW", Env: envRW, MockLS: lsRW, ReadOnly: false})

	hubStack = RestartHubStack(t, hubStack, GatewayStackOptions{
		Headless:     true,
		HubSecret:    "f8-wskip",
		WriteDefault: nodeRO.NodeID, // Points to a ReadOnly node; unscoped writes must skip it.
	})
	WaitForNodeOnline(t, hubStack, nodeRO.NodeID, false, 5*time.Second)
	WaitForNodeOnline(t, hubStack, nodeRW.NodeID, false, 5*time.Second)

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "F8-WSkip-Phone", "ios", false)
	lsRO.ResetRequests()
	lsRW.ResetRequests()

	code, body, err := c.DoJSON(http.MethodPost, "/gateway/terminal/create", map[string]any{}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("expected 200 unscoped terminal/create falling back to nodeRW, got code=%d err=%v body=%s", code, err, string(body))
	}
	if len(lsRW.RequestsFor("CreateTerminal")) != 1 || len(lsRO.RequestsFor("CreateTerminal")) != 0 {
		t.Fatalf("expected terminal/create routed to nodeRW and skipping ReadOnly WriteDefault")
	}
}

func TestTier2_F8_AllNodesReadOnlyRejectsUnscopedWrite(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F8-AllRO-Hub",
		Headless:  true,
		HubSecret: "f8-allro",
	})
	env1 := NewNodeEnv(t)
	env2 := NewNodeEnv(t)
	_ = StartLANNode(t, hubStack, NodeStackOptions{
		Name:     "RO-1",
		Env:      env1,
		MockLS:   NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env1.WorkspaceRoot, NodeTag: "aro1"}),
		ReadOnly: true,
	})
	_ = StartLANNode(t, hubStack, NodeStackOptions{
		Name:     "RO-2",
		Env:      env2,
		MockLS:   NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env2.WorkspaceRoot, NodeTag: "aro2"}),
		ReadOnly: true,
	})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "F8-AllRO-Phone", "ios", false)

	for _, call := range []struct {
		p string
		b any
	}{
		{"/gateway/terminal/create", map[string]any{}},
		{"/gateway/fs/mkdir", map[string]any{"parentPath": env1.WorkspaceRoot, "name": "blocked"}},
		{"/gateway/ai-assist/prefs", map[string]any{"autoLanguage": true}},
	} {
		code, body, err := c.DoJSON(http.MethodPost, call.p, call.b, nil)
		if err != nil || code != http.StatusForbidden {
			t.Fatalf("expected 403 when all nodes ReadOnly on %s, got code=%d err=%v body=%s", call.p, code, err, string(body))
		}
	}
}

func TestTier2_F8_DisabledNodeExplicitFailClosed(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F8-DisExp-Hub",
		Headless:  true,
		HubSecret: "f8-disexp",
	})
	envA := NewNodeEnv(t)
	envB := NewNodeEnv(t)
	lsA := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envA.WorkspaceRoot, NodeTag: "dea"})
	lsB := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envB.WorkspaceRoot, NodeTag: "deb"})
	nodeA := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-A", Env: envA, MockLS: lsA})
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-B", Env: envB, MockLS: lsB})

	cfg, ok := hubStack.Hub.Store().GetNode(nodeA.NodeID)
	if !ok {
		t.Fatalf("missing nodeA")
	}
	cfg.Enabled = false
	if _, err := hubStack.Hub.Store().UpsertNode(cfg); err != nil {
		t.Fatalf("disable nodeA: %v", err)
	}

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "F8-DisExp-Phone", "ios", false)
	lsB.ResetRequests()

	if code, _, err := c.DoJSON(http.MethodGet, "/gateway/fs/dirs?node="+url.QueryEscape(nodeA.NodeID)+"&path="+url.QueryEscape(envA.WorkspaceRoot), nil, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 for disabled explicit node fs/dirs, got code=%d err=%v", code, err)
	}
	if code, _, err := c.DoJSON(http.MethodPost, "/gateway/cascade/new?node="+url.QueryEscape(nodeA.NodeID), map[string]any{}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 for disabled explicit node cascade/new, got code=%d err=%v", code, err)
	}
	if len(lsB.Requests()) != 0 {
		t.Fatalf("expected 0 fallback hits on nodeB")
	}
}

func TestTier2_F8_HeadlessExplicitLocalFailClosed(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:       hubEnv,
		Name:      "F8-HeadlessLoc-Hub",
		Headless:  true,
		HubSecret: "f8-hloc",
	})
	envB := NewNodeEnv(t)
	lsB := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envB.WorkspaceRoot, NodeTag: "hlb"})
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-B", Env: envB, MockLS: lsB})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "F8-HLoc-Phone", "ios", false)
	lsB.ResetRequests()

	for _, call := range []struct {
		m, p string
		b    any
	}{
		{http.MethodGet, "/gateway/fs/dirs?node=local&path=" + url.QueryEscape(envB.WorkspaceRoot), nil},
		{http.MethodPost, "/gateway/terminal/create", map[string]any{"nodeId": "local"}},
		{http.MethodPost, "/gateway/projects/create", map[string]any{"nodeId": "local", "path": envB.WorkspaceRoot}},
		{http.MethodPost, "/gateway/cascade/new?node=local", map[string]any{}},
	} {
		code, body, err := c.DoJSON(call.m, call.p, call.b, nil)
		if err != nil || code != http.StatusNotFound {
			t.Fatalf("expected 404 for headless explicit local on %s %s, got code=%d err=%v body=%s",
				call.m, call.p, code, err, string(body))
		}
	}
	if len(lsB.Requests()) != 0 {
		t.Fatalf("expected 0 fallback hits on nodeB for explicit local")
	}
}

// =========================================================================
// F9: Reverse Proxy & Push Redact Label Boundary Cases (6 Tier 2 Tests)
// =========================================================================

func TestTier2_F9_HostcheckRejectsEvilOriginAndDNSRebinding(t *testing.T) {
	for _, tc := range []struct {
		host, origin, sfs, sfm string
	}{
		{"evil.com:58900", "", "", ""},
		{"127.0.0.1:58900", "null", "", ""},
		{"127.0.0.1:58900", "https://evil.com", "", ""},
		{"127.0.0.1:58900", "", "cross-site", "cors"},
	} {
		r := httptest.NewRequest(http.MethodGet, "/gateway/status", nil)
		r.Host = tc.host
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		if tc.sfs != "" {
			r.Header.Set("Sec-Fetch-Site", tc.sfs)
		}
		if tc.sfm != "" {
			r.Header.Set("Sec-Fetch-Mode", tc.sfm)
		}
		if auth.ImplicitTrustRequestOK(r) {
			t.Fatalf("expected ImplicitTrustRequestOK == false for %+v", tc)
		}
	}

	hubEnv := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: hubEnv.WorkspaceRoot})
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:            hubEnv,
		Name:           "F9-Rebind-Hub",
		ListenLoopback: true,
		MockLS:         ls,
	})

	for _, tc := range []struct {
		host, origin string
	}{
		{"rebind.evil.com:8080", ""},
		{"127.0.0.1:58900", "https://evil.com"},
	} {
		c := hubStack.NewClient()
		c.HostHeader = tc.host
		c.OriginHeader = tc.origin
		code, _, err := c.DoJSON(http.MethodGet, "/gateway/status", nil, nil)
		if err != nil || code != http.StatusUnauthorized {
			t.Fatalf("expected 401 on %+v without token, got code=%d err=%v", tc, code, err)
		}
	}
}

func TestTier2_F9_CookieCSRFAndWSOriginRejectsCrossSiteAndSiblingSubdomain(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: hubEnv.WorkspaceRoot})
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:    hubEnv,
		Name:   "F9-Sub-Hub",
		MockLS: ls,
	})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "F9-Sub-Browser", "web", false)
	cc := c.Clone()
	cc.Token = ""
	cc.HostHeader = "app.jiuge.space"
	cc.OriginHeader = "https://evil.jiuge.space"

	if code, _, err := cc.DoJSON(http.MethodPost, "/gateway/hub/filter", map[string]any{"node_id": "all"}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 CSRF sibling subdomain rejection, got code=%d err=%v", code, err)
	}

	for _, badOrig := range []string{"https://evil.jiuge.space", "null"} {
		wsTry := cc.Clone()
		wsTry.OriginHeader = badOrig
		conn, resp, err := wsTry.DialWS("/gateway/events", nil, nil)
		if conn != nil {
			_ = conn.Close()
		}
		if err == nil || resp == nil {
			t.Fatalf("expected cookie WS 403 for origin=%q", badOrig)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for cookie WS origin=%q, got %d", badOrig, resp.StatusCode)
		}
	}
}

func TestTier2_F9_HostcheckPortMismatchRejected(t *testing.T) {
	t.Setenv("MULTIGRAVITY_ALLOWED_ORIGINS", "https://hub.example.com:8443")

	rPost := httptest.NewRequest(http.MethodPost, "/gateway/hub/filter", nil)
	rPost.Host = "127.0.0.1:58900"
	rPost.Header.Set("Origin", "https://hub.example.com")
	if auth.CookieWriteCSRFOK(rPost) || auth.CookieWSOriginOK(rPost) || proxy.IsAllowedOrigin("https://hub.example.com", "127.0.0.1:58900") {
		t.Fatalf("expected port mismatch (:8443 vs implicit :443) rejected")
	}

	hubEnv := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: hubEnv.WorkspaceRoot})
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:    hubEnv,
		Name:   "F9-Port-Hub",
		MockLS: ls,
	})
	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "F9-Port-Browser", "web", false)
	cc := c.Clone()
	cc.Token = ""
	cc.OriginHeader = "https://hub.example.com"

	conn, resp, err := cc.DialWS("/gateway/events", nil, nil)
	if conn != nil {
		_ = conn.Close()
	}
	if err == nil || resp == nil {
		t.Fatalf("expected cookie WS rejection on port mismatch")
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on port mismatch cookie WS, got %d", resp.StatusCode)
	}
}

func TestTier2_F9_WSBridgeRejectsUntrustedOriginOverTunnel(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F9-TunOrig-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "f9-tunorig",
	})
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "F9-TunOrig-Node"})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "F9-TunOrig-Phone", "ios", false)
	tunNode.MockLS.ResetRequests()

	conn, resp, err := c.DialWS("/voice/ws?node="+url.QueryEscape(tunNode.NodeID), []string{"jetski-voice-proto"}, map[string]string{
		"Origin": "https://attacker.example.com",
	})
	if conn != nil {
		_ = conn.Close()
	}
	if err == nil || resp == nil {
		t.Fatalf("expected 403 on untrusted Origin over tunnel WS bridge")
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden, got %d", resp.StatusCode)
	}
	if len(tunNode.MockLS.RequestsFor("/voice/ws")) != 0 {
		t.Fatalf("expected 0 /voice/ws hits on tunnel node MockLS")
	}
}

func TestTier2_F9_PushRedactKeepLabelCaseAndUserOptOut(t *testing.T) {
	for _, offVal := range []string{"0", "false", "no", ""} {
		t.Setenv("MGY_PUSH_REDACT_KEEP_LABEL", offVal)
		if cfg := config.GetNotificationConfig(); cfg.PushRedactKeepLabel {
			t.Fatalf("expected PushRedactKeepLabel=false for %q", offVal)
		}
	}
	for _, onVal := range []string{"true", "yes", "1", "TRUE"} {
		t.Setenv("MGY_PUSH_REDACT_KEEP_LABEL", onVal)
		if cfg := config.GetNotificationConfig(); !cfg.PushRedactKeepLabel {
			t.Fatalf("expected PushRedactKeepLabel=true for %q", onVal)
		}
	}

	apns := NewMockAPNsServer(t)
	t.Setenv("MGY_PUSH_REDACT", "1")
	t.Setenv("MGY_PUSH_REDACT_KEEP_LABEL", "1")

	hubEnv := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: hubEnv.WorkspaceRoot})
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:              hubEnv,
		Name:             "OptOut-Hub",
		MockLS:           ls,
		APNsRelayURL:     apns.Server.URL,
		LiveActivityPush: true,
	})

	c := hubStack.NewClient()
	pr := c.PairViaSessionAndCode(t, hubEnv.AdminToken, "F9-OptOut-Phone", "ios", false)
	for _, tok := range []struct {
		tokType string
		hexTok  string
	}{
		{"alert", strings.Repeat("12", 32)},
		{"live_activity_start", strings.Repeat("34", 32)},
	} {
		code, body, err := c.DoJSON(http.MethodPost, "/api/v1/device/push-token", map[string]any{
			"platform":                "ios",
			"token_type":              tok.tokType,
			"token":                   tok.hexTok,
			"device_id":               pr.DeviceID,
			"notifications_enabled":   true,
			"live_activities_enabled": true,
			"show_gateway_label":      false,
			"gateway_label":           "OptOut-Hub",
		}, nil)
		if err != nil || code != http.StatusOK {
			t.Fatalf("register %s failed: code=%d err=%v body=%s", tok.tokType, code, err, string(body))
		}
	}

	if err := hubStack.Notifier.NotifyCompleted("cid-optout", "Secret Title", 1); err != nil {
		t.Fatalf("NotifyCompleted: %v", err)
	}
	hubStack.Notifier.LiveActivity().EnqueueLatest(&proxy.TrajectoryDetails{
		CascadeID: "cid-optout",
		Title:     "Secret Title",
		Status:    "CASCADE_RUN_STATUS_RUNNING",
	})

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(apns.Alerts()) > 0 && len(apns.LiveActivities()) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(apns.Alerts()) == 0 || len(apns.LiveActivities()) == 0 {
		t.Fatalf("expected APNs alert and live activity captured")
	}
	if apns.Alerts()[0].Subtitle != "" {
		t.Fatalf("expected empty Subtitle when show_gateway_label=false, got %q", apns.Alerts()[0].Subtitle)
	}
	if apns.LiveActivities()[0].Attributes != nil && apns.LiveActivities()[0].Attributes.GatewayLabel != "" {
		t.Fatalf("expected empty GatewayLabel when show_gateway_label=false, got %q", apns.LiveActivities()[0].Attributes.GatewayLabel)
	}
}

func TestTier2_F9_ForwardedNodePushRespectsKeepLabel(t *testing.T) {
	for _, keep := range []bool{false, true} {
		t.Run(fmt.Sprintf("KeepLabel=%v", keep), func(t *testing.T) {
			apns := NewMockAPNsServer(t)
			t.Setenv("MGY_PUSH_REDACT", "1")
			if keep {
				t.Setenv("MGY_PUSH_REDACT_KEEP_LABEL", "1")
			} else {
				t.Setenv("MGY_PUSH_REDACT_KEEP_LABEL", "")
			}

			hubEnv := NewIsolatedEnv(t)
			hubStack := StartHubStack(t, GatewayStackOptions{
				Env:                 hubEnv,
				Name:                "Fwd-Hub",
				Headless:            true,
				HubSecret:           "fwd-sec",
				APNsRelayURL:        apns.Server.URL,
				LiveActivityPush:    true,
				PushRedact:          true,
				PushRedactKeepLabel: keep,
			})

			c := hubStack.NewClient()
			pr := c.PairViaSessionAndCode(t, hubEnv.AdminToken, "Fwd-Phone", "ios", false)
			for _, tok := range []struct {
				tokType string
				hexTok  string
			}{
				{"alert", strings.Repeat("56", 32)},
				{"live_activity_start", strings.Repeat("78", 32)},
			} {
				code, body, err := c.DoJSON(http.MethodPost, "/api/v1/device/push-token", map[string]any{
					"platform":                "ios",
					"token_type":              tok.tokType,
					"token":                   tok.hexTok,
					"device_id":               pr.DeviceID,
					"notifications_enabled":   true,
					"live_activities_enabled": true,
					"show_gateway_label":      true,
					"gateway_label":           "Fwd-Hub",
				}, nil)
				if err != nil || code != http.StatusOK {
					t.Fatalf("push-token %s failed: code=%d err=%v body=%s", tok.tokType, code, err, string(body))
				}
			}

			var regResp hub.RegisterNodeResponse
			code, body, err := c.DoJSON(http.MethodPost, "/api/v1/hub/register", hub.RegisterNodeRequest{
				NodeID:    "fwd-node-1",
				Name:      "WorkerNode",
				Transport: "tunnel",
				Secret:    "fwd-sec",
			}, &regResp)
			if err != nil || code != http.StatusOK {
				t.Fatalf("register fwd-node-1 failed: code=%d err=%v body=%s", code, err, string(body))
			}

			// Forward push alert.
			code, body, err = c.DoJSON(http.MethodPost, "/api/v1/hub/internal/event", hub.NodeEventPayload{
				NodeID:    regResp.NodeID,
				NodeName:  "WorkerNode",
				Type:      "push",
				CascadeID: "cid-fwd-1",
				Title:     "Confidential Secret Repo",
				Body:      "Sensitive task completed",
			}, nil, map[string]string{hub.HeaderHubToken: regResp.NodeToken})
			if err != nil || code != http.StatusOK {
				t.Fatalf("internal/event push failed: code=%d err=%v body=%s", code, err, string(body))
			}

			// Forward live_activity update.
			code, body, err = c.DoJSON(http.MethodPost, "/api/v1/hub/internal/event", hub.NodeEventPayload{
				NodeID:    regResp.NodeID,
				NodeName:  "WorkerNode",
				Type:      "live_activity",
				CascadeID: "cid-fwd-1",
				Details: &proxy.TrajectoryDetails{
					CascadeID: "cid-fwd-1",
					Title:     "Confidential Secret Repo",
					Status:    "CASCADE_RUN_STATUS_RUNNING",
				},
			}, nil, map[string]string{hub.HeaderHubToken: regResp.NodeToken})
			if err != nil || code != http.StatusOK {
				t.Fatalf("internal/event live_activity failed: code=%d err=%v body=%s", code, err, string(body))
			}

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
				t.Fatalf("expected forwarded alert & live activity, got alerts=%d las=%d", len(alerts), len(las))
			}
			if keep {
				if alerts[0].Subtitle != "Fwd-Hub" {
					t.Fatalf("expected Subtitle=Fwd-Hub with KeepLabel=true, got %q", alerts[0].Subtitle)
				}
				if las[0].Attributes == nil || las[0].Attributes.GatewayLabel != "Fwd-Hub" {
					t.Fatalf("expected GatewayLabel=Fwd-Hub with KeepLabel=true, got %+v", las[0].Attributes)
				}
			} else {
				if alerts[0].Subtitle != "" {
					t.Fatalf("expected empty Subtitle with KeepLabel=false, got %q", alerts[0].Subtitle)
				}
				if las[0].Attributes != nil && las[0].Attributes.GatewayLabel != "" {
					t.Fatalf("expected empty GatewayLabel with KeepLabel=false, got %q", las[0].Attributes.GatewayLabel)
				}
			}
			if strings.Contains(alerts[0].Title, "Confidential") || strings.Contains(alerts[0].Body, "Sensitive") {
				t.Fatalf("expected forwarded push redacted, got title=%q body=%q", alerts[0].Title, alerts[0].Body)
			}
			if strings.Contains(las[0].ContentState.ConversationTitle, "Confidential") {
				t.Fatalf("expected forwarded Live Activity redacted, got %+v", las[0].ContentState)
			}
		})
	}
}
