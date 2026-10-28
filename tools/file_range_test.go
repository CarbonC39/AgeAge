package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ageage/security"
)

func TestFileReadByteModePagesSingleLinePast64K(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "large.txt")
	content := strings.Repeat("a", 80_000) + "tail"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	tool := &FileReadTool{Security: security.NewChecker(dir, nil, nil, nil)}
	got, err := tool.Execute(context.Background(), json.RawMessage(`{"path":"`+path+`","start_byte":70000,"max_bytes":16}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, strings.Repeat("a", 16)) || !strings.Contains(got, "[Bytes 70000-70016; next start_byte: 70016]") {
		t.Fatalf("unexpected byte page: %q", got)
	}
}

func TestReadTextByteRangeUnicodeBoundaries(t *testing.T) {
	ctx := context.Background()
	content := "Aé🙂Z"
	// Starting at byte 2 splits é, so leading continuation bytes are skipped.
	got, err := ReadTextByteRange(ctx, strings.NewReader(content), 2, 6)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, "🙂Z") || !strings.Contains(got, "[Bytes 3-8; next start_byte: 8]") {
		t.Fatalf("unexpected Unicode page: %q", got)
	}
	got, err = ReadTextByteRange(ctx, strings.NewReader(content), 0, 4)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, "Aé") || !strings.Contains(got, "[Bytes 0-3; next start_byte: 3]") {
		t.Fatalf("trailing partial rune not trimmed: %q", got)
	}
}

func TestReadTextByteRangeProgressWhenLimitIsSmallerThanRune(t *testing.T) {
	got, err := ReadTextByteRange(context.Background(), strings.NewReader("界界"), 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, "界") || !strings.Contains(got, "[Bytes 0-3; next start_byte: 3]") {
		t.Fatalf("page failed to advance on a multibyte rune: %q", got)
	}
}

func TestReadTextByteRangeRejectsBinarySlice(t *testing.T) {
	if _, err := ReadTextByteRange(context.Background(), strings.NewReader("text\xfftail"), 0, 16); err == nil {
		t.Fatal("expected invalid UTF-8 slice error")
	}
	if _, err := ReadTextByteRange(context.Background(), strings.NewReader("hello\x00world"), 0, 16); err == nil {
		t.Fatal("expected NUL/control binary data error")
	}
}

func TestFileReadByteRangeValidationAndPresence(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "text.txt")
	if err := os.WriteFile(path, []byte("zero"), 0o600); err != nil {
		t.Fatal(err)
	}
	tool := &FileReadTool{Security: security.NewChecker(dir, nil, nil, nil)}
	// Explicit start_byte=0 selects byte mode.
	got, err := tool.Execute(context.Background(), json.RawMessage(`{"path":"`+path+`","start_byte":0}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "[Bytes 0-4; next start_byte: 4]") {
		t.Fatalf("byte zero not honored: %q", got)
	}
	for _, args := range []string{
		`{"path":"` + path + `","start_byte":0,"start_line":1}`,
		`{"path":"` + path + `","start_byte":-1}`,
		`{"path":"` + path + `","max_bytes":0}`,
		`{"path":"` + path + `","max_bytes":65537}`,
	} {
		if _, err := tool.Execute(context.Background(), json.RawMessage(args)); err == nil {
			t.Fatalf("expected validation error for %s", args)
		}
	}
	ctx := WithFileByteRange(context.Background(), 12, 99)
	start, max, ok := FileByteRange(ctx)
	if !ok || start != 12 || max != 99 {
		t.Fatalf("context range=(%d,%d,%v)", start, max, ok)
	}
}

func TestFileReadByteRangePermissionDenied(t *testing.T) {
	dir := t.TempDir()
	other := t.TempDir()
	path := filepath.Join(other, "secret.txt")
	if err := os.WriteFile(path, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	tool := &FileReadTool{Security: security.NewChecker(dir, nil, nil, nil)}
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"path":"`+path+`","start_byte":0}`)); err == nil {
		t.Fatal("expected access denial")
	}
}

func TestFileReadByteRangeIsPassedToResourceReader(t *testing.T) {
	tool := &FileReadTool{ResourceReader: func(ctx context.Context, _ string, startLine, endLine int) (Result, bool, error) {
		start, max, ok := FileByteRange(ctx)
		if !ok || start != 42 || max != 99 || startLine != 0 || endLine != 0 {
			t.Errorf("resource range=(%d,%d,%v), lines=(%d,%d)", start, max, ok, startLine, endLine)
		}
		return Result{Text: "resource page"}, true, nil
	}}
	got, err := tool.Execute(context.Background(), json.RawMessage(`{"path":"attachment:att-test","start_byte":42,"max_bytes":99}`))
	if err != nil {
		t.Fatal(err)
	}
	if got != "resource page" {
		t.Fatalf("resource result=%q", got)
	}
}
