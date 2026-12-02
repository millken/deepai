package builtin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/millken/deepai/pkg/models"
)

func TestEditFile_MultiHunkCRLFWhitespaceTolerant(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "sample.go")
	orig := "func a() {\r\n\tvalue := 1\r\n}\r\n\r\nfunc b() {\r\n\tcount := 2\r\n}\r\n"
	if err := os.WriteFile(p, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}

	// Spaces instead of tabs trigger whitespace-tolerant matching (>= 8 trimmed
	// chars), and the first replacement introduces 12 LF newlines (> len("\tvalue := 1")),
	// exercising the case where conformLineEndings expands LF -> CRLF.
	res, err := EditFileHandler(context.Background(), models.ToolCall{
		ID:   "e1",
		Name: "edit_file",
		Arguments: map[string]any{
			"path": p,
			"edits": []any{
				map[string]any{
					"old_string": "    value := 1",
					"new_string": "\ta := 1\n\tb := 2\n\tc := 3\n\td := 4\n\te := 5\n\tf := 6\n\tg := 7\n\th := 8\n\ti := 9\n\tj := 10\n\tk := 11\n\tl := 12\n\tm := 13",
				},
				map[string]any{
					"old_string": "    count := 2",
					"new_string": "\tcount := 20",
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("EditFileHandler: %v", err)
	}
	if !strings.Contains(res.Content, "whitespace-tolerant match") {
		t.Errorf("Content = %q, want whitespace-tolerant note", res.Content)
	}

	gotBytes, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	want := "func a() {\r\n\ta := 1\r\n\tb := 2\r\n\tc := 3\r\n\td := 4\r\n\te := 5\r\n\tf := 6\r\n\tg := 7\r\n\th := 8\r\n\ti := 9\r\n\tj := 10\r\n\tk := 11\r\n\tl := 12\r\n\tm := 13\r\n}\r\n\r\nfunc b() {\r\n\tcount := 20\r\n}\r\n"
	if string(gotBytes) != want {
		t.Fatalf("rewritten file =\n%q\nwant\n%q", string(gotBytes), want)
	}

	hunks, ok := res.Data["hunks"].([]map[string]any)
	if !ok || len(hunks) != 2 {
		t.Fatalf("Data[hunks] = %#v, want 2 hunks", res.Data["hunks"])
	}
	if hunks[0]["start_line"] != 2 || hunks[1]["start_line"] != 6 {
		t.Errorf("hunk start_lines = (%v, %v), want (2, 6)", hunks[0]["start_line"], hunks[1]["start_line"])
	}
}

func TestEditFile_MultiHunkLineWindowDisambiguates(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "dup.go")
	orig := "func first() error {\n\treturn nil\n}\n\nfunc second() error {\n\treturn nil\n}\n"
	if err := os.WriteFile(p, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := EditFileHandler(context.Background(), models.ToolCall{
		ID:   "e2",
		Name: "edit_file",
		Arguments: map[string]any{
			"path": p,
			"edits": []any{
				map[string]any{
					"old_string": "\treturn nil",
					"new_string": "\treturn errFirst",
					"start_line": float64(1),
					"end_line":   float64(3),
				},
				map[string]any{
					"old_string": "\treturn nil",
					"new_string": "\treturn errSecond",
					"start_line": float64(5),
					"end_line":   float64(7),
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("EditFileHandler: %v", err)
	}

	got, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	want := "func first() error {\n\treturn errFirst\n}\n\nfunc second() error {\n\treturn errSecond\n}\n"
	if string(got) != want {
		t.Fatalf("got:\n%s\nwant:\n%s", string(got), want)
	}
}

func TestEditFile_MultiHunkRejectsOverlapAtomically(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "overlap.txt")
	orig := "alpha\nbeta\ngamma\n"
	if err := os.WriteFile(p, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := EditFileHandler(context.Background(), models.ToolCall{
		ID:   "e3",
		Name: "edit_file",
		Arguments: map[string]any{
			"path": p,
			"edits": []any{
				map[string]any{"old_string": "alpha\nbeta", "new_string": "A\nB"},
				map[string]any{"old_string": "beta\ngamma", "new_string": "B2\nG"},
			},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "overlap") {
		t.Fatalf("err = %v, want overlap rejection", err)
	}

	got, _ := os.ReadFile(p)
	if string(got) != orig {
		t.Fatalf("file was modified despite failed atomic edit: %q", string(got))
	}
}
