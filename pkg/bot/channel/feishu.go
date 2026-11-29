package channel

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/millken/deepai/pkg/bot"
	"golang.org/x/net/websocket"
)

// feishuMaxMessageEdits stays below Feishu's 20-edit-per-message ceiling on
// PUT /open-apis/im/v1/messages/{id} so Gateway can fall back to SendText.
const (
	feishuMaxMessageEdits     = 18
	defaultFeishuPingInterval = 30 * time.Second
	defaultFeishuReadTimeout  = 90 * time.Second
)

// FeishuConfig configures the Feishu (Lark) adapter (docs/BOT_NEXT_DESIGN.md §5.4).
type FeishuConfig struct {
	AppID          string
	AppSecret      string
	BotOpenID      string // optional bot open_id for exact group @mention matching
	APIBaseURL     string // default "https://open.feishu.cn"
	EventStreamURL string // optional WS endpoint (default resolved via callback/ws/endpoint)
	HTTPClient     *http.Client
	PingInterval   time.Duration // optional WS ping period (default 30s)
	ReadTimeout    time.Duration // optional WS read idle deadline (default 90s)
}

type FeishuAdapter struct {
	appID        string
	appSecret    string
	botOpenID    string
	baseURL      string
	streamURL    string
	client       *http.Client
	pingInterval time.Duration
	readTimeout  time.Duration
	mu           sync.Mutex
	token        string
	tokenUntil   time.Time
	editCounts   map[string]int
}

func NewFeishuAdapter(cfg FeishuConfig) *FeishuAdapter {
	base := strings.TrimRight(strings.TrimSpace(cfg.APIBaseURL), "/")
	if base == "" {
		base = "https://open.feishu.cn"
	}
	c := cfg.HTTPClient
	if c == nil {
		c = &http.Client{Timeout: 30 * time.Second}
	}
	pingIv := cfg.PingInterval
	if pingIv <= 0 {
		pingIv = defaultFeishuPingInterval
	}
	readTO := cfg.ReadTimeout
	if readTO <= 0 {
		readTO = defaultFeishuReadTimeout
	}
	return &FeishuAdapter{
		appID:        strings.TrimSpace(cfg.AppID),
		appSecret:    strings.TrimSpace(cfg.AppSecret),
		botOpenID:    strings.TrimSpace(cfg.BotOpenID),
		baseURL:      base,
		streamURL:    strings.TrimSpace(cfg.EventStreamURL),
		client:       c,
		pingInterval: pingIv,
		readTimeout:  readTO,
		editCounts:   map[string]int{},
	}
}

func (f *FeishuAdapter) Name() string { return "feishu" }

// Start connects to the configured Feishu WS event stream (re-resolving the
// endpoint on each reconnect when EventStreamURL is not pinned).
func (f *FeishuAdapter) Start(ctx context.Context, onInbound func(InboundMessage)) error {
	if f.appID == "" || f.appSecret == "" {
		return fmt.Errorf("feishu: app_id and app_secret are required")
	}
	// Best-effort lookup of our own bot open_id when not configured explicitly,
	// so group @mention matching only triggers when this bot itself is mentioned.
	if f.getBotOpenID() == "" {
		if oid, err := f.resolveBotOpenID(ctx); err == nil && oid != "" {
			f.mu.Lock()
			f.botOpenID = oid
			f.mu.Unlock()
		} else if err != nil && ctx.Err() == nil {
			slog.Warn("channel: feishu resolve bot_open_id failed (group @mentions require bot_open_id)", "err", err)
		}
	}
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		wsURL := f.streamURL
		if wsURL == "" {
			var err error
			wsURL, err = f.resolveWSEndpoint(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				slog.Warn("channel: feishu resolve WS endpoint failed", "err", err)
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(3 * time.Second):
					continue
				}
			}
		}
		if err := f.runWSOnce(ctx, wsURL, onInbound); err != nil && ctx.Err() == nil {
			slog.Warn("channel: feishu WS disconnected", "err", err)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(3 * time.Second):
			}
		}
	}
}

func (f *FeishuAdapter) resolveWSEndpoint(ctx context.Context) (string, error) {
	body, _ := json.Marshal(map[string]string{"AppID": f.appID, "AppSecret": f.appSecret})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.baseURL+"/callback/ws/endpoint", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var env struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			URL string `json:"URL"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return "", err
	}
	if env.Code != 0 || env.Data.URL == "" {
		return "", fmt.Errorf("feishu ws endpoint error (%d): %s", env.Code, env.Msg)
	}
	return env.Data.URL, nil
}

type feishuMention struct {
	Key  string `json:"key"`
	Name string `json:"name"`
	ID   struct {
		OpenID string `json:"open_id"`
	} `json:"id"`
}

type feishuEventEnvelope struct {
	Header struct {
		EventType string `json:"event_type"`
	} `json:"header"`
	Event struct {
		Sender struct {
			SenderID struct {
				OpenID string `json:"open_id"`
			} `json:"sender_id"`
		} `json:"sender"`
		Operator *struct {
			OpenID string `json:"open_id"`
		} `json:"operator,omitempty"`
		Context *struct {
			OpenMessageID string `json:"open_message_id"`
			OpenChatID    string `json:"open_chat_id"`
		} `json:"context,omitempty"`
		Message struct {
			MessageID   string          `json:"message_id"`
			ChatID      string          `json:"chat_id"`
			ThreadID    string          `json:"thread_id"`
			ChatType    string          `json:"chat_type"` // "p2p" | "group"
			MessageType string          `json:"message_type"`
			Content     string          `json:"content"`
			Mentions    []feishuMention `json:"mentions"`
		} `json:"message"`
		Action *struct {
			Value map[string]string `json:"value"`
		} `json:"action,omitempty"`
	} `json:"event"`
}

// feishuActivityConn refreshes the underlying socket's read deadline before
// each Read so incoming WS control frames (such as Pong replies consumed
// internally by x/net/websocket) keep the connection alive while silent NAT
// drops time out deterministically.
type feishuActivityConn struct {
	net.Conn
	readTimeout time.Duration
}

func (c *feishuActivityConn) Read(b []byte) (int, error) {
	if c.readTimeout > 0 {
		_ = c.Conn.SetReadDeadline(time.Now().Add(c.readTimeout))
	}
	return c.Conn.Read(b)
}

var feishuPingCodec = websocket.Codec{
	Marshal: func(any) ([]byte, byte, error) {
		return []byte("ping"), websocket.PingFrame, nil
	},
}

func dialFeishuWS(ctx context.Context, wsURL, origin string, readTimeout time.Duration) (*websocket.Conn, net.Conn, error) {
	wsCfg, err := websocket.NewConfig(wsURL, origin)
	if err != nil {
		return nil, nil, err
	}
	loc := wsCfg.Location
	if loc == nil || loc.Host == "" {
		return nil, nil, fmt.Errorf("invalid feishu ws url %q", wsURL)
	}
	hostPort := loc.Host
	if loc.Port() == "" {
		if strings.EqualFold(loc.Scheme, "wss") {
			hostPort = net.JoinHostPort(loc.Hostname(), "443")
		} else {
			hostPort = net.JoinHostPort(loc.Hostname(), "80")
		}
	}
	dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	var rawConn net.Conn
	if strings.EqualFold(loc.Scheme, "wss") {
		tlsCfg := wsCfg.TlsConfig
		if tlsCfg == nil {
			tlsCfg = &tls.Config{ServerName: loc.Hostname()}
		} else if tlsCfg.ServerName == "" {
			cp := tlsCfg.Clone()
			cp.ServerName = loc.Hostname()
			tlsCfg = cp
		}
		rawConn, err = (&tls.Dialer{NetDialer: dialer, Config: tlsCfg}).DialContext(ctx, "tcp", hostPort)
	} else {
		rawConn, err = dialer.DialContext(ctx, "tcp", hostPort)
	}
	if err != nil {
		return nil, nil, err
	}
	wrapped := &feishuActivityConn{Conn: rawConn, readTimeout: readTimeout}
	wsConn, err := websocket.NewClient(wsCfg, wrapped)
	if err != nil {
		_ = rawConn.Close()
		return nil, nil, err
	}
	return wsConn, rawConn, nil
}

func (f *FeishuAdapter) runWSOnce(ctx context.Context, wsURL string, onInbound func(InboundMessage)) error {
	conn, rawConn, err := dialFeishuWS(ctx, wsURL, f.baseURL, f.readTimeout)
	if err != nil {
		return err
	}
	done := make(chan struct{})
	defer close(done)
	defer conn.Close()
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()
	if f.pingInterval > 0 {
		writeTO := min(f.readTimeout, 10*time.Second)
		if writeTO <= 0 {
			writeTO = 10 * time.Second
		}
		go func() {
			tick := time.NewTicker(f.pingInterval)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-done:
					return
				case <-tick.C:
					_ = rawConn.SetWriteDeadline(time.Now().Add(writeTO))
					if err := feishuPingCodec.Send(conn, nil); err != nil {
						_ = conn.Close()
						return
					}
				}
			}
		}()
	}
	for {
		var raw []byte
		if err := websocket.Message.Receive(conn, &raw); err != nil {
			return err
		}
		if msg, ok := f.parseEvent(raw); ok {
			onInbound(msg)
		}
	}
}

// ParseFeishuEvent normalizes a Feishu v2 message or card-action JSON event.
func ParseFeishuEvent(raw []byte) (InboundMessage, bool) {
	return parseFeishuEvent(raw, "", nil)
}

func (f *FeishuAdapter) getBotOpenID() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.botOpenID
}

func (f *FeishuAdapter) resolveBotOpenID(ctx context.Context) (string, error) {
	tok, err := f.tenantToken(ctx)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.baseURL+"/open-apis/bot/v3/info", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := f.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var res struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Bot  struct {
			OpenID string `json:"open_id"`
		} `json:"bot"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return "", err
	}
	if res.Code != 0 {
		return "", fmt.Errorf("feishu bot info (%d): %s", res.Code, res.Msg)
	}
	return strings.TrimSpace(res.Bot.OpenID), nil
}

func (f *FeishuAdapter) parseEvent(raw []byte) (InboundMessage, bool) {
	return parseFeishuEvent(raw, f.getBotOpenID(), f)
}

func parseFeishuEvent(raw []byte, botOpenID string, adapter *FeishuAdapter) (InboundMessage, bool) {
	var env feishuEventEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return InboundMessage{}, false
	}
	if env.Event.Action != nil {
		if cb := env.Event.Action.Value["callback_data"]; cb != "" {
			userID := env.Event.Sender.SenderID.OpenID
			if env.Event.Operator != nil && env.Event.Operator.OpenID != "" {
				userID = env.Event.Operator.OpenID
			}
			chatID := env.Event.Message.ChatID
			msgID := env.Event.Message.MessageID
			if env.Event.Context != nil {
				if env.Event.Context.OpenChatID != "" {
					chatID = env.Event.Context.OpenChatID
				}
				if env.Event.Context.OpenMessageID != "" {
					msgID = env.Event.Context.OpenMessageID
				}
			}
			return InboundMessage{
				Channel:      "feishu",
				UserID:       userID,
				ChatID:       chatID,
				ThreadID:     env.Event.Message.ThreadID,
				MessageID:    msgID,
				Mentioned:    true,
				CallbackData: cb,
			}, true
		}
	}
	if env.Header.EventType != "im.message.receive_v1" {
		return InboundMessage{}, false
	}
	m := env.Event.Message
	var contentObj struct {
		Text     string `json:"text"`
		ImageKey string `json:"image_key"`
		FileKey  string `json:"file_key"`
		FileName string `json:"file_name"`
	}
	_ = json.Unmarshal([]byte(m.Content), &contentObj)
	isGroup := m.ChatType != "" && m.ChatType != "p2p"
	mentioned := !isGroup
	if isGroup && botOpenID != "" && len(m.Mentions) > 0 {
		for _, mt := range m.Mentions {
			if mt.ID.OpenID == botOpenID {
				mentioned = true
				break
			}
		}
	}

	var atts []InboundAttachment
	switch m.MessageType {
	case "image":
		if contentObj.ImageKey != "" && adapter != nil {
			msgID, key := m.MessageID, contentObj.ImageKey
			atts = append(atts, InboundAttachment{
				Name:     "image.png",
				MimeType: "image/png",
				Download: func(dlCtx context.Context) ([]byte, error) {
					return adapter.downloadResource(dlCtx, msgID, key, "image")
				},
			})
		}
	case "file":
		if contentObj.FileKey != "" && adapter != nil {
			msgID, key := m.MessageID, contentObj.FileKey
			name := strings.TrimSpace(contentObj.FileName)
			if name == "" {
				name = "file"
			}
			atts = append(atts, InboundAttachment{
				Name: name,
				Download: func(dlCtx context.Context) ([]byte, error) {
					return adapter.downloadResource(dlCtx, msgID, key, "file")
				},
			})
		}
	}

	return InboundMessage{
		Channel:     "feishu",
		UserID:      env.Event.Sender.SenderID.OpenID,
		ChatID:      m.ChatID,
		ThreadID:    m.ThreadID,
		MessageID:   m.MessageID,
		IsGroup:     isGroup,
		Mentioned:   mentioned,
		Text:        strings.TrimSpace(contentObj.Text),
		Attachments: atts,
	}, true
}

func (f *FeishuAdapter) downloadResource(ctx context.Context, messageID, fileKey, resType string) ([]byte, error) {
	tok, err := f.tenantToken(ctx)
	if err != nil {
		return nil, err
	}
	u := fmt.Sprintf("%s/open-apis/im/v1/messages/%s/resources/%s?type=%s",
		f.baseURL, url.PathEscape(messageID), url.PathEscape(fileKey), url.QueryEscape(resType))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("feishu download resource status %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, bot.MaxAttachmentBytes+1))
}

func (f *FeishuAdapter) tenantToken(ctx context.Context) (string, error) {
	f.mu.Lock()
	if f.token != "" && time.Now().Before(f.tokenUntil) {
		tok := f.token
		f.mu.Unlock()
		return tok, nil
	}
	f.mu.Unlock()

	raw, _ := json.Marshal(map[string]string{"app_id": f.appID, "app_secret": f.appSecret})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.baseURL+"/open-apis/auth/v3/tenant_access_token/internal", bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var res struct {
		Code              int    `json:"code"`
		Msg               string `json:"msg"`
		TenantAccessToken string `json:"tenant_access_token"`
		Expire            int    `json:"expire"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return "", err
	}
	if res.Code != 0 || res.TenantAccessToken == "" {
		return "", fmt.Errorf("feishu auth (%d): %s", res.Code, res.Msg)
	}
	ttl := time.Duration(max(60, res.Expire-120)) * time.Second
	f.mu.Lock()
	f.token = res.TenantAccessToken
	f.tokenUntil = time.Now().Add(ttl)
	f.mu.Unlock()
	return res.TenantAccessToken, nil
}

func (f *FeishuAdapter) SendText(ctx context.Context, dst Destination, text string) (string, error) {
	content, _ := json.Marshal(map[string]string{"text": text})
	return f.sendMessage(ctx, dst.ChatID, "text", string(content))
}

func (f *FeishuAdapter) EditText(ctx context.Context, _ Destination, msgID, text string) error {
	f.mu.Lock()
	if f.editCounts == nil {
		f.editCounts = map[string]int{}
	}
	if f.editCounts[msgID] >= feishuMaxMessageEdits {
		f.mu.Unlock()
		return fmt.Errorf("feishu edit limit reached for message %s", msgID)
	}
	if len(f.editCounts) > 1000 {
		f.editCounts = map[string]int{}
	}
	f.editCounts[msgID]++
	f.mu.Unlock()

	tok, err := f.tenantToken(ctx)
	if err != nil {
		return err
	}
	content, _ := json.Marshal(map[string]string{"text": text})
	body, _ := json.Marshal(map[string]string{"msg_type": "text", "content": string(content)})
	// Feishu edits text messages via PUT /open-apis/im/v1/messages/{message_id}
	// (PATCH is reserved for interactive cards).
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, f.baseURL+"/open-apis/im/v1/messages/"+msgID, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("feishu edit status %d", resp.StatusCode)
	}
	return nil
}

func (f *FeishuAdapter) DeleteMessage(ctx context.Context, _ Destination, msgID string) error {
	if strings.TrimSpace(msgID) == "" {
		return fmt.Errorf("empty feishu message_id")
	}
	tok, err := f.tenantToken(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, f.baseURL+"/open-apis/im/v1/messages/"+url.PathEscape(msgID), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := f.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("feishu delete message status %d", resp.StatusCode)
	}
	return nil
}

func (f *FeishuAdapter) SendQuestion(ctx context.Context, dst Destination, q bot.Question) (string, error) {
	actions := make([]map[string]any, 0, len(q.Options))
	for _, opt := range q.Options {
		actions = append(actions, map[string]any{
			"tag":  "button",
			"text": map[string]string{"tag": "plain_text", "content": opt},
			"type": "default",
			"value": map[string]string{
				"callback_data": "ans:" + q.ID + ":" + opt,
			},
		})
	}
	elements := []any{map[string]any{"tag": "markdown", "content": q.Text}}
	if len(actions) > 0 {
		elements = append(elements, map[string]any{"tag": "action", "actions": actions})
	}
	card := map[string]any{
		"header": map[string]any{
			"title": map[string]string{"tag": "plain_text", "content": "DeepAI 需要确认"},
		},
		"elements": elements,
	}
	rawCard, _ := json.Marshal(card)
	return f.sendMessage(ctx, dst.ChatID, "interactive", string(rawCard))
}

func (f *FeishuAdapter) SendAttachment(ctx context.Context, dst Destination, filePath, _ string) error {
	tok, err := f.tenantToken(ctx)
	if err != nil {
		return err
	}
	file, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer file.Close()

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("file_type", "stream")
	_ = mw.WriteField("file_name", filepath.Base(filePath))
	fw, err := mw.CreateFormFile("file", filepath.Base(filePath))
	if err != nil {
		return err
	}
	if _, err := io.Copy(fw, file); err != nil {
		return err
	}
	_ = mw.Close()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.baseURL+"/open-apis/im/v1/files", &body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := f.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var up struct {
		Code int `json:"code"`
		Data struct {
			FileKey string `json:"file_key"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&up); err != nil {
		return err
	}
	if up.Code != 0 || up.Data.FileKey == "" {
		return fmt.Errorf("feishu file upload failed (code=%d)", up.Code)
	}
	content, _ := json.Marshal(map[string]string{"file_key": up.Data.FileKey})
	_, err = f.sendMessage(ctx, dst.ChatID, "file", string(content))
	return err
}

func (f *FeishuAdapter) sendMessage(ctx context.Context, chatID, msgType, content string) (string, error) {
	tok, err := f.tenantToken(ctx)
	if err != nil {
		return "", err
	}
	body, _ := json.Marshal(map[string]string{
		"receive_id": chatID,
		"msg_type":   msgType,
		"content":    content,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.baseURL+"/open-apis/im/v1/messages?receive_id_type=chat_id", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var res struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			MessageID string `json:"message_id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return "", err
	}
	if res.Code != 0 {
		return "", fmt.Errorf("feishu sendMessage (%d): %s", res.Code, res.Msg)
	}
	return res.Data.MessageID, nil
}
