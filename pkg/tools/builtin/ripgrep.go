package builtin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// ripgrep is an optional accelerator for grep's directory search. When it is
// installed the search is delegated to it; when it is not, or when anything
// about the delegation looks wrong, the Go walk in searchDir runs instead.
// The model must not be able to tell which one answered: same arguments, same
// result shape. Ordering within one call is deterministic (path, then line);
// it is deliberately not the Go walk's order, see filterRipgrepMatches.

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
	// Not cmd.Output(): it reads stdout to EOF, and a wrapper that forks
	// (a shell script, a --pre hook) leaves a grandchild holding the write
	// end, so Output would outlive the probe timeout by the grandchild's
	// lifetime (measured: 30s against a `sleep 30` script). One bounded
	// Read decides the answer instead, and WaitDelay lets Wait close the
	// pipe once the context is done.
	cmd := exec.CommandContext(ctx, path, "--version", "--no-config")
	cmd.WaitDelay = ripgrepPipeDelay
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return ""
	}
	if err := cmd.Start(); err != nil {
		return ""
	}
	// Wait runs on its own goroutine so that the read below and the process
	// reaping overlap; neither has to finish before the other starts. It is
	// not waited on here: the answer depends only on what the read returns.
	go cmd.Wait()
	type read struct {
		data []byte
		err  error
	}
	readCh := make(chan read, 1)
	go func() {
		buf := make([]byte, 256)
		n, rerr := stdout.Read(buf)
		readCh <- read{buf[:n], rerr}
	}()
	select {
	case r := <-readCh:
		if r.err != nil || ctx.Err() != nil {
			return ""
		}
		if !bytes.HasPrefix(r.data, []byte("ripgrep ")) {
			return ""
		}
		return path
	case <-ctx.Done():
		return ""
	}
}

// ripgrepEvent is the subset of rg --json that grep consumes.
type ripgrepEvent struct {
	Type string `json:"type"`
	Data struct {
		Path struct {
			Text string `json:"text"`
		} `json:"path"`
		LineNumber int `json:"line_number"`
		Lines      struct {
			Text string `json:"text"`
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
	includeHidden bool
}

// errRipgrepFallback is returned when the ripgrep path cannot be used and the
// caller should run the Go walk. It is never shown to the model.
var errRipgrepFallback = errors.New("ripgrep unavailable for this search")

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
	// .git is excluded even under include_hidden: it holds no source, and on
	// the Go side it is only reachable because the dot-prefix check is lifted.
	args = append(args, "-g", "!.git/")
	if !opt.includeHidden {
		for _, dir := range ripgrepSkipDirs {
			args = append(args, "-g", "!"+dir+"/")
		}
	}
	// -e keeps a pattern that begins with "-" from being read as a flag.
	// -- keeps a path that begins with "-" from being read as a pattern.
	args = append(args, "-e", pattern, "--", absRoot)

	runCtx, cancel := context.WithTimeout(ctx, ripgrepSearchTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, ripgrepPath, args...)
	cmd.WaitDelay = ripgrepPipeDelay
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, errRipgrepFallback
	}
	if err := cmd.Start(); err != nil {
		return nil, errRipgrepFallback
	}

	// The read and Wait run side by side. Wait closes the pipe's read end
	// when it returns, so the read must not come after it; and a read that
	// runs to EOF on its own would block on a grandchild still holding the
	// write end (a wrapper script, a --pre hook) long after a cancel. With
	// WaitDelay set, Wait gives up on the pipe once the context is done and
	// closes it, which is what ends the read. A cancelled run therefore
	// leaves a truncated stream, which is why the exit code is checked
	// before any parsed match is used.
	type parsed struct {
		matches []grepMatch
		err     error
	}
	readCh := make(chan parsed, 1)
	go func() {
		m, err := parseRipgrepEvents(stdout, absRoot, limit)
		readCh <- parsed{m, err}
	}()
	waitCh := make(chan struct{})
	go func() {
		cmd.Wait()
		close(waitCh)
	}()
	res := <-readCh
	<-waitCh
	if runCtx.Err() != nil || res.err != nil {
		return nil, errRipgrepFallback
	}
	// Wait reports every non-zero exit as an error, and exit 1 is rg's ordinary
	// "no matches" (measured on go1.27.4: exit 1 → ExitError, ExitCode 1;
	// killed by signal → ExitError, ExitCode -1). So the error value is not
	// what decides; the exit code is. 0 = matches, 1 = none; anything else,
	// including -1, means rg hit an error it was told not to print (a missing
	// root, an unreadable file) or was cancelled, so the Go walk is the only
	// useful answer. The trailing summary event cannot stand in for this: rg
	// emits one even when the root does not exist.
	if code := cmd.ProcessState.ExitCode(); code != 0 && code != 1 {
		return nil, errRipgrepFallback
	}
	return filterRipgrepMatches(res.matches, opt), nil
}

// ripgrepSkipDirs mirrors globSkipDir. rg does not read that function, and the
// merge of the two Go skip lists belongs to a later change, so this is kept
// beside its source and must be updated with it.
var ripgrepSkipDirs = []string{
	".git", "node_modules", "vendor", "__pycache__", ".zig-cache", "zig-out", "target",
}

// parseRipgrepEvents reads rg --json output into matches, keeping at most
// limit. A corrupt stream (an undecodable match event, an empty path) fails
// the whole search so the caller falls back; a line that is merely not a
// match event is skipped.
func parseRipgrepEvents(r io.Reader, root string, limit int) ([]grepMatch, error) {
	var matches []grepMatch
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	total := 0
	for sc.Scan() {
		// Past limit the stream is still drained rather than abandoned. Closing
		// the read end under a writer is what os/exec warns about for Wait,
		// and the caller's WaitDelay is what keeps a stalled writer from
		// turning that drain into a hang. Lines past limit are just not kept.
		total += len(sc.Bytes())
		if total > ripgrepMaxOutputBytes {
			return nil, errRipgrepFallback
		}
		if len(matches) >= limit {
			continue
		}
		line := sc.Bytes()
		// Cheap pre-filter: only match events carry a line.
		if !bytes.Contains(line, []byte(`"type":"match"`)) {
			continue
		}
		var ev ripgrepEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			// A line the pre-filter flagged that does not decode means the
			// stream is corrupt. Skipping it would hand the model a partial
			// hit list that looks complete.
			return nil, errRipgrepFallback
		}
		// The pre-filter matches on a substring, so a non-match event whose
		// text happens to contain "type":"match" lands here; that is a
		// false positive of the filter, not a corrupt stream.
		if ev.Type != "match" {
			continue
		}
		path, ok := ripgrepPathToAbs(ev.Data.Path.Text, root)
		if !ok {
			return nil, errRipgrepFallback
		}
		// rg reports the line with its terminator; searchFile's lines carry
		// none, and keep a "\r" that preceded "\n".
		text := strings.TrimSuffix(ev.Data.Lines.Text, "\n")
		matches = append(matches, grepMatch{File: path, Line: ev.Data.LineNumber, Content: text})
	}
	return matches, sc.Err()
}

// ripgrepPathToAbs turns the path rg reported into the form filepath.WalkDir
// would have produced for the same file, so that the read-gate stamp and the
// virtual-path display land on the key every other file tool uses. rg echoes
// the root as it was given, and the root here is absolute, so the join is a
// no-op that also cleans the path.
func ripgrepPathToAbs(reported, root string) (string, bool) {
	if reported == "" {
		return "", false
	}
	if !filepath.IsAbs(reported) {
		reported = filepath.Join(root, reported)
	}
	return filepath.Clean(reported), true
}

// filterRipgrepMatches applies the file filters searchDir applies, sorts by
// path then line so the result does not depend on rg's thread scheduling, and
// truncates to maxResults.
//
// This order is NOT the Go walk's order and cannot be made to be: WalkDir
// finishes a directory's whole subtree before its sibling files, so "a/b/x"
// precedes "a.txt" there, while a plain path sort puts "a.txt" first ('.' is
// below '/'). Both orders are within the contract: same set when untruncated,
// and truncation is not required to pick the same subset.
func filterRipgrepMatches(matches []grepMatch, opt ripgrepOptions) []grepMatch {
	out := make([]grepMatch, 0, len(matches))
	for _, m := range matches {
		// searchDir drops files by binary-looking extension before it ever
		// reads them; rg classifies by content alone, so a text file named
		// .png would surface. The same rule is applied here, once per file.
		if isBinaryExt(filepath.Ext(m.File)) {
			continue
		}
		if len(opt.extFilter) > 0 && !opt.extFilter[filepath.Ext(m.File)] {
			continue
		}
		out = append(out, m)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].File != out[j].File {
			return out[i].File < out[j].File
		}
		return out[i].Line < out[j].Line
	})
	if len(out) > opt.maxResults {
		out = out[:opt.maxResults]
	}
	return out
}

// rgSearchDirOrWalk is the directory branch of GrepHandler. It tries rg and
// falls back to the Go walk on any failure; globPatterns are matched here in
// Go either way, because rg's -g would read them differently.
//
// rg is given re.String(), not the raw pattern: compileGrepPattern folds
// case_insensitive into the regex as a leading (?i), and rg honours that flag,
// so both backends see the same expression.
func rgSearchDirOrWalk(ctx context.Context, root string, re *regexp.Regexp, extFilter map[string]bool, globPatterns []string, maxResults int, includeHidden bool) ([]grepMatch, error) {
	if len(globPatterns) == 0 {
		if matches, err := searchDirRipgrep(ctx, root, re.String(), ripgrepOptions{
			extFilter:     extFilter,
			maxResults:    maxResults,
			includeHidden: includeHidden,
		}); err == nil {
			return matches, nil
		}
	}
	return searchDir(root, re, extFilter, globPatterns, maxResults, includeHidden)
}
