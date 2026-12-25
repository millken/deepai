package builtin

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/millken/deepai/pkg/models"
)

type grepMatch struct {
	File    string `json:"file"`
	Line    int    `json:"line"`
	Content string `json:"content"`
}

func GrepHandler(ctx context.Context, call models.ToolCall) (models.ToolResult, error) {
	args := call.Arguments
	pattern, _ := args["pattern"].(string)
	if strings.TrimSpace(pattern) == "" {
		// Backward-compatible alias: some model/tooling stacks use query.
		pattern, _ = args["query"].(string)
	}
	if strings.TrimSpace(pattern) == "" {
		return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("pattern is required")
	}

	path, _ := args["path"].(string)
	if strings.TrimSpace(path) == "" {
		path = "."
	}
	path, anchored := anchorToWorkDir(ctx, path)

	caseInsensitive := false
	if v, ok := args["case_insensitive"].(bool); ok {
		caseInsensitive = v
	}

	var extFilter map[string]bool
	if typeArg, ok := args["type"].(string); ok && strings.TrimSpace(typeArg) != "" {
		extFilter = typeToExts(strings.TrimSpace(typeArg))
	}

	// glob as fallback for custom patterns
	var globPatterns []string
	if globArg, ok := args["glob"].(string); ok && strings.TrimSpace(globArg) != "" {
		globPatterns = []string{strings.TrimSpace(globArg)}
	}

	maxResults := GrepMaxResults
	if v, ok := args["max_results"].(float64); ok && int(v) > 0 {
		maxResults = int(v)
	}

	// max_matches_per_file caps how many matches one file may contribute, so a
	// single large file cannot consume the whole max_results budget (and with
	// context lines, the whole context window).
	maxPerFile := 0
	if v, ok := args["max_matches_per_file"].(float64); ok && int(v) > 0 {
		maxPerFile = int(v)
	}

	contextLines := 0
	if v, ok := args["context"].(float64); ok && int(v) > 0 {
		contextLines = int(v)
	}

	includeHidden, _ := args["include_hidden"].(bool)
	filesOnly, _ := args["files_only"].(bool)

	re, err := compileGrepPattern(pattern, caseInsensitive)
	if err != nil {
		return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("invalid pattern: %w", err)
	}

	// Support searching a single file directly
	info, statErr := os.Stat(path)
	if statErr != nil {
		return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("stat failed: %w", statErr)
	}
	var matches []grepMatch
	if !info.IsDir() {
		limit := maxResults
		if maxPerFile > 0 && maxPerFile < limit {
			limit = maxPerFile
		}
		fileMatches, ferr := searchFile(path, re, limit)
		if ferr != nil {
			return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("search failed: %w", ferr)
		}
		matches = fileMatches
	} else {
		matches, err = rgSearchDirOrWalk(ctx, path, re, extFilter, globPatterns, maxResults, maxPerFile, includeHidden)
		if err != nil {
			return models.ToolResult{CallID: call.ID, ToolName: call.Name}, err
		}
	}
	if err != nil {
		return models.ToolResult{CallID: call.ID, ToolName: call.Name}, err
	}

	if len(matches) == 0 {
		return models.ToolResult{
			CallID:   call.ID,
			ToolName: call.Name,
			Content:  "No matches found.",
		}, nil
	}

	// A file:line:hash: hit hands the model the file's own line text and a
	// real hash, so per the edit_file contract it satisfies the read gate
	// without a read_file. files_only names files without text and does not.
	if !filesOnly {
		stamped := make(map[string]bool, len(matches))
		for _, m := range matches {
			if stamped[m.File] {
				continue
			}
			stamped[m.File] = true
			stampTrackedFileFresh(ctx, m.File)
		}
	}

	var b strings.Builder
	displayMatches := displayGrepMatches(ctx, matches, anchored)
	if filesOnly {
		counts := make(map[string]int)
		var files []string
		for _, m := range displayMatches {
			if _, seen := counts[m.File]; !seen {
				files = append(files, m.File)
			}
			counts[m.File]++
		}
		for _, f := range files {
			unit := "matches"
			if counts[f] == 1 {
				unit = "match"
			}
			fmt.Fprintf(&b, "%s (%d %s)\n", f, counts[f], unit)
		}
	} else if contextLines > 0 {
		// Group matches by file and render with context lines
		renderMatchesWithContext(&b, matches, contextLines, func(p string) string {
			shown := displayVirtualPath(ctx, p)
			if anchored {
				shown = relativizeToWorkDir(ctx, shown)
			}
			return shown
		})
	} else {
		for _, m := range displayMatches {
			fmt.Fprintf(&b, "%s:%d: %s\n", m.File, m.Line, m.Content)
		}
	}

	truncated := ""
	if len(matches) == maxResults {
		truncated = fmt.Sprintf("\n(results capped at %d; refine the pattern or raise max_results for more)", maxResults)
	}

	data := map[string]any{
		"matches":     displayMatches,
		"returned":    len(matches),
		"truncated":   len(matches) == maxResults,
		"max_results": maxResults,
		"context":     contextLines,
	}
	if maxPerFile > 0 {
		data["max_matches_per_file"] = maxPerFile
	}
	return models.ToolResult{
		CallID:   call.ID,
		ToolName: call.Name,
		Content:  b.String() + truncated,
		Data:     data,
	}, nil
}

func compileGrepPattern(pattern string, caseInsensitive bool) (*regexp.Regexp, error) {
	flags := ""
	if caseInsensitive {
		flags = "(?i)"
	}
	return regexp.Compile(flags + pattern)
}

func searchDir(ctx context.Context, root string, re *regexp.Regexp, extFilter map[string]bool, globPatterns []string, maxResults int, maxPerFile int, includeHidden bool) ([]grepMatch, error) {
	var matches []grepMatch

	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err != nil {
			return nil
		}
		if len(matches) >= maxResults {
			return filepath.SkipDir
		}

		// Skip hidden / vendor dirs unless explicitly opted in.
		if d.IsDir() && path != root {
			name := d.Name()
			if !includeHidden && (globSkipDir(name) || strings.HasPrefix(name, ".")) {
				return filepath.SkipDir
			}
			return nil
		}

		// Skip binary-ish files; skip dotfiles unless include_hidden is set.
		if !includeHidden && strings.HasPrefix(d.Name(), ".") {
			return nil
		}
		// Extension is a cheap pre-filter; the content sniff below catches
		// what it cannot — anything extensionless or unlisted (.bin, .class,
		// .pyc, .jar, .ttf, .pack, a compiled binary named "deepai").
		if isBinaryExt(filepath.Ext(d.Name())) {
			return nil
		}
		if isBinaryFile(path) {
			return nil
		}

		if len(extFilter) > 0 {
			if !extFilter[filepath.Ext(path)] {
				return nil
			}
		}

		if len(globPatterns) > 0 {
			matched := false
			for _, gp := range globPatterns {
				if gm, _ := filepath.Match(gp, d.Name()); gm {
					matched = true
					break
				}
			}
			if !matched {
				return nil
			}
		}

		fileLimit := maxResults - len(matches)
		if maxPerFile > 0 && maxPerFile < fileLimit {
			fileLimit = maxPerFile
		}
		fileMatches, err := searchFile(path, re, fileLimit)
		if err != nil {
			return nil
		}
		matches = append(matches, fileMatches...)
		return nil
	})

	return matches, err
}

func searchFile(path string, re *regexp.Regexp, limit int) ([]grepMatch, error) {
	lines, err := readFileLines(path)
	if err != nil {
		return nil, err
	}

	var matches []grepMatch
	for i, line := range lines {
		if re.MatchString(line) {
			matches = append(matches, grepMatch{
				File:    path,
				Line:    i + 1,
				Content: line,
			})
			if len(matches) >= limit {
				break
			}
		}
	}
	return matches, nil
}

// renderMatchesWithContext groups matches by file and renders surrounding lines.
func renderMatchesWithContext(b *strings.Builder, matches []grepMatch, contextLines int, displayPath func(string) string) {
	type fileRequest struct {
		path    string
		matches []grepMatch
	}

	// Group by file preserving order
	var files []fileRequest
	byFile := map[string]*fileRequest{}
	for _, m := range matches {
		fr, ok := byFile[m.File]
		if !ok {
			files = append(files, fileRequest{path: m.File})
			fr = &files[len(files)-1]
			byFile[m.File] = fr
		}
		fr.matches = append(fr.matches, m)
	}

	for i, fr := range files {
		if i > 0 {
			b.WriteString("--\n")
		}
		lines, err := readFileLines(fr.path)
		if err != nil {
			for _, m := range fr.matches {
				fmt.Fprintf(b, "%s:%d: %s\n", m.File, m.Line, m.Content)
			}
			continue
		}

		// Collect all line numbers to show (match + context), preserving order
		show := map[int]bool{}
		for _, m := range fr.matches {
			for ln := m.Line - contextLines; ln <= m.Line+contextLines; ln++ {
				if ln >= 1 && ln <= len(lines) {
					show[ln] = true
				}
			}
		}

		prev := 0
		for ln := 1; ln <= len(lines); ln++ {
			if !show[ln] {
				continue
			}
			if prev > 0 && ln > prev+1 {
				b.WriteString("...\n")
			}
			shownPath := fr.path
			if displayPath != nil {
				shownPath = displayPath(fr.path)
			}
			fmt.Fprintf(b, "%s:%d: %s\n", shownPath, ln, lines[ln-1])
			prev = ln
		}
	}
}

func displayGrepMatches(ctx context.Context, matches []grepMatch, anchored bool) []grepMatch {
	if len(matches) == 0 {
		return nil
	}
	out := make([]grepMatch, len(matches))
	for i, match := range matches {
		shown := displayVirtualPath(ctx, match.File)
		if anchored {
			shown = relativizeToWorkDir(ctx, shown)
		}
		out[i] = grepMatch{
			File:    shown,
			Line:    match.Line,
			Content: match.Content,
		}
	}
	return out
}

// readFileLines splits a file the same way read_file and edit_file do
// (splitFileLines): a trailing newline does not open a phantom empty last
// line. Before hashline this used a bare strings.Split, and a pattern that
// can match the empty string would report a line number the other tools do
// not recognize.
func readFileLines(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return splitFileLines(string(data)), nil
}

// binarySniffBytes is how much of a file's head is inspected for binary
// content. Matches git's own heuristic window.
const binarySniffBytes = 8000

// isBinaryContent reports whether data looks like a binary blob rather than
// text, using git's rule: a NUL byte within the sniffed head.
//
// Deliberately NOT "invalid UTF-8" or "many high bytes" — this codebase and
// the files it edits are full of CJK comments and emoji, which are high-bit
// UTF-8 and must never be misclassified. NUL is the discriminator that costs
// no false positives on real text.
//
// The bound is a real limit, not an oversight: a file whose first NUL appears
// past binarySniffBytes reads as text. That is the same trade git makes, and
// it keeps the check O(1) on a multi-gigabyte file.
func isBinaryContent(data []byte) bool {
	head := data
	if len(head) > binarySniffBytes {
		head = head[:binarySniffBytes]
	}
	for _, b := range head {
		if b == 0 {
			return true
		}
	}
	return false
}

// isBinaryFile sniffs a file's head without reading the whole thing — the
// point of the check is to avoid pulling a 79 MB executable into memory (and
// then into the model's context) in the first place.
func isBinaryFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, binarySniffBytes)
	n, err := f.Read(buf)
	if n <= 0 || (err != nil && err != io.EOF) {
		return false
	}
	return isBinaryContent(buf[:n])
}

// isBinaryExt returns true for file extensions that should be skipped.
func isBinaryExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".png", ".jpg", ".jpeg", ".gif", ".bmp", ".ico", ".webp",
		".zip", ".tar", ".gz", ".bz2", ".xz", ".zst",
		".pdf", ".doc", ".docx", ".xls", ".xlsx", ".ppt", ".pptx",
		".exe", ".dll", ".so", ".dylib", ".a", ".o",
		".wasm", ".sqlite", ".db",
		".mp3", ".mp4", ".wav", ".avi", ".mov", ".mkv", ".flv":
		return true
	}
	return false
}

func GrepTool() models.Tool {
	return models.Tool{
		Name:         "grep",
		Description:  "Search file contents by regex pattern. Returns file:line: content entries. Skips binary files and hidden directories (.git, node_modules, vendor).",
		Groups:       []string{"builtin", "file_ops"},
		ParallelSafe: true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern":              map[string]any{"type": "string", "description": "Regex pattern to search for"},
				"query":                map[string]any{"type": "string", "description": "Alias of pattern (deprecated)"},
				"path":                 map[string]any{"type": "string", "description": "Directory or file to search in (default: current directory)"},
				"type":                 map[string]any{"type": "string", "description": "Filter by file type: go, py, js, ts, java, rust, c, cpp, rb, php, rs, sql, sh, html, css, json, yaml, xml, md, proto"},
				"glob":                 map[string]any{"type": "string", "description": "Filter files by glob pattern (e.g. *.txt). Use 'type' instead for common languages."},
				"case_insensitive":     map[string]any{"type": "boolean", "description": "Case-insensitive search (default: false)"},
				"include_hidden":       map[string]any{"type": "boolean", "description": "Search inside .git/.github/vendor/node_modules/__pycache__/.zig-cache/zig-out/target and dotfiles"},
				"context":              map[string]any{"type": "number", "description": "Number of context lines before and after each match (default: 0)"},
				"files_only":           map[string]any{"type": "boolean", "description": "List only matching files with per-file match counts instead of every line (like grep -l); context is ignored"},
				"max_results":          map[string]any{"type": "number", "description": "Maximum number of results (default: 50)"},
				"max_matches_per_file": map[string]any{"type": "number", "description": "Maximum matches contributed by any single file (default: unlimited); keeps one large file from consuming max_results or flooding context with context lines"},
			},
		},
		Handler: GrepHandler,
	}
}

// typeToExts maps a ripgrep-style type name to a set of file extensions.
func typeToExts(typ string) map[string]bool {
	m := map[string][]string{
		"go":    {".go"},
		"py":    {".py", ".pyi", ".pyw"},
		"js":    {".js", ".mjs", ".cjs"},
		"ts":    {".ts", ".tsx", ".mts", ".cts"},
		"java":  {".java"},
		"rust":  {".rs"},
		"rs":    {".rs"},
		"c":     {".c", ".h"},
		"cpp":   {".cpp", ".cc", ".cxx", ".hpp", ".hh", ".hxx"},
		"rb":    {".rb"},
		"php":   {".php"},
		"sql":   {".sql"},
		"sh":    {".sh", ".bash"},
		"html":  {".html", ".htm"},
		"css":   {".css", ".scss", ".less"},
		"json":  {".json"},
		"yaml":  {".yaml", ".yml"},
		"xml":   {".xml"},
		"md":    {".md", ".mdx"},
		"proto": {".proto"},
	}
	exts, ok := m[strings.ToLower(typ)]
	if !ok {
		return nil
	}
	s := make(map[string]bool, len(exts))
	for _, e := range exts {
		s[e] = true
	}
	return s
}
