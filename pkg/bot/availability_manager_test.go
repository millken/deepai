package bot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/millken/deepai/pkg/hook"
	"github.com/millken/deepai/pkg/llm"
	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/schedule"
	"github.com/millken/deepai/pkg/tools"
)

type lockingMemoryStore struct {
	*MemoryStore
	mu    sync.Mutex
	locks map[string]models.LockOwner
}

func newLockingMemoryStore() *lockingMemoryStore {
	return &lockingMemoryStore{
		MemoryStore: NewMemoryStore(),
		locks:       map[string]models.LockOwner{},
	}
}

func (s *lockingMemoryStore) AcquireSessionLock(id string, owner models.LockOwner, force bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, busy := s.locks[id]; busy && !force && cur != owner {
		return &models.ErrSessionLocked{SessionID: id, Owner: cur}
	}
	s.locks[id] = owner
	return nil
}

func (s *lockingMemoryStore) RefreshSessionLock(id string, owner models.LockOwner) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.locks[id] = owner
	return nil
}

func (s *lockingMemoryStore) ReleaseSessionLock(id string, owner models.LockOwner) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.locks, id)
	return nil
}

func (s *lockingMemoryStore) isLocked(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.locks[id]
	return ok
}

type panicSwitchRuntime struct{}

func (panicSwitchRuntime) Info() Info {
	return Info{DefaultModel: "m", Models: []ModelInfo{{Name: "m"}}}
}
func (panicSwitchRuntime) DefaultModel() string   { return "m" }
func (panicSwitchRuntime) HasModel(a string) bool { return a == "m" }
func (panicSwitchRuntime) NewConversation(string) (Conversation, error) {
	return panicSwitchConv{}, nil
}

type panicSwitchConv struct{}

func (panicSwitchConv) Close() error { return nil }
func (panicSwitchConv) RunTurn(_ context.Context, in TurnInput) (*TurnOutput, error) {
	last := in.Messages[len(in.Messages)-1].Content
	if last == "trigger_panic" {
		panic("unexpected nil value in conversation")
	}
	reply := "recovered:" + last
	in.Emit(Event{Type: EventTextDelta, Text: reply})
	msgs := append(append([]models.Message(nil), in.Messages...), models.Message{
		ID: in.SessionID + "_ai_" + in.TurnID, SessionID: in.SessionID, Role: models.RoleAI, Content: reply,
	})
	return &TurnOutput{Messages: msgs, FinalOutput: reply, LLMTurns: 1}, nil
}

func TestTurnPanicRecoveryIsolatesSessionAndReleasesLock(t *testing.T) {
	ctx := context.Background()
	store := newLockingMemoryStore()
	m, err := NewManager(Options{Runtime: panicSwitchRuntime{}, Store: store, IdleTimeout: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close(ctx)

	sess, err := m.CreateSession(CreateSessionRequest{Title: "panic-test"})
	if err != nil {
		t.Fatal(err)
	}

	turn1, err := m.Send(sess.ID, SendRequest{Content: "trigger_panic"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-turn1.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("panicking turn hung instead of closing Done()")
	}
	sum1 := turn1.Summary()
	if sum1 == nil || sum1.Status != TurnFailed || !strings.Contains(sum1.Error, "turn panic") {
		t.Fatalf("turn1 summary = %+v, want TurnFailed with turn panic", sum1)
	}
	if store.isLocked(sess.ID) {
		t.Fatal("session lock remained held after panicking turn")
	}

	turn2, err := m.Send(sess.ID, SendRequest{Content: "alive"})
	if err != nil {
		t.Fatalf("subsequent Send after panic failed: %v", err)
	}
	<-turn2.Done()
	if sum2 := turn2.Summary(); sum2 == nil || sum2.Status != TurnCompleted || sum2.FinalOutput != "recovered:alive" {
		t.Fatalf("turn2 summary = %+v, want completed 'recovered:alive'", sum2)
	}

	t.Setenv("HOME", t.TempDir())
	reg := tools.NewRegistry()
	_ = reg.Register(models.Tool{
		Name: "stubborn",
		Handler: func(context.Context, models.ToolCall) (models.ToolResult, error) {
			panic("tool handler fault")
		},
	})
	modelReg := llm.NewSingleModelRegistry("test", "m", "")
	modelReg.InjectProvider("test", "", "", &toolCallProvider{})
	art, err := NewAgentRuntime(AgentRuntimeConfig{
		Models:         modelReg,
		Tools:          reg,
		SandboxBaseDir: t.TempDir(),
		WorkDir:        t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	store2 := newLockingMemoryStore()
	m2, err := NewManager(Options{Runtime: art, Store: store2, IdleTimeout: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer m2.Close(ctx)

	s2, err := m2.CreateSession(CreateSessionRequest{})
	if err != nil {
		t.Fatal(err)
	}
	// Pre-create the conversation so we can observe its SessionCarry pointer
	// before and after the tool panic.
	m2.mu.Lock()
	rawS2 := m2.sessions[s2.ID]
	m2.mu.Unlock()
	convInit, err := art.NewConversation(s2.ID)
	if err != nil {
		t.Fatal(err)
	}
	rawS2.mu.Lock()
	rawS2.conv = convInit
	rawS2.mu.Unlock()
	agentConv := convInit.(*agentConversation)
	agentConv.mu.Lock()
	carryBefore := agentConv.carry
	agentConv.mu.Unlock()

	tPanic, err := m2.Send(s2.ID, SendRequest{Content: "run tool"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-tPanic.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("AgentRuntime panicking tool hung RunTurn")
	}
	if sum := tPanic.Summary(); sum == nil || sum.Status != TurnFailed || !strings.Contains(sum.Error, "panic") {
		t.Fatalf("AgentRuntime panic summary = %+v, want TurnFailed mentioning panic", sum)
	}
	if store2.isLocked(s2.ID) {
		t.Fatal("session lock remained held after AgentRuntime tool panic")
	}
	agentConv.mu.Lock()
	carryAfter := agentConv.carry
	agentConv.mu.Unlock()
	if carryAfter == carryBefore {
		t.Fatal("AgentRuntime panic did not detach/replace SessionCarry")
	}

	// Second turn on the exact same AgentRuntime session must succeed cleanly
	// using the fresh SessionCarry without hanging or racing.
	tSecond, err := m2.Send(s2.ID, SendRequest{Content: "second turn after tool panic"})
	if err != nil {
		t.Fatalf("second Send on AgentRuntime session after tool panic failed: %v", err)
	}
	select {
	case <-tSecond.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("second turn after AgentRuntime tool panic hung")
	}
	if sum2 := tSecond.Summary(); sum2 == nil || sum2.Status != TurnCompleted || sum2.FinalOutput != "done" {
		t.Fatalf("second AgentRuntime turn summary = %+v, want TurnCompleted 'done'", sum2)
	}
	if store2.isLocked(s2.ID) {
		t.Fatal("session lock remained held after second AgentRuntime turn")
	}
}

type panickingTurnHooks struct{}

func (panickingTurnHooks) TurnStarted(string)                    {}
func (panickingTurnHooks) QuestionAsked(Question)                {}
func (panickingTurnHooks) QuestionSettled(string, string, bool)  {}
func (panickingTurnHooks) TurnEnded()                            { panic("TurnEnded hook fault") }

type panickingEndHook struct {
	fired atomic.Int32
}

func (h *panickingEndHook) Fire(_ context.Context, ev hook.Event) {
	if ev.Kind == hook.EventTurnEnd {
		h.fired.Add(1)
		panic("external turn_end hook fault")
	}
}

func TestRunTurnPostHookPanicReleasesLockAndClosesDone(t *testing.T) {
	ctx := context.Background()
	store := newLockingMemoryStore()
	endHook := &panickingEndHook{}
	m, err := NewManager(Options{
		Runtime:     panicSwitchRuntime{},
		Store:       store,
		Hook:        endHook,
		IdleTimeout: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close(ctx)

	sess, err := m.CreateSession(CreateSessionRequest{Title: "post-panic"})
	if err != nil {
		t.Fatal(err)
	}

	sub, _, _, err := m.SubscribeForBot(DefaultBotID, sess.ID, -1)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	// 1. Panic inside t.hooks.TurnEnded() after conv.RunTurn returns.
	res1, err := m.SubmitForBot(DefaultBotID, sess.ID, SendRequest{Content: "hello"}, SendOptions{
		Hooks: panickingTurnHooks{},
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-res1.Turn.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("turn hung when TurnEnded hook panicked")
	}
	if sum := res1.Turn.Summary(); sum == nil || sum.Status != TurnFailed || !strings.Contains(sum.Error, "turn panic") {
		t.Fatalf("summary after TurnEnded panic = %+v, want TurnFailed with turn panic", sum)
	}
	if store.isLocked(sess.ID) {
		t.Fatal("session lock remained held after TurnEnded panic")
	}

	sawEnd := false
	deadline := time.After(2 * time.Second)
	for !sawEnd {
		select {
		case evt := <-sub.C:
			if evt.Type == EventTurnEnd && evt.TurnID == res1.Turn.ID {
				sawEnd = true
			}
		case <-deadline:
			t.Fatal("did not receive EventTurnEnd after TurnEnded panic")
		}
	}

	// 2. Subsequent normal turn whose external opts.Hook.Fire panics after close(t.done)
	// must still complete cleanly, release the lock, and allow follow-up turns.
	turn2, err := m.Send(sess.ID, SendRequest{Content: "after-hook-panic"})
	if err != nil {
		t.Fatalf("subsequent Send failed: %v", err)
	}
	select {
	case <-turn2.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("turn2 hung")
	}
	if sum2 := turn2.Summary(); sum2 == nil || sum2.Status != TurnCompleted || sum2.FinalOutput != "recovered:after-hook-panic" {
		t.Fatalf("turn2 summary = %+v, want completed 'recovered:after-hook-panic'", sum2)
	}
	// Wait briefly for post-Done Hook.Fire recovery to finish.
	for time.Now().Before(time.Now().Add(time.Second)) {
		if endHook.fired.Load() > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if endHook.fired.Load() == 0 {
		t.Fatal("expected panicking external turn_end hook to be invoked")
	}
	if store.isLocked(sess.ID) {
		t.Fatal("session lock remained held after panicking Hook.Fire")
	}
}

func TestEvictIdleRaceWithAttachmentsSendAndSubscribe(t *testing.T) {
	ctx := context.Background()
	m, err := NewManager(Options{
		Runtime:       panicSwitchRuntime{},
		Store:         NewMemoryStore(),
		UploadBaseDir: t.TempDir(),
		IdleTimeout:   -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close(ctx)

	sKeep, err := m.CreateSession(CreateSessionRequest{Title: "keep-alive"})
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	rawSess := m.sessions[sKeep.ID]
	m.mu.Unlock()
	rawSess.mu.Lock()
	rawSess.lastUsed = time.Now().UTC().Add(-2 * time.Hour)
	rawSess.mu.Unlock()

	if _, _, err := m.GetSession(sKeep.ID); err != nil {
		t.Fatal(err)
	}
	m.evictIdle(time.Now().UTC().Add(-1 * time.Minute))
	m.mu.Lock()
	stillLoaded := m.sessions[sKeep.ID] == rawSess
	m.mu.Unlock()
	if !stillLoaded {
		t.Fatal("loadAny cache hit did not refresh s.lastUsed; active session was prematurely evicted")
	}

	stopEvict := make(chan struct{})
	var evictWG sync.WaitGroup
	evictWG.Add(1)
	go func() {
		defer evictWG.Done()
		for {
			select {
			case <-stopEvict:
				return
			default:
				m.evictIdle(time.Now().UTC().Add(time.Hour))
				time.Sleep(200 * time.Microsecond)
			}
		}
	}()

	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	for worker := 0; worker < 6; worker++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			sess, err := m.CreateSession(CreateSessionRequest{Title: fmt.Sprintf("w-%d", w)})
			if err != nil {
				errCh <- err
				return
			}
			for iter := 0; iter < 15; iter++ {
				att, err := m.UploadAttachmentForBot(DefaultBotID, sess.ID, "note.txt", strings.NewReader("hello"))
				if err != nil {
					errCh <- fmt.Errorf("upload iter %d: %w", iter, err)
					return
				}
				sub, _, _, err := m.SubscribeForBot(DefaultBotID, sess.ID, -1)
				if err != nil {
					errCh <- fmt.Errorf("subscribe iter %d: %w", iter, err)
					return
				}
				res, err := m.SubmitForBot(DefaultBotID, sess.ID, SendRequest{
					Content:       "check file",
					AttachmentIDs: []string{att.ID},
				}, SendOptions{})
				if err != nil {
					sub.Close()
					if errors.Is(err, ErrAttachmentNotFound) {
						continue
					}
					errCh <- fmt.Errorf("submit iter %d: %w", iter, err)
					return
				}
				sawEnd := false
				timer := time.NewTimer(2 * time.Second)
				for !sawEnd {
					select {
					case e, ok := <-sub.C:
						if !ok {
							<-res.Turn.Done()
							sawEnd = true
						} else if e.Type == EventTurnEnd && e.TurnID == res.Turn.ID {
							sawEnd = true
						}
					case <-timer.C:
						sub.Close()
						errCh <- fmt.Errorf("worker %d iter %d timed out waiting for turn_end", w, iter)
						return
					}
				}
				timer.Stop()
				sub.Close()
				<-res.Turn.Done()
			}
		}(worker)
	}
	wg.Wait()
	close(stopEvict)
	evictWG.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

type controllableScheduleRuntime struct {
	mu    sync.Mutex
	gates map[string]chan struct{}
}

func newControllableScheduleRuntime() *controllableScheduleRuntime {
	return &controllableScheduleRuntime{gates: map[string]chan struct{}{}}
}

func (r *controllableScheduleRuntime) Info() Info {
	return Info{DefaultModel: "m", Models: []ModelInfo{{Name: "m"}}}
}
func (r *controllableScheduleRuntime) DefaultModel() string   { return "m" }
func (r *controllableScheduleRuntime) HasModel(a string) bool { return a == "m" }
func (r *controllableScheduleRuntime) NewConversation(string) (Conversation, error) {
	return &controllableScheduleConv{rt: r}, nil
}

type controllableScheduleConv struct{ rt *controllableScheduleRuntime }

func (c *controllableScheduleConv) Close() error { return nil }
func (c *controllableScheduleConv) RunTurn(ctx context.Context, in TurnInput) (*TurnOutput, error) {
	last := in.Messages[len(in.Messages)-1].Content
	c.rt.mu.Lock()
	var gate chan struct{}
	for k, ch := range c.rt.gates {
		if strings.Contains(last, k) {
			gate = ch
			break
		}
	}
	c.rt.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return &TurnOutput{Messages: in.Messages}, ctx.Err()
		}
	}
	msgs := append(append([]models.Message(nil), in.Messages...), models.Message{
		ID: in.SessionID + "_ai_" + in.TurnID, SessionID: in.SessionID, Role: models.RoleAI, Content: "done:" + in.TurnID,
	})
	return &TurnOutput{Messages: msgs, FinalOutput: "done:" + in.TurnID, LLMTurns: 1}, nil
}

type slowRunEndHook struct {
	delay    time.Duration
	notified atomic.Int32
}

func (h *slowRunEndHook) Fire(_ context.Context, ev hook.Event) {
	if ev.Kind == hook.EventScheduleRunEnd {
		time.Sleep(h.delay)
		h.notified.Add(1)
	}
}

func TestScheduleCancelVerifiesTurnIDAndWaitDrainsNotifyRunEnd(t *testing.T) {
	ctx := context.Background()
	rt := newControllableScheduleRuntime()
	userGate := make(chan struct{})
	rt.gates["USER_TURN_2"] = userGate

	slowHook := &slowRunEndHook{delay: 120 * time.Millisecond}
	m, err := NewManager(Options{
		Runtime:     rt,
		Store:       NewMemoryStore(),
		Hook:        slowHook,
		IdleTimeout: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close(ctx)

	cfg := schedule.DefaultConfig()
	cfg.Timezone = "UTC"
	svc, err := schedule.NewService(schedule.NewMemoryStore(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	disp := AttachSchedule(m, svc)

	originSess, err := m.CreateSession(CreateSessionRequest{Title: "shared-origin"})
	if err != nil {
		t.Fatal(err)
	}
	sch, err := svc.Create(ctx, schedule.CreateInput{
		Name:      "origin-job",
		Prompt:    "SCHED_TURN_1",
		Trigger:   schedule.Trigger{Type: schedule.TriggerInterval, Every: "1h"},
		CreatedBy: schedule.CreatedBy{Kind: "user", SessionID: originSess.ID},
		Options:   schedule.Options{SessionMode: schedule.SessionOrigin, Notify: schedule.NotifyAlways},
	})
	if err != nil {
		t.Fatal(err)
	}

	run1, err := svc.RunNow(ctx, sch.ID, "req_1")
	if err != nil {
		t.Fatal(err)
	}
	for time.Now().Before(time.Now().Add(3 * time.Second)) {
		r, _ := svc.GetRun(ctx, run1.ID)
		if r.Status == schedule.RunCompleted {
			run1 = r
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if run1.Status != schedule.RunCompleted || run1.TurnID == "" {
		t.Fatalf("scheduled run1 = %+v, want completed with TurnID", run1)
	}

	userRes, err := m.SubmitForBot(DefaultBotID, originSess.ID, SendRequest{Content: "USER_TURN_2"}, SendOptions{})
	if err != nil {
		t.Fatal(err)
	}
	qRes, err := m.SubmitForBot(DefaultBotID, originSess.ID, SendRequest{Content: "QUEUED_USER_3", Mode: SendModeQueue}, SendOptions{})
	if err != nil || !qRes.Queued {
		t.Fatalf("queue follow-up = (%+v, %v)", qRes, err)
	}

	if err := disp.Cancel(run1, schedule.CancelReplaced); err != nil {
		t.Fatalf("stale disp.Cancel returned error: %v", err)
	}
	staleHooks := newScheduleQuestionHooks(disp, svc, sch, run1, originSess.ID)
	staleHooks.TurnStarted(run1.TurnID)
	staleHooks.pending["q_stale"] = &answerWaiter{}
	staleHooks.onTimeout = schedule.OnAnswerTimeoutFail
	staleHooks.onAnswerTimeout("q_stale")

	close(userGate)
	<-userRes.Turn.Done()
	if sum := userRes.Turn.Summary(); sum == nil || sum.Status != TurnCompleted {
		t.Fatalf("innocent user turn T2 was cancelled by stale schedule callback: %+v", sum)
	}

	for time.Now().Before(time.Now().Add(2 * time.Second)) {
		info, msgs, _ := m.GetSession(originSess.ID)
		if info.Status == SessionIdle && len(info.Queue) == 0 && len(msgs) >= 6 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, msgs, _ := m.GetSession(originSess.ID)
	if len(msgs) < 6 {
		t.Fatalf("queued message Q1 was lost; transcript len=%d", len(msgs))
	}

	beforeNotified := slowHook.notified.Load()
	run2, err := svc.RunNow(ctx, sch.ID, "req_2")
	if err != nil {
		t.Fatal(err)
	}
	for time.Now().Before(time.Now().Add(2 * time.Second)) {
		r, _ := svc.GetRun(ctx, run2.ID)
		if r.Status.Terminal() {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := disp.Wait(wctx); err != nil {
		t.Fatalf("disp.Wait failed: %v", err)
	}
	if got := slowHook.notified.Load(); got <= beforeNotified {
		t.Fatalf("disp.Wait returned before async notifyRunEnd completed (notified=%d, before=%d)", got, beforeNotified)
	}
}
