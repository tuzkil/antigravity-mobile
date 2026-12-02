package e2e_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"antigravity-mobile/internal/hub"
	"antigravity-mobile/internal/proxy"
)

// =========================================================================
// Shared Tier 3 Opaque-Box Helpers (prefixed with t3)
// =========================================================================

func t3ValidPNGBase64() string {
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x * 16), G: uint8(y * 16), B: 200, A: 255})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func t3WarmCascadeIndex(t *testing.T, client *Client) map[string]any {
	t.Helper()
	var out struct {
		TrajectorySummaries map[string]any `json:"trajectorySummaries"`
	}
	code, body, err := client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories",
		map[string]any{},
		&out,
	)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GetAllCascadeTrajectories warm failed: code=%d err=%v body=%s", code, err, string(body))
	}
	return out.TrajectorySummaries
}

func t3DoE2EEJSON(t *testing.T, client *Client, method, path string, reqBody any, out any, extraHeaders ...map[string]string) (int, []byte) {
	t.Helper()
	var payload []byte
	headers := map[string]string{}
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			t.Fatalf("t3DoE2EEJSON marshal %s: %v", path, err)
		}
		payload = b
		headers["Content-Type"] = "application/json"
	}
	for _, h := range extraHeaders {
		for k, v := range h {
			headers[k] = v
		}
	}
	code, _, respBody, err := client.DoE2EE(method, path, headers, payload, true, true)
	if err != nil {
		t.Fatalf("DoE2EE %s %s failed: %v", method, path, err)
	}
	if out != nil && len(respBody) > 0 {
		if err := json.Unmarshal(respBody, out); err != nil {
			t.Fatalf("DoE2EE %s %s unmarshal failed: %v body=%s", method, path, err, string(respBody))
		}
	}
	return code, respBody
}

func t3UploadAttachment(t *testing.T, client *Client, filename string, data []byte, contentType string) proxy.Attachment {
	t.Helper()
	if contentType == "" {
		contentType = "text/plain"
	}
	resp, body, err := client.Do(http.MethodPost, "/api/v1/attachments", data, map[string]string{
		"Content-Type": contentType,
		"X-File-Name":  url.PathEscape(filename),
	})
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("upload attachment %q failed: resp=%v err=%v body=%s", filename, resp, err, string(body))
	}
	var att proxy.Attachment
	if err := json.Unmarshal(body, &att); err != nil || att.ID == "" {
		t.Fatalf("decode attachment response failed: err=%v body=%s", err, string(body))
	}
	return att
}

func t3PollCondition(timeout, interval time.Duration, fn func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return true
		}
		time.Sleep(interval)
	}
	return fn()
}

func t3HasSlashCommand(cmds []proxy.SlashCommandOption, name string) (proxy.SlashCommandOption, bool) {
	for _, c := range cmds {
		if c.Name == name {
			return c, true
		}
	}
	return proxy.SlashCommandOption{}, false
}

func t3ExtractSendUserMessage(t *testing.T, req RecordedLSRequest) (string, map[string]any, []map[string]any) {
	t.Helper()
	var bodyMap map[string]any
	if err := json.Unmarshal(req.Body, &bodyMap); err != nil {
		t.Fatalf("unmarshal SendUserCascadeMessage body: %v (%s)", err, string(req.Body))
	}
	cid, _ := bodyMap["cascadeId"].(string)
	rawItems, _ := bodyMap["items"].([]any)
	items := make([]map[string]any, 0, len(rawItems))
	for _, it := range rawItems {
		if m, ok := it.(map[string]any); ok {
			items = append(items, m)
		}
	}
	return cid, bodyMap, items
}

func t3ItemsContainModelFacingText(items []map[string]any, substr string) bool {
	for _, it := range items {
		inner, _ := it["item"].(map[string]any)
		slash, _ := inner["slashCommand"].(map[string]any)
		info, _ := slash["info"].(map[string]any)
		if mft, _ := info["modelFacingText"].(string); strings.Contains(mft, substr) {
			return true
		}
	}
	return false
}

func t3InitGitRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir git repo %s: %v", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Tier3 Repo\n"), 0o644); err != nil {
		t.Fatalf("write README.md: %v", err)
	}
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=E2E Test",
			"GIT_AUTHOR_EMAIL=e2e@example.com",
			"GIT_COMMITTER_NAME=E2E Test",
			"GIT_COMMITTER_EMAIL=e2e@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	runGit("add", "README.md")
	runGit("commit", "-m", "initial commit")
}

// =========================================================================
// Tier 3 Pairwise Combination Tests (18 tests covering F1-F15)
// =========================================================================

// 1. F1 (Tunnel) x F3 (ForceE2EE + SimulateRelay) x F8 (ReadOnly)
func TestTier3_Tunnel_ForceE2EE_ReadOnlyPolicy(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T3-E2EE-RO-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		ForceE2EE:     true,
		SimulateRelay: true,
		HubSecret:     "t3-e2ee-ro",
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	tunEnv := NewNodeEnv(t)
	tunLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: tunEnv.WorkspaceRoot, NodeTag: "t3ro"})
	tunLS.AddCascade("t3-ro-cid-1", "RO Tunnel Chat", "", nil)
	tunLS.SlashCommands = []map[string]any{
		{"info": map[string]any{"name": "ro-tun-skill", "type": "SLASH_COMMAND_TYPE_SKILL"}, "title": "RO Tun Skill"},
	}
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{
		Name:     "Tun-RO-E2EE",
		Env:      tunEnv,
		MockLS:   tunLS,
		ReadOnly: true,
	})

	// Plaintext /gateway/status must be blocked with 426 under ForceE2EE+SimulateRelay,
	// proving the tunnel node succeeded only via isRelayCorePath (/api/v1/hub/{register,tunnel}).
	c := hubStack.NewClient()
	c.ForwardedHeaders["X-Forwarded-For"] = "203.0.113.21"
	resp, body, err := c.Do(http.MethodGet, "/gateway/status", nil, nil)
	if err != nil {
		t.Fatalf("plaintext /gateway/status err: %v", err)
	}
	if resp.StatusCode != http.StatusUpgradeRequired {
		t.Fatalf("expected 426 for plaintext /gateway/status under ForceE2EE+SimulateRelay, got %d (%s)", resp.StatusCode, string(body))
	}

	pairCode, err := hubStack.IssuePairingCode()
	if err != nil {
		t.Fatalf("IssuePairingCode: %v", err)
	}
	if _, err := c.PairEncrypted(pairCode, "T3-Phone", "ios", ""); err != nil {
		t.Fatalf("PairEncrypted: %v", err)
	}

	// Read endpoints succeed over E2EE (bin2 + flate) against ReadOnly tunnel node.
	var trajOut struct {
		TrajectorySummaries map[string]any `json:"trajectorySummaries"`
	}
	code, trajBody := t3DoE2EEJSON(t, c, http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", map[string]any{}, &trajOut)
	if code != http.StatusOK || trajOut.TrajectorySummaries["t3-ro-cid-1"] == nil {
		t.Fatalf("E2EE GetAllCascadeTrajectories failed: code=%d body=%s", code, string(trajBody))
	}

	var scOut proxy.SlashCommandsResponse
	code, scBody := t3DoE2EEJSON(t, c, http.MethodGet, "/gateway/slash-commands?node="+url.QueryEscape(tunNode.NodeID), nil, &scOut)
	if code != http.StatusOK {
		t.Fatalf("E2EE GET /gateway/slash-commands failed: code=%d body=%s", code, string(scBody))
	}
	if _, ok := t3HasSlashCommand(scOut.Commands, "ro-tun-skill"); !ok {
		t.Fatalf("expected ro-tun-skill over E2EE+Tunnel+ReadOnly, got %+v", scOut.Commands)
	}

	code, permBody := t3DoE2EEJSON(t, c, http.MethodGet, "/gateway/cascade/permissions?cascadeId=t3-ro-cid-1", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("E2EE GET /gateway/cascade/permissions failed: code=%d body=%s", code, string(permBody))
	}

	// Write endpoints must be rejected 403 by Hub ReadOnly policy with 0 LS hits.
	tunLS.ResetRequests()
	for _, tc := range []struct {
		path string
		body any
	}{
		{"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage", map[string]any{"cascadeId": "t3-ro-cid-1", "items": []map[string]any{{"text": "blocked"}}}},
		{"/gateway/terminal/create?node=" + url.QueryEscape(tunNode.NodeID), map[string]any{"cwd": tunEnv.WorkspaceRoot}},
		{"/gateway/cascade/permissions", map[string]any{"cascadeId": "t3-ro-cid-1", "mode": "strict"}},
	} {
		wCode, wBody := t3DoE2EEJSON(t, c, http.MethodPost, tc.path, tc.body, nil)
		if wCode != http.StatusForbidden {
			t.Fatalf("expected 403 on ReadOnly tunnel write %s over E2EE, got %d (%s)", tc.path, wCode, string(wBody))
		}
	}
	if len(tunLS.RequestsFor("SendUserCascadeMessage")) != 0 || len(tunLS.RequestsFor("CreateTerminal")) != 0 || len(tunLS.RequestsFor("UpdateConversationAnnotations")) != 0 {
		t.Fatalf("expected 0 LS write calls on ReadOnly tunnel node, got %+v", tunLS.Requests())
	}
}

// 2. F1 (Tunnel) x F6 (EncodeNodePath) x F8 (DenyPaths)
func TestTier3_Tunnel_DenyPaths_EncodeNodePath(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T3-EncDeny-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "t3-enc-deny",
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	envA := NewNodeEnv(t)
	secretDirA := filepath.Join(envA.WorkspaceRoot, "secret")
	openDirA := filepath.Join(envA.WorkspaceRoot, "open")
	_ = os.MkdirAll(secretDirA, 0o755)
	_ = os.MkdirAll(openDirA, 0o755)
	lsA := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envA.WorkspaceRoot, NodeTag: "t3ea"})
	tunA := StartTunnelNode(t, hubStack, NodeStackOptions{
		Name:      "Tun-A",
		Env:       envA,
		MockLS:    lsA,
		DenyPaths: []string{secretDirA},
	})

	envB := NewNodeEnv(t)
	openDirB := filepath.Join(envB.WorkspaceRoot, "open")
	_ = os.MkdirAll(openDirB, 0o755)
	lsB := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envB.WorkspaceRoot, NodeTag: "t3eb"})
	tunB := StartTunnelNode(t, hubStack, NodeStackOptions{
		Name:   "Tun-B",
		Env:    envB,
		MockLS: lsB,
	})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "T3-Enc-Phone", "ios", false)
	lsA.ResetRequests()
	lsB.ResetRequests()

	encDenied := hub.EncodeNodePath(tunA.NodeID, secretDirA)
	if code, body, err := c.DoJSON(http.MethodGet, "/gateway/fs/dirs?path="+url.QueryEscape(encDenied), nil, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 fs/dirs for encoded DenyPaths on Tun-A, got code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := c.DoJSON(http.MethodPost, "/gateway/fs/mkdir", map[string]any{
		"parentPath": encDenied,
		"name":       "sub",
	}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 fs/mkdir for encoded DenyPaths on Tun-A, got code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := c.DoJSON(http.MethodPost, "/gateway/terminal/create", map[string]any{
		"cwd": encDenied,
	}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 terminal/create for encoded DenyPaths on Tun-A, got code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := c.DoJSON(http.MethodPost, "/gateway/cascade/new", map[string]any{
		"workspaceUris": []string{"file://" + filepath.ToSlash(encDenied)},
	}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 cascade/new for encoded DenyPaths on Tun-A, got code=%d err=%v body=%s", code, err, string(body))
	}
	if len(lsA.RequestsFor("CreateTerminal")) != 0 || len(lsA.RequestsFor("StartCascade")) != 0 {
		t.Fatalf("expected 0 LS calls on Tun-A for DenyPaths rejections, got %+v", lsA.Requests())
	}

	// Encoded openDirB routes to Tun-B and strips [<nodeID>] cleanly before Tun-B's LS.
	encAllowedB := hub.EncodeNodePath(tunB.NodeID, openDirB)
	var termOut struct {
		TerminalID string `json:"terminalId"`
	}
	code, body, err := c.DoJSON(http.MethodPost, "/gateway/terminal/create", map[string]any{
		"cwd": encAllowedB,
	}, &termOut)
	if err != nil || code != http.StatusOK || termOut.TerminalID == "" {
		t.Fatalf("expected 200 terminal/create on Tun-B openDir, got code=%d err=%v body=%s", code, err, string(body))
	}
	ctReqs := lsB.RequestsFor("CreateTerminal")
	if len(ctReqs) != 1 {
		t.Fatalf("expected 1 CreateTerminal on Tun-B, got %d", len(ctReqs))
	}
	if strings.Contains(string(ctReqs[0].Body), "["+tunB.NodeID+"]") || !strings.Contains(string(ctReqs[0].Body), filepath.ToSlash(openDirB)) {
		t.Fatalf("expected stripped openDirB in Tun-B CreateTerminal body, got %s", string(ctReqs[0].Body))
	}
	if code, body, err := c.DoJSON(http.MethodGet, "/gateway/fs/dirs?path="+url.QueryEscape(encAllowedB), nil, nil); err != nil || code != http.StatusOK {
		t.Fatalf("expected 200 fs/dirs on Tun-B openDir, got code=%d err=%v body=%s", code, err, string(body))
	}
}

// 3. F1 (Tunnel) x F4 (ws_bridge lang + subprotocol) x F9 (MULTIGRAVITY_ALLOWED_ORIGINS + :443)
func TestTier3_Tunnel_WSBridge_Lang_Subprotocol_AllowedOrigins(t *testing.T) {
	t.Setenv("MULTIGRAVITY_ALLOWED_ORIGINS", "https://hub.example.com:443")

	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T3-WS-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "t3-ws-sec",
	})

	tunEnv := NewNodeEnv(t)
	tunLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: tunEnv.WorkspaceRoot, NodeTag: "t3ws"})
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{
		Name:   "Tun-WS",
		Env:    tunEnv,
		MockLS: tunLS,
	})

	var spyMu sync.Mutex
	var capVoiceHdrs http.Header
	upgrader := websocket.Upgrader{
		CheckOrigin:  func(r *http.Request) bool { return true },
		Subprotocols: []string{"jetski-voice-proto"},
	}
	spySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway/status":
			writeJSONResp(w, http.StatusOK, map[string]any{"status": "connected", "gatewayName": "Tun-WS-Spy"})
		case "/voice/ws":
			spyMu.Lock()
			capVoiceHdrs = r.Header.Clone()
			spyMu.Unlock()
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			for {
				mt, msg, rErr := conn.ReadMessage()
				if rErr != nil {
					return
				}
				if err := conn.WriteMessage(mt, msg); err != nil {
					return
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(spySrv.Close)

	spyEnv := NewNodeEnv(t)
	spyLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: spyEnv.WorkspaceRoot, NodeTag: "t3wsspy"})
	spyStack := StartNodeStack(t, GatewayStackOptions{
		Env:    spyEnv,
		Name:   "Tun-WS-Spy",
		MockLS: spyLS,
		NodeAgentOpts: &hub.NodeAgentOptions{
			DataDir:            spyEnv.DataDir,
			NodeName:           "Tun-WS-Spy",
			HubURL:             hubStack.URL(),
			HubSecret:          "t3-ws-sec",
			UseTunnel:          true,
			InsecureSkipVerify: true,
			DisableDiscovery:   true,
			LocalTarget:        strings.TrimPrefix(spySrv.URL, "http://"),
		},
	})
	spyNodeID := spyStack.NodeAgent.NodeID()
	WaitForNodeOnline(t, hubStack, spyNodeID, true, 8*time.Second)

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "T3-WS-Phone", "ios", false)
	c.OriginHeader = "https://hub.example.com" // implicit :443 matches :443 in MULTIGRAVITY_ALLOWED_ORIGINS
	c.AcceptLanguage = "ja-JP"

	vConn, vResp, err := c.DialWS("/voice/ws?node="+url.QueryEscape(tunNode.NodeID), []string{"jetski-voice-proto"}, nil)
	if err != nil {
		t.Fatalf("DialWS /voice/ws over tunnel failed: %v (resp=%v)", err, vResp)
	}
	if vConn.Subprotocol() != "jetski-voice-proto" {
		_ = vConn.Close()
		t.Fatalf("expected negotiated subprotocol jetski-voice-proto, got %q", vConn.Subprotocol())
	}
	if err := vConn.WriteMessage(websocket.BinaryMessage, []byte("voice-t3-ping")); err != nil {
		_ = vConn.Close()
		t.Fatalf("voice write: %v", err)
	}
	mt, msg, err := vConn.ReadMessage()
	_ = vConn.Close()
	if err != nil || mt != websocket.BinaryMessage || string(msg) != "voice-t3-ping" {
		t.Fatalf("expected binary echo voice-t3-ping, got mt=%d msg=%q err=%v", mt, string(msg), err)
	}

	// Verify ws_bridge forwards Accept-Language: ja-JP and Sec-WebSocket-Protocol over yamux tunnel.
	sConn, sResp, err := c.DialWS("/voice/ws?node="+url.QueryEscape(spyNodeID), []string{"jetski-voice-proto"}, nil)
	if err != nil {
		t.Fatalf("DialWS /voice/ws on spyNode failed: %v (resp=%v)", err, sResp)
	}
	_ = sConn.WriteMessage(websocket.BinaryMessage, []byte("spy-ping"))
	_, sMsg, sErr := sConn.ReadMessage()
	_ = sConn.Close()
	if sErr != nil || string(sMsg) != "spy-ping" {
		t.Fatalf("spy /voice/ws echo failed: msg=%q err=%v", string(sMsg), sErr)
	}
	spyMu.Lock()
	gotHdrs := capVoiceHdrs.Clone()
	spyMu.Unlock()
	if gotHdrs.Get("Accept-Language") != "ja-JP" || gotHdrs.Get("Sec-WebSocket-Protocol") != "jetski-voice-proto" {
		t.Fatalf("expected Accept-Language: ja-JP and Sec-WebSocket-Protocol forwarded over tunnel ws_bridge, got %+v", gotHdrs)
	}

	// Untrusted origin must be rejected 403.
	evilConn, evilResp, evilErr := c.DialWS("/voice/ws?node="+url.QueryEscape(tunNode.NodeID), []string{"jetski-voice-proto"}, map[string]string{
		"Origin": "https://evil.example.com",
	})
	if evilConn != nil {
		_ = evilConn.Close()
	}
	if evilErr == nil || evilResp == nil || evilResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for untrusted origin on tunnel /voice/ws, got err=%v resp=%v", evilErr, evilResp)
	}
	if evilResp != nil {
		_ = evilResp.Body.Close()
	}

	// Cookie-authenticated /connect-websocket with sibling subdomain origin must also be rejected 403.
	if c.Cookie == nil {
		t.Fatalf("expected session cookie set on client after PairViaSessionAndCode")
	}
	cookieClient := c.Clone()
	cookieClient.Token = ""
	cookieClient.OriginHeader = "https://sub.hub.example.com"
	csConn, csResp, csErr := cookieClient.DialWS("/connect-websocket?node="+url.QueryEscape(tunNode.NodeID), nil, nil)
	if csConn != nil {
		_ = csConn.Close()
	}
	if csErr == nil || csResp == nil || csResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for sibling-subdomain cookie WS origin, got err=%v resp=%v", csErr, csResp)
	}
	if csResp != nil {
		_ = csResp.Body.Close()
	}
}

// 4. F1 (Tunnel) x F11 (slashCommands + SLASH_COMMAND_TYPE_SYSTEM) x F12 (contextItems) x F14 (/btw/{start,reply,list})
func TestTier3_Tunnel_Btw_Attachments_ContextItems_SlashCommands(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T3-Btw-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "t3-btw-sec",
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	tunEnv := NewNodeEnv(t)
	tunLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: tunEnv.WorkspaceRoot, NodeTag: "t3btw"})
	tunLS.SlashCommands = []map[string]any{
		{"info": map[string]any{"name": "plan", "type": "SLASH_COMMAND_TYPE_SYSTEM", "modelFacingText": "<PLAN_T3>"}, "title": "Plan"},
		{"info": map[string]any{"name": "code-review", "type": "SLASH_COMMAND_TYPE_SKILL", "modelFacingText": "<REVIEW_T3>"}, "title": "Code Review"},
	}
	tunLS.AddCascade("cid-parent-tun", "Tunnel Parent", "", nil)
	_ = StartTunnelNode(t, hubStack, NodeStackOptions{
		Name:   "Tun-Btw",
		Env:    tunEnv,
		MockLS: tunLS,
	})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "T3-Btw-Phone", "ios", false)
	t3WarmCascadeIndex(t, c)

	att1 := t3UploadAttachment(t, c, "t3-att1.txt", []byte("start att"), "text/plain")
	att2 := t3UploadAttachment(t, c, "t3-att2.txt", []byte("reply att"), "text/plain")
	past := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	_ = os.Chtimes(att1.Path, past, past)
	_ = os.Chtimes(att2.Path, past, past)
	tunLS.ResetRequests()

	var startOut struct {
		CascadeID string `json:"cascadeId"`
	}
	code, body, err := c.DoJSON(http.MethodPost, "/gateway/btw/start", map[string]any{
		"parentCascadeId": "cid-parent-tun",
		"question":        "Check plan and review",
		"attachments":     []map[string]any{{"id": att1.ID}},
		"contextItems": []map[string]any{
			{"type": "file", "path": "/repo/a.go"},
			{"type": "dir", "path": "/repo/pkg"},
		},
		"slashCommands": []string{"btw", "plan", "code-review"},
	}, &startOut)
	if err != nil || code != http.StatusOK || startOut.CascadeID == "" {
		t.Fatalf("POST /gateway/btw/start failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if st1, err := os.Stat(att1.Path); err != nil || !st1.ModTime().After(past.Add(30*time.Minute)) {
		t.Fatalf("expected att1 replicated over tunnel (ModTime %v -> %v, err=%v)", past, st1.ModTime(), err)
	}
	msgReqs := tunLS.RequestsFor("SendUserCascadeMessage")
	if len(msgReqs) != 1 {
		t.Fatalf("expected 1 SendUserCascadeMessage on tunnel LS after btw/start, got %d", len(msgReqs))
	}
	_, msgMap, items := t3ExtractSendUserMessage(t, msgReqs[0])
	if _, hasAtt := msgMap["attachments"]; hasAtt {
		t.Fatalf("expected raw attachments stripped before LS: %s", string(msgReqs[0].Body))
	}
	if _, hasCtx := msgMap["contextItems"]; hasCtx {
		t.Fatalf("expected raw contextItems stripped before LS: %s", string(msgReqs[0].Body))
	}
	if !t3ItemsContainModelFacingText(items, "<PLAN_T3>") || !t3ItemsContainModelFacingText(items, "<REVIEW_T3>") {
		t.Fatalf("expected expanded plan & code-review modelFacingText in items: %+v", items)
	}
	rawStart := string(msgReqs[0].Body)
	for _, must := range []string{"t3-att1.txt", "file:///repo/a.go", "file:///repo/pkg"} {
		if !strings.Contains(rawStart, must) {
			t.Fatalf("expected %q in btw/start LS payload: %s", must, rawStart)
		}
	}
	if strings.Contains(rawStart, `"name":"btw"`) {
		t.Fatalf("did not expect synthetic btw forwarded to LS: %s", rawStart)
	}

	// /gateway/btw/reply on returned sideID
	tunLS.ResetRequests()
	code, body, err = c.DoJSON(http.MethodPost, "/gateway/btw/reply", map[string]any{
		"cascadeId":     startOut.CascadeID,
		"message":       "Follow-up over tunnel",
		"attachments":   []map[string]any{{"id": att2.ID}},
		"contextItems":  []map[string]any{{"type": "file", "path": "/repo/b.go"}},
		"slashCommands": []string{"plan"},
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/btw/reply failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if st2, err := os.Stat(att2.Path); err != nil || !st2.ModTime().After(past.Add(30*time.Minute)) {
		t.Fatalf("expected att2 replicated over tunnel on btw/reply (ModTime %v -> %v, err=%v)", past, st2.ModTime(), err)
	}
	replyReqs := tunLS.RequestsFor("SendUserCascadeMessage")
	if len(replyReqs) != 1 {
		t.Fatalf("expected 1 SendUserCascadeMessage on btw/reply, got %d", len(replyReqs))
	}
	_, _, replyItems := t3ExtractSendUserMessage(t, replyReqs[0])
	if !t3ItemsContainModelFacingText(replyItems, "<PLAN_T3>") {
		t.Fatalf("expected expanded <PLAN_T3> in btw/reply items: %+v", replyItems)
	}
	if !strings.Contains(string(replyReqs[0].Body), "t3-att2.txt") || !strings.Contains(string(replyReqs[0].Body), "file:///repo/b.go") {
		t.Fatalf("expected att2 and contextItem in btw/reply LS payload: %s", string(replyReqs[0].Body))
	}

	// /gateway/btw/list
	var listResp struct {
		Items []struct {
			CascadeID string `json:"cascadeId"`
		} `json:"items"`
	}
	code, body, err = c.DoJSON(http.MethodGet, "/gateway/btw/list?cascadeId=cid-parent-tun", nil, &listResp)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET /gateway/btw/list failed: code=%d err=%v body=%s", code, err, string(body))
	}
	var foundSide bool
	for _, it := range listResp.Items {
		if it.CascadeID == startOut.CascadeID {
			foundSide = true
			break
		}
	}
	if !foundSide {
		t.Fatalf("expected sideID %q in /gateway/btw/list, got %+v", startOut.CascadeID, listResp.Items)
	}
}

// 5. F1 (Tunnel) x F8 (ReadOnly) x F15 (/gateway/slash-commands focus + aggregation)
func TestTier3_Tunnel_SlashCommands_DeviceFocus_ReadOnly(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T3-Focus-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "t3-focus-sec",
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	lsA := NewMockLanguageServer(t, MockLSOptions{NodeTag: "t3fa"})
	lsA.SlashCommands = []map[string]any{
		{"info": map[string]any{"name": "lan-skill", "type": "SLASH_COMMAND_TYPE_SKILL"}, "title": "LAN Skill"},
	}
	lsA.AddCascade("cid-lan-a", "LAN Chat", "", nil)
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "LAN-A", MockLS: lsA})

	lsB := NewMockLanguageServer(t, MockLSOptions{NodeTag: "t3fb"})
	lsB.SlashCommands = []map[string]any{
		{"info": map[string]any{"name": "tun-skill", "type": "SLASH_COMMAND_TYPE_SKILL"}, "title": "Tun Skill"},
	}
	lsB.AddCascade("cid-tun-b", "Tun Chat", "", nil)
	_ = StartTunnelNode(t, hubStack, NodeStackOptions{Name: "Tun-B", MockLS: lsB, ReadOnly: true})

	dev1 := hubStack.NewClient()
	dev1.PairViaSessionAndCode(t, hubEnv.AdminToken, "T3-Dev-1", "ios", false)
	dev1.ForwardedHeaders["X-Forwarded-For"] = "198.51.100.31"

	dev2 := hubStack.NewClient()
	dev2.PairViaSessionAndCode(t, hubEnv.AdminToken, "T3-Dev-2", "android", false)
	dev2.ForwardedHeaders["X-Forwarded-For"] = "198.51.100.32"

	t3WarmCascadeIndex(t, dev1)

	// dev1 reads cid-tun-b -> focuses Tun-B (ReadOnly).
	if code, body, err := dev1.DoJSON(http.MethodGet, "/gateway/cascade/messages?cascadeId=cid-tun-b", nil, nil); err != nil || code != http.StatusOK {
		t.Fatalf("dev1 focus Tun-B failed: code=%d err=%v body=%s", code, err, string(body))
	}

	var dev1Sc proxy.SlashCommandsResponse
	code, body, err := dev1.DoJSON(http.MethodPost, "/gateway/slash-commands", map[string]any{}, &dev1Sc)
	if err != nil || code != http.StatusOK {
		t.Fatalf("dev1 POST /gateway/slash-commands on ReadOnly Tun-B failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if _, ok := t3HasSlashCommand(dev1Sc.Commands, "tun-skill"); !ok {
		t.Fatalf("expected tun-skill for dev1 focused on Tun-B, got %+v", dev1Sc.Commands)
	}
	if _, ok := t3HasSlashCommand(dev1Sc.Commands, "lan-skill"); ok {
		t.Fatalf("did not expect lan-skill while dev1 focused on Tun-B")
	}
	if wf, ok := t3HasSlashCommand(dev1Sc.Commands, "workflow"); !ok || wf.Kind != "system" {
		t.Fatalf("expected synthetic workflow with kind=system, got %+v", wf)
	}
	if btw, ok := t3HasSlashCommand(dev1Sc.Commands, "btw"); !ok || btw.Kind != "system" {
		t.Fatalf("expected synthetic btw with kind=system, got %+v", btw)
	}

	// dev2 (unfocused) aggregates labeled skills from LAN-A and Tun-B.
	var dev2Sc proxy.SlashCommandsResponse
	code, body, err = dev2.DoJSON(http.MethodGet, "/gateway/slash-commands?refresh=1", nil, &dev2Sc)
	if err != nil || code != http.StatusOK {
		t.Fatalf("dev2 GET /gateway/slash-commands?refresh=1 failed: code=%d err=%v body=%s", code, err, string(body))
	}
	sA, okA := t3HasSlashCommand(dev2Sc.Commands, "lan-skill")
	sB, okB := t3HasSlashCommand(dev2Sc.Commands, "tun-skill")
	if !okA || !okB {
		t.Fatalf("expected both lan-skill and tun-skill for unfocused dev2, got %+v", dev2Sc.Commands)
	}
	if !strings.Contains(sA.Title+sA.Description, "LAN-A") || !strings.Contains(sB.Title+sB.Description, "Tun-B") {
		t.Fatalf("expected [LAN-A] and [Tun-B] node labels, got sA=%+v sB=%+v", sA, sB)
	}

	// dev1 switches focus to LAN-A.
	if code, body, err := dev1.DoJSON(http.MethodGet, "/gateway/cascade/messages?cascadeId=cid-lan-a", nil, nil); err != nil || code != http.StatusOK {
		t.Fatalf("dev1 focus LAN-A failed: code=%d err=%v body=%s", code, err, string(body))
	}
	var dev1Sc2 proxy.SlashCommandsResponse
	if code, body, err := dev1.DoJSON(http.MethodGet, "/gateway/slash-commands", nil, &dev1Sc2); err != nil || code != http.StatusOK {
		t.Fatalf("dev1 GET /gateway/slash-commands after focus shift failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if _, ok := t3HasSlashCommand(dev1Sc2.Commands, "lan-skill"); !ok {
		t.Fatalf("expected lan-skill after focus shift to LAN-A, got %+v", dev1Sc2.Commands)
	}
	if _, ok := t3HasSlashCommand(dev1Sc2.Commands, "tun-skill"); ok {
		t.Fatalf("did not expect tun-skill after focus shift to LAN-A")
	}
}

// 6. F1 (Tunnel reconnect) x F5 (Offline [Node·离线] + hub_routes.json reload) x F7 (Terminal route persistence)
func TestTier3_OfflineSnapshot_HubRoutesReload_TunnelReconnect(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T3-OffRec-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "t3-offrec",
		ProbeTimeout:  350 * time.Millisecond,
		ListTimeout:   700 * time.Millisecond,
	})

	tunEnv := NewNodeEnv(t)
	tunLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: tunEnv.WorkspaceRoot, NodeTag: "tunrec"})
	tunLS.AddCascade("cid-tun-snap", "Tunnel Snapshot Chat", "", map[string]any{"workspaceName": "TunRepo"})
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{
		Name:   "Tun-Rec",
		Env:    tunEnv,
		MockLS: tunLS,
	})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "T3-OffRec-Phone", "ios", false)

	// Warm cascade and terminal routes.
	t3WarmCascadeIndex(t, c)
	var termResp struct {
		Terminals []map[string]any `json:"terminals"`
	}
	if code, body, err := c.DoJSON(http.MethodGet, "/gateway/terminals", nil, &termResp); err != nil || code != http.StatusOK || len(termResp.Terminals) == 0 {
		t.Fatalf("GET /gateway/terminals warm failed: code=%d err=%v body=%s", code, err, string(body))
	}

	// Stop tunnel node (keep tunLS alive for later reconnect).
	tunNode.Stack.Stop()

	var offOut struct {
		TrajectorySummaries map[string]map[string]any `json:"trajectorySummaries"`
	}
	code, body, err := c.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", map[string]any{}, &offOut)
	if err != nil || code != http.StatusOK {
		t.Fatalf("offline GetAllCascadeTrajectories failed: code=%d err=%v body=%s", code, err, string(body))
	}
	snap := offOut.TrajectorySummaries["cid-tun-snap"]
	if snap == nil || snap["hubOffline"] != true || !strings.Contains(fmt.Sprint(snap["workspaceName"]), "[Tun-Rec·离线]") {
		t.Fatalf("expected [Tun-Rec·离线] snapshot with hubOffline=true, got %+v", snap)
	}

	// Restart Hub on the same Env/DataDir -> reloads hub_routes.json.
	restarted := RestartHubStack(t, hubStack, GatewayStackOptions{
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "t3-offrec",
		ProbeTimeout:  350 * time.Millisecond,
		ListTimeout:   700 * time.Millisecond,
	})
	routesBytes, err := os.ReadFile(filepath.Join(hubEnv.DataDir, "hub_routes.json"))
	if err != nil || !strings.Contains(string(routesBytes), "cid-tun-snap") || !strings.Contains(string(routesBytes), "term-tunrec-1") {
		t.Fatalf("expected persisted cid-tun-snap & term-tunrec-1 in hub_routes.json, err=%v body=%s", err, string(routesBytes))
	}

	// Reconnect tunnel node with same NodeEnv (same NodeID & NodeToken).
	reconn := StartTunnelNode(t, restarted, NodeStackOptions{
		Name:   "Tun-Rec",
		Env:    tunEnv,
		MockLS: tunLS,
	})
	if reconn.NodeID != tunNode.NodeID {
		t.Fatalf("expected preserved NodeID %q on reconnect, got %q", tunNode.NodeID, reconn.NodeID)
	}

	rc := restarted.NewClient()
	rc.Token = c.Token
	rc.DeviceID = c.DeviceID

	var onlineOut struct {
		TrajectorySummaries map[string]map[string]any `json:"trajectorySummaries"`
	}
	code, body, err = rc.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", map[string]any{}, &onlineOut)
	if err != nil || code != http.StatusOK {
		t.Fatalf("post-reconnect GetAllCascadeTrajectories failed: code=%d err=%v body=%s", code, err, string(body))
	}
	liveSnap := onlineOut.TrajectorySummaries["cid-tun-snap"]
	if liveSnap == nil || liveSnap["hubOffline"] == true || strings.Contains(fmt.Sprint(liveSnap["workspaceName"]), "·离线") {
		t.Fatalf("expected offline marker cleared after tunnel reconnect, got %+v", liveSnap)
	}

	tunLS.ResetRequests()
	if code, body, err := rc.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage", map[string]any{
		"cascadeId": "cid-tun-snap",
		"items":     []map[string]any{{"text": "routed via reloaded hub_routes.json"}},
	}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("SendUserCascadeMessage after restart failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := rc.DoJSON(http.MethodPost, "/gateway/terminal/input", map[string]any{
		"terminalId": "term-tunrec-1",
		"input":      "uname -a\n",
	}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/terminal/input after restart failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if len(tunLS.RequestsFor("SendUserCascadeMessage")) != 1 || len(tunLS.RequestsFor("SendTerminalInput")) != 1 {
		t.Fatalf("expected SendUserCascadeMessage and SendTerminalInput on reconnected tunnel LS, got %+v", tunLS.Requests())
	}
}

// 7. F1 (Tunnel) x F8 (-readonly-default/-write-default + ReadOnly) x F10 (v1.3.0+ routes)
func TestTier3_V130Routes_ReadOnlyDefault_Tunnel(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	roEnv := NewNodeEnv(t)
	rwEnv := NewNodeEnv(t)

	roCreds, err := hub.LoadOrCreateNodeCredentials(roEnv.DataDir, "Tun-V130-RO")
	if err != nil {
		t.Fatalf("LoadOrCreateNodeCredentials ro: %v", err)
	}
	rwCreds, err := hub.LoadOrCreateNodeCredentials(rwEnv.DataDir, "Tun-V130-RW")
	if err != nil {
		t.Fatalf("LoadOrCreateNodeCredentials rw: %v", err)
	}

	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:             hubEnv,
		Name:            "T3-V130-Hub",
		Headless:        true,
		UseTLS:          true,
		TunnelEnabled:   true,
		HubSecret:       "t3-v130",
		ReadOnlyDefault: roCreds.NodeID,
		WriteDefault:    rwCreds.NodeID,
		ProbeTimeout:    500 * time.Millisecond,
		ListTimeout:     1000 * time.Millisecond,
	})

	roLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: roEnv.WorkspaceRoot, NodeTag: "v130ro"})
	roLS.UserEmail = "ro@v130.test"
	roLS.AddCascade("cid-ro-v130", "RO Cascade", "", nil)
	roLS.SetHandler("GetModelResponse", func(w http.ResponseWriter, r *http.Request) {
		writeJSONResp(w, http.StatusOK, map[string]any{"response": `[{"i":0,"t":"RO翻译"}]`})
	})
	_ = StartTunnelNode(t, hubStack, NodeStackOptions{Name: "Tun-V130-RO", Env: roEnv, MockLS: roLS, ReadOnly: true})

	rwLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: rwEnv.WorkspaceRoot, NodeTag: "v130rw"})
	rwLS.UserEmail = "rw@v130.test"
	rwLS.UpdateStatus["currentVersion"] = "2.99.0"
	_ = StartTunnelNode(t, hubStack, NodeStackOptions{Name: "Tun-V130-RW", Env: rwEnv, MockLS: rwLS})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "T3-V130-Phone", "ios", false)
	t3WarmCascadeIndex(t, c)

	roLS.ResetRequests()
	rwLS.ResetRequests()

	// Unscoped read v1.3.0+ routes -> Tun-RO (ReadOnlyDefault).
	if code, body, err := c.DoJSON(http.MethodPost, "/gateway/ai-assist/translate", map[string]any{
		"targetLang": "zh-Hans",
		"items":      []map[string]any{{"id": "1", "kind": "thought", "text": "hello"}},
	}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("unscoped POST /gateway/ai-assist/translate failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := c.DoJSON(http.MethodGet, "/gateway/workflow-templates", nil, nil); err != nil || code != http.StatusOK {
		t.Fatalf("unscoped GET /gateway/workflow-templates failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := c.DoJSON(http.MethodGet, "/gateway/launchpad-shortcuts", nil, nil); err != nil || code != http.StatusOK {
		t.Fatalf("unscoped GET /gateway/launchpad-shortcuts failed: code=%d err=%v body=%s", code, err, string(body))
	}
	var mpRO proxy.ModelPreferencesResponse
	if code, body, err := c.DoJSON(http.MethodGet, "/gateway/model-preferences?refresh=1", nil, &mpRO); err != nil || code != http.StatusOK || mpRO.Account != "ro@v130.test" {
		t.Fatalf("expected GET /gateway/model-preferences routed to Tun-RO, got code=%d err=%v account=%q body=%s", code, err, mpRO.Account, string(body))
	}
	var updRO struct {
		CurrentVersion string `json:"currentVersion"`
	}
	if code, body, err := c.DoJSON(http.MethodGet, "/gateway/desktop/update", nil, &updRO); err != nil || code != http.StatusOK || updRO.CurrentVersion != "2.37.0" {
		t.Fatalf("expected GET /gateway/desktop/update routed to Tun-RO (2.37.0), got code=%d err=%v body=%s", code, err, string(body))
	}
	if len(rwLS.RequestsFor("GetUserStatus")) != 0 || len(rwLS.RequestsFor("GetUpdateStatus")) != 0 {
		t.Fatalf("expected unscoped read v1.3.0+ routes not to hit Tun-RW, got %+v", rwLS.Requests())
	}

	// Unscoped write v1.3.0+ routes -> Tun-RW (WriteDefault).
	roLS.ResetRequests()
	rwLS.ResetRequests()
	if code, body, err := c.DoJSON(http.MethodPost, "/gateway/workflow-templates", map[string]any{
		"templates": []map[string]any{{"id": "t3_wf", "title": "T3", "templatePrompt": "/workflow t3"}},
	}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("unscoped POST /gateway/workflow-templates failed: code=%d err=%v body=%s", code, err, string(body))
	}
	var mpRW proxy.ModelPreferencesResponse
	if code, body, err := c.DoJSON(http.MethodPost, "/gateway/model-preferences", map[string]any{
		"favoriteModel1": "MODEL_PLACEHOLDER_M318",
	}, &mpRW); err != nil || code != http.StatusOK || mpRW.Account != "rw@v130.test" {
		t.Fatalf("expected unscoped POST /gateway/model-preferences routed to Tun-RW (rw@v130.test), got code=%d err=%v account=%q body=%s", code, err, mpRW.Account, string(body))
	}
	if code, body, err := c.DoJSON(http.MethodPost, "/gateway/desktop/update/apply", map[string]any{
		"confirm": true,
	}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("unscoped POST /gateway/desktop/update/apply failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if len(rwLS.RequestsFor("ApplyUpdate")) != 1 || len(roLS.RequestsFor("ApplyUpdate")) != 0 {
		t.Fatalf("expected ApplyUpdate routed to Tun-RW only, got RW=%d RO=%d", len(rwLS.RequestsFor("ApplyUpdate")), len(roLS.RequestsFor("ApplyUpdate")))
	}

	// Scoped permissions on ReadOnly Tun-RO: GET 200, POST 403.
	if code, body, err := c.DoJSON(http.MethodGet, "/gateway/cascade/permissions?cascadeId=cid-ro-v130", nil, nil); err != nil || code != http.StatusOK {
		t.Fatalf("GET /gateway/cascade/permissions on Tun-RO failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := c.DoJSON(http.MethodPost, "/gateway/cascade/permissions", map[string]any{
		"cascadeId": "cid-ro-v130",
		"mode":      "strict",
	}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 POST /gateway/cascade/permissions on ReadOnly Tun-RO, got code=%d err=%v body=%s", code, err, string(body))
	}
}

// 8. F1 (TransportTunnel) x F10 (Hot 6-char pairing + PassiveStandalone)
func TestTier3_HotPair_PassiveStandalone_TunnelCoexistence(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:            hubEnv,
		Name:           "T3-HotPair-Hub",
		Headless:       true,
		UseTLS:         true,
		TunnelEnabled:  true,
		ListenLoopback: true,
		HubSecret:      "t3-hp-sec",
		ProbeTimeout:   500 * time.Millisecond,
		ListTimeout:    1000 * time.Millisecond,
	})

	tunEnv := NewNodeEnv(t)
	tunLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: tunEnv.WorkspaceRoot, NodeTag: "hptun"})
	tunLS.AddCascade("cid-hp-tun", "Tunnel Chat", "", nil)
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "HP-Tun", Env: tunEnv, MockLS: tunLS})

	var mu sync.Mutex
	var pairCode string
	stdEnv := NewNodeEnv(t)
	stdLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: stdEnv.WorkspaceRoot, NodeTag: "hpstd"})
	stdLS.AddCascade("cid-hp-std", "Standalone Chat", "", nil)
	standalone := StartStandaloneNode(t, NodeStackOptions{
		Name:              "HP-Standalone",
		Env:               stdEnv,
		MockLS:            stdLS,
		PassiveStandalone: true,
		OnPairPrompt: func(_, _, code string) {
			mu.Lock()
			pairCode = code
			mu.Unlock()
		},
	})
	if standalone.Stack.NodeAgent.IsTunnelEnabled() {
		t.Fatalf("expected PassiveStandalone IsTunnelEnabled() == false")
	}

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "T3-HP-Admin", "ios", false)

	var startResp hub.HubPairStartResult
	code, body, err := c.DoJSON(http.MethodPost, "/gateway/hub/pair/start", map[string]any{
		"target": standalone.Stack.URL(),
	}, &startResp)
	if err != nil || code != http.StatusOK || startResp.ChallengeID == "" {
		t.Fatalf("POST /gateway/hub/pair/start failed: code=%d err=%v body=%s", code, err, string(body))
	}
	mu.Lock()
	captured := pairCode
	mu.Unlock()
	if len(captured) != 6 {
		t.Fatalf("expected 6-char pairCode, got %q", captured)
	}

	var confirmResp struct {
		Status string         `json:"status"`
		Node   hub.NodeConfig `json:"node"`
	}
	code, body, err = c.DoJSON(http.MethodPost, "/gateway/hub/pair/confirm", map[string]any{
		"target":       standalone.Stack.URL(),
		"challenge_id": startResp.ChallengeID,
		"code":         captured,
		"name":         "HP-Joined",
	}, &confirmResp)
	if err != nil || code != http.StatusOK || confirmResp.Status != "ok" {
		t.Fatalf("POST /gateway/hub/pair/confirm failed: code=%d err=%v body=%s", code, err, string(body))
	}

	WaitForNodeOnline(t, hubStack, standalone.NodeID, false, 6*time.Second)
	WaitForNodeOnline(t, hubStack, tunNode.NodeID, true, 6*time.Second)

	summaries := t3WarmCascadeIndex(t, c)
	if summaries["cid-hp-tun"] == nil || summaries["cid-hp-std"] == nil {
		t.Fatalf("expected both tunnel and hot-paired standalone trajectories aggregated, got %+v", summaries)
	}

	tunLS.ResetRequests()
	stdLS.ResetRequests()
	if code, body, err := c.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage", map[string]any{
		"cascadeId": "cid-hp-tun", "items": []map[string]any{{"text": "to tun"}},
	}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("SendUserCascadeMessage to tun failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := c.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage", map[string]any{
		"cascadeId": "cid-hp-std", "items": []map[string]any{{"text": "to std"}},
	}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("SendUserCascadeMessage to std failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if len(tunLS.RequestsFor("SendUserCascadeMessage")) != 1 || len(stdLS.RequestsFor("SendUserCascadeMessage")) != 1 {
		t.Fatalf("expected 1 message each on tunLS and stdLS")
	}

	// Reject /gateway/hub/pair/start targeting tunnel.mgy.local with 400.
	for _, badTarget := range []string{"http://" + tunNode.NodeID + ".tunnel.mgy.local", "https://" + tunNode.NodeID + ".tunnel.mgy.local"} {
		if code, body, err := c.DoJSON(http.MethodPost, "/gateway/hub/pair/start", map[string]any{
			"target": badTarget,
		}, nil); err != nil || code != http.StatusBadRequest {
			t.Fatalf("expected 400 pairing tunnel ref %q, got code=%d err=%v body=%s", badTarget, code, err, string(body))
		}
	}
}

// 9. F3 (ForceE2EE + SimulateRelay) x F7 (Layer-2 routes: fs, terminals, sidecar-ui)
func TestTier3_ForceE2EE_SimulateRelay_Layer2Routes(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T3-L2E2EE-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		ForceE2EE:     true,
		SimulateRelay: true,
		HubSecret:     "t3-l2-e2ee",
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	nodeEnv := NewNodeEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "l2e"})
	node := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "Node-L2", Env: nodeEnv, MockLS: ls})

	c := hubStack.NewClient()
	c.ForwardedHeaders["X-Forwarded-For"] = "203.0.113.45"

	for _, p := range []string{"/gateway/terminals", "/gateway/fs/dirs?node=" + url.QueryEscape(node.NodeID)} {
		resp, body, err := c.Do(http.MethodGet, p, nil, nil)
		if err != nil {
			t.Fatalf("plaintext %s err: %v", p, err)
		}
		if resp.StatusCode != http.StatusUpgradeRequired {
			t.Fatalf("expected 426 plaintext %s, got %d (%s)", p, resp.StatusCode, string(body))
		}
	}

	pairCode, err := hubStack.IssuePairingCode()
	if err != nil {
		t.Fatalf("IssuePairingCode: %v", err)
	}
	if _, err := c.PairEncrypted(pairCode, "T3-L2-Phone", "ios", ""); err != nil {
		t.Fatalf("PairEncrypted: %v", err)
	}

	// fs/dirs & fs/mkdir over E2EE
	code, dirsBody := t3DoE2EEJSON(t, c, http.MethodGet, "/gateway/fs/dirs?node="+url.QueryEscape(node.NodeID)+"&path="+url.QueryEscape(nodeEnv.WorkspaceRoot), nil, nil)
	if code != http.StatusOK {
		t.Fatalf("E2EE GET /gateway/fs/dirs failed: code=%d body=%s", code, string(dirsBody))
	}
	code, mkdirBody := t3DoE2EEJSON(t, c, http.MethodPost, "/gateway/fs/mkdir", map[string]any{
		"nodeId":     node.NodeID,
		"parentPath": nodeEnv.WorkspaceRoot,
		"name":       "e2e-l2-dir",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("E2EE POST /gateway/fs/mkdir failed: code=%d body=%s", code, string(mkdirBody))
	}
	if st, err := os.Stat(filepath.Join(nodeEnv.WorkspaceRoot, "e2e-l2-dir")); err != nil || !st.IsDir() {
		t.Fatalf("expected e2e-l2-dir created on disk, err=%v", err)
	}

	// terminal/create & terminals over E2EE
	var termCreate struct {
		TerminalID string `json:"terminalId"`
	}
	code, tcBody := t3DoE2EEJSON(t, c, http.MethodPost, "/gateway/terminal/create?node="+url.QueryEscape(node.NodeID), map[string]any{
		"cwd": nodeEnv.WorkspaceRoot,
	}, &termCreate)
	if code != http.StatusOK || termCreate.TerminalID == "" {
		t.Fatalf("E2EE POST /gateway/terminal/create failed: code=%d body=%s", code, string(tcBody))
	}
	var termList struct {
		Terminals []map[string]any `json:"terminals"`
	}
	code, tlBody := t3DoE2EEJSON(t, c, http.MethodGet, "/gateway/terminals", nil, &termList)
	if code != http.StatusOK || len(termList.Terminals) == 0 || !strings.HasPrefix(fmt.Sprint(termList.Terminals[0]["title"]), "[Node-L2] ") {
		t.Fatalf("E2EE GET /gateway/terminals failed: code=%d body=%s", code, string(tlBody))
	}

	// sidecar-ui over E2EE returns 200 + Set-Cookie mgy_sidecar_node=<id>
	code, hdrs, scBody, err := c.DoE2EE(http.MethodGet, "/gateway/sidecar-ui/schedule-l2e-1/?node="+url.QueryEscape(node.NodeID), nil, nil, true, true)
	if err != nil || code != http.StatusOK || !strings.Contains(string(scBody), `"path":"/"`) {
		t.Fatalf("E2EE GET /gateway/sidecar-ui failed: code=%d err=%v body=%s", code, err, string(scBody))
	}
	var gotSticky bool
	for _, sc := range hdrs.Values("Set-Cookie") {
		if strings.Contains(sc, "mgy_sidecar_node="+node.NodeID) {
			gotSticky = true
		}
	}
	if !gotSticky {
		t.Fatalf("expected Set-Cookie mgy_sidecar_node=%s in E2EE headers, got %+v", node.NodeID, hdrs)
	}
}

// 10. F1 (Tunnel) x F8 (DenyPaths) x F13 (cascadeId fail-closed + >1.7s probe)
func TestTier3_Tunnel_HiddenSubagent_Above1700ms_FailClosed_DenyPaths(t *testing.T) {
	// Proxy-free static peer for LAN-Decoy so proxy.trajFlights never coalesces across in-process nodes.
	var decoySendHits atomic.Int32
	decoySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway/status":
			writeJSONResp(w, http.StatusOK, map[string]any{"status": "connected", "gatewayName": "LAN-Decoy"})
		case "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories":
			writeJSONResp(w, http.StatusOK, map[string]any{"trajectorySummaries": map[string]any{}})
		case "/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage":
			decoySendHits.Add(1)
			writeJSONResp(w, http.StatusOK, map[string]any{})
		default:
			writeJSONResp(w, http.StatusNotFound, map[string]any{"code": "not_found"})
		}
	}))
	t.Cleanup(decoySrv.Close)

	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T3-SubProbe-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "t3-subprobe",
		StaticNodes:   []string{"lan-decoy=" + decoySrv.URL},
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   900 * time.Millisecond,
	})
	WaitForNodeOnline(t, hubStack, "lan-decoy", false, 6*time.Second)

	tunEnv := NewNodeEnv(t)
	openDir := filepath.Join(tunEnv.WorkspaceRoot, "open")
	secretDir := filepath.Join(tunEnv.WorkspaceRoot, "secret")
	_ = os.MkdirAll(openDir, 0o755)
	_ = os.MkdirAll(secretDir, 0o755)

	tunLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: tunEnv.WorkspaceRoot, NodeTag: "t3sub"})
	tunLS.AddCascade("cid-parent-sub", "Parent Sub", openDir, nil)
	tunLS.AddHiddenSubagent("sub-tun-hidden", "cid-parent-sub", "Hidden Slow Tun", openDir)
	tunLS.AddSubagent("sub-tun-vis", "cid-parent-sub", "Visible Tun", openDir)
	tunLS.SetDelay("GetCascadeTrajectory", 1900*time.Millisecond)
	_ = StartTunnelNode(t, hubStack, NodeStackOptions{
		Name:      "Tun-Sub",
		Env:       tunEnv,
		MockLS:    tunLS,
		DenyPaths: []string{secretDir},
	})
	t.Cleanup(func() { tunLS.SetDelay("GetCascadeTrajectory", 0) })

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "T3-Sub-Phone", "ios", false)
	t3WarmCascadeIndex(t, c)

	// (a) Unknown cid-missing fails closed with 404 (0 SendUserCascadeMessage hits on LAN-Decoy or Tun-Sub).
	decoySendHits.Store(0)
	tunLS.ResetRequests()
	if code, body, err := c.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage", map[string]any{
		"cascadeId": "cid-missing",
		"items":     []map[string]any{{"text": "never"}},
	}, nil); err != nil || (code != http.StatusNotFound && code != http.StatusServiceUnavailable) {
		t.Fatalf("expected 404/503 fail-closed for cid-missing, got code=%d err=%v body=%s", code, err, string(body))
	}
	if decoySendHits.Load() != 0 || len(tunLS.RequestsFor("SendUserCascadeMessage")) != 0 {
		t.Fatalf("expected 0 SendUserCascadeMessage calls on unknown cid-missing (decoy=%d tun=%d)", decoySendHits.Load(), len(tunLS.RequestsFor("SendUserCascadeMessage")))
	}

	// (b) Hidden subagent discovered over >1.7s tunnel latency via GET /gateway/cascade/messages.
	if code, body, err := c.DoJSON(http.MethodGet, "/gateway/cascade/messages?cascadeId=sub-tun-hidden", nil, nil); err != nil || code != http.StatusOK {
		t.Fatalf("expected 200 GET /gateway/cascade/messages for hidden tunnel subagent >1.7s, got code=%d err=%v body=%s", code, err, string(body))
	}
	tunLS.SetDelay("GetCascadeTrajectory", 0)

	// (c) SendUserCascadeMessage on sub-tun-hidden with filePath inside secretDir -> 403 DenyPaths.
	tunLS.ResetRequests()
	if code, body, err := c.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage", map[string]any{
		"cascadeId": "sub-tun-hidden",
		"filePath":  filepath.Join(secretDir, "key.pem"),
		"items":     []map[string]any{{"text": "read secret"}},
	}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 DenyPaths on sub-tun-hidden, got code=%d err=%v body=%s", code, err, string(body))
	}
	if len(tunLS.RequestsFor("SendUserCascadeMessage")) != 0 {
		t.Fatalf("expected 0 SendUserCascadeMessage calls on DenyPaths block")
	}

	// (d) POST /gateway/subagent/stop on sub-tun-vis -> 200.
	var stopResp struct {
		Success bool     `json:"success"`
		Stopped []string `json:"stopped"`
	}
	code, body, err := c.DoJSON(http.MethodPost, "/gateway/subagent/stop", map[string]any{
		"conversationId": "sub-tun-vis",
	}, &stopResp)
	if err != nil || code != http.StatusOK || !stopResp.Success || len(stopResp.Stopped) != 1 || stopResp.Stopped[0] != "sub-tun-vis" {
		t.Fatalf("POST /gateway/subagent/stop failed: code=%d err=%v body=%s", code, err, string(body))
	}
}

// 11. F8 (ReadOnlyDefault + WriteDefault) x F9 (MGY_PUSH_REDACT_KEEP_LABEL=1 + Notifier)
func TestTier3_PushRedactKeepLabel_DefaultSplit_LocalNotifier(t *testing.T) {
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
			roEnv := NewNodeEnv(t)
			rwEnv := NewNodeEnv(t)
			roCreds, err := hub.LoadOrCreateNodeCredentials(roEnv.DataDir, "PR-Node-RO")
			if err != nil {
				t.Fatalf("LoadOrCreateNodeCredentials ro: %v", err)
			}
			rwCreds, err := hub.LoadOrCreateNodeCredentials(rwEnv.DataDir, "PR-Node-RW")
			if err != nil {
				t.Fatalf("LoadOrCreateNodeCredentials rw: %v", err)
			}

			hubStack := StartHubStack(t, GatewayStackOptions{
				Env:                 hubEnv,
				Name:                "T3-KeepLabel-Hub",
				Headless:            true,
				HubSecret:           "t3-kl-sec",
				ReadOnlyDefault:     roCreds.NodeID,
				WriteDefault:        rwCreds.NodeID,
				APNsRelayURL:        apns.Server.URL,
				LiveActivityPush:    true,
				PushRedact:          true,
				PushRedactKeepLabel: keep,
			})

			lsRO := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: roEnv.WorkspaceRoot, NodeTag: "klro"})
			lsRW := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: rwEnv.WorkspaceRoot, NodeTag: "klrw"})
			_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "PR-Node-RO", Env: roEnv, MockLS: lsRO, ReadOnly: true})
			_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "PR-Node-RW", Env: rwEnv, MockLS: lsRW, ReadOnly: false})

			c := hubStack.NewClient()
			pr := c.PairViaSessionAndCode(t, hubEnv.AdminToken, "T3-KL-Phone", "ios", false)

			lsRO.ResetRequests()
			lsRW.ResetRequests()
			if code, body, err := c.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectorySteps", map[string]any{}, nil); err != nil || code != http.StatusOK {
				t.Fatalf("unscoped read failed: code=%d err=%v body=%s", code, err, string(body))
			}
			if code, body, err := c.DoJSON(http.MethodPost, "/gateway/terminal/create", map[string]any{}, nil); err != nil || code != http.StatusOK {
				t.Fatalf("unscoped write failed: code=%d err=%v body=%s", code, err, string(body))
			}
			if len(lsRO.RequestsFor("GetCascadeTrajectorySteps")) != 1 || len(lsRW.RequestsFor("GetCascadeTrajectorySteps")) != 0 {
				t.Fatalf("expected unscoped read on ReadOnlyDefault nodeRO only")
			}
			if len(lsRW.RequestsFor("CreateTerminal")) != 1 || len(lsRO.RequestsFor("CreateTerminal")) != 0 {
				t.Fatalf("expected unscoped write on WriteDefault nodeRW only")
			}

			// Register iOS tokens with show_gateway_label=true so MGY_PUSH_REDACT_KEEP_LABEL gates Subtitle/GatewayLabel.
			for _, tok := range []struct {
				tokType string
				hexTok  string
			}{
				{"alert", strings.Repeat("12", 32)},
				{"live_activity_start", strings.Repeat("34", 32)},
			} {
				if code, body, err := c.DoJSON(http.MethodPost, "/api/v1/device/push-token", map[string]any{
					"platform":                "ios",
					"token_type":              tok.tokType,
					"token":                   tok.hexTok,
					"device_id":               pr.DeviceID,
					"notifications_enabled":   true,
					"live_activities_enabled": true,
					"show_gateway_label":      true,
					"gateway_label":           "T3-KeepLabel-Hub",
				}, nil); err != nil || code != http.StatusOK {
					t.Fatalf("register %s token failed: code=%d err=%v body=%s", tok.tokType, code, err, string(body))
				}
			}

			if err := hubStack.Notifier.NotifyCompleted("cid-kl-1", "Confidential Secret Repo", 3); err != nil {
				t.Fatalf("NotifyCompleted: %v", err)
			}
			hubStack.Notifier.LiveActivity().EnqueueLatest(&proxy.TrajectoryDetails{
				CascadeID: "cid-kl-1",
				Title:     "Confidential Secret Repo",
				Status:    "CASCADE_RUN_STATUS_RUNNING",
			})

			if !t3PollCondition(3*time.Second, 20*time.Millisecond, func() bool {
				return len(apns.Alerts()) > 0 && len(apns.LiveActivities()) > 0
			}) {
				t.Fatalf("timed out waiting for APNs alert & Live Activity (alerts=%d las=%d)", len(apns.Alerts()), len(apns.LiveActivities()))
			}
			alert := apns.Alerts()[0]
			la := apns.LiveActivities()[0]
			if strings.Contains(alert.Title, "Confidential") || strings.Contains(alert.Body, "Confidential") {
				t.Fatalf("expected redacted alert title/body, got title=%q body=%q", alert.Title, alert.Body)
			}
			if keep {
				if alert.Subtitle != "T3-KeepLabel-Hub" {
					t.Fatalf("expected Subtitle=T3-KeepLabel-Hub when KeepLabel=1, got %q", alert.Subtitle)
				}
				if la.Attributes == nil || la.Attributes.GatewayLabel != "T3-KeepLabel-Hub" {
					t.Fatalf("expected LiveActivity GatewayLabel=T3-KeepLabel-Hub, got %+v", la.Attributes)
				}
			} else {
				if alert.Subtitle != "" {
					t.Fatalf("expected empty Subtitle when KeepLabel=0, got %q", alert.Subtitle)
				}
				if la.Attributes != nil && la.Attributes.GatewayLabel != "" {
					t.Fatalf("expected empty GatewayLabel when KeepLabel=0, got %q", la.Attributes.GatewayLabel)
				}
			}
		})
	}
}

// 12. F6 (EncodeNodePath) x F7 (/gateway/projects/clone + /status + /cancel) x F8 (DenyPaths)
func TestTier3_EncodeNodePath_ProjectClone_DenyPaths(t *testing.T) {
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
		Name:      "T3-CloneDeny-Hub",
		Headless:  true,
		HubSecret: "t3-cloned",
	})

	envA := NewNodeEnv(t)
	deniedDirA := filepath.Join(envA.WorkspaceRoot, "denied-a")
	_ = os.MkdirAll(deniedDirA, 0o755)
	lsA := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envA.WorkspaceRoot, NodeTag: "cda"})
	nodeA := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-A", Env: envA, MockLS: lsA, DenyPaths: []string{deniedDirA}})

	envB := NewNodeEnv(t)
	allowedParentB := filepath.Join(envB.WorkspaceRoot, "repos")
	secretRepoB := filepath.Join(allowedParentB, "secret-repo")
	_ = os.MkdirAll(secretRepoB, 0o755)
	lsB := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envB.WorkspaceRoot, NodeTag: "cdb"})
	nodeB := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-B", Env: envB, MockLS: lsB, DenyPaths: []string{secretRepoB}})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "T3-Clone-Phone", "ios", false)
	lsA.ResetRequests()
	lsB.ResetRequests()

	// (a) targetDir: EncodeNodePath(nodeA, deniedDirA) -> 403 (0 LS hits)
	if code, body, err := c.DoJSON(http.MethodPost, "/gateway/projects/clone", map[string]any{
		"repoSlug":  "org/any",
		"targetDir": hub.EncodeNodePath(nodeA.NodeID, deniedDirA),
		"async":     true,
	}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 for denied encoded targetDir on Node-A, got code=%d err=%v body=%s", code, err, string(body))
	}
	if len(lsA.RequestsFor("CloneGitHubRepo")) != 0 {
		t.Fatalf("expected 0 CloneGitHubRepo calls on Node-A")
	}

	// (b) parentDir: EncodeNodePath(nodeB, allowedParentB) + repoSlug: "org/secret-repo" -> 403 DenyPaths
	if code, body, err := c.DoJSON(http.MethodPost, "/gateway/projects/clone", map[string]any{
		"repoSlug":  "org/secret-repo",
		"parentDir": hub.EncodeNodePath(nodeB.NodeID, allowedParentB),
		"async":     true,
	}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 for computed secret-repo target on Node-B, got code=%d err=%v body=%s", code, err, string(body))
	}

	// (c) allowed open-repo strips [<nodeB.NodeID>], tracks jobId, and /clone/status + /clone/cancel route to Node-B without ?node=.
	var cloneOut struct {
		JobID     string `json:"jobId"`
		TargetDir string `json:"targetDir"`
	}
	code, body, err := c.DoJSON(http.MethodPost, "/gateway/projects/clone", map[string]any{
		"repoSlug":  "org/open-repo",
		"parentDir": hub.EncodeNodePath(nodeB.NodeID, allowedParentB),
		"async":     true,
	}, &cloneOut)
	if err != nil || code != http.StatusOK || cloneOut.JobID == "" {
		t.Fatalf("POST /gateway/projects/clone open-repo failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if strings.Contains(cloneOut.TargetDir, "["+nodeB.NodeID+"]") {
		t.Fatalf("expected node tag stripped from targetDir, got %q", cloneOut.TargetDir)
	}

	var stResp proxy.CloneJobStatusResponse
	if code, body, err := c.DoJSON(http.MethodGet, "/gateway/projects/clone/status?jobId="+url.QueryEscape(cloneOut.JobID), nil, &stResp); err != nil || code != http.StatusOK || stResp.Status != "cloning" {
		t.Fatalf("GET /gateway/projects/clone/status failed: code=%d err=%v st=%+v body=%s", code, err, stResp, string(body))
	}
	var cancelResp proxy.CloneJobStatusResponse
	if code, body, err := c.DoJSON(http.MethodPost, "/gateway/projects/clone/cancel", map[string]any{"jobId": cloneOut.JobID}, &cancelResp); err != nil || code != http.StatusOK || cancelResp.Status != "cancelled" || cancelResp.OK {
		t.Fatalf("POST /gateway/projects/clone/cancel failed: code=%d err=%v cancel=%+v body=%s", code, err, cancelResp, string(body))
	}
}

// 13. F8 (ReadOnly) x F10 (/gateway/cascade/proceed/dismiss + OnCascadeAlertCleared)
func TestTier3_ProceedDismiss_ReadOnly_HubAlertClear(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	apns := NewMockAPNsServer(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T3-PD-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		APNsRelayURL:  apns.Server.URL,
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	roEnv := NewNodeEnv(t)
	roLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: roEnv.WorkspaceRoot, NodeTag: "pdro"})
	roLS.AddCascade("cid-ro-pd", "RO Proceed", "", nil)
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-RO", Env: roEnv, MockLS: roLS, ReadOnly: true})

	rwEnv := NewNodeEnv(t)
	rwLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: rwEnv.WorkspaceRoot, NodeTag: "pdrw"})
	rwLS.AddCascade("cid-rw-pd", "RW Proceed", "", nil)
	_ = StartTunnelNode(t, hubStack, NodeStackOptions{Name: "Tun-RW", Env: rwEnv, MockLS: rwLS})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "T3-PD-Phone", "ios", false)
	t3WarmCascadeIndex(t, c)

	wsConn, _, err := c.DialWS("/gateway/events", nil, nil)
	if err != nil {
		t.Fatalf("DialWS /gateway/events: %v", err)
	}
	defer wsConn.Close()
	_, helloRaw, err := wsConn.ReadMessage()
	if err != nil || !strings.Contains(string(helloRaw), `"hello"`) {
		t.Fatalf("expected hello frame on /gateway/events, got %q err=%v", string(helloRaw), err)
	}

	// ReadOnly node blocks /gateway/cascade/proceed/dismiss with 403 and 0 dismiss_approval payloads.
	hubStack.PushCapture.Reset()
	if code, body, err := c.DoJSON(http.MethodPost, "/gateway/cascade/proceed/dismiss", map[string]any{
		"cascadeId":  "cid-ro-pd",
		"totalSteps": 2,
	}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 proceed/dismiss on ReadOnly node, got code=%d err=%v body=%s", code, err, string(body))
	}
	for _, p := range hubStack.PushCapture.Payloads() {
		if p.Category == "dismiss_approval" {
			t.Fatalf("expected 0 dismiss_approval payloads on blocked ReadOnly node, got %+v", p)
		}
	}

	// RW tunnel node succeeds 200, emits dismiss_approval push payload, and bumps /gateway/events.
	var okResp map[string]any
	if code, body, err := c.DoJSON(http.MethodPost, "/gateway/cascade/proceed/dismiss", map[string]any{
		"cascadeId":  "cid-rw-pd",
		"totalSteps": 5,
	}, &okResp); err != nil || code != http.StatusOK || okResp["ok"] != true {
		t.Fatalf("POST /gateway/cascade/proceed/dismiss on Tun-RW failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if !t3PollCondition(2*time.Second, 20*time.Millisecond, func() bool {
		for _, p := range hubStack.PushCapture.Payloads() {
			if p.Category == "dismiss_approval" && p.CascadeID == "cid-rw-pd" {
				return true
			}
		}
		return false
	}) {
		t.Fatalf("expected dismiss_approval payload for cid-rw-pd, got %+v", hubStack.PushCapture.Payloads())
	}

	_ = wsConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var sawChanged bool
	for i := 0; i < 4; i++ {
		_, raw, rErr := wsConn.ReadMessage()
		if rErr != nil {
			break
		}
		if strings.Contains(string(raw), `"changed"`) {
			sawChanged = true
			break
		}
	}
	if !sawChanged {
		t.Fatalf("expected changed event on /gateway/events after proceed/dismiss")
	}
}

// 14. F1 (Tunnel) x F3 (ForceE2EE) x F6 (?mgy_node=/EncodeNodePath strip) x F10 (/gateway/artifacts/snapshots)
func TestTier3_ArtifactSnapshots_MgyNodeStrip_Tunnel_E2EE(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T3-Art-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		ForceE2EE:     true,
		SimulateRelay: true,
		HubSecret:     "t3-art-sec",
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	tunEnv := NewNodeEnv(t)
	openBrain := filepath.Join(tunEnv.WorkspaceRoot, "brain", "plan.md")
	secretBrain := filepath.Join(tunEnv.WorkspaceRoot, "secret-brain")
	_ = os.MkdirAll(secretBrain, 0o755)
	tunLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: tunEnv.WorkspaceRoot, NodeTag: "t3art"})
	tunLS.AddCascade("cid-art-ok", "Art OK", "", nil)
	tunLS.ArtifactSnapshots["cid-art-ok"] = []map[string]any{
		{
			"artifactName":        "plan.md",
			"artifactAbsoluteUri": "file://" + filepath.ToSlash(openBrain),
			"content":             "# E2EE Tunnel Snapshot",
			"lastEdited":          "2026-12-01T18:00:00Z",
			"reviewState":         "PENDING",
		},
	}
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{
		Name:      "Tun-Art",
		Env:       tunEnv,
		MockLS:    tunLS,
		DenyPaths: []string{secretBrain},
	})

	c := hubStack.NewClient()
	c.ForwardedHeaders["X-Forwarded-For"] = "203.0.113.88"
	pairCode, err := hubStack.IssuePairingCode()
	if err != nil {
		t.Fatalf("IssuePairingCode: %v", err)
	}
	if _, err := c.PairEncrypted(pairCode, "T3-Art-Phone", "ios", ""); err != nil {
		t.Fatalf("PairEncrypted: %v", err)
	}

	tunLS.ResetRequests()
	var snapResp struct {
		OK        bool `json:"ok"`
		Snapshots []struct {
			Content string `json:"content"`
		} `json:"snapshots"`
	}
	code, body := t3DoE2EEJSON(t, c, http.MethodGet,
		"/gateway/artifacts/snapshots?cascadeId=cid-art-ok&artifactUri="+url.QueryEscape("file://"+filepath.ToSlash(openBrain)+"?mgy_node="+tunNode.NodeID),
		nil, &snapResp)
	if code != http.StatusOK || !snapResp.OK || len(snapResp.Snapshots) != 1 || snapResp.Snapshots[0].Content != "# E2EE Tunnel Snapshot" {
		t.Fatalf("E2EE GET /gateway/artifacts/snapshots (?mgy_node=) failed: code=%d body=%s", code, string(body))
	}

	snapResp = struct {
		OK        bool `json:"ok"`
		Snapshots []struct {
			Content string `json:"content"`
		} `json:"snapshots"`
	}{}
	code, body = t3DoE2EEJSON(t, c, http.MethodPost, "/gateway/artifacts/snapshots", map[string]any{
		"cascadeId":   "cid-art-ok",
		"artifactUri": hub.EncodeNodePath(tunNode.NodeID, openBrain),
	}, &snapResp)
	if code != http.StatusOK || !snapResp.OK || len(snapResp.Snapshots) != 1 {
		t.Fatalf("E2EE POST /gateway/artifacts/snapshots (EncodeNodePath) failed: code=%d body=%s", code, string(body))
	}

	// Verify both mgy_node and [<nodeID>] were stripped before reaching tunLS.
	snapReqs := tunLS.RequestsFor("GetArtifactSnapshots")
	if len(snapReqs) != 2 {
		t.Fatalf("expected 2 GetArtifactSnapshots LS calls, got %d", len(snapReqs))
	}
	for i, req := range snapReqs {
		if strings.Contains(string(req.Body), "mgy_node") || strings.Contains(string(req.Body), "["+tunNode.NodeID+"]") {
			t.Fatalf("expected mgy_node and EncodeNodePath stripped in LS req[%d], got %s", i, string(req.Body))
		}
	}

	// DenyPaths over E2EE rejects 403.
	tunLS.ResetRequests()
	code, body = t3DoE2EEJSON(t, c, http.MethodPost, "/gateway/artifacts/snapshots", map[string]any{
		"cascadeId":   "cid-art-ok",
		"artifactUri": "file://" + filepath.ToSlash(filepath.Join(secretBrain, "plan.md")),
	}, nil)
	if code != http.StatusForbidden {
		t.Fatalf("expected 403 DenyPaths on E2EE /gateway/artifacts/snapshots, got %d (%s)", code, string(body))
	}
	if len(tunLS.RequestsFor("GetArtifactSnapshots")) != 0 {
		t.Fatalf("expected 0 GetArtifactSnapshots LS calls on DenyPaths block")
	}
}

// 15. F4/F9 (Accept-Language) x F8 (ReadOnly + DenyPaths) x F10 (/gateway/ai-assist/translate)
func TestTier3_AcceptLanguage_AIAssistTranslate_ReadOnly_DenyPaths(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T3-Trans-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "t3-trans-sec",
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	tunEnv := NewNodeEnv(t)
	openDir := filepath.Join(tunEnv.WorkspaceRoot, "open")
	secretDir := filepath.Join(tunEnv.WorkspaceRoot, "secret")
	_ = os.MkdirAll(openDir, 0o755)
	_ = os.MkdirAll(secretDir, 0o755)

	tunLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: tunEnv.WorkspaceRoot, NodeTag: "t3tr"})
	tunLS.AddCascade("cid-trans-ok", "Trans OK", openDir, nil)
	tunLS.SetHandler("GetModelResponse", func(w http.ResponseWriter, r *http.Request) {
		writeJSONResp(w, http.StatusOK, map[string]any{"response": `[{"i":0,"t":"トンネルルーティングを確認しています"}]`})
	})
	// Start RW briefly to enable stepDetailTranslateEnabled on the node's Proxy, then lock to ReadOnly+DenyPaths.
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{
		Name:      "Tun-Trans",
		Env:       tunEnv,
		MockLS:    tunLS,
		DenyPaths: []string{secretDir},
	})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "T3-Trans-Phone", "ios", false)
	t3WarmCascadeIndex(t, c)

	if code, body, err := c.DoJSON(http.MethodPost, "/gateway/ai-assist/prefs?node="+url.QueryEscape(tunNode.NodeID), map[string]any{
		"stepDetailTranslateEnabled": true,
		"titleTranslateLang":         "",
	}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("enable stepDetailTranslateEnabled failed: code=%d err=%v body=%s", code, err, string(body))
	}

	SetNodePolicy(t, hubStack, tunNode.NodeID, true, []string{secretDir})

	// POST /gateway/ai-assist/prefs must now be blocked 403 on ReadOnly.
	if code, body, err := c.DoJSON(http.MethodPost, "/gateway/ai-assist/prefs?node="+url.QueryEscape(tunNode.NodeID), map[string]any{
		"titleTranslateLang": "en",
	}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 POST /gateway/ai-assist/prefs on ReadOnly node, got code=%d err=%v body=%s", code, err, string(body))
	}

	// POST /gateway/ai-assist/translate is read-only (isExtensionReadOnlyRPC) and uses Accept-Language: ja-JP.
	c.AcceptLanguage = "ja-JP"
	tunLS.ResetRequests()
	var trResp proxy.AIAssistTranslateResponse
	code, body, err := c.DoJSON(http.MethodPost, "/gateway/ai-assist/translate", map[string]any{
		"cascadeId": "cid-trans-ok",
		"items": []map[string]any{
			{"id": "s1", "kind": "thought", "text": "Checking tunnel routing invariants before applying update."},
		},
	}, &trResp)
	if err != nil || code != http.StatusOK || trResp.TargetLang != "ja" || trResp.Translations["s1"] == "" {
		t.Fatalf("POST /gateway/ai-assist/translate with Accept-Language: ja-JP failed: code=%d err=%v tr=%+v body=%s", code, err, trResp, string(body))
	}

	// filePath inside secretDir must be rejected 403 DenyPaths.
	if code, body, err := c.DoJSON(http.MethodPost, "/gateway/ai-assist/translate", map[string]any{
		"cascadeId": "cid-trans-ok",
		"filePath":  filepath.Join(secretDir, "secret.md"),
		"items":     []map[string]any{{"id": "s2", "kind": "thought", "text": "secret"}},
	}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 DenyPaths on /gateway/ai-assist/translate, got code=%d err=%v body=%s", code, err, string(body))
	}
}

// 16. [Awaiting Impl Fix] F1 (Tunnel) x F7 (/gateway/terminal/create & /stream) x F8 (WriteDefault fallback skipping ReadOnly)
func TestTier3_WriteDefaultFallback_ReadOnly_TerminalStreamOverTunnel(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	roEnv := NewNodeEnv(t)
	roCreds, err := hub.LoadOrCreateNodeCredentials(roEnv.DataDir, "Tun-RO")
	if err != nil {
		t.Fatalf("LoadOrCreateNodeCredentials ro: %v", err)
	}

	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T3-WDStream-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "t3-wdstream",
		WriteDefault:  roCreds.NodeID, // ReadOnly node configured as WriteDefault; Hub must skip it and pick tunRW.
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	lsRO := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: roEnv.WorkspaceRoot, NodeTag: "wdro"})
	_ = StartTunnelNode(t, hubStack, NodeStackOptions{Name: "Tun-RO", Env: roEnv, MockLS: lsRO, ReadOnly: true})

	rwEnv := NewNodeEnv(t)
	lsRW := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: rwEnv.WorkspaceRoot, NodeTag: "wdrw"})
	tunRW := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "Tun-RW", Env: rwEnv, MockLS: lsRW, ReadOnly: false})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "T3-WDStream-Phone", "ios", false)

	t.Run("WriteDefaultSkipsReadOnly", func(t *testing.T) {
		lsRO.ResetRequests()
		lsRW.ResetRequests()
		code, body, err := c.DoJSON(http.MethodPost, "/gateway/terminal/create", map[string]any{}, nil)
		if err != nil || code != http.StatusOK {
			t.Fatalf("expected 200 unscoped /gateway/terminal/create falling back to tunRW when WriteDefault is ReadOnly (awaiting router.go:581/extensions.go:460 fix), got code=%d err=%v body=%s", code, err, string(body))
		}
		if len(lsRW.RequestsFor("CreateTerminal")) != 1 || len(lsRO.RequestsFor("CreateTerminal")) != 0 {
			t.Fatalf("expected CreateTerminal routed to tunRW only")
		}
	})

	t.Run("TerminalStreamMissingID400", func(t *testing.T) {
		wsConn, wsResp, wsErr := c.DialWS("/gateway/terminal/stream?node="+url.QueryEscape(tunRW.NodeID), nil, nil)
		if wsConn != nil {
			_ = wsConn.Close()
		}
		if wsErr == nil || wsResp == nil {
			t.Fatalf("expected WS rejection for missing terminalId")
		}
		_ = wsResp.Body.Close()
		if wsResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 for missing terminalId on /gateway/terminal/stream (awaiting ws_bridge.go:108/extensions.go:717 fix), got %d", wsResp.StatusCode)
		}
	})
}

// 17. [Awaiting Impl Fix] F1 (Tunnel) x F8 (DenyPaths) x F10 (/gateway/worktree/pr)
func TestTier3_WorktreePR_Tunnel_DenyPaths_CascadeWorkspaces(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T3-WTPR-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "t3-wtpr",
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	tunEnv := NewNodeEnv(t)
	openRepo := filepath.Join(tunEnv.WorkspaceRoot, "open-repo")
	secretRepo := filepath.Join(tunEnv.WorkspaceRoot, "secret-repo")
	t3InitGitRepo(t, openRepo)
	_ = os.MkdirAll(secretRepo, 0o755)

	tunLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: tunEnv.WorkspaceRoot, NodeTag: "t3wt"})
	tunLS.AddCascade("cid-wt-tun", "WT Allowed", openRepo, nil)
	// Hidden/uncached cascade whose GetCascadeTrajectory returns top-level trajectory.workspaceUris in secretRepo.
	tunLS.AddHiddenSubagent("cid-wt-secret", "cid-wt-tun", "WT Secret", secretRepo)

	_ = StartTunnelNode(t, hubStack, NodeStackOptions{
		Name:      "Tun-WT",
		Env:       tunEnv,
		MockLS:    tunLS,
		DenyPaths: []string{secretRepo},
	})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "T3-WT-Phone", "ios", false)
	t3WarmCascadeIndex(t, c)

	t.Run("WorktreePRSuccessOverTunnel", func(t *testing.T) {
		var prResp struct {
			OK    bool   `json:"ok"`
			PrURL string `json:"prUrl"`
		}
		code, body, err := c.DoJSON(http.MethodPost, "/gateway/worktree/pr", map[string]any{
			"cascadeId": "cid-wt-tun",
			"title":     "feat: tunnel pr",
		}, &prResp)
		if err != nil || code != http.StatusOK || !prResp.OK || prResp.PrURL != "https://github.com/org/repo/pull/1" {
			t.Fatalf("POST /gateway/worktree/pr failed (awaiting proxy.go:1022 vs :1149 fix): code=%d err=%v body=%s", code, err, string(body))
		}
	})

	t.Run("UncachedTopLevelWorkspaceUrisDenyPaths403", func(t *testing.T) {
		tunLS.ResetRequests()
		code, body, err := c.DoJSON(http.MethodPost, "/gateway/worktree/pr", map[string]any{
			"cascadeId":    "cid-wt-secret",
			"workspaceUri": "file://" + filepath.ToSlash(openRepo), // decoy workspaceUri
			"title":        "bypass secret",
		}, nil)
		if err != nil || code != http.StatusForbidden {
			t.Fatalf("expected 403 DenyPaths on uncached top-level workspaceUris (awaiting extensions.go:2299 fix), got code=%d err=%v body=%s", code, err, string(body))
		}
		if len(tunLS.RequestsFor("UpdatePRForWorktree")) != 0 {
			t.Fatalf("expected 0 UpdatePRForWorktree calls on DenyPaths block")
		}
	})
}

// 18. [Awaiting Impl Fix] F1 (Tunnel) x F8 (ReadOnlyDefault + WriteDefault) x F9 (MGY_PUSH_REDACT_KEEP_LABEL forwarded push)
func TestTier3_ForwardedPush_KeepLabel_DefaultSplit_Tunnel(t *testing.T) {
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
			roEnv := NewNodeEnv(t)
			rwEnv := NewNodeEnv(t)
			roCreds, err := hub.LoadOrCreateNodeCredentials(roEnv.DataDir, "Tun-Fwd-RO")
			if err != nil {
				t.Fatalf("LoadOrCreateNodeCredentials ro: %v", err)
			}
			rwCreds, err := hub.LoadOrCreateNodeCredentials(rwEnv.DataDir, "Tun-Fwd-RW")
			if err != nil {
				t.Fatalf("LoadOrCreateNodeCredentials rw: %v", err)
			}

			hubStack := StartHubStack(t, GatewayStackOptions{
				Env:                 hubEnv,
				Name:                "T3-FwdPush-Hub",
				Headless:            true,
				UseTLS:              true,
				TunnelEnabled:       true,
				ForceE2EE:           true,
				SimulateRelay:       true,
				HubSecret:           "t3-fwdpush",
				ReadOnlyDefault:     roCreds.NodeID,
				WriteDefault:        rwCreds.NodeID,
				APNsRelayURL:        apns.Server.URL,
				LiveActivityPush:    true,
				PushRedact:          true,
				PushRedactKeepLabel: keep,
			})

			lsRO := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: roEnv.WorkspaceRoot, NodeTag: "fp-ro"})
			lsRW := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: rwEnv.WorkspaceRoot, NodeTag: "fp-rw"})
			_ = StartTunnelNode(t, hubStack, NodeStackOptions{Name: "Tun-Fwd-RO", Env: roEnv, MockLS: lsRO, ReadOnly: true})
			_ = StartTunnelNode(t, hubStack, NodeStackOptions{Name: "Tun-Fwd-RW", Env: rwEnv, MockLS: lsRW, ReadOnly: false})

			c := hubStack.NewClient()
			c.ForwardedHeaders["X-Forwarded-For"] = "203.0.113.99"
			pairCode, err := hubStack.IssuePairingCode()
			if err != nil {
				t.Fatalf("IssuePairingCode: %v", err)
			}
			pr, err := c.PairEncrypted(pairCode, "T3-FwdPush-Phone", "ios", "")
			if err != nil {
				t.Fatalf("PairEncrypted: %v", err)
			}

			// Verify default split over E2EE + Tunnel.
			lsRO.ResetRequests()
			lsRW.ResetRequests()
			if code, body := t3DoE2EEJSON(t, c, http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectorySteps", map[string]any{}, nil); code != http.StatusOK {
				t.Fatalf("E2EE unscoped read failed: code=%d body=%s", code, string(body))
			}
			if code, body := t3DoE2EEJSON(t, c, http.MethodPost, "/gateway/terminal/create", map[string]any{}, nil); code != http.StatusOK {
				t.Fatalf("E2EE unscoped write failed: code=%d body=%s", code, string(body))
			}
			if len(lsRO.RequestsFor("GetCascadeTrajectorySteps")) != 1 || len(lsRW.RequestsFor("CreateTerminal")) != 1 {
				t.Fatalf("expected ReadOnlyDefault->Tun-RO and WriteDefault->Tun-RW")
			}

			for _, tok := range []struct {
				tokType string
				hexTok  string
			}{
				{"alert", strings.Repeat("56", 32)},
				{"live_activity_start", strings.Repeat("78", 32)},
			} {
				if code, body := t3DoE2EEJSON(t, c, http.MethodPost, "/api/v1/device/push-token", map[string]any{
					"platform":                "ios",
					"token_type":              tok.tokType,
					"token":                   tok.hexTok,
					"device_id":               pr.DeviceID,
					"notifications_enabled":   true,
					"live_activities_enabled": true,
					"show_gateway_label":      true,
					"gateway_label":           "T3-FwdPush-Hub",
				}, nil); code != http.StatusOK {
					t.Fatalf("E2EE push-token %s failed: code=%d body=%s", tok.tokType, code, string(body))
				}
			}

			// Register a tunnel node token via /api/v1/hub/register (allowed under ForceE2EE via isRelayCorePath).
			var regResp hub.RegisterNodeResponse
			code, body, err := c.DoJSON(http.MethodPost, "/api/v1/hub/register", hub.RegisterNodeRequest{
				NodeID:    "t3-fwd-node",
				Name:      "TunFwdNode",
				Transport: "tunnel",
				Secret:    "t3-fwdpush",
			}, &regResp)
			if err != nil || code != http.StatusOK {
				t.Fatalf("register t3-fwd-node failed: code=%d err=%v body=%s", code, err, string(body))
			}

			if code, body, err := c.DoJSON(http.MethodPost, "/api/v1/hub/internal/event", hub.NodeEventPayload{
				NodeID:    regResp.NodeID,
				NodeName:  "TunFwdNode",
				Type:      "push",
				CascadeID: "cid-t3-fwd",
				Title:     "Confidential Secret Repo",
				Body:      "Sensitive task completed",
			}, nil, map[string]string{hub.HeaderHubToken: regResp.NodeToken}); err != nil || code != http.StatusOK {
				t.Fatalf("internal/event push failed: code=%d err=%v body=%s", code, err, string(body))
			}

			if !t3PollCondition(3*time.Second, 20*time.Millisecond, func() bool { return len(apns.Alerts()) > 0 }) {
				t.Fatalf("timed out waiting for forwarded APNs alert")
			}
			alert := apns.Alerts()[0]
			if keep {
				if alert.Subtitle != "T3-FwdPush-Hub" {
					t.Fatalf("expected Subtitle=T3-FwdPush-Hub with KeepLabel=1, got %q", alert.Subtitle)
				}
			} else {
				if alert.Subtitle != "" {
					t.Fatalf("expected empty Subtitle with KeepLabel=0, got %q", alert.Subtitle)
				}
			}
			if strings.Contains(alert.Title, "Confidential") || strings.Contains(alert.Body, "Sensitive") {
				t.Fatalf("expected Hub DispatchForwardedPush to redact forwarded push Title/Body under MGY_PUSH_REDACT=1 (awaiting router.go:1212/notifier.go:477 fix), got title=%q body=%q", alert.Title, alert.Body)
			}
		})
	}
}
