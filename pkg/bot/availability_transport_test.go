package bot

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/millken/deepai/pkg/models"
	"golang.org/x/net/websocket"
)

func TestConnectorHTTPClientDisablesKeepAlivesAndPinsDialedIP(t *testing.T) {
	c := newSafeConnectorHTTPClient(5*time.Second, nil, false, false)
	tr, ok := c.Transport.(*http.Transport)
	if !ok || !tr.DisableKeepAlives {
		t.Fatalf("expected Transport.DisableKeepAlives=true, got %+v", c.Transport)
	}

	origLookup := connectorLookupIPAddr
	origDial := connectorDialContext
	defer func() {
		connectorLookupIPAddr = origLookup
		connectorDialContext = origDial
	}()

	var lookups atomic.Int32
	var dialedAddr string
	connectorLookupIPAddr = func(_ context.Context, host string) ([]net.IPAddr, error) {
		lookups.Add(1)
		if host == "local-answer.test" {
			return []net.IPAddr{{IP: net.IPv4(127, 0, 0, 1)}}, nil
		}
		return []net.IPAddr{{IP: net.IPv4(93, 184, 216, 34)}}, nil
	}
	connectorDialContext = func(_ context.Context, _ *net.Dialer, _, addr string) (net.Conn, error) {
		dialedAddr = addr
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	}

	if _, err := tr.DialContext(context.Background(), "tcp", "local-answer.test:443"); err == nil {
		t.Fatal("expected non-public resolved IP to be rejected")
	}
	if dialedAddr != "" {
		t.Fatalf("dialer was invoked despite non-public resolved IP: %q", dialedAddr)
	}

	conn, err := tr.DialContext(context.Background(), "tcp", "api.example.com:443")
	if err != nil {
		t.Fatalf("DialContext public host failed: %v", err)
	}
	_ = conn.Close()
	if dialedAddr != "93.184.216.34:443" {
		t.Fatalf("DialContext dialed %q, want pinned IP literal 93.184.216.34:443", dialedAddr)
	}
	if got := lookups.Load(); got != 2 {
		t.Fatalf("expected 2 DNS lookups total, got %d", got)
	}
}

func TestWebSocketShutdownClosesHijackedConnAndWriteTimeout(t *testing.T) {
	ctx := context.Background()
	m, err := NewManager(Options{Runtime: panicSwitchRuntime{}, Store: NewMemoryStore(), IdleTimeout: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close(ctx)
	sess, _ := m.CreateSession(CreateSessionRequest{Title: "ws-test"})

	handlerCtx, cancelHandlers := context.WithCancel(context.Background())
	defer cancelHandlers()

	srv := httptest.NewUnstartedServer(NewServer(ServerOptions{Manager: m, Token: "tok"}))
	srv.Config.BaseContext = func(net.Listener) context.Context { return handlerCtx }
	srv.Start()
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/ws?token=tok"
	conn, err := websocket.Dial(wsURL, "", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := websocket.JSON.Send(conn, WSRequest{ID: "sub1", Op: "subscribe", SessionID: sess.ID}); err != nil {
		t.Fatal(err)
	}
	var reply WSMessage
	if err := websocket.JSON.Receive(conn, &reply); err != nil || !reply.OK {
		t.Fatalf("subscribe reply = (%+v, %v)", reply, err)
	}

	cancelHandlers()
	readDone := make(chan error, 1)
	go func() {
		var msg WSMessage
		readDone <- websocket.JSON.Receive(conn, &msg)
	}()
	select {
	case err := <-readDone:
		if err == nil {
			var msg2 WSMessage
			if err2 := websocket.JSON.Receive(conn, &msg2); err2 == nil {
				t.Fatal("expected hijacked WS connection to close on context cancellation")
			}
		}
	case <-time.After(time.Second):
		t.Fatal("hijacked WS connection hung after handlerCtx cancellation")
	}

	origWriteTO := wsWriteTimeout
	wsWriteTimeout = 80 * time.Millisecond
	defer func() { wsWriteTimeout = origWriteTO }()

	handlerCtx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	srv2 := httptest.NewUnstartedServer(NewServer(ServerOptions{Manager: m, Token: "tok"}))
	srv2.Config.BaseContext = func(net.Listener) context.Context { return handlerCtx2 }
	srv2.Start()
	defer srv2.Close()

	u2, _ := url.Parse(srv2.URL)
	rawTCP, err := net.DialTimeout("tcp", u2.Host, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer rawTCP.Close()
	if tc, ok := rawTCP.(*net.TCPConn); ok {
		_ = tc.SetReadBuffer(1024)
	}
	wsCfg, err := websocket.NewConfig("ws://"+u2.Host+"/v1/ws?token=tok", srv2.URL)
	if err != nil {
		t.Fatal(err)
	}
	stalledWS, err := websocket.NewClient(wsCfg, rawTCP)
	if err != nil {
		t.Fatal(err)
	}
	if err := websocket.JSON.Send(stalledWS, WSRequest{ID: "sub2", Op: "subscribe", SessionID: sess.ID}); err != nil {
		t.Fatal(err)
	}

	m.mu.Lock()
	sRef := m.sessions[sess.ID]
	m.mu.Unlock()
	for time.Now().Before(time.Now().Add(time.Second)) {
		if sRef.bus.subscriberCount() > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	bigText := strings.Repeat("X", 64*1024)
	for i := 0; i < 64; i++ {
		sRef.bus.publish(Event{SessionID: sess.ID, Type: EventTextDelta, Text: bigText})
	}

	cleanedUp := false
	for time.Now().Before(time.Now().Add(2 * time.Second)) {
		if sRef.bus.subscriberCount() == 0 {
			cleanedUp = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !cleanedUp {
		t.Fatal("stalled WS writer did not time out and release session subscription")
	}
}

type oaiTestRuntime struct {
	blockCh chan struct{}
}

func (r *oaiTestRuntime) Info() Info {
	return Info{DefaultModel: "m", Models: []ModelInfo{{Name: "m"}}}
}
func (r *oaiTestRuntime) DefaultModel() string   { return "m" }
func (r *oaiTestRuntime) HasModel(a string) bool { return a == "m" }
func (r *oaiTestRuntime) NewConversation(string) (Conversation, error) {
	return &oaiTestConv{rt: r}, nil
}

type oaiTestConv struct{ rt *oaiTestRuntime }

func (c *oaiTestConv) Close() error { return nil }
func (c *oaiTestConv) RunTurn(ctx context.Context, in TurnInput) (*TurnOutput, error) {
	last := in.Messages[len(in.Messages)-1].Content
	switch last {
	case "wait_forever":
		select {
		case <-c.rt.blockCh:
		case <-ctx.Done():
			return &TurnOutput{Messages: in.Messages}, ctx.Err()
		}
	case "slow_ok":
		select {
		case <-time.After(75 * time.Millisecond):
		case <-ctx.Done():
			return &TurnOutput{Messages: in.Messages}, ctx.Err()
		}
	case "fail_early":
		return &TurnOutput{Messages: in.Messages}, errors.New("upstream quota exceeded")
	}
	out := "ok:" + last
	in.Emit(Event{Type: EventTextDelta, Text: out})
	msgs := append(append([]models.Message(nil), in.Messages...), models.Message{
		ID: in.SessionID + "_ai_" + in.TurnID, SessionID: in.SessionID, Role: models.RoleAI, Content: out,
	})
	return &TurnOutput{Messages: msgs, FinalOutput: out, LLMTurns: 1}, nil
}

func TestOpenAIClientDisconnectCancelsTurnHeartbeatErrorsAndSessionCap(t *testing.T) {
	origHB := oaiHeartbeatInterval
	origCap := maxOAISessions
	oaiHeartbeatInterval = 25 * time.Millisecond
	maxOAISessions = 4
	defer func() {
		oaiHeartbeatInterval = origHB
		maxOAISessions = origCap
	}()

	rt := &oaiTestRuntime{blockCh: make(chan struct{})}
	m, err := NewManager(Options{Runtime: rt, Store: NewMemoryStore(), IdleTimeout: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close(context.Background())

	srv := NewServer(ServerOptions{Manager: m, Token: "tok"})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	reqCtx, cancelReq := context.WithCancel(context.Background())
	body1, _ := json.Marshal(map[string]any{
		"model":    "m",
		"stream":   true,
		"user":     "alice",
		"messages": []map[string]string{{"role": "user", "content": "wait_forever"}},
	})
	req1, _ := http.NewRequestWithContext(reqCtx, http.MethodPost, ts.URL+"/v1/chat/completions", bytes.NewReader(body1))
	req1.Header.Set("Authorization", "Bearer tok")
	req1.Header.Set("Content-Type", "application/json")
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatal(err)
	}
	sid := resp1.Header.Get("X-DeepAI-Session")
	buf := make([]byte, 128)
	_, _ = resp1.Body.Read(buf)
	cancelReq()
	_ = resp1.Body.Close()

	for time.Now().Before(time.Now().Add(time.Second)) {
		info, _, _ := m.GetSession(sid)
		if info.Status == SessionIdle {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	body2, _ := json.Marshal(map[string]any{
		"model":    "m",
		"stream":   true,
		"user":     "alice",
		"messages": []map[string]string{{"role": "user", "content": "slow_ok"}},
	})
	req2, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", bytes.NewReader(body2))
	req2.Header.Set("Authorization", "Bearer tok")
	req2.Header.Set("Content-Type", "application/json")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	rawSSE2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("follow-up request after disconnect returned %d (%s), want 200", resp2.StatusCode, string(rawSSE2))
	}
	sseStr2 := string(rawSSE2)
	if !strings.Contains(sseStr2, ": heartbeat") || !strings.Contains(sseStr2, "ok:slow_ok") {
		t.Fatalf("SSE stream missing heartbeat or reply:\n%s", sseStr2)
	}

	bodyFail, _ := json.Marshal(map[string]any{
		"model":    "m",
		"stream":   true,
		"messages": []map[string]string{{"role": "user", "content": "fail_early"}},
	})
	reqFail, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", bytes.NewReader(bodyFail))
	reqFail.Header.Set("Authorization", "Bearer tok")
	reqFail.Header.Set("Content-Type", "application/json")
	respFail, err := http.DefaultClient.Do(reqFail)
	if err != nil {
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(respFail.Body)
	var failStream strings.Builder
	for scanner.Scan() {
		failStream.WriteString(scanner.Text() + "\n")
	}
	respFail.Body.Close()
	if !strings.Contains(failStream.String(), "upstream quota exceeded") {
		t.Fatalf("streamed failure did not surface error message:\n%s", failStream.String())
	}

	var cwg sync.WaitGroup
	gotSIDs := make([]string, 8)
	for i := 0; i < 8; i++ {
		cwg.Add(1)
		go func(idx int) {
			defer cwg.Done()
			gotSIDs[idx] = srv.getOrCreateOpenAIUserSession(DefaultBotID, "concurrent_user", "m")
		}(i)
	}
	cwg.Wait()
	for i := 1; i < len(gotSIDs); i++ {
		if gotSIDs[i] == "" || gotSIDs[i] != gotSIDs[0] {
			t.Fatalf("concurrent getOrCreateOpenAIUserSession returned divergent IDs: %v", gotSIDs)
		}
	}

	for i := 0; i < 10; i++ {
		_ = srv.getOrCreateOpenAIUserSession(DefaultBotID, fmt.Sprintf("u_%d", i), "m")
	}
	srv.oaiMu.Lock()
	mapLen := len(srv.oaiSessions)
	srv.oaiMu.Unlock()
	if mapLen > maxOAISessions {
		t.Fatalf("oaiSessions grew to %d, exceeding maxOAISessions=%d", mapLen, maxOAISessions)
	}
}
