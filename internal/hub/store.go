package hub

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	hubNodesFilename       = "hub_nodes.json"
	hubNodeFilename        = "hub_node.json"
	randomNodeTokenPrefix  = "mgy_ntok_"
	enrollTokenPrefix      = "mgy_enroll_"
	defaultJoinCodeTTL     = 15 * time.Minute
	defaultEnrollTokenTTL     = 15 * time.Minute
	maxEnrollTokenTTL         = 24 * time.Hour
	maxActiveEnrollTickets    = 64
	redeemedEnrollTTL         = 3 * time.Minute
	maxRedeemedEnrollReceipts = 128
)

var safeNodeIDRe = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

// persistedHubState is saved to ~/.multigravity/hub_nodes.json (0600).
type persistedHubState struct {
	HubSecret    string       `json:"hub_secret,omitempty"`
	ActiveFilter string       `json:"active_filter,omitempty"`
	Nodes        []NodeConfig `json:"nodes"`
}

// NodeCredentials is saved on a LAN node at ~/.multigravity/hub_node.json (0600).
type NodeCredentials struct {
	NodeID    string `json:"node_id"`
	NodeName  string `json:"node_name"`
	HubURL    string `json:"hub_url,omitempty"`
	NodeToken string `json:"node_token,omitempty"`
	HubSecret string `json:"hub_secret,omitempty"`
}

// EnrollOptions configures a short-lived, single-use node enrollment token.
type EnrollOptions struct {
	NodeID    string        `json:"node_id,omitempty"`
	NodeName  string        `json:"node_name,omitempty"`
	ReadOnly  bool          `json:"read_only,omitempty"`
	DenyPaths []string      `json:"deny_paths,omitempty"`
	TTL       time.Duration `json:"-"`
}

// EnrollTicket is a short-lived, single-use credential minted by the Hub to onboard one node
// without distributing the long-lived cluster secret to workstations.
type EnrollTicket struct {
	Token     string    `json:"token"`
	NodeID    string    `json:"node_id,omitempty"`
	NodeName  string    `json:"node_name,omitempty"`
	ReadOnly  bool      `json:"read_only,omitempty"`
	DenyPaths []string  `json:"deny_paths,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
}

// JoinAuthResult describes how a node onboarding request was authorized.
type JoinAuthResult struct {
	Method string // "enroll" | "secret" | "join_code"
	Ticket *EnrollTicket
}

// redeemedEnrollReceipt caches a recently redeemed one-time enrollment result for a short
// window so a workstation whose initial registration response was lost in transit (e.g. 502)
// can idempotently recover its issued credentials before its first authenticated request.
type redeemedEnrollReceipt struct {
	TokenHash string
	NodeID    string
	NodeName  string
	NodeToken string
	ReqNodeID string
	ExpiresAt time.Time
}

// Store manages persisted Hub cluster nodes, shared secret, join code, enrollment tickets, and active node filter.
type Store struct {
	mu               sync.RWMutex
	path             string
	hubSecret        string
	joinCode         string
	joinCodeIssuedAt time.Time
	enrollTickets    map[string]EnrollTicket
	redeemedEnroll   map[string]redeemedEnrollReceipt
	activeFilter     string
	nodes            map[string]NodeConfig
}

// NewStore loads or initializes the Hub cluster store under dataDir.
func NewStore(dataDir, secretOverride string) (*Store, error) {
	if strings.TrimSpace(dataDir) == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("resolve home dir: %w", err)
		}
		dataDir = filepath.Join(home, ".multigravity")
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create hub data dir: %w", err)
	}

	now := time.Now()
	s := &Store{
		path:             filepath.Join(dataDir, hubNodesFilename),
		joinCode:         generateJoinCode(6),
		joinCodeIssuedAt: now,
		enrollTickets:    make(map[string]EnrollTicket),
		redeemedEnroll:   make(map[string]redeemedEnrollReceipt),
		nodes:            make(map[string]NodeConfig),
	}

	raw, readErr := os.ReadFile(s.path)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return nil, fmt.Errorf("read %s: %w", s.path, readErr)
	}
	if readErr == nil && len(bytes.TrimSpace(raw)) > 0 {
		var state persistedHubState
		if err := json.Unmarshal(raw, &state); err != nil {
			return nil, fmt.Errorf("invalid JSON in %s: %w", s.path, err)
		}
		s.hubSecret = strings.TrimSpace(state.HubSecret)
		s.activeFilter = normalizeFilter(state.ActiveFilter)
		for i, n := range state.Nodes {
			id := SanitizeNodeID(n.ID)
			if id == "" {
				id = SanitizeNodeID(n.Name)
			}
			if id == "" || strings.EqualFold(id, LocalNodeID) {
				return nil, fmt.Errorf("invalid node entry #%d in %s: valid non-local id is required", i, s.path)
			}
			n.ID = id
			if strings.TrimSpace(n.Name) == "" {
				n.Name = id
			}
			rawBase := strings.TrimSpace(n.BaseURL)
			if rawBase == "" {
				if strings.EqualFold(strings.TrimSpace(n.Transport), TransportLAN) {
					return nil, fmt.Errorf("invalid node %q in %s: base_url is required for transport=lan", id, s.path)
				}
				n.BaseURL = TunnelBaseURL(id)
				if strings.TrimSpace(n.Transport) == "" {
					n.Transport = TransportTunnel
				}
				slog.Warn("[HubStore] Node entry missing base_url; defaulted to tunnel transport so policy is preserved",
					"node_id", id, "base_url", n.BaseURL, "read_only", n.ReadOnly, "deny_paths", len(n.DenyPaths))
			} else {
				normBase := NormalizeBaseURL(rawBase)
				if normBase == "" {
					return nil, fmt.Errorf("invalid node %q in %s: malformed base_url %q", id, s.path, rawBase)
				}
				n.BaseURL = normBase
			}
			s.nodes[id] = n
		}
	}

	changed := false
	if sec := strings.TrimSpace(secretOverride); sec != "" {
		if s.hubSecret != sec {
			s.hubSecret = sec
			changed = true
		}
	} else if s.hubSecret == "" {
		s.hubSecret = randomHex(24)
		changed = true
	}

	if changed {
		_ = s.saveLocked()
	}
	return s, nil
}

func (s *Store) saveLocked() error {
	list := make([]NodeConfig, 0, len(s.nodes))
	for _, n := range s.nodes {
		list = append(list, n)
	}
	state := persistedHubState{
		HubSecret:    s.hubSecret,
		ActiveFilter: s.activeFilter,
		Nodes:        list,
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// Secret returns the Hub's shared cluster secret.
func (s *Store) Secret() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.hubSecret
}

// JoinCode returns the current interactive LAN join code, rotating automatically if expired.
func (s *Store) JoinCode() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.joinCode == "" || time.Since(s.joinCodeIssuedAt) > defaultJoinCodeTTL {
		s.joinCode = generateJoinCode(6)
		s.joinCodeIssuedAt = time.Now()
	}
	return s.joinCode
}

// RotateJoinCode replaces the interactive join code and returns the new code.
func (s *Store) RotateJoinCode() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.joinCode = generateJoinCode(6)
	s.joinCodeIssuedAt = time.Now()
	return s.joinCode
}

// IssueEnrollToken mints a short-lived, single-use onboarding token for one node.
func (s *Store) IssueEnrollToken(opts EnrollOptions) EnrollTicket {
	ttl := opts.TTL
	if ttl <= 0 {
		ttl = defaultEnrollTokenTTL
	}
	if ttl > maxEnrollTokenTTL {
		ttl = maxEnrollTokenTTL
	}
	now := time.Now()
	nodeID := SanitizeNodeID(opts.NodeID)
	if strings.EqualFold(nodeID, LocalNodeID) {
		nodeID = ""
	}
	var denyCopy []string
	for _, p := range opts.DenyPaths {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			denyCopy = append(denyCopy, trimmed)
		}
	}
	ticket := EnrollTicket{
		Token:     enrollTokenPrefix + randomHex(20),
		NodeID:    nodeID,
		NodeName:  strings.TrimSpace(opts.NodeName),
		ReadOnly:  opts.ReadOnly,
		DenyPaths: denyCopy,
		ExpiresAt: now.Add(ttl),
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.enrollTickets == nil {
		s.enrollTickets = make(map[string]EnrollTicket)
	}
	for k, existing := range s.enrollTickets {
		if now.After(existing.ExpiresAt) {
			delete(s.enrollTickets, k)
		}
	}
	for len(s.enrollTickets) >= maxActiveEnrollTickets {
		var oldestKey string
		var oldestExp time.Time
		for k, existing := range s.enrollTickets {
			if oldestKey == "" || existing.ExpiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = existing.ExpiresAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(s.enrollTickets, oldestKey)
	}
	s.enrollTickets[ticket.Token] = ticket
	return ticket
}

// ExtractExplicitEnrollToken returns an explicit one-time enrollment token supplied in
// enrollToken, secret, or joinCode (or "" if none was supplied).
func ExtractExplicitEnrollToken(enrollToken, secret, joinCode string) string {
	enr := strings.TrimSpace(enrollToken)
	if enr != "" {
		return enr
	}
	if sec := strings.TrimSpace(secret); IsEnrollToken(sec) {
		return sec
	}
	if code := strings.TrimSpace(joinCode); IsEnrollToken(code) {
		return code
	}
	return ""
}

func hashEnrollToken(raw string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(raw)))
	return hex.EncodeToString(sum[:])
}

// PeekEnrollToken validates a single-use enrollment token without consuming it.
func (s *Store) PeekEnrollToken(rawToken string) (EnrollTicket, bool) {
	tok := strings.TrimSpace(rawToken)
	if !IsEnrollToken(tok) {
		return EnrollTicket{}, false
	}
	now := time.Now()

	s.mu.Lock()
	defer s.mu.Unlock()
	for k, t := range s.enrollTickets {
		if now.After(t.ExpiresAt) {
			delete(s.enrollTickets, k)
			continue
		}
		if ConstantTimeEquals(tok, t.Token) {
			return t, true
		}
	}
	return EnrollTicket{}, false
}

// ConsumeEnrollToken validates and atomically consumes a single-use enrollment token.
// When the ticket pins a NodeID, the Hub assigns that NodeID to the onboarding workstation
// (and returns it so the workstation persists it), so auto-generated local IDs on fresh hosts do not 401.
func (s *Store) ConsumeEnrollToken(rawToken, _ string) (EnrollTicket, bool) {
	tok := strings.TrimSpace(rawToken)
	if !IsEnrollToken(tok) {
		return EnrollTicket{}, false
	}
	now := time.Now()

	s.mu.Lock()
	defer s.mu.Unlock()
	for k, t := range s.enrollTickets {
		if now.After(t.ExpiresAt) {
			delete(s.enrollTickets, k)
			continue
		}
		if ConstantTimeEquals(tok, t.Token) {
			delete(s.enrollTickets, k)
			return t, true
		}
	}
	return EnrollTicket{}, false
}

// RecordEnrollReceipt stores a short-lived idempotent retry receipt for a just-redeemed enroll token.
func (s *Store) RecordEnrollReceipt(rawEnrollToken, reqNodeID string, cfg NodeConfig) {
	if !IsEnrollToken(rawEnrollToken) || cfg.ID == "" || cfg.Token == "" {
		return
	}
	h := hashEnrollToken(rawEnrollToken)
	now := time.Now()

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.redeemedEnroll == nil {
		s.redeemedEnroll = make(map[string]redeemedEnrollReceipt)
	}
	for k, rec := range s.redeemedEnroll {
		if now.After(rec.ExpiresAt) || strings.EqualFold(rec.NodeID, cfg.ID) {
			delete(s.redeemedEnroll, k)
		}
	}
	for len(s.redeemedEnroll) >= maxRedeemedEnrollReceipts {
		var oldestKey string
		var oldestExp time.Time
		for k, rec := range s.redeemedEnroll {
			if oldestKey == "" || rec.ExpiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = rec.ExpiresAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(s.redeemedEnroll, oldestKey)
	}
	s.redeemedEnroll[h] = redeemedEnrollReceipt{
		TokenHash: h,
		NodeID:    cfg.ID,
		NodeName:  cfg.Name,
		NodeToken: cfg.Token,
		ReqNodeID: SanitizeNodeID(reqNodeID),
		ExpiresAt: now.Add(redeemedEnrollTTL),
	}
}

// LookupEnrollReceipt returns an unexpired idempotent retry receipt for rawEnrollToken if present.
func (s *Store) LookupEnrollReceipt(rawEnrollToken string) (redeemedEnrollReceipt, bool) {
	if !IsEnrollToken(rawEnrollToken) {
		return redeemedEnrollReceipt{}, false
	}
	h := hashEnrollToken(rawEnrollToken)
	now := time.Now()

	s.mu.Lock()
	defer s.mu.Unlock()
	for k, rec := range s.redeemedEnroll {
		if now.After(rec.ExpiresAt) {
			delete(s.redeemedEnroll, k)
		}
	}
	rec, ok := s.redeemedEnroll[h]
	if !ok || now.After(rec.ExpiresAt) {
		return redeemedEnrollReceipt{}, false
	}
	return rec, true
}

// ClearEnrollReceiptForToken removes any pending retry receipt once the node proves possession of nodeToken.
func (s *Store) ClearEnrollReceiptForToken(nodeToken string) {
	tok := strings.TrimSpace(nodeToken)
	if tok == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, rec := range s.redeemedEnroll {
		if ConstantTimeEquals(tok, rec.NodeToken) {
			delete(s.redeemedEnroll, k)
		}
	}
}

// ClearEnrollReceiptForNode removes any pending retry receipt for nodeID.
func (s *Store) ClearEnrollReceiptForNode(nodeID string) {
	id := strings.TrimSpace(nodeID)
	if id == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, rec := range s.redeemedEnroll {
		if strings.EqualFold(rec.NodeID, id) {
			delete(s.redeemedEnroll, k)
		}
	}
}

func dedupeNonEmptyStrings(groups ...[]string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, g := range groups {
		for _, raw := range g {
			p := strings.TrimSpace(raw)
			if p == "" || seen[p] {
				continue
			}
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

// MergeNodePolicy merges any pre-seeded/existing node policy with an optional onboarding EnrollTicket,
// preserving read_only=true and taking the deduplicated union of deny_paths.
func MergeNodePolicy(existing *NodeConfig, ticket *EnrollTicket) (readOnly bool, denyPaths []string) {
	var existingDeny, ticketDeny []string
	if existing != nil {
		readOnly = existing.ReadOnly
		existingDeny = existing.DenyPaths
	}
	if ticket != nil {
		if ticket.ReadOnly {
			readOnly = true
		}
		ticketDeny = ticket.DenyPaths
	}
	denyPaths = dedupeNonEmptyStrings(existingDeny, ticketDeny)
	return readOnly, denyPaths
}

// LegacyDerivedTokensDisabled reports whether MGY_HUB_DISABLE_LEGACY_TOKENS is enabled to reject
// deterministic MGY_HUB_SECRET-derived node tokens (mgy_node_...) during or after cluster migration.
func LegacyDerivedTokensDisabled() bool {
	v := strings.TrimSpace(os.Getenv("MGY_HUB_DISABLE_LEGACY_TOKENS"))
	return v == "1" || strings.EqualFold(v, "true")
}

// ActiveFilter returns "" (all) or the selected node ID.
func (s *Store) ActiveFilter() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.activeFilter
}

// SetActiveFilter sets the active node filter ("" or "all" resets to all nodes).
func (s *Store) SetActiveFilter(filter string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.activeFilter = normalizeFilter(filter)
	_ = s.saveLocked()
	return s.activeFilter
}

// UpsertNode adds or updates a remote node in the cluster store.
func (s *Store) UpsertNode(cfg NodeConfig) (NodeConfig, error) {
	cfg.BaseURL = NormalizeBaseURL(cfg.BaseURL)
	if cfg.BaseURL == "" {
		return NodeConfig{}, fmt.Errorf("base_url is required")
	}
	if strings.TrimSpace(cfg.Name) == "" {
		if u, err := url.Parse(cfg.BaseURL); err == nil && u.Hostname() != "" {
			cfg.Name = u.Hostname()
		} else {
			cfg.Name = "node"
		}
	}
	cfg.Name = strings.TrimSpace(cfg.Name)
	cfg.ID = SanitizeNodeID(cfg.ID)
	if cfg.ID == "" || strings.EqualFold(cfg.ID, LocalNodeID) {
		cfg.ID = SanitizeNodeID(cfg.Name)
		if cfg.ID == "" || strings.EqualFold(cfg.ID, LocalNodeID) {
			cfg.ID = "node-" + randomHex(4)
		}
	}
	if cfg.AddedAt.IsZero() {
		cfg.AddedAt = time.Now()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if prev, ok := s.nodes[cfg.ID]; ok {
		if cfg.Token == "" && !cfg.PendingEnroll {
			cfg.Token = prev.Token
		}
		if cfg.OS == "" {
			cfg.OS = prev.OS
		}
		if cfg.Version == "" {
			cfg.Version = prev.Version
		}
		if cfg.Transport == "" {
			cfg.Transport = prev.Transport
		}
		if !cfg.ReadOnly {
			cfg.ReadOnly = prev.ReadOnly
		}
		if len(cfg.DenyPaths) == 0 && len(prev.DenyPaths) > 0 {
			cfg.DenyPaths = append([]string(nil), prev.DenyPaths...)
		} else if len(cfg.DenyPaths) > 0 {
			cfg.DenyPaths = dedupeNonEmptyStrings(cfg.DenyPaths)
		}
		if !prev.AddedAt.IsZero() {
			cfg.AddedAt = prev.AddedAt
		}
	} else if len(cfg.DenyPaths) > 0 {
		cfg.DenyPaths = dedupeNonEmptyStrings(cfg.DenyPaths)
	}
	if cfg.Token == "" && !cfg.PendingEnroll {
		if cfg.Static && s.hubSecret != "" && cfg.Transport != TransportTunnel && !LegacyDerivedTokensDisabled() {
			cfg.Token = DeriveNodeToken(s.hubSecret, cfg.ID)
		} else {
			cfg.Token = MintRandomNodeToken()
		}
	}
	s.nodes[cfg.ID] = cfg
	if err := s.saveLocked(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// RemoveNode deletes a node by ID or name. Returns true if removed.
func (s *Store) RemoveNode(idOrName string) bool {
	key := strings.TrimSpace(idOrName)
	if key == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.nodes[key]; ok {
		delete(s.nodes, key)
		for rk, rec := range s.redeemedEnroll {
			if strings.EqualFold(rec.NodeID, key) {
				delete(s.redeemedEnroll, rk)
			}
		}
		if s.activeFilter == key {
			s.activeFilter = ""
		}
		_ = s.saveLocked()
		return true
	}
	for id, n := range s.nodes {
		if strings.EqualFold(id, key) || strings.EqualFold(n.Name, key) {
			delete(s.nodes, id)
			for rk, rec := range s.redeemedEnroll {
				if strings.EqualFold(rec.NodeID, id) {
					delete(s.redeemedEnroll, rk)
				}
			}
			if s.activeFilter == id {
				s.activeFilter = ""
			}
			_ = s.saveLocked()
			return true
		}
	}
	return false
}

// GetNode returns a node by exact ID or case-insensitive ID/Name match.
func (s *Store) GetNode(idOrName string) (NodeConfig, bool) {
	key := strings.TrimSpace(idOrName)
	if key == "" {
		return NodeConfig{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if n, ok := s.nodes[key]; ok {
		return n, true
	}
	for _, n := range s.nodes {
		if strings.EqualFold(n.ID, key) || strings.EqualFold(n.Name, key) {
			return n, true
		}
	}
	return NodeConfig{}, false
}

// ListNodes returns a snapshot slice of all registered remote nodes.
func (s *Store) ListNodes() []NodeConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]NodeConfig, 0, len(s.nodes))
	for _, n := range s.nodes {
		out = append(out, n)
	}
	return out
}

// ValidateNodeToken returns the matching NodeConfig if token matches any enabled node's token.
func (s *Store) ValidateNodeToken(token string) (NodeConfig, bool) {
	token = strings.TrimSpace(token)
	if token == "" {
		return NodeConfig{}, false
	}
	disableLegacy := LegacyDerivedTokensDisabled()
	s.mu.RLock()
	var matched NodeConfig
	found := false
	hasReceipts := len(s.redeemedEnroll) > 0
	for _, n := range s.nodes {
		if !n.Enabled || n.Token == "" || n.PendingEnroll {
			continue
		}
		if disableLegacy && !IsRandomNodeToken(n.Token) && (strings.HasPrefix(n.Token, "mgy_node_") || IsLegacyDerivedNodeToken(n.Token, s.hubSecret, n.ID)) {
			continue
		}
		if ConstantTimeEquals(token, n.Token) {
			matched = n
			found = true
			break
		}
	}
	s.mu.RUnlock()
	if found && hasReceipts {
		s.ClearEnrollReceiptForToken(matched.Token)
	}
	return matched, found
}

// RevokeLegacyNodeTokens clears Token and sets PendingEnroll=true on every node holding a non-random
// legacy token (or every node with a token when revokeAll is true), preserving ID/Name/ReadOnly/DenyPaths
// policy stubs so operators can re-enroll each workstation strictly via node-pinned `mgy hub enroll -id <id>`.
func (s *Store) RevokeLegacyNodeTokens(revokeAll bool) ([]NodeConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var revoked []NodeConfig
	for id, n := range s.nodes {
		if n.Token == "" {
			continue
		}
		if !revokeAll && IsRandomNodeToken(n.Token) {
			continue
		}
		n.Token = ""
		n.PendingEnroll = true
		s.nodes[id] = n
		for rk, rec := range s.redeemedEnroll {
			if strings.EqualFold(rec.NodeID, id) {
				delete(s.redeemedEnroll, rk)
			}
		}
		revoked = append(revoked, n)
	}
	if len(revoked) > 0 {
		if err := s.saveLocked(); err != nil {
			return revoked, err
		}
	}
	return revoked, nil
}

// AuthorizeJoin verifies either the Hub's shared cluster secret, one-time enrollment token, or LAN join code.
func (s *Store) AuthorizeJoin(secret, joinCode string) bool {
	_, ok := s.AuthorizeJoinRequest(secret, joinCode, "", "", true)
	return ok
}

// AuthorizeJoinRequest verifies node onboarding credentials:
//  1. Single-use short-lived enrollment token (mgy_enroll_...) — always preferred for public/workstation onboarding.
//  2. Shared cluster secret (MGY_HUB_SECRET) — constant-time match.
//  3. Interactive 6-char LAN join code — strictly restricted to direct LAN/loopback callers by default, TTL-bounded, and rotated on use.
func (s *Store) AuthorizeJoinRequest(secret, joinCode, enrollToken, reqNodeID string, isDirectLAN bool) (JoinAuthResult, bool) {
	sec := strings.TrimSpace(secret)
	code := strings.TrimSpace(joinCode)
	enr := ExtractExplicitEnrollToken(enrollToken, sec, code)
	if enr != "" {
		if ticket, ok := s.ConsumeEnrollToken(enr, reqNodeID); ok {
			tCopy := ticket
			return JoinAuthResult{Method: "enroll", Ticket: &tCopy}, true
		}
		return JoinAuthResult{}, false
	}

	s.mu.RLock()
	wantSecret := s.hubSecret
	s.mu.RUnlock()

	if sec != "" && wantSecret != "" && ConstantTimeEquals(sec, wantSecret) {
		return JoinAuthResult{Method: "secret"}, true
	}

	if code != "" {
		if !isDirectLAN && os.Getenv("MGY_ALLOW_PUBLIC_JOIN_CODE") != "1" {
			return JoinAuthResult{}, false
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.joinCode != "" && time.Since(s.joinCodeIssuedAt) <= defaultJoinCodeTTL &&
			ConstantTimeEquals(strings.ToUpper(code), strings.ToUpper(s.joinCode)) {
			// Single-use: rotate immediately after authorizing a node join.
			s.joinCode = generateJoinCode(6)
			s.joinCodeIssuedAt = time.Now()
			return JoinAuthResult{Method: "join_code"}, true
		}
	}
	return JoinAuthResult{}, false
}

// LoadOrCreateNodeCredentials loads or creates node-side credentials at <dataDir>/hub_node.json.
func LoadOrCreateNodeCredentials(dataDir, defaultName string) (NodeCredentials, error) {
	if strings.TrimSpace(dataDir) == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return NodeCredentials{}, err
		}
		dataDir = filepath.Join(home, ".multigravity")
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return NodeCredentials{}, err
	}
	path := filepath.Join(dataDir, hubNodeFilename)
	var creds NodeCredentials
	if raw, err := os.ReadFile(path); err == nil && len(raw) > 0 {
		_ = json.Unmarshal(raw, &creds)
	}
	changed := false
	if strings.TrimSpace(creds.NodeName) == "" {
		creds.NodeName = strings.TrimSpace(defaultName)
		if creds.NodeName == "" {
			if hn, err := os.Hostname(); err == nil && hn != "" {
				creds.NodeName = strings.TrimSuffix(hn, ".local")
			} else {
				creds.NodeName = "node"
			}
		}
		changed = true
	}
	if strings.TrimSpace(creds.NodeID) == "" {
		base := SanitizeNodeID(creds.NodeName)
		if base == "" || strings.EqualFold(base, LocalNodeID) {
			base = "node"
		}
		creds.NodeID = base + "-" + randomHex(3)
		changed = true
	}
	if changed {
		_ = SaveNodeCredentials(dataDir, creds)
	}
	return creds, nil
}

// SaveNodeCredentials persists node-side Hub credentials with 0600 permissions.
func SaveNodeCredentials(dataDir string, creds NodeCredentials) error {
	if strings.TrimSpace(dataDir) == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		dataDir = filepath.Join(home, ".multigravity")
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(dataDir, hubNodeFilename)
	data, err := json.MarshalIndent(creds, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ClusterFingerprint computes a non-reversible 16-hex-char fingerprint of a cluster secret
// for safe UDP LAN advertisement without ever putting plaintext secrets on the wire.
func ClusterFingerprint(secret string) string {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("mgy-hub-cluster-v1:" + secret))
	return hex.EncodeToString(sum[:8])
}

// DeriveNodeToken derives a deterministic per-node auth token from a shared cluster secret and node ID.
// Used only for legacy/LAN-UDP bootstrap; Hub issues independent random tokens (MintRandomNodeToken) on handshake.
func DeriveNodeToken(secret, nodeID string) string {
	mac := hmac.New(sha256.New, []byte(strings.TrimSpace(secret)))
	_, _ = mac.Write([]byte("mgy-node-v1:" + strings.TrimSpace(nodeID)))
	return "mgy_node_" + hex.EncodeToString(mac.Sum(nil)[:24])
}

// MintRandomNodeToken generates a high-entropy, Hub-issued per-node token independent of the cluster secret.
func MintRandomNodeToken() string {
	return randomNodeTokenPrefix + randomHex(24)
}

// IsRandomNodeToken reports whether token uses the Hub-issued independent random token prefix.
func IsRandomNodeToken(token string) bool {
	return strings.HasPrefix(strings.TrimSpace(token), randomNodeTokenPrefix)
}

// IsEnrollToken reports whether token uses the single-use enrollment token prefix.
func IsEnrollToken(token string) bool {
	return strings.HasPrefix(strings.TrimSpace(token), enrollTokenPrefix)
}

// IsLegacyDerivedNodeToken reports whether token equals the legacy deterministic DeriveNodeToken(secret, nodeID).
func IsLegacyDerivedNodeToken(token, secret, nodeID string) bool {
	tok := strings.TrimSpace(token)
	sec := strings.TrimSpace(secret)
	if tok == "" || sec == "" || IsRandomNodeToken(tok) {
		return false
	}
	return ConstantTimeEquals(tok, DeriveNodeToken(sec, nodeID))
}

// ConstantTimeEquals compares two non-empty secrets in constant time without leaking length.
func ConstantTimeEquals(got, want string) bool {
	if got == "" || want == "" {
		return false
	}
	g := sha256.Sum256([]byte(got))
	w := sha256.Sum256([]byte(want))
	return subtle.ConstantTimeCompare(g[:], w[:]) == 1
}

// SanitizeNodeID normalizes a node ID into a safe URL/identifier-friendly token.
func SanitizeNodeID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = safeNodeIDRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-._")
	if len(s) > 48 {
		s = s[:48]
	}
	return s
}

// NormalizeBaseURL ensures an http(s) node base URL has no trailing slash.
func NormalizeBaseURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

// ParseStaticNodeSpec parses specs like:
//   - "http://192.168.50.12:58900"
//   - "M1=http://192.168.50.12:58900"
//   - "M1=http://192.168.50.12:58900|tok_abc123"
//   - "192.168.50.12:58900"
func ParseStaticNodeSpec(spec string) (NodeConfig, error) {
	raw := strings.TrimSpace(spec)
	if raw == "" {
		return NodeConfig{}, fmt.Errorf("empty node spec")
	}
	var name, token string
	if idx := strings.LastIndex(raw, "|"); idx > 0 {
		token = strings.TrimSpace(raw[idx+1:])
		raw = strings.TrimSpace(raw[:idx])
	}
	if idx := strings.Index(raw, "="); idx > 0 && !strings.Contains(raw[:idx], "://") {
		name = strings.TrimSpace(raw[:idx])
		raw = strings.TrimSpace(raw[idx+1:])
	}
	baseURL := NormalizeBaseURL(raw)
	if baseURL == "" {
		return NodeConfig{}, fmt.Errorf("invalid node url: %q", spec)
	}
	if name == "" {
		if u, err := url.Parse(baseURL); err == nil {
			name = u.Hostname()
		}
	}
	id := SanitizeNodeID(name)
	if id == "" || strings.EqualFold(id, LocalNodeID) {
		id = "node-" + randomHex(4)
	}
	return NodeConfig{
		ID:      id,
		Name:    name,
		BaseURL: baseURL,
		Token:   token,
		Static:  true,
		Enabled: true,
		AddedAt: time.Now(),
	}, nil
}

func normalizeFilter(f string) string {
	f = strings.TrimSpace(f)
	if f == "" || strings.EqualFold(f, "all") || f == "*" {
		return ""
	}
	return f
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func generateJoinCode(length int) string {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	out := make([]byte, length)
	max := big.NewInt(int64(len(alphabet)))
	for i := range out {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			out[i] = alphabet[int(time.Now().UnixNano()+int64(i))%len(alphabet)]
			continue
		}
		out[i] = alphabet[n.Int64()]
	}
	return string(out)
}
