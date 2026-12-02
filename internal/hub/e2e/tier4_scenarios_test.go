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
// Shared Tier 4 Opaque-Box Helpers (prefixed with s4)
// =========================================================================

func s4ValidPNGBase64() string {
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x * 16), G: uint8(y * 16), B: 180, A: 255})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func s4WarmCascadeIndex(t *testing.T, client *Client) map[string]any {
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

func s4DoE2EEJSON(t *testing.T, client *Client, method, path string, headers map[string]string, reqBody any, out any, useFlate bool) (int, []byte) {
	t.Helper()
	hdrs := map[string]string{}
	for k, v := range headers {
		hdrs[k] = v
	}
	var payload []byte
	if reqBody != nil {
		switch v := reqBody.(type) {
		case []byte:
			payload = v
		default:
			b, err := json.Marshal(v)
			if err != nil {
				t.Fatalf("s4DoE2EEJSON marshal %s: %v", path, err)
			}
			payload = b
			if hdrs["Content-Type"] == "" {
				hdrs["Content-Type"] = "application/json"
			}
		}
	}
	code, _, respBody, err := client.DoE2EE(method, path, hdrs, payload, true, useFlate)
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

func s4UploadAttachment(t *testing.T, client *Client, filename string, data []byte, contentType string) proxy.Attachment {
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

func s4PollCondition(timeout, interval time.Duration, fn func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return true
		}
		time.Sleep(interval)
	}
	return fn()
}

func s4HasSlashCommand(cmds []proxy.SlashCommandOption, name string) (proxy.SlashCommandOption, bool) {
	for _, c := range cmds {
		if c.Name == name {
			return c, true
		}
	}
	return proxy.SlashCommandOption{}, false
}

func s4ItemsContainModelFacingText(items []map[string]any, substr string) bool {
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

func s4InitGitRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir git repo %s: %v", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# S4 Repo\n"), 0o644); err != nil {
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
// Tier 4 Real-World Multi-Node Scenarios (S1 - S10)
// =========================================================================

// S1: Public Relay E2EE + Hybrid LAN/Tunnel Cluster Workflow (F1, F2, F3, F4, F9)
func TestTier4_S1_PublicRelayE2EEAndHybridCluster(t *testing.T) {
	t.Setenv("MULTIGRAVITY_ALLOWED_ORIGINS", "https://relay.example.com:443")

	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "S1-Relay-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		ForceE2EE:     true,
		SimulateRelay: false, // Direct LAN node registers on loopback; client uses X-Forwarded-For to trigger RelayGuard/E2EE.
		HubSecret:     "s1-sec",
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	lanEnv := NewNodeEnv(t)
	lanLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: lanEnv.WorkspaceRoot, NodeTag: "s1lan"})
	lanLS.AddCascade("s1-lan-1", "LAN Seed", "", nil)
	lanNode := StartLANNode(t, hubStack, NodeStackOptions{Name: "S1-LAN", Env: lanEnv, MockLS: lanLS})

	tunEnv := NewNodeEnv(t)
	tunLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: tunEnv.WorkspaceRoot, NodeTag: "s1tun"})
	tunLS.AddCascade("s1-tun-1", "Tun Seed", "", nil)
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "S1-Tun", Env: tunEnv, MockLS: tunLS})

	c := hubStack.NewClient()
	c.ForwardedHeaders["X-Forwarded-For"] = "203.0.113.10"
	c.OriginHeader = "https://relay.example.com"

	// /healthz exposes E2EE bootstrap metadata.
	var health map[string]any
	code, body, err := c.DoJSON(http.MethodGet, "/healthz", nil, &health)
	if err != nil || code != http.StatusOK || health["e2ee"] != true || health["e2ee_required"] != true || fmt.Sprint(health["e2ee_pub"]) == "" {
		t.Fatalf("GET /healthz failed: code=%d err=%v body=%s", code, err, string(body))
	}

	// Plaintext API blocked with 426.
	if resp, pBody, err := c.Do(http.MethodGet, "/gateway/status", nil, nil); err != nil || resp.StatusCode != http.StatusUpgradeRequired {
		t.Fatalf("expected 426 plaintext /gateway/status, got resp=%v err=%v body=%s", resp, err, string(pBody))
	}

	pairCode, err := hubStack.IssuePairingCode()
	if err != nil {
		t.Fatalf("IssuePairingCode: %v", err)
	}
	if _, err := c.PairEncrypted(pairCode, "S1-Phone", "ios", ""); err != nil {
		t.Fatalf("PairEncrypted: %v", err)
	}
	if len(c.E2EEKey) != 32 {
		t.Fatalf("expected 32-byte E2EEKey, got %d", len(c.E2EEKey))
	}

	wsConn, _, err := c.DialE2EEWS("/gateway/events", nil, true, true)
	if err != nil {
		t.Fatalf("DialE2EEWS /gateway/events failed: %v", err)
	}
	defer wsConn.Close()

	mt, helloRaw, err := wsConn.ReadMessage()
	if err != nil || mt != websocket.TextMessage {
		t.Fatalf("read E2EE hello frame failed: mt=%d err=%v", mt, err)
	}
	var helloFrame struct {
		Type    string `json:"type"`
		Rev     int64  `json:"rev"`
		Desktop string `json:"desktop"`
	}
	if err := json.Unmarshal(helloRaw, &helloFrame); err != nil || helloFrame.Type != "hello" || helloFrame.Desktop != "ok" {
		t.Fatalf("unexpected E2EE hello frame: %s (err=%v)", string(helloRaw), err)
	}

	// Aggregated trajectories across LAN + Tunnel over E2EE.
	var trajOut struct {
		TrajectorySummaries map[string]any `json:"trajectorySummaries"`
	}
	code, body = s4DoE2EEJSON(t, c, http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", nil, map[string]any{}, &trajOut, true)
	if code != http.StatusOK || trajOut.TrajectorySummaries["s1-lan-1"] == nil || trajOut.TrajectorySummaries["s1-tun-1"] == nil {
		t.Fatalf("E2EE GetAllCascadeTrajectories missing LAN/Tunnel cascades: code=%d body=%s", code, string(body))
	}

	// Create cascade on LAN node & Tunnel node over E2EE.
	var newLAN struct {
		CascadeID string `json:"cascadeId"`
	}
	code, body = s4DoE2EEJSON(t, c, http.MethodPost, "/gateway/cascade/new", nil, map[string]any{
		"nodeId":       lanNode.NodeID,
		"workspaceUri": lanEnv.WorkspaceRoot,
	}, &newLAN, false)
	if code != http.StatusOK || newLAN.CascadeID == "" || len(lanLS.RequestsFor("StartCascade")) != 1 {
		t.Fatalf("E2EE /gateway/cascade/new on LAN failed: code=%d body=%s", code, string(body))
	}

	var newTun struct {
		CascadeID string `json:"cascadeId"`
	}
	code, body = s4DoE2EEJSON(t, c, http.MethodPost, "/gateway/cascade/new", nil, map[string]any{
		"nodeId":       tunNode.NodeID,
		"workspaceUri": tunEnv.WorkspaceRoot,
	}, &newTun, false)
	if code != http.StatusOK || newTun.CascadeID == "" || len(tunLS.RequestsFor("StartCascade")) != 1 {
		t.Fatalf("E2EE /gateway/cascade/new on Tunnel failed: code=%d body=%s", code, string(body))
	}

	// Upload attachment over E2EE and send to tunnel cascade.
	var att proxy.Attachment
	code, body = s4DoE2EEJSON(t, c, http.MethodPost, "/api/v1/attachments", map[string]string{
		"Content-Type": "text/plain",
		"X-File-Name":  "s1-spec.txt",
	}, []byte("s1 attachment"), &att, false)
	if code != http.StatusOK || att.ID == "" {
		t.Fatalf("E2EE /api/v1/attachments failed: code=%d body=%s", code, string(body))
	}

	lanLS.ResetRequests()
	tunLS.ResetRequests()
	code, body = s4DoE2EEJSON(t, c, http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage", nil, map[string]any{
		"cascadeId":   newTun.CascadeID,
		"items":       []map[string]any{{"text": "check file"}},
		"attachments": []map[string]any{{"id": att.ID}},
	}, nil, true)
	if code != http.StatusOK {
		t.Fatalf("E2EE SendUserCascadeMessage to tunnel failed: code=%d body=%s", code, string(body))
	}
	if tunMsgs := tunLS.RequestsFor("SendUserCascadeMessage"); len(tunMsgs) != 1 || !strings.Contains(string(tunMsgs[0].Body), "s1-spec.txt") {
		t.Fatalf("expected s1-spec.txt on tunnel LS, got %+v", tunMsgs)
	}
	if len(lanLS.RequestsFor("SendUserCascadeMessage")) != 0 {
		t.Fatalf("expected 0 SendUserCascadeMessage on LAN LS")
	}

	// Verify /gateway/events E2EE WS receives changed frame with rev > helloRev.
	deadline := time.Now().Add(2 * time.Second)
	var gotChanged bool
	for time.Now().Before(deadline) {
		_, raw, rErr := wsConn.ReadMessage()
		if rErr != nil {
			break
		}
		var ev struct {
			Type string `json:"type"`
			Rev  int64  `json:"rev"`
		}
		if json.Unmarshal(raw, &ev) == nil && ev.Type == "changed" && ev.Rev > helloFrame.Rev {
			gotChanged = true
			break
		}
	}
	if !gotChanged {
		t.Fatalf("expected changed event with rev > %d on E2EE /gateway/events WS", helloFrame.Rev)
	}
}

// S2: Multi-Machine Colliding Workspace & Terminal/Sidecar Operations (F6, F7, F8)
func TestTier4_S2_CollidingWorkspaceTerminalsSidecarAndDenyPaths(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	sharedDir := filepath.Join(hubEnv.WorkspaceRoot, "repo", "app")
	secretDir := filepath.Join(sharedDir, "secrets")
	if err := os.MkdirAll(filepath.Join(secretDir, "sub"), 0o755); err != nil {
		t.Fatalf("mkdir secretDir: %v", err)
	}

	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "S2-Hub",
		Headless:     true,
		HubSecret:    "s2-sec",
		ProbeTimeout: 500 * time.Millisecond,
		ListTimeout:  1000 * time.Millisecond,
	})

	lsA := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: sharedDir, NodeTag: "s2a"})
	lsA.AddCascade("s2-cid-a", "A App", sharedDir, nil)
	nodeA := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-A", MockLS: lsA})

	lsB := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: sharedDir, NodeTag: "s2b"})
	lsB.AddCascade("s2-cid-b", "B App", sharedDir, nil)
	nodeB := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-B", MockLS: lsB, DenyPaths: []string{secretDir}})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "S2-Phone", "ios", false)

	// Disambiguated colliding projects via EncodeNodePath.
	var projects []proxy.ProjectItem
	code, body, err := c.DoJSON(http.MethodGet, "/gateway/projects", nil, &projects)
	if err != nil || code != http.StatusOK || len(projects) != 2 {
		t.Fatalf("GET /gateway/projects failed: code=%d err=%v body=%s", code, err, string(body))
	}
	seenPaths := map[string]string{}
	for _, p := range projects {
		seenPaths[p.Path] = p.ID
	}
	wantA := hub.EncodeNodePath(nodeA.NodeID, sharedDir)
	wantB := hub.EncodeNodePath(nodeB.NodeID, sharedDir)
	if seenPaths[wantA] == "" || seenPaths[wantB] == "" || seenPaths[wantA] == seenPaths[wantB] {
		t.Fatalf("expected disambiguated colliding projects %q and %q with distinct IDs, got %+v", wantA, wantB, projects)
	}

	// Terminal lifecycle routed to Node-B via encoded cwd.
	lsA.ResetRequests()
	lsB.ResetRequests()
	var termOut struct {
		TerminalID string `json:"terminalId"`
	}
	code, body, err = c.DoJSON(http.MethodPost, "/gateway/terminal/create", map[string]any{
		"cwd": wantB,
	}, &termOut)
	if err != nil || code != http.StatusOK || termOut.TerminalID == "" {
		t.Fatalf("POST /gateway/terminal/create failed: code=%d err=%v body=%s", code, err, string(body))
	}
	ctReqs := lsB.RequestsFor("CreateTerminal")
	if len(ctReqs) != 1 || strings.Contains(string(ctReqs[0].Body), "["+nodeB.NodeID+"]") || len(lsA.RequestsFor("CreateTerminal")) != 0 {
		t.Fatalf("expected stripped CreateTerminal on Node-B only, B=%+v A=%+v", ctReqs, lsA.RequestsFor("CreateTerminal"))
	}

	if code, body, err := c.DoJSON(http.MethodPost, "/gateway/terminal/input", map[string]any{
		"terminalId": termOut.TerminalID,
		"input":      "pwd\n",
	}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/terminal/input failed: code=%d err=%v body=%s", code, err, string(body))
	}

	wsConn, _, err := c.DialWS("/gateway/terminal/stream?terminalId="+url.QueryEscape(termOut.TerminalID), nil, nil)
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
	if !strings.Contains(joined, "hello from s2b") || !strings.Contains(joined, `"type":"end"`) {
		t.Fatalf("expected terminal stream output from s2b and end frame, got %q", joined)
	}

	if code, body, err := c.DoJSON(http.MethodPost, "/gateway/terminal/close", map[string]any{
		"terminalId": termOut.TerminalID,
	}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/terminal/close failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if len(lsB.RequestsFor("SendTerminalInput")) != 1 || len(lsB.RequestsFor("CloseTerminal")) != 1 ||
		len(lsA.RequestsFor("SendTerminalInput")) != 0 || len(lsA.RequestsFor("CloseTerminal")) != 0 {
		t.Fatalf("expected terminal input/close on Node-B only")
	}

	// Sidecar UI sticky cookie on Node-B.
	resp, scBody, err := c.Do(http.MethodGet, "/gateway/sidecar-ui/schedule-s2b-1/?node="+url.QueryEscape(nodeB.NodeID), nil, nil)
	if err != nil || resp.StatusCode != http.StatusOK || !strings.Contains(string(scBody), `"path":"/"`) {
		t.Fatalf("GET /gateway/sidecar-ui/schedule-s2b-1/ failed: resp=%v err=%v body=%s", resp, err, string(scBody))
	}
	var sticky *http.Cookie
	for _, ck := range resp.Cookies() {
		if ck.Name == "mgy_sidecar_node" {
			sticky = ck
		}
	}
	if sticky == nil || sticky.Value != nodeB.NodeID || sticky.Path != "/gateway/sidecar-ui/" || !sticky.HttpOnly || sticky.SameSite != http.SameSiteLaxMode {
		t.Fatalf("unexpected mgy_sidecar_node sticky cookie: %+v", sticky)
	}

	lsA.ResetRequests()
	resp2, scBody2, err := c.Do(http.MethodGet, "/gateway/sidecar-ui/schedule-s2b-1/assets/app.js", nil, map[string]string{
		"Cookie": sticky.Name + "=" + sticky.Value,
	})
	if err != nil || resp2.StatusCode != http.StatusOK || !strings.Contains(string(scBody2), `"path":"/assets/app.js"`) {
		t.Fatalf("follow-up sidecar-ui with sticky cookie failed: resp=%v err=%v body=%s", resp2, err, string(scBody2))
	}
	if len(lsA.RequestsFor("GetSidecars")) != 0 {
		t.Fatalf("expected sticky cookie request routed to Node-B, not Node-A")
	}

	// DenyPaths enforcement on Node-B.
	if code, body, err := c.DoJSON(http.MethodGet, "/gateway/fs/dirs?path="+url.QueryEscape(hub.EncodeNodePath(nodeB.NodeID, secretDir)), nil, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 fs/dirs on DenyPaths, got code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := c.DoJSON(http.MethodPost, "/gateway/terminal/create", map[string]any{
		"cwd": hub.EncodeNodePath(nodeB.NodeID, filepath.Join(secretDir, "sub")),
	}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 terminal/create on DenyPaths subdir, got code=%d err=%v body=%s", code, err, string(body))
	}
}

// S3: Node Sleep/Disconnect Recovery & hub_routes.json Persistence (F5, F7)
func TestTier4_S3_OfflineSnapshotAndHubRoutesRestart(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "S3-Hub",
		Headless:     true,
		HubSecret:    "s3-sec",
		ProbeTimeout: 300 * time.Millisecond,
		ListTimeout:  600 * time.Millisecond,
	})

	envA := NewNodeEnv(t)
	lsA := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envA.WorkspaceRoot, NodeTag: "s3a"})
	lsA.AddCascade("s3-cid-a", "Alpha Chat", "", map[string]any{"workspaceName": "AlphaRepo"})
	nodeA := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-A", Env: envA, MockLS: lsA})

	envB := NewNodeEnv(t)
	lsB := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envB.WorkspaceRoot, NodeTag: "s3b"})
	lsB.AddCascade("s3-cid-b", "Beta Chat", "", map[string]any{"workspaceName": "BetaRepo"})
	nodeB := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-B", Env: envB, MockLS: lsB})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "S3-Phone", "ios", false)

	// Warm cascades, projects, terminals, and automations across both nodes.
	summaries := s4WarmCascadeIndex(t, c)
	if summaries["s3-cid-a"] == nil || summaries["s3-cid-b"] == nil {
		t.Fatalf("expected both s3-cid-a and s3-cid-b warmed, got %+v", summaries)
	}
	for _, ep := range []string{"/gateway/projects", "/gateway/terminals", "/gateway/automations"} {
		if code, body, err := c.DoJSON(http.MethodGet, ep, nil, nil); err != nil || code != http.StatusOK {
			t.Fatalf("warm GET %s failed: code=%d err=%v body=%s", ep, code, err, string(body))
		}
	}

	// Node-A goes offline.
	nodeA.Stack.Stop()

	var offTraj struct {
		TrajectorySummaries map[string]map[string]any `json:"trajectorySummaries"`
	}
	if code, body, err := c.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", map[string]any{}, &offTraj); err != nil || code != http.StatusOK {
		t.Fatalf("offline GetAllCascadeTrajectories failed: code=%d err=%v body=%s", code, err, string(body))
	}
	snapA := offTraj.TrajectorySummaries["s3-cid-a"]
	snapB := offTraj.TrajectorySummaries["s3-cid-b"]
	if snapA == nil || snapA["hubOffline"] != true || !strings.Contains(fmt.Sprint(snapA["workspaceName"]), "[Node-A·离线]") {
		t.Fatalf("expected Node-A offline snapshot marker, got %+v", snapA)
	}
	if snapB == nil || snapB["hubOffline"] == true || strings.Contains(fmt.Sprint(snapB["workspaceName"]), "·离线") {
		t.Fatalf("expected Node-B online without offline marker, got %+v", snapB)
	}

	var offProj []proxy.ProjectItem
	if code, body, err := c.DoJSON(http.MethodGet, "/gateway/projects", nil, &offProj); err != nil || code != http.StatusOK {
		t.Fatalf("offline GET /gateway/projects failed: code=%d err=%v body=%s", code, err, string(body))
	}
	var sawOffProjA, sawOnlineProjB bool
	for _, p := range offProj {
		if strings.Contains(p.Name, "[Node-A·离线] ") {
			sawOffProjA = true
		}
		if strings.Contains(p.Name, "[Node-B] ") && !strings.Contains(p.Name, "·离线") {
			sawOnlineProjB = true
		}
	}
	if !sawOffProjA || !sawOnlineProjB {
		t.Fatalf("expected [Node-A·离线] and [Node-B] projects, got %+v", offProj)
	}

	// Stop Node-B and restart Hub -> verify hub_routes.json persisted cleanly without .tmp.
	nodeB.Stack.Stop()
	restarted := RestartHubStack(t, hubStack, GatewayStackOptions{
		Headless:     true,
		HubSecret:    "s3-sec",
		ProbeTimeout: 300 * time.Millisecond,
		ListTimeout:  600 * time.Millisecond,
	})

	routesPath := filepath.Join(hubEnv.DataDir, "hub_routes.json")
	routesBytes, err := os.ReadFile(routesPath)
	if err != nil {
		t.Fatalf("read hub_routes.json: %v", err)
	}
	if _, err := os.Stat(routesPath + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("expected no leftover hub_routes.json.tmp, err=%v", err)
	}
	for _, must := range []string{"s3-cid-a", "term-s3a-1", "schedule-s3a-1", nodeA.NodeID} {
		if !strings.Contains(string(routesBytes), must) {
			t.Fatalf("expected %q persisted in hub_routes.json, got %s", must, string(routesBytes))
		}
	}

	// Reconnect both nodes onto restarted Hub.
	_ = StartLANNode(t, restarted, NodeStackOptions{Name: "Node-A", Env: envA, MockLS: lsA})
	_ = StartLANNode(t, restarted, NodeStackOptions{Name: "Node-B", Env: envB, MockLS: lsB})
	lsA.ResetRequests()
	lsB.ResetRequests()

	rc := restarted.NewClient()
	rc.Token = c.Token
	rc.DeviceID = c.DeviceID

	if code, body, err := rc.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage", map[string]any{
		"cascadeId": "s3-cid-a",
		"items":     []map[string]any{{"text": "after restart"}},
	}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("post-restart SendUserCascadeMessage failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := rc.DoJSON(http.MethodPost, "/gateway/terminal/input", map[string]any{
		"terminalId": "term-s3a-1",
		"input":      "ls\n",
	}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("post-restart /gateway/terminal/input failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := rc.DoJSON(http.MethodPost, "/gateway/automations/manage", map[string]any{
		"sidecarId": "schedule-s3a-1",
		"action":    "restart",
	}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("post-restart /gateway/automations/manage failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if resp, body, err := rc.Do(http.MethodGet, "/gateway/sidecar-ui/schedule-s3a-1/", nil, nil); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("post-restart /gateway/sidecar-ui/schedule-s3a-1/ failed: resp=%v err=%v body=%s", resp, err, string(body))
	}
	if len(lsA.RequestsFor("SendUserCascadeMessage")) != 1 || len(lsA.RequestsFor("SendTerminalInput")) != 1 || len(lsA.RequestsFor("ManageSidecar")) != 1 {
		t.Fatalf("expected Node-A LS to handle reloaded routes, got %+v", lsA.Requests())
	}
	if len(lsB.Requests()) != 0 {
		t.Fatalf("expected 0 probe/RPC requests on Node-B when using reloaded Node-A routes, got %+v", lsB.Requests())
	}
}

// S4: 6-Digit Confirmation-Code Hot Pairing + v1.3.0+ Multi-Node Control Plane (F1, F8, F10)
// Runs steps 1-6 before step 7 (/gateway/worktree/pr, awaiting proxy.go:1022 vs :1149 fix).
func TestTier4_S4_HotPairingAndV130ControlPlane(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:            hubEnv,
		Name:           "S4-Hub",
		Headless:       true,
		ListenLoopback: true,
		ProbeTimeout:   500 * time.Millisecond,
		ListTimeout:    1000 * time.Millisecond,
	})

	stdEnv := NewNodeEnv(t)
	gitDir := filepath.Join(stdEnv.WorkspaceRoot, "repo")
	s4InitGitRepo(t, gitDir)
	stdLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: gitDir, NodeTag: "s4std"})
	stdLS.AddCascade("s4-cid-a", "Hot Paired", gitDir, nil)

	var mu sync.Mutex
	var pairCode string
	std := StartStandaloneNode(t, NodeStackOptions{
		Name:              "S4-Standalone",
		Env:               stdEnv,
		MockLS:            stdLS,
		PassiveStandalone: true,
		OnPairPrompt: func(_, _, code string) {
			mu.Lock()
			pairCode = code
			mu.Unlock()
		},
	})

	roEnv := NewNodeEnv(t)
	roLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: roEnv.WorkspaceRoot, NodeTag: "s4ro"})
	roLS.AddCascade("s4-cid-b", "RO Chat", "", nil)
	nodeRO := StartLANNode(t, hubStack, NodeStackOptions{Name: "S4-LAN-RO", Env: roEnv, MockLS: roLS, ReadOnly: true})

	// Step 1: Pair admin client.
	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "S4-AdminPhone", "ios", false)

	// Step 2: /gateway/hub/pair/start
	var startResp hub.HubPairStartResult
	code, body, err := c.DoJSON(http.MethodPost, "/gateway/hub/pair/start", map[string]any{
		"target": std.Stack.URL(),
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

	// Step 3: /gateway/hub/pair/confirm
	var confirmResp struct {
		Status string         `json:"status"`
		Node   hub.NodeConfig `json:"node"`
	}
	code, body, err = c.DoJSON(http.MethodPost, "/gateway/hub/pair/confirm", map[string]any{
		"target":       std.Stack.URL(),
		"challenge_id": startResp.ChallengeID,
		"code":         captured,
		"name":         "S4-HotWorker",
	}, &confirmResp)
	if err != nil || code != http.StatusOK || confirmResp.Status != "ok" || confirmResp.Node.Token != "" || confirmResp.Node.ID != std.NodeID {
		t.Fatalf("POST /gateway/hub/pair/confirm failed: code=%d err=%v resp=%+v body=%s", code, err, confirmResp, string(body))
	}
	WaitForNodeOnline(t, hubStack, std.NodeID, false, 6*time.Second)

	// Step 4: Warm cascadeIndex.
	s4WarmCascadeIndex(t, c)

	// Step 5: Cascade permissions (RW vs ReadOnly).
	stdLS.ResetRequests()
	if code, body, err := c.DoJSON(http.MethodPost, "/gateway/cascade/permissions", map[string]any{
		"cascadeId": "s4-cid-a",
		"mode":      "strict",
	}, nil); err != nil || code != http.StatusOK || len(stdLS.RequestsFor("UpdateConversationAnnotations")) != 1 {
		t.Fatalf("POST /gateway/cascade/permissions on std failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := c.DoJSON(http.MethodGet, "/gateway/cascade/permissions?cascadeId=s4-cid-b", nil, nil); err != nil || code != http.StatusOK {
		t.Fatalf("GET /gateway/cascade/permissions on ReadOnly nodeRO failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := c.DoJSON(http.MethodPost, "/gateway/cascade/permissions", map[string]any{
		"cascadeId": "s4-cid-b",
		"mode":      "strict",
	}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 POST /gateway/cascade/permissions on ReadOnly nodeRO, got code=%d err=%v body=%s", code, err, string(body))
	}

	// Step 6: Config sync (workflow-templates, launchpad-shortcuts, model-preferences).
	if code, body, err := c.DoJSON(http.MethodPut, "/gateway/workflow-templates", map[string]any{
		"nodeId":    std.NodeID,
		"templates": []map[string]any{{"id": "s4_tpl", "title": "S4", "templatePrompt": "/workflow s4"}},
	}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("PUT /gateway/workflow-templates failed: code=%d err=%v body=%s", code, err, string(body))
	}
	var wfGet proxy.WorkflowTemplatesResponse
	if code, body, err := c.DoJSON(http.MethodGet, "/gateway/workflow-templates?node="+url.QueryEscape(std.NodeID), nil, &wfGet); err != nil || code != http.StatusOK || len(wfGet.Templates) != 1 || wfGet.Templates[0].ID != "s4_tpl" {
		t.Fatalf("GET /gateway/workflow-templates?node=std failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := c.DoJSON(http.MethodPut, "/gateway/workflow-templates", map[string]any{
		"nodeId":    nodeRO.NodeID,
		"templates": []map[string]any{},
	}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 PUT /gateway/workflow-templates on nodeRO, got code=%d err=%v body=%s", code, err, string(body))
	}

	if code, body, err := c.DoJSON(http.MethodPut, "/gateway/launchpad-shortcuts", map[string]any{
		"nodeId": std.NodeID,
		"items":  []map[string]any{{"kind": "slash", "ref": "plan", "title": "Plan"}},
	}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("PUT /gateway/launchpad-shortcuts failed: code=%d err=%v body=%s", code, err, string(body))
	}
	var lpGet proxy.LaunchpadShortcutsResponse
	if code, body, err := c.DoJSON(http.MethodGet, "/gateway/launchpad-shortcuts?node="+url.QueryEscape(std.NodeID), nil, &lpGet); err != nil || code != http.StatusOK || len(lpGet.Items) != 1 || lpGet.Items[0].Ref != "plan" {
		t.Fatalf("GET /gateway/launchpad-shortcuts?node=std failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := c.DoJSON(http.MethodPut, "/gateway/launchpad-shortcuts", map[string]any{
		"nodeId": nodeRO.NodeID,
		"items":  []map[string]any{},
	}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 PUT /gateway/launchpad-shortcuts on nodeRO, got code=%d err=%v body=%s", code, err, string(body))
	}

	if code, body, err := c.DoJSON(http.MethodPut, "/gateway/model-preferences", map[string]any{
		"nodeId":         std.NodeID,
		"account":        "test@example.com",
		"favoriteModel1": "MODEL_PLACEHOLDER_M318",
	}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("PUT /gateway/model-preferences failed: code=%d err=%v body=%s", code, err, string(body))
	}
	var mpGet proxy.ModelPreferencesResponse
	if code, body, err := c.DoJSON(http.MethodGet, "/gateway/model-preferences?node="+url.QueryEscape(std.NodeID)+"&account=test@example.com", nil, &mpGet); err != nil || code != http.StatusOK || mpGet.FavoriteModel1 != "MODEL_PLACEHOLDER_M318" {
		t.Fatalf("GET /gateway/model-preferences?node=std failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := c.DoJSON(http.MethodPut, "/gateway/model-preferences", map[string]any{
		"nodeId":         nodeRO.NodeID,
		"account":        "test@example.com",
		"favoriteModel1": "MODEL_PLACEHOLDER_M318",
	}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 PUT /gateway/model-preferences on nodeRO, got code=%d err=%v body=%s", code, err, string(body))
	}

	// Step 7: Worktree PR (unweakened assertion — awaits proxy.go:1022 vs :1149 shadowing fix).
	var prResp struct {
		OK    bool   `json:"ok"`
		PrURL string `json:"prUrl"`
	}
	code, body, err = c.DoJSON(http.MethodPost, "/gateway/worktree/pr", map[string]any{
		"cascadeId": "s4-cid-a",
		"title":     "feat: s4 pr",
	}, &prResp)
	if err != nil || code != http.StatusOK || !prResp.OK || prResp.PrURL != "https://github.com/org/repo/pull/1" {
		t.Fatalf("POST /gateway/worktree/pr failed (awaiting proxy.go:1022 vs :1149 fix): code=%d err=%v body=%s", code, err, string(body))
	}
}

// S5: Cross-Node /btw Side Question with Image/File/@Context + Multi-Slash Safeguard (F11, F12, F14)
func TestTier4_S5_CrossNodeBtwRichPayloadsAndRestart(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "S5-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "s5-sec",
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	lsA := NewMockLanguageServer(t, MockLSOptions{NodeTag: "s5a"})
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "S5-LAN-A", MockLS: lsA})

	tunEnv := NewNodeEnv(t)
	lsB := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: tunEnv.WorkspaceRoot, NodeTag: "s5b"})
	lsB.SlashCommands = []map[string]any{
		{"info": map[string]any{"name": "plan", "type": "SLASH_COMMAND_TYPE_SYSTEM", "modelFacingText": "<PLAN>"}, "title": "Plan"},
	}
	lsB.AddCascade("s5-parent-b", "S5 Parent", "", nil)
	_ = StartTunnelNode(t, hubStack, NodeStackOptions{Name: "S5-Tun-B", Env: tunEnv, MockLS: lsB})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "S5-Phone", "ios", false)
	s4WarmCascadeIndex(t, c)

	att1 := s4UploadAttachment(t, c, "s5-start.txt", []byte("s5 start att"), "text/plain")
	att2 := s4UploadAttachment(t, c, "s5-reply.txt", []byte("s5 reply att"), "text/plain")
	past := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	_ = os.Chtimes(att1.Path, past, past)
	_ = os.Chtimes(att2.Path, past, past)

	lsA.ResetRequests()
	lsB.ResetRequests()

	var startOut struct {
		CascadeID string `json:"cascadeId"`
	}
	code, body, err := c.DoJSON(http.MethodPost, "/gateway/btw/start", map[string]any{
		"parentCascadeId": "s5-parent-b",
		"question":        "Check plan and context",
		"attachments":     []map[string]any{{"id": att1.ID}},
		"media":           []map[string]any{{"inlineData": s4ValidPNGBase64(), "mimeType": "image/png"}},
		"contextItems": []map[string]any{
			{"type": "file", "path": "/repo/main.go"},
			{"type": "conversation", "cascadeId": "prev-chat"},
		},
		"slashCommands": []string{"btw", "plan"},
	}, &startOut)
	if err != nil || code != http.StatusOK || startOut.CascadeID == "" {
		t.Fatalf("POST /gateway/btw/start failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if st1, err := os.Stat(att1.Path); err != nil || !st1.ModTime().After(past.Add(30*time.Minute)) {
		t.Fatalf("expected att1 ModTime refreshed, err=%v", err)
	}
	startCalls := lsB.RequestsFor("StartCascade")
	msgCalls := lsB.RequestsFor("SendUserCascadeMessage")
	if len(startCalls) != 1 || !strings.Contains(string(startCalls[0].Body), "CORTEX_TRAJECTORY_TYPE_SIDE_QUESTION") || len(msgCalls) != 1 {
		t.Fatalf("expected 1 SIDE_QUESTION StartCascade + 1 SendUserCascadeMessage on lsB, got start=%d msg=%d", len(startCalls), len(msgCalls))
	}
	var msgBody map[string]any
	_ = json.Unmarshal(msgCalls[0].Body, &msgBody)
	if _, ok := msgBody["attachments"]; ok {
		t.Fatalf("expected raw attachments deleted before LS")
	}
	if _, ok := msgBody["contextItems"]; ok {
		t.Fatalf("expected raw contextItems deleted before LS")
	}
	if media, _ := msgBody["media"].([]any); len(media) < 1 {
		t.Fatalf("expected >=1 media items forwarded to LS, got %s", string(msgCalls[0].Body))
	}
	rawItems, _ := msgBody["items"].([]any)
	var items []map[string]any
	for _, it := range rawItems {
		if m, ok := it.(map[string]any); ok {
			items = append(items, m)
		}
	}
	if !s4ItemsContainModelFacingText(items, "<PLAN>") {
		t.Fatalf("expected <PLAN> modelFacingText in lsB SendUserCascadeMessage items: %+v", items)
	}
	rawMsg := string(msgCalls[0].Body)
	for _, must := range []string{"s5-start.txt", "file:///repo/main.go", "prev-chat"} {
		if !strings.Contains(rawMsg, must) {
			t.Fatalf("expected %q in lsB SendUserCascadeMessage: %s", must, rawMsg)
		}
	}
	if strings.Contains(rawMsg, `"name":"btw"`) {
		t.Fatalf("did not expect synthetic btw slashCommand in lsB payload: %s", rawMsg)
	}
	if len(lsA.RequestsFor("SendUserCascadeMessage")) != 0 {
		t.Fatalf("expected 0 SendUserCascadeMessage on lsA")
	}

	// Legacy /btw safeguard via SendUserCascadeMessage.
	lsB.ResetRequests()
	if code, body, err := c.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage", map[string]any{
		"cascadeId": "s5-parent-b",
		"items": []map[string]any{
			{"item": map[string]any{"slashCommand": map[string]any{"info": map[string]any{"name": "btw"}}}},
			{"item": map[string]any{"slashCommand": map[string]any{"info": map[string]any{"name": "plan"}}}},
			{"text": " leg"},
		},
		"contextItems": []map[string]any{{"type": "file", "path": "/repo/leg.go"}},
	}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("legacy /btw SendUserCascadeMessage failed: code=%d err=%v body=%s", code, err, string(body))
	}
	legStarts := lsB.RequestsFor("StartCascade")
	legMsgs := lsB.RequestsFor("SendUserCascadeMessage")
	if len(legStarts) != 1 || !strings.Contains(string(legStarts[0].Body), "CORTEX_TRAJECTORY_TYPE_SIDE_QUESTION") || len(legMsgs) != 1 {
		t.Fatalf("expected legacy /btw safeguard to spawn SIDE_QUESTION on lsB, got start=%d msg=%d", len(legStarts), len(legMsgs))
	}
	var legBodyMap map[string]any
	_ = json.Unmarshal(legMsgs[0].Body, &legBodyMap)
	var legItems []map[string]any
	if rawLeg, ok := legBodyMap["items"].([]any); ok {
		for _, it := range rawLeg {
			if m, ok := it.(map[string]any); ok {
				legItems = append(legItems, m)
			}
		}
	}
	if !s4ItemsContainModelFacingText(legItems, "<PLAN>") || !strings.Contains(string(legMsgs[0].Body), "file:///repo/leg.go") || strings.Contains(string(legMsgs[0].Body), `"name":"btw"`) {
		t.Fatalf("unexpected legacy /btw forwarded payload: %s", string(legMsgs[0].Body))
	}

	// /gateway/btw/reply with att2 + contextItems.
	lsB.ResetRequests()
	if code, body, err := c.DoJSON(http.MethodPost, "/gateway/btw/reply", map[string]any{
		"cascadeId":    startOut.CascadeID,
		"message":      "reply follow-up",
		"attachments":  []map[string]any{{"id": att2.ID}},
		"contextItems": []map[string]any{{"type": "dir", "path": "/repo/pkg"}},
	}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/btw/reply failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if st2, err := os.Stat(att2.Path); err != nil || !st2.ModTime().After(past.Add(30*time.Minute)) {
		t.Fatalf("expected att2 ModTime refreshed on btw/reply, err=%v", err)
	}
	repMsgs := lsB.RequestsFor("SendUserCascadeMessage")
	if len(repMsgs) != 1 || !strings.Contains(string(repMsgs[0].Body), "s5-reply.txt") || !strings.Contains(string(repMsgs[0].Body), "file:///repo/pkg") {
		t.Fatalf("expected s5-reply.txt and file:///repo/pkg on lsB, got %+v", repMsgs)
	}
	if len(lsA.RequestsFor("SendUserCascadeMessage")) != 0 {
		t.Fatalf("expected 0 SendUserCascadeMessage on lsA after btw/reply")
	}

	// Restart Hub -> verify /gateway/btw/list and /gateway/btw/reply route directly via reloaded hub_routes.json.
	restarted := RestartHubStack(t, hubStack, GatewayStackOptions{
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "s5-sec",
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})
	_ = StartLANNode(t, restarted, NodeStackOptions{Name: "S5-LAN-A", MockLS: lsA})
	_ = StartTunnelNode(t, restarted, NodeStackOptions{Name: "S5-Tun-B", Env: tunEnv, MockLS: lsB})

	rc := restarted.NewClient()
	rc.Token = c.Token
	rc.DeviceID = c.DeviceID
	lsA.ResetRequests()

	var listResp struct {
		Items []struct {
			CascadeID string `json:"cascadeId"`
		} `json:"items"`
	}
	if code, body, err := rc.DoJSON(http.MethodGet, "/gateway/btw/list?cascadeId=s5-parent-b", nil, &listResp); err != nil || code != http.StatusOK {
		t.Fatalf("post-restart GET /gateway/btw/list failed: code=%d err=%v body=%s", code, err, string(body))
	}
	var found bool
	for _, it := range listResp.Items {
		if it.CascadeID == startOut.CascadeID {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected %q in post-restart /gateway/btw/list, got %+v", startOut.CascadeID, listResp.Items)
	}

	if code, body, err := rc.DoJSON(http.MethodPost, "/gateway/btw/reply", map[string]any{
		"cascadeId": startOut.CascadeID,
		"message":   "post-restart",
	}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("post-restart POST /gateway/btw/reply failed: code=%d err=%v body=%s", code, err, string(body))
	}
	for _, method := range []string{"GetAllCascadeTrajectories", "GetCascadeTrajectory", "SendUserCascadeMessage"} {
		if len(lsA.RequestsFor(method)) != 0 {
			t.Fatalf("expected 0 %s on lsA after restart, got %d", method, len(lsA.RequestsFor(method)))
		}
	}
}

var s4S6Seq atomic.Int64

// S6: App Store Client Focus-Aware /gateway/slash-commands & ReadOnly Node (F8, F15)
func TestTier4_S6_FocusAwareSlashCommandsAndReadOnlyNode(t *testing.T) {
	seq := s4S6Seq.Add(1)
	ts := time.Now().UnixNano()
	cidA := fmt.Sprintf("s6-cid-a-%d-%d", ts, seq)
	cidB := fmt.Sprintf("s6-cid-b-%d-%d", ts, seq)
	t.Cleanup(func() {
		proxy.RemoveDeletedCascadeTombstone(cidA)
		proxy.RemoveDeletedCascadeTombstone(cidB)
	})

	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "S6-Hub",
		Headless:     true,
		ProbeTimeout: 500 * time.Millisecond,
		ListTimeout:  1000 * time.Millisecond,
	})

	lsA := NewMockLanguageServer(t, MockLSOptions{NodeTag: "s6a"})
	lsA.SlashCommands = []map[string]any{
		{"info": map[string]any{"name": "skill-a", "type": "SLASH_COMMAND_TYPE_SKILL"}, "title": "Skill A"},
	}
	lsA.AddCascade(cidA, "Chat A", "", nil)
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-A", MockLS: lsA})

	lsB := NewMockLanguageServer(t, MockLSOptions{NodeTag: "s6b"})
	lsB.SlashCommands = []map[string]any{
		{"info": map[string]any{"name": "skill-b", "type": "SLASH_COMMAND_TYPE_SKILL"}, "title": "Skill B"},
	}
	lsB.AddCascade(cidB, "Chat B", "", nil)
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-B", MockLS: lsB, ReadOnly: true})

	c1 := hubStack.NewClient()
	c1.PairViaSessionAndCode(t, hubEnv.AdminToken, "S6-AppStore-1", "ios", false)
	c1.ForwardedHeaders["X-Forwarded-For"] = "198.51.100.61"

	c2 := hubStack.NewClient()
	c2.PairViaSessionAndCode(t, hubEnv.AdminToken, "S6-Fresh-2", "android", false)
	c2.ForwardedHeaders["X-Forwarded-For"] = "198.51.100.62"

	s4WarmCascadeIndex(t, c1)

	// c1 opens cidB on ReadOnly Node-B -> establishes device focus on Node-B.
	if code, body, err := c1.DoJSON(http.MethodGet, "/gateway/cascade/messages?cascadeId="+cidB, nil, nil); err != nil || code != http.StatusOK {
		t.Fatalf("c1 open %s failed: code=%d err=%v body=%s", cidB, code, err, string(body))
	}

	// Unmodified App Store client c1 calls GET & POST /gateway/slash-commands with no cascadeId/nodeId.
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		var reqBody any
		if method == http.MethodPost {
			reqBody = map[string]any{}
		}
		var scResp proxy.SlashCommandsResponse
		code, body, err := c1.DoJSON(method, "/gateway/slash-commands", reqBody, &scResp)
		if err != nil || code != http.StatusOK {
			t.Fatalf("c1 %s /gateway/slash-commands on ReadOnly Node-B failed: code=%d err=%v body=%s", method, code, err, string(body))
		}
		if _, ok := s4HasSlashCommand(scResp.Commands, "skill-b"); !ok {
			t.Fatalf("c1 %s expected skill-b, got %+v", method, scResp.Commands)
		}
		if _, ok := s4HasSlashCommand(scResp.Commands, "skill-a"); ok {
			t.Fatalf("c1 %s did not expect skill-a while focused on Node-B", method)
		}
		if _, ok := s4HasSlashCommand(scResp.Commands, "workflow"); !ok {
			t.Fatalf("c1 %s expected workflow", method)
		}
		if _, ok := s4HasSlashCommand(scResp.Commands, "btw"); !ok {
			t.Fatalf("c1 %s expected btw", method)
		}
	}

	// Unfocused device c2 aggregates labeled skills from Node-A and Node-B + deduplicated workflow/btw.
	var aggResp proxy.SlashCommandsResponse
	if code, body, err := c2.DoJSON(http.MethodGet, "/gateway/slash-commands?refresh=1", nil, &aggResp); err != nil || code != http.StatusOK {
		t.Fatalf("c2 GET /gateway/slash-commands?refresh=1 failed: code=%d err=%v body=%s", code, err, string(body))
	}
	sA, okA := s4HasSlashCommand(aggResp.Commands, "skill-a")
	sB, okB := s4HasSlashCommand(aggResp.Commands, "skill-b")
	if !okA || !okB || !strings.Contains(sA.Title+sA.Description, "Node-A") || !strings.Contains(sB.Title+sB.Description, "Node-B") {
		t.Fatalf("expected labeled skill-a (Node-A) and skill-b (Node-B), got %+v", aggResp.Commands)
	}
	wfCount, btwCount := 0, 0
	for _, cmd := range aggResp.Commands {
		if cmd.Name == "workflow" {
			wfCount++
		} else if cmd.Name == "btw" {
			btwCount++
		}
	}
	if wfCount != 1 || btwCount != 1 {
		t.Fatalf("expected deduplicated workflow (%d) & btw (%d)", wfCount, btwCount)
	}

	// c1 switches focus to Node-A, verifies skill-a only, then deletes cidA to clear focus.
	if code, body, err := c1.DoJSON(http.MethodGet, "/gateway/cascade/messages?cascadeId="+cidA, nil, nil); err != nil || code != http.StatusOK {
		t.Fatalf("c1 open %s failed: code=%d err=%v body=%s", cidA, code, err, string(body))
	}
	var c1NodeA proxy.SlashCommandsResponse
	if code, body, err := c1.DoJSON(http.MethodGet, "/gateway/slash-commands", nil, &c1NodeA); err != nil || code != http.StatusOK {
		t.Fatalf("c1 slash-commands on Node-A failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if _, ok := s4HasSlashCommand(c1NodeA.Commands, "skill-a"); !ok {
		t.Fatalf("expected skill-a after switching focus to Node-A")
	}
	if _, ok := s4HasSlashCommand(c1NodeA.Commands, "skill-b"); ok {
		t.Fatalf("did not expect skill-b after switching focus to Node-A")
	}

	if code, body, err := c1.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/DeleteCascadeTrajectory", map[string]any{
		"cascadeId": cidA,
	}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("DeleteCascadeTrajectory(%s) failed: code=%d err=%v body=%s", cidA, code, err, string(body))
	}

	var c1AfterDel proxy.SlashCommandsResponse
	if code, body, err := c1.DoJSON(http.MethodGet, "/gateway/slash-commands", nil, &c1AfterDel); err != nil || code != http.StatusOK {
		t.Fatalf("c1 slash-commands after focus clear failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if _, ok := s4HasSlashCommand(c1AfterDel.Commands, "skill-a"); !ok {
		t.Fatalf("expected aggregated skill-a after focus clear, got %+v", c1AfterDel.Commands)
	}
	if _, ok := s4HasSlashCommand(c1AfterDel.Commands, "skill-b"); !ok {
		t.Fatalf("expected aggregated skill-b after focus clear, got %+v", c1AfterDel.Commands)
	}
}

// S7: High-Latency Public Tunnel Hidden Subagent Probe & Stop (F1, F7, F13)
func TestTier4_S7_HighLatencyTunnelHiddenSubagentProbeAndStop(t *testing.T) {
	// Proxy-free static LAN sibling avoids in-process proxy.trajFlights singleflight collision.
	var lanMu sync.Mutex
	var lanSendHits int
	lanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway/status":
			writeJSONResp(w, http.StatusOK, map[string]any{"status": "connected", "gatewayName": "A-LAN-Default"})
		case "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories":
			writeJSONResp(w, http.StatusOK, map[string]any{"trajectorySummaries": map[string]any{}})
		case "/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage":
			lanMu.Lock()
			lanSendHits++
			lanMu.Unlock()
			writeJSONResp(w, http.StatusOK, map[string]any{})
		default:
			writeJSONResp(w, http.StatusNotFound, map[string]any{"code": "not_found"})
		}
	}))
	t.Cleanup(lanSrv.Close)

	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "S7-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "s7-sec",
		StaticNodes:   []string{"a-lan-default=" + lanSrv.URL},
		ProbeTimeout:  800 * time.Millisecond,
		ListTimeout:   1500 * time.Millisecond,
	})
	WaitForNodeOnline(t, hubStack, "a-lan-default", false, 6*time.Second)

	tunEnv := NewNodeEnv(t)
	tunLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: tunEnv.WorkspaceRoot, NodeTag: "s7tun"})
	tunLS.AddCascade("s7-parent", "Parent Tun", "", nil)
	tunLS.AddHiddenSubagent("s7-sub-hidden", "s7-parent", "Hidden Slow Subagent", "")
	tunLS.AddSubagent("s7-sub-vis", "s7-parent", "Visible Subagent", "")
	tunLS.SetDelay("GetCascadeTrajectory", 2000*time.Millisecond)
	_ = StartTunnelNode(t, hubStack, NodeStackOptions{Name: "Z-Tun-Slow", Env: tunEnv, MockLS: tunLS})
	t.Cleanup(func() { tunLS.SetDelay("GetCascadeTrajectory", 0) })

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "S7-Phone", "ios", false)
	tunLS.ResetRequests()

	// Probe hidden subagent over 2.0s tunnel latency (>1.7s probeClient).
	code, body, err := c.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory", map[string]any{
		"cascadeId": "s7-sub-hidden",
	}, nil)
	if err != nil || code != http.StatusOK || !strings.Contains(string(body), "s7-sub-hidden") {
		t.Fatalf("expected 200 GetCascadeTrajectory for hidden tunnel subagent at 2.0s latency, got code=%d err=%v body=%s", code, err, string(body))
	}
	tunLS.SetDelay("GetCascadeTrajectory", 0)

	// Cached cascadeIndex routes /gateway/artifacts/snapshots to tunNode cleanly.
	if code, body, err := c.DoJSON(http.MethodGet, "/gateway/artifacts/snapshots?cascadeId=s7-sub-hidden", nil, nil); err != nil || code != http.StatusOK {
		t.Fatalf("GET /gateway/artifacts/snapshots for s7-sub-hidden failed: code=%d err=%v body=%s", code, err, string(body))
	}

	// Fail-closed unknown cascadeId (0 SendUserCascadeMessage hits on either node).
	lanMu.Lock()
	lanSendHits = 0
	lanMu.Unlock()
	tunLS.ResetRequests()
	if code, body, err := c.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage", map[string]any{
		"cascadeId": "s7-unknown-999",
		"items":     []map[string]any{{"text": "never"}},
	}, nil); err != nil || (code != http.StatusNotFound && code != http.StatusServiceUnavailable) {
		t.Fatalf("expected 404/503 fail-closed for s7-unknown-999, got code=%d err=%v body=%s", code, err, string(body))
	}
	lanMu.Lock()
	gotLanSend := lanSendHits
	lanMu.Unlock()
	if gotLanSend != 0 || len(tunLS.RequestsFor("SendUserCascadeMessage")) != 0 {
		t.Fatalf("expected 0 SendUserCascadeMessage calls on unknown cascadeId")
	}

	// Stop visible subagent on tunnel node.
	var stopResp struct {
		Success bool     `json:"success"`
		Stopped []string `json:"stopped"`
	}
	code, body, err = c.DoJSON(http.MethodPost, "/gateway/subagent/stop", map[string]any{
		"conversationId": "s7-sub-vis",
	}, &stopResp)
	if err != nil || code != http.StatusOK || !stopResp.Success || len(stopResp.Stopped) != 1 || stopResp.Stopped[0] != "s7-sub-vis" {
		t.Fatalf("POST /gateway/subagent/stop failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if len(tunLS.RequestsFor("ForceStopCascadeTree")) != 1 {
		t.Fatalf("expected 1 ForceStopCascadeTree on tunLS, got %d", len(tunLS.RequestsFor("ForceStopCascadeTree")))
	}
}

// S8: ReadOnly-Default Hub + APNs Redacted Push with KeepLabel (F8, F9)
// Verifies BOTH Node-side MGY_PUSH_REDACT=1 NotifyAction relay KeepLabel gating
// AND unredacted /api/v1/hub/internal/event DispatchForwardedPush redaction (open bug).
func TestTier4_S8_ReadOnlyDefaultAndAPNsRedactedPushWithKeepLabel(t *testing.T) {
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
			roCreds, err := hub.LoadOrCreateNodeCredentials(roEnv.DataDir, "S8-Node-RO")
			if err != nil {
				t.Fatalf("LoadOrCreateNodeCredentials ro: %v", err)
			}
			rwCreds, err := hub.LoadOrCreateNodeCredentials(rwEnv.DataDir, "S8-Node-RW")
			if err != nil {
				t.Fatalf("LoadOrCreateNodeCredentials rw: %v", err)
			}

			hubStack := StartHubStack(t, GatewayStackOptions{
				Env:                 hubEnv,
				Name:                "S8-WorkHub",
				Headless:            true,
				HubSecret:           "s8-sec",
				ReadOnlyDefault:     roCreds.NodeID,
				WriteDefault:        rwCreds.NodeID,
				APNsRelayURL:        apns.Server.URL,
				LiveActivityPush:    true,
				PushRedact:          true,
				PushRedactKeepLabel: keep,
			})

			lsRO := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: roEnv.WorkspaceRoot, NodeTag: "s8ro"})
			lsRW := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: rwEnv.WorkspaceRoot, NodeTag: "s8rw"})
			nodeRO := StartLANNode(t, hubStack, NodeStackOptions{Name: "S8-Node-RO", Env: roEnv, MockLS: lsRO, ReadOnly: true})
			_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "S8-Node-RW", Env: rwEnv, MockLS: lsRW, ReadOnly: false})

			c := hubStack.NewClient()
			pr := c.PairViaSessionAndCode(t, hubEnv.AdminToken, "S8-Phone", "ios", false)
			for _, tok := range []struct {
				tokType string
				hexTok  string
			}{
				{"alert", strings.Repeat("aa", 32)},
				{"live_activity_start", strings.Repeat("bb", 32)},
			} {
				if code, body, err := c.DoJSON(http.MethodPost, "/api/v1/device/push-token", map[string]any{
					"platform":                "ios",
					"token_type":              tok.tokType,
					"token":                   tok.hexTok,
					"device_id":               pr.DeviceID,
					"notifications_enabled":   true,
					"live_activities_enabled": true,
					"show_gateway_label":      true,
					"gateway_label":           "S8-WorkHub",
				}, nil); err != nil || code != http.StatusOK {
					t.Fatalf("register %s token failed: code=%d err=%v body=%s", tok.tokType, code, err, string(body))
				}
			}

			// Default split + ReadOnly enforcement.
			lsRO.ResetRequests()
			lsRW.ResetRequests()
			if code, body, err := c.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectorySteps", map[string]any{}, nil); err != nil || code != http.StatusOK {
				t.Fatalf("unscoped read failed: code=%d err=%v body=%s", code, err, string(body))
			}
			if len(lsRO.RequestsFor("GetCascadeTrajectorySteps")) != 1 || len(lsRW.RequestsFor("GetCascadeTrajectorySteps")) != 0 {
				t.Fatalf("expected unscoped read routed to S8-Node-RO only")
			}

			if code, body, err := c.DoJSON(http.MethodPost, "/gateway/terminal/create", map[string]any{}, nil); err != nil || code != http.StatusOK {
				t.Fatalf("unscoped write failed: code=%d err=%v body=%s", code, err, string(body))
			}
			if len(lsRW.RequestsFor("CreateTerminal")) != 1 || len(lsRO.RequestsFor("CreateTerminal")) != 0 {
				t.Fatalf("expected unscoped write routed to S8-Node-RW only")
			}

			lsRO.ResetRequests()
			if code, body, err := c.DoJSON(http.MethodPost, "/gateway/terminal/create?node="+url.QueryEscape(nodeRO.NodeID), map[string]any{}, nil); err != nil || code != http.StatusForbidden {
				t.Fatalf("expected 403 explicit write on ReadOnly node, got code=%d err=%v body=%s", code, err, string(body))
			}
			if len(lsRO.RequestsFor("CreateTerminal")) != 0 {
				t.Fatalf("expected 0 CreateTerminal on ReadOnly node")
			}

			// Sub-check A (Node-side MGY_PUSH_REDACT=1 -> NotifyAction relay -> Hub KeepLabel gating).
			t.Run("NodeSideRedactedRelayKeepLabel", func(t *testing.T) {
				apns.Reset()
				if err := nodeRO.Stack.Notifier.NotifyAction("s8-cid-node", "Confidential Node Repo", &proxy.PendingInteraction{
					Type:      "run_command",
					StepIndex: 1,
					Target:    "cat /etc/shadow",
				}); err != nil {
					t.Fatalf("nodeRO NotifyAction: %v", err)
				}
				if !s4PollCondition(3*time.Second, 20*time.Millisecond, func() bool { return len(apns.Alerts()) > 0 }) {
					t.Fatalf("timed out waiting for node-relayed APNs alert")
				}
				alert := apns.Alerts()[0]
				if strings.Contains(alert.Title, "Confidential") || strings.Contains(alert.Body, "shadow") {
					t.Fatalf("expected Node-side redacted push, got title=%q body=%q", alert.Title, alert.Body)
				}
				if keep {
					if alert.Subtitle != "S8-WorkHub" {
						t.Fatalf("expected Subtitle=S8-WorkHub with KeepLabel=true, got %q", alert.Subtitle)
					}
				} else {
					if alert.Subtitle != "" {
						t.Fatalf("expected empty Subtitle with KeepLabel=false, got %q", alert.Subtitle)
					}
				}
			})

			// Sub-check B (Unredacted /api/v1/hub/internal/event -> DispatchForwardedPush Hub redaction, catches open bug).
			t.Run("HubDispatchForwardedPushRedaction", func(t *testing.T) {
				apns.Reset()
				var regResp hub.RegisterNodeResponse
				if code, body, err := c.DoJSON(http.MethodPost, "/api/v1/hub/register", hub.RegisterNodeRequest{
					NodeID:    "s8-fwd-node",
					Name:      "S8-FwdNode",
					Transport: "tunnel",
					Secret:    "s8-sec",
				}, &regResp); err != nil || code != http.StatusOK {
					t.Fatalf("register s8-fwd-node failed: code=%d err=%v body=%s", code, err, string(body))
				}

				if code, body, err := c.DoJSON(http.MethodPost, "/api/v1/hub/internal/event", hub.NodeEventPayload{
					NodeID:    regResp.NodeID,
					NodeName:  "S8-FwdNode",
					Type:      "push",
					CascadeID: "s8-cid-1",
					Title:     "Confidential Secret Repo",
					Body:      "Sensitive command output",
				}, nil, map[string]string{hub.HeaderHubToken: regResp.NodeToken}); err != nil || code != http.StatusOK {
					t.Fatalf("internal/event push failed: code=%d err=%v body=%s", code, err, string(body))
				}

				if code, body, err := c.DoJSON(http.MethodPost, "/api/v1/hub/internal/event", hub.NodeEventPayload{
					NodeID:    regResp.NodeID,
					NodeName:  "S8-FwdNode",
					Type:      "live_activity",
					CascadeID: "s8-cid-1",
					Details: &proxy.TrajectoryDetails{
						CascadeID: "s8-cid-1",
						Title:     "Confidential Secret Repo",
						Status:    "CASCADE_RUN_STATUS_RUNNING",
					},
				}, nil, map[string]string{hub.HeaderHubToken: regResp.NodeToken}); err != nil || code != http.StatusOK {
					t.Fatalf("internal/event live_activity failed: code=%d err=%v body=%s", code, err, string(body))
				}

				if !s4PollCondition(3*time.Second, 20*time.Millisecond, func() bool {
					return len(apns.Alerts()) > 0 && len(apns.LiveActivities()) > 0
				}) {
					t.Fatalf("timed out waiting for forwarded APNs alert & LiveActivity")
				}
				alert := apns.Alerts()[0]
				la := apns.LiveActivities()[0]
				if keep {
					if alert.Subtitle != "S8-WorkHub" {
						t.Fatalf("expected Subtitle=S8-WorkHub, got %q", alert.Subtitle)
					}
					if la.Attributes == nil || la.Attributes.GatewayLabel != "S8-WorkHub" {
						t.Fatalf("expected GatewayLabel=S8-WorkHub, got %+v", la.Attributes)
					}
				} else {
					if alert.Subtitle != "" {
						t.Fatalf("expected empty Subtitle, got %q", alert.Subtitle)
					}
					if la.Attributes != nil && la.Attributes.GatewayLabel != "" {
						t.Fatalf("expected empty GatewayLabel, got %q", la.Attributes.GatewayLabel)
					}
				}
				if strings.Contains(alert.Title, "Confidential") || strings.Contains(alert.Body, "Sensitive") {
					t.Fatalf("expected Hub DispatchForwardedPush to redact forwarded push Title/Body under MGY_PUSH_REDACT=1 (awaiting router.go:1212/notifier.go:477 fix), got title=%q body=%q", alert.Title, alert.Body)
				}
				if strings.Contains(la.ContentState.ConversationTitle, "Confidential") {
					t.Fatalf("expected forwarded LiveActivity ConversationTitle redacted, got %+v", la.ContentState)
				}
			})
		})
	}
}

// S9: Async Git Clone + Cancel + Local Dir Browse/Mkdir Under Policy (F6, F7, F8)
func TestTier4_S9_AsyncGitCloneCancelAndFSMkdirPolicy(t *testing.T) {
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
		Name:      "S9-Hub",
		Headless:  true,
		HubSecret: "s9-sec",
	})

	nodeAEnv := NewNodeEnv(t)
	lsA := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeAEnv.WorkspaceRoot, NodeTag: "s9a"})
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-A", Env: nodeAEnv, MockLS: lsA})

	nodeBEnv := NewNodeEnv(t)
	secretDir := filepath.Join(nodeBEnv.WorkspaceRoot, "secret")
	publicDir := filepath.Join(nodeBEnv.WorkspaceRoot, "public")
	_ = os.MkdirAll(secretDir, 0o755)
	_ = os.MkdirAll(publicDir, 0o755)
	lsB := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeBEnv.WorkspaceRoot, NodeTag: "s9b"})
	nodeB := StartLANNode(t, hubStack, NodeStackOptions{Name: "Node-B", Env: nodeBEnv, MockLS: lsB, DenyPaths: []string{secretDir}})

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "S9-Phone", "ios", false)
	lsA.ResetRequests()

	// Browse Node-B root via EncodeNodePath.
	var dirsOut struct {
		CurrentPath string `json:"currentPath"`
		Entries     []struct {
			Name string `json:"name"`
		} `json:"entries"`
	}
	code, body, err := c.DoJSON(http.MethodGet, "/gateway/fs/dirs?path="+url.QueryEscape(hub.EncodeNodePath(nodeB.NodeID, nodeBEnv.WorkspaceRoot)), nil, &dirsOut)
	if err != nil || code != http.StatusOK || strings.Contains(dirsOut.CurrentPath, "["+nodeB.NodeID+"]") {
		t.Fatalf("GET /gateway/fs/dirs failed: code=%d err=%v body=%s", code, err, string(body))
	}
	var sawPublic, sawSecret bool
	for _, e := range dirsOut.Entries {
		if e.Name == "public" {
			sawPublic = true
		} else if e.Name == "secret" {
			sawSecret = true
		}
	}
	if !sawPublic || sawSecret {
		t.Fatalf("expected public visible and denied secret directory hidden, got %+v", dirsOut.Entries)
	}

	// Create dir inside publicDir via EncodeNodePath.
	if code, body, err := c.DoJSON(http.MethodPost, "/gateway/fs/mkdir", map[string]any{
		"parentPath": hub.EncodeNodePath(nodeB.NodeID, publicDir),
		"name":       "s9-sub",
	}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/fs/mkdir failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if fi, err := os.Stat(filepath.Join(publicDir, "s9-sub")); err != nil || !fi.IsDir() {
		t.Fatalf("expected s9-sub created on disk, err=%v", err)
	}

	// DenyPaths rejections on Node-B.
	if code, body, err := c.DoJSON(http.MethodGet, "/gateway/fs/dirs?node="+url.QueryEscape(nodeB.NodeID)+"&path="+url.QueryEscape(secretDir), nil, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 fs/dirs on secretDir, got code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := c.DoJSON(http.MethodPost, "/gateway/fs/mkdir", map[string]any{
		"nodeId": nodeB.NodeID, "parentPath": secretDir, "name": "blocked",
	}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 fs/mkdir on secretDir, got code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := c.DoJSON(http.MethodPost, "/gateway/projects/clone", map[string]any{
		"nodeId": nodeB.NodeID, "repoSlug": "e2e/blocked", "parentDir": secretDir, "async": true,
	}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 clone on secretDir, got code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := c.DoJSON(http.MethodPost, "/gateway/projects/clone", map[string]any{
		"nodeId": nodeB.NodeID, "repoSlug": "org/secret", "parentDir": nodeBEnv.WorkspaceRoot, "async": true,
	}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 clone targeting computed secretDir, got code=%d err=%v body=%s", code, err, string(body))
	}

	// Async clone -> status=cloning -> cancel.
	var cloneResp struct {
		JobID string `json:"jobId"`
	}
	if code, body, err := c.DoJSON(http.MethodPost, "/gateway/projects/clone", map[string]any{
		"repoSlug":  "e2e/slow-repo",
		"parentDir": hub.EncodeNodePath(nodeB.NodeID, publicDir),
		"async":     true,
	}, &cloneResp); err != nil || code != http.StatusOK || cloneResp.JobID == "" {
		t.Fatalf("POST /gateway/projects/clone failed: code=%d err=%v body=%s", code, err, string(body))
	}

	var stResp proxy.CloneJobStatusResponse
	if code, body, err := c.DoJSON(http.MethodGet, "/gateway/projects/clone/status?jobId="+url.QueryEscape(cloneResp.JobID), nil, &stResp); err != nil || code != http.StatusOK || stResp.Status != "cloning" {
		t.Fatalf("expected status=cloning, got code=%d err=%v st=%+v body=%s", code, err, stResp, string(body))
	}

	var cancelResp proxy.CloneJobStatusResponse
	if code, body, err := c.DoJSON(http.MethodPost, "/gateway/projects/clone/cancel", map[string]any{
		"jobId": cloneResp.JobID,
	}, &cancelResp); err != nil || code != http.StatusOK || cancelResp.Status != "cancelled" || cancelResp.OK {
		t.Fatalf("expected cancelled job status with ok=false, got code=%d err=%v cancel=%+v body=%s", code, err, cancelResp, string(body))
	}

	if len(lsA.RequestsFor("CloneGitHubRepo")) != 0 || len(lsA.RequestsFor("/gateway/fs/")) != 0 {
		t.Fatalf("expected 0 fs/clone hits on Node-A, got %+v", lsA.Requests())
	}
}

// S10: WS Bridge Voice & Connect-WS Over Reverse Proxy + Tunnel (F1, F4, F9)
func TestTier4_S10_WSBridgeVoiceAndConnectWSOverProxyAndTunnel(t *testing.T) {
	t.Setenv("MULTIGRAVITY_ALLOWED_ORIGINS", "https://voice-proxy.example.com:443")

	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "S10-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "s10-sec",
	})

	// Node 1: full-stack Proxy -> MockLS over TLS + yamux tunnel.
	tunEnv := NewNodeEnv(t)
	tunLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: tunEnv.WorkspaceRoot, NodeTag: "s10v"})
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "S10-Tun-Voice", Env: tunEnv, MockLS: tunLS})

	// Node 2: WS spy server behind tunnel node to inspect Hub bridgeWSToNode header forwarding & stripping.
	var spyMu sync.Mutex
	var capVoiceHdrs, capConnHdrs http.Header
	var capConnQuery string
	upgrader := websocket.Upgrader{
		CheckOrigin:  func(r *http.Request) bool { return true },
		Subprotocols: []string{"jetski-voice-proto"},
	}
	spySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway/status":
			writeJSONResp(w, http.StatusOK, map[string]any{"status": "connected", "gatewayName": "S10-Tun-Spy"})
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
		case "/connect-websocket":
			spyMu.Lock()
			capConnHdrs = r.Header.Clone()
			capConnQuery = r.URL.RawQuery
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
	spyLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: spyEnv.WorkspaceRoot, NodeTag: "s10spy"})
	spyStack := StartNodeStack(t, GatewayStackOptions{
		Env:    spyEnv,
		Name:   "S10-Tun-Spy",
		MockLS: spyLS,
		NodeAgentOpts: &hub.NodeAgentOptions{
			DataDir:            spyEnv.DataDir,
			NodeName:           "S10-Tun-Spy",
			HubURL:             hubStack.URL(),
			HubSecret:          "s10-sec",
			UseTunnel:          true,
			InsecureSkipVerify: true,
			DisableDiscovery:   true,
			LocalTarget:        strings.TrimPrefix(spySrv.URL, "http://"),
		},
	})
	spyNodeID := spyStack.NodeAgent.NodeID()
	WaitForNodeOnline(t, hubStack, spyNodeID, true, 8*time.Second)

	c := hubStack.NewClient()
	c.PairViaSessionAndCode(t, hubEnv.AdminToken, "S10-Phone", "ios", false)
	c.OriginHeader = "https://voice-proxy.example.com" // implicit :443 matches :443 in MULTIGRAVITY_ALLOWED_ORIGINS
	c.AcceptLanguage = "ja-JP"

	// Full-stack Proxy -> MockLS over yamux tunnel.
	vConn, _, err := c.DialWS("/voice/ws?node="+url.QueryEscape(tunNode.NodeID), []string{"jetski-voice-proto"}, nil)
	if err != nil {
		t.Fatalf("DialWS /voice/ws on tunNode failed: %v", err)
	}
	if vConn.Subprotocol() != "jetski-voice-proto" {
		_ = vConn.Close()
		t.Fatalf("expected jetski-voice-proto, got %q", vConn.Subprotocol())
	}
	_ = vConn.WriteMessage(websocket.BinaryMessage, []byte("voice-s10"))
	mt, msg, err := vConn.ReadMessage()
	_ = vConn.Close()
	if err != nil || mt != websocket.BinaryMessage || string(msg) != "voice-s10" {
		t.Fatalf("expected voice-s10 binary echo, got mt=%d msg=%q err=%v", mt, string(msg), err)
	}

	cConn, _, err := c.DialWS("/connect-websocket?node="+url.QueryEscape(tunNode.NodeID), nil, nil)
	if err != nil {
		t.Fatalf("DialWS /connect-websocket on tunNode failed: %v", err)
	}
	_ = cConn.WriteMessage(websocket.TextMessage, []byte("conn-s10"))
	mt, msg, err = cConn.ReadMessage()
	_ = cConn.Close()
	if err != nil || mt != websocket.TextMessage || string(msg) != "conn-s10" {
		t.Fatalf("expected conn-s10 text echo, got mt=%d msg=%q err=%v", mt, string(msg), err)
	}

	// WS bridge header inspection over yamux tunnel via ws-ticket.
	var tkResp struct {
		Ticket string `json:"ticket"`
	}
	if code, body, err := c.DoJSON(http.MethodPost, "/api/v1/auth/ws-ticket", map[string]any{}, &tkResp); err != nil || code != http.StatusOK || tkResp.Ticket == "" {
		t.Fatalf("POST /api/v1/auth/ws-ticket failed: code=%d err=%v body=%s", code, err, string(body))
	}
	wc := c.Clone()
	wc.Token = ""
	wc.ForwardedHeaders["X-Forwarded-For"] = "203.0.113.44"
	wc.ForwardedHeaders["Cookie"] = "session=secret-cookie"

	svConn, _, err := wc.DialWS("/voice/ws?node="+url.QueryEscape(spyNodeID)+"&ticket="+url.QueryEscape(tkResp.Ticket), []string{"jetski-voice-proto"}, nil)
	if err != nil {
		t.Fatalf("DialWS /voice/ws on spyNode failed: %v", err)
	}
	_ = svConn.WriteMessage(websocket.BinaryMessage, []byte("spy-v"))
	_, msg, err = svConn.ReadMessage()
	_ = svConn.Close()
	if err != nil || string(msg) != "spy-v" {
		t.Fatalf("spy /voice/ws echo failed: msg=%q err=%v", string(msg), err)
	}

	if code, body, err := c.DoJSON(http.MethodPost, "/api/v1/auth/ws-ticket", map[string]any{}, &tkResp); err != nil || code != http.StatusOK || tkResp.Ticket == "" {
		t.Fatalf("second POST /api/v1/auth/ws-ticket failed: code=%d err=%v body=%s", code, err, string(body))
	}
	scConn, _, err := wc.DialWS("/connect-websocket?node="+url.QueryEscape(spyNodeID)+"&ticket="+url.QueryEscape(tkResp.Ticket)+"&keep=1", nil, nil)
	if err != nil {
		t.Fatalf("DialWS /connect-websocket on spyNode failed: %v", err)
	}
	_ = scConn.WriteMessage(websocket.TextMessage, []byte("spy-c"))
	_, msg, err = scConn.ReadMessage()
	_ = scConn.Close()
	if err != nil || string(msg) != "spy-c" {
		t.Fatalf("spy /connect-websocket echo failed: msg=%q err=%v", string(msg), err)
	}

	spyMu.Lock()
	vh := capVoiceHdrs.Clone()
	ch := capConnHdrs.Clone()
	cq := capConnQuery
	spyMu.Unlock()

	if vh.Get("Accept-Language") != "ja-JP" || vh.Get("Sec-WebSocket-Protocol") != "jetski-voice-proto" || vh.Get(hub.HeaderHubForwarded) != "1" {
		t.Fatalf("unexpected /voice/ws forwarded headers on spyNode: %+v", vh)
	}
	if vh.Get("Origin") != "" || vh.Get("Cookie") != "" || vh.Get("X-Forwarded-For") != "" {
		t.Fatalf("expected Origin/Cookie/X-Forwarded-For stripped on /voice/ws forward, got %+v", vh)
	}
	if ch.Get("Accept-Language") != "ja-JP" || cq != "keep=1" {
		t.Fatalf("unexpected /connect-websocket headers/query on spyNode: hdrs=%+v query=%q", ch, cq)
	}
	if ch.Get("Origin") != "" || ch.Get("Cookie") != "" || ch.Get("X-Forwarded-For") != "" {
		t.Fatalf("expected Origin/Cookie/X-Forwarded-For stripped on /connect-websocket forward, got %+v", ch)
	}

	// Negative Origin rejection over tunnel.
	tunLS.ResetRequests()
	evilConn, evilResp, evilErr := c.DialWS("/voice/ws?node="+url.QueryEscape(tunNode.NodeID), []string{"jetski-voice-proto"}, map[string]string{
		"Origin": "https://evil.example.com",
	})
	if evilConn != nil {
		_ = evilConn.Close()
	}
	if evilErr == nil || evilResp == nil || evilResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for untrusted Origin on tunnel /voice/ws, got err=%v resp=%v", evilErr, evilResp)
	}
	_ = evilResp.Body.Close()
	if len(tunLS.RequestsFor("/voice/ws")) != 0 {
		t.Fatalf("expected 0 /voice/ws hits on tunLS after Origin rejection")
	}
}
