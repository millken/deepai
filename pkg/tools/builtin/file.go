// Package builtin provides the built-in file and shell-oriented tools.
package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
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
	gateBytes := data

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
	rawRequested := lineNumbersSet && !withLineNumbers
	text := string(data)
	lines := splitFileLines(text)

	if startLine > 0 || endLine > 0 {
		total := len(lines)
		if total == 0 {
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
		if rawRequested {
			raw := strings.Join(selected, "\n")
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

	limitArg, hasLimit := args["limit"].(float64)
	hasLimit = hasLimit && limitArg > 0
	full, _ := args["full"].(bool)
	if ReadFileOutlineThreshold > 0 && !full && !hasLimit &&
		len(lines) > ReadFileOutlineThreshold && extToLang(filepath.Ext(path)) != "" {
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
	if err := tools.CheckWritePath(tools.WriteRootFromContext(ctx), path); err != nil {
		return models.ToolResult{CallID: call.ID, ToolName: call.Name}, err
	}
	content, ok := args["content"].(string)
	if !ok {
		return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("content is required")
	}
	appendMode, _ := args["append"].(bool)

	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return models.ToolResult{CallID: call.ID, ToolName: call.Name}, fmt.Errorf("mkdir failed: %w", err)
	}
	perm := filePerm(path, 0644)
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

// stampTrackedFile records the file's state as the model just saw it.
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
// holding whole-file bytes.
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

// GlobMaxResults is the default cap on paths returned by one glob call.
const GlobMaxResults = 1000

const globWalkSafetyCap = 100_000

type globTruncatedResult struct {
	Matches   []string `json:"matches"`
	Total     int      `json:"total"`
	Truncated bool     `json:"truncated"`
	Note      string   `json:"note"`
}

func globSkipDir(name string) bool {
	switch name {
	case ".git", "node_modules", "vendor", "__pycache__", ".zig-cache", "zig-out", "target":
		return true
	}
	return false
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
	includeHidden, _ := args["include_hidden"].(bool)
	maxResults := GlobMaxResults
	if v := argPositiveInt(args["max_results"]); v > 0 {
		maxResults = v
	}

	dirListing := strings.TrimSpace(pattern) == ""
	if dirListing {
		if strings.TrimSpace(root) == "" {
			root = "."
		}
		pattern = "*"
	}
	// Resolve virtual paths and ~ first without applying WorkDir, then join
	// relative pattern onto root, and finally anchor relative paths to WorkDir.
	pattern = expandHomePath(tools.ResolveVirtualPath(ctx, pattern))
	if strings.TrimSpace(root) != "" {
		root = expandHomePath(tools.ResolveVirtualPath(ctx, root))
		if !filepath.IsAbs(pattern) {
			pattern = filepath.Join(root, pattern)
		}
	}
	anchored := false
	if wd := tools.WorkDirFromContext(ctx); wd != "" {
		if !filepath.IsAbs(pattern) {
			pattern = filepath.Join(wd, pattern)
			anchored = true
		}
		if dirListing && !filepath.IsAbs(root) {
			root = filepath.Join(wd, root)
			anchored = true
		}
	}

	var matches []string
	var walkCapped bool
	var err error
	if strings.Contains(pattern, "**") {
		baseRoot, patSegs := splitGlobBase(pattern)
		err = filepath.WalkDir(baseRoot, func(p string, d os.DirEntry, werr error) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if werr != nil {
				return nil
			}
			if d.IsDir() {
				if p != baseRoot && !includeHidden && (globSkipDir(d.Name()) || strings.HasPrefix(d.Name(), ".")) {
					return filepath.SkipDir
				}
				return nil
			}
			if !includeHidden && strings.HasPrefix(d.Name(), ".") {
				return nil
			}
			rel, rerr := filepath.Rel(baseRoot, p)
			if rerr != nil {
				return nil
			}
			pathSegs := strings.Split(filepath.ToSlash(rel), "/")
			if matchGlobSegments(patSegs, pathSegs) {
				if len(matches) >= globWalkSafetyCap {
					walkCapped = true
					return fs.SkipAll
				}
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
				if !includeHidden && strings.HasPrefix(name, ".") {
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
		m := displayVirtualPath(ctx, match)
		if anchored {
			m = relativizeToWorkDir(ctx, m)
		}
		matches[i] = m
	}
	// Sort the full match set before slicing so truncation drops the true
	// lexical tail rather than whichever subtrees WalkDir visited last.
	sort.Strings(matches)
	total := len(matches)
	truncated := walkCapped || total > maxResults
	if len(matches) > maxResults {
		matches = matches[:maxResults]
	}
	if matches == nil {
		matches = []string{}
	}

	// Data stays nil so run_code's dataOrContentJSON parses Content directly;
	// when truncated, Content is a valid JSON object carrying both the capped
	// slice and the notice so neither the model nor JSON.parse misses the cap.
	if truncated {
		note := fmt.Sprintf("results capped at %d of %d matches; narrow root/pattern or raise max_results", len(matches), total)
		if walkCapped {
			note = fmt.Sprintf("results capped at %d of %d+ matches; narrow root/pattern", len(matches), total)
		}
		data, _ := json.Marshal(globTruncatedResult{
			Matches:   matches,
			Total:     total,
			Truncated: true,
			Note:      note,
		})
		return models.ToolResult{CallID: call.ID, ToolName: call.Name, Content: string(data)}, nil
	}

	data, _ := json.Marshal(matches)
	return models.ToolResult{CallID: call.ID, ToolName: call.Name, Content: string(data)}, nil
}

func splitGlobBase(pattern string) (string, []string) {
	slashed := filepath.ToSlash(pattern)
	rawSegs := strings.Split(slashed, "/")
	splitIdx := len(rawSegs)
	for i, seg := range rawSegs {
		if strings.ContainsAny(seg, "*?[") {
			splitIdx = i
			break
		}
	}
	prefix := strings.Join(rawSegs[:splitIdx], "/")
	var baseRoot string
	switch {
	case prefix == "" && strings.HasPrefix(slashed, "/"):
		baseRoot = "/"
	case prefix == "":
		baseRoot = "."
	default:
		baseRoot = filepath.FromSlash(prefix)
	}
	var patSegs []string
	for _, seg := range rawSegs[splitIdx:] {
		if seg == "" {
			continue
		}
		if seg == "**" && len(patSegs) > 0 && patSegs[len(patSegs)-1] == "**" {
			continue
		}
		patSegs = append(patSegs, seg)
	}
	if len(patSegs) == 0 {
		patSegs = []string{"**"}
	}
	return baseRoot, patSegs
}

func matchGlobSegments(patSegs, pathSegs []string) bool {
	for len(patSegs) > 0 {
		if patSegs[0] == "**" {
			if len(patSegs) == 1 {
				return true
			}
			for i := 0; i <= len(pathSegs); i++ {
				if matchGlobSegments(patSegs[1:], pathSegs[i:]) {
					return true
				}
			}
			return false
		}
		if len(pathSegs) == 0 {
			return false
		}
		ok, err := filepath.Match(patSegs[0], pathSegs[0])
		if err != nil || !ok {
			return false
		}
		patSegs = patSegs[1:]
		pathSegs = pathSegs[1:]
	}
	return len(pathSegs) == 0
}

func GlobTool() models.Tool {
	return models.Tool{
		Name:         "glob",
		Description:  "List directory entries or find files matching a glob pattern (e.g. '*.go', '**/*.go'). Omit pattern to list root/path (defaults to '.'). Recursive '**' skips dotfiles and .git/node_modules/vendor/__pycache__/.zig-cache/zig-out/target unless include_hidden=true. Returns a JSON array of paths, or {matches, total, truncated, note} when results exceed max_results (default 1000).",
		Groups:       []string{"builtin", "file_ops"},
		ParallelSafe: true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern":        map[string]any{"type": "string", "description": "Glob pattern (e.g. '*.go', '**/*.go'; defaults to '*' when omitted)"},
				"root":           map[string]any{"type": "string", "description": "Root directory for relative patterns or directory listing (defaults to '.')"},
				"path":           map[string]any{"type": "string", "description": "Alias of root"},
				"include_hidden": map[string]any{"type": "boolean", "description": "Include dotfiles and .git/node_modules/vendor/__pycache__/.zig-cache/zig-out/target directories (default: false)"},
				"max_results":    map[string]any{"type": "number", "description": "Maximum paths to return before truncating (default: 1000)"},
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

func anchorToWorkDir(ctx context.Context, path string) (string, bool) {
	resolved := expandHomePath(tools.ResolveVirtualPath(ctx, path))
	if resolved != "" && !filepath.IsAbs(resolved) {
		if wd := tools.WorkDirFromContext(ctx); wd != "" {
			return filepath.Join(wd, resolved), true
		}
	}
	return resolved, false
}

func relativizeToWorkDir(ctx context.Context, path string) string {
	wd := tools.WorkDirFromContext(ctx)
	if wd == "" || !filepath.IsAbs(path) {
		return path
	}
	rel, err := filepath.Rel(wd, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return path
	}
	return rel
}

func resolveReadablePath(ctx context.Context, path string) string {
	resolved, _ := anchorToWorkDir(ctx, path)
	return resolved
}

func resolveWritablePath(ctx context.Context, path string) string {
	resolved, _ := anchorToWorkDir(ctx, path)
	return resolved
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
