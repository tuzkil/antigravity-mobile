package hub

import (
	"compress/flate"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"antigravity-mobile/internal/proxy"

	"github.com/gorilla/websocket"
)

const (
	hubWSReadTimeout     = 60 * time.Second
	hubWSWriteTimeout    = 10 * time.Second
	hubWSPingInterval    = 20 * time.Second
	hubWSMaxMessageBytes = 32 * 1024 * 1024
)

var hubWSUpgrader = websocket.Upgrader{
	ReadBufferSize:    65536,
	WriteBufferSize:   65536,
	EnableCompression: true,
	CheckOrigin: func(r *http.Request) bool {
		return proxy.IsAllowedOrigin(r.Header.Get("Origin"), r.Host)
	},
}

func isWebSocketUpgrade(r *http.Request) bool {
	return strings.Contains(strings.ToLower(r.Header.Get("Upgrade")), "websocket")
}

// buildNodeWSURL converts an http(s) node base URL into a ws(s) URL, stripping client auth query parameters.
func buildNodeWSURL(baseURL, reqPath, rawQuery string) (string, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return "", err
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		u.Scheme = "wss"
	default:
		u.Scheme = "ws"
	}
	u.Path = strings.TrimRight(u.Path, "/") + reqPath

	if rawQuery != "" {
		q, err := url.ParseQuery(rawQuery)
		if err == nil {
			q.Del("ticket")
			q.Del("auth_token")
			q.Del("token")
			q.Del("mgy_node")
			u.RawQuery = q.Encode()
		} else {
			u.RawQuery = rawQuery
		}
	}
	return u.String(), nil
}

// bridgeWSToNode upgrades a client WebSocket connection and transparently bridges all frames
// bidirectionally to the target remote LAN node.
func (h *Hub) bridgeWSToNode(w http.ResponseWriter, r *http.Request, node NodeConfig, overridePath string) {
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" && !proxy.IsAllowedOrigin(origin, r.Host) {
		writeJSONError(w, http.StatusForbidden, "origin not allowed")
		return
	}
	reqPath := r.URL.Path
	if overridePath != "" {
		reqPath = overridePath
	}
	upstreamURL, err := buildNodeWSURL(node.BaseURL, reqPath, r.URL.RawQuery)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "invalid node ws url")
		return
	}

	dialHeader := make(http.Header)
	dialHeader.Set("User-Agent", "mgy-hub")
	dialHeader.Set(HeaderHubForwarded, "1")
	if node.Token != "" {
		dialHeader.Set(HeaderHubToken, node.Token)
		dialHeader.Set("Authorization", "Bearer "+node.Token)
	}
	if len(node.DenyPaths) > 0 {
		if encoded := proxy.EncodeDenyPathsHeader(node.DenyPaths); encoded != "" {
			dialHeader.Set(proxy.HeaderHubDenyPaths, encoded)
		}
	}
	if proto := r.Header.Get("Sec-WebSocket-Protocol"); proto != "" {
		dialHeader.Set("Sec-WebSocket-Protocol", proto)
	}
	if al := strings.TrimSpace(r.Header.Get("Accept-Language")); al != "" {
		dialHeader.Set("Accept-Language", al)
	}

	dialer := websocket.Dialer{
		Proxy:             nil,
		NetDialContext:    h.dialTunnelOrDirect(&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}),
		HandshakeTimeout:  5 * time.Second,
		ReadBufferSize:    65536,
		WriteBufferSize:   65536,
		EnableCompression: false,
	}

	upstreamConn, resp, err := dialer.DialContext(r.Context(), upstreamURL, dialHeader)
	if err != nil {
		if resp != nil {
			var respBody []byte
			if resp.Body != nil {
				respBody, _ = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
				_ = resp.Body.Close()
			}
			if resp.StatusCode != 0 && resp.StatusCode != http.StatusSwitchingProtocols {
				copyResponseHeaders(w.Header(), resp.Header, true)
				w.Header().Set("Content-Length", strconv.Itoa(len(respBody)))
				w.WriteHeader(resp.StatusCode)
				if len(respBody) > 0 {
					_, _ = w.Write(respBody)
				}
				return
			}
		}
		h.markNodeError(node.ID, err)
		writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("node %s websocket dial failed: %v", node.Name, err))
		return
	}

	var upgradeRespHdr http.Header
	if resp != nil {
		if negotiatedProto := strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Protocol")); negotiatedProto != "" {
			upgradeRespHdr = http.Header{"Sec-WebSocket-Protocol": []string{negotiatedProto}}
		}
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
	}

	clientConn, err := hubWSUpgrader.Upgrade(w, r, upgradeRespHdr)
	if err != nil {
		_ = upstreamConn.Close()
		slog.Warn("[HubWS] Client upgrade failed", "node", node.ID, "path", reqPath, "err", err)
		return
	}
	_ = clientConn.SetCompressionLevel(flate.BestSpeed)

	untrackClient := h.trackWS(clientConn)
	untrackUpstream := h.trackWS(upstreamConn)
	defer untrackClient()
	defer untrackUpstream()

	clientConn.SetReadLimit(hubWSMaxMessageBytes)
	upstreamConn.SetReadLimit(hubWSMaxMessageBytes)
	_ = clientConn.SetReadDeadline(time.Now().Add(hubWSReadTimeout))
	_ = upstreamConn.SetReadDeadline(time.Now().Add(hubWSReadTimeout))
	clientConn.SetPongHandler(func(string) error {
		return clientConn.SetReadDeadline(time.Now().Add(hubWSReadTimeout))
	})
	upstreamConn.SetPongHandler(func(string) error {
		return upstreamConn.SetReadDeadline(time.Now().Add(hubWSReadTimeout))
	})

	var clientWriteMu, upstreamWriteMu sync.Mutex
	stopPing := make(chan struct{})
	var closeOnce sync.Once
	closeBoth := func() {
		closeOnce.Do(func() {
			close(stopPing)
			_ = clientConn.Close()
			_ = upstreamConn.Close()
		})
	}
	defer closeBoth()

	go func() {
		ticker := time.NewTicker(hubWSPingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stopPing:
				return
			case <-ticker.C:
				clientWriteMu.Lock()
				_ = clientConn.SetWriteDeadline(time.Now().Add(hubWSWriteTimeout))
				err1 := clientConn.WriteMessage(websocket.PingMessage, nil)
				clientWriteMu.Unlock()

				upstreamWriteMu.Lock()
				_ = upstreamConn.SetWriteDeadline(time.Now().Add(hubWSWriteTimeout))
				err2 := upstreamConn.WriteMessage(websocket.PingMessage, nil)
				upstreamWriteMu.Unlock()

				if err1 != nil || err2 != nil {
					closeBoth()
					return
				}
			}
		}
	}()

	var wg sync.WaitGroup
	wg.Add(2)
	upstreamDone := make(chan struct{})

	// client -> upstream
	go func() {
		defer wg.Done()
		defer closeBoth()
		for {
			mt, msg, err := clientConn.ReadMessage()
			if err != nil {
				if forwardWSClose(upstreamConn, err) {
					select {
					case <-upstreamDone:
					case <-time.After(150 * time.Millisecond):
					}
				}
				return
			}
			_ = clientConn.SetReadDeadline(time.Now().Add(hubWSReadTimeout))
			upstreamWriteMu.Lock()
			_ = upstreamConn.SetWriteDeadline(time.Now().Add(hubWSWriteTimeout))
			wErr := upstreamConn.WriteMessage(mt, msg)
			upstreamWriteMu.Unlock()
			if wErr != nil {
				return
			}
		}
	}()

	// upstream -> client
	go func() {
		defer close(upstreamDone)
		defer wg.Done()
		defer closeBoth()
		for {
			mt, msg, err := upstreamConn.ReadMessage()
			if err != nil {
				forwardWSClose(clientConn, err)
				return
			}
			_ = upstreamConn.SetReadDeadline(time.Now().Add(hubWSReadTimeout))
			clientWriteMu.Lock()
			_ = clientConn.SetWriteDeadline(time.Now().Add(hubWSWriteTimeout))
			wErr := clientConn.WriteMessage(mt, msg)
			clientWriteMu.Unlock()
			if wErr != nil {
				return
			}
		}
	}()

	wg.Wait()
}

func isForwardableWSCloseCode(code int) bool {
	return code >= 1000 && code < 5000 &&
		code != websocket.CloseNoStatusReceived &&
		code != websocket.CloseAbnormalClosure &&
		code != websocket.CloseTLSHandshake
}

func truncateWSCloseReason(reason string) string {
	if len(reason) <= 123 {
		return reason
	}
	for len(reason) > 123 {
		_, size := utf8.DecodeLastRuneInString(reason)
		if size <= 0 {
			return reason[:123]
		}
		reason = reason[:len(reason)-size]
	}
	return reason
}

func forwardWSClose(dst *websocket.Conn, readErr error) bool {
	var ce *websocket.CloseError
	if !errors.As(readErr, &ce) || !isForwardableWSCloseCode(ce.Code) {
		return false
	}
	reason := truncateWSCloseReason(ce.Text)
	_ = dst.WriteControl(
		websocket.CloseMessage,
		websocket.FormatCloseMessage(ce.Code, reason),
		time.Now().Add(time.Second),
	)
	return true
}
