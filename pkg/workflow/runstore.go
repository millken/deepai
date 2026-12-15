package workflow

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/millken/deepai/pkg/subagent"
)

// Outcome classifies how a workflow execution terminated.
type Outcome string

const (
	OutcomeOK        Outcome = "ok"
	OutcomeError     Outcome = "error"
	OutcomeCancelled Outcome = "cancelled"
	OutcomeTimeout   Outcome = "timeout"
	OutcomeStalled   Outcome = "stalled"
	OutcomeMemory    Outcome = "memory"
)

// Event is a structured record written to runs/<id>/events.jsonl and forwarded
// to optional live observers (CLI/TUI).
type Event struct {
	Timestamp time.Time      `json:"ts"`
	Type      string         `json:"type"`
	Phase     string         `json:"phase,omitempty"`
	Message   string         `json:"message,omitempty"`
	Data      map[string]any `json:"data,omitempty"`
}

// ArtifactRecord describes a file persisted by artifact.markdown or artifact.json.
type ArtifactRecord struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"` // "markdown" | "json"
	Path        string `json:"path"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	Primary     bool   `json:"primary,omitempty"`
}

// RunSummary is persisted as runs/<id>/summary.json after all workers exit.
type RunSummary struct {
	RunID            string           `json:"run_id"`
	ShortID          string           `json:"short_id"`
	Name             string           `json:"name"`
	WorkDir          string           `json:"work_dir"`
	OutDir           string           `json:"out_dir"`
	Outcome          Outcome          `json:"outcome"`
	Error            string           `json:"error,omitempty"`
	StartedAt        time.Time        `json:"started_at"`
	FinishedAt       time.Time        `json:"finished_at"`
	DurationMS       int64            `json:"duration_ms"`
	PromptTokens     int64            `json:"prompt_tokens"`
	CompletionTokens int64            `json:"completion_tokens"`
	TotalTokens      int64            `json:"total_tokens"`
	AgentCalls       int64            `json:"agent_calls"`
	WorldCalls       int64            `json:"world_calls"`
	PrimaryArtifact  string           `json:"primary_artifact,omitempty"`
	Artifacts        []ArtifactRecord `json:"artifacts,omitempty"`
}

// RunStore manages a single workflow run's output directory, events.jsonl log,
// artifact registry, and atomic token/call accounting.
type RunStore struct {
	runID     string
	shortID   string
	name      string
	workDir   string
	outDir    string
	startedAt time.Time
	onEvent   func(Event)

	mu              sync.Mutex
	eventsFile      *os.File
	closed          bool
	artifacts       []ArtifactRecord
	primaryArtifact string

	promptTokens     atomic.Int64
	completionTokens atomic.Int64
	totalTokens      atomic.Int64
	agentCalls       atomic.Int64
	worldCalls       atomic.Int64
}

func newRunStore(runsBaseDir, name, workDir string, onEvent func(Event)) (*RunStore, error) {
	now := time.Now().UTC()
	var rb [3]byte
	_, _ = rand.Read(rb[:])
	shortID := hex.EncodeToString(rb[:])
	runID := fmt.Sprintf("%s-%s", now.Format("20060102-150405"), shortID)

	outDir := filepath.Join(runsBaseDir, runID)
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, fmt.Errorf("create workflow run directory %q: %w", outDir, err)
	}
	eventsPath := filepath.Join(outDir, "events.jsonl")
	f, err := os.OpenFile(eventsPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open workflow events log %q: %w", eventsPath, err)
	}
	return &RunStore{
		runID:      runID,
		shortID:    shortID,
		name:       name,
		workDir:    workDir,
		outDir:     outDir,
		startedAt:  now,
		onEvent:    onEvent,
		eventsFile: f,
	}, nil
}

func (s *RunStore) RunID() string        { return s.runID }
func (s *RunStore) ShortID() string      { return s.shortID }
func (s *RunStore) OutDir() string       { return s.outDir }
func (s *RunStore) StartedAt() time.Time { return s.startedAt }

// Emit appends ev to events.jsonl and notifies any live observer.
func (s *RunStore) Emit(ev Event) {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	raw, err := json.Marshal(ev)
	if err == nil {
		s.mu.Lock()
		if !s.closed && s.eventsFile != nil {
			_, _ = s.eventsFile.Write(append(raw, '\n'))
		}
		s.mu.Unlock()
	}
	if s.onEvent != nil {
		s.onEvent(ev)
	}
}

// AddUsage atomically accumulates a subagent turn's token usage.
func (s *RunStore) AddUsage(u *subagent.TokenUsage) {
	if u == nil {
		return
	}
	s.promptTokens.Add(int64(u.PromptTokens))
	s.completionTokens.Add(int64(u.CompletionTokens))
	s.totalTokens.Add(int64(u.TotalTokens))
}

func (s *RunStore) TotalTokens() int64 { return s.totalTokens.Load() }
func (s *RunStore) IncAgentCalls()     { s.agentCalls.Add(1) }
func (s *RunStore) IncWorldCalls()     { s.worldCalls.Add(1) }

func (s *RunStore) RecordArtifact(rec ArtifactRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.artifacts = append(s.artifacts, rec)
	if rec.Primary {
		s.primaryArtifact = rec.Path
	}
}

// Finish flushes and closes events.jsonl, then persists summary.json. Must be
// called only after all background workers have exited (workersWG.Wait()).
func (s *RunStore) Finish(outcome Outcome, errMsg string) (RunSummary, error) {
	finishedAt := time.Now().UTC()

	s.mu.Lock()
	artifacts := append([]ArtifactRecord(nil), s.artifacts...)
	primary := s.primaryArtifact
	s.mu.Unlock()

	summary := RunSummary{
		RunID:            s.runID,
		ShortID:          s.shortID,
		Name:             s.name,
		WorkDir:          s.workDir,
		OutDir:           s.outDir,
		Outcome:          outcome,
		Error:            errMsg,
		StartedAt:        s.startedAt,
		FinishedAt:       finishedAt,
		DurationMS:       finishedAt.Sub(s.startedAt).Milliseconds(),
		PromptTokens:     s.promptTokens.Load(),
		CompletionTokens: s.completionTokens.Load(),
		TotalTokens:      s.totalTokens.Load(),
		AgentCalls:       s.agentCalls.Load(),
		WorldCalls:       s.worldCalls.Load(),
		PrimaryArtifact:  primary,
		Artifacts:        artifacts,
	}

	s.Emit(Event{
		Timestamp: finishedAt,
		Type:      "finish",
		Message:   errMsg,
		Data: map[string]any{
			"outcome":      string(outcome),
			"duration_ms":  summary.DurationMS,
			"total_tokens": summary.TotalTokens,
			"agent_calls":  summary.AgentCalls,
			"world_calls":  summary.WorldCalls,
		},
	})

	s.mu.Lock()
	if !s.closed && s.eventsFile != nil {
		_ = s.eventsFile.Sync()
		_ = s.eventsFile.Close()
		s.eventsFile = nil
		s.closed = true
	}
	s.mu.Unlock()

	raw, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		return summary, fmt.Errorf("marshal workflow summary: %w", err)
	}
	summaryPath := filepath.Join(s.outDir, "summary.json")
	if err := os.WriteFile(summaryPath, append(raw, '\n'), 0o644); err != nil {
		return summary, fmt.Errorf("write workflow summary %q: %w", summaryPath, err)
	}
	return summary, nil
}
