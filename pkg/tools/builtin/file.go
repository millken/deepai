// Package builtin provides the built-in file and shell-oriented tools.
package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/tools"
)

func ReadFileHandler(ctx context.Context, call models.ToolCall) (models.ToolResult, error) {
	args := call.Arguments
	path, _ := args["path"].(string)
	if strings.TrimSpace(path) == "" {
		if p, ok := args["file_path"].(string); ok {
			path = p
		}
	}
	if strings.TrimSpace(path) == "" {
		if p, ok := args["filePath"].(string); ok {
			path = p
		}
	}
	if strings.TrimSpace(path) == "" {
		return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("path is required")
	}
	path = resolveReadablePath(ctx, path)

	data, err := os.ReadFile(path)
	if err != nil {
		return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("read failed: %w", err)
	}
	// gateBytes holds the whole-file bytes this read observed; the limit
	// branch below re-slices data to a prefix, but the gate fingerprints
	// entire files.
	gateBytes := data

	// Binary content must never reach the model: this repo's own bin/deepai is
	// 79 MB with no extension, and reading it would blow the context window on
	// bytes that are useless as text. Reported as a normal result rather than
	// an error — it is a complete, final answer about the file, so the model
	// moves on instead of retrying.
	if isBinaryContent(data) {
		return models.ToolResult{
			CallID:   call.ID,
			ToolName: call.Name,
			Content: fmt.Sprintf("[binary file: %d bytes, contents not shown. read_file only returns text; use bash with a suitable tool (file, xxd, strings) to inspect it.]",
				len(data)),
			Data: map[string]any{"binary": true, "bytes": len(data)},
		}, nil
	}

	startLine, _ := args["start_line"].(float64)
	endLine, _ := args["end_line"].(float64)
	withLineNumbers, lineNumbersSet := args["line_numbers"].(bool)
	// Numbered output is the default everywhere, not just in range mode:
	// a whole-file read that returned raw text left the model with no hashes
	// for that file, so every follow-up edit had to fall back to restating
	// old_string. line_numbers=false is the way out when a raw span is what
	// is wanted.
	rawRequested := lineNumbersSet && !withLineNumbers
	text := string(data)
	lines := splitFileLines(text)

	// Line-range slicing takes precedence over byte limit; line numbers are
	// implicitly enabled when a range is requested so the AI can refer back to
	// specific lines for follow-up edits.
	if startLine > 0 || endLine > 0 {
		total := len(lines)
		if total == 0 {
			// Empty file: the empty text IS the whole file, so this read saw
			// everything there is to edit.
			stampTrackedFile(ctx, path, gateBytes)
			return models.ToolResult{CallID: call.ID, ToolName: call.Name, Content: ""}, nil
		}
		s := int(startLine)
		e := int(endLine)
		if s <= 0 {
			s = 1
		}
		if e <= 0 || e > total {
			e = total
		}
		if startLine > 0 && endLine > 0 && s > e {
			s, e = e, s
		}
		if s < 1 {
			s = 1
		}
		if e > total {
			e = total
		}
		if s > total {
			return models.ToolResult{CallID: call.ID, ToolName: call.Name, Content: ""}, nil
		}
		if s > e {
			return models.ToolResult{CallID: call.ID, ToolName: call.Name, Content: ""}, nil
		}
		selected := lines[s-1 : e]
		// Range mode renders line numbers by default so follow-up edits can
		// reference exact positions, but line_numbers=false returns the raw span
		// — the numbers are otherwise pasted straight into edit_file's old_string
		// and can never match the file.
		if rawRequested {
			raw := strings.Join(selected, "\n")
			// Terminate the span only where the file itself does. Inventing a
			// final newline on a file that lacks one makes the span unmatchable
			// when it is pasted into edit_file's old_string — which is the whole
			// reason this mode exists.
			if e < total || strings.HasSuffix(text, "\n") {
				raw += "\n"
			}
			stampTrackedFile(ctx, path, gateBytes)
			return models.ToolResult{CallID: call.ID, ToolName: call.Name, Content: raw}, nil
		}
		var b strings.Builder
		width := numWidth(e)
		for i, ln := range selected {
			writeNumberedLine(&b, width, s+i, ln)
		}
		stampTrackedFile(ctx, path, gateBytes)
		return models.ToolResult{CallID: call.ID, ToolName: call.Name, Content: b.String()}, nil
	}

	// T2a structural outline: a large CODE file read without a range, byte
	// limit, or full=true returns head + symbol signatures + tail instead of
	// full content. Restricted to extensions with a symbol extractor — for
	// non-code files (CSV, YAML, wordlists) an outline is silent data loss, so
	// they keep the original full-content behavior. limit=0 counts as "no
	// limit" (matching the limit branch below), not as an outline bypass.
	limitArg, hasLimit := args["limit"].(float64)
	hasLimit = hasLimit && limitArg > 0
	full, _ := args["full"].(bool)
	if ReadFileOutlineThreshold > 0 && !full && !hasLimit &&
		len(lines) > ReadFileOutlineThreshold && extToLang(filepath.Ext(path)) != "" {
		// No read-gate stamp on this branch or the binary one above: neither
		// hands the model the file's editable body, so the file stays unedited
		// until a real range/full read.
		return models.ToolResult{
			CallID:   call.ID,
			ToolName: call.Name,
			Content:  buildFileOutline(lines, filepath.Ext(path)),
		}, nil
	}

	if hasLimit && int(limitArg) < len(data) {
		data = data[:int(limitArg)]
		text = string(data)
		lines = splitFileLines(text)
	}

	if !rawRequested {
		if len(lines) == 0 {
			// Empty file: the empty text IS the whole file, so this read saw
			// everything there is to edit.
			stampTrackedFile(ctx, path, gateBytes)
			return models.ToolResult{CallID: call.ID, ToolName: call.Name, Content: ""}, nil
		}
		width := numWidth(len(lines))
		var b strings.Builder
		for i, ln := range lines {
			writeNumberedLine(&b, width, i+1, ln)
		}
		stampTrackedFile(ctx, path, gateBytes)
		return models.ToolResult{CallID: call.ID, ToolName: call.Name, Content: b.String()}, nil
	}

	stampTrackedFile(ctx, path, gateBytes)
	return models.ToolResult{CallID: call.ID, ToolName: call.Name, Content: string(data)}, nil
}

func splitFileLines(text string) []string {
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	if strings.HasSuffix(text, "\n") {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// numWidth returns the number of decimal digits required to display n.
func numWidth(n int) int {
	if n <= 0 {
		return 1
	}
	w := 0
	for n > 0 {
		w++
		n /= 10
	}
	return w
}

func WriteFileHandler(ctx context.Context, call models.ToolCall) (models.ToolResult, error) {
	args := call.Arguments
	path, ok := args["path"].(string)
	if !ok || strings.TrimSpace(path) == "" {
		return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("path is required")
	}
	displayPath := strings.TrimSpace(path)
	path = resolveWritablePath(ctx, path)
	content, ok := args["content"].(string)
	if !ok {
		return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("content is required")
	}
	appendMode, _ := args["append"].(bool)

	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("mkdir failed: %w", err)
	}
	perm := filePerm(path, 0644)
	// start_line is the 1-based file line where the written content begins.
	// Overwrite starts at line 1; append starts after the file's existing lines.
	startLine := 1
	if appendMode {
		if existing, rerr := os.ReadFile(path); rerr == nil {
			startLine = 1 + strings.Count(string(existing), "\n")
		}
		file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, perm)
		if err != nil {
			return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("open failed: %w", err)
		}
		defer file.Close()
		if _, err := file.WriteString(content); err != nil {
			return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("append failed: %w", err)
		}
		// Append wrote only a tail; no whole-file bytes exist at this site.
		stampTrackedFileFresh(ctx, path)
	} else if err := os.WriteFile(path, []byte(content), perm); err != nil {
		return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("write failed: %w", err)
	} else {
		stampTrackedFile(ctx, path, []byte(content))
	}

	return models.ToolResult{
		CallID:   call.ID,
		ToolName: call.Name,
		Content:  fmt.Sprintf("Written %d bytes to %s", len(content), displayPath),
		Data:     map[string]any{"start_line": startLine},
	}, nil
}

// stampTrackedFile records the file's state as the model just saw it. data
// is the content the CALLER itself read or wrote — its fingerprint is the
// gate's reference, never recomputed from a fresh read here, which would
// observe a different moment than the Stat below.
func stampTrackedFile(ctx context.Context, path string, data []byte) {
	tracker := tools.ReadTrackerFromContext(ctx)
	if tracker == nil {
		return
	}
	if info, err := os.Stat(path); err == nil {
		tracker.Record(path, info, tools.ContentSum(data))
	}
}

// stampTrackedFileFresh is for call sites that satisfied the gate without
// holding whole-file bytes (grep hands the model line hashes; append writes
// just a tail): one fresh read, outside any tracker lock, per successful
// tool call.
func stampTrackedFileFresh(ctx context.Context, path string) {
	tracker := tools.ReadTrackerFromContext(ctx)
	if tracker == nil {
		return
	}
	sum := ""
	if data, err := os.ReadFile(path); err == nil {
		sum = tools.ContentSum(data)
	}
	if info, err := os.Stat(path); err == nil {
		tracker.Record(path, info, sum)
	}
}

func globSkipDir(name string) bool {
	return name == ".git" || name == "node_modules" || name == "vendor"
}

func GlobHandler(ctx context.Context, call models.ToolCall) (models.ToolResult, error) {
	args := call.Arguments
	pattern, _ := args["pattern"].(string)
	root, _ := args["root"].(string)
	if strings.TrimSpace(root) == "" {
		if p, ok := args["path"].(string); ok && strings.TrimSpace(p) != "" {
			root = p
		}
	}
	dirListing := strings.TrimSpace(pattern) == ""
	if dirListing {
		if strings.TrimSpace(root) == "" {
			return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("pattern or root is required")
		}
		pattern = "*"
	}
	pattern = resolveReadablePath(ctx, pattern)
	if strings.TrimSpace(root) != "" {
		root = resolveReadablePath(ctx, root)
		if !filepath.IsAbs(pattern) {
			pattern = filepath.Join(root, pattern)
		}
	}

	var matches []string
	var err error
	if strings.Contains(pattern, "**") {
		slashed := filepath.ToSlash(pattern)
		before, after, _ := strings.Cut(slashed, "**")
		baseRoot := filepath.FromSlash(strings.TrimSuffix(before, "/"))
		if baseRoot == "" {
			baseRoot = "."
		}
		suffix := strings.TrimPrefix(after, "/")
		if suffix == "" {
			suffix = "*"
		}
		suffixSegs := strings.Count(suffix, "/")
		err = filepath.WalkDir(baseRoot, func(p string, d os.DirEntry, werr error) error {
			if werr != nil {
				return nil
			}
			if d.IsDir() {
				if p != baseRoot && (globSkipDir(d.Name()) || strings.HasPrefix(d.Name(), ".")) {
					return filepath.SkipDir
				}
				return nil
			}
			if suffixSegs == 0 {
				if ok, merr := filepath.Match(suffix, filepath.Base(p)); merr == nil && ok {
					matches = append(matches, p)
				}
				return nil
			}
			rel, rerr := filepath.Rel(baseRoot, p)
			if rerr != nil {
				return nil
			}
			parts := strings.Split(filepath.ToSlash(rel), "/")
			if len(parts) <= suffixSegs {
				return nil
			}
			tail := strings.Join(parts[len(parts)-(suffixSegs+1):], "/")
			if ok, merr := filepath.Match(suffix, tail); merr == nil && ok {
				matches = append(matches, p)
			}
			return nil
		})
	} else if dirListing {
		entries, rerr := os.ReadDir(root)
		if rerr != nil {
			err = rerr
		} else {
			for _, e := range entries {
				name := e.Name()
				if globSkipDir(name) || strings.HasPrefix(name, ".") {
					continue
				}
				matches = append(matches, filepath.Join(root, name))
			}
		}
	} else {
		matches, err = filepath.Glob(pattern)
	}
	if err != nil {
		return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("glob failed: %w", err)
	}

	for i, match := range matches {
		matches[i] = displayVirtualPath(ctx, match)
	}
	data, _ := json.Marshal(matches)
	return models.ToolResult{CallID: call.ID, ToolName: call.Name, Content: string(data)}, nil
}

func GlobTool() models.Tool {
	return models.Tool{
		Name:         "glob",
		Description:  "List directory entries or find files matching a glob pattern (e.g. '*.go', '**/*.go'). Omit pattern with root/path to list a directory.",
		Groups:       []string{"builtin", "file_ops"},
		ParallelSafe: true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern": map[string]any{"type": "string", "description": "Glob pattern (e.g. '*.go', '**/*.go'; defaults to '*' when root/path is given)"},
				"root":    map[string]any{"type": "string", "description": "Root directory for relative patterns or directory listing"},
				"path":    map[string]any{"type": "string", "description": "Alias of root"},
			},
		},
		Handler: GlobHandler,
	}
}

func ReadFileTool() models.Tool {
	return models.Tool{
		Name:         "read_file",
		Description:  "Read a file's contents. Optional start_line/end_line (1-based, inclusive) restrict to a range; numbered output prefixes each line with its 1-based line number and a TAB (on by default; pass line_numbers=false for raw text). Very large files return a structural outline (head + symbol signatures with line numbers + tail); pass full=true or a start_line/end_line range to get exact content.",
		Groups:       []string{"builtin", "file_ops"},
		ParallelSafe: true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":         map[string]any{"type": "string", "description": "File path to read"},
				"file_path":    map[string]any{"type": "string", "description": "Alias of path (deprecated)"},
				"filePath":     map[string]any{"type": "string", "description": "Alias of path (deprecated)"},
				"start_line":   map[string]any{"type": "number", "description": "1-based inclusive start line; enables line-range mode"},
				"end_line":     map[string]any{"type": "number", "description": "1-based inclusive end line; pairs with start_line"},
				"line_numbers": map[string]any{"type": "boolean", "description": "Prefix each line with its 1-based line number and a TAB (on by default; pass false for raw text)"},
				"limit":        map[string]any{"type": "number", "description": "Maximum bytes to read (ignored when range is set)"},
				"full":         map[string]any{"type": "boolean", "description": "Force full content for large files instead of the structural outline"},
			},
		},
		Handler: ReadFileHandler,
	}
}

func WriteFileTool() models.Tool {
	return models.Tool{
		Name:        "write_file",
		Description: "Write content to a file, creating parent directories as needed.",
		Groups:      []string{"builtin", "file_ops"},
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":    map[string]any{"type": "string", "description": "File path to write"},
				"content": map[string]any{"type": "string", "description": "Content to write"},
				"append":  map[string]any{"type": "boolean", "description": "Append instead of overwrite"},
			},
			"required": []any{"path", "content"},
		},
		Handler: WriteFileHandler,
	}
}

// FileTools returns all file operation tools.
func FileTools() []models.Tool {
	return []models.Tool{
		ReadFileTool(),
		WriteFileTool(),
		EditFileTool(),
		GlobTool(),
		GrepTool(),
		CodeMapTool(),
	}
}

func resolveReadablePath(ctx context.Context, path string) string {
	return expandHomePath(tools.ResolveVirtualPath(ctx, path))
}

func resolveWritablePath(ctx context.Context, path string) string {
	return expandHomePath(tools.ResolveVirtualPath(ctx, path))
}

func expandHomePath(path string) string {
	path = strings.TrimSpace(path)
	if path == "~" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return home
		}
		return path
	}
	if strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, path[2:])
		}
	}
	return path
}

func displayVirtualPath(ctx context.Context, path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return path
	}
	if virtual := displayVirtualUserDataPath(ctx, path); virtual != "" {
		return virtual
	}
	return path
}

func displayVirtualUserDataPath(ctx context.Context, path string) string {
	threadID := tools.ThreadIDFromContext(ctx)
	if threadID == "" {
		return ""
	}
	root := strings.TrimSpace(os.Getenv("DEEPAI_DATA_ROOT"))
	if root == "" {
		root = filepath.Join(os.TempDir(), "deepai-go-data")
	}
	userDataRoot := filepath.Join(root, "threads", threadID, "user-data")
	return displayVirtualPathFromRoot(path, userDataRoot, "/mnt/user-data")
}

func displayVirtualPathFromRoot(path, root, virtualRoot string) string {
	cleanPath := filepath.Clean(path)
	cleanRoot := filepath.Clean(root)
	rel, err := filepath.Rel(cleanRoot, cleanPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return ""
	}
	if rel == "." {
		return virtualRoot
	}
	return virtualRoot + "/" + filepath.ToSlash(rel)
}
