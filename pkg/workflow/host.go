package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/millken/deepai/pkg/agent"
	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/subagent"
	"github.com/millken/deepai/pkg/tools"
)

const (
	defaultGlobMaxResults = 10_000
	globWalkSafetyCap     = 100_000
	maxFilesReadBytes     = 10 << 20 // 10 MiB hard cap for files.read

	defaultWorldTimeoutMS = 300_000
	defaultWorldTailBytes = 16 * 1024
	maxWorldTailBytes     = 256 * 1024
	worldWaitDelay        = 3 * time.Second
	worldDetachGrace      = 100 * time.Millisecond
)

var (
	worktreeRelPathRe = regexp.MustCompile(`^\.worktrees/[A-Za-z0-9][A-Za-z0-9._-]*$`)
	artifactIDRe      = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

// hostError carries a typed JS error class name and structured metadata back
// to the QuickJS VM so scripts can catch specific workflow errors.
type hostError struct {
	Type       string `json:"type"`
	Message    string `json:"message"`
	Violations string `json:"violations,omitempty"`
	FinalText  string `json:"finalText,omitempty"`
}

func (e *hostError) Error() string {
	if e.Type != "" {
		return e.Type + ": " + e.Message
	}
	return e.Message
}

type schemaDef struct {
	Name    string
	RawJSON []byte
	Schema  *agent.OutputSchema
}

type agentRoleDef struct {
	Name          string
	Type          string
	System        string
	Tools         []string
	ConfineWrites bool
	Model         string
	Effort        string
	MaxToolCalls  int
	TokenBudget   int
}

type boardDef struct {
	ID        string
	Title     string
	Key       string
	Status    string
	Columns   []any
	CardTitle string
	Detail    string
}

type workflowActor struct {
	id           string
	role         *agentRoleDef
	label        string
	cwd          string
	maxToolCalls int
	tokenBudget  int

	busy        atomic.Bool
	readTracker *tools.ReadTracker
	mu          sync.Mutex
	messages    []models.Message
}

type workflowHost struct {
	workDir         string
	realWorkDir     string
	outDir          string
	realOutDir      string
	executor        subagent.Executor
	store           *RunStore
	logs            *cappedWriter
	maxTokensBudget int64
	onSubagentEvent func(subagent.TaskEvent)

	agentSem chan struct{}
	worldSem chan struct{}
	gitMu    sync.Mutex

	namedMuLock sync.Mutex
	namedMus    map[string]chan struct{}

	// Sync state accessed from the single-goroutine QuickJS driver.
	phaseMu      sync.Mutex
	currentPhase string
	phaseStarted time.Time
	schemas      map[string]*schemaDef
	agents       map[string]*agentRoleDef
	boards       map[string]*boardDef
	boardOrder   []string
	actorsMu     sync.RWMutex
	actors       map[string]*workflowActor
	nextActorSeq atomic.Int64
	nextTaskSeq  atomic.Int64
	nextWorldSeq atomic.Int64
}

func newWorkflowHost(cfg RunnerConfig, store *RunStore, logs *cappedWriter) (*workflowHost, error) {
	absWorkDir, err := filepath.Abs(cfg.WorkDir)
	if err != nil {
		return nil, fmt.Errorf("resolve workDir: %w", err)
	}
	realWorkDir, err := filepath.EvalSymlinks(absWorkDir)
	if err != nil {
		realWorkDir = absWorkDir
	}
	absOutDir, err := filepath.Abs(store.OutDir())
	if err != nil {
		return nil, fmt.Errorf("resolve outDir: %w", err)
	}
	realOutDir, err := filepath.EvalSymlinks(absOutDir)
	if err != nil {
		realOutDir = absOutDir
	}

	maxAgent := cfg.MaxAgentConcurrency
	if maxAgent <= 0 {
		maxAgent = 4
	}
	maxWorld := cfg.MaxWorldConcurrency
	if maxWorld <= 0 {
		maxWorld = 8
	}

	return &workflowHost{
		workDir:         absWorkDir,
		realWorkDir:     realWorkDir,
		outDir:          absOutDir,
		realOutDir:      realOutDir,
		executor:        cfg.Executor,
		store:           store,
		logs:            logs,
		maxTokensBudget: cfg.MaxTokensBudget,
		onSubagentEvent: cfg.OnSubagentEvent,
		agentSem:        make(chan struct{}, maxAgent),
		worldSem:        make(chan struct{}, maxWorld),
		namedMus:        make(map[string]chan struct{}),
		schemas:         make(map[string]*schemaDef),
		agents:          make(map[string]*agentRoleDef),
		boards:          make(map[string]*boardDef),
		actors:          make(map[string]*workflowActor),
	}, nil
}

// --- Sync primitives ---

func (h *workflowHost) handlePhase(name string) {
	now := time.Now().UTC()
	h.phaseMu.Lock()
	prev := h.currentPhase
	var prevMS int64
	if prev != "" && !h.phaseStarted.IsZero() {
		prevMS = now.Sub(h.phaseStarted).Milliseconds()
	}
	h.currentPhase = name
	h.phaseStarted = now
	h.phaseMu.Unlock()

	data := map[string]any{}
	if prev != "" {
		data["prev_phase"] = prev
		data["prev_duration_ms"] = prevMS
	}
	h.store.Emit(Event{
		Timestamp: now,
		Type:      "phase",
		Phase:     name,
		Message:   name,
		Data:      data,
	})
}

func (h *workflowHost) handleLog(msg string) {
	if h.logs != nil {
		_, _ = h.logs.Write([]byte(msg + "\n"))
	}
	h.store.Emit(Event{
		Type:    "log",
		Message: msg,
	})
}

func (h *workflowHost) handleDefineSchema(name string, schemaJSON string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("defineSchema: name is required")
	}
	if _, exists := h.schemas[name]; exists {
		return fmt.Errorf("defineSchema: schema %q already defined", name)
	}
	raw := []byte(schemaJSON)
	compiled, err := agent.SchemaFromJSON(raw, agent.WithStrict(true), agent.WithMaxRetries(2))
	if err != nil {
		return fmt.Errorf("defineSchema(%q): %w", name, err)
	}
	h.schemas[name] = &schemaDef{
		Name:    name,
		RawJSON: raw,
		Schema:  compiled,
	}
	return nil
}

func decodeStrictJSON(payloadJSON string, dst any) error {
	dec := json.NewDecoder(strings.NewReader(payloadJSON))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

type defineAgentPayload struct {
	Name          string   `json:"name"`
	Type          string   `json:"type"`
	System        string   `json:"system"`
	Tools         []string `json:"tools"`
	ConfineWrites bool     `json:"confineWrites"`
	Model         string   `json:"model"`
	Effort        string   `json:"effort"`
	MaxToolCalls  int      `json:"maxToolCalls"`
	TokenBudget   int      `json:"tokenBudget"`
}

func (h *workflowHost) handleDefineAgent(payloadJSON string) error {
	var p defineAgentPayload
	if err := decodeStrictJSON(payloadJSON, &p); err != nil {
		return fmt.Errorf("defineAgent: invalid spec: %w", err)
	}
	p.Name = strings.TrimSpace(p.Name)
	if p.Name == "" {
		return fmt.Errorf("defineAgent: name is required")
	}
	if _, exists := h.agents[p.Name]; exists {
		return fmt.Errorf("defineAgent: agent %q already defined", p.Name)
	}
	agentType := strings.TrimSpace(p.Type)
	if agentType == "" {
		agentType = "general-purpose"
	}
	h.agents[p.Name] = &agentRoleDef{
		Name:          p.Name,
		Type:          agentType,
		System:        p.System,
		Tools:         append([]string(nil), p.Tools...),
		ConfineWrites: p.ConfineWrites,
		Model:         strings.TrimSpace(p.Model),
		Effort:        strings.TrimSpace(p.Effort),
		MaxToolCalls:  p.MaxToolCalls,
		TokenBudget:   p.TokenBudget,
	}
	return nil
}

type spawnPayload struct {
	Role         string `json:"role"`
	Label        string `json:"label"`
	Cwd          string `json:"cwd"`
	MaxToolCalls *int   `json:"maxToolCalls"`
	TokenBudget  *int   `json:"tokenBudget"`
}

func (h *workflowHost) handleSpawn(payloadJSON string) (string, error) {
	var p spawnPayload
	if err := decodeStrictJSON(payloadJSON, &p); err != nil {
		return "", fmt.Errorf("spawn: invalid options: %w", err)
	}
	role, ok := h.agents[p.Role]
	if !ok {
		return "", fmt.Errorf("spawn: unknown agent role %q", p.Role)
	}
	cwd := strings.TrimSpace(p.Cwd)
	if role.ConfineWrites && cwd == "" {
		return "", fmt.Errorf("spawn(%q): role %q has confineWrites=true and requires a non-empty cwd", p.Label, role.Name)
	}
	resolvedCwd := h.workDir
	if cwd != "" {
		var err error
		resolvedCwd, err = h.resolveWithinDir(h.workDir, h.realWorkDir, cwd)
		if err != nil {
			return "", fmt.Errorf("spawn(%q): invalid cwd %q: %w", p.Label, cwd, err)
		}
	}

	maxToolCalls := role.MaxToolCalls
	if p.MaxToolCalls != nil && *p.MaxToolCalls > 0 {
		maxToolCalls = *p.MaxToolCalls
	}
	tokenBudget := role.TokenBudget
	if p.TokenBudget != nil && *p.TokenBudget > 0 {
		tokenBudget = *p.TokenBudget
	}

	id := fmt.Sprintf("actor-%d", h.nextActorSeq.Add(1))
	label := strings.TrimSpace(p.Label)
	if label == "" {
		label = fmt.Sprintf("%s-%s", role.Name, id)
	}
	actor := &workflowActor{
		id:           id,
		role:         role,
		label:        label,
		cwd:          resolvedCwd,
		maxToolCalls: maxToolCalls,
		tokenBudget:  tokenBudget,
		readTracker:  tools.NewReadTracker(),
	}
	h.actorsMu.Lock()
	h.actors[id] = actor
	h.actorsMu.Unlock()
	return id, nil
}

type boardPayload struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Key       string `json:"key"`
	Status    string `json:"status"`
	Columns   []any  `json:"columns"`
	CardTitle string `json:"cardTitle"`
	Detail    string `json:"detail"`
}

func (h *workflowHost) handleDefineBoard(payloadJSON string) error {
	var p boardPayload
	if err := decodeStrictJSON(payloadJSON, &p); err != nil {
		return fmt.Errorf("artifact.board: invalid spec: %w", err)
	}
	p.ID = strings.TrimSpace(p.ID)
	if p.ID == "" {
		return fmt.Errorf("artifact.board: id is required")
	}
	if _, exists := h.boards[p.ID]; exists {
		return fmt.Errorf("artifact.board: board %q already defined", p.ID)
	}
	if strings.TrimSpace(p.Key) == "" {
		return fmt.Errorf("artifact.board(%q): key field is required", p.ID)
	}
	h.boards[p.ID] = &boardDef{
		ID:        p.ID,
		Title:     p.Title,
		Key:       p.Key,
		Status:    p.Status,
		Columns:   p.Columns,
		CardTitle: p.CardTitle,
		Detail:    p.Detail,
	}
	h.boardOrder = append(h.boardOrder, p.ID)
	h.store.Emit(Event{
		Type: "board_def",
		Data: map[string]any{
			"id":         p.ID,
			"title":      p.Title,
			"key":        p.Key,
			"status":     p.Status,
			"columns":    p.Columns,
			"card_title": p.CardTitle,
			"detail":     p.Detail,
		},
	})
	return nil
}

func (h *workflowHost) handleReport(itemJSON, boardID string) error {
	var item map[string]any
	if err := json.Unmarshal([]byte(itemJSON), &item); err != nil {
		return fmt.Errorf("report: item must be a JSON object: %w", err)
	}
	boardID = strings.TrimSpace(boardID)
	if boardID == "" {
		if len(h.boardOrder) == 1 {
			boardID = h.boardOrder[0]
		} else {
			return fmt.Errorf("report: boardId is required when %d boards are registered", len(h.boardOrder))
		}
	}
	board, ok := h.boards[boardID]
	if !ok {
		return fmt.Errorf("report: unknown board %q", boardID)
	}
	keyVal, ok := item[board.Key]
	if !ok || fmt.Sprint(keyVal) == "" {
		return fmt.Errorf("report(%q): item missing key field %q", boardID, board.Key)
	}
	h.store.Emit(Event{
		Type: "board_item",
		Data: map[string]any{
			"board_id": boardID,
			"key":      fmt.Sprint(keyVal),
			"item":     item,
		},
	})
	return nil
}

// --- Async dispatch ---

func (h *workflowHost) dispatchAsync(ctx context.Context, op, payloadJSON string) (any, error) {
	switch op {
	case "files.glob":
		return h.opFilesGlob(ctx, payloadJSON)
	case "files.read":
		return h.opFilesRead(ctx, payloadJSON)
	case "git.status":
		return h.opGitStatus(ctx, payloadJSON)
	case "git.worktreeAdd":
		return h.opGitWorktreeAdd(ctx, payloadJSON)
	case "git.worktreeRemove":
		return h.opGitWorktreeRemove(ctx, payloadJSON)
	case "world.run":
		return h.opWorldRun(ctx, payloadJSON)
	case "actor.ask":
		return h.opActorAsk(ctx, payloadJSON)
	case "artifact.markdown":
		return h.opArtifactMarkdown(ctx, payloadJSON)
	case "artifact.json":
		return h.opArtifactJSON(ctx, payloadJSON)
	default:
		return nil, fmt.Errorf("unknown workflow host operation %q", op)
	}
}

// --- (2) files.* ---

type filesGlobPayload struct {
	Pattern       string `json:"pattern"`
	Root          string `json:"root"`
	IncludeHidden bool   `json:"includeHidden"`
	MaxResults    int    `json:"maxResults"`
}

func globSkipDir(name string) bool {
	switch name {
	case ".git", "node_modules", "vendor", "__pycache__", ".zig-cache", "zig-out", "target":
		return true
	}
	return false
}

func (h *workflowHost) opFilesGlob(ctx context.Context, payloadJSON string) (any, error) {
	var p filesGlobPayload
	if err := decodeStrictJSON(payloadJSON, &p); err != nil {
		return nil, fmt.Errorf("files.glob: invalid arguments: %w", err)
	}
	pattern := strings.TrimSpace(p.Pattern)
	if pattern == "" {
		return nil, fmt.Errorf("files.glob: pattern is required")
	}
	if filepath.IsAbs(pattern) || strings.HasPrefix(pattern, "~") {
		return nil, fmt.Errorf("files.glob: pattern must be repo-relative, got %q", pattern)
	}
	maxResults := p.MaxResults
	if maxResults <= 0 {
		maxResults = defaultGlobMaxResults
	}

	walkRoot := h.workDir
	if root := strings.TrimSpace(p.Root); root != "" {
		if filepath.IsAbs(root) || strings.HasPrefix(root, "~") {
			return nil, fmt.Errorf("files.glob: root must be repo-relative, got %q", root)
		}
		var err error
		walkRoot, err = h.resolveWithinDir(h.workDir, h.realWorkDir, root)
		if err != nil {
			return nil, fmt.Errorf("files.glob: invalid root %q: %w", root, err)
		}
	}

	// Reject patterns that attempt parent traversal.
	for seg := range strings.SplitSeq(filepath.ToSlash(pattern), "/") {
		if seg == ".." {
			return nil, fmt.Errorf("files.glob: pattern %q must not contain '..'", pattern)
		}
	}

	prefix, patSegs := splitGlobLiteralPrefix(pattern)
	walkBase := walkRoot
	if prefix != "" {
		var err error
		walkBase, err = h.resolveWithinDir(h.workDir, h.realWorkDir, filepath.Join(walkRoot, filepath.FromSlash(prefix)))
		if err != nil {
			return nil, fmt.Errorf("files.glob: pattern %q escapes workDir: %w", pattern, err)
		}
	}

	if _, err := os.Stat(walkBase); errors.Is(err, fs.ErrNotExist) {
		return []string{}, nil
	}

	var matches []string
	var walkCapped bool
	err := filepath.WalkDir(walkBase, func(path string, d fs.DirEntry, werr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if werr != nil {
			return nil
		}
		if d.IsDir() {
			if path != walkBase && !p.IncludeHidden && (globSkipDir(d.Name()) || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !p.IncludeHidden && strings.HasPrefix(d.Name(), ".") {
			return nil
		}
		relFromBase, rerr := filepath.Rel(walkBase, path)
		if rerr != nil {
			return nil
		}
		pathSegs := strings.Split(filepath.ToSlash(relFromBase), "/")
		if !matchGlobSegments(patSegs, pathSegs) {
			return nil
		}
		if len(matches) >= globWalkSafetyCap {
			walkCapped = true
			return fs.SkipAll
		}
		relFromWork, rerr := filepath.Rel(h.workDir, path)
		if rerr != nil {
			return nil
		}
		posix := filepath.ToSlash(relFromWork)
		posix = strings.TrimPrefix(posix, "./")
		matches = append(matches, posix)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("files.glob: %w", err)
	}

	slices.Sort(matches)
	if walkCapped || len(matches) > maxResults {
		return nil, &hostError{
			Type:    "GlobTruncatedError",
			Message: fmt.Sprintf("files.glob(%q) matched %d files (limit %d); narrow pattern/root or raise maxResults", pattern, len(matches), maxResults),
		}
	}
	if matches == nil {
		matches = []string{}
	}
	return matches, nil
}

func splitGlobLiteralPrefix(pattern string) (string, []string) {
	slashed := strings.TrimPrefix(filepath.ToSlash(pattern), "./")
	segs := strings.Split(slashed, "/")
	splitIdx := len(segs)
	for i, seg := range segs {
		if strings.ContainsAny(seg, "*?[") {
			splitIdx = i
			break
		}
	}
	if splitIdx == 0 {
		return "", segs
	}
	return strings.Join(segs[:splitIdx], "/"), segs[splitIdx:]
}

func matchGlobSegments(patSegs, pathSegs []string) bool {
	return matchGlobSegmentsRec(patSegs, pathSegs)
}

func matchGlobSegmentsRec(pat, path []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			pat = pat[1:]
			if len(pat) == 0 {
				return true
			}
			for i := 0; i <= len(path); i++ {
				if matchGlobSegmentsRec(pat, path[i:]) {
					return true
				}
			}
			return false
		}
		if len(path) == 0 {
			return false
		}
		ok, err := filepath.Match(pat[0], path[0])
		if err != nil || !ok {
			return false
		}
		pat = pat[1:]
		path = path[1:]
	}
	return len(path) == 0
}

type filesReadPayload struct {
	Path      string `json:"path"`
	StartLine int    `json:"startLine"`
	EndLine   int    `json:"endLine"`
}

func (h *workflowHost) opFilesRead(_ context.Context, payloadJSON string) (any, error) {
	var p filesReadPayload
	if err := decodeStrictJSON(payloadJSON, &p); err != nil {
		return nil, fmt.Errorf("files.read: invalid arguments: %w", err)
	}
	target := strings.TrimSpace(p.Path)
	if target == "" {
		return nil, fmt.Errorf("files.read: path is required")
	}

	resolved, err := h.resolveWithinDir(h.workDir, h.realWorkDir, target)
	if err != nil {
		// Also permit reading from the run's outDir.
		resolved, err = h.resolveWithinDir(h.outDir, h.realOutDir, target)
		if err != nil {
			return nil, fmt.Errorf("files.read(%q): path escapes workDir and outDir", target)
		}
	}

	info, err := os.Stat(resolved)
	if err != nil {
		return nil, fmt.Errorf("files.read(%q): %w", target, err)
	}
	if info.Size() > maxFilesReadBytes {
		return nil, fmt.Errorf("files.read(%q): file size %d exceeds %d-byte limit", target, info.Size(), maxFilesReadBytes)
	}

	data, err := os.ReadFile(resolved)
	if err != nil {
		return nil, fmt.Errorf("files.read(%q): %w", target, err)
	}
	text := string(data)
	if p.StartLine > 0 || p.EndLine > 0 {
		lines := strings.Split(text, "\n")
		start := max(p.StartLine, 1)
		end := p.EndLine
		if end <= 0 || end > len(lines) {
			end = len(lines)
		}
		if start > len(lines) || start > end {
			return "", nil
		}
		text = strings.Join(lines[start-1:end], "\n")
	}
	return text, nil
}

// --- (3) git.* ---

type gitStatusPayload struct {
	Cwd string `json:"cwd"`
}

type gitStatusResult struct {
	Branch    string   `json:"branch"`
	Head      string   `json:"head"`
	Clean     bool     `json:"clean"`
	Staged    []string `json:"staged"`
	Unstaged  []string `json:"unstaged"`
	Untracked []string `json:"untracked"`
}

func (h *workflowHost) opGitStatus(ctx context.Context, payloadJSON string) (any, error) {
	var p gitStatusPayload
	if payloadJSON != "" {
		if err := decodeStrictJSON(payloadJSON, &p); err != nil {
			return nil, fmt.Errorf("git.status: invalid arguments: %w", err)
		}
	}
	cwd := h.workDir
	if strings.TrimSpace(p.Cwd) != "" {
		var err error
		cwd, err = h.resolveWithinDir(h.workDir, h.realWorkDir, p.Cwd)
		if err != nil {
			return nil, fmt.Errorf("git.status: invalid cwd %q: %w", p.Cwd, err)
		}
	}

	out, err := runGit(ctx, cwd, "status", "--porcelain=v1", "-b")
	if err != nil {
		return nil, fmt.Errorf("git.status: %w", err)
	}
	headOut, _ := runGit(ctx, cwd, "rev-parse", "HEAD")

	res := gitStatusResult{
		Head:      strings.TrimSpace(headOut),
		Staged:    []string{},
		Unstaged:  []string{},
		Untracked: []string{},
	}
	for line := range strings.SplitSeq(out, "\n") {
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "## ") {
			branchInfo := strings.TrimPrefix(line, "## ")
			if idx := strings.Index(branchInfo, "..."); idx >= 0 {
				branchInfo = branchInfo[:idx]
			}
			branchInfo = strings.TrimPrefix(branchInfo, "No commits yet on ")
			res.Branch = strings.TrimSpace(branchInfo)
			continue
		}
		if len(line) < 3 {
			continue
		}
		x, y := line[0], line[1]
		filePath := strings.TrimSpace(line[3:])
		if x == '?' && y == '?' {
			res.Untracked = append(res.Untracked, filePath)
			continue
		}
		if x != ' ' && x != '?' {
			res.Staged = append(res.Staged, filePath)
		}
		if y != ' ' && y != '?' {
			res.Unstaged = append(res.Unstaged, filePath)
		}
	}
	res.Clean = len(res.Staged) == 0 && len(res.Unstaged) == 0 && len(res.Untracked) == 0
	return res, nil
}

type gitWorktreeAddPayload struct {
	RelPath string `json:"relPath"`
	Branch  string `json:"branch"`
	Base    string `json:"base"`
	Reuse   bool   `json:"reuse"`
}

type gitWorktreeResult struct {
	Path    string `json:"path"`
	RelPath string `json:"relPath"`
	Branch  string `json:"branch"`
}

func (h *workflowHost) opGitWorktreeAdd(ctx context.Context, payloadJSON string) (any, error) {
	var p gitWorktreeAddPayload
	if err := decodeStrictJSON(payloadJSON, &p); err != nil {
		return nil, fmt.Errorf("git.worktreeAdd: invalid arguments: %w", err)
	}
	if !worktreeRelPathRe.MatchString(p.RelPath) {
		return nil, fmt.Errorf("git.worktreeAdd: relPath %q must match ^\\.worktrees/[A-Za-z0-9._-]+$", p.RelPath)
	}
	branch := strings.TrimSpace(p.Branch)
	if branch == "" || strings.HasPrefix(branch, "-") {
		return nil, fmt.Errorf("git.worktreeAdd: invalid branch %q", p.Branch)
	}
	if _, err := runGit(ctx, h.workDir, "check-ref-format", "--branch", branch); err != nil {
		return nil, fmt.Errorf("git.worktreeAdd: invalid branch name %q: %w", branch, err)
	}
	base := strings.TrimSpace(p.Base)
	if base == "" {
		base = "HEAD"
	}
	if strings.HasPrefix(base, "-") {
		return nil, fmt.Errorf("git.worktreeAdd: invalid base %q", base)
	}

	h.gitMu.Lock()
	defer h.gitMu.Unlock()

	if err := ensureWorktreesExcluded(ctx, h.workDir); err != nil {
		return nil, fmt.Errorf("git.worktreeAdd: configure .git/info/exclude: %w", err)
	}

	absPath := filepath.Join(h.workDir, filepath.FromSlash(p.RelPath))
	if p.Reuse {
		if info, err := os.Stat(absPath); err == nil && info.IsDir() {
			if curBranch, berr := runGit(ctx, absPath, "symbolic-ref", "--short", "HEAD"); berr == nil && strings.TrimSpace(curBranch) == branch {
				return gitWorktreeResult{Path: absPath, RelPath: p.RelPath, Branch: branch}, nil
			}
		}
	}

	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		return nil, fmt.Errorf("git.worktreeAdd: mkdir .worktrees: %w", err)
	}
	if _, err := runGit(ctx, h.workDir, "worktree", "add", "-b", branch, absPath, base); err != nil {
		return nil, fmt.Errorf("git.worktreeAdd: %w", err)
	}
	return gitWorktreeResult{Path: absPath, RelPath: p.RelPath, Branch: branch}, nil
}

type gitWorktreeRemovePayload struct {
	RelPath string `json:"relPath"`
	Force   bool   `json:"force"`
}

func (h *workflowHost) opGitWorktreeRemove(ctx context.Context, payloadJSON string) (any, error) {
	var p gitWorktreeRemovePayload
	if err := decodeStrictJSON(payloadJSON, &p); err != nil {
		return nil, fmt.Errorf("git.worktreeRemove: invalid arguments: %w", err)
	}
	if !worktreeRelPathRe.MatchString(p.RelPath) {
		return nil, fmt.Errorf("git.worktreeRemove: relPath %q must match ^\\.worktrees/[A-Za-z0-9._-]+$", p.RelPath)
	}

	h.gitMu.Lock()
	defer h.gitMu.Unlock()

	absPath := filepath.Join(h.workDir, filepath.FromSlash(p.RelPath))
	args := []string{"worktree", "remove"}
	if p.Force {
		args = append(args, "--force")
	}
	args = append(args, absPath)
	if _, err := runGit(ctx, h.workDir, args...); err != nil {
		return nil, fmt.Errorf("git.worktreeRemove: %w", err)
	}
	return nil, nil
}

func ensureWorktreesExcluded(ctx context.Context, workDir string) error {
	// If git already ignores .worktrees (e.g. via .gitignore or global excludes), do nothing.
	checkCmd := exec.CommandContext(ctx, "git", "-C", workDir, "check-ignore", "-q", ".worktrees")
	if err := checkCmd.Run(); err == nil {
		return nil
	}

	excludeOut, err := runGit(ctx, workDir, "rev-parse", "--git-path", "info/exclude")
	if err != nil {
		return err
	}
	excludePath := strings.TrimSpace(excludeOut)
	if !filepath.IsAbs(excludePath) {
		excludePath = filepath.Join(workDir, excludePath)
	}
	if err := os.MkdirAll(filepath.Dir(excludePath), 0o755); err != nil {
		return err
	}
	existing, err := os.ReadFile(excludePath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for line := range strings.SplitSeq(string(existing), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "/.worktrees/" || trimmed == ".worktrees/" || trimmed == ".worktrees" || trimmed == "/.worktrees" {
			return nil
		}
	}
	var b strings.Builder
	b.Write(existing)
	if len(existing) > 0 && existing[len(existing)-1] != '\n' {
		b.WriteByte('\n')
	}
	b.WriteString("/.worktrees/\n")
	return os.WriteFile(excludePath, []byte(b.String()), 0o644)
}

func runGit(ctx context.Context, cwd string, args ...string) (string, error) {
	fullArgs := append([]string{"-C", cwd}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return stdout.String(), nil
}

// --- (4) world.run ---

type worldRunPayload struct {
	Cmd       string             `json:"cmd"`
	Argv      []string           `json:"argv"`
	Cwd       string             `json:"cwd"`
	Env       map[string]*string `json:"env"`
	Mutex     string             `json:"mutex"`
	TimeoutMS int                `json:"timeoutMs"`
	Tail      int                `json:"tail"`
}

type worldRunResult struct {
	ExitCode   int    `json:"exitCode"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	TimedOut   bool   `json:"timedOut"`
	DurationMS int64  `json:"durationMs"`
}

func (h *workflowHost) acquireNamedMutex(ctx context.Context, name string) (func(), error) {
	h.namedMuLock.Lock()
	ch, ok := h.namedMus[name]
	if !ok {
		ch = make(chan struct{}, 1)
		h.namedMus[name] = ch
	}
	h.namedMuLock.Unlock()

	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (h *workflowHost) opWorldRun(ctx context.Context, payloadJSON string) (any, error) {
	var p worldRunPayload
	if err := decodeStrictJSON(payloadJSON, &p); err != nil {
		return nil, fmt.Errorf("world.run: invalid arguments: %w", err)
	}
	cmdName := strings.TrimSpace(p.Cmd)
	if cmdName == "" {
		return nil, fmt.Errorf("world.run: cmd is required")
	}

	cwd := h.workDir
	if strings.TrimSpace(p.Cwd) != "" {
		var err error
		cwd, err = h.resolveWithinDir(h.workDir, h.realWorkDir, p.Cwd)
		if err != nil {
			return nil, fmt.Errorf("world.run: invalid cwd %q: %w", p.Cwd, err)
		}
	}

	timeoutMS := p.TimeoutMS
	if timeoutMS <= 0 {
		timeoutMS = defaultWorldTimeoutMS
	}
	tailBytes := p.Tail
	if tailBytes <= 0 {
		tailBytes = defaultWorldTailBytes
	}
	if tailBytes > maxWorldTailBytes {
		tailBytes = maxWorldTailBytes
	}

	// Acquire global world concurrency semaphore.
	select {
	case h.worldSem <- struct{}{}:
		defer func() { <-h.worldSem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	// Optional named mutex for serializing heavy build/verify gates.
	if muName := strings.TrimSpace(p.Mutex); muName != "" {
		release, err := h.acquireNamedMutex(ctx, muName)
		if err != nil {
			return nil, err
		}
		defer release()
	}

	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMS)*time.Millisecond)
	defer cancel()

	start := time.Now()
	execCmd := exec.CommandContext(runCtx, cmdName, p.Argv...)
	execCmd.Dir = cwd
	execCmd.Env = mergeEnv(os.Environ(), p.Env, cwd)
	setProcessGroup(execCmd)
	execCmd.Cancel = func() error {
		forceKillProcessGroup(execCmd.Process)
		return os.ErrProcessDone
	}
	execCmd.WaitDelay = worldWaitDelay

	stdoutBuf := newTailBuffer(tailBytes)
	stderrBuf := newTailBuffer(tailBytes)
	execCmd.Stdout = stdoutBuf
	execCmd.Stderr = stderrBuf

	if err := execCmd.Start(); err != nil {
		return nil, fmt.Errorf("world.run(%q): start failed: %w", cmdName, err)
	}
	waitErr := execCmd.Wait()
	if runCtx.Err() == nil && worldRunUsesSetsid(cmdName, p.Argv) {
		time.Sleep(worldDetachGrace)
	}
	forceKillProcessGroup(execCmd.Process)
	durationMS := time.Since(start).Milliseconds()

	h.store.IncWorldCalls()

	// If the enclosing workflow context was cancelled, reject instead of resolving.
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	exitCode := -1
	if execCmd.ProcessState != nil {
		exitCode = execCmd.ProcessState.ExitCode()
	} else if waitErr != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](waitErr); ok {
			exitCode = exitErr.ExitCode()
		}
	}
	timedOut := errors.Is(runCtx.Err(), context.DeadlineExceeded)

	res := worldRunResult{
		ExitCode:   exitCode,
		Stdout:     stdoutBuf.String(tailBytes),
		Stderr:     stderrBuf.String(tailBytes),
		TimedOut:   timedOut,
		DurationMS: durationMS,
	}
	h.store.Emit(Event{
		Type: "world_run",
		Data: map[string]any{
			"seq":         h.nextWorldSeq.Add(1),
			"cmd":         cmdName,
			"argv":        p.Argv,
			"cwd":         cwd,
			"mutex":       p.Mutex,
			"exit_code":   exitCode,
			"timed_out":   timedOut,
			"duration_ms": durationMS,
		},
	})
	return res, nil
}

var setsidWordRe = regexp.MustCompile(`\bsetsid\b`)

func worldRunUsesSetsid(cmdName string, argv []string) bool {
	if filepath.Base(cmdName) == "setsid" {
		return true
	}
	for _, arg := range argv {
		if setsidWordRe.MatchString(arg) {
			return true
		}
	}
	return false
}

func mergeEnv(base []string, overrides map[string]*string, cwd string) []string {
	envMap := make(map[string]string, len(base)+len(overrides)+1)
	order := make([]string, 0, len(base)+len(overrides)+1)
	for _, entry := range base {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if _, exists := envMap[k]; !exists {
			order = append(order, k)
		}
		envMap[k] = v
	}
	if cwd != "" {
		if _, exists := envMap["PWD"]; !exists {
			order = append(order, "PWD")
		}
		envMap["PWD"] = cwd
	}
	for k, v := range overrides {
		if v == nil {
			delete(envMap, k)
			continue
		}
		if _, exists := envMap[k]; !exists {
			order = append(order, k)
		}
		envMap[k] = *v
	}
	out := make([]string, 0, len(envMap))
	for _, k := range order {
		if v, ok := envMap[k]; ok {
			out = append(out, k+"="+v)
		}
	}
	return out
}

// tailBuffer retains only the most recent max bytes written so high-output
// subprocesses cannot exhaust host memory before Wait() returns.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newTailBuffer(limit int) *tailBuffer {
	// Keep utf8.UTFMax extra bytes so tailUTF8 can advance past a split
	// leading rune without losing tail capacity.
	return &tailBuffer{max: limit + utf8.UTFMax}
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if b.max <= 0 || n == 0 {
		return n, nil
	}
	if n >= b.max {
		b.buf = append(b.buf[:0], p[n-b.max:]...)
		return n, nil
	}
	if len(b.buf)+n > b.max {
		drop := len(b.buf) + n - b.max
		copy(b.buf, b.buf[drop:])
		b.buf = b.buf[:len(b.buf)-drop]
	}
	b.buf = append(b.buf, p...)
	return n, nil
}

func (b *tailBuffer) String(limit int) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return tailUTF8(string(b.buf), limit)
}

func tailUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := len(s) - maxBytes
	for cut < len(s) && !utf8.RuneStart(s[cut]) {
		cut++
	}
	return s[cut:]
}

// --- (5) actor.ask ---

type actorAskPayload struct {
	ActorID      string   `json:"actorId"`
	Prompt       string   `json:"prompt"`
	SchemaName   string   `json:"schemaName"`
	ContextFiles []string `json:"contextFiles"`
	TimeoutMS    int      `json:"timeoutMs"`
}

// tryAcquireActorBusy synchronously claims actor.busy on the VM driver thread
// before launching the worker goroutine, so overlapping actor.ask() calls
// deterministically reject the later call with ActorBusyError regardless of
// goroutine scheduling order.
func (h *workflowHost) tryAcquireActorBusy(op, payloadJSON string) (*workflowActor, error) {
	if op != "actor.ask" {
		return nil, nil
	}
	var p struct {
		ActorID string `json:"actorId"`
	}
	if err := json.Unmarshal([]byte(payloadJSON), &p); err != nil || p.ActorID == "" {
		return nil, nil
	}
	h.actorsMu.RLock()
	actor, ok := h.actors[p.ActorID]
	h.actorsMu.RUnlock()
	if !ok {
		return nil, nil
	}
	if !actor.busy.CompareAndSwap(false, true) {
		return nil, &hostError{
			Type:    "ActorBusyError",
			Message: fmt.Sprintf("actor %q already has an in-flight ask() call; spawn separate actors for concurrent calls", actor.label),
		}
	}
	return actor, nil
}

func (h *workflowHost) opActorAsk(ctx context.Context, payloadJSON string) (any, error) {
	if h.executor == nil {
		return nil, fmt.Errorf("actor.ask: no subagent executor configured")
	}
	var p actorAskPayload
	if err := decodeStrictJSON(payloadJSON, &p); err != nil {
		return nil, fmt.Errorf("actor.ask: invalid arguments: %w", err)
	}
	h.actorsMu.RLock()
	actor, ok := h.actors[p.ActorID]
	h.actorsMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("actor.ask: unknown actor %q", p.ActorID)
	}

	var schema *schemaDef
	if p.SchemaName != "" {
		var exists bool
		schema, exists = h.schemas[p.SchemaName]
		if !exists {
			return nil, fmt.Errorf("actor.ask: unknown schema %q", p.SchemaName)
		}
	}

	// Workflow-level total token budget check before starting a new subagent call.
	effectiveTokenBudget := actor.tokenBudget
	if h.maxTokensBudget > 0 {
		remaining := h.maxTokensBudget - h.store.TotalTokens()
		if remaining <= 0 {
			return nil, &hostError{
				Type:    "TokenBudgetExceededError",
				Message: fmt.Sprintf("workflow token budget exhausted (spent %d / limit %d)", h.store.TotalTokens(), h.maxTokensBudget),
			}
		}
		effectiveTokenBudget = minPositive(actor.tokenBudget, int(remaining))
	}

	// Acquire global agent concurrency semaphore.
	select {
	case h.agentSem <- struct{}{}:
		defer func() { <-h.agentSem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	// Re-check workflow token budget after waiting on agentSem.
	if h.maxTokensBudget > 0 {
		remaining := h.maxTokensBudget - h.store.TotalTokens()
		if remaining <= 0 {
			return nil, &hostError{
				Type:    "TokenBudgetExceededError",
				Message: fmt.Sprintf("workflow token budget exhausted (spent %d / limit %d)", h.store.TotalTokens(), h.maxTokensBudget),
			}
		}
		effectiveTokenBudget = minPositive(actor.tokenBudget, int(remaining))
	}

	taskCtx := tools.WithReadTracker(ctx, actor.readTracker)
	var cancel context.CancelFunc
	var timeout time.Duration
	if p.TimeoutMS > 0 {
		timeout = time.Duration(p.TimeoutMS) * time.Millisecond
		taskCtx, cancel = context.WithTimeout(taskCtx, timeout)
		defer cancel()
	}

	actor.mu.Lock()
	prior := cloneMessages(actor.messages)
	actor.mu.Unlock()

	taskID := fmt.Sprintf("wf-%s-%d", h.store.ShortID(), h.nextTaskSeq.Add(1))
	cfg := subagent.SubagentConfig{
		AgentType:           actor.role.Type,
		SystemPrompt:        actor.role.System,
		Tools:               append([]string(nil), actor.role.Tools...),
		Model:               actor.role.Model,
		ReasoningEffort:     actor.role.Effort,
		MaxToolCalls:        actor.maxToolCalls,
		TokenBudget:         effectiveTokenBudget,
		Timeout:             timeout,
		ContextFiles:        append([]string(nil), p.ContextFiles...),
		WorkDir:             actor.cwd,
		ConfineWrites:       actor.role.ConfineWrites,
		PriorMessages:       prior,
		IgnoreProfileSchema: true,
	}
	if schema != nil {
		cfg.OutputSchemaJSON = schema.RawJSON
	}

	task := &subagent.Task{
		ID:          taskID,
		Description: actor.label,
		Prompt:      p.Prompt,
		Config:      cfg,
	}

	h.store.Emit(Event{
		Type:    "agent_start",
		Message: actor.label,
		Data: map[string]any{
			"task_id": taskID,
			"actor":   actor.label,
			"role":    actor.role.Name,
			"cwd":     actor.cwd,
			"schema":  p.SchemaName,
		},
	})

	emitFn := h.onSubagentEvent
	if emitFn == nil {
		emitFn = func(subagent.TaskEvent) {}
	}
	execRes, err := h.executor.Execute(taskCtx, task, emitFn)

	// Always account for tokens and calls, even on errors or fail-soft exits.
	h.store.AddUsage(execRes.Usage)
	h.store.IncAgentCalls()

	endData := map[string]any{
		"task_id": taskID,
		"actor":   actor.label,
		"role":    actor.role.Name,
	}
	if execRes.Usage != nil {
		endData["total_tokens"] = execRes.Usage.TotalTokens
	}
	if err != nil {
		endData["error"] = err.Error()
		h.store.Emit(Event{Type: "agent_end", Message: actor.label, Data: endData})
		return nil, err
	}
	if execRes.SchemaErr != "" {
		endData["schema_err"] = execRes.SchemaErr
		h.store.Emit(Event{Type: "agent_end", Message: actor.label, Data: endData})
		return nil, &hostError{
			Type:       "SchemaValidationError",
			Message:    execRes.SchemaErr,
			Violations: execRes.SchemaErr,
			FinalText:  execRes.RawOutput,
		}
	}

	if schema != nil {
		jsonStr := agent.ExtractJSON(execRes.Result)
		if jsonStr == "" {
			endData["schema_err"] = "no JSON object found in output"
			h.store.Emit(Event{Type: "agent_end", Message: actor.label, Data: endData})
			return nil, &hostError{
				Type:       "SchemaValidationError",
				Message:    "no JSON object found in output",
				Violations: "no JSON object found in output",
				FinalText:  execRes.Result,
			}
		}
		var parsed any
		if uerr := json.Unmarshal([]byte(jsonStr), &parsed); uerr != nil {
			endData["schema_err"] = uerr.Error()
			h.store.Emit(Event{Type: "agent_end", Message: actor.label, Data: endData})
			return nil, &hostError{
				Type:       "SchemaValidationError",
				Message:    uerr.Error(),
				Violations: uerr.Error(),
				FinalText:  execRes.Result,
			}
		}
		// Atomic commit: only on completely clean turn.
		actor.mu.Lock()
		actor.messages = cloneMessages(execRes.Messages)
		actor.mu.Unlock()
		h.store.Emit(Event{Type: "agent_end", Message: actor.label, Data: endData})
		return parsed, nil
	}

	// Plain-text turn: commit history atomically and return raw string.
	actor.mu.Lock()
	actor.messages = cloneMessages(execRes.Messages)
	actor.mu.Unlock()
	h.store.Emit(Event{Type: "agent_end", Message: actor.label, Data: endData})
	return execRes.Result, nil
}

// --- (6) artifact.markdown / artifact.json ---

type artifactMarkdownPayload struct {
	ID          string `json:"id"`
	Content     string `json:"content"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Primary     bool   `json:"primary"`
}

func (h *workflowHost) opArtifactMarkdown(_ context.Context, payloadJSON string) (any, error) {
	var p artifactMarkdownPayload
	if err := decodeStrictJSON(payloadJSON, &p); err != nil {
		return nil, fmt.Errorf("artifact.markdown: invalid arguments: %w", err)
	}
	if !artifactIDRe.MatchString(p.ID) {
		return nil, fmt.Errorf("artifact.markdown: id %q must match ^[A-Za-z0-9._-]+$", p.ID)
	}
	outPath := filepath.Join(h.outDir, p.ID+".md")
	if err := os.WriteFile(outPath, []byte(p.Content), 0o644); err != nil {
		return nil, fmt.Errorf("artifact.markdown(%q): %w", p.ID, err)
	}
	rec := ArtifactRecord{
		ID:          p.ID,
		Kind:        "markdown",
		Path:        outPath,
		Title:       p.Title,
		Description: p.Description,
		Primary:     p.Primary,
	}
	h.store.RecordArtifact(rec)
	h.store.Emit(Event{
		Type:    "artifact",
		Message: outPath,
		Data: map[string]any{
			"id":      p.ID,
			"kind":    "markdown",
			"path":    outPath,
			"title":   p.Title,
			"primary": p.Primary,
		},
	})
	return outPath, nil
}

type artifactJSONPayload struct {
	ID    string          `json:"id"`
	Value json.RawMessage `json:"value"`
}

func (h *workflowHost) opArtifactJSON(_ context.Context, payloadJSON string) (any, error) {
	var p artifactJSONPayload
	if err := decodeStrictJSON(payloadJSON, &p); err != nil {
		return nil, fmt.Errorf("artifact.json: invalid arguments: %w", err)
	}
	if !artifactIDRe.MatchString(p.ID) {
		return nil, fmt.Errorf("artifact.json: id %q must match ^[A-Za-z0-9._-]+$", p.ID)
	}
	var pretty bytes.Buffer
	if len(p.Value) == 0 {
		pretty.WriteString("null\n")
	} else if err := json.Indent(&pretty, p.Value, "", "  "); err != nil {
		return nil, fmt.Errorf("artifact.json(%q): invalid JSON value: %w", p.ID, err)
	} else {
		pretty.WriteByte('\n')
	}
	outPath := filepath.Join(h.outDir, p.ID+".json")
	if err := os.WriteFile(outPath, pretty.Bytes(), 0o644); err != nil {
		return nil, fmt.Errorf("artifact.json(%q): %w", p.ID, err)
	}
	rec := ArtifactRecord{
		ID:   p.ID,
		Kind: "json",
		Path: outPath,
	}
	h.store.RecordArtifact(rec)
	h.store.Emit(Event{
		Type:    "artifact",
		Message: outPath,
		Data: map[string]any{
			"id":   p.ID,
			"kind": "json",
			"path": outPath,
		},
	})
	return outPath, nil
}

// --- Path & slice helpers ---

func (h *workflowHost) resolveWithinDir(baseDir, realBaseDir, target string) (string, error) {
	return resolveWithinDir(baseDir, realBaseDir, target)
}

func resolveWithinDir(baseDir, realBaseDir, target string) (string, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return baseDir, nil
	}
	candidate := target
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(baseDir, candidate)
	}
	absCand, err := filepath.Abs(candidate)
	if err != nil {
		return "", err
	}
	realCand, err := filepath.EvalSymlinks(absCand)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		// Walk up to nearest existing ancestor for paths not yet created.
		realCand = absCand
		cur := absCand
		var tail []string
		for {
			if r, e := filepath.EvalSymlinks(cur); e == nil {
				for i := len(tail) - 1; i >= 0; i-- {
					r = filepath.Join(r, tail[i])
				}
				realCand = filepath.Clean(r)
				break
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			tail = append(tail, filepath.Base(cur))
			cur = parent
		}
	}
	rel, err := filepath.Rel(realBaseDir, realCand)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes root %q", target, baseDir)
	}
	return absCand, nil
}

func minPositive(a, b int) int {
	if a <= 0 {
		return b
	}
	if b <= 0 {
		return a
	}
	return min(a, b)
}

func cloneMessages(msgs []models.Message) []models.Message {
	if len(msgs) == 0 {
		return nil
	}
	return append([]models.Message(nil), msgs...)
}
