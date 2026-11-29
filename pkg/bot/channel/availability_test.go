package channel

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/millken/deepai/pkg/bot"
	"golang.org/x/net/websocket"
)

const wsAcceptGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// TestFeishuWSReadTimeoutDetectsSilentDisconnectAndPings verifies Issue #5 (part 1):
//  1. A dead/NAT-blackholed WS socket that stops answering Ping frames exits
//     runWSOnce promptly upon ReadTimeout instead of hanging forever.
//  2. A healthy WS server that answers Ping with Pong stays connected across
//     multiple ReadTimeout windows without spurious disconnects.
func TestFeishuWSReadTimeoutDetectsSilentDisconnectAndPings(t *testing.T) {
	// 1. Silent blackhole TCP server: completes HTTP 101 WS upgrade, then never sends or replies again.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var accepted []net.Conn
	var accMu sync.Mutex
	defer func() {
		accMu.Lock()
		for _, c := range accepted {
			_ = c.Close()
		}
		accMu.Unlock()
	}()

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			accMu.Lock()
			accepted = append(accepted, conn)
			accMu.Unlock()
			go func(c net.Conn) {
				req, err := http.ReadRequest(bufio.NewReader(c))
				if err != nil {
					return
				}
				key := req.Header.Get("Sec-WebSocket-Key")
				sum := sha1.Sum([]byte(key + wsAcceptGUID))
				accept := base64.StdEncoding.EncodeToString(sum[:])
				resp := "HTTP/1.1 101 Switching Protocols\r\n" +
					"Upgrade: websocket\r\n" +
					"Connection: Upgrade\r\n" +
					"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
				_, _ = c.Write([]byte(resp))
				// Drain incoming Ping bytes without ever sending Pong or data frames.
				buf := make([]byte, 256)
				for {
					if _, err := c.Read(buf); err != nil {
						return
					}
				}
			}(conn)
		}
	}()

	deadAdapter := NewFeishuAdapter(FeishuConfig{
		AppID:          "cli_test",
		AppSecret:      "sec_test",
		APIBaseURL:     "http://" + ln.Addr().String(),
		EventStreamURL: "ws://" + ln.Addr().String() + "/ws",
		PingInterval:   30 * time.Millisecond,
		ReadTimeout:    120 * time.Millisecond,
	})

	start := time.Now()
	err = deadAdapter.runWSOnce(context.Background(), "ws://"+ln.Addr().String()+"/ws", func(InboundMessage) {})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected runWSOnce on silent WS peer to return a timeout error")
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("runWSOnce took %s to detect dead socket, want < 1.5s", elapsed)
	}

	// 2. Healthy WS server (x/net/websocket automatically replies Pong to PingFrame):
	// connection must stay alive well beyond ReadTimeout.
	healthyWS := httptest.NewServer(websocket.Server{
		Handshake: func(*websocket.Config, *http.Request) error { return nil },
		Handler: func(ws *websocket.Conn) {
			var raw []byte
			for {
				if err := websocket.Message.Receive(ws, &raw); err != nil {
					return
				}
			}
		},
	})
	defer healthyWS.Close()

	liveWSURL := "ws" + strings.TrimPrefix(healthyWS.URL, "http")
	liveAdapter := NewFeishuAdapter(FeishuConfig{
		AppID:          "cli_test",
		AppSecret:      "sec_test",
		APIBaseURL:     healthyWS.URL,
		EventStreamURL: liveWSURL,
		PingInterval:   25 * time.Millisecond,
		ReadTimeout:    90 * time.Millisecond,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 260*time.Millisecond)
	defer cancel()
	err = liveAdapter.runWSOnce(ctx, liveWSURL, func(InboundMessage) {})
	if ctx.Err() == nil {
		t.Fatalf("healthy WS server with Pong replies disconnected prematurely: %v", err)
	}
}

type pushAdapter struct {
	mockAdapter
	onInbound func(InboundMessage)
	ready     chan struct{}
}

func (a *pushAdapter) Start(ctx context.Context, onInbound func(InboundMessage)) error {
	a.onInbound = onInbound
	close(a.ready)
	<-ctx.Done()
	return ctx.Err()
}

// TestGatewayDeduplicationPerChatIsolationAndImmediateCancel verifies Issue #5 (parts 2 & 3):
// 1. Platform redeliveries of the same (channel, chat_id, message_id) only execute once.
// 2. Slow attachment downloads in Chat A never block Chat B or adapter polling.
// 3. `/cancel` bypasses a stalled attachment download queue in the same chat.
func TestGatewayDeduplicationPerChatIsolationAndImmediateCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rt := &fakeChannelRuntime{blockCh: make(chan struct{})}
	m, err := bot.NewManager(bot.Options{
		Runtime:       rt,
		Store:         bot.NewMemoryStore(),
		UploadBaseDir: t.TempDir(),
		IdleTimeout:   -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close(context.Background())

	ad := &pushAdapter{
		mockAdapter: mockAdapter{name: "feishu"},
		ready:       make(chan struct{}),
	}
	gw := NewGateway(GatewayOptions{Manager: m})
	gw.Register(ad, AccessPolicy{
		AllowUsers:         []string{"u1"},
		StreamEditInterval: 10 * time.Millisecond,
	})
	if err := gw.Start(ctx); err != nil {
		t.Fatal(err)
	}
	<-ad.ready

	// 1. Redelivered MessageID is processed only once.
	dupMsg := InboundMessage{
		Channel:   "feishu",
		UserID:    "u1",
		ChatID:    "chat_dedup",
		MessageID: "om_same_1",
		Text:      "once only",
	}
	ad.onInbound(dupMsg)
	ad.onInbound(dupMsg)
	ad.onInbound(dupMsg)
	ad.waitForSent(t, "echo:default:once only")
	time.Sleep(50 * time.Millisecond)

	sessions, _ := m.ListSessions(10)
	if len(sessions) != 1 || sessions[0].MsgCount != 2 {
		t.Fatalf("duplicate message_id executed multiple times: sessions=%+v", sessions)
	}

	// 2. Slow attachment download in chat_slow MUST NOT block chat_fast!
	slowDownloadStarted := make(chan struct{})
	releaseSlowDownload := make(chan struct{})
	var dlCount atomic.Int32

	ad.onInbound(InboundMessage{
		Channel:   "feishu",
		UserID:    "u1",
		ChatID:    "chat_slow",
		MessageID: "om_slow_1",
		Text:      "with slow file",
		Attachments: []InboundAttachment{{
			Name: "big.txt",
			Download: func(dlCtx context.Context) ([]byte, error) {
				if dlCount.Add(1) == 1 {
					close(slowDownloadStarted)
				}
				select {
				case <-releaseSlowDownload:
					return []byte("slow-content"), nil
				case <-dlCtx.Done():
					return nil, dlCtx.Err()
				}
			},
		}},
	})

	select {
	case <-slowDownloadStarted:
	case <-time.After(time.Second):
		t.Fatal("slow attachment download did not start")
	}

	fastStart := time.Now()
	ad.onInbound(InboundMessage{
		Channel:   "feishu",
		UserID:    "u1",
		ChatID:    "chat_fast",
		MessageID: "om_fast_1",
		Text:      "fast ping",
	})
	ad.waitForSent(t, "echo:default:fast ping")
	if elapsed := time.Since(fastStart); elapsed > 500*time.Millisecond {
		t.Fatalf("chat_fast was head-of-line blocked by chat_slow (%s)", elapsed)
	}

	// 3. Start a blocking turn in chat_cancel, queue a slow attachment behind it,
	// and verify `/cancel` still executes immediately without waiting on the slow download!
	ad.onInbound(InboundMessage{
		Channel:   "feishu",
		UserID:    "u1",
		ChatID:    "chat_cancel",
		MessageID: "om_blk_1",
		Text:      "block",
	})
	time.Sleep(40 * time.Millisecond)

	cancelChatSlowStarted := make(chan struct{})
	ad.onInbound(InboundMessage{
		Channel:   "feishu",
		UserID:    "u1",
		ChatID:    "chat_cancel",
		MessageID: "om_blk_att",
		Text:      "queued slow",
		Attachments: []InboundAttachment{{
			Name: "hang.bin",
			Download: func(dlCtx context.Context) ([]byte, error) {
				close(cancelChatSlowStarted)
				<-releaseSlowDownload
				return []byte("ok"), nil
			},
		}},
	})
	<-cancelChatSlowStarted

	ad.onInbound(InboundMessage{
		Channel:   "feishu",
		UserID:    "u1",
		ChatID:    "chat_cancel",
		MessageID: "om_cancel_now",
		Text:      "/cancel",
	})
	ad.waitForSent(t, "已发送中止信号")

	close(releaseSlowDownload)
	cancel()
	gw.Wait()
}

// TestGatewayDedupAllowsRetryAfterFailureAndDedupsCallbacks verifies:
// 1. When attachment download or SubmitForBot fails, the dedup entry is released
//    so a platform redelivery with the same MessageID succeeds on retry, while
//    a subsequent redelivery after success IS dropped.
// 2. Duplicate inline button callbacks ("ans:<qid>:<option>") are deduplicated
//    (both concurrently and sequentially) so AnswerForBot is only invoked once.
func TestGatewayDedupAllowsRetryAfterFailureAndDedupsCallbacks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rt := &fakeChannelRuntime{blockCh: make(chan struct{})}
	m, err := bot.NewManager(bot.Options{
		Runtime:       rt,
		Store:         bot.NewMemoryStore(),
		UploadBaseDir: t.TempDir(),
		IdleTimeout:   -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close(context.Background())

	if _, err := m.CreateBot(ctx, bot.CreateBotRequest{ID: "ops", Name: "Ops"}); err != nil {
		t.Fatal(err)
	}

	ad := &mockAdapter{name: "feishu"}
	gw := NewGateway(GatewayOptions{Manager: m})
	gw.Register(ad, AccessPolicy{
		DefaultBotID:       "ops",
		AllowUsers:         []string{"u1"},
		StreamEditInterval: 10 * time.Millisecond,
	})

	// 1. Attachment download fails on 1st delivery -> 2nd redelivery with the
	// same MessageID MUST succeed -> 3rd redelivery MUST be dropped.
	var dlAttempts atomic.Int32
	attMsg := InboundMessage{
		Channel:   "feishu",
		UserID:    "u1",
		ChatID:    "chat_retry_dl",
		MessageID: "om_retry_dl_1",
		Text:      "retry attachment",
		Attachments: []InboundAttachment{{
			Name: "report.txt",
			Download: func(context.Context) ([]byte, error) {
				if dlAttempts.Add(1) == 1 {
					return nil, errors.New("transient cdn 503")
				}
				return []byte("report-body"), nil
			},
		}},
	}
	gw.HandleInbound(ctx, attMsg)
	ad.waitForSent(t, "附件 report.txt 下载失败")

	gw.HandleInbound(ctx, attMsg)
	ad.waitForSent(t, "echo:ops:retry attachment")
	time.Sleep(40 * time.Millisecond)

	// 3rd redelivery after success must be dropped (no extra download or turn).
	gw.HandleInbound(ctx, attMsg)
	time.Sleep(40 * time.Millisecond)
	if got := dlAttempts.Load(); got != 2 {
		t.Fatalf("download attempts = %d, want 2 (1 failed + 1 succeeded; 3rd dropped)", got)
	}

	// 2. SubmitForBot failure (transient invalid model on binding) MUST release
	// dedup so platform redelivery succeeds once the error condition clears.
	gw.HandleInbound(ctx, InboundMessage{
		Channel:   "feishu",
		UserID:    "u1",
		ChatID:    "chat_retry_sub",
		MessageID: "om_seed",
		Text:      "seed session",
	})
	ad.waitForSent(t, "echo:ops:seed session")

	bSub, ok, _ := gw.bindings.GetBinding(ctx, "feishu", "chat_retry_sub", "")
	if !ok {
		t.Fatal("missing binding for chat_retry_sub")
	}
	badBinding := bSub
	badBinding.Model = "temporarily_unavailable_model"
	if err := gw.bindings.PutBinding(ctx, badBinding); err != nil {
		t.Fatal(err)
	}
	retrySubmitMsg := InboundMessage{
		Channel:   "feishu",
		UserID:    "u1",
		ChatID:    "chat_retry_sub",
		MessageID: "om_retry_sub_1",
		Text:      "after model restored",
	}
	gw.HandleInbound(ctx, retrySubmitMsg)
	ad.waitForSent(t, "发送失败：")

	if err := gw.bindings.PutBinding(ctx, bSub); err != nil {
		t.Fatal(err)
	}
	gw.HandleInbound(ctx, retrySubmitMsg)
	ad.waitForSent(t, "echo:ops:after model restored")
	time.Sleep(40 * time.Millisecond)

	// 3rd redelivery after successful SubmitForBot must be ignored.
	gw.HandleInbound(ctx, retrySubmitMsg)
	time.Sleep(40 * time.Millisecond)
	if _, msgs, err := m.GetSessionForBot(bSub.BotID, bSub.SessionID); err != nil || len(msgs) != 4 {
		t.Fatalf("chat_retry_sub msgs = %d (err=%v), want 4 (seed + 1 retry, duplicate dropped)", len(msgs), err)
	}

	// 3. Inline button callback ("ans:<qid>:<option>") redeliveries must be
	// deduplicated both concurrently and sequentially so AnswerForBot runs once.
	gw.HandleInbound(ctx, InboundMessage{
		Channel:   "feishu",
		UserID:    "u1",
		ChatID:    "chat_cb_dedup",
		MessageID: "om_ask_1",
		Text:      "ask",
	})
	var qID string
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		ad.mu.Lock()
		if len(ad.questions) > 0 {
			qID = ad.questions[len(ad.questions)-1].ID
		}
		ad.mu.Unlock()
		if qID != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if qID == "" {
		t.Fatal("timed out waiting for pending question")
	}

	cbMsg := InboundMessage{
		Channel:      "feishu",
		UserID:       "u1",
		ChatID:       "chat_cb_dedup",
		MessageID:    "om_q_card_1",
		CallbackData: "ans:" + qID + ":yes",
	}
	var cbWG sync.WaitGroup
	for i := 0; i < 4; i++ {
		cbWG.Add(1)
		go func() {
			defer cbWG.Done()
			gw.HandleInbound(ctx, cbMsg)
		}()
	}
	cbWG.Wait()
	// Sequential redelivery after commit must also be dropped.
	gw.HandleInbound(ctx, cbMsg)
	ad.waitForSent(t, "answered:yes")

	ad.mu.Lock()
	var selectedCount, failedCount int
	for _, s := range ad.sent {
		if s == "已选择：yes" {
			selectedCount++
		}
		if strings.Contains(s, "提交回答失败") {
			failedCount++
		}
	}
	ad.mu.Unlock()
	if selectedCount != 1 || failedCount != 0 {
		t.Fatalf("callback dedup failed: selectedCount=%d failedCount=%d sent=%v", selectedCount, failedCount, ad.sent)
	}

	cancel()
	gw.Wait()
}
