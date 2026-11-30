package schedule

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"
)

// TestTruncateBytesPreservesValidUTF8 verifies Issue #9 (part 1):
// byte-bounded truncation never splits multi-byte CJK or 4-byte Emoji runes
// in FinishRun, chain {{prev.output}}, or webhook payload rendering.
func TestTruncateBytesPreservesValidUTF8(t *testing.T) {
	sample := "ASCII-前缀-任务巡检正常-🚀🔥✅-中文结尾"
	for limit := 0; limit <= len(sample)+4; limit++ {
		got := truncateBytes(sample, limit)
		if len(got) > limit {
			t.Fatalf("truncateBytes(%d) len=%d > limit", limit, len(got))
		}
		if !utf8.ValidString(got) {
			t.Fatalf("truncateBytes(%d) produced invalid UTF-8: %x", limit, []byte(got))
		}
	}

	ctx := context.Background()
	svc, err := NewService(NewMemoryStore(), DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}

	var capturedChainPrompt string
	svc.SetDispatcher(utf8TestDispatcher{
		fire: func(_ context.Context, _ Schedule, run Run) (string, string, error) {
			if run.Trigger == FireChain {
				capturedChainPrompt = run.PromptOverride
			}
			return "sess_1", "turn_1", nil
		},
	})

	up, err := svc.Create(ctx, CreateInput{
		Name:    "upstream",
		Prompt:  "collect",
		Trigger: Trigger{Type: TriggerInterval, Every: "1h"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.Create(ctx, CreateInput{
		Name:   "downstream",
		Prompt: "上游输出：{{prev.output}}",
		Trigger: Trigger{
			Type:            TriggerChain,
			AfterScheduleID: up.ID,
			OnStatus:        ChainOnCompleted,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	run, err := svc.RunNow(ctx, up.ID, "req_utf8")
	if err != nil {
		t.Fatal(err)
	}

	// 1 byte ASCII padding + repeated 3-byte Chinese rune ("中") guarantees
	// both 8192 and 16384 byte boundaries fall inside a 3-byte UTF-8 rune.
	bigCJK := "A" + strings.Repeat("中", 6000)
	finished, err := svc.FinishRun(ctx, run.ID, Outcome{
		Status: RunCompleted,
		Output: bigCJK,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !utf8.ValidString(finished.Output) {
		t.Fatalf("FinishRun persisted invalid UTF-8 output (len=%d)", len(finished.Output))
	}
	if capturedChainPrompt == "" || !utf8.ValidString(capturedChainPrompt) {
		t.Fatalf("downstream chain prompt invalid or empty UTF-8 (len=%d)", len(capturedChainPrompt))
	}

	// Also verify webhook payload truncation preserves valid UTF-8.
	whSch, err := svc.Create(ctx, CreateInput{
		Name:    "wh-utf8",
		Prompt:  "事件详情：{{.Payload.msg}}",
		Trigger: Trigger{Type: TriggerWebhook, SignatureScheme: WebhookSigBearer, SignatureHeader: "Authorization"},
	})
	if err != nil {
		t.Fatal(err)
	}
	whBody := []byte(`{"msg":"` + "B" + strings.Repeat("🚀", 9000) + `"}`)
	whRes, err := svc.TriggerWebhook(ctx, whSch.ID, WebhookRequest{
		Headers: http.Header{"Authorization": {"Bearer " + whSch.WebhookSecret}},
		Body:    whBody,
	})
	if err != nil || whRes.Run == nil {
		t.Fatalf("TriggerWebhook = (%+v, %v)", whRes, err)
	}
	if !utf8.ValidString(whRes.Run.PromptOverride) {
		t.Fatalf("webhook PromptOverride produced invalid UTF-8 (len=%d)", len(whRes.Run.PromptOverride))
	}
}

type utf8TestDispatcher struct {
	fire func(context.Context, Schedule, Run) (string, string, error)
}

func (d utf8TestDispatcher) Fire(ctx context.Context, sch Schedule, run Run) (string, string, error) {
	return d.fire(ctx, sch, run)
}
func (d utf8TestDispatcher) Cancel(Run, CancelReason) error { return nil }
