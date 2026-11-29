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
	tr, ok := c.Transport.(*safeConnectorTransport)
	if !ok || tr.direct == nil || !tr.direct.DisableKeepAlives {
		t.Fatalf("expected safeConnectorTransport with direct DisableKeepAlives=true, got %+v", c.Transport)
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

	if _, err := tr.direct.DialContext(context.Background(), "tcp", "local-answer.test:443"); err == nil {
		t.Fatal("expected non-public resolved IP to be rejected")
	}
	if dialedAddr != "" {
		t.Fatalf("dialer was invoked despite non-public resolved IP: %q", dialedAddr)
	}

	conn, err := tr.direct.DialContext(context.Background(), "tcp", "api.example.com:443")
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

func TestConnectorHTTPProxyBlocksPrivateIPsAndPinsPublicIP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var (
		proxyHits      atomic.Int32
		mu             sync.Mutex
		gotReqLine     string
		gotHostLine    string
		gotConnectLine string
	)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				proxyHits.Add(1)
				br := bufio.NewReader(c)
				reqLine, err := br.ReadString('\n')
				if err != nil {
					return
				}
				var hostLine string
				for {
					line, err := br.ReadString('\n')
					if err != nil || line == "\r\n" {
						break
					}
					if strings.HasPrefix(strings.ToLower(line), "host:") {
						hostLine = strings.TrimSpace(line)
					}
				}
				mu.Lock()
				if strings.HasPrefix(reqLine, "CONNECT ") {
					gotConnectLine = strings.TrimSpace(reqLine)
					mu.Unlock()
					_, _ = c.Write([]byte("HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
					return
				}
				gotReqLine = strings.TrimSpace(reqLine)
				gotHostLine = hostLine
				mu.Unlock()
				_, _ = c.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 10\r\nConnection: close\r\n\r\nproxied-ok"))
			}(conn)
		}
	}()

	proxyAddr := "http://" + ln.Addr().String()
	t.Setenv("HTTP_PROXY", proxyAddr)
	t.Setenv("HTTPS_PROXY", proxyAddr)
	t.Setenv("NO_PROXY", "")

	origLookup := connectorLookupIPAddr
	defer func() { connectorLookupIPAddr = origLookup }()
	connectorLookupIPAddr = func(_ context.Context, host string) ([]net.IPAddr, error) {
		switch host {
		case "meta.evil.test":
			return []net.IPAddr{{IP: net.IPv4(169, 254, 169, 254)}}, nil
		case "rfc1918.evil.test":
			return []net.IPAddr{{IP: net.IPv4(10, 1, 2, 3)}}, nil
		case "cgnat.evil.test":
			return []net.IPAddr{{IP: net.IPv4(100, 100, 100, 200)}}, nil
		case "api.example.com":
			return []net.IPAddr{{IP: net.IPv4(93, 184, 216, 34)}}, nil
		default:
			return nil, fmt.Errorf("unexpected lookup %q", host)
		}
	}

	c := newSafeConnectorHTTPClient(5*time.Second, nil, false, false)
	defer c.CloseIdleConnections()

	// Private / metadata / CGNAT destinations MUST be rejected BEFORE reaching the proxy.
	for _, blockedURL := range []string{
		"http://meta.evil.test/latest/meta-data/",
		"https://meta.evil.test/latest/meta-data/",
		"http://rfc1918.evil.test/admin",
		"http://cgnat.evil.test/metadata",
	} {
		if _, err := c.Get(blockedURL); err == nil || !strings.Contains(err.Error(), "blocked address") {
			t.Fatalf("GET %s via proxy = %v, want blocked address error", blockedURL, err)
		}
	}
	if got := proxyHits.Load(); got != 0 {
		t.Fatalf("proxy received %d request(s) for blocked private/metadata targets, want 0", got)
	}

	// Valid public HTTP host MUST pass through proxy using the pinned IP literal in
	// the request-URI (eliminating proxy-side DNS rebinding) while preserving Host.
	resp, err := c.Get("http://api.example.com/v1/items?k=1")
	if err != nil {
		t.Fatalf("GET public host via proxy failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "proxied-ok" {
		t.Fatalf("body = %q, want proxied-ok", string(body))
	}
	mu.Lock()
	reqLine, hostLine := gotReqLine, gotHostLine
	mu.Unlock()
	if reqLine != "GET http://93.184.216.34:80/v1/items?k=1 HTTP/1.1" {
		t.Fatalf("proxy received request line %q, want pinned IP request-URI", reqLine)
	}
	if hostLine != "Host: api.example.com" {
		t.Fatalf("proxy received %q, want Host: api.example.com", hostLine)
	}

	// Valid public HTTPS host MUST send CONNECT with the pinned public IP literal
	// so the proxy cannot re-resolve the hostname to a private IP.
	_, _ = c.Get("https://api.example.com/v1/secure")
	mu.Lock()
	connectLine := gotConnectLine
	mu.Unlock()
	if connectLine != "CONNECT 93.184.216.34:443 HTTP/1.1" {
		t.Fatalf("HTTPS proxy CONNECT line = %q, want CONNECT 93.184.216.34:443 HTTP/1.1", connectLine)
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
	gotErrs := make([]error, 8)
	for i := 0; i < 8; i++ {
		cwg.Add(1)
		go func(idx int) {
			defer cwg.Done()
			gotSIDs[idx], gotErrs[idx] = srv.getOrCreateOpenAIUserSession(DefaultBotID, "concurrent_user", "m")
		}(i)
	}
	cwg.Wait()
	for i := 0; i < len(gotSIDs); i++ {
		if gotErrs[i] != nil {
			t.Fatalf("concurrent getOrCreateOpenAIUserSession[%d] err: %v", i, gotErrs[i])
		}
		if gotSIDs[i] == "" || gotSIDs[i] != gotSIDs[0] {
			t.Fatalf("concurrent getOrCreateOpenAIUserSession returned divergent IDs: %v", gotSIDs)
		}
	}

	for i := 0; i < 10; i++ {
		if _, err := srv.getOrCreateOpenAIUserSession(DefaultBotID, fmt.Sprintf("u_%d", i), "m"); err != nil {
			t.Fatalf("getOrCreateOpenAIUserSession(u_%d) failed: %v", i, err)
		}
	}
	srv.oaiMu.Lock()
	mapLen := len(srv.oaiSessions)
	srv.oaiMu.Unlock()
	if mapLen > maxOAISessions {
		t.Fatalf("oaiSessions grew to %d, exceeding maxOAISessions=%d", mapLen, maxOAISessions)
	}
	if allSess, err := m.ListSessions(100); err != nil || len(allSess) > maxOAISessions {
		t.Fatalf("Manager sessions grew to %d (err=%v), want <= %d after eviction", len(allSess), err, maxOAISessions)
	}

	// Anonymous requests (no user, no X-DeepAI-Session) must also respect maxOAISessions
	// in both srv.oaiSessions and Manager/Store rather than leaking unbounded sessions.
	var anonSIDs []string
	for i := 0; i < 8; i++ {
		rawBody, _ := json.Marshal(map[string]any{
			"model":    "m",
			"messages": []map[string]string{{"role": "user", "content": fmt.Sprintf("anon_%d", i)}},
		})
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", bytes.NewReader(rawBody))
		req.Header.Set("Authorization", "Bearer tok")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("anonymous completion %d returned %d, want 200", i, resp.StatusCode)
		}
		anonSIDs = append(anonSIDs, resp.Header.Get("X-DeepAI-Session"))
	}
	srv.oaiMu.Lock()
	anonMapLen := len(srv.oaiSessions)
	srv.oaiMu.Unlock()
	if anonMapLen > maxOAISessions {
		t.Fatalf("oaiSessions after anonymous burst = %d, want <= %d", anonMapLen, maxOAISessions)
	}
	if allSess, err := m.ListSessions(100); err != nil || len(allSess) > maxOAISessions {
		t.Fatalf("Manager sessions after anonymous burst = %d (err=%v), want <= %d", len(allSess), err, maxOAISessions)
	}

	// Reusing the oldest surviving anonymous session via X-DeepAI-Session refreshes
	// its LRU position so the next new session evicts a different (untouched) session.
	oldestSurviving := anonSIDs[len(anonSIDs)-maxOAISessions]
	rawTouch, _ := json.Marshal(map[string]any{
		"model":    "m",
		"messages": []map[string]string{{"role": "user", "content": "keep_me_alive"}},
	})
	reqTouch, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", bytes.NewReader(rawTouch))
	reqTouch.Header.Set("Authorization", "Bearer tok")
	reqTouch.Header.Set("Content-Type", "application/json")
	reqTouch.Header.Set("X-DeepAI-Session", oldestSurviving)
	respTouch, err := http.DefaultClient.Do(reqTouch)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(respTouch.Body)
	respTouch.Body.Close()
	if respTouch.StatusCode != http.StatusOK {
		t.Fatalf("X-DeepAI-Session touch returned %d, want 200", respTouch.StatusCode)
	}
	if _, err := srv.createOpenAIAnonymousSession(DefaultBotID, "m"); err != nil {
		t.Fatalf("createOpenAIAnonymousSession failed: %v", err)
	}
	if _, _, err := m.GetSession(oldestSurviving); err != nil {
		t.Fatalf("touched X-DeepAI-Session %q was evicted despite recent use: %v", oldestSurviving, err)
	}
}

func TestOpenAISessionCapRejectsWhenAllSessionsBusy(t *testing.T) {
	origCap := maxOAISessions
	maxOAISessions = 2
	defer func() { maxOAISessions = origCap }()

	rt := &oaiTestRuntime{blockCh: make(chan struct{})}
	m, err := NewManager(Options{Runtime: rt, Store: NewMemoryStore(), IdleTimeout: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close(context.Background())

	srv := NewServer(ServerOptions{Manager: m, Token: "tok"})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Occupy both OpenAI session slots with active blocking turns.
	var busyWG sync.WaitGroup
	started := make(chan struct{}, 2)
	for i := 0; i < 2; i++ {
		busyWG.Add(1)
		go func(idx int) {
			defer busyWG.Done()
			body, _ := json.Marshal(map[string]any{
				"model":    "m",
				"user":     fmt.Sprintf("busy_%d", idx),
				"messages": []map[string]string{{"role": "user", "content": "wait_forever"}},
			})
			req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer tok")
			req.Header.Set("Content-Type", "application/json")
			started <- struct{}{}
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				_, _ = io.ReadAll(resp.Body)
				resp.Body.Close()
			}
		}(i)
	}
	<-started
	<-started

	// Wait until both sessions are created and actively running.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		list, _ := m.ListSessions(10)
		running := 0
		for _, info := range list {
			if info.Status == SessionRunning {
				running++
			}
		}
		if running == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// A 3rd anonymous request MUST receive 429 Too Many Requests instead of bypassing cap.
	raw3, _ := json.Marshal(map[string]any{
		"model":    "m",
		"messages": []map[string]string{{"role": "user", "content": "third"}},
	})
	req3, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", bytes.NewReader(raw3))
	req3.Header.Set("Authorization", "Bearer tok")
	req3.Header.Set("Content-Type", "application/json")
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp3.Body)
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("3rd request while all %d OpenAI sessions busy = %d, want 429", maxOAISessions, resp3.StatusCode)
	}

	// Release the blocking turns; now a new request can evict an idle session and succeed.
	close(rt.blockCh)
	busyWG.Wait()

	req4, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", bytes.NewReader(raw3))
	req4.Header.Set("Authorization", "Bearer tok")
	req4.Header.Set("Content-Type", "application/json")
	resp4, err := http.DefaultClient.Do(req4)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp4.Body)
	resp4.Body.Close()
	if resp4.StatusCode != http.StatusOK {
		t.Fatalf("request after busy turns completed = %d, want 200", resp4.StatusCode)
	}
	if allSess, err := m.ListSessions(10); err != nil || len(allSess) > maxOAISessions {
		t.Fatalf("Manager sessions = %d (err=%v), want <= %d", len(allSess), err, maxOAISessions)
	}
}
