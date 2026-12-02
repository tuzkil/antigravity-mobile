package notifier

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"antigravity-mobile/internal/config"
	"antigravity-mobile/internal/proxy"
)

func TestPushRedactKeepLabelOptIn(t *testing.T) {
	var (
		mu       sync.Mutex
		captured []APNsRelayAlertRequest
	)
	apnsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req APNsRelayAlertRequest
		if json.NewDecoder(r.Body).Decode(&req) == nil {
			mu.Lock()
			captured = append(captured, req)
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer apnsSrv.Close()

	store, err := NewPushDeviceStore(filepath.Join(t.TempDir(), "push.json"))
	if err != nil {
		t.Fatalf("NewPushDeviceStore: %v", err)
	}
	enTrue := true
	hexTok := strings.Repeat("ab", 32)
	if err := store.UpsertAlertToken("dev-1", "ios", hexTok, "production", &enTrue, &enTrue); err != nil {
		t.Fatalf("UpsertAlertToken: %v", err)
	}
	_ = store.UpdateGatewayLabel("dev-1", &enTrue, "Mac-Studio-Work")

	// When PushRedactKeepLabel=true with PushRedact=true, title/body stay redacted while Subtitle keeps gateway label.
	n := NewNotifier(config.NotificationConfig{
		Enabled:             true,
		APNSEnabled:         true,
		APNSRelayURL:        apnsSrv.URL,
		PushRedact:          true,
		PushRedactKeepLabel: true,
	})
	n.SetGatewayIdentity("gw_test", "Mac-Studio-Work")
	n.AttachPushStore(store)
	n.AttachAPNsClient(NewAPNsRelayClient(apnsSrv.URL, store), false)

	_ = n.NotifyAction("cid-secret", "Confidential Repo Title", &proxy.PendingInteraction{
		Type:      "run_command",
		StepIndex: 2,
		Target:    "rm -rf /secret/path",
	})

	mu.Lock()
	defer mu.Unlock()
	if len(captured) == 0 {
		t.Fatalf("expected captured APNs alert")
	}
	got := captured[0]
	if got.Subtitle != "Mac-Studio-Work" {
		t.Fatalf("expected gateway subtitle preserved under PushRedactKeepLabel=true, got %q", got.Subtitle)
	}
	if strings.Contains(got.Title, "Confidential") || strings.Contains(got.Body, "rm -rf") {
		t.Fatalf("expected sensitive content still redacted, got title=%q body=%q", got.Title, got.Body)
	}
	_ = context.Background()
}

func TestDispatchForwardedPushRedactionAndKeepLabel(t *testing.T) {
	var (
		mu       sync.Mutex
		captured []APNsRelayAlertRequest
	)
	apnsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req APNsRelayAlertRequest
		if json.NewDecoder(r.Body).Decode(&req) == nil {
			mu.Lock()
			captured = append(captured, req)
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer apnsSrv.Close()

	runCase := func(name string, keepLabel, withDeviceLabel, silent bool, category string) APNsRelayAlertRequest {
		t.Helper()
		mu.Lock()
		captured = nil
		mu.Unlock()

		store, err := NewPushDeviceStore(filepath.Join(t.TempDir(), name+".json"))
		if err != nil {
			t.Fatalf("NewPushDeviceStore: %v", err)
		}
		enTrue := true
		hexTok := strings.Repeat("cd", 32)
		if err := store.UpsertAlertToken("dev-1", "ios", hexTok, "production", &enTrue, &enTrue); err != nil {
			t.Fatalf("UpsertAlertToken: %v", err)
		}
		if withDeviceLabel {
			_ = store.UpdateGatewayLabel("dev-1", &enTrue, "Device-Custom-Label")
		} else {
			_ = store.UpdateGatewayLabel("dev-1", &enTrue, "")
		}

		n := NewNotifier(config.NotificationConfig{
			Enabled:             true,
			APNSEnabled:         true,
			APNSRelayURL:        apnsSrv.URL,
			PushRedact:          true,
			PushRedactKeepLabel: keepLabel,
		})
		n.SetGatewayIdentity("gw_hub", "Hub-Gateway-Name")
		n.AttachPushStore(store)
		n.AttachAPNsClient(NewAPNsRelayClient(apnsSrv.URL, store), false)

		err = n.DispatchForwardedPush(context.Background(), PushPayload{
			Title:     "Confidential Secret Repo",
			Body:      "[NodeA] Sensitive task rm -rf /secret",
			Category:  category,
			CascadeID: "cid-1",
			Silent:    silent,
			Localize: func(lang string) (string, string) {
				return "Confidential Localized " + lang, "Sensitive Localized " + lang
			},
		})
		if err != nil {
			t.Fatalf("DispatchForwardedPush: %v", err)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(captured) != 1 {
			t.Fatalf("expected 1 APNs alert, got %d", len(captured))
		}
		return captured[0]
	}

	// 1. keepLabel=false: both sensitive content and subtitle must be redacted.
	gotNoLabel := runCase("no_label", false, true, false, "")
	if gotNoLabel.Subtitle != "" {
		t.Fatalf("expected empty subtitle when PushRedactKeepLabel=false, got %q", gotNoLabel.Subtitle)
	}
	if strings.Contains(gotNoLabel.Title, "Confidential") || strings.Contains(gotNoLabel.Body, "Sensitive") || strings.Contains(gotNoLabel.Body, "NodeA") {
		t.Fatalf("expected redacted forwarded push, got title=%q body=%q", gotNoLabel.Title, gotNoLabel.Body)
	}

	// 2. keepLabel=true with empty device GatewayLabel: falls back to Hub's GatewayName while keeping Title/Body redacted.
	gotFallback := runCase("keep_label_fallback", true, false, false, "antigravity_action_high")
	if gotFallback.Subtitle != "Hub-Gateway-Name" {
		t.Fatalf("expected Hub GatewayName fallback subtitle when PushRedactKeepLabel=true, got %q", gotFallback.Subtitle)
	}
	if strings.Contains(gotFallback.Title, "Confidential") || strings.Contains(gotFallback.Body, "Sensitive") || gotFallback.Title == "" || gotFallback.Body == "" {
		t.Fatalf("expected category-redacted title/body without secrets, got title=%q body=%q", gotFallback.Title, gotFallback.Body)
	}

	// 3. Silent forwarded push keeps Title/Body empty even when PushRedact=true.
	gotSilent := runCase("silent", true, true, true, "dismiss_approval")
	if gotSilent.Title != "" || gotSilent.Body != "" {
		t.Fatalf("expected silent forwarded push to keep empty title/body, got title=%q body=%q", gotSilent.Title, gotSilent.Body)
	}
}
