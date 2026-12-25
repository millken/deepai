package builtin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ripgrep is an optional accelerator for grep's directory search. When it is
// installed the search is delegated to it; when it is not, or when anything
// about the delegation looks wrong, the Go walk in searchDir runs instead.
// The model must not be able to tell which one answered: same arguments, same
// result shape. Ordering within one call is deterministic (path, then line);
// it is deliberately not the Go walk's order, see (*ripgrepParser).finish.

const (
	// ripgrepProbeTimeout bounds `rg --version`. A binary that cannot answer
	// this in time is not one we want to hand a search to.
	ripgrepProbeTimeout = 2 * time.Second
	// ripgrepSearchTimeout bounds one search. The Go walk has no timeout of
	// its own; this only stops a hung rg from hanging the tool.
	ripgrepSearchTimeout = 60 * time.Second
	// ripgrepMaxOutputBytes caps the JSON stream read from rg. One match event
	// is roughly 200 bytes, so this is far above what any bounded result set
	// needs; exceeding it means something is wrong and the search falls back.
	ripgrepMaxOutputBytes = 16 << 20
	// ripgrepOverfetch is how many extra matches rg is asked for beyond
	// max_results. Results are sorted before truncation, and files_only counts
	// per file, so stopping rg exactly at max_results would make both depend
	// on rg's arrival order instead of on path order.
	ripgrepOverfetch = 200
	// ripgrepPipeDelay bounds how long Wait keeps the stdout pipe open after
	// rg is gone. A real rg never forks, but a wrapper that does (a shell
	// script, a --pre hook) leaves a grandchild holding the write end, and
	// without this bound the read side would block until that grandchild
	// exits — long after the context was cancelled.
	ripgrepPipeDelay = 300 * time.Millisecond
)

// DEEPAI_RG_PATH overrides ripgrep discovery. An override that fails the
// probe disables ripgrep for the process; it never falls through to PATH.
const ripgrepPathEnv = "DEEPAI_RG_PATH"

var ripgrepOnce sync.Once

// ripgrepPath is the absolute path of a probed rg, or "" when ripgrep is
// unavailable. Decided once per process; a failed probe is final, so a
// missing rg costs one LookPath per process rather than one per call.
var ripgrepPath string

// rgAvailable reports whether a working rg is installed, probing on first use.
func rgAvailable() bool {
	ripgrepOnce.Do(func() { ripgrepPath = probeRipgrep() })
	return ripgrepPath != ""
}

// resetRipgrepProbe clears the cached probe so the next rgAvailable call runs
// discovery again. For tests that need to choose a backend.
func resetRipgrepProbe() {
	ripgrepOnce = sync.Once{}
	ripgrepPath = ""
}

func probeRipgrep() string {
	path := os.Getenv(ripgrepPathEnv)
	if path != "" {
		if !filepath.IsAbs(path) {
			return ""
		}
	} else {
		var err error
		path, err = exec.LookPath("rg")
		if err != nil {
			return ""
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), ripgrepProbeTimeout)
	defer cancel()
	// --no-config even here: RIPGREP_CONFIG_PATH may name a file with --pre,
	// and every invocation must be free of that.
	//
	// Stdout is a bounded buffer rather than StdoutPipe: os/exec closes a
	// StdoutPipe's read end the moment Wait sees the process exit, so a reader
	// that is even one scheduling step behind gets "file already closed"
	// (measured: 20/20 with a 15ms-late reader). With a Writer, os/exec owns the
	// copy, the buffer is complete when Run returns, and WaitDelay still bounds
	// a wrapper that forks and leaves a grandchild holding the write end
	// (measured: returns at timeout + delay instead of the grandchild's
	// lifetime). A failed probe is final for the process, so a spurious miss
	// here would disable rg for good.
	cmd := exec.CommandContext(ctx, path, "--version", "--no-config")
	cmd.WaitDelay = ripgrepPipeDelay
	var out cappedBuffer
	cmd.Stdout = &out
	// A rg that cannot print its version cleanly is not one to hand a search
	// to; the exit status is what separates that from a genuine rg.
	if err := cmd.Run(); err != nil || ctx.Err() != nil {
		return ""
	}
	if !bytes.HasPrefix(out.bytes(), []byte("ripgrep ")) {
		return ""
	}
	return path
}

// cappedBuffer keeps the first bytes written to it and reports every write as
// fully consumed, so the child never blocks on a short write.
type cappedBuffer struct {
	buf [256]byte
	n   int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.n += copy(c.buf[c.n:], p)
	return len(p), nil
}

func (c *cappedBuffer) bytes() []byte { return c.buf[:c.n] }

// ripgrepEvent is the subset of rg --json that grep consumes. A line that is
// not valid UTF-8 arrives as lines.bytes (base64) instead of lines.text; the
// two never appear together.
type ripgrepEvent struct {
	Type string `json:"type"`
	Data struct {
		Path struct {
			Text string `json:"text"`
		} `json:"path"`
		LineNumber int `json:"line_number"`
		Lines      struct {
			Text  string `json:"text"`
			Bytes string `json:"bytes"`
		} `json:"lines"`
	} `json:"data"`
}

// ripgrepOptions carries the arguments searchDir also honours. glob is
// deliberately absent: rg's -g anchors a pattern containing "/" to the search
// root, whereas searchDir matches glob against the bare file name, so a glob
// filter is applied in Go after the search instead of being forwarded.
type ripgrepOptions struct {
	extFilter     map[string]bool
	maxResults    int
	maxPerFile    int
	includeHidden bool
}

// errRipgrepFallback is returned when the ripgrep path cannot be used and the
// caller should run the Go walk. It is never shown to the model.
var errRipgrepFallback = errors.New("ripgrep unavailable for this search")

// errRipgrepOverCap is the one fallback reason worth telling apart: rg
// produced more output than ripgrepMaxOutputBytes, which says the search
// was too broad for the accelerator, not that anything is wrong with rg.
// It still falls back; only the log line differs.
var errRipgrepOverCap = errors.New("ripgrep output exceeded the cap")

// searchDirRipgrep runs one directory search through rg. The pattern has
// already been compiled by Go, so a regex rg rejects is a dialect difference;
// any failure still falls back rather than surfacing an rg-specific error,
// because --no-messages leaves nothing useful to surface.
func searchDirRipgrep(ctx context.Context, root, pattern string, opt ripgrepOptions) ([]grepMatch, error) {
	if !rgAvailable() {
		return nil, errRipgrepFallback
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, errRipgrepFallback
	}

	limit := opt.maxResults + ripgrepOverfetch
	args := []string{
		"--json",
		"--no-config",
		"--no-messages",
		"--no-ignore",
	}
	if opt.includeHidden {
		args = append(args, "--hidden")
	}
	if opt.maxPerFile > 0 {
		// --max-count is per file in rg, matching searchDir's per-file cap and
		// letting rg stop reading a huge file early instead of streaming every hit.
		args = append(args, "--max-count", strconv.Itoa(opt.maxPerFile))
	}
	// .git is excluded even under include_hidden: it holds no source, and on
	// the Go side it is only reachable because the dot-prefix check is lifted.
	excluded := []string{".git/"}
	if !opt.includeHidden {
		for _, dir := range ripgrepSkipDirs {
			if dir != ".git" {
				excluded = append(excluded, dir+"/")
			}
		}
	}
	for _, pattern := range excluded {
		args = append(args, "-g", "!"+pattern)
	}
	// -e keeps a pattern that begins with "-" from being read as a flag.
	// -- keeps a path that begins with "-" from being read as a pattern.
	args = append(args, "-e", pattern, "--", absRoot)

	runCtx, cancel := context.WithTimeout(ctx, ripgrepSearchTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, ripgrepPath, args...)
	cmd.WaitDelay = ripgrepPipeDelay
	// Stdout is the parser itself rather than a StdoutPipe, for the reasons
	// given in probeRipgrep: os/exec closes a StdoutPipe's read end as soon as
	// Wait sees the process exit, so a reader that falls one scheduling step
	// behind gets "file already closed". With a Writer, os/exec owns the copy
	// and the parse is complete when Run returns.
	//
	// When the parser refuses a line (corrupt event, output over the cap) its
	// Write returns an error; os/exec stops copying and closes the read end, rg
	// dies of SIGPIPE on its next write, and Run returns at once. Nothing has
	// to cancel anything, and a rg that still has megabytes to write does not
	// keep the caller waiting (measured: 60s before this shape, 0s after).
	parser := newRipgrepParser(root, absRoot, limit, opt)
	cmd.Stdout = parser
	// Run's error value is not consulted: when the parser has refused a line
	// it is the one that knows why, and otherwise the exit code below is the
	// authority (exit 1 is rg's ordinary "no matches").
	cmd.Run()
	if runCtx.Err() != nil {
		// Not a fallback. The caller asked to stop; the Go walk below would
		// only stop when ctx is checked, and handing off would restart the
		// same search on the path that used to ignore cancellation entirely.
		return nil, runCtx.Err()
	}
	if parser.err != nil {
		// The parser is the one that knows why; Run's error here is only the
		// SIGPIPE that followed.
		reason := "unparseable output"
		if errors.Is(parser.err, errRipgrepOverCap) {
			reason = "output exceeded the cap"
		}
		slog.Warn("grep: ripgrep search fell back to the Go walk", "reason", reason, "err", parser.err)
		return nil, errRipgrepFallback
	}
	// Run reports every non-zero exit as an error, and exit 1 is rg's ordinary
	// "no matches" (measured on go1.27.4: exit 1 → ExitError, ExitCode 1;
	// killed by signal → ExitError, ExitCode -1). So the error value is not
	// what decides; the exit code is. 0 = matches, 1 = none; anything else,
	// including -1, means rg hit an error it was told not to print (a missing
	// root, an unreadable file), so the Go walk is the only useful answer. The
	// trailing summary event cannot stand in for this: rg emits one even when
	// the root does not exist.
	if code := cmd.ProcessState.ExitCode(); code != 0 && code != 1 {
		slog.Warn("grep: ripgrep search fell back to the Go walk", "reason", "rg exit status", "code", code)
		return nil, errRipgrepFallback
	}
	return parser.finish(), nil
}

// ripgrepSkipDirs is derived from globSkipDir rather than copied from it, so
// the two cannot disagree. skipDirCandidates is the pool globSkipDir is asked
// about; a directory added to globSkipDir but not to the pool would silently
// stay out of rg's exclusions, which TestRipgrep_SkipListsStayInSync catches
// by searching a tree that contains every name globSkipDir accepts.
var skipDirCandidates = []string{
	".git", "node_modules", "vendor", "__pycache__", ".zig-cache", "zig-out", "target",
	".svn", ".hg", ".idea", ".vscode", ".gradle", ".cache", ".turbo", "coverage", ".venv",
	"__pypackages__", ".mypy_cache", ".pytest_cache", ".ruff_cache", "dist", "build",
	".next", ".nuxt", ".output", "out", "bin", "obj", "DerivedData", ".dart_tool",
	".parcel-cache", ".yarn", ".pnpm-store", "_build", "deps", "elm-stuff", ".stack-work",
}

var ripgrepSkipDirs = slices.DeleteFunc(slices.Clone(skipDirCandidates), func(dir string) bool {
	return !globSkipDir(dir)
})

// ripgrepParser is an io.Writer that turns rg --json output into matches as
// it arrives. os/exec calls Write from its copying goroutine; nothing else
// touches the parser until Run returns, so no locking is needed.
//
// The file filters are applied here, before a match is counted against
// limit, and not after. Counting first and filtering second fills the budget
// with hits the filters were going to drop: with 300 .txt hits ahead of the
// only .go one, a type=go search collected 250 .txt lines, never reached the
// .go file, and reported "No matches found." (measured). Filtering first
// makes the budget one of matches the caller can actually see.
type ripgrepParser struct {
	root    string // the root as the caller wrote it; paths are returned relative to it
	absRoot string
	limit   int
	opt     ripgrepOptions

	matches []grepMatch
	total   int // bytes of stream read, bounded by ripgrepMaxOutputBytes
	pending []byte
	err     error // set once; every later Write returns it
}

func newRipgrepParser(root, absRoot string, limit int, opt ripgrepOptions) *ripgrepParser {
	return &ripgrepParser{root: root, absRoot: absRoot, limit: limit, opt: opt}
}

// Write splits its input on newlines and hands each complete line to
// line. A refused line fails the Write; os/exec then stops copying.
func (p *ripgrepParser) Write(b []byte) (int, error) {
	if p.err != nil {
		return 0, p.err
	}
	data := b
	if len(p.pending) > 0 {
		data = append(p.pending, b...)
		p.pending = nil
	}
	for len(data) > 0 {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			p.pending = append(p.pending, data...)
			break
		}
		if err := p.line(data[:i]); err != nil {
			p.err = err
			return 0, err
		}
		data = data[i+1:]
	}
	// Reported as fully written even on failure: the point of the error is to
	// stop the copy, not to make os/exec retry the remainder.
	return len(b), nil
}

// line handles one complete event. It returns an error only for a stream that
// cannot be trusted (over the size cap, an undecodable match event, an empty
// path); a line that is merely not a match event is ignored.
func (p *ripgrepParser) line(b []byte) error {
	p.total += len(b) + 1
	if p.total > ripgrepMaxOutputBytes {
		return errRipgrepOverCap
	}
	// Cheap pre-filter: only match events carry a line.
	if !bytes.Contains(b, []byte(`"type":"match"`)) {
		return nil
	}
	var ev ripgrepEvent
	if err := json.Unmarshal(b, &ev); err != nil {
		// A line the pre-filter flagged that does not decode means the stream
		// is corrupt. Skipping it would hand the model a partial hit list
		// that looks complete.
		return errRipgrepFallback
	}
	// The pre-filter matches on a substring, so a non-match event whose text
	// happens to contain "type":"match" lands here; that is a false
	// positive of the filter, not a corrupt stream.
	if ev.Type != "match" {
		return nil
	}
	path, ok := ripgrepPathToRoot(ev.Data.Path.Text, p.absRoot, p.root)
	if !ok {
		// Not this search's match. rg is pointed at absRoot, so a path outside
		// it can only come from something rewriting the output (a --pre
		// hook); failing the whole search for it would throw away every valid
		// hit and send the caller to the slow path. The line is skipped.
		return nil
	}
	ext := filepath.Ext(path)
	// searchDir drops files by binary-looking extension before it ever reads
	// them; rg classifies by content alone, so a text file named .png would
	// surface. The same rule is applied here, per match.
	if isBinaryExt(ext) {
		return nil
	}
	if len(p.opt.extFilter) > 0 && !p.opt.extFilter[ext] {
		return nil
	}
	// Past limit the stream is still read. rg's output order is not path
	// order, so the hits that sort ahead of the ones already held may still
	// be in the pipe; cutting here would decide the truncated subset by rg's
	// scheduling rather than by path. finish() sorts, then truncates.
	if len(p.matches) >= p.limit {
		return nil
	}
	// rg reports the line with its terminator; searchFile's lines carry none,
	// and keep a "\r" that preceded "\n".
	var text string
	if ev.Data.Lines.Bytes != "" {
		raw, err := base64.StdEncoding.DecodeString(ev.Data.Lines.Bytes)
		if err != nil {
			return errRipgrepFallback
		}
		text = string(bytes.TrimSuffix(raw, []byte("\n")))
	} else {
		text = strings.TrimSuffix(ev.Data.Lines.Text, "\n")
	}
	p.matches = append(p.matches, grepMatch{File: path, Line: ev.Data.LineNumber, Content: text})
	return nil
}

// finish sorts by path then line and truncates to maxResults. It must only be
// called after Run has returned.
//
// This order is NOT the Go walk's order and cannot be made to be: WalkDir
// finishes a directory's whole subtree before its sibling files, so "a/b/x"
// precedes "a.txt" there, while a plain path sort puts "a.txt" first ('.' is
// below '/'). Both orders are within the contract: same set when untruncated,
// and truncation is not required to pick the same subset.
func (p *ripgrepParser) finish() []grepMatch {
	if p.err != nil {
		return nil
	}
	out := p.matches
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].File != out[j].File {
			return out[i].File < out[j].File
		}
		return out[i].Line < out[j].Line
	})
	if p.opt.maxPerFile > 0 {
		// Safety net: rg's --max-count already enforces this, but a wrapper rg
		// may not. Keep the first maxPerFile hits of each file in path order.
		filtered := make([]grepMatch, 0, len(out))
		counts := make(map[string]int)
		for _, m := range out {
			if counts[m.File] >= p.opt.maxPerFile {
				continue
			}
			counts[m.File]++
			filtered = append(filtered, m)
		}
		out = filtered
	}
	if len(out) > p.opt.maxResults {
		out = out[:p.opt.maxResults]
	}
	return out
}

// ripgrepPathToRoot turns the path rg reported into the form filepath.WalkDir
// would have produced for the same file, so that the read-gate stamp, the
// virtual-path display and the text the model reads all match the Go backend.
// rg echoes the root it was given, which is absRoot, so the match is made
// relative to absRoot and re-joined onto root as the caller wrote it: a
// relative root such as "." or "pkg/tools" stays relative, and a root given
// through a symlink keeps the caller's spelling instead of the resolved one
// (filepath.Abs of "." yields the /private/var spelling on macOS).
// ok is false for an empty path or one outside the root; the caller skips
// the match rather than failing the search.
func ripgrepPathToRoot(reported, absRoot, root string) (string, bool) {
	if reported == "" {
		return "", false
	}
	abs := reported
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(absRoot, abs)
	}
	abs = filepath.Clean(abs)
	rel, err := filepath.Rel(absRoot, abs)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		// Outside the root: not a match this search can own.
		return "", false
	}
	return filepath.Join(root, rel), true
}

// rgSearchDirOrWalk is the directory branch of GrepHandler. It tries rg and
// falls back to the Go walk when rg cannot be used; globPatterns are matched
// in Go either way, because rg's -g would read them differently.
//
// rg is given re.String(), not the raw pattern: compileGrepPattern folds
// case_insensitive into the regex as a leading (?i), and rg honours that flag,
// so both backends see the same expression.
//
// A ctx that is already done is returned as the error rather than handed to
// the walk: the walk would run to completion regardless, which is the
// opposite of what a cancel asks for.
func rgSearchDirOrWalk(ctx context.Context, root string, re *regexp.Regexp, extFilter map[string]bool, globPatterns []string, maxResults int, maxPerFile int, includeHidden bool) ([]grepMatch, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(globPatterns) == 0 {
		matches, err := searchDirRipgrep(ctx, root, re.String(), ripgrepOptions{
			extFilter:     extFilter,
			maxResults:    maxResults,
			maxPerFile:    maxPerFile,
			includeHidden: includeHidden,
		})
		switch {
		case err == nil:
			return matches, nil
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			return nil, err
		}
	}
	return searchDir(ctx, root, re, extFilter, globPatterns, maxResults, maxPerFile, includeHidden)
}
