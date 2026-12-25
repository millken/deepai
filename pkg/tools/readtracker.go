package tools

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ReadTracker records which files the current session has seen via read_file
// or write_file (and the on-disk state at that moment), so edit_file can
// refuse edits to files the model never read or that changed on disk since —
// the two dominant edit_file failure modes observed in session telemetry
// (old_string retyped from memory, invented hashes).
//
// A nil tracker (or none in ctx) disables the gate entirely: standalone
// handler calls and existing tests keep the legacy behavior.
type ReadTracker struct {
	mu     sync.Mutex
	stamps map[string]readStamp
	// gitRewriteAt is the completion time of the most recent bash git
	// command that rewrites working-tree files (see NoteGitRewrite). It is
	// only ever used to explain a change the stamp mismatch already proved —
	// never to waive one.
	gitRewriteAt time.Time
}

type readStamp struct {
	mtimeNano int64
	size      int64
	// sum fingerprints the content at stamp time. When it is set, same-size is
	// decided by the fingerprint, not mtime: kernel timestamps are coarse, so
	// mtime+size alone cannot tell a same-size rewrite from an untouched file.
	// It is what lets a content-preserving rewrite (git checkout/rebase
	// rewriting an unchanged file) pass without a re-read while a real change
	// is still caught.
	sum          string
	lastVerified time.Time
}

var ErrNotReadInSession = errors.New("not read in this session")

// StaleReadError reports an on-disk state that no longer matches the stamp
// from the model's last read/write of the file.
type StaleReadError struct {
	RecordedSize    int64
	CurrentSize     int64
	RecordedModTime time.Time
	CurrentModTime  time.Time
	// LikelyGitRewrite is set when a git command that rewrites working-tree
	// files ran after this file's stamp was last verified and the content no
	// longer matches — session telemetry's R2 failures were dominated by the
	// model's own `git checkout`/`git rebase` rewriting files it had read,
	// which an mtime-only gate could only report as an opaque external
	// change.
	LikelyGitRewrite bool
}

func (e *StaleReadError) Error() string {
	return "changed on disk since last read"
}

func NewReadTracker() *ReadTracker {
	return &ReadTracker{stamps: make(map[string]readStamp)}
}

const readTrackerContextKey contextKey = "tool_read_tracker"

func WithReadTracker(ctx context.Context, tracker *ReadTracker) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if tracker == nil {
		return ctx
	}
	return context.WithValue(ctx, readTrackerContextKey, tracker)
}

func ReadTrackerFromContext(ctx context.Context) *ReadTracker {
	if ctx == nil {
		return nil
	}
	t, _ := ctx.Value(readTrackerContextKey).(*ReadTracker)
	return t
}

// absKey anchors relative paths so the same file reached as "a.go" and
// "/abs/a.go" lands on one entry. Symlinks are resolved for the same reason:
// reading via a link and editing via the real path (or vice versa) is still
// one file. EvalSymlinks alone is not enough — on a relative path it returns
// a still-relative result, so Abs runs on the resolved path.
func absKey(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return filepath.Clean(path)
}

// Record stamps the state the model just saw. The fingerprint MUST come
// from the bytes the caller itself observed (read_file/write_file/edit
// already have them in hand); computing it here from a fresh ReadFile would
// observe a different moment than info and do IO under t.mu. With sum==""
// the content-preserving pass in CheckEdit is simply skipped.
func (t *ReadTracker) Record(path string, info os.FileInfo, sum string) {
	if t == nil || info == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stamps[absKey(path)] = readStamp{
		mtimeNano:    info.ModTime().UnixNano(),
		size:         info.Size(),
		sum:          sum,
		lastVerified: time.Now(),
	}
}

// NoteGitRewrite records that a bash command running a git subcommand that
// rewrites working-tree files (checkout, rebase, merge, ...) just completed.
// It never un-blocks anything: CheckEdit only reads it to decide whether a
// detected change deserves the git-specific explanation.
func (t *ReadTracker) NoteGitRewrite() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.gitRewriteAt = time.Now()
}

// ContentSum fingerprints observed bytes. Exported so the builtin stamp
// call sites (which hold the bytes the model just saw) produce the exact
// format CheckEdit's content-preserving pass compares against.
func ContentSum(data []byte) string {
	h := fnv.New64a()
	_, _ = h.Write(data)
	return fmt.Sprintf("%x", h.Sum64())
}

// CheckEdit returns nil when editing path is allowed: the file was read (or
// written) in this session AND its on-disk state still matches that stamp.
// A file missing from disk is allowed through so the handler's own read
// produces the canonical "read failed" error instead of a gate error.
func (t *ReadTracker) CheckEdit(path string) error {
	if t == nil {
		return nil
	}
	key := absKey(path)
	t.mu.Lock()
	stamp, ok := t.stamps[key]
	gitRewriteAt := t.gitRewriteAt
	t.mu.Unlock()
	if !ok {
		return ErrNotReadInSession
	}
	info, err := os.Stat(key)
	if err != nil {
		return nil
	}
	sameSize := info.Size() == stamp.size
	if sameSize && info.ModTime().UnixNano() == stamp.mtimeNano && stamp.sum == "" {
		return nil
	}
	// Same size with a fingerprint: metadata cannot settle it. Kernel mtimes
	// are coarse (one jiffy on Linux), so a same-size rewrite can carry the
	// recorded mtime unchanged; and a content-preserving rewrite (git
	// checkout/rebase rewriting an unchanged file) moves mtime while the text
	// is still the text the model read. The fingerprint decides both. Re-stamp
	// so a git command that ran before this verification is not blamed for a
	// later change — but only if the map still holds the stamp this comparison
	// ran against; a concurrent Record is fresher and must not be clobbered.
	if sameSize && stamp.sum != "" {
		if data, rerr := os.ReadFile(key); rerr == nil && ContentSum(data) == stamp.sum {
			t.mu.Lock()
			if s, ok := t.stamps[key]; ok && s.sum == stamp.sum && s.mtimeNano == stamp.mtimeNano {
				s.mtimeNano = info.ModTime().UnixNano()
				s.size = info.Size()
				s.lastVerified = time.Now()
				t.stamps[key] = s
			}
			t.mu.Unlock()
			return nil
		}
	}
	return &StaleReadError{
		RecordedSize:     stamp.size,
		CurrentSize:      info.Size(),
		RecordedModTime:  time.Unix(0, stamp.mtimeNano),
		CurrentModTime:   info.ModTime(),
		LikelyGitRewrite: !gitRewriteAt.IsZero() && gitRewriteAt.After(stamp.lastVerified),
	}
}
