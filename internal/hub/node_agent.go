package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"time"

	"antigravity-mobile/internal/i18n"
	"antigravity-mobile/internal/notifier"
	"antigravity-mobile/internal/proxy"
)

// NodeAgentOptions configures a LAN mgy gateway (standalone or dedicated `mgy node`) participating in Hub discovery/pairing.
type NodeAgentOptions struct {
	DataDir              string
	NodeID               string // optional explicit node ID (overrides auto-generated local ID)
	NodeName             string
	HTTPPort             int
	AdvertiseBaseURL     string // optional explicit LAN URL (e.g. "http://192.168.50.12:58900")
	AutoAdvertiseBaseURL string // auto-detected local LAN URL (does not suppress auto-tunnel for remote Hubs)
	Version              string
	HubURL               string // optional static Hub URL; if empty in node mode, auto-discovers via UDP
	HubSecret            string
	EnrollToken          string // optional short-lived single-use enrollment token (mgy_enroll_...)
	JoinCode             string
	DiscoveryPort        int
	DisableDiscovery     bool
	UseTunnel            bool   // force outbound reverse WSS/yamux tunnel to Hub
	LocalTarget          string // local HTTP addr forwarded by tunnel (defaults to 127.0.0.1:HTTPPort)
	InsecureSkipVerify   bool   // skip TLS verification for self-signed reverse-proxy Hub URLs
	ListenLoopback       bool   // when true in PassiveStandalone mode, skip LAN UDP discovery
	PassiveStandalone    bool   // true for ordinary `mgy`: passive discovery only, requires secondary pair code
	IsLSHealthy          func() bool
	Notifier             *notifier.Notifier
	OnRelayActivated     func()                                  // optional hook invoked when Hub push relay is hot-enabled
	OnPairPrompt         func(hubName, requesterIP, code string) // optional override for terminal prompt (useful in tests)
}

// NodeAgent runs on a LAN mgy gateway: it authenticates incoming Hub requests via dedicated node tokens,
// responds to LAN discovery probes, supports secondary confirmation-code pairing from Hubs, and relays
// local push/Live Activity events to authorized Hubs.
type NodeAgent struct {
	opts   NodeAgentOptions
	client *http.Client

	mu             sync.RWMutex
	creds          NodeCredentials
	hubURL         string
	pinnedHubURL   string // non-empty when HubURL was explicitly configured via -hub / MGY_HUB_URL
	nodeToken      string
	prevNodeToken  string
	prevTokenUntil time.Time
	enrollToken    string
	hubName        string
	joined         bool
	links          map[string]HubLink
	relayEnabled   bool

	pairMu      sync.Mutex
	challenges  map[string]*hubPairChallenge
	pairLimiter *slidingRateLimiter
}

// NewNodeAgent initializes a NodeAgent, loading persistent node identity and any previously authorized Hub links.
func NewNodeAgent(opts NodeAgentOptions) (*NodeAgent, error) {
	creds, err := LoadOrCreateNodeCredentials(opts.DataDir, opts.NodeName)
	if err != nil {
		return nil, err
	}
	changed := false
	if explicitID := SanitizeNodeID(opts.NodeID); explicitID != "" && !strings.EqualFold(explicitID, LocalNodeID) && creds.NodeID != explicitID {
		creds.NodeID = explicitID
		changed = true
	}
	if name := strings.TrimSpace(opts.NodeName); name != "" && creds.NodeName != name {
		creds.NodeName = name
		changed = true
	}
	enrollTok := strings.TrimSpace(opts.EnrollToken)
	pinnedHub := ""
	if !opts.PassiveStandalone {
		prevHubURL := NormalizeHubHTTPURL(creds.HubURL)
		if hubURL := NormalizeHubHTTPURL(opts.HubURL); hubURL != "" {
			pinnedHub = hubURL
			if prevHubURL != "" && prevHubURL != hubURL {
				// Switching to a different Hub must never carry over credentials bound to the previous Hub.
				slog.Info("[HubNode] Target Hub URL changed; clearing previous Hub credentials for re-enrollment",
					"prev_hub", prevHubURL, "new_hub", hubURL)
				creds.NodeToken = ""
				creds.HubSecret = ""
				changed = true
			}
			if creds.HubURL != hubURL {
				creds.HubURL = hubURL
				changed = true
			}
		}
		if sec := strings.TrimSpace(opts.HubSecret); sec != "" {
			if IsEnrollToken(sec) {
				if enrollTok == "" {
					enrollTok = sec
				}
				opts.HubSecret = ""
			} else {
				if creds.HubSecret != sec {
					creds.HubSecret = sec
					changed = true
				}
				// Never overwrite a Hub-issued independent random token (mgy_ntok_...) with a derived fallback.
				if creds.NodeToken == "" {
					creds.NodeToken = DeriveNodeToken(sec, creds.NodeID)
					changed = true
				}
			}
		}
	}
	if changed {
		_ = SaveNodeCredentials(opts.DataDir, creds)
	}

	persistedLinks, err := LoadHubLinks(opts.DataDir)
	if err != nil {
		slog.Warn("[HubNode] Failed to load hub_links.json (starting with empty links)", "err", err)
	}
	linkMap := make(map[string]HubLink, len(persistedLinks))
	for _, lk := range persistedLinks {
		linkMap[lk.HubID] = lk
	}

	client := &http.Client{Transport: newNodeTransport(), Timeout: 4 * time.Second, CheckRedirect: strictNoCrossOriginRedirect}
	if !opts.PassiveStandalone {
		client = newNodeAgentHTTPClient(opts.InsecureSkipVerify)
	}

	a := &NodeAgent{
		opts:         opts,
		client:       client,
		creds:        creds,
		pinnedHubURL: pinnedHub,
		enrollToken:  enrollTok,
		links:        linkMap,
		challenges:   make(map[string]*hubPairChallenge),
		pairLimiter:  newSlidingRateLimiter(),
	}
	if !opts.PassiveStandalone {
		a.hubURL = creds.HubURL
		a.nodeToken = creds.NodeToken
	}

	// Hook Notifier immediately for dedicated `mgy node` mode, or for standalone `mgy` that already has linked Hubs.
	// Standalone hosts with zero Hub links hot-attach EnableHubRelay only once a Hub is authorized.
	if !opts.PassiveStandalone || len(linkMap) > 0 {
		a.ensureHubRelayEnabled()
	}
	return a, nil
}

func (a *NodeAgent) ensureHubRelayEnabled() {
	a.mu.Lock()
	if a.relayEnabled || a.opts.Notifier == nil {
		a.mu.Unlock()
		return
	}
	a.relayEnabled = true
	notif := a.opts.Notifier
	onActivated := a.opts.OnRelayActivated
	a.mu.Unlock()

	notif.EnableHubRelay(
		&nodePushRelaySender{agent: a},
		func(details *proxy.TrajectoryDetails) {
			a.forwardLiveActivity(details)
		},
		func(cascadeID, title, state string, totalSteps int) {
			a.forwardLiveActivityEnd(cascadeID, title, state, totalSteps)
		},
	)
	if onActivated != nil {
		onActivated()
	}
}

// NodeID returns this node's stable cluster identifier.
func (a *NodeAgent) NodeID() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.creds.NodeID
}

// NodeName returns this node's display name.
func (a *NodeAgent) NodeName() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.creds.NodeName
}

// HubURL returns the currently configured or discovered Hub URL (used in `mgy node` mode).
func (a *NodeAgent) HubURL() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.hubURL
}

// ValidateHubRequestToken checks whether an incoming token from a Hub matches either
// this node's dedicated node token (`mgy node`) or any authorized Hub link (`hub_links.json`).
func (a *NodeAgent) ValidateHubRequestToken(token string) (string, bool) {
	token = strings.TrimSpace(token)
	if token == "" {
		return "", false
	}
	a.mu.RLock()
	want := a.nodeToken
	prev := a.prevNodeToken
	prevUntil := a.prevTokenUntil
	nodeID := a.creds.NodeID
	for _, lk := range a.links {
		if lk.NodeToken != "" && ConstantTimeEquals(token, lk.NodeToken) {
			hubID := lk.HubID
			a.mu.RUnlock()
			return "hub-controller:" + hubID, true
		}
	}
	a.mu.RUnlock()
	if want != "" && ConstantTimeEquals(token, want) {
		return "hub-controller:" + nodeID, true
	}
	if prev != "" && time.Now().Before(prevUntil) && ConstantTimeEquals(token, prev) {
		return "hub-controller:" + nodeID, true
	}
	return "", false
}

func (a *NodeAgent) effectiveLANAdvertiseURL() string {
	if u := NormalizeBaseURL(a.opts.AdvertiseBaseURL); u != "" {
		return u
	}
	return NormalizeBaseURL(a.opts.AutoAdvertiseBaseURL)
}

// Start begins LAN discovery responder and (for `mgy node` mode) Hub registration/heartbeat loop.
func (a *NodeAgent) Start(ctx context.Context) {
	if !a.opts.DisableDiscovery && !(a.opts.PassiveStandalone && a.opts.ListenLoopback) {
		modeStr := "node"
		var onHubFound func(hubURL, hubName string)
		clusterSecret := a.opts.HubSecret
		if a.opts.PassiveStandalone {
			modeStr = "standalone"
			clusterSecret = "" // standalone hosts require explicit secondary confirmation code; never auto-join
		} else {
			if a.pinnedHubURL != "" || a.shouldUseTunnel() {
				// Never advertise cluster secret fingerprint over UDP LAN when pinned to an explicit Hub or tunnel.
				clusterSecret = ""
			}
			onHubFound = func(hubURL, hubName string) {
				discURL := NormalizeHubHTTPURL(hubURL)
				if discURL == "" {
					return
				}
				// Security: when an explicit -hub URL is configured (or tunnel mode is active),
				// strictly lock credential transmission to that Hub and ignore rogue LAN discoveries.
				if a.pinnedHubURL != "" && discURL != a.pinnedHubURL {
					slog.Debug("[HubNode] Ignoring LAN-discovered Hub because target Hub URL is pinned",
						"discovered", discURL, "pinned", a.pinnedHubURL)
					return
				}
				if a.shouldUseTunnel() {
					return
				}
				a.mu.Lock()
				if a.hubURL != "" && NormalizeHubHTTPURL(a.hubURL) != discURL {
					a.mu.Unlock()
					slog.Debug("[HubNode] Ignoring LAN-discovered Hub because node is already bound to another Hub",
						"discovered", discURL, "bound", a.hubURL)
					return
				}
				needRegister := a.hubURL == "" || !a.joined
				if a.hubURL == "" {
					a.hubURL = discURL
				}
				a.mu.Unlock()
				if needRegister {
					go func() {
						if err := a.RegisterWithHub(ctx, discURL); err != nil {
							slog.Debug("[HubNode] Auto-register with discovered Hub deferred", "hub", discURL, "err", err)
						}
					}()
				}
			}
		}

		StartNodeDiscoveryResponder(ctx, NodeAnnouncerConfig{
			NodeID:        a.NodeID(),
			NodeName:      a.NodeName(),
			Mode:          modeStr,
			HTTPPort:      a.opts.HTTPPort,
			Version:       a.opts.Version,
			DiscoveryPort: a.opts.DiscoveryPort,
			ClusterSecret: clusterSecret,
			PassiveOnly:   a.opts.PassiveStandalone,
			IsLSHealthy:   a.opts.IsLSHealthy,
			OnHubFound:    onHubFound,
		})
	}

	if a.opts.PassiveStandalone {
		return
	}

	if a.shouldUseTunnel() {
		go a.runTunnelLoop(ctx)
		return
	}

	// If an explicit or persisted Hub URL is configured in `mgy node` mode, register immediately and retry until joined.
	go func() {
		tryJoin := func() {
			a.mu.RLock()
			target := a.hubURL
			joined := a.joined
			a.mu.RUnlock()
			if target == "" || joined {
				return
			}
			if err := a.RegisterWithHub(ctx, target); err != nil {
				slog.Warn("[HubNode] Failed to register with Hub (will retry)", "hub", target, "err", err)
			}
		}

		tryJoin()
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				tryJoin()
			}
		}
	}()
}

// RegisterWithHub registers this node with the specified Hub URL using HubSecret or JoinCode (`mgy node` mode).
func (a *NodeAgent) RegisterWithHub(ctx context.Context, hubURL string) error {
	hubURL = NormalizeHubHTTPURL(hubURL)
	if hubURL == "" {
		return fmt.Errorf("hub url is required")
	}
	if a.pinnedHubURL != "" && hubURL != a.pinnedHubURL {
		return fmt.Errorf("refusing to send node credentials to unconfigured hub %s (pinned to %s)", hubURL, a.pinnedHubURL)
	}

	a.mu.RLock()
	creds := a.creds
	hubMatchesCreds := creds.HubURL != "" && NormalizeHubHTTPURL(creds.HubURL) == hubURL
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
	curToken := ""
	if hubMatchesCreds {
		curToken = a.nodeToken
	}
	a.mu.RUnlock()

	if secret == "" && code == "" && enroll == "" && curToken == "" {
		return fmt.Errorf("hub secret, enroll token, join code, or node token is required to register")
	}

	advURL := a.effectiveLANAdvertiseURL()
	advPort := a.opts.HTTPPort
	transportMode := TransportLAN
	if a.shouldUseTunnel() {
		transportMode = TransportTunnel
		advURL = ""
		advPort = 0
	}

	reqPayload := RegisterNodeRequest{
		NodeID:      creds.NodeID,
		Name:        creds.NodeName,
		BaseURL:     advURL,
		Port:        advPort,
		OS:          runtime.GOOS,
		Version:     a.opts.Version,
		Transport:   transportMode,
		Secret:      secret,
		JoinCode:    code,
		EnrollToken: enroll,
		NodeToken:   curToken,
	}
	raw, err := json.Marshal(reqPayload)
	if err != nil {
		return err
	}

	rctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, hubURL+"/api/v1/hub/register", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("hub register HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	var parsed RegisterNodeResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return err
	}

	a.mu.RLock()
	nextCreds := a.creds
	if parsed.NodeToken != "" {
		nextCreds.NodeToken = parsed.NodeToken
	}
	if parsed.NodeID != "" {
		nextCreds.NodeID = parsed.NodeID
	}
	nextCreds.HubURL = hubURL
	a.mu.RUnlock()

	if err := SaveNodeCredentials(a.opts.DataDir, nextCreds); err != nil {
		return fmt.Errorf("persist node credentials after registration: %w", err)
	}

	a.mu.Lock()
	a.hubURL = hubURL
	a.hubName = parsed.HubName
	if parsed.NodeToken != "" && a.nodeToken != parsed.NodeToken {
		if a.nodeToken != "" {
			a.prevNodeToken = a.nodeToken
			a.prevTokenUntil = time.Now().Add(15 * time.Second)
		}
		a.nodeToken = parsed.NodeToken
		a.creds.NodeToken = parsed.NodeToken
	}
	if parsed.NodeID != "" {
		a.creds.NodeID = parsed.NodeID
	}
	if a.enrollToken != "" {
		a.enrollToken = ""
	}
	a.creds.HubURL = hubURL
	a.joined = true
	credsCopy := a.creds
	a.mu.Unlock()

	slog.Info("[HubNode] Connected to Multigravity Hub", "hub", hubURL, "hub_name", parsed.HubName, "node_id", credsCopy.NodeID)
	return nil
}

type hubEventTarget struct {
	hubURL string
	token  string
}

func (a *NodeAgent) eventTargets() (nodeID, nodeName string, targets []hubEventTarget) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	nodeID = a.creds.NodeID
	nodeName = a.creds.NodeName
	seen := make(map[string]bool)
	add := func(u, tok string) {
		u = NormalizeHubHTTPURL(u)
		tok = strings.TrimSpace(tok)
		if u == "" || tok == "" {
			return
		}
		key := u + "|" + tok
		if seen[key] {
			return
		}
		seen[key] = true
		targets = append(targets, hubEventTarget{hubURL: u, token: tok})
	}
	add(a.hubURL, a.nodeToken)
	for _, lk := range a.links {
		add(lk.HubURL, lk.NodeToken)
	}
	return nodeID, nodeName, targets
}

func (a *NodeAgent) postEvent(ctx context.Context, ev NodeEventPayload) error {
	nodeID, nodeName, targets := a.eventTargets()
	if len(targets) == 0 {
		return nil
	}
	ev.NodeID = nodeID
	ev.NodeName = nodeName

	body, err := json.Marshal(ev)
	if err != nil {
		return err
	}

	var firstErr error
	for _, tgt := range targets {
		pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		req, err := http.NewRequestWithContext(pctx, http.MethodPost, tgt.hubURL+"/api/v1/hub/internal/event", bytes.NewReader(body))
		if err != nil {
			cancel()
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(HeaderHubToken, tgt.token)
		req.Header.Set("Authorization", "Bearer "+tgt.token)

		resp, err := a.client.Do(req)
		cancel()
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if (resp.StatusCode < 200 || resp.StatusCode >= 300) && firstErr == nil {
			firstErr = fmt.Errorf("hub event relay HTTP %d", resp.StatusCode)
		}
	}
	return firstErr
}

func (a *NodeAgent) forwardLiveActivity(details *proxy.TrajectoryDetails) {
	if details == nil || details.CascadeID == "" {
		return
	}
	// Strip heavy step & message history so LAN Live Activity relays stay tiny (<4KB).
	trimmed := *details
	trimmed.Steps = nil
	trimmed.AllMessages = nil
	trimmed.QueuedMessages = nil
	go func() {
		_ = a.postEvent(context.Background(), NodeEventPayload{
			Type:      "live_activity",
			CascadeID: trimmed.CascadeID,
			Details:   &trimmed,
		})
	}()
}

func (a *NodeAgent) forwardLiveActivityEnd(cascadeID, title, state string, totalSteps int) {
	if cascadeID == "" {
		return
	}
	go func() {
		_ = a.postEvent(context.Background(), NodeEventPayload{
			Type:       "live_activity_end",
			CascadeID:  cascadeID,
			Title:      title,
			EndState:   state,
			TotalSteps: totalSteps,
		})
	}()
}

type nodePushRelaySender struct {
	agent *NodeAgent
}

func (s *nodePushRelaySender) Send(ctx context.Context, payload notifier.PushPayload) error {
	ev := NodeEventPayload{
		Type:      "push",
		CascadeID: payload.CascadeID,
		Title:     payload.Title,
		Body:      payload.Body,
		URL:       payload.URL,
		Level:     payload.Level,
		Sound:     payload.Sound,
		Category:  payload.Category,
		Silent:    payload.Silent,
		Action:    payload.Action,
	}
	if payload.Localize != nil {
		ev.Localized = make(map[string][2]string, 4)
		for _, lang := range []string{i18n.LangZh, i18n.LangZhHant, i18n.LangEn, i18n.LangJa} {
			t, b := payload.Localize(lang)
			ev.Localized[lang] = [2]string{t, b}
		}
	}
	return s.agent.postEvent(ctx, ev)
}
