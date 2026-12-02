package proxy

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func makeValidTestPNGBase64(t *testing.T, width, height int, uncompressed bool) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x % 255), G: uint8(y % 255), B: 128, A: 255})
		}
	}
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.DefaultCompression}
	if uncompressed {
		enc.CompressionLevel = png.NoCompression
	}
	if err := enc.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func TestBtwStartAndReplyWithAttachmentsMediaContextItemsAndSlashCommands(t *testing.T) {
	setupInbox(t)
	att := decodeAttachment(t, upload(t, "spec.md", []byte("# Side Question Attachment")))
	// Generate a >256KB PNG payload (320x320 uncompressed RGBA PNG is ~410KB raw / ~550KB base64)
	largeB64 := makeValidTestPNGBase64(t, 320, 320, true)
	if len(largeB64) <= 256*1024 {
		t.Fatalf("expected >256KB base64 payload, got %d bytes", len(largeB64))
	}

	var sentPayloads []map[string]interface{}
	var startCalls atomic.Int32
	p := newFakeLSProxy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/GetSlashCommands"):
			_, _ = w.Write([]byte(`{"commands":[
				{"info":{"name":"plan","type":"SLASH_COMMAND_TYPE_SYSTEM","icon":"ballot","modelFacingText":"<PLAN>think</PLAN>"},"title":"plan","description":"Plan"},
				{"info":{"name":"bird-twitter","type":"SLASH_COMMAND_TYPE_SKILL","definitionPath":"/skills/bird/SKILL.md","modelFacingText":"<SKILL>bird</SKILL>"},"title":"bird-twitter","description":"Twitter"}
			]}`))
		case strings.HasSuffix(r.URL.Path, "/StartCascade"):
			startCalls.Add(1)
			_, _ = w.Write([]byte(`{"cascadeId":"side-rich-1"}`))
		case strings.HasSuffix(r.URL.Path, "/SendUserCascadeMessage"):
			var body map[string]interface{}
			_ = json.NewDecoder(r.Body).Decode(&body)
			sentPayloads = append(sentPayloads, body)
			_, _ = w.Write([]byte(`{}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	})
	defer defaultBtwTracker.remove("side-rich-1")

	SetCascadeModel("main-rich-1", "claude-4-sonnet", []byte(`{"plannerConfig":{"requestedModel":{"model":"MODEL_CLAUDE_4_SONNET"}}}`))

	startBody, _ := json.Marshal(map[string]interface{}{
		"parentCascadeId": "main-rich-1",
		"question":        "Check these together",
		"attachments":     []interface{}{map[string]interface{}{"id": att.ID}},
		"media":           []interface{}{map[string]interface{}{"inlineData": largeB64, "mimeType": "image/png"}},
		"slashCommands":   []interface{}{"btw", "plan", "bird-twitter"},
		"contextItems": []interface{}{
			map[string]interface{}{"id": "f1", "type": "file", "label": "app.go", "path": "/repo/app.go"},
			map[string]interface{}{"id": "d1", "type": "directory", "label": "pkg", "path": "/repo/pkg"},
			map[string]interface{}{"id": "c1", "type": "conversation", "label": "Prev Chat", "cascadeId": "prev-123"},
			map[string]interface{}{"id": "l1", "type": "link", "label": "Spec", "url": "https://example.com/spec"},
		},
	})
	startRec := httptest.NewRecorder()
	p.ServeHTTP(startRec, httptest.NewRequest(http.MethodPost, "/gateway/btw/start", bytes.NewReader(startBody)))
	if startRec.Code != http.StatusOK {
		t.Fatalf("btw/start code=%d body=%s", startRec.Code, startRec.Body.String())
	}
	if startCalls.Load() != 1 || len(sentPayloads) != 1 {
		t.Fatalf("expected 1 start and 1 send, got start=%d send=%d", startCalls.Load(), len(sentPayloads))
	}
	msg := sentPayloads[0]
	if msg["cascadeId"] != "side-rich-1" {
		t.Fatalf("cascadeId = %v, want side-rich-1", msg["cascadeId"])
	}
	if _, hasAtt := msg["attachments"]; hasAtt {
		t.Fatalf("attachments field must be consumed before LS")
	}
	if _, hasCtx := msg["contextItems"]; hasCtx {
		t.Fatalf("contextItems field must be consumed before LS")
	}
	media, _ := msg["media"].([]interface{})
	if len(media) < 2 {
		t.Fatalf("expected staged attachment media + inline image media (>=2), got %d: %v", len(media), media)
	}
	var itemsBuf bytes.Buffer
	enc := json.NewEncoder(&itemsBuf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(msg["items"])
	itemsStr := itemsBuf.String()
	if strings.Contains(itemsStr, `"name":"btw"`) {
		t.Fatalf("btw must be stripped from slashCommands: %s", itemsStr)
	}
	for _, want := range []string{
		`"<PLAN>think</PLAN>"`,
		`"<SKILL>bird</SKILL>"`,
		"Check these together",
		"spec.md",
		`"file:///repo/app.go"`,
		`"file:///repo/pkg"`,
		`"prev-123"`,
		`"https://example.com/spec"`,
	} {
		if !strings.Contains(itemsStr, want) {
			t.Fatalf("missing %s in btw/start items: %s", want, itemsStr)
		}
	}

	// Simulate tracker eviction/restart and verify /gateway/btw/reply accepts text, parentCascadeId fallback,
	// media (>256KB), attachments, contextItems, and slashCommands.
	defaultBtwTracker.remove("side-rich-1")
	sentPayloads = nil

	replyBody, _ := json.Marshal(map[string]interface{}{
		"cascadeId":       "side-rich-1",
		"parentCascadeId": "main-rich-1",
		"text":            "Follow-up via text field",
		"attachments":     []interface{}{map[string]interface{}{"id": att.ID}},
		"media":           []interface{}{map[string]interface{}{"inlineData": largeB64, "mimeType": "image/png"}},
		"slashCommands":   []interface{}{"btw", "plan"},
		"contextItems": []interface{}{
			map[string]interface{}{"id": "f2", "type": "file", "label": "reply.go", "path": "/repo/reply.go"},
		},
	})
	replyRec := httptest.NewRecorder()
	p.ServeHTTP(replyRec, httptest.NewRequest(http.MethodPost, "/gateway/btw/reply", bytes.NewReader(replyBody)))
	if replyRec.Code != http.StatusOK {
		t.Fatalf("btw/reply code=%d body=%s", replyRec.Code, replyRec.Body.String())
	}
	if len(sentPayloads) != 1 {
		t.Fatalf("expected 1 send for reply, got %d", len(sentPayloads))
	}
	replyMsg := sentPayloads[0]
	var replyBuf bytes.Buffer
	replyEnc := json.NewEncoder(&replyBuf)
	replyEnc.SetEscapeHTML(false)
	_ = replyEnc.Encode(replyMsg["items"])
	replyItemsStr := replyBuf.String()
	for _, want := range []string{`"<PLAN>think</PLAN>"`, "Follow-up via text field", "spec.md", `"file:///repo/reply.go"`} {
		if !strings.Contains(replyItemsStr, want) {
			t.Fatalf("missing %s in btw/reply items: %s", want, replyItemsStr)
		}
	}
	if strings.Contains(replyItemsStr, `"name":"btw"`) {
		t.Fatalf("btw must be stripped from btw/reply items: %s", replyItemsStr)
	}
	cfgBytes, _ := json.Marshal(replyMsg["cascadeConfig"])
	if !strings.Contains(string(cfgBytes), "MODEL_CLAUDE_4_SONNET") {
		t.Fatalf("expected parentCascadeId fallback model config, got %s", string(cfgBytes))
	}
}

func TestBtwStartAllowsEmptyQuestionWithRichPayloadsAndValidatesBeforeStartCascade(t *testing.T) {
	setupInbox(t)
	att := decodeAttachment(t, upload(t, "empty-q.txt", []byte("data")))
	smallPNG := makeValidTestPNGBase64(t, 16, 16, false)

	var startCalls atomic.Int32
	p := newFakeLSProxy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/GetSlashCommands"):
			_, _ = w.Write([]byte(`{"commands":[{"info":{"name":"plan","type":"SLASH_COMMAND_TYPE_SYSTEM","modelFacingText":"<PLAN>"},"title":"plan"}]}`))
		case strings.HasSuffix(r.URL.Path, "/StartCascade"):
			n := startCalls.Add(1)
			_, _ = w.Write([]byte(`{"cascadeId":"side-empty-q-` + string(rune('0'+n)) + `"}`))
		case strings.HasSuffix(r.URL.Path, "/SendUserCascadeMessage"):
			_, _ = w.Write([]byte(`{}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	})
	defer func() {
		for i := 1; i <= 5; i++ {
			defaultBtwTracker.remove("side-empty-q-" + string(rune('0'+i)))
		}
	}()

	// 1. Invalid inputs must fail 400 BEFORE calling StartCascade (zero orphan cascades!).
	invalidCases := []struct {
		name string
		body string
	}{
		{"only btw slash", `{"parentCascadeId":"p1","question":"","slashCommands":["btw"]}`},
		{"corrupt base64 image", `{"parentCascadeId":"p1","question":"hi","media":[{"inlineData":"%%%bad%%%","mimeType":"image/png"}]}`},
		{"unknown attachment id", `{"parentCascadeId":"p1","question":"","attachments":[{"id":"missing-att-id"}]}`},
		{"unknown slash command", `{"parentCascadeId":"p1","question":"","slashCommands":["no-such-cmd"]}`},
	}
	for _, tc := range invalidCases {
		t.Run("rejects "+tc.name+" without StartCascade", func(t *testing.T) {
			before := startCalls.Load()
			rec := httptest.NewRecorder()
			p.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/gateway/btw/start", strings.NewReader(tc.body)))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("code=%d, want 400: %s", rec.Code, rec.Body.String())
			}
			if startCalls.Load() != before {
				t.Fatalf("StartCascade leaked orphan cascade! before=%d after=%d", before, startCalls.Load())
			}
		})
	}

	// 2. Empty question IS allowed when attachments, media, contextItems, or non-btw slashCommands are present.
	validEmptyQ := []struct {
		name string
		body map[string]interface{}
	}{
		{"attachments only", map[string]interface{}{"parentCascadeId": "p1", "question": "", "attachments": []interface{}{map[string]interface{}{"id": att.ID}}}},
		{"media only", map[string]interface{}{"parentCascadeId": "p1", "question": "", "media": []interface{}{map[string]interface{}{"inlineData": smallPNG, "mimeType": "image/png"}}}},
		{"contextItems only", map[string]interface{}{"parentCascadeId": "p1", "question": "", "contextItems": []interface{}{map[string]interface{}{"id": "f1", "type": "file", "label": "a.go", "path": "/a.go"}}}},
		{"slashCommands only", map[string]interface{}{"parentCascadeId": "p1", "question": "", "slashCommands": []interface{}{"btw", "plan"}}},
	}
	for _, tc := range validEmptyQ {
		t.Run("allows empty question with "+tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(tc.body)
			rec := httptest.NewRecorder()
			p.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/gateway/btw/start", bytes.NewReader(raw)))
			if rec.Code != http.StatusOK {
				t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
			}
		})
	}
}
