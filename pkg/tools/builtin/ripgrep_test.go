package builtin

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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

// fakeRipgrep writes an executable shell script that answers the probe and
// then behaves however body says for a search. body is the script run for
// any argv other than --version.
func fakeRipgrep(t *testing.T, body string) string {
	t.Helper()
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
		{"pattern": "alpha", "type": "txt"},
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
	if _, err := rgSearchDirOrWalk(context.Background(), t.TempDir(), re, nil, nil, 50, false); err != nil {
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
	// search must go to the Go walk; a fake rg that would return a bogus
	// match proves it was not consulted.
	fakeRipgrep(t, `echo '{"type":"match","data":{"path":{"text":"BOGUS"},"line_number":1,"lines":{"text":"glob\n"}}}'; exit 0`)
	root := createTestTree(t, map[string]string{"a.txt": "glob\n"})
	re := regexp.MustCompile("glob")
	got, err := rgSearchDirOrWalk(context.Background(), root, re, nil, []string{"*.txt"}, 50, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range got {
		if strings.Contains(m.File, "BOGUS") {
			t.Fatalf("glob filter must not be forwarded to rg; got %+v", got)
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

func TestRipgrepFallback_SpawnFails(t *testing.T) {
	// Passes the probe, then is made unrunnable before the search.
	root := fallbackRoot(t)
	path := fakeRipgrep(t, "exit 1")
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

func TestRipgrepFallback_EmptyPathInMatchEvent(t *testing.T) {
	fakeRipgrep(t, `echo '{"type":"match","data":{"path":{"text":""},"line_number":1,"lines":{"text":"x\n"}}}'; exit 0`)
	content, _, err := runGrep(t, context.Background(), map[string]any{"pattern": "needle", "path": fallbackRoot(t)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, "a.txt:1:") {
		t.Fatalf("expected the go backend on an empty path, got: %s", content)
	}
}

func TestRipgrepFallback_ContextCancelled(t *testing.T) {
	// The search timeout and caller cancellation share one check; this
	// drives the cancellation side of it without waiting on the constant.
	root := fallbackRoot(t)
	fakeRipgrep(t, "sleep 30")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
		close(done)
	}()
	start := time.Now()
	content, _, err := runGrep(t, ctx, map[string]any{"pattern": "needle", "path": root})
	<-done
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, "a.txt:1:") {
		t.Fatalf("expected the go backend after cancellation, got: %s", content)
	}
	if el := time.Since(start); el > 10*time.Second {
		t.Fatalf("cancellation did not end the rg search promptly: %v", el)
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
	// ripgrepSkipDirs is a copy of globSkipDir's list by necessity. When the
	// two lists are merged into one this test goes away with the copy.
	var goList []string
	for _, name := range []string{".git", "node_modules", "vendor", "__pycache__", ".zig-cache", "zig-out", "target"} {
		if globSkipDir(name) {
			goList = append(goList, name)
		}
	}
	if strings.Join(goList, ",") != strings.Join(ripgrepSkipDirs, ",") {
		t.Errorf("ripgrepSkipDirs drifted from globSkipDir:\n go: %v\n rg: %v", goList, ripgrepSkipDirs)
	}
}
