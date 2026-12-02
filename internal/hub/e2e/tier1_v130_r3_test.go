package e2e_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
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
	"testing"
	"time"

	"antigravity-mobile/internal/hub"
	"antigravity-mobile/internal/proxy"
)

// =========================================================================
// Shared E2E-M3 Opaque-Box Helpers (all prefixed with m3)
// =========================================================================

func m3ValidPNG() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x * 16), G: uint8(y * 16), B: 180, A: 255})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func m3ValidPNGBase64() string {
	return base64.StdEncoding.EncodeToString(m3ValidPNG())
}

func m3WarmCascadeIndex(t *testing.T, client *Client) map[string]any {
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

func m3UploadAttachment(t *testing.T, client *Client, filename string, data []byte, contentType, rawQuery string) proxy.Attachment {
	t.Helper()
	path := "/api/v1/attachments"
	if rawQuery != "" {
		path += "?" + strings.TrimPrefix(rawQuery, "?")
	}
	if contentType == "" {
		contentType = "text/plain"
	}
	resp, body, err := client.Do(http.MethodPost, path, data, map[string]string{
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

func m3WriteCachedUpdateVersion(t *testing.T, dataDir, latestTag string) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{
		"checked_at": time.Now().UTC().Format(time.RFC3339Nano),
		"latest_tag": latestTag,
	})
	if err := os.WriteFile(filepath.Join(dataDir, "update_check.json"), payload, 0600); err != nil {
		t.Fatalf("write update_check.json: %v", err)
	}
}

func m3ExtractSendUserMessage(t *testing.T, req RecordedLSRequest) (string, map[string]any, []map[string]any) {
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

func m3InitGitRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatalf("mkdir git repo %s: %v", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# E2E Repo\n"), 0644); err != nil {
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

func m3PollCondition(timeout, interval time.Duration, fn func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return true
		}
		time.Sleep(interval)
	}
	return fn()
}

func m3AssertNoLSRequests(t *testing.T, ls *MockLanguageServer, label string, methods ...string) {
	t.Helper()
	for _, m := range methods {
		if got := ls.RequestsFor(m); len(got) != 0 {
			t.Fatalf("%s: expected 0 %s requests, got %d (%s)", label, m, len(got), string(got[0].Body))
		}
	}
}

func m3NewOpenAIMockServer(t *testing.T, modelIDs ...string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/models") {
			http.NotFound(w, r)
			return
		}
		data := make([]map[string]any, 0, len(modelIDs))
		for _, id := range modelIDs {
			data = append(data, map[string]any{"id": id})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func m3HasSlashCommandNamed(cmds []proxy.SlashCommandOption, name string) (proxy.SlashCommandOption, bool) {
	for _, c := range cmds {
		if c.Name == name {
			return c, true
		}
	}
	return proxy.SlashCommandOption{}, false
}

func m3ItemsContainModelFacingText(items []map[string]any, substr string) bool {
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

func m3SeedTwoTurnSteps(ls *MockLanguageServer, cascadeID string) {
	steps := []map[string]any{
		{
			"type":   "CORTEX_STEP_TYPE_USER_INPUT",
			"status": "CORTEX_STEP_STATUS_DONE",
			"userInput": map[string]any{
				"items": []map[string]any{{"text": "Turn 1 user"}},
			},
		},
		{
			"type":   "CORTEX_STEP_TYPE_PLANNER_RESPONSE",
			"status": "CORTEX_STEP_STATUS_DONE",
			"plannerResponse": map[string]any{
				"response": "Turn 1 assistant",
			},
		},
		{
			"type":   "CORTEX_STEP_TYPE_USER_INPUT",
			"status": "CORTEX_STEP_STATUS_DONE",
			"userInput": map[string]any{
				"items": []map[string]any{{"text": "Turn 2 user"}},
			},
		},
		{
			"type":   "CORTEX_STEP_TYPE_PLANNER_RESPONSE",
			"status": "CORTEX_STEP_STATUS_DONE",
			"plannerResponse": map[string]any{
				"response": "Turn 2 assistant",
			},
		},
	}
	ls.Steps[cascadeID] = steps
	if det, ok := ls.TrajectoryDetails[cascadeID]; ok {
		if traj, ok := det["trajectory"].(map[string]any); ok {
			traj["steps"] = steps
		}
		det["numTotalSteps"] = len(steps)
	}
}

// =========================================================================
// Feature F10 (Tier 1): v1.3.0+ Multi-Node / Policy / Tunnel Adaptation
// =========================================================================

func TestTier1_F10_HotPairingSixDigitCode(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:            hubEnv,
		Name:           "HotPair-Hub",
		Headless:       true,
		ListenLoopback: true,
		ProbeTimeout:   500 * time.Millisecond,
		ListTimeout:    1000 * time.Millisecond,
	})

	var mu sync.Mutex
	var capturedCode string
	stdEnv := NewNodeEnv(t)
	stdLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: stdEnv.WorkspaceRoot, NodeTag: "std"})
	stdLS.AddCascade("cid-hotpair-1", "Hot Paired Session", "", nil)
	std := StartStandaloneNode(t, NodeStackOptions{
		Name:              "Standalone-Worker",
		Env:               stdEnv,
		MockLS:            stdLS,
		PassiveStandalone: true,
		OnPairPrompt: func(hubName, requesterIP, code string) {
			mu.Lock()
			capturedCode = code
			mu.Unlock()
		},
	})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "AdminPhone", "ios", false)

	var startResp hub.HubPairStartResult
	code, body, err := client.DoJSON(http.MethodPost, "/gateway/hub/pair/start", map[string]any{
		"target": std.Stack.URL(),
	}, &startResp)
	if err != nil || code != http.StatusOK || startResp.ChallengeID == "" {
		t.Fatalf("POST /gateway/hub/pair/start failed: code=%d err=%v body=%s", code, err, string(body))
	}

	mu.Lock()
	pairCode := capturedCode
	mu.Unlock()
	if len(pairCode) != 6 {
		t.Fatalf("expected 6-char confirmation code from OnPairPrompt, got %q", pairCode)
	}

	var confirmResp struct {
		Status string         `json:"status"`
		Node   hub.NodeConfig `json:"node"`
	}
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/hub/pair/confirm", map[string]any{
		"target":       std.Stack.URL(),
		"challenge_id": startResp.ChallengeID,
		"code":         pairCode,
		"name":         "HotPaired-Worker",
	}, &confirmResp)
	if err != nil || code != http.StatusOK || confirmResp.Status != "ok" {
		t.Fatalf("POST /gateway/hub/pair/confirm failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if confirmResp.Node.Token != "" {
		t.Fatalf("expected node token redacted in /gateway/hub/pair/confirm response, got %q", confirmResp.Node.Token)
	}
	if confirmResp.Node.ID != std.NodeID {
		t.Fatalf("expected node ID %q, got %q", std.NodeID, confirmResp.Node.ID)
	}

	WaitForNodeOnline(t, hubStack, std.NodeID, false, 6*time.Second)

	// Verify standalone node exposes the authorized Hub link via /api/v1/hub/links.
	stdClient := std.Stack.NewClient()
	var linksResp struct {
		Links []hub.HubLink `json:"links"`
	}
	code, body, err = stdClient.DoJSON(http.MethodGet, "/api/v1/hub/links", nil, &linksResp)
	if err != nil || code != http.StatusOK || len(linksResp.Links) == 0 {
		t.Fatalf("GET /api/v1/hub/links failed: code=%d err=%v body=%s", code, err, string(body))
	}

	// Warm and route a cascade message to the newly hot-paired node.
	m3WarmCascadeIndex(t, client)
	stdLS.ResetRequests()
	code, body, err = client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		map[string]any{"cascadeId": "cid-hotpair-1", "items": []map[string]any{{"text": "via hot pair"}}},
		nil,
	)
	if err != nil || code != http.StatusOK {
		t.Fatalf("SendUserCascadeMessage after hot pair failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if got := len(stdLS.RequestsFor("SendUserCascadeMessage")); got != 1 {
		t.Fatalf("expected 1 SendUserCascadeMessage on hot-paired node, got %d", got)
	}
}

func TestTier1_F10_SelfUpdateAndDiagnosticsLogsMultiNode(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	m3WriteCachedUpdateVersion(t, hubEnv.DataDir, "v1.3.0-e2e")

	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "Hub-Headless",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	lanNode := StartLANNode(t, hubStack, NodeStackOptions{Name: "LAN-SelfNode"})
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "Tunnel-RO-Logs", ReadOnly: true})
	tunNode.Stack.Proxy.SetGatewayVersion("1.2.9-tun")

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "DiagPhone", "ios", false)

	// Unscoped & ?node=local on /gateway/self/update serve the headless Hub process itself.
	for _, path := range []string{"/gateway/self/update", "/gateway/self/update?node=local"} {
		var upd proxy.GatewaySelfUpdateStatus
		code, body, err := client.DoJSON(http.MethodGet, path, nil, &upd)
		if err != nil || code != http.StatusOK || !upd.OK || upd.CurrentVersion != "1.3.0-e2e" || upd.UpdateAvailable {
			t.Fatalf("GET %s failed: code=%d err=%v body=%s", path, code, err, string(body))
		}
	}

	// ?node=<tunNode> forwards /gateway/self/update over tunnel even on ReadOnly node and reflects tunNode's version.
	var tunUpd proxy.GatewaySelfUpdateStatus
	code, body, err := client.DoJSON(http.MethodGet, "/gateway/self/update?node="+url.QueryEscape(tunNode.NodeID), nil, &tunUpd)
	if err != nil || code != http.StatusOK || !tunUpd.OK ||
		tunUpd.CurrentVersion != "1.2.9-tun" || !tunUpd.UpdateAvailable || tunUpd.LatestVersion != "1.3.0-e2e" {
		t.Fatalf("GET /gateway/self/update?node=tun failed: code=%d err=%v upd=%+v body=%s", code, err, tunUpd, string(body))
	}

	// Diagnostics logs: ?node=local, ?node=<lanNode>, and ?node=<tunNode> (ReadOnly allowed).
	for _, tc := range []struct {
		query    string
		wantName string
	}{
		{"?node=local", "Hub-Headless"},
		{"?node=" + url.QueryEscape(lanNode.NodeID), "LAN-SelfNode"},
		{"?node=" + url.QueryEscape(tunNode.NodeID), "Tunnel-RO-Logs"},
	} {
		var logs proxy.GatewayDiagnosticLogsResponse
		code, body, err := client.DoJSON(http.MethodGet, "/gateway/diagnostics/logs"+tc.query, nil, &logs)
		if err != nil || code != http.StatusOK || logs.GatewayName != tc.wantName {
			t.Fatalf("GET /gateway/diagnostics/logs%s failed: code=%d err=%v want=%q got=%q body=%s",
				tc.query, code, err, tc.wantName, logs.GatewayName, string(body))
		}
	}
}

func TestTier1_F10_AIAssistPrefsModelsTranslateOverTunnel(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)

	rwEnv := NewNodeEnv(t)
	roEnv := NewNodeEnv(t)
	rwCreds, err := hub.LoadOrCreateNodeCredentials(rwEnv.DataDir, "Tun-RW-AI")
	if err != nil {
		t.Fatalf("LoadOrCreateNodeCredentials rw: %v", err)
	}

	// Headless Hub ensures only tunRW (single writable node) persists ai_assist_prefs.json,
	// eliminating in-process concurrent os.Rename races on shared MULTIGRAVITY_DATA_DIR.
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "AI-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		WriteDefault:  rwCreds.NodeID,
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	roLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: roEnv.WorkspaceRoot, NodeTag: "ro-ai"})
	roLS.SetHandler("GetModelResponse", func(w http.ResponseWriter, r *http.Request) {
		writeJSONResp(w, http.StatusOK, map[string]any{
			"response": `[{"i":0,"t":"测试摘要"}]`,
		})
	})
	tunRO := StartTunnelNode(t, hubStack, NodeStackOptions{
		Name:     "Tun-RO-AI",
		Env:      roEnv,
		MockLS:   roLS,
		ReadOnly: true,
	})
	tunRW := StartTunnelNode(t, hubStack, NodeStackOptions{
		Name:   "Tun-RW-AI",
		Env:    rwEnv,
		MockLS: NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: rwEnv.WorkspaceRoot, NodeTag: "rw-ai"}),
	})

	openAIMock := m3NewOpenAIMockServer(t, "gpt-4o-mini", "gpt-4.1")

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "AIPhone", "ios", false)
	client.AcceptLanguage = "ja-JP"

	// Non-sensitive unscoped POST broadcasts to writable nodes (tunRW) and skips tunRO.
	var prefResp proxy.AIAssistStatusResponse
	code, body, err := client.DoJSON(http.MethodPost, "/gateway/ai-assist/prefs", map[string]any{
		"stepDetailTranslateEnabled": true,
		"titleTranslateLang":         "zh-Hans",
	}, &prefResp)
	if err != nil || code != http.StatusOK || !prefResp.Prefs.StepDetailTranslateEnabled {
		t.Fatalf("POST /gateway/ai-assist/prefs failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if prefResp.Prefs.TitleTranslateLang != "zh-Hans" {
		t.Fatalf("expected titleTranslateLang=zh-Hans, got %q", prefResp.Prefs.TitleTranslateLang)
	}

	// Verify ?node=<tunRW.NodeID> readback reflects persisted prefs, and ?node=<tunRO.NodeID> write is forbidden (403).
	var rwPref proxy.AIAssistStatusResponse
	code, body, err = client.DoJSON(http.MethodGet, "/gateway/ai-assist/prefs?node="+url.QueryEscape(tunRW.NodeID), nil, &rwPref)
	if err != nil || code != http.StatusOK || !rwPref.Prefs.StepDetailTranslateEnabled || rwPref.Prefs.TitleTranslateLang != "zh-Hans" {
		t.Fatalf("GET /gateway/ai-assist/prefs?node=tunRW failed: code=%d err=%v prefs=%+v body=%s", code, err, rwPref.Prefs, string(body))
	}
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/ai-assist/prefs?node="+url.QueryEscape(tunRO.NodeID), map[string]any{
		"titleTranslateLang": "en",
	}, nil)
	if err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 for POST /gateway/ai-assist/prefs?node=tunRO, got code=%d err=%v body=%s", code, err, string(body))
	}

	// POST /gateway/ai-assist/models is read-only and allowed on ReadOnly tunnel node.
	var modelsResp struct {
		Models []struct {
			ID string `json:"id"`
		} `json:"models"`
		Source string `json:"source"`
		Error  string `json:"error"`
	}
	code, body, err = client.DoJSON(
		http.MethodPost,
		"/gateway/ai-assist/models?node="+url.QueryEscape(tunRO.NodeID),
		map[string]any{
			"engineMode":    "openai",
			"customBaseUrl": openAIMock.URL,
			"customApiKey":  "sk-e2e-test-key",
		},
		&modelsResp,
	)
	if err != nil || code != http.StatusOK || modelsResp.Error != "" || len(modelsResp.Models) == 0 {
		t.Fatalf("POST /gateway/ai-assist/models on ReadOnly tunnel failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if modelsResp.Models[0].ID != "gpt-4o-mini" {
		t.Fatalf("expected gpt-4o-mini from mock OpenAI server, got %+v", modelsResp.Models)
	}

	// POST /gateway/ai-assist/translate is listed in isExtensionReadOnlyRPC -> allowed on tunRO.
	roLS.ResetRequests()
	var trResp proxy.AIAssistTranslateResponse
	code, body, err = client.DoJSON(
		http.MethodPost,
		"/gateway/ai-assist/translate?node="+url.QueryEscape(tunRO.NodeID),
		map[string]any{
			"targetLang": "zh-Hans",
			"items": []map[string]any{
				{"id": "s1", "kind": "thought", "text": "Checking tunnel routing invariants before applying update."},
			},
		},
		&trResp,
	)
	if err != nil || code != http.StatusOK || trResp.Translations["s1"] != "测试摘要" {
		t.Fatalf("POST /gateway/ai-assist/translate on ReadOnly tunnel failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if got := len(roLS.RequestsFor("GetModelResponse")); got != 1 {
		t.Fatalf("expected 1 GetModelResponse on tunRO LS, got %d", got)
	}
	_ = tunRW
}

func TestTier1_F10_CascadePermissionsAndStarAndSteps(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: hubEnv.WorkspaceRoot, NodeTag: "hub"})
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "PermStar-Hub",
		MockLS:        hubLS,
		UseTLS:        true,
		TunnelEnabled: true,
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	lanLS := NewMockLanguageServer(t, MockLSOptions{NodeTag: "lan"})
	lanLS.AddCascade("f10-perm-lan-1", "LAN Chat", "", nil)
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "LAN-Perm", MockLS: lanLS})

	tunLS := NewMockLanguageServer(t, MockLSOptions{NodeTag: "tun"})
	tunLS.AddCascade("f10-perm-tun-1", "Tunnel Chat", "", nil)
	tunLS.Steps["f10-perm-tun-1"] = append(tunLS.Steps["f10-perm-tun-1"], map[string]any{
		"type":   "CORTEX_STEP_TYPE_PLANNER_RESPONSE",
		"status": "CORTEX_STEP_STATUS_DONE",
		"plannerResponse": map[string]any{
			"response": "Step 3 seeded on tunnel LS",
		},
	})
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "Tun-Perm", MockLS: tunLS})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "PermPhone", "ios", false)
	m3WarmCascadeIndex(t, client)

	hubLS.ResetRequests()
	lanLS.ResetRequests()
	tunLS.ResetRequests()

	// GET /gateway/cascade/permissions
	var permState map[string]any
	code, body, err := client.DoJSON(http.MethodGet, "/gateway/cascade/permissions?cascadeId=f10-perm-tun-1", nil, &permState)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET /gateway/cascade/permissions failed: code=%d err=%v body=%s", code, err, string(body))
	}

	// POST /gateway/cascade/permissions -> strict
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/cascade/permissions", map[string]any{
		"cascadeId": "f10-perm-tun-1",
		"mode":      "strict",
	}, &permState)
	if err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/cascade/permissions failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if got := len(tunLS.RequestsFor("UpdateConversationAnnotations")); got != 1 {
		t.Fatalf("expected 1 UpdateConversationAnnotations on tunLS, got %d", got)
	}
	m3AssertNoLSRequests(t, hubLS, "hubLS", "UpdateConversationAnnotations")
	m3AssertNoLSRequests(t, lanLS, "lanLS", "UpdateConversationAnnotations")

	// POST /gateway/cascade/star
	var starResp map[string]any
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/cascade/star", map[string]any{
		"cascadeId": "f10-perm-tun-1",
		"starred":   true,
	}, &starResp)
	if err != nil || code != http.StatusOK || starResp["starred"] != true {
		t.Fatalf("POST /gateway/cascade/star failed: code=%d err=%v body=%s", code, err, string(body))
	}

	// Mark tunNode ReadOnly, then verify GetCascadeTrajectorySteps is allowed (isReadOnlyHubRPC).
	SetNodePolicy(t, hubStack, tunNode.NodeID, true, nil)
	var stepsResp struct {
		Steps []map[string]any `json:"steps"`
	}
	code, body, err = client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectorySteps",
		map[string]any{"cascadeId": "f10-perm-tun-1"},
		&stepsResp,
	)
	if err != nil || code != http.StatusOK || len(stepsResp.Steps) != 3 {
		t.Fatalf("GetCascadeTrajectorySteps on ReadOnly tunnel node failed: code=%d err=%v len=%d body=%s",
			code, err, len(stepsResp.Steps), string(body))
	}
}

func TestTier1_F10_ConfigSyncRoutesMultiNode(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	roEnv := NewNodeEnv(t)
	rwEnv := NewNodeEnv(t)

	roCreds, err := hub.LoadOrCreateNodeCredentials(roEnv.DataDir, "Tun-Config-RO")
	if err != nil {
		t.Fatalf("LoadOrCreateNodeCredentials ro: %v", err)
	}
	rwCreds, err := hub.LoadOrCreateNodeCredentials(rwEnv.DataDir, "Tun-Config-RW")
	if err != nil {
		t.Fatalf("LoadOrCreateNodeCredentials rw: %v", err)
	}

	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:             hubEnv,
		Name:            "ConfigSync-Hub",
		Headless:        true,
		UseTLS:          true,
		TunnelEnabled:   true,
		ReadOnlyDefault: roCreds.NodeID,
		WriteDefault:    rwCreds.NodeID,
		ProbeTimeout:    500 * time.Millisecond,
		ListTimeout:     1000 * time.Millisecond,
	})

	roLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: roEnv.WorkspaceRoot, NodeTag: "cfg-ro"})
	roLS.UserEmail = "ro@node.test"
	rwLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: rwEnv.WorkspaceRoot, NodeTag: "cfg-rw"})
	rwLS.UserEmail = "rw@node.test"

	tunRO := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "Tun-Config-RO", Env: roEnv, MockLS: roLS, ReadOnly: true})
	tunRW := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "Tun-Config-RW", Env: rwEnv, MockLS: rwLS})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "ConfigPhone", "ios", false)

	// Unscoped GET on /gateway/model-preferences?refresh=1 hits -readonly-default (tunRO) and never tunRW.
	roLS.ResetRequests()
	rwLS.ResetRequests()
	var mpGet proxy.ModelPreferencesResponse
	code, body, err := client.DoJSON(http.MethodGet, "/gateway/model-preferences?refresh=1", nil, &mpGet)
	if err != nil || code != http.StatusOK || mpGet.Account != "ro@node.test" {
		t.Fatalf("GET /gateway/model-preferences?refresh=1 failed: code=%d err=%v account=%q body=%s", code, err, mpGet.Account, string(body))
	}
	if len(roLS.RequestsFor("GetUserStatus")) == 0 {
		t.Fatalf("expected GetUserStatus hit on ReadOnlyDefault node tunRO")
	}
	if got := len(rwLS.RequestsFor("GetUserStatus")); got != 0 {
		t.Fatalf("expected 0 GetUserStatus hits on tunRW for unscoped refresh, got %d", got)
	}

	// Explicit ?node=<tunRW.NodeID> on /gateway/model-preferences?refresh=1 hits tunRW and never tunRO.
	roLS.ResetRequests()
	rwLS.ResetRequests()
	var mpRW proxy.ModelPreferencesResponse
	code, body, err = client.DoJSON(http.MethodGet, "/gateway/model-preferences?refresh=1&node="+url.QueryEscape(tunRW.NodeID), nil, &mpRW)
	if err != nil || code != http.StatusOK || mpRW.Account != "rw@node.test" {
		t.Fatalf("GET /gateway/model-preferences?refresh=1&node=tunRW failed: code=%d err=%v account=%q body=%s", code, err, mpRW.Account, string(body))
	}
	if len(rwLS.RequestsFor("GetUserStatus")) == 0 {
		t.Fatalf("expected GetUserStatus hit on explicit tunRW")
	}
	if got := len(roLS.RequestsFor("GetUserStatus")); got != 0 {
		t.Fatalf("expected 0 GetUserStatus hits on tunRO for ?node=tunRW, got %d", got)
	}

	// Note: in single-process E2E tests, tunRO and tunRW share MULTIGRAVITY_DATA_DIR, so we also verify
	// explicit ?node=<tunRW.NodeID> readbacks after PUT/DELETE and disabled-node rejection below.
	// PUT /gateway/workflow-templates with body nodeId -> strips nodeId, succeeds on tunRW, persists, then DELETE.
	var wfOut proxy.WorkflowTemplatesResponse
	code, body, err = client.DoJSON(http.MethodPut, "/gateway/workflow-templates", map[string]any{
		"nodeId": tunRW.NodeID,
		"templates": []map[string]any{
			{
				"id":             "e2e_tpl_1",
				"title":          "E2E Template",
				"templatePrompt": "/workflow verify",
			},
		},
	}, &wfOut)
	if err != nil || code != http.StatusOK || len(wfOut.Templates) != 1 || wfOut.Templates[0].ID != "e2e_tpl_1" {
		t.Fatalf("PUT /gateway/workflow-templates failed: code=%d err=%v body=%s", code, err, string(body))
	}
	var wfGet proxy.WorkflowTemplatesResponse
	code, body, err = client.DoJSON(http.MethodGet, "/gateway/workflow-templates?node="+url.QueryEscape(tunRW.NodeID), nil, &wfGet)
	if err != nil || code != http.StatusOK || len(wfGet.Templates) != 1 || wfGet.Templates[0].ID != "e2e_tpl_1" {
		t.Fatalf("GET /gateway/workflow-templates?node=tunRW failed: code=%d err=%v body=%s", code, err, string(body))
	}
	code, body, err = client.DoJSON(http.MethodDelete, "/gateway/workflow-templates?node="+url.QueryEscape(tunRW.NodeID), nil, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("DELETE /gateway/workflow-templates failed: code=%d err=%v body=%s", code, err, string(body))
	}
	var wfAfterDel proxy.WorkflowTemplatesResponse
	code, body, err = client.DoJSON(http.MethodGet, "/gateway/workflow-templates?node="+url.QueryEscape(tunRW.NodeID), nil, &wfAfterDel)
	if err != nil || code != http.StatusOK || len(wfAfterDel.Templates) != len(proxy.DefaultWorkflowTemplates()) {
		t.Fatalf("GET /gateway/workflow-templates?node=tunRW after DELETE failed: code=%d err=%v len=%d body=%s", code, err, len(wfAfterDel.Templates), string(body))
	}
	for _, tpl := range wfAfterDel.Templates {
		if tpl.ID == "e2e_tpl_1" {
			t.Fatalf("expected custom template e2e_tpl_1 to be deleted after DELETE, got %+v", wfAfterDel.Templates)
		}
	}

	// PUT + GET + DELETE /gateway/launchpad-shortcuts
	var lsOut proxy.LaunchpadShortcutsResponse
	code, body, err = client.DoJSON(http.MethodPut, "/gateway/launchpad-shortcuts", map[string]any{
		"nodeId": tunRW.NodeID,
		"items": []map[string]any{
			{"kind": "slash", "ref": "plan", "title": "Plan"},
		},
	}, &lsOut)
	if err != nil || code != http.StatusOK || len(lsOut.Items) != 1 || lsOut.Items[0].Ref != "plan" {
		t.Fatalf("PUT /gateway/launchpad-shortcuts failed: code=%d err=%v body=%s", code, err, string(body))
	}
	var lsGet proxy.LaunchpadShortcutsResponse
	code, body, err = client.DoJSON(http.MethodGet, "/gateway/launchpad-shortcuts?node="+url.QueryEscape(tunRW.NodeID), nil, &lsGet)
	if err != nil || code != http.StatusOK || len(lsGet.Items) != 1 || lsGet.Items[0].Ref != "plan" {
		t.Fatalf("GET /gateway/launchpad-shortcuts?node=tunRW failed: code=%d err=%v body=%s", code, err, string(body))
	}
	code, body, err = client.DoJSON(http.MethodDelete, "/gateway/launchpad-shortcuts?node="+url.QueryEscape(tunRW.NodeID), nil, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("DELETE /gateway/launchpad-shortcuts failed: code=%d err=%v body=%s", code, err, string(body))
	}
	var lsAfterDel proxy.LaunchpadShortcutsResponse
	code, body, err = client.DoJSON(http.MethodGet, "/gateway/launchpad-shortcuts?node="+url.QueryEscape(tunRW.NodeID), nil, &lsAfterDel)
	if err != nil || code != http.StatusOK || len(lsAfterDel.Items) != 0 {
		t.Fatalf("GET /gateway/launchpad-shortcuts?node=tunRW after DELETE failed: code=%d err=%v len=%d body=%s", code, err, len(lsAfterDel.Items), string(body))
	}

	// PUT + GET + DELETE /gateway/model-preferences targeting tunRW
	var mpPut proxy.ModelPreferencesResponse
	code, body, err = client.DoJSON(http.MethodPut, "/gateway/model-preferences", map[string]any{
		"nodeId":         tunRW.NodeID,
		"account":        "rw@node.test",
		"favoriteModel1": "MODEL_PLACEHOLDER_M318",
		"favoriteModel2": "MODEL_CLAUDE_4_5_SONNET",
	}, &mpPut)
	if err != nil || code != http.StatusOK || mpPut.FavoriteModel1 != "MODEL_PLACEHOLDER_M318" {
		t.Fatalf("PUT /gateway/model-preferences failed: code=%d err=%v body=%s", code, err, string(body))
	}
	var mpGetRW proxy.ModelPreferencesResponse
	code, body, err = client.DoJSON(http.MethodGet, "/gateway/model-preferences?node="+url.QueryEscape(tunRW.NodeID)+"&account=rw@node.test", nil, &mpGetRW)
	if err != nil || code != http.StatusOK || mpGetRW.FavoriteModel1 != "MODEL_PLACEHOLDER_M318" {
		t.Fatalf("GET /gateway/model-preferences?node=tunRW failed: code=%d err=%v fav1=%q body=%s", code, err, mpGetRW.FavoriteModel1, string(body))
	}
	code, body, err = client.DoJSON(http.MethodDelete, "/gateway/model-preferences?node="+url.QueryEscape(tunRW.NodeID)+"&account=rw@node.test", nil, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("DELETE /gateway/model-preferences failed: code=%d err=%v body=%s", code, err, string(body))
	}
	var mpAfterDel proxy.ModelPreferencesResponse
	code, body, err = client.DoJSON(http.MethodGet, "/gateway/model-preferences?node="+url.QueryEscape(tunRW.NodeID)+"&account=rw@node.test", nil, &mpAfterDel)
	if err != nil || code != http.StatusOK || mpAfterDel.FavoriteModel1 != "" {
		t.Fatalf("GET /gateway/model-preferences?node=tunRW after DELETE failed: code=%d err=%v fav1=%q body=%s", code, err, mpAfterDel.FavoriteModel1, string(body))
	}

	// Disabling tunRW rejects explicit ?node=<tunRW.NodeID> even on read-only config-sync GET (403).
	cfg, ok := hubStack.Hub.Store().GetNode(tunRW.NodeID)
	if !ok {
		t.Fatalf("tunRW not found in store")
	}
	cfg.Enabled = false
	if _, err := hubStack.Hub.Store().UpsertNode(cfg); err != nil {
		t.Fatalf("disable tunRW: %v", err)
	}
	code, body, err = client.DoJSON(http.MethodGet, "/gateway/workflow-templates?node="+url.QueryEscape(tunRW.NodeID), nil, nil)
	if err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 for disabled ?node=tunRW on /gateway/workflow-templates, got code=%d err=%v body=%s", code, err, string(body))
	}
	_ = tunRO
}

func TestTier1_F10_ProceedDismissClearsHubAlertAndArtifactSnapshots(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	apns := NewMockAPNsServer(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "ProceedArt-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		APNsRelayURL:  apns.Server.URL,
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	rwEnv := NewNodeEnv(t)
	rwLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: rwEnv.WorkspaceRoot, NodeTag: "rw-pd"})
	rwLS.AddCascade("cid-tun-pd-1", "Proceed Target", "", nil)
	_ = StartTunnelNode(t, hubStack, NodeStackOptions{Name: "Tun-PD-RW", Env: rwEnv, MockLS: rwLS})

	roEnv := NewNodeEnv(t)
	roLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: roEnv.WorkspaceRoot, NodeTag: "ro-art"})
	roLS.AddCascade("cid-ro-art-1", "ReadOnly Artifact", "", nil)
	planPath := filepath.Join(roEnv.WorkspaceRoot, "brain", "plan.md")
	roLS.ArtifactSnapshots["cid-ro-art-1"] = []map[string]any{
		{
			"artifactName":        "plan.md",
			"artifactAbsoluteUri": "file://" + filepath.ToSlash(planPath),
			"content":             "# Tunnel Snapshot",
			"lastEdited":          "2026-12-01T18:00:00Z",
			"reviewState":         "PENDING",
		},
	}
	tunRO := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "Tun-Art-RO", Env: roEnv, MockLS: roLS, ReadOnly: true})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "ProceedPhone", "ios", false)
	m3WarmCascadeIndex(t, client)

	hubStack.PushCapture.Reset()
	var dismissResp map[string]any
	code, body, err := client.DoJSON(http.MethodPost, "/gateway/cascade/proceed/dismiss", map[string]any{
		"cascadeId":  "cid-tun-pd-1",
		"totalSteps": 4,
	}, &dismissResp)
	if err != nil || code != http.StatusOK || dismissResp["ok"] != true {
		t.Fatalf("POST /gateway/cascade/proceed/dismiss failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if !m3PollCondition(2*time.Second, 20*time.Millisecond, func() bool {
		for _, p := range hubStack.PushCapture.Payloads() {
			if p.Category == "dismiss_approval" && p.CascadeID == "cid-tun-pd-1" {
				return true
			}
		}
		return false
	}) {
		t.Fatalf("expected Hub dismiss_approval push payload for cid-tun-pd-1, got %+v", hubStack.PushCapture.Payloads())
	}

	// POST /gateway/artifacts/snapshots on ReadOnly node with ?mgy_node= inside artifactUri.
	roLS.ResetRequests()
	var snapResp struct {
		OK        bool `json:"ok"`
		Snapshots []struct {
			ArtifactName string `json:"artifactName"`
			Content      string `json:"content"`
		} `json:"snapshots"`
	}
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/artifacts/snapshots", map[string]any{
		"cascadeId":   "cid-ro-art-1",
		"artifactUri": "file://" + filepath.ToSlash(planPath) + "?mgy_node=" + tunRO.NodeID,
	}, &snapResp)
	if err != nil || code != http.StatusOK || !snapResp.OK || len(snapResp.Snapshots) != 1 || snapResp.Snapshots[0].Content != "# Tunnel Snapshot" {
		t.Fatalf("POST /gateway/artifacts/snapshots on ReadOnly node failed: code=%d err=%v body=%s", code, err, string(body))
	}

	// GET /gateway/artifacts/snapshots with EncodeNodePath tag.
	encodedPath := hub.EncodeNodePath(tunRO.NodeID, planPath)
	code, body, err = client.DoJSON(
		http.MethodGet,
		"/gateway/artifacts/snapshots?cascadeId=cid-ro-art-1&artifactUri="+url.QueryEscape(encodedPath),
		nil,
		&snapResp,
	)
	if err != nil || code != http.StatusOK || len(snapResp.Snapshots) != 1 {
		t.Fatalf("GET /gateway/artifacts/snapshots with EncodeNodePath failed: code=%d err=%v body=%s", code, err, string(body))
	}
}

func TestTier1_F10_DesktopUpdateAndWorktreePR(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "DesktopPR-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	tunEnv := NewNodeEnv(t)
	gitRepoDir := filepath.Join(tunEnv.WorkspaceRoot, "repo")
	m3InitGitRepo(t, gitRepoDir)

	tunLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: gitRepoDir, NodeTag: "desk-pr"})
	tunLS.AddCascade("cid-wt-1", "Worktree PR Chat", gitRepoDir, nil)
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "Tun-Desktop-PR", Env: tunEnv, MockLS: tunLS})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "DesktopPhone", "ios", false)
	m3WarmCascadeIndex(t, client)

	var deskUpd struct {
		OK              bool   `json:"ok"`
		CurrentVersion  string `json:"currentVersion"`
		LatestVersion   string `json:"latestVersion"`
		UpdateAvailable bool   `json:"updateAvailable"`
	}
	code, body, err := client.DoJSON(http.MethodGet, "/gateway/desktop/update?node="+url.QueryEscape(tunNode.NodeID), nil, &deskUpd)
	if err != nil || code != http.StatusOK || !deskUpd.OK || deskUpd.CurrentVersion != "2.37.0" {
		t.Fatalf("GET /gateway/desktop/update failed: code=%d err=%v body=%s", code, err, string(body))
	}

	var changelogResp struct {
		OK       bool   `json:"ok"`
		Markdown string `json:"markdown"`
	}
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/desktop/changelog?node="+url.QueryEscape(tunNode.NodeID), map[string]any{}, &changelogResp)
	if err != nil || code != http.StatusOK || !changelogResp.OK || !strings.Contains(changelogResp.Markdown, "2.38.0") {
		t.Fatalf("POST /gateway/desktop/changelog failed: code=%d err=%v body=%s", code, err, string(body))
	}

	var applyResp struct {
		OK           bool `json:"ok"`
		NotifiedHost bool `json:"notifiedHost"`
	}
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/desktop/update/apply?node="+url.QueryEscape(tunNode.NodeID), map[string]any{
		"confirm": true,
	}, &applyResp)
	if err != nil || code != http.StatusOK || !applyResp.OK || !applyResp.NotifiedHost {
		t.Fatalf("POST /gateway/desktop/update/apply failed: code=%d err=%v body=%s", code, err, string(body))
	}

	// POST /gateway/worktree/pr: requires proxy.go:1022 vs :1149 shadowing fix to return 200.
	var prResp struct {
		OK    bool   `json:"ok"`
		PrURL string `json:"prUrl"`
	}
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/worktree/pr", map[string]any{
		"cascadeId": "cid-wt-1",
		"title":     "feat: e2e worktree pr",
	}, &prResp)
	if err != nil || code != http.StatusOK || !prResp.OK || prResp.PrURL != "https://github.com/org/repo/pull/1" {
		t.Fatalf("POST /gateway/worktree/pr failed (awaiting proxy.go:1022 vs :1149 fix): code=%d err=%v body=%s", code, err, string(body))
	}
}

// =========================================================================
// Feature F11 (Tier 1): Synthetic Slash Commands & /btw Payloads
// =========================================================================

func TestTier1_F11_SlashCommandsListsWorkflowAndBtwAsSystem(t *testing.T) {
	env := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env.WorkspaceRoot, NodeTag: "f11-list"})
	hubStack := StartHubStack(t, GatewayStackOptions{Env: env, Name: "F11-Hub", MockLS: ls})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, env.AdminToken, "F11Phone", "ios", false)

	var resp proxy.SlashCommandsResponse
	code, body, err := client.DoJSON(http.MethodGet, "/gateway/slash-commands", nil, &resp)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET /gateway/slash-commands failed: code=%d err=%v body=%s", code, err, string(body))
	}
	for _, want := range []struct {
		name string
		kind string
	}{
		{"workflow", "system"},
		{"btw", "system"},
		{"plan", "system"},
		{"my-skill-f11-list", "skill"},
	} {
		cmd, ok := m3HasSlashCommandNamed(resp.Commands, want.name)
		if !ok || cmd.Kind != want.kind {
			t.Fatalf("expected slash command %q (kind=%q) in %+v", want.name, want.kind, resp.Commands)
		}
	}
}

func TestTier1_F11_WorkflowForwardingUsesSlashCommandTypeSystem(t *testing.T) {
	env := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env.WorkspaceRoot, NodeTag: "f11-wf"})
	ls.AddCascade("f11-wf-1", "Workflow Target", "", nil)
	hubStack := StartHubStack(t, GatewayStackOptions{Env: env, Name: "F11-WF-Hub", MockLS: ls})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, env.AdminToken, "F11WFPhone", "ios", false)
	m3WarmCascadeIndex(t, client)
	ls.ResetRequests()

	code, body, err := client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		map[string]any{
			"cascadeId": "f11-wf-1",
			"items": []map[string]any{
				{"item": map[string]any{"slashCommand": map[string]any{"info": map[string]any{"name": "workflow"}}}},
				{"text": " run parallel"},
			},
		},
		nil,
	)
	if err != nil || code != http.StatusOK {
		t.Fatalf("SendUserCascadeMessage(workflow) failed: code=%d err=%v body=%s", code, err, string(body))
	}
	reqs := ls.RequestsFor("SendUserCascadeMessage")
	if len(reqs) != 1 {
		t.Fatalf("expected 1 SendUserCascadeMessage call, got %d", len(reqs))
	}
	_, _, items := m3ExtractSendUserMessage(t, reqs[0])
	if len(items) == 0 {
		t.Fatalf("expected items in SendUserCascadeMessage, got %s", string(reqs[0].Body))
	}
	itemObj, _ := items[0]["item"].(map[string]any)
	slashObj, _ := itemObj["slashCommand"].(map[string]any)
	infoObj, _ := slashObj["info"].(map[string]any)
	if gotType, _ := infoObj["type"].(string); gotType != "SLASH_COMMAND_TYPE_SYSTEM" {
		t.Fatalf("expected SLASH_COMMAND_TYPE_SYSTEM for workflow, got %q (raw=%s)", gotType, string(reqs[0].Body))
	}
}

func TestTier1_F11_BtwStartWithQuestionQuoteStepIndexAndModel(t *testing.T) {
	env := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env.WorkspaceRoot, NodeTag: "f11-btw"})
	ls.AddCascade("f11-parent-1", "Parent Session", "", nil)
	m3SeedTwoTurnSteps(ls, "f11-parent-1")
	hubStack := StartHubStack(t, GatewayStackOptions{Env: env, Name: "F11-Btw-Hub", MockLS: ls})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, env.AdminToken, "F11BtwPhone", "ios", false)
	m3WarmCascadeIndex(t, client)
	ls.ResetRequests()

	var startOut struct {
		OK              bool   `json:"ok"`
		CascadeID       string `json:"cascadeId"`
		ParentCascadeID string `json:"parentCascadeId"`
	}
	code, body, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", map[string]any{
		"parentCascadeId": "f11-parent-1",
		"question":        "Why?",
		"quote":           "selected line",
		"stepIndex":       1,
		"model":           "gemini-3.8-flash-high",
	}, &startOut)
	if err != nil || code != http.StatusOK || !startOut.OK || startOut.CascadeID == "" {
		t.Fatalf("POST /gateway/btw/start failed: code=%d err=%v body=%s", code, err, string(body))
	}

	scReqs := ls.RequestsFor("StartCascade")
	if len(scReqs) != 1 {
		t.Fatalf("expected 1 StartCascade, got %d", len(scReqs))
	}
	var scBody map[string]any
	_ = json.Unmarshal(scReqs[0].Body, &scBody)
	if scBody["trajectoryType"] != "CORTEX_TRAJECTORY_TYPE_SIDE_QUESTION" {
		t.Fatalf("expected SIDE_QUESTION trajectoryType, got %v", scBody["trajectoryType"])
	}
	base, _ := scBody["baseTrajectoryIdentifier"].(map[string]any)
	forkFrom, _ := base["forkFrom"].(map[string]any)
	if forkFrom["cascadeId"] != "f11-parent-1" || forkFrom["stepIndex"] != float64(1) {
		t.Fatalf("expected forkFrom f11-parent-1 stepIndex=1, got %+v", base)
	}

	msgReqs := ls.RequestsFor("SendUserCascadeMessage")
	if len(msgReqs) != 1 {
		t.Fatalf("expected 1 SendUserCascadeMessage, got %d", len(msgReqs))
	}
	cid, msgBody, _ := m3ExtractSendUserMessage(t, msgReqs[0])
	if cid != startOut.CascadeID {
		t.Fatalf("expected message cascadeId=%q, got %q", startOut.CascadeID, cid)
	}
	rawStr := string(msgReqs[0].Body)
	if !strings.Contains(rawStr, "Why?") || !strings.Contains(rawStr, "selected line") {
		t.Fatalf("expected question & quote in message body, got %s", rawStr)
	}
	if !strings.Contains(rawStr, "MODEL_PLACEHOLDER_M318") {
		t.Fatalf("expected cascadeConfig referencing MODEL_PLACEHOLDER_M318, got %+v", msgBody["cascadeConfig"])
	}
}

func TestTier1_F11_BtwStartWithAttachmentsMediaAndExtraSlashCommands(t *testing.T) {
	env := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env.WorkspaceRoot, NodeTag: "f11-rich"})
	ls.SlashCommands = []map[string]any{
		{"info": map[string]any{"name": "plan", "type": "SLASH_COMMAND_TYPE_SYSTEM", "modelFacingText": "<PLAN>"}, "title": "Plan"},
		{"info": map[string]any{"name": "my-skill", "type": "SLASH_COMMAND_TYPE_SKILL", "modelFacingText": "<SKILL>"}, "title": "My Skill"},
	}
	ls.AddCascade("f11-parent-att", "Parent Rich", "", nil)
	hubStack := StartHubStack(t, GatewayStackOptions{Env: env, Name: "F11-Rich-Hub", MockLS: ls})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, env.AdminToken, "F11RichPhone", "ios", false)
	att := m3UploadAttachment(t, client, "note.txt", []byte("attachment note"), "text/plain", "")
	m3WarmCascadeIndex(t, client)
	ls.ResetRequests()

	code, body, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", map[string]any{
		"parentCascadeId": "f11-parent-att",
		"question":        "Inspect all",
		"attachments":     []map[string]any{{"id": att.ID}},
		"media":           []map[string]any{{"inlineData": m3ValidPNGBase64(), "mimeType": "image/png"}},
		"slashCommands":   []string{"btw", "plan", "my-skill"},
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/btw/start rich failed: code=%d err=%v body=%s", code, err, string(body))
	}
	msgReqs := ls.RequestsFor("SendUserCascadeMessage")
	if len(msgReqs) != 1 {
		t.Fatalf("expected 1 SendUserCascadeMessage, got %d", len(msgReqs))
	}
	_, msgBody, items := m3ExtractSendUserMessage(t, msgReqs[0])
	if _, hasAtt := msgBody["attachments"]; hasAtt {
		t.Fatalf("expected raw attachments key deleted before forwarding to LS, got %s", string(msgReqs[0].Body))
	}
	media, _ := msgBody["media"].([]any)
	if len(media) < 1 {
		t.Fatalf("expected >=1 media items forwarded to LS, got %s", string(msgReqs[0].Body))
	}
	if !m3ItemsContainModelFacingText(items, "<PLAN>") || !m3ItemsContainModelFacingText(items, "<SKILL>") {
		t.Fatalf("expected expanded <PLAN> and <SKILL> modelFacingText in items: %+v", items)
	}
	raw := string(msgReqs[0].Body)
	for _, must := range []string{"note.txt", "Inspect all"} {
		if !strings.Contains(raw, must) {
			t.Fatalf("expected %q in forwarded LS payload: %s", must, raw)
		}
	}
	if strings.Contains(raw, `"name":"btw"`) {
		t.Fatalf("did not expect synthetic btw slash command forwarded to LS: %s", raw)
	}
}

func TestTier1_F11_SendUserCascadeMessageLegacyBtwSafeguardRoutesToSideQuestion(t *testing.T) {
	env := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env.WorkspaceRoot, NodeTag: "f11-legacy"})
	ls.SlashCommands = []map[string]any{
		{"info": map[string]any{"name": "plan", "type": "SLASH_COMMAND_TYPE_SYSTEM", "modelFacingText": "<PLAN>"}, "title": "Plan"},
	}
	ls.AddCascade("f11-legacy-main", "Legacy Main", "", nil)
	hubStack := StartHubStack(t, GatewayStackOptions{Env: env, Name: "F11-Legacy-Hub", MockLS: ls})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, env.AdminToken, "F11LegacyPhone", "ios", false)
	att := m3UploadAttachment(t, client, "legacy.txt", []byte("legacy file"), "text/plain", "")
	m3WarmCascadeIndex(t, client)
	ls.ResetRequests()

	code, body, err := client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		map[string]any{
			"cascadeId": "f11-legacy-main",
			"items": []map[string]any{
				{"item": map[string]any{"slashCommand": map[string]any{"info": map[string]any{"name": "btw"}}}},
				{"text": " "},
				{"item": map[string]any{"slashCommand": map[string]any{"info": map[string]any{"name": "plan"}}}},
				{"text": " explain"},
			},
			"attachments": []map[string]any{{"id": att.ID}},
		},
		nil,
	)
	if err != nil || code != http.StatusOK {
		t.Fatalf("legacy SendUserCascadeMessage(/btw) failed: code=%d err=%v body=%s", code, err, string(body))
	}
	scReqs := ls.RequestsFor("StartCascade")
	if len(scReqs) != 1 || !strings.Contains(string(scReqs[0].Body), "CORTEX_TRAJECTORY_TYPE_SIDE_QUESTION") {
		t.Fatalf("expected 1 SIDE_QUESTION StartCascade, got %d", len(scReqs))
	}
	msgReqs := ls.RequestsFor("SendUserCascadeMessage")
	if len(msgReqs) != 1 {
		t.Fatalf("expected 1 SendUserCascadeMessage, got %d", len(msgReqs))
	}
	cid, _, items := m3ExtractSendUserMessage(t, msgReqs[0])
	if cid == "" || cid == "f11-legacy-main" {
		t.Fatalf("expected safeguarded SendUserCascadeMessage routed to new sideID, got %q", cid)
	}
	raw := string(msgReqs[0].Body)
	if !m3ItemsContainModelFacingText(items, "<PLAN>") || !strings.Contains(raw, "legacy.txt") || strings.Contains(raw, `"name":"btw"`) {
		t.Fatalf("unexpected legacy btw safeguard payload: %s", raw)
	}
}

func TestTier1_F11_NativeUpstreamBtwPassesThroughWhenLSAdvertisesBtw(t *testing.T) {
	env := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env.WorkspaceRoot, NodeTag: "f11-native"})
	ls.SlashCommands = append(ls.SlashCommands, map[string]any{
		"info": map[string]any{
			"name":            "btw",
			"type":            "SLASH_COMMAND_TYPE_SYSTEM",
			"modelFacingText": "<NATIVE_BTW>",
		},
		"title": "btw",
	})
	ls.AddCascade("f11-native-main", "Native Main", "", nil)
	hubStack := StartHubStack(t, GatewayStackOptions{Env: env, Name: "F11-Native-Hub", MockLS: ls})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, env.AdminToken, "F11NativePhone", "ios", false)
	m3WarmCascadeIndex(t, client)
	ls.ResetRequests()

	code, body, err := client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		map[string]any{
			"cascadeId": "f11-native-main",
			"items": []map[string]any{
				{"item": map[string]any{"slashCommand": map[string]any{"info": map[string]any{"name": "btw"}}}},
				{"text": " native question"},
			},
		},
		nil,
	)
	if err != nil || code != http.StatusOK {
		t.Fatalf("native btw SendUserCascadeMessage failed: code=%d err=%v body=%s", code, err, string(body))
	}
	m3AssertNoLSRequests(t, ls, "native btw", "StartCascade")
	msgReqs := ls.RequestsFor("SendUserCascadeMessage")
	if len(msgReqs) != 1 {
		t.Fatalf("expected 1 SendUserCascadeMessage, got %d", len(msgReqs))
	}
	cid, _, items := m3ExtractSendUserMessage(t, msgReqs[0])
	if cid != "f11-native-main" || !m3ItemsContainModelFacingText(items, "<NATIVE_BTW>") {
		t.Fatalf("expected native btw passthrough on f11-native-main, got cid=%q body=%s", cid, string(msgReqs[0].Body))
	}
}

// =========================================================================
// Feature F12 (Tier 1): /btw Context Items Preservation
// =========================================================================

func TestTier1_F12_BtwStartPreservesFileDirConversationLinkContextItems(t *testing.T) {
	env := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env.WorkspaceRoot, NodeTag: "f12-all"})
	ls.AddCascade("f12-p1", "Parent 1", "", nil)
	hubStack := StartHubStack(t, GatewayStackOptions{Env: env, Name: "F12-Hub-1", MockLS: ls})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, env.AdminToken, "F12Phone1", "ios", false)
	m3WarmCascadeIndex(t, client)
	ls.ResetRequests()

	code, body, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", map[string]any{
		"parentCascadeId": "f12-p1",
		"question":        "Summarize",
		"contextItems": []map[string]any{
			{"type": "file", "path": "/repo/app.go"},
			{"type": "directory", "path": "/repo/pkg"},
			{"type": "conversation", "cascadeId": "prev-1", "label": "Prev"},
			{"type": "link", "url": "https://example.com", "title": "Spec"},
		},
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/btw/start failed: code=%d err=%v body=%s", code, err, string(body))
	}
	msgReqs := ls.RequestsFor("SendUserCascadeMessage")
	if len(msgReqs) != 1 {
		t.Fatalf("expected 1 SendUserCascadeMessage, got %d", len(msgReqs))
	}
	_, msgBody, _ := m3ExtractSendUserMessage(t, msgReqs[0])
	if _, hasCtx := msgBody["contextItems"]; hasCtx {
		t.Fatalf("expected contextItems key stripped before LS: %s", string(msgReqs[0].Body))
	}
	raw := string(msgReqs[0].Body)
	for _, want := range []string{`"absoluteUri":"file:///repo/app.go"`, `"absoluteUri":"file:///repo/pkg"`, `"id":"prev-1"`, `"url":"https://example.com"`} {
		if !strings.Contains(raw, want) {
			t.Fatalf("expected %s in forwarded LS items: %s", want, raw)
		}
	}
}

func TestTier1_F12_BtwReplyPreservesContextItemsAlongsideAttachmentsAndQuoteLikeText(t *testing.T) {
	env := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env.WorkspaceRoot, NodeTag: "f12-rep"})
	ls.AddCascade("f12-p2", "Parent 2", "", nil)
	hubStack := StartHubStack(t, GatewayStackOptions{Env: env, Name: "F12-Hub-2", MockLS: ls})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, env.AdminToken, "F12Phone2", "ios", false)
	att := m3UploadAttachment(t, client, "ctx.txt", []byte("ctx data"), "text/plain", "")
	m3WarmCascadeIndex(t, client)

	var startOut struct {
		CascadeID string `json:"cascadeId"`
	}
	code, body, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", map[string]any{
		"parentCascadeId": "f12-p2",
		"question":        "initial question",
	}, &startOut)
	if err != nil || code != http.StatusOK || startOut.CascadeID == "" {
		t.Fatalf("POST /gateway/btw/start failed: code=%d err=%v body=%s", code, err, string(body))
	}
	ls.ResetRequests()

	code, body, err = client.DoJSON(http.MethodPost, "/gateway/btw/reply", map[string]any{
		"cascadeId":    startOut.CascadeID,
		"text":         "Also check dir",
		"attachments":  []map[string]any{{"id": att.ID}},
		"contextItems": []map[string]any{{"type": "dir", "path": "/repo/internal"}},
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/btw/reply failed: code=%d err=%v body=%s", code, err, string(body))
	}
	msgReqs := ls.RequestsFor("SendUserCascadeMessage")
	if len(msgReqs) != 1 {
		t.Fatalf("expected 1 SendUserCascadeMessage, got %d", len(msgReqs))
	}
	_, msgBody, _ := m3ExtractSendUserMessage(t, msgReqs[0])
	if _, hasCtx := msgBody["contextItems"]; hasCtx {
		t.Fatalf("contextItems leaked to LS: %s", string(msgReqs[0].Body))
	}
	if _, hasAtt := msgBody["attachments"]; hasAtt {
		t.Fatalf("attachments leaked to LS: %s", string(msgReqs[0].Body))
	}
	raw := string(msgReqs[0].Body)
	for _, want := range []string{"Also check dir", "ctx.txt", `"directory":{"absoluteUri":"file:///repo/internal"}`} {
		if !strings.Contains(raw, want) {
			t.Fatalf("expected %s in btw/reply LS payload: %s", want, raw)
		}
	}
}

func TestTier1_F12_BtwStartPreservesContextItemsWithQuoteAndStepIndex(t *testing.T) {
	env := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env.WorkspaceRoot, NodeTag: "f12-q"})
	ls.AddCascade("f12-p3", "Parent 3", "", nil)
	m3SeedTwoTurnSteps(ls, "f12-p3")
	hubStack := StartHubStack(t, GatewayStackOptions{Env: env, Name: "F12-Hub-3", MockLS: ls})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, env.AdminToken, "F12Phone3", "ios", false)
	m3WarmCascadeIndex(t, client)
	ls.ResetRequests()

	code, body, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", map[string]any{
		"parentCascadeId": "f12-p3",
		"question":        "Explain this",
		"quote":           "func foo() {}",
		"stepIndex":       0,
		"contextItems":    []map[string]any{{"type": "file", "uri": "file:///repo/foo.go"}},
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/btw/start failed: code=%d err=%v body=%s", code, err, string(body))
	}
	scReqs := ls.RequestsFor("StartCascade")
	if len(scReqs) != 1 || !strings.Contains(string(scReqs[0].Body), `"stepIndex":1`) {
		t.Fatalf("expected StartCascade with forkFrom stepIndex:1, got %+v", scReqs)
	}
	msgReqs := ls.RequestsFor("SendUserCascadeMessage")
	if len(msgReqs) != 1 {
		t.Fatalf("expected 1 SendUserCascadeMessage, got %d", len(msgReqs))
	}
	raw := string(msgReqs[0].Body)
	if !strings.Contains(raw, "Explain this") || !strings.Contains(raw, "func foo() {}") || !strings.Contains(raw, "file:///repo/foo.go") {
		t.Fatalf("expected question, quote, and contextItem file in payload: %s", raw)
	}
}

func TestTier1_F12_BtwStartSupportsRawScopeItemContextEntry(t *testing.T) {
	env := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env.WorkspaceRoot, NodeTag: "f12-raw"})
	hubStack := StartHubStack(t, GatewayStackOptions{Env: env, Name: "F12-Hub-4", MockLS: ls})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, env.AdminToken, "F12Phone4", "ios", false)
	ls.ResetRequests()

	code, body, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", map[string]any{
		"question": "Check scope",
		"contextItems": []map[string]any{
			{"scopeItem": map[string]any{"file": map[string]any{"absoluteUri": "file:///repo/raw.go"}}},
		},
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/btw/start raw scopeItem failed: code=%d err=%v body=%s", code, err, string(body))
	}
	msgReqs := ls.RequestsFor("SendUserCascadeMessage")
	if len(msgReqs) != 1 || !strings.Contains(string(msgReqs[0].Body), `"absoluteUri":"file:///repo/raw.go"`) {
		t.Fatalf("expected raw scopeItem preserved, got %+v", msgReqs)
	}
}

func TestTier1_F12_LegacyBtwSendUserCascadeMessagePreservesContextItems(t *testing.T) {
	env := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env.WorkspaceRoot, NodeTag: "f12-leg"})
	ls.AddCascade("f12-legacy-p", "Legacy Parent", "", nil)
	hubStack := StartHubStack(t, GatewayStackOptions{Env: env, Name: "F12-Hub-5", MockLS: ls})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, env.AdminToken, "F12Phone5", "ios", false)
	m3WarmCascadeIndex(t, client)
	ls.ResetRequests()

	code, body, err := client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		map[string]any{
			"cascadeId": "f12-legacy-p",
			"items": []map[string]any{
				{"item": map[string]any{"slashCommand": map[string]any{"info": map[string]any{"name": "btw"}}}},
				{"text": " check file"},
			},
			"contextItems": []map[string]any{{"type": "file", "path": "/repo/legacy.go"}},
		},
		nil,
	)
	if err != nil || code != http.StatusOK {
		t.Fatalf("legacy btw with contextItems failed: code=%d err=%v body=%s", code, err, string(body))
	}
	scReqs := ls.RequestsFor("StartCascade")
	if len(scReqs) != 1 || !strings.Contains(string(scReqs[0].Body), "CORTEX_TRAJECTORY_TYPE_SIDE_QUESTION") {
		t.Fatalf("expected 1 SIDE_QUESTION StartCascade, got %d", len(scReqs))
	}
	msgReqs := ls.RequestsFor("SendUserCascadeMessage")
	if len(msgReqs) != 1 {
		t.Fatalf("expected 1 SendUserCascadeMessage, got %d", len(msgReqs))
	}
	_, msgBody, _ := m3ExtractSendUserMessage(t, msgReqs[0])
	if _, hasCtx := msgBody["contextItems"]; hasCtx {
		t.Fatalf("contextItems leaked to LS: %s", string(msgReqs[0].Body))
	}
	if !strings.Contains(string(msgReqs[0].Body), `"absoluteUri":"file:///repo/legacy.go"`) {
		t.Fatalf("expected legacy.go context item preserved: %s", string(msgReqs[0].Body))
	}
}

func TestTier1_F12_BtwStartWithContextItemsOnlyAndEmptyQuestion(t *testing.T) {
	env := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env.WorkspaceRoot, NodeTag: "f12-only"})
	ls.AddCascade("f12-emptyq-p", "Empty Question Parent", "", nil)
	hubStack := StartHubStack(t, GatewayStackOptions{Env: env, Name: "F12-Hub-6", MockLS: ls})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, env.AdminToken, "F12Phone6", "ios", false)
	m3WarmCascadeIndex(t, client)
	ls.ResetRequests()

	code, body, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", map[string]any{
		"parentCascadeId": "f12-emptyq-p",
		"question":        "",
		"contextItems":    []map[string]any{{"type": "file", "path": "/repo/only.go"}},
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/btw/start contextItems-only failed: code=%d err=%v body=%s", code, err, string(body))
	}
	msgReqs := ls.RequestsFor("SendUserCascadeMessage")
	if len(msgReqs) != 1 || !strings.Contains(string(msgReqs[0].Body), `"absoluteUri":"file:///repo/only.go"`) {
		t.Fatalf("expected only.go scope item forwarded: %+v", msgReqs)
	}
}

// =========================================================================
// Feature F13 (Tier 1): cascadeId Fail-Closed & Tunnel Probe Timeout (>1.7s)
// =========================================================================

func TestTier1_F13_ExplicitCascadeIdFailsClosedWhenMissingEverywhere(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: hubEnv.WorkspaceRoot, NodeTag: "hub"})
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F13-FailClosed-Hub",
		MockLS:        hubLS,
		UseTLS:        true,
		TunnelEnabled: true,
		ProbeTimeout:  400 * time.Millisecond,
		ListTimeout:   800 * time.Millisecond,
	})

	lanNode := StartLANNode(t, hubStack, NodeStackOptions{Name: "F13-LAN"})
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "F13-Tun"})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F13Phone1", "ios", false)
	m3WarmCascadeIndex(t, client)

	hubLS.ResetRequests()
	lanNode.MockLS.ResetRequests()
	tunNode.MockLS.ResetRequests()

	code, body, err := client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		map[string]any{"cascadeId": "cid-nonexistent-999", "items": []map[string]any{{"text": "hello"}}},
		nil,
	)
	if err != nil || (code != http.StatusNotFound && code != http.StatusServiceUnavailable) {
		t.Fatalf("expected 404/503 fail-closed for missing cascadeId on SendUserCascadeMessage, got code=%d err=%v body=%s", code, err, string(body))
	}

	code, body, err = client.DoJSON(http.MethodGet, "/gateway/cascade/messages?cascadeId=cid-nonexistent-999", nil, nil)
	if err != nil || (code != http.StatusNotFound && code != http.StatusServiceUnavailable) {
		t.Fatalf("expected 404/503 fail-closed for missing cascadeId on /gateway/cascade/messages, got code=%d err=%v body=%s", code, err, string(body))
	}

	code, body, err = client.DoJSON(http.MethodPost, "/gateway/cascade/permissions", map[string]any{
		"cascadeId": "cid-nonexistent-999",
		"mode":      "auto",
	}, nil)
	if err != nil || (code != http.StatusNotFound && code != http.StatusServiceUnavailable) {
		t.Fatalf("expected 404/503 fail-closed for missing cascadeId on /gateway/cascade/permissions, got code=%d err=%v body=%s", code, err, string(body))
	}

	m3AssertNoLSRequests(t, hubLS, "hubLS", "SendUserCascadeMessage", "UpdateConversationAnnotations")
	m3AssertNoLSRequests(t, lanNode.MockLS, "lanLS", "SendUserCascadeMessage", "UpdateConversationAnnotations")
	m3AssertNoLSRequests(t, tunNode.MockLS, "tunLS", "SendUserCascadeMessage", "UpdateConversationAnnotations")
}

func TestTier1_F13_ExplicitParentCascadeIdFailsClosedWhenMissing(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: hubEnv.WorkspaceRoot, NodeTag: "hub"})
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F13-Parent-Hub",
		MockLS:        hubLS,
		UseTLS:        true,
		TunnelEnabled: true,
		ProbeTimeout:  400 * time.Millisecond,
		ListTimeout:   800 * time.Millisecond,
	})
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "F13-Parent-Tun"})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F13Phone2", "ios", false)
	hubLS.ResetRequests()
	tunNode.MockLS.ResetRequests()

	code, body, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", map[string]any{
		"parentCascadeId": "cid-missing-parent",
		"question":        "why?",
	}, nil)
	if err != nil || (code != http.StatusNotFound && code != http.StatusServiceUnavailable) {
		t.Fatalf("expected 404/503 fail-closed for missing parentCascadeId on /gateway/btw/start, got code=%d err=%v body=%s", code, err, string(body))
	}

	code, body, err = client.DoJSON(http.MethodPost, "/gateway/cascade/fork", map[string]any{
		"parentCascadeId": "cid-missing-parent",
	}, nil)
	if err != nil || (code != http.StatusNotFound && code != http.StatusServiceUnavailable) {
		t.Fatalf("expected 404/503 fail-closed for missing parentCascadeId on /gateway/cascade/fork, got code=%d err=%v body=%s", code, err, string(body))
	}

	m3AssertNoLSRequests(t, hubLS, "hubLS", "StartCascade", "ForkConversation")
	m3AssertNoLSRequests(t, tunNode.MockLS, "tunLS", "StartCascade", "ForkConversation")
}

func TestTier1_F13_KnownCascadeOnLocalAndRemoteRoutesDeterministically(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: hubEnv.WorkspaceRoot, NodeTag: "hub"})
	hubLS.AddCascade("cid-local-1", "Local Cascade", "", nil)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F13-Det-Hub",
		MockLS:        hubLS,
		UseTLS:        true,
		TunnelEnabled: true,
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	lanLS := NewMockLanguageServer(t, MockLSOptions{NodeTag: "lan"})
	lanLS.AddCascade("f13-det-lan-1", "LAN Cascade", "", nil)
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "F13-Det-LAN", MockLS: lanLS})

	tunLS := NewMockLanguageServer(t, MockLSOptions{NodeTag: "tun"})
	tunLS.AddCascade("f13-det-tun-1", "Tun Cascade", "", nil)
	_ = StartTunnelNode(t, hubStack, NodeStackOptions{Name: "F13-Det-Tun", MockLS: tunLS})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F13Phone3", "ios", false)

	// Do NOT warm via GetAllCascadeTrajectories beforehand.
	for _, tc := range []struct {
		cid    string
		target *MockLanguageServer
		others []*MockLanguageServer
	}{
		{"cid-local-1", hubLS, []*MockLanguageServer{lanLS, tunLS}},
		{"f13-det-lan-1", lanLS, []*MockLanguageServer{hubLS, tunLS}},
		{"f13-det-tun-1", tunLS, []*MockLanguageServer{hubLS, lanLS}},
	} {
		hubLS.ResetRequests()
		lanLS.ResetRequests()
		tunLS.ResetRequests()

		code, body, err := client.DoJSON(
			http.MethodPost,
			"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
			map[string]any{"cascadeId": tc.cid, "items": []map[string]any{{"text": "hi " + tc.cid}}},
			nil,
		)
		if err != nil || code != http.StatusOK {
			t.Fatalf("SendUserCascadeMessage(%s) failed: code=%d err=%v body=%s", tc.cid, code, err, string(body))
		}
		if got := len(tc.target.RequestsFor("SendUserCascadeMessage")); got != 1 {
			t.Fatalf("expected 1 SendUserCascadeMessage on target for %s, got %d", tc.cid, got)
		}
		for _, other := range tc.others {
			m3AssertNoLSRequests(t, other, "non-owning node for "+tc.cid, "SendUserCascadeMessage")
		}
	}
}

func TestTier1_F13_HiddenSubagentOverHighLatencyTunnelProbedAbove1700ms(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F13-HiddenTun-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		ProbeTimeout:  800 * time.Millisecond,
		ListTimeout:   1500 * time.Millisecond,
	})

	lanLS := NewMockLanguageServer(t, MockLSOptions{NodeTag: "lan-sib"})
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "A-LAN-Default", MockLS: lanLS})

	tunLS := NewMockLanguageServer(t, MockLSOptions{NodeTag: "tun-hid"})
	tunLS.AddCascade("f13-hid-tun-1", "Parent Tun", "", nil)
	tunLS.AddHiddenSubagent("sub-hidden-tun-1", "f13-hid-tun-1", "Hidden Tun Subagent", "")
	tunLS.SetDelay("GetCascadeTrajectory", 2000*time.Millisecond)
	_ = StartTunnelNode(t, hubStack, NodeStackOptions{Name: "Z-F13-SlowTun", MockLS: tunLS})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F13Phone4", "ios", false)
	lanLS.ResetRequests()

	code, body, err := client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory",
		map[string]any{"cascadeId": "sub-hidden-tun-1"},
		nil,
	)
	if err != nil || code != http.StatusOK {
		t.Fatalf("expected 200 probing hidden subagent over 2.0s tunnel latency, got code=%d err=%v body=%s", code, err, string(body))
	}

	// Clear delay and verify cached cascadeIndex routes SendUserCascadeMessage to tunLS without re-probing lanLS.
	tunLS.SetDelay("GetCascadeTrajectory", 0)
	lanLS.ResetRequests()
	tunLS.ResetRequests()
	code, body, err = client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		map[string]any{"cascadeId": "sub-hidden-tun-1", "items": []map[string]any{{"text": "follow up hidden"}}},
		nil,
	)
	if err != nil || code != http.StatusOK {
		t.Fatalf("SendUserCascadeMessage for probed hidden subagent failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if got := len(tunLS.RequestsFor("SendUserCascadeMessage")); got != 1 {
		t.Fatalf("expected 1 SendUserCascadeMessage on tunLS, got %d", got)
	}
	m3AssertNoLSRequests(t, lanLS, "lanLS after hidden subagent cache hit", "GetAllCascadeTrajectories", "GetCascadeTrajectory", "SendUserCascadeMessage")
}

func TestTier1_F13_RefreshCascadeIndexQuickOverHighLatencyTunnel(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F13-QuickTun-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		ProbeTimeout:  800 * time.Millisecond,
		ListTimeout:   1500 * time.Millisecond,
		ProbeInterval: 30 * time.Second,
	})

	lanLS := NewMockLanguageServer(t, MockLSOptions{NodeTag: "lan-q"})
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "A-LAN-QuickDefault", MockLS: lanLS})

	tunLS := NewMockLanguageServer(t, MockLSOptions{NodeTag: "tun-q"})
	_ = StartTunnelNode(t, hubStack, NodeStackOptions{Name: "Z-F13-QuickTun", MockLS: tunLS})

	// Enable >1.7s latency before seeding out-of-band so background probes cannot pre-index cid-late-tun.
	// Disable GetCascadeTrajectory hit so probeHiddenCascadeNode cannot mask refreshCascadeIndexQuick timeout.
	tunLS.SetDelay("GetAllCascadeTrajectories", 2100*time.Millisecond)
	tunLS.SetHandler("GetCascadeTrajectory", func(w http.ResponseWriter, r *http.Request) {
		writeJSONResp(w, http.StatusNotFound, map[string]any{"code": "not_found", "message": "hidden probe disabled for quick-list test"})
	})
	tunLS.AddCascade("cid-late-tun", "Late Tunnel Cascade", "", nil)
	time.Sleep(1100 * time.Millisecond)

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F13Phone5", "ios", false)
	lanLS.ResetRequests()
	tunLS.ResetRequests()

	code, body, err := client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		map[string]any{"cascadeId": "cid-late-tun", "items": []map[string]any{{"text": "ping"}}},
		nil,
	)
	if err != nil || code != http.StatusOK {
		t.Fatalf("expected 200 via refreshCascadeIndexQuick over 2.1s tunnel latency, got code=%d err=%v body=%s", code, err, string(body))
	}
	if got := len(tunLS.RequestsFor("GetAllCascadeTrajectories")); got < 1 {
		t.Fatalf("expected >=1 GetAllCascadeTrajectories on tunLS, got %d", got)
	}
	// Note: tunNode's own Proxy enriches recent GetAllCascadeTrajectories items via GetCascadeTrajectory (proxy_rpc.go:1343),
	// which returns 404 here; Hub's probeHiddenCascadeNode would query lanLS if invoked, so 0 GetCascadeTrajectory on lanLS
	// plus 404 on tunLS's GetCascadeTrajectory confirms refreshCascadeIndexQuick resolved cid-late-tun directly.
	if got := len(tunLS.RequestsFor("SendUserCascadeMessage")); got != 1 {
		t.Fatalf("expected 1 SendUserCascadeMessage on tunLS, got %d", got)
	}
	m3AssertNoLSRequests(t, lanLS, "lanLS must not receive cid-late-tun via probeHiddenCascadeNode or SendUserCascadeMessage", "GetCascadeTrajectory", "SendUserCascadeMessage")
}

func TestTier1_F13_TunnelHiddenSubagentAndLocalSiblingIsolation(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: hubEnv.WorkspaceRoot, NodeTag: "hub-sib"})
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F13-Sibling-Hub",
		MockLS:        hubLS,
		UseTLS:        true,
		TunnelEnabled: true,
		ProbeTimeout:  800 * time.Millisecond,
		ListTimeout:   1500 * time.Millisecond,
	})

	tunLS := NewMockLanguageServer(t, MockLSOptions{NodeTag: "tun-sib"})
	tunLS.AddCascade("f13-sib-tun-1", "Tun Parent", "", nil)
	tunLS.AddHiddenSubagent("sub-tun-2", "f13-sib-tun-1", "Slow Hidden", "")
	tunLS.SetDelay("GetCascadeTrajectory", 2100*time.Millisecond)
	_ = StartTunnelNode(t, hubStack, NodeStackOptions{Name: "F13-SlowTun-Sib", MockLS: tunLS})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F13Phone6", "ios", false)
	hubLS.ResetRequests()
	tunLS.ResetRequests()

	code, body, err := client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory",
		map[string]any{"cascadeId": "sub-tun-2"},
		nil,
	)
	if err != nil || code != http.StatusOK {
		t.Fatalf("expected 200 from slow tunnel hidden subagent alongside healthy local Hub, got code=%d err=%v body=%s", code, err, string(body))
	}
	if !strings.Contains(string(body), "sub-tun-2") {
		t.Fatalf("expected response body to contain sub-tun-2, got %s", string(body))
	}
	if got := len(tunLS.RequestsFor("GetCascadeTrajectory")); got < 1 {
		t.Fatalf("expected >=1 GetCascadeTrajectory on tunLS, got %d", got)
	}
	if got := len(hubLS.RequestsFor("GetCascadeTrajectory")); got != 0 {
		t.Fatalf("expected 0 GetCascadeTrajectory calls routed to local Hub LS, got %d", got)
	}
}

// =========================================================================
// Feature F14 (Tier 1): /btw Hub Routing & cascadeIndex Completeness
// =========================================================================

func TestTier1_F14_BtwStartRemoteIndexesAndReplicatesAttachment(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "F14-Hub-1",
		Headless:     true,
		ProbeTimeout: 500 * time.Millisecond,
		ListTimeout:  1000 * time.Millisecond,
	})

	lsA := NewMockLanguageServer(t, MockLSOptions{NodeTag: "f14-a"})
	lsA.AddCascade("f14-rem-p", "Remote Parent", "", nil)
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "NodeA", MockLS: lsA})

	lsB := NewMockLanguageServer(t, MockLSOptions{NodeTag: "f14-b"})
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "NodeB", MockLS: lsB})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F14Phone1", "ios", false)
	m3WarmCascadeIndex(t, client)

	att := m3UploadAttachment(t, client, "rem-start.txt", []byte("remote start payload"), "text/plain", "")
	past := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(att.Path, past, past); err != nil {
		t.Fatalf("chtimes att: %v", err)
	}

	var startOut struct {
		CascadeID string `json:"cascadeId"`
	}
	code, body, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", map[string]any{
		"parentCascadeId": "f14-rem-p",
		"question":        "check att",
		"attachments":     []map[string]any{{"id": att.ID}},
	}, &startOut)
	if err != nil || code != http.StatusOK || startOut.CascadeID == "" {
		t.Fatalf("POST /gateway/btw/start failed: code=%d err=%v body=%s", code, err, string(body))
	}
	st, err := os.Stat(att.Path)
	if err != nil || !st.ModTime().After(past.Add(30*time.Minute)) {
		t.Fatalf("expected attachment replicated to NodeA (ModTime refreshed from %v, got %v, err=%v)", past, st.ModTime(), err)
	}
	if msgReqs := lsA.RequestsFor("SendUserCascadeMessage"); len(msgReqs) != 1 || !strings.Contains(string(msgReqs[0].Body), "rem-start.txt") {
		t.Fatalf("expected rem-start.txt on NodeA LS, got %+v", msgReqs)
	}

	lsB.ResetRequests()
	code, body, err = client.DoJSON(http.MethodGet, "/gateway/btw/status?cascadeId="+url.QueryEscape(startOut.CascadeID), nil, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET /gateway/btw/status failed: code=%d err=%v body=%s", code, err, string(body))
	}
	m3AssertNoLSRequests(t, lsB, "NodeB after btw/start indexing", "GetAllCascadeTrajectories", "GetCascadeTrajectory")
}

func TestTier1_F14_BtwReplyReplicatesHubStagedAttachmentToRemoteNode(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "F14-Hub-2",
		Headless:     true,
		ProbeTimeout: 500 * time.Millisecond,
		ListTimeout:  1000 * time.Millisecond,
	})

	lsA := NewMockLanguageServer(t, MockLSOptions{NodeTag: "f14-rep-a"})
	lsA.AddCascade("f14-rep-p", "Reply Parent", "", nil)
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "NodeA-Rep", MockLS: lsA})
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "NodeB-Rep"})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F14Phone2", "ios", false)
	m3WarmCascadeIndex(t, client)

	var startOut struct {
		CascadeID string `json:"cascadeId"`
	}
	code, body, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", map[string]any{
		"parentCascadeId": "f14-rep-p",
		"question":        "first turn",
	}, &startOut)
	if err != nil || code != http.StatusOK || startOut.CascadeID == "" {
		t.Fatalf("POST /gateway/btw/start failed: code=%d err=%v body=%s", code, err, string(body))
	}

	att := m3UploadAttachment(t, client, "reply-file.txt", []byte("reply attachment bytes"), "text/plain", "")
	past := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(att.Path, past, past); err != nil {
		t.Fatalf("chtimes att: %v", err)
	}
	lsA.ResetRequests()

	code, body, err = client.DoJSON(http.MethodPost, "/gateway/btw/reply", map[string]any{
		"cascadeId":   startOut.CascadeID,
		"message":     "here is reply file",
		"attachments": []map[string]any{{"id": att.ID}},
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/btw/reply failed: code=%d err=%v body=%s", code, err, string(body))
	}
	st, err := os.Stat(att.Path)
	if err != nil || !st.ModTime().After(past.Add(30*time.Minute)) {
		t.Fatalf("expected btw/reply to replicate Hub-staged attachment to NodeA (ModTime %v -> %v, err=%v)", past, st.ModTime(), err)
	}
	msgReqs := lsA.RequestsFor("SendUserCascadeMessage")
	if len(msgReqs) != 1 || !strings.Contains(string(msgReqs[0].Body), "reply-file.txt") {
		t.Fatalf("expected reply-file.txt in NodeA SendUserCascadeMessage, got %+v", msgReqs)
	}
}

func TestTier1_F14_BtwListBackfillsCascadeIndexForRemoteSideQuestions(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "F14-Hub-3",
		Headless:     true,
		ProbeTimeout: 500 * time.Millisecond,
		ListTimeout:  1000 * time.Millisecond,
	})

	lsA := NewMockLanguageServer(t, MockLSOptions{NodeTag: "f14-list-a"})
	lsA.AddCascade("f14-list-p", "List Parent", "", nil)
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "NodeA-List", MockLS: lsA})

	lsB := NewMockLanguageServer(t, MockLSOptions{NodeTag: "f14-list-b"})
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "NodeB-List", MockLS: lsB})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F14Phone3", "ios", false)
	m3WarmCascadeIndex(t, client)

	// Seed side questions on NodeA AFTER initial Hub warmup and wait for NodeA's 1s allTrajectoriesTTL.
	lsA.AddCascade("f14-side-a1", "Side A1", "", map[string]any{
		"trajectoryMetadata": map[string]any{
			"workspaceUris":        []string{"file://" + filepath.ToSlash(lsA.WorkspaceDir)},
			"parentConversationId": "f14-list-p",
		},
	})
	lsA.AddCascade("f14-side-a2", "Side A2", "", map[string]any{
		"trajectoryMetadata": map[string]any{
			"workspaceUris":        []string{"file://" + filepath.ToSlash(lsA.WorkspaceDir)},
			"parentConversationId": "f14-list-p",
		},
	})
	code, body, err := client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/UpdateConversationAnnotations",
		map[string]any{
			"cascadeId":        "f14-list-p",
			"mergeAnnotations": true,
			"annotations": map[string]any{
				"sideQuestionCascadeIds": []string{"f14-side-a1", "f14-side-a2"},
				"sideQuestionTitles":     map[string]string{"f14-side-a1": "Side A1", "f14-side-a2": "Side A2"},
			},
		},
		nil,
	)
	if err != nil || code != http.StatusOK {
		t.Fatalf("UpdateConversationAnnotations failed: code=%d err=%v body=%s", code, err, string(body))
	}
	time.Sleep(1100 * time.Millisecond)

	var listResp struct {
		Items []struct {
			CascadeID string `json:"cascadeId"`
		} `json:"items"`
	}
	code, body, err = client.DoJSON(http.MethodGet, "/gateway/btw/list?cascadeId=f14-list-p", nil, &listResp)
	if err != nil || code != http.StatusOK || len(listResp.Items) < 2 {
		t.Fatalf("GET /gateway/btw/list failed: code=%d err=%v body=%s", code, err, string(body))
	}

	// Reset NodeB requests; subsequent status/reply on backfilled side IDs must hit NodeA directly with 0 probes on NodeB.
	lsB.ResetRequests()
	code, body, err = client.DoJSON(http.MethodGet, "/gateway/btw/status?cascadeId=f14-side-a1", nil, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET /gateway/btw/status(f14-side-a1) failed: code=%d err=%v body=%s", code, err, string(body))
	}
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/btw/reply", map[string]any{
		"cascadeId": "f14-side-a2",
		"message":   "backfilled reply",
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/btw/reply(f14-side-a2) failed: code=%d err=%v body=%s", code, err, string(body))
	}
	m3AssertNoLSRequests(t, lsB, "NodeB after btw/list backfill", "GetAllCascadeTrajectories", "GetCascadeTrajectory", "SendUserCascadeMessage")
}

func TestTier1_F14_LocalParentBtwStartIndexesCascadeToLocalNode(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: hubEnv.WorkspaceRoot, NodeTag: "f14-loc"})
	hubLS.AddCascade("f14-local-p", "Local Parent", "", nil)

	nodeBEnv := NewNodeEnv(t)
	nodeBCreds, err := hub.LoadOrCreateNodeCredentials(nodeBEnv.DataDir, "NodeB-WriteDef")
	if err != nil {
		t.Fatalf("LoadOrCreateNodeCredentials: %v", err)
	}
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "F14-Local-Hub",
		MockLS:       hubLS,
		WriteDefault: nodeBCreds.NodeID,
		ProbeTimeout: 500 * time.Millisecond,
		ListTimeout:  1000 * time.Millisecond,
	})
	lsB := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeBEnv.WorkspaceRoot, NodeTag: "f14-rem-b"})
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "NodeB-WriteDef", Env: nodeBEnv, MockLS: lsB})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F14Phone4", "ios", false)
	m3WarmCascadeIndex(t, client)

	var startOut struct {
		CascadeID string `json:"cascadeId"`
	}
	code, body, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", map[string]any{
		"parentCascadeId": "f14-local-p",
		"question":        "local side",
	}, &startOut)
	if err != nil || code != http.StatusOK || startOut.CascadeID == "" {
		t.Fatalf("POST /gateway/btw/start on local parent failed: code=%d err=%v body=%s", code, err, string(body))
	}

	lsB.ResetRequests()
	hubLS.ResetRequests()
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/btw/reply", map[string]any{
		"cascadeId": startOut.CascadeID,
		"message":   "follow up local",
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/btw/reply on local side failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if got := len(hubLS.RequestsFor("SendUserCascadeMessage")); got != 1 {
		t.Fatalf("expected 1 SendUserCascadeMessage on local LS, got %d", got)
	}
	m3AssertNoLSRequests(t, lsB, "NodeB after local btw/start", "SendUserCascadeMessage", "GetAllCascadeTrajectories", "GetCascadeTrajectory")
}

func TestTier1_F14_LocalParentCascadeForkIndexesNewCascadeToLocalNode(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: hubEnv.WorkspaceRoot, NodeTag: "f14-fork-loc"})
	hubLS.AddCascade("f14-fork-local-p", "Local Fork Parent", "", nil)

	nodeBEnv := NewNodeEnv(t)
	nodeBCreds, err := hub.LoadOrCreateNodeCredentials(nodeBEnv.DataDir, "NodeB-ForkDef")
	if err != nil {
		t.Fatalf("LoadOrCreateNodeCredentials: %v", err)
	}
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "F14-LocalFork-Hub",
		MockLS:       hubLS,
		WriteDefault: nodeBCreds.NodeID,
		ProbeTimeout: 500 * time.Millisecond,
		ListTimeout:  1000 * time.Millisecond,
	})
	lsB := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeBEnv.WorkspaceRoot, NodeTag: "f14-fork-b"})
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "NodeB-ForkDef", Env: nodeBEnv, MockLS: lsB})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F14Phone5", "ios", false)
	m3WarmCascadeIndex(t, client)

	var forkOut struct {
		NewCascadeID string `json:"newCascadeId"`
		CascadeID    string `json:"cascadeId"`
	}
	code, body, err := client.DoJSON(http.MethodPost, "/gateway/cascade/fork", map[string]any{
		"cascadeId": "f14-fork-local-p",
		"stepIndex": 1,
	}, &forkOut)
	forkID := forkOut.NewCascadeID
	if forkID == "" {
		forkID = forkOut.CascadeID
	}
	if err != nil || code != http.StatusOK || forkID == "" {
		t.Fatalf("POST /gateway/cascade/fork on local parent failed: code=%d err=%v body=%s", code, err, string(body))
	}

	lsB.ResetRequests()
	hubLS.ResetRequests()
	code, body, err = client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		map[string]any{"cascadeId": forkID, "items": []map[string]any{{"text": "on local fork"}}},
		nil,
	)
	if err != nil || code != http.StatusOK {
		t.Fatalf("SendUserCascadeMessage on local fork failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if got := len(hubLS.RequestsFor("SendUserCascadeMessage")); got != 1 {
		t.Fatalf("expected 1 SendUserCascadeMessage on local LS, got %d", got)
	}
	m3AssertNoLSRequests(t, lsB, "NodeB after local cascade/fork", "SendUserCascadeMessage", "GetAllCascadeTrajectories", "GetCascadeTrajectory")
}

func TestTier1_F14_LocalParentBtwListBackfillsLocalSideQuestions(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: hubEnv.WorkspaceRoot, NodeTag: "f14-ll"})
	hubLS.AddCascade("f14-locallist-p", "Local List Parent", "", nil)

	nodeBEnv := NewNodeEnv(t)
	nodeBCreds, err := hub.LoadOrCreateNodeCredentials(nodeBEnv.DataDir, "NodeB-ListDef")
	if err != nil {
		t.Fatalf("LoadOrCreateNodeCredentials: %v", err)
	}
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "F14-LocalList-Hub",
		MockLS:       hubLS,
		WriteDefault: nodeBCreds.NodeID,
		ProbeTimeout: 500 * time.Millisecond,
		ListTimeout:  1000 * time.Millisecond,
	})
	lsB := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeBEnv.WorkspaceRoot, NodeTag: "f14-ll-b"})
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "NodeB-ListDef", Env: nodeBEnv, MockLS: lsB})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F14Phone6", "ios", false)
	m3WarmCascadeIndex(t, client)

	hubLS.AddCascade("f14-locallist-s1", "Local Side 1", "", map[string]any{
		"trajectoryMetadata": map[string]any{
			"workspaceUris":        []string{"file://" + filepath.ToSlash(hubEnv.WorkspaceRoot)},
			"parentConversationId": "f14-locallist-p",
		},
	})
	code, body, err := client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/UpdateConversationAnnotations",
		map[string]any{
			"cascadeId":        "f14-locallist-p",
			"mergeAnnotations": true,
			"annotations": map[string]any{
				"sideQuestionCascadeIds": []string{"f14-locallist-s1"},
			},
		},
		nil,
	)
	if err != nil || code != http.StatusOK {
		t.Fatalf("UpdateConversationAnnotations failed: code=%d err=%v body=%s", code, err, string(body))
	}
	time.Sleep(1100 * time.Millisecond)

	var listResp struct {
		Items []struct {
			CascadeID string `json:"cascadeId"`
		} `json:"items"`
	}
	code, body, err = client.DoJSON(http.MethodGet, "/gateway/btw/list?cascadeId=f14-locallist-p", nil, &listResp)
	if err != nil || code != http.StatusOK || len(listResp.Items) == 0 {
		t.Fatalf("GET /gateway/btw/list failed: code=%d err=%v body=%s", code, err, string(body))
	}

	lsB.ResetRequests()
	hubLS.ResetRequests()
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/btw/reply", map[string]any{
		"cascadeId": "f14-locallist-s1",
		"message":   "reply local backfilled",
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/btw/reply(f14-locallist-s1) failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if got := len(hubLS.RequestsFor("SendUserCascadeMessage")); got != 1 {
		t.Fatalf("expected 1 SendUserCascadeMessage on local LS, got %d", got)
	}
	m3AssertNoLSRequests(t, lsB, "NodeB after local btw/list backfill", "SendUserCascadeMessage", "GetAllCascadeTrajectories", "GetCascadeTrajectory")
}

// =========================================================================
// Feature F15 (Tier 1): /gateway/slash-commands Read-Only, Focus & Aggregation
// =========================================================================

func TestTier1_F15_SlashCommandsAllowedOnReadOnlyNodeForGetAndPost(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	nodeEnv := NewNodeEnv(t)
	roCreds, err := hub.LoadOrCreateNodeCredentials(nodeEnv.DataDir, "NodeA-RO-Slash")
	if err != nil {
		t.Fatalf("LoadOrCreateNodeCredentials: %v", err)
	}
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:             hubEnv,
		Name:            "F15-RO-Hub",
		Headless:        true,
		ReadOnlyDefault: roCreds.NodeID,
		ProbeTimeout:    500 * time.Millisecond,
		ListTimeout:     1000 * time.Millisecond,
	})
	lsA := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "ro-slash"})
	lsA.SlashCommands = []map[string]any{
		{"info": map[string]any{"name": "ro-skill", "type": "SLASH_COMMAND_TYPE_SKILL"}, "title": "RO Skill", "description": "Skill on RO node"},
	}
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "NodeA-RO-Slash", Env: nodeEnv, MockLS: lsA, ReadOnly: true})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F15ROPhone", "ios", false)

	for _, method := range []string{http.MethodGet, http.MethodPost} {
		var reqBody any
		if method == http.MethodPost {
			reqBody = map[string]any{}
		}
		var resp proxy.SlashCommandsResponse
		code, body, err := client.DoJSON(method, "/gateway/slash-commands", reqBody, &resp)
		if err != nil || code != http.StatusOK {
			t.Fatalf("%s /gateway/slash-commands on ReadOnly node failed: code=%d err=%v body=%s", method, code, err, string(body))
		}
		if _, ok := m3HasSlashCommandNamed(resp.Commands, "ro-skill"); !ok {
			t.Fatalf("%s /gateway/slash-commands missing ro-skill: %+v", method, resp.Commands)
		}
	}
}

func TestTier1_F15_DeviceFocusRoutingFollowsRecentCascadeInteraction(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: hubEnv.WorkspaceRoot, NodeTag: "f15-loc"})
	hubLS.SlashCommands = []map[string]any{
		{"info": map[string]any{"name": "skill-local", "type": "SLASH_COMMAND_TYPE_SKILL"}, "title": "Local Skill"},
	}
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "F15-Focus-Hub",
		MockLS:       hubLS,
		ProbeTimeout: 500 * time.Millisecond,
		ListTimeout:  1000 * time.Millisecond,
	})

	lsB := NewMockLanguageServer(t, MockLSOptions{NodeTag: "f15-b"})
	lsB.SlashCommands = []map[string]any{
		{"info": map[string]any{"name": "skill-b", "type": "SLASH_COMMAND_TYPE_SKILL", "modelFacingText": "<SKILL_B>"}, "title": "Skill B"},
	}
	lsB.AddCascade("f15-cid-b", "NodeB Chat", "", nil)
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "NodeB-Focus", MockLS: lsB})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "AppStorePhone", "ios", false)
	m3WarmCascadeIndex(t, client)

	// Client interacts with f15-cid-b on NodeB -> establishes per-device active focus on NodeB.
	code, body, err := client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		map[string]any{"cascadeId": "f15-cid-b", "items": []map[string]any{{"text": "hello node b"}}},
		nil,
	)
	if err != nil || code != http.StatusOK {
		t.Fatalf("SendUserCascadeMessage(f15-cid-b) failed: code=%d err=%v body=%s", code, err, string(body))
	}

	// Unmodified App Store client requests /gateway/slash-commands with NO cascadeId or nodeId.
	var scResp proxy.SlashCommandsResponse
	code, body, err = client.DoJSON(http.MethodGet, "/gateway/slash-commands", nil, &scResp)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET /gateway/slash-commands failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if _, ok := m3HasSlashCommandNamed(scResp.Commands, "skill-b"); !ok {
		t.Fatalf("expected skill-b from focused NodeB, got %+v", scResp.Commands)
	}
	if _, ok := m3HasSlashCommandNamed(scResp.Commands, "skill-local"); ok {
		t.Fatalf("did not expect skill-local when focused on NodeB: %+v", scResp.Commands)
	}

	// Sending /skill-b to f15-cid-b succeeds (no 400 unknown slash command).
	code, body, err = client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		map[string]any{
			"cascadeId": "f15-cid-b",
			"items":     []map[string]any{{"item": map[string]any{"slashCommand": map[string]any{"info": map[string]any{"name": "skill-b"}}}}},
		},
		nil,
	)
	if err != nil || code != http.StatusOK {
		t.Fatalf("SendUserCascadeMessage(/skill-b on f15-cid-b) failed: code=%d err=%v body=%s", code, err, string(body))
	}
}

func TestTier1_F15_MultiDeviceIndependentFocusIsolation(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "F15-MultiDev-Hub",
		Headless:     true,
		ProbeTimeout: 500 * time.Millisecond,
		ListTimeout:  1000 * time.Millisecond,
	})

	lsA := NewMockLanguageServer(t, MockLSOptions{NodeTag: "md-a"})
	lsA.SlashCommands = []map[string]any{
		{"info": map[string]any{"name": "skill-a", "type": "SLASH_COMMAND_TYPE_SKILL"}, "title": "Skill A"},
	}
	lsA.AddCascade("f15-c-a", "Chat A", "", nil)
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "NodeA-MD", MockLS: lsA})

	lsB := NewMockLanguageServer(t, MockLSOptions{NodeTag: "md-b"})
	lsB.SlashCommands = []map[string]any{
		{"info": map[string]any{"name": "skill-b", "type": "SLASH_COMMAND_TYPE_SKILL"}, "title": "Skill B"},
	}
	lsB.AddCascade("f15-c-b", "Chat B", "", nil)
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "NodeB-MD", MockLS: lsB})

	c1 := hubStack.NewClient()
	c1.PairViaSessionAndCode(t, hubEnv.AdminToken, "Device-1", "ios", false)
	c2 := hubStack.NewClient()
	c2.PairViaSessionAndCode(t, hubEnv.AdminToken, "Device-2", "android", false)
	if c1.DeviceID == "" || c2.DeviceID == "" || c1.DeviceID == c2.DeviceID {
		t.Fatalf("expected distinct non-empty DeviceIDs after pairing, got c1=%q c2=%q", c1.DeviceID, c2.DeviceID)
	}
	if c1.ForwardedHeaders == nil {
		c1.ForwardedHeaders = make(map[string]string)
	}
	if c2.ForwardedHeaders == nil {
		c2.ForwardedHeaders = make(map[string]string)
	}
	c1.ForwardedHeaders["X-Forwarded-For"] = "198.51.100.11"
	c2.ForwardedHeaders["X-Forwarded-For"] = "198.51.100.12"
	m3WarmCascadeIndex(t, c1)

	if code, body, err := c1.DoJSON(http.MethodGet, "/gateway/cascade/messages?cascadeId=f15-c-a", nil, nil); err != nil || code != http.StatusOK {
		t.Fatalf("c1 interact f15-c-a failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := c2.DoJSON(http.MethodGet, "/gateway/cascade/messages?cascadeId=f15-c-b", nil, nil); err != nil || code != http.StatusOK {
		t.Fatalf("c2 interact f15-c-b failed: code=%d err=%v body=%s", code, err, string(body))
	}

	var r1, r2 proxy.SlashCommandsResponse
	if code, body, err := c1.DoJSON(http.MethodGet, "/gateway/slash-commands", nil, &r1); err != nil || code != http.StatusOK {
		t.Fatalf("c1 slash-commands failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := c2.DoJSON(http.MethodGet, "/gateway/slash-commands", nil, &r2); err != nil || code != http.StatusOK {
		t.Fatalf("c2 slash-commands failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if _, ok := m3HasSlashCommandNamed(r1.Commands, "skill-a"); !ok {
		t.Fatalf("c1 expected skill-a, got %+v", r1.Commands)
	}
	if _, ok := m3HasSlashCommandNamed(r1.Commands, "skill-b"); ok {
		t.Fatalf("c1 expected isolation from skill-b, got %+v", r1.Commands)
	}
	if _, ok := m3HasSlashCommandNamed(r2.Commands, "skill-b"); !ok {
		t.Fatalf("c2 expected skill-b, got %+v", r2.Commands)
	}
	if _, ok := m3HasSlashCommandNamed(r2.Commands, "skill-a"); ok {
		t.Fatalf("c2 expected isolation from skill-a, got %+v", r2.Commands)
	}
}

func TestTier1_F15_UnfocusedClientAggregatesSlashCommandsWithNodeLabels(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "F15-Agg-Hub",
		Headless:     true,
		ProbeTimeout: 500 * time.Millisecond,
		ListTimeout:  1000 * time.Millisecond,
	})

	lsA := NewMockLanguageServer(t, MockLSOptions{NodeTag: "agg-a"})
	lsA.SlashCommands = []map[string]any{
		{"info": map[string]any{"name": "skill-alpha", "type": "SLASH_COMMAND_TYPE_SKILL"}, "title": "Skill Alpha", "description": "Alpha tool"},
	}
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "Alpha", MockLS: lsA})

	lsB := NewMockLanguageServer(t, MockLSOptions{NodeTag: "agg-b"})
	lsB.SlashCommands = []map[string]any{
		{"info": map[string]any{"name": "skill-beta", "type": "SLASH_COMMAND_TYPE_SKILL"}, "title": "Skill Beta", "description": "Beta tool"},
	}
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "Beta", MockLS: lsB})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "FreshPhone", "ios", false)

	var resp proxy.SlashCommandsResponse
	code, body, err := client.DoJSON(http.MethodGet, "/gateway/slash-commands?refresh=1", nil, &resp)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET /gateway/slash-commands?refresh=1 failed: code=%d err=%v body=%s", code, err, string(body))
	}

	sa, okA := m3HasSlashCommandNamed(resp.Commands, "skill-alpha")
	sb, okB := m3HasSlashCommandNamed(resp.Commands, "skill-beta")
	if !okA || !okB {
		t.Fatalf("expected both skill-alpha and skill-beta in unfocused aggregation, got %+v", resp.Commands)
	}
	if !strings.Contains(sa.Title+sa.Description, "Alpha") {
		t.Fatalf("expected node label Alpha on skill-alpha, got %+v", sa)
	}
	if !strings.Contains(sb.Title+sb.Description, "Beta") {
		t.Fatalf("expected node label Beta on skill-beta, got %+v", sb)
	}
	wfCount, btwCount := 0, 0
	for _, c := range resp.Commands {
		switch c.Name {
		case "workflow":
			wfCount++
		case "btw":
			btwCount++
		}
	}
	if wfCount != 1 || btwCount != 1 {
		t.Fatalf("expected deduplicated workflow (%d) and btw (%d) system commands, got %+v", wfCount, btwCount, resp.Commands)
	}
}

func TestTier1_F15_ExplicitCascadeIdAndNodeIdOverrideFocus(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "F15-Override-Hub",
		Headless:     true,
		ProbeTimeout: 500 * time.Millisecond,
		ListTimeout:  1000 * time.Millisecond,
	})

	lsA := NewMockLanguageServer(t, MockLSOptions{NodeTag: "ov-a"})
	lsA.SlashCommands = []map[string]any{
		{"info": map[string]any{"name": "skill-a", "type": "SLASH_COMMAND_TYPE_SKILL"}, "title": "Skill A"},
	}
	lsA.AddCascade("f15-ov-a", "Ov A", "", nil)
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "NodeA-Ov", MockLS: lsA})

	lsB := NewMockLanguageServer(t, MockLSOptions{NodeTag: "ov-b"})
	lsB.SlashCommands = []map[string]any{
		{"info": map[string]any{"name": "skill-b", "type": "SLASH_COMMAND_TYPE_SKILL"}, "title": "Skill B"},
	}
	lsB.AddCascade("f15-ov-b", "Ov B", "", nil)
	nodeB := StartLANNode(t, hubStack, NodeStackOptions{Name: "NodeB-Ov", MockLS: lsB})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "OverridePhone", "ios", false)
	m3WarmCascadeIndex(t, client)

	// Focus on NodeA first.
	if code, body, err := client.DoJSON(http.MethodGet, "/gateway/cascade/messages?cascadeId=f15-ov-a", nil, nil); err != nil || code != http.StatusOK {
		t.Fatalf("focus NodeA failed: code=%d err=%v body=%s", code, err, string(body))
	}

	for _, tc := range []struct {
		method string
		path   string
		req    any
	}{
		{http.MethodGet, "/gateway/slash-commands?cascadeId=f15-ov-b", nil},
		{http.MethodPost, "/gateway/slash-commands", map[string]any{"cascadeId": "f15-ov-b"}},
		{http.MethodPost, "/gateway/slash-commands", map[string]any{"nodeId": nodeB.NodeID}},
	} {
		var resp proxy.SlashCommandsResponse
		code, body, err := client.DoJSON(tc.method, tc.path, tc.req, &resp)
		if err != nil || code != http.StatusOK {
			t.Fatalf("%s %s override failed: code=%d err=%v body=%s", tc.method, tc.path, code, err, string(body))
		}
		if _, ok := m3HasSlashCommandNamed(resp.Commands, "skill-b"); !ok {
			t.Fatalf("%s %s expected skill-b override, got %+v", tc.method, tc.path, resp.Commands)
		}
		if _, ok := m3HasSlashCommandNamed(resp.Commands, "skill-a"); ok {
			t.Fatalf("%s %s did not expect skill-a when overridden to NodeB, got %+v", tc.method, tc.path, resp.Commands)
		}
	}
}

func TestTier1_F15_FocusSwitchesDynamicallyAcrossLocalAndTunnelNodes(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: hubEnv.WorkspaceRoot, NodeTag: "dyn-loc"})
	hubLS.SlashCommands = []map[string]any{
		{"info": map[string]any{"name": "skill-local", "type": "SLASH_COMMAND_TYPE_SKILL"}, "title": "Local Skill"},
	}
	hubLS.AddCascade("f15-loc-1", "Local Dyn", "", nil)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F15-Dyn-Hub",
		MockLS:        hubLS,
		UseTLS:        true,
		TunnelEnabled: true,
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	tunLS := NewMockLanguageServer(t, MockLSOptions{NodeTag: "dyn-tun"})
	tunLS.SlashCommands = []map[string]any{
		{"info": map[string]any{"name": "skill-tun", "type": "SLASH_COMMAND_TYPE_SKILL"}, "title": "Tunnel Skill"},
	}
	tunLS.AddCascade("f15-tun-1", "Tunnel Dyn", "", nil)
	_ = StartTunnelNode(t, hubStack, NodeStackOptions{Name: "Tun-Dyn", MockLS: tunLS})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "DynPhone", "ios", false)
	m3WarmCascadeIndex(t, client)

	// Step 1: interact with local cascade -> /gateway/slash-commands returns skill-local.
	if code, body, err := client.DoJSON(http.MethodGet, "/gateway/cascade/messages?cascadeId=f15-loc-1", nil, nil); err != nil || code != http.StatusOK {
		t.Fatalf("interact f15-loc-1 failed: code=%d err=%v body=%s", code, err, string(body))
	}
	var resp1 proxy.SlashCommandsResponse
	if code, body, err := client.DoJSON(http.MethodGet, "/gateway/slash-commands", nil, &resp1); err != nil || code != http.StatusOK {
		t.Fatalf("first slash-commands failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if _, ok := m3HasSlashCommandNamed(resp1.Commands, "skill-local"); !ok {
		t.Fatalf("expected skill-local after local interaction, got %+v", resp1.Commands)
	}

	// Step 2: interact with tunnel cascade -> /gateway/slash-commands switches to skill-tun.
	if code, body, err := client.DoJSON(http.MethodGet, "/gateway/cascade/messages?cascadeId=f15-tun-1", nil, nil); err != nil || code != http.StatusOK {
		t.Fatalf("interact f15-tun-1 failed: code=%d err=%v body=%s", code, err, string(body))
	}
	var resp2 proxy.SlashCommandsResponse
	if code, body, err := client.DoJSON(http.MethodGet, "/gateway/slash-commands", nil, &resp2); err != nil || code != http.StatusOK {
		t.Fatalf("second slash-commands failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if _, ok := m3HasSlashCommandNamed(resp2.Commands, "skill-tun"); !ok {
		t.Fatalf("expected skill-tun after tunnel interaction, got %+v", resp2.Commands)
	}
	if _, ok := m3HasSlashCommandNamed(resp2.Commands, "skill-local"); ok {
		t.Fatalf("did not expect skill-local after switching focus to tunnel node, got %+v", resp2.Commands)
	}
}
