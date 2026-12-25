package builtin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/tools"
)

// Backend selection for tests. ripgrepPath is package state, so every test
// that cares which backend answers must set it and restore it via t.Cleanup.

// forceGoBackend makes rg unavailable for the test: the probe finds nothing
// and the Go walk runs.
func forceGoBackend(t *testing.T) {
	t.Helper()
	t.Setenv(ripgrepPathEnv, "/nonexistent/rg")
	resetRipgrepProbe()
	t.Cleanup(resetRipgrepProbe)
}

// forceRipgrepBackend requires a real rg and skips the test without one.
func forceRipgrepBackend(t *testing.T) {
	t.Helper()
	t.Setenv(ripgrepPathEnv, "")
	resetRipgrepProbe()
	if !rgAvailable() {
		t.Skip("ripgrep not installed; the ripgrep backend cannot be exercised")
	}
	t.Cleanup(resetRipgrepProbe)
}

// skipShellOnWindows marks the test as skipped where a #!/bin/sh fake cannot
// run. The ripgrep backend itself is not Windows-specific; only the fakes are.
func skipShellOnWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake rg is a /bin/sh script")
	}
}

// fakeRipgrep writes an executable shell script that answers the probe and
// then behaves however body says for a search. body is the script run for
// any argv other than --version.
func fakeRipgrep(t *testing.T, body string) string {
	t.Helper()
	skipShellOnWindows(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "rg")
	script := "#!/bin/sh\ncase \"$1\" in\n  --version) echo 'ripgrep 0.0.0-fake'; exit 0 ;;\nesac\n" + body + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake rg: %v", err)
	}
	t.Setenv(ripgrepPathEnv, path)
	resetRipgrepProbe()
	t.Cleanup(resetRipgrepProbe)
	return path
}

func grepCall(args map[string]any) models.ToolCall {
	return models.ToolCall{ID: "rg-test", Name: "grep", Status: models.CallStatusPending, Arguments: args}
}

func runGrep(t *testing.T, ctx context.Context, args map[string]any) (string, []grepMatch, error) {
	t.Helper()
	res, err := GrepHandler(ctx, grepCall(args))
	if err != nil {
		return "", nil, err
	}
	if res.Error != "" {
		return res.Content, nil, &toolError{res.Error}
	}
	matches, _ := res.Data["matches"].([]grepMatch)
	return res.Content, matches, nil
}

type toolError struct{ msg string }

func (e *toolError) Error() string { return e.msg }

// matchSet is the order-free view of a result used for backend comparison.
func matchSet(ms []grepMatch) []string {
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		out = append(out, m.File+":"+strconv.Itoa(m.Line)+": "+m.Content)
	}
	sort.Strings(out)
	return out
}

// contractFixture follows the limits the design doc sets for the equality
// test: ASCII text, LF endings, no NUL, no file over 2 MB, and a pattern made
// of literals and basic RE2 classes.
func contractFixture(t *testing.T) string {
	t.Helper()
	return createTestTree(t, map[string]string{
		"a.txt":          "alpha one\nbeta two\nalpha three",
		"sub/b.txt":      "alpha four\ngamma",
		"sub/deep/c.txt": "alpha five",
		"z.md":           "nothing here",
		"num.txt":        "item 12\nitem 34",
	})
}

func TestRipgrep_MatchesGoBackendOnContractFixture(t *testing.T) {
	forceRipgrepBackend(t)
	root := contractFixture(t)

	cases := []map[string]any{
		{"pattern": "alpha"},
		{"pattern": `item \d+`},
		{"pattern": "alpha", "type": "go"},
		{"pattern": "alpha", "max_results": float64(2)},
		{"pattern": "zzz_absent"},
	}
	for _, args := range cases {
		args["path"] = root
	}

	runBoth := func(args map[string]any) (rgContent, goContent string, rgSet, goSet []string) {
		forceRipgrepBackend(t)
		rgContent, rgMatches, err := runGrep(t, context.Background(), args)
		if err != nil {
			t.Fatalf("rg backend: %v", err)
		}
		forceGoBackend(t)
		goContent, goMatches, err := runGrep(t, context.Background(), args)
		if err != nil {
			t.Fatalf("go backend: %v", err)
		}
		return rgContent, goContent, matchSet(rgMatches), matchSet(goMatches)
	}

	for _, args := range cases {
		pat := args["pattern"].(string)
		rgContent, goContent, rgSet, goSet := runBoth(args)
		if len(rgSet) == 0 && len(goSet) == 0 {
			if !strings.Contains(rgContent, "No matches found.") || !strings.Contains(goContent, "No matches found.") {
				t.Errorf("pattern %q: both should report no matches; rg=%q go=%q", pat, rgContent, goContent)
			}
			continue
		}
		if args["max_results"] != nil {
			// Truncation: same count and same notice. The subset is deliberately
			// not compared: the two backends order differently before cutting.
			if len(rgSet) != len(goSet) {
				t.Errorf("pattern %q: truncated count differs rg=%d go=%d", pat, len(rgSet), len(goSet))
			}
			for _, c := range []string{rgContent, goContent} {
				if !strings.Contains(c, "results capped at 2") {
					t.Errorf("pattern %q: missing cap notice in %q", pat, c)
				}
			}
			continue
		}
		if strings.Join(rgSet, "\n") != strings.Join(goSet, "\n") {
			t.Errorf("pattern %q: sets differ\n rg: %q\n go: %q", pat, rgSet, goSet)
		}
	}
}

// The path form matters beyond display: the read gate stamps m.File as given,
// so an rg path that differs from what WalkDir produces would stamp a key no
// other tool looks up.
func TestRipgrep_PathsMatchWalkDirFormAndSatisfyReadGate(t *testing.T) {
	forceRipgrepBackend(t)
	root := contractFixture(t)

	_, rgMatches, err := runGrep(t, context.Background(), map[string]any{"pattern": "alpha", "path": root})
	if err != nil {
		t.Fatal(err)
	}
	forceGoBackend(t)
	_, goMatches, err := runGrep(t, context.Background(), map[string]any{"pattern": "alpha", "path": root})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range rgMatches {
		if !filepath.IsAbs(m.File) || strings.HasPrefix(m.File, root+"/..") {
			t.Errorf("rg path not under root in WalkDir form: %q", m.File)
		}
	}
	if len(matchSet(rgMatches)) != len(matchSet(goMatches)) {
		t.Fatalf("count differs rg=%d go=%d", len(rgMatches), len(goMatches))
	}

	// The stamped run must be the ripgrep one: a Go-walk stamp would pass
	// CheckEdit just as well and prove nothing about rg's paths.
	forceRipgrepBackend(t)
	tracker := tools.NewReadTracker()
	ctx := tools.WithReadTracker(context.Background(), tracker)
	_, stamped, err := runGrep(t, ctx, map[string]any{"pattern": "alpha", "path": root})
	if err != nil {
		t.Fatal(err)
	}
	if len(stamped) == 0 {
		t.Fatal("expected matches to check the read gate against")
	}
	for _, m := range stamped {
		if err := tracker.CheckEdit(m.File); err != nil {
			t.Errorf("file reported by rg must satisfy the read gate after a grep hit: %s: %v", m.File, err)
		}
	}
}

func TestRipgrep_NoMatchIsNotAFallback(t *testing.T) {
	// exit 1 is rg's "no matches". If it were read as failure, every empty
	// search would silently run the Go walk a second time. A fake rg that
	// exits 1 without printing must come back as a clean, error-free "none".
	fakeRipgrep(t, "exit 1")
	got, err := searchDirRipgrep(context.Background(), t.TempDir(), "x", ripgrepOptions{maxResults: 10})
	if err != nil {
		t.Fatalf("exit 1 must not be a fallback: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("expected no matches, got %+v", got)
	}
}

func TestRipgrep_CaseInsensitiveReachesRipgrep(t *testing.T) {
	// Both backends match Foo/foo/FOO, so counting lines proves nothing about
	// which one ran. A fake rg is used instead: it records the pattern it was
	// given, so the test can see whether (?i) arrived. The pattern is found
	// by the -e that precedes it, not by position: the number of -g flags
	// before it changes with include_hidden and with the skip list.
	pipe := filepath.Join(t.TempDir(), "pattern")
	fakeRipgrep(t, `while [ $# -gt 0 ]; do if [ "$1" = -e ]; then shift; printf '%s' "$1" > "`+pipe+`"; break; fi; shift; done; exit 1`)
	re, err := compileGrepPattern("foo", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rgSearchDirOrWalk(context.Background(), t.TempDir(), re, nil, nil, 50, 0, false); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(pipe)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "(?i)foo" {
		t.Fatalf("rg must receive the compiled pattern with (?i), got: %q", got)
	}
}

func TestRipgrep_GlobFilterBypassesRipgrep(t *testing.T) {
	// rg's -g anchors a pattern containing "/" to the search root, while
	// searchDir matches glob against the bare file name. With glob set the
	// search must go to the Go walk and rg must not run at all.
	//
	// The fake leaves a marker when its search branch is entered, and emits a
	// well-formed bogus hit. Checking only that the bogus hit is absent from
	// the result was not enough: an earlier version of this fake emitted
	// mangled JSON, which fell back to the Go walk for the wrong reason and
	// passed the test even with glob forwarded.
	skipShellOnWindows(t)
	marker := filepath.Join(t.TempDir(), "rg-search-ran")
	fakeRipgrep(t, `> "`+marker+`"; printf '%s\n' '{"type":"match","data":{"path":{"text":"/nonexistent/BOGUS"},"line_number":1,"lines":{"text":"glob\n"}}}'; exit 0`)
	root := createTestTree(t, map[string]string{"a.txt": "glob\n"})
	re := regexp.MustCompile("glob")
	got, err := rgSearchDirOrWalk(context.Background(), root, re, nil, []string{"*.txt"}, 50, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("glob filter must not be forwarded to rg; the rg search branch ran")
	}
	for _, m := range got {
		if strings.Contains(m.File, "BOGUS") {
			t.Fatalf("a bogus rg hit surfaced; got %+v", got)
		}
	}
	if len(got) != 1 {
		t.Fatalf("want 1 match from the Go walk, got %d", len(got))
	}
}

func TestRipgrep_BinaryExtFilteredInGo(t *testing.T) {
	// rg classifies binaries by content; searchDir also drops files by
	// extension before reading them. A text file named .png must not surface.
	forceRipgrepBackend(t)
	root := createTestTree(t, map[string]string{
		"img/a.png": "needle",
		"ok.txt":    "needle",
	})
	content, _, err := runGrep(t, context.Background(), map[string]any{"pattern": "needle", "path": root})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(content, ".png") {
		t.Errorf("text file with binary extension must be skipped, got: %s", content)
	}
	if !strings.Contains(content, "ok.txt") {
		t.Errorf("expected ok.txt, got: %s", content)
	}
}

func TestRipgrep_GitExcludedEvenWithHidden(t *testing.T) {
	forceRipgrepBackend(t)
	root := t.TempDir()
	for _, f := range []string{".git/config", ".github/w.yml", "keep.txt"} {
		p := filepath.Join(root, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("needle\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	content, _, err := runGrep(t, context.Background(), map[string]any{"pattern": "needle", "path": root, "include_hidden": true})
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(content, "\n") {
		// Match the path part only, as a whole path element: ".github"
		// contains the substring ".git" but is not the git directory.
		if i := strings.Index(line, ":"); i >= 0 && hasPathSegment(line[:i], ".git") {
			t.Errorf(".git must be excluded under include_hidden, got: %s", line)
		}
	}
	for _, want := range []string{".github", "keep.txt"} {
		if !strings.Contains(content, want) {
			t.Errorf("include_hidden must still search %s, got: %s", want, content)
		}
	}
}

// hasPathSegment reports whether path contains seg as a whole path element.
func hasPathSegment(path, seg string) bool {
	for _, p := range strings.Split(filepath.ToSlash(path), "/") {
		if p == seg {
			return true
		}
	}
	return false
}

// --- fallback paths -------------------------------------------------------

// fallbackSpy is a fake rg for the search step. The Go walk must answer
// whenever it runs, so each case asserts on the real file content.
func fallbackRoot(t *testing.T) string {
	t.Helper()
	return createTestTree(t, map[string]string{"a.txt": "needle\n"})
}

func TestRipgrepFallback_ProbeFailsPermanently(t *testing.T) {
	forceGoBackend(t)
	// A second call must not probe again; ripgrepPath stays empty either
	// way, so what is asserted is that the search still answers.
	content, _, err := runGrep(t, context.Background(), map[string]any{"pattern": "needle", "path": fallbackRoot(t)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, "a.txt:1:") {
		t.Fatalf("go backend should answer, got: %s", content)
	}
}

func TestRipgrepFallback_ProbeTimeout(t *testing.T) {
	// The probe gives up after ripgrepProbeTimeout; the search then falls
	// back. This test waits that long on purpose.
	dir := t.TempDir()
	path := filepath.Join(dir, "rg")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(ripgrepPathEnv, path)
	resetRipgrepProbe()
	t.Cleanup(resetRipgrepProbe)
	start := time.Now()
	content, _, err := runGrep(t, context.Background(), map[string]any{"pattern": "needle", "path": fallbackRoot(t)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, "a.txt:1:") {
		t.Fatalf("expected the go backend after a probe timeout, got: %s", content)
	}
	if el := time.Since(start); el < ripgrepProbeTimeout {
		t.Fatalf("probe returned before its timeout: %v", el)
	}
	// The upper bound is the point of this test. The probe used to read
	// stdout to EOF, so a wrapper that forked kept it waiting for the
	// grandchild's lifetime: 30s here, well past the 2s timeout. Without an
	// upper bound that regression passes unnoticed.
	if el := time.Since(start); el > 10*time.Second {
		t.Fatalf("probe outlived its timeout: %v", el)
	}
}

func TestRipgrepFallback_ProbeRejectsNonZeroExit(t *testing.T) {
	// A rg that prints a valid version line but exits non-zero is broken. The
	// probe used to look only at the output, so such a binary passed and was
	// then handed every search. No other probe test reaches the exit check:
	// the failing-path test never starts a process, and the rest exit cleanly.
	//
	// Not fakeRipgrep: its --version branch exits 0 by construction, so a body
	// of "exit 1" never ran and an earlier version of this test exercised
	// nothing. The script is written by hand, and a control run first proves
	// it has the intended shape.
	skipShellOnWindows(t)
	path := filepath.Join(t.TempDir(), "rg")
	script := "#!/bin/sh\necho 'ripgrep 0.0.0-fake'\nexit 1\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(path, "--version", "--no-config").Output()
	var exitErr *exec.ExitError
	if err == nil || !errors.As(err, &exitErr) || exitErr.ExitCode() == 0 || !bytes.HasPrefix(out, []byte("ripgrep ")) {
		t.Fatalf("control run: the fake must print a valid version line and exit non-zero; got out=%q err=%v", out, err)
	}
	t.Setenv(ripgrepPathEnv, path)
	resetRipgrepProbe()
	t.Cleanup(resetRipgrepProbe)
	if got := probeRipgrep(); got != "" {
		t.Fatalf("a rg that exits non-zero on --version must be rejected, got %q", got)
	}
}

func TestRipgrepFallback_SpawnFails(t *testing.T) {
	// The probe must succeed first, so that ripgrepPath caches a binary that
	// is then removed; the search's Start is what fails. Removing it before
	// any probe ran only exercised the probe-failure path.
	root := fallbackRoot(t)
	path := fakeRipgrep(t, "exit 1")
	if !rgAvailable() {
		t.Fatal("fake rg should pass the probe")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	content, _, err := runGrep(t, context.Background(), map[string]any{"pattern": "needle", "path": root})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, "a.txt:1:") {
		t.Fatalf("expected the go backend when rg cannot be spawned, got: %s", content)
	}
}

func TestRipgrepFallback_ExitTwo(t *testing.T) {
	// rg exits 2 for an error it was told not to print (missing root,
	// unreadable file). Nothing useful can be surfaced, so the Go walk runs.
	fakeRipgrep(t, "exit 2")
	content, _, err := runGrep(t, context.Background(), map[string]any{"pattern": "needle", "path": fallbackRoot(t)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, "a.txt:1:") {
		t.Fatalf("expected the go backend on exit 2, got: %s", content)
	}
}

func TestRipgrepFallback_KilledBySignal(t *testing.T) {
	// ExitCode is -1 after a signal; it must not read as 0 or 1.
	fakeRipgrep(t, "kill -9 $$")
	content, _, err := runGrep(t, context.Background(), map[string]any{"pattern": "needle", "path": fallbackRoot(t)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, "a.txt:1:") {
		t.Fatalf("expected the go backend when rg is killed, got: %s", content)
	}
}

func TestRipgrepFallback_CorruptMatchEvent(t *testing.T) {
	// A line the pre-filter flags that does not decode is a corrupt stream.
	// Skipping it would hand back a partial list that looks complete.
	fakeRipgrep(t, `echo '{"type":"match","data":{"path":{"text":BROKEN'; exit 0`)
	content, _, err := runGrep(t, context.Background(), map[string]any{"pattern": "needle", "path": fallbackRoot(t)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, "a.txt:1:") {
		t.Fatalf("expected the go backend on a corrupt stream, got: %s", content)
	}
}

// inRootEvent is a well-formed match event for a file under root, written
// the way rg would report it: an absolute path, and the line with its
// terminator. Built with fmt so the JSON escapes are exactly one level.
func inRootEvent(root, name, line string, ln int) string {
	return fmt.Sprintf(`{"type":"match","data":{"path":{"text":%q},"line_number":%d,"lines":{"text":%q}}}`,
		filepath.Join(root, name), ln, line+"\n")
}

func TestRipgrepFallback_EmptyPathInMatchEvent(t *testing.T) {
	// An empty path is one bad line, not a broken search: the event is skipped
	// and the valid hits around it are kept. It used to fail the whole search,
	// which sent the caller to the Go walk for one unusable line.
	//
	// printf, not echo: echo turned the "\n" inside the JSON into a real
	// newline, so an earlier version of this fake produced a corrupt event
	// and exercised the corrupt-JSON path instead.
	skipShellOnWindows(t)
	root := fallbackRoot(t)
	fakeRipgrep(t, `printf '%s\n' '{"type":"match","data":{"path":{"text":""},"line_number":1,"lines":{"text":"x\n"}}}'; printf '%s\n' '`+inRootEvent(root, "a.txt", "needle", 1)+`'; exit 0`)
	logs := captureLogs(t)
	matches, err := searchDirRipgrep(context.Background(), root, "needle", ripgrepOptions{maxResults: 50})
	if err != nil {
		t.Fatalf("one empty path must not fail the search: %v", err)
	}
	if len(matches) != 1 || filepath.Base(matches[0].File) != "a.txt" || matches[0].Line != 1 {
		t.Fatalf("the valid hit must survive an empty-path line; got %+v", matches)
	}
	if out := logs.String(); strings.Contains(out, "fell back") {
		t.Fatalf("no fallback is expected for an empty path; log: %q", out)
	}
}

// captureLogs routes the default slog logger into a buffer for the test and
// restores it afterwards.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestRipgrepFallback_ContextCancelled(t *testing.T) {
	// A cancelled rg search is not a fallback. It used to hand off to the Go
	// walk, which at the time took no ctx, so a cancel started an
	// uncancellable walk over the same tree. This drives the rg path only:
	// the walk has its own test below, and one test covering both let each
	// side's check mask a missing one on the other.
	root := fallbackRoot(t)
	fakeRipgrep(t, "sleep 30\necho done")
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	_, _, err := runGrep(t, ctx, map[string]any{"pattern": "needle", "path": root})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled search must return ctx.Err(), got %v", err)
	}
	if el := time.Since(start); el > 10*time.Second {
		t.Fatalf("cancellation did not end the rg search promptly: %v", el)
	}
}

func TestSearchDirRipgrep_CancelledReturnsCtxErr(t *testing.T) {
	// Called directly. Through rgSearchDirOrWalk a fallback lands in the Go
	// walk, which checks ctx itself and returns ctx.Err() anyway, so a rg
	// path that fell back on cancel was indistinguishable from one that did
	// not.
	skipShellOnWindows(t)
	root := fallbackRoot(t)
	fakeRipgrep(t, "sleep 30\necho done")
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()
	_, err := searchDirRipgrep(ctx, root, "needle", ripgrepOptions{maxResults: 50})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled rg search must return ctx.Err(), got %v", err)
	}
	if errors.Is(err, errRipgrepFallback) {
		t.Fatal("a cancelled search was reported as a fallback")
	}
}

func TestSearchDir_StopsOnDoneContext(t *testing.T) {
	// The Go walk is called with ctx directly, bypassing the entry check in
	// rgSearchDirOrWalk: with that check in front, a walk that ignored ctx
	// still produced a cancellation from the caller and the test passed.
	root := t.TempDir()
	for i := range 4000 {
		if err := os.WriteFile(filepath.Join(root, strconv.Itoa(i)+".txt"), []byte("needle\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	re := regexp.MustCompile("needle")
	_, err := searchDir(ctx, root, re, nil, nil, 50, 0, false)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the Go walk must stop on a done ctx, got %v", err)
	}
}

func TestRipgrepFallback_IsLogged(t *testing.T) {
	// Every fallback is a silent loss of the accelerator. The log line is the
	// only trace it leaves, so it is asserted, not assumed.
	//
	// There are two Warn sites: this one is reached through the exit status
	// (rg exits 2), the other through the parser refusing the output.
	// TestRipgrepFallback_ParserErrorIsLogged covers the second; a single
	// test for both let a removed Warn on either site pass unnoticed.
	logs := captureLogs(t)
	fakeRipgrep(t, "exit 2")
	content, _, err := runGrep(t, context.Background(), map[string]any{"pattern": "needle", "path": fallbackRoot(t)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, "a.txt:1:") {
		t.Fatalf("expected the go backend on exit 2, got: %s", content)
	}
	if out := logs.String(); !strings.Contains(out, "ripgrep search fell back to the Go walk") || !strings.Contains(out, "rg exit status") {
		t.Fatalf("a fallback must be logged, got: %q", out)
	}
}

func TestRipgrepFallback_ParserErrorIsLogged(t *testing.T) {
	// The other Warn site: the parser refuses a corrupt match event, and the
	// fallback it causes must leave the same trace as the exit-status one.
	skipShellOnWindows(t)
	logs := captureLogs(t)
	fakeRipgrep(t, `echo '{"type":"match","data":{"path":{"text":BROKEN'; exit 0`)
	content, _, err := runGrep(t, context.Background(), map[string]any{"pattern": "needle", "path": fallbackRoot(t)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, "a.txt:1:") {
		t.Fatalf("expected the go backend on a corrupt stream, got: %s", content)
	}
	if out := logs.String(); !strings.Contains(out, "ripgrep search fell back to the Go walk") || !strings.Contains(out, "unparseable output") {
		t.Fatalf("a parser-error fallback must be logged, got: %q", out)
	}
}

// --- security -------------------------------------------------------------

func TestRipgrep_PatternIsNotParsedAsAFlag(t *testing.T) {
	// Without -e, a pattern like --pre=/usr/bin/true is read as a flag. The
	// marker file must not exist after the search, and the literal pattern
	// must simply find nothing.
	forceRipgrepBackend(t)
	marker := filepath.Join(t.TempDir(), "pre-ran")
	root := createTestTree(t, map[string]string{"a.txt": "plain text\n"})
	pre := "#!/bin/sh\ntouch " + marker + "\n"
	prePath := filepath.Join(t.TempDir(), "pre.sh")
	if err := os.WriteFile(prePath, []byte(pre), 0o755); err != nil {
		t.Fatal(err)
	}
	content, _, err := runGrep(t, context.Background(), map[string]any{"pattern": "--pre=" + prePath, "path": root})
	if err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("pattern was parsed as a flag: --pre executed")
	}
	if !strings.Contains(content, "No matches found.") {
		t.Errorf("pattern should be taken literally and find nothing, got: %s", content)
	}
}

// preHookFixture writes a --pre hook that touches a marker file and passes
// the file through, plus a RIPGREP_CONFIG_PATH file pointing at it, and
// returns the marker path. Two facts about rg shaped this:
//
//   - --pre must be given as --pre=<absolute path>. "--pre=touch X" is
//     rejected outright and the hook never runs, which is how an earlier
//     version of this test passed without --no-config doing anything.
//   - --pre is a preprocessor, not a side-effect hook: rg searches the
//     hook's stdout, so a hook that only touches the marker leaves nothing
//     to match. cat "$1" keeps the search working.
func preHookFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	marker := filepath.Join(dir, "pre-ran")
	hook := filepath.Join(dir, "pre.sh")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ntouch '"+marker+"'\ncat \"$1\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "rg.conf")
	if err := os.WriteFile(cfg, []byte("--pre="+hook+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RIPGREP_CONFIG_PATH", cfg)
	return marker
}

func TestRipgrep_ConfigFilePreIsIgnored(t *testing.T) {
	forceRipgrepBackend(t)
	marker := preHookFixture(t)
	root := createTestTree(t, map[string]string{"a.txt": "needle\n"})

	// Control: the hook must fire when rg is run without --no-config, or
	// the assertion below proves nothing. Only the marker is checked; the
	// exit status is rg's and says nothing about whether --pre ran.
	exec.Command(ripgrepPath, "--no-messages", "-e", "needle", "--", root).Run()
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("control run did not execute --pre; the fixture cannot detect a missing --no-config: %v", err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}

	content, _, err := runGrep(t, context.Background(), map[string]any{"pattern": "needle", "path": root})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("--pre from RIPGREP_CONFIG_PATH ran despite --no-config")
	}
	if !strings.Contains(content, "a.txt:1:") {
		t.Errorf("search should still work, got: %s", content)
	}
}

func TestRipgrep_ProbeCarriesNoConfig(t *testing.T) {
	// rg does not run --pre for --version, so the hook-based check cannot
	// see whether the probe passes --no-config. A fake rg records the argv
	// the probe actually used instead.
	argv := filepath.Join(t.TempDir(), "argv")
	fake := filepath.Join(t.TempDir(), "rg")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + argv + "\necho 'ripgrep 0.0.0-fake'\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(ripgrepPathEnv, fake)
	resetRipgrepProbe()
	t.Cleanup(resetRipgrepProbe)
	if !rgAvailable() {
		t.Fatal("fake rg should pass the probe")
	}
	got, err := os.ReadFile(argv)
	if err != nil {
		t.Fatal(err)
	}
	if !contains("\n"+string(got), "\n--no-config\n") {
		t.Fatalf("probe must pass --no-config; argv was: %q", got)
	}
}

func TestRipgrep_RelativeOverrideIsRejected(t *testing.T) {
	// A relative DEEPAI_RG_PATH is refused outright and does not fall
	// through to a rg on PATH.
	t.Setenv(ripgrepPathEnv, "just-rg")
	resetRipgrepProbe()
	t.Cleanup(resetRipgrepProbe)
	if rgAvailable() {
		t.Fatal("relative override must disable ripgrep, not resolve on PATH")
	}
}

func TestRipgrep_OverrideDoesNotFallThroughToPath(t *testing.T) {
	// An absolute override that fails the probe disables ripgrep even when
	// a real rg exists on PATH.
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("ripgrep not installed")
	}
	t.Setenv(ripgrepPathEnv, "/nonexistent/rg")
	resetRipgrepProbe()
	t.Cleanup(resetRipgrepProbe)
	if rgAvailable() {
		t.Fatal("a failing override must not fall through to PATH")
	}
}

// --- known differences, pinned --------------------------------------------

func TestRipgrep_OrderIsPathSortNotWalkOrder(t *testing.T) {
	// WalkDir finishes a directory's subtree before its sibling files, so
	// "a/b/x" precedes "a.txt" there; a path sort puts "a.txt" first. This
	// pins that the ripgrep backend uses the path sort, so nobody later
	// assumes the two orders can be reconciled by sorting.
	forceRipgrepBackend(t)
	root := createTestTree(t, map[string]string{
		"a/b/deep.txt": "needle",
		"a.txt":        "needle",
	})
	_, got, err := runGrep(t, context.Background(), map[string]any{"pattern": "needle", "path": root})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("want 2, got %+v", got)
	}
	if base := filepath.Base(got[0].File); base != "a.txt" {
		t.Errorf("ripgrep backend sorts by path: want a.txt first, got %s", base)
	}
}

func TestRipgrep_SkipListsStayInSync(t *testing.T) {
	// ripgrepSkipDirs is derived from globSkipDir, so the two cannot drift
	// apart by construction. What can still go wrong is a candidate list that
	// fails to offer globSkipDir a newly added directory, which would leave
	// it out of rg's exclusions. So every name globSkipDir accepts is checked
	// against what rg is actually told, through a real search.
	forceRipgrepBackend(t)
	for _, dir := range ripgrepSkipDirs {
		if !globSkipDir(dir) {
			t.Errorf("ripgrepSkipDirs lists %q, which globSkipDir does not skip", dir)
		}
	}
	// The names globSkipDir knows that the candidate list must have offered.
	for _, dir := range []string{".git", "node_modules", "vendor", "__pycache__", ".zig-cache", "zig-out", "target"} {
		if !globSkipDir(dir) {
			continue
		}
		root := t.TempDir()
		inner := filepath.Join(root, dir)
		if err := os.MkdirAll(inner, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(inner, "x.txt"), []byte("needle\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		content, _, err := runGrep(t, context.Background(), map[string]any{"pattern": "needle", "path": root})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(content, "needle") {
			t.Errorf("a directory globSkipDir skips (%q) was searched by the rg backend: %s", dir, content)
		}
	}
}

// --- review regressions: each pins a defect a reviewer found ---

func TestRipgrep_FiltersBeforeLimit(t *testing.T) {
	// The file filters must run before a match is counted against limit, not
	// after. Counting first filled the budget with hits the filters were
	// about to drop: with enough .txt hits ahead of the only .go one, a
	// type=go search never reached the .go file and reported "No matches
	// found.".
	//
	// The event stream is produced by a fake, not by a tree of files: rg's
	// output order is not path order (measured: in a 600-file tree the .go
	// file came out 526th), so file names cannot place the irrelevant hits
	// first. A tree-based version of this test passed by luck, with the .go
	// hit landing inside the budget, and could not tell the fixed code from
	// the broken one.
	skipShellOnWindows(t)
	root := fallbackRoot(t)
	const irrelevant = 50 + ripgrepOverfetch + 50 // well past the parser's limit
	var sb strings.Builder
	sb.WriteString("i=0\nwhile [ $i -lt " + strconv.Itoa(irrelevant) + " ]; do printf '%s\\n' \"{\\\"type\\\":\\\"match\\\",\\\"data\\\":{\\\"path\\\":{\\\"text\\\":\\\"$RG_TEST_ROOT/f$i.txt\\\"},\\\"line_number\\\":1,\\\"lines\\\":{\\\"text\\\":\\\"needle\\\\n\\\"}}}\"; i=$((i+1)); done\n")
	sb.WriteString("printf '%s\\n' '" + inRootEvent(root, "z.go", "needle", 1) + "'; exit 0")
	t.Setenv("RG_TEST_ROOT", root)
	fakeRipgrep(t, sb.String())
	matches, err := searchDirRipgrep(context.Background(), root, "needle", ripgrepOptions{
		extFilter:  typeToExts("go"),
		maxResults: 50,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 || filepath.Base(matches[0].File) != "z.go" {
		t.Fatalf("type=go must find the .go hit that arrives after %d .txt hits; got %d: %+v", irrelevant, len(matches), matches)
	}
}

func TestRipgrep_RelativeRootStaysRelative(t *testing.T) {
	// The Go walk echoes the root as the caller wrote it, so a relative root
	// yields relative paths. rg is given the absolute root, and the result
	// used to be handed back that way: every line of a default path="."
	// search carried the whole workspace prefix, and on macOS the /var ->
	// /private/var spelling on top of it.
	base := t.TempDir()
	sub := filepath.Join(base, "proj", "pkg", "tools")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "a.go"), []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(wd) })
	if err := os.Chdir(filepath.Join(base, "proj")); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{".", "pkg/tools"} {
		forceRipgrepBackend(t)
		rgContent, rgMatches, err := runGrep(t, context.Background(), map[string]any{"pattern": "needle", "path": rel})
		if err != nil {
			t.Fatalf("path=%q rg backend: %v", rel, err)
		}
		forceGoBackend(t)
		goContent, goMatches, err := runGrep(t, context.Background(), map[string]any{"pattern": "needle", "path": rel})
		if err != nil {
			t.Fatalf("path=%q go backend: %v", rel, err)
		}
		if rgContent != goContent {
			t.Errorf("path=%q: text differs\n rg: %q\n go: %q", rel, rgContent, goContent)
		}
		if len(rgMatches) != 1 || filepath.IsAbs(rgMatches[0].File) {
			t.Errorf("path=%q: rg paths must stay relative, got %+v", rel, rgMatches)
		}
		if len(goMatches) != 1 {
			t.Fatalf("path=%q: go backend matches = %+v", rel, goMatches)
		}
		if rgMatches[0].File != goMatches[0].File {
			t.Errorf("path=%q: File differs rg=%q go=%q", rel, rgMatches[0].File, goMatches[0].File)
		}
	}
}

func TestRipgrep_NonUTF8LineKeepsBytes(t *testing.T) {
	// A match line that is not valid UTF-8 arrives as lines.bytes instead of
	// lines.text. The text was read unconditionally, so the model got an
	// empty line and no hint that anything was dropped.
	forceRipgrepBackend(t)
	root := t.TempDir()
	body := append([]byte("needle caf"), 0xe9) // Latin-1 é, invalid as UTF-8
	body = append(body, '\n')
	if err := os.WriteFile(filepath.Join(root, "a.txt"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	_, rgMatches, err := runGrep(t, context.Background(), map[string]any{"pattern": "needle", "path": root})
	if err != nil {
		t.Fatal(err)
	}
	forceGoBackend(t)
	_, goMatches, err := runGrep(t, context.Background(), map[string]any{"pattern": "needle", "path": root})
	if err != nil {
		t.Fatal(err)
	}
	if len(goMatches) != 1 {
		t.Fatalf("go backend: want 1 match, got %+v", goMatches)
	}
	if len(rgMatches) != 1 {
		t.Fatalf("rg backend: want 1 match, got %+v", rgMatches)
	}
	if rgMatches[0].Content != goMatches[0].Content {
		t.Fatalf("line bytes differ\n rg: %q\n go: %q", rgMatches[0].Content, goMatches[0].Content)
	}
	if rgMatches[0].Content == "" {
		t.Fatal("rg backend returned an empty line for a non-UTF-8 match")
	}
}

func TestRipgrepFallback_OutputOverCapReturnsPromptly(t *testing.T) {
	// Two defects in one shape. The cap is on the stream size, so a fake rg
	// that never stops writing must trip it. And once the parser refuses the
	// stream, the caller must not sit on a rg that still has a pipe full of
	// output to write: that used to wait for the full search timeout.
	//
	// The fake reports paths under the search root, passed in through the
	// environment. With a path outside the root the parser skips the line and
	// never counts its bytes, so an earlier version of this fake ($PWD, the
	// test process's working directory) never reached the cap at all. The
	// log's reason is asserted for the same reason: several paths fall back,
	// and only one of them is the cap.
	skipShellOnWindows(t)
	root := fallbackRoot(t)
	t.Setenv("RG_TEST_ROOT", root)
	fakeRipgrep(t, `i=0; while :; do printf '%s\n' "{\"type\":\"match\",\"data\":{\"path\":{\"text\":\"$RG_TEST_ROOT/x.txt\"},\"line_number\":$i,\"lines\":{\"text\":\"needle\\n\"}}}"; i=$((i+1)); done`)
	logs := captureLogs(t)
	start := time.Now()
	content, _, err := runGrep(t, context.Background(), map[string]any{"pattern": "needle", "path": root})
	if err != nil {
		t.Fatal(err)
	}
	if el := time.Since(start); el > 10*time.Second {
		t.Fatalf("an over-cap stream must end the rg search promptly, took %v", el)
	}
	if !strings.Contains(content, "a.txt:1:") {
		t.Fatalf("expected the go backend after the cap was exceeded, got: %s", content)
	}
	if out := logs.String(); !strings.Contains(out, "fell back to the Go walk") || !strings.Contains(out, "output exceeded the cap") {
		t.Fatalf("the fallback must be the one for exceeding the cap, got: %q", out)
	}
}

func TestRipgrepFallback_PathOutsideRootIsDropped(t *testing.T) {
	// rg was pointed at absRoot, so a reported path outside it is not a
	// match this search owns. Handing it through would put a foreign file in
	// the read gate under a path the model never asked to search. It is one
	// bad line, so it is dropped and the valid hits are kept.
	//
	// The valid line is there so the test can tell "the foreign hit was
	// dropped" from "the search fell back and the Go walk happened to return
	// only in-root hits". printf for the reason given in the empty-path test.
	skipShellOnWindows(t)
	root := fallbackRoot(t)
	fakeRipgrep(t, `printf '%s\n' '{"type":"match","data":{"path":{"text":"/etc/passwd"},"line_number":1,"lines":{"text":"needle\n"}}}'; printf '%s\n' '`+inRootEvent(root, "a.txt", "needle", 1)+`'; exit 0`)
	logs := captureLogs(t)
	matches, err := searchDirRipgrep(context.Background(), root, "needle", ripgrepOptions{maxResults: 50})
	if err != nil {
		t.Fatalf("a path outside the root must not fail the search: %v", err)
	}
	if len(matches) != 1 || filepath.Base(matches[0].File) != "a.txt" {
		t.Fatalf("want only the in-root hit; got %+v", matches)
	}
	if out := logs.String(); strings.Contains(out, "fell back") {
		t.Fatalf("no fallback is expected for an out-of-root path; log: %q", out)
	}
}
