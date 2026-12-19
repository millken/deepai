package commands

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestEmitExecResult_JSON(t *testing.T) {
	var buf bytes.Buffer
	if err := emitExecResult(&buf, "json", execEnvelope{Result: "ok", SessionID: "sess-1", IsError: false}); err != nil {
		t.Fatalf("emitExecResult failed: %v", err)
	}
	var got execEnvelope
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal failed: %v (%q)", err, buf.String())
	}
	if got.Result != "ok" || got.SessionID != "sess-1" || got.IsError {
		t.Fatalf("got %+v", got)
	}
}

func TestEmitExecResult_TextError(t *testing.T) {
	var buf bytes.Buffer
	if err := emitExecResult(&buf, "text", execEnvelope{Result: "boom", IsError: true}); err == nil {
		t.Fatal("expected error for text mode IsError=true")
	}
}
