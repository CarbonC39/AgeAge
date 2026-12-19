package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	stdpath "path"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"ageage/internal/docs"
	"ageage/internal/policy"
	"ageage/internal/store"
)

type FileReadOptions struct {
	Roots         *RootSet
	Store         *store.Store
	BudgetBytes   int
	Vision        bool
	MaxImageBytes int64
	Converter     *Converter
}

type fileReadArgs struct {
	Path      string `json:"path"`
	Mode      string `json:"mode"`
	StartLine int64  `json:"start_line"`
	LineCount int    `json:"line_count"`
	StartByte *int64 `json:"start_byte"`
	MaxBytes  int    `json:"max_bytes"`
}

const attachmentPrefix = "attachment:"

func virtualDoc(roots *RootSet, raw string) (string, bool) {
	cleaned := stdpath.Clean(filepath.ToSlash(raw))
	if name, ok := strings.CutPrefix(cleaned, docs.Prefix); ok {
		return name, true
	}
	if cleaned == strings.TrimSuffix(docs.Prefix, "/") {
		return "", true
	}
	if roots == nil || roots.workDir == "" {
		return "", false
	}
	rootDocs := stdpath.Clean(filepath.ToSlash(filepath.Join(roots.workDir, ".ageage", "docs")))
	if cleaned == rootDocs {
		return "", true
	}
	return strings.CutPrefix(cleaned, rootDocs+"/")
}

func NewFileRead(options FileReadOptions) policy.Tool {
	meta := readMeta("file_read")
	parameters := object(schema{
		"path": described("File path or staged attachment reference.", nonempty()), "mode": described("Read by numbered lines or byte offsets.", choice("line", "byte")),
		"start_line": described("One-based line number for this page.", integer(1, 1<<53-1)), "line_count": described("Maximum lines to return.", integer(1, 1000)),
		"start_byte": described("Zero-based byte offset for this page.", integer(0, 1<<53-1)), "max_bytes": described("Maximum bytes in this page.", integer(1, maxReadBytes)),
	}, "path")
	return classifiedTool[fileReadArgs]{
		tool: tool[fileReadArgs]{meta, "Read a local file, runtime document, or session attachment.", parameters,
			func(ctx context.Context, args fileReadArgs) (policy.ToolResult, error) {
				return options.read(ctx, args)
			}},
		classify: func(args fileReadArgs) (policy.ActionInfo, error) {
			if name, ok := virtualDoc(options.Roots, args.Path); ok {
				if _, exists := docs.Read(name); exists {
					return action(meta, "document", docs.Prefix+name, docs.Prefix+name), nil
				}
			}
			return classifyPath(meta, options.Roots, "read", args.Path, false, true, "")
		},
	}
}

type openedInput struct {
	file       *os.File
	info       os.FileInfo
	path, name string
	mediaType  string
	staged     bool
}

func openInput(ctx context.Context, roots *RootSet, storage *store.Store, path string) (openedInput, error) {
	if ref, ok := strings.CutPrefix(path, attachmentPrefix); ok {
		if !validAttachment(ref) {
			return openedInput{}, fail(policy.InvalidArgs, "Invalid attachment reference.")
		}
		session := ScopeFromContext(ctx).SessionID
		if storage == nil || session == "" {
			return openedInput{}, fail(policy.PermissionDenied, "Attachments require an active session and staging store.")
		}
		file, meta, err := storage.OpenStaged(ctx, session, ref)
		if err != nil {
			return openedInput{}, err
		}
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() {
			file.Close()
			return openedInput{}, fail(policy.PermissionDenied, "The attachment must be a regular file.")
		}
		return openedInput{file: file, info: info, name: meta.Filename, path: meta.Path, mediaType: meta.MIME, staged: true}, nil
	}
	p, err := roots.file(path, false)
	if err != nil {
		return openedInput{}, err
	}
	defer p.root.Close()
	file, info, err := p.open()
	return openedInput{file: file, info: info, path: p.path, name: p.name}, err
}

func validAttachment(ref string) bool {
	suffix, ok := strings.CutPrefix(ref, "att-")
	if !ok || suffix == "" {
		return false
	}
	for _, ch := range suffix {
		if !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-", ch) {
			return false
		}
	}
	return true
}

func (o FileReadOptions) read(ctx context.Context, args fileReadArgs) (policy.ToolResult, error) {
	if name, virtual := virtualDoc(o.Roots, args.Path); virtual {
		doc, ok := docs.Read(name)
		if !ok {
			return policy.ToolResult{}, fail(policy.NotFound, "Runtime document not found. Available: "+strings.Join(docs.Paths(), ", "))
		}
		return o.textPage(ctx, strings.NewReader(doc), int64(len(doc)), args)
	}
	input, err := openInput(ctx, o.Roots, o.Store, args.Path)
	if err != nil {
		return policy.ToolResult{}, err
	}
	defer input.file.Close()
	mediaType, err := sniff(input.file)
	if err != nil {
		return policy.ToolResult{}, err
	}
	extension := o.Converter.extension(input, mediaType)
	var result policy.ToolResult
	switch {
	case isVisionImage(mediaType) && o.Vision:
		limit := o.MaxImageBytes
		if limit <= 0 {
			limit = 10 << 20
		}
		if input.info.Size() > limit {
			return policy.ToolResult{}, fail("limit_exceeded", fmt.Sprintf("Image size is %d bytes and the limit is %d bytes.", input.info.Size(), limit))
		}
		data, err := readBounded(input.file, limit)
		if err != nil {
			return policy.ToolResult{}, err
		}
		result = policy.ToolResult{Text: "Image loaded.", Parts: []policy.ImagePart{{MIMEType: mediaType, Data: data}}}
	case extension != "":
		converted, err := o.Converter.convert(ctx, input, extension)
		if err != nil {
			return policy.ToolResult{}, err
		}
		result, err = o.textPage(ctx, strings.NewReader(converted), int64(len(converted)), args)
		if err != nil {
			return policy.ToolResult{}, err
		}
	case strings.HasPrefix(mediaType, "text/"):
		result, err = o.textPage(ctx, input.file, input.info.Size(), args)
		if err != nil {
			return policy.ToolResult{}, err
		}
	default:
		return policy.ToolResult{}, &policy.ErrorEnvelope{
			Category: policy.InvalidArgs, Message: fmt.Sprintf("Cannot read %s as text.", mediaType),
			Hint: "Configure a converter for this extension or enable vision for supported images.",
		}
	}
	if !input.staged {
		o.Roots.mtime.RecordRead(ScopeFromContext(ctx).SessionID, input.path, input.info.ModTime())
	}
	return result, nil
}

func (o FileReadOptions) textPage(ctx context.Context, reader io.ReadSeeker, total int64, args fileReadArgs) (policy.ToolResult, error) {
	budget := o.BudgetBytes
	if budget <= 0 || budget > maxReadBytes {
		budget = maxReadBytes
	}
	if args.MaxBytes > 0 {
		budget = min(budget, args.MaxBytes)
	}
	if args.Mode == "byte" || (args.Mode == "" && (args.StartByte != nil || (args.MaxBytes > 0 && args.StartLine == 0 && args.LineCount == 0))) {
		var start int64
		if args.StartByte != nil {
			start = *args.StartByte
		}
		page, err := readBytePage(reader, start, total, budget)
		if err != nil {
			return policy.ToolResult{}, err
		}
		return policy.ToolResult{Text: fmt.Sprintf("eof=%t total_bytes=%d next_start_byte=%d\n%s", page.eof, total, page.next, page.body)}, nil
	}
	count := args.LineCount
	if count == 0 {
		count = defaultReadLines
	}
	page, err := readLinePage(ctx, reader, max(1, args.StartLine), count, budget)
	if err != nil {
		return policy.ToolResult{}, err
	}
	return policy.ToolResult{Text: fmt.Sprintf("eof=%t total_bytes=%d next_line=%d\n%s", page.eof, total, page.next, page.body)}, nil
}

func sniff(file io.ReadSeeker) (string, error) {
	var sample [512]byte
	n, err := io.ReadFull(file, sample[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return "", err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	mediaType, _, _ := strings.Cut(http.DetectContentType(sample[:n]), ";")
	if mediaType == "application/octet-stream" && !strings.ContainsRune(string(sample[:n]), 0) {
		text := sample[:n]
		for len(text) > 0 {
			if !utf8.FullRune(text) && n == len(sample) {
				break
			}
			r, size := utf8.DecodeRune(text)
			if r == utf8.RuneError && size == 1 {
				return mediaType, nil
			}
			text = text[size:]
		}
		return "text/plain", nil
	}
	return mediaType, nil
}

func isVisionImage(mediaType string) bool {
	switch mediaType {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return true
	}
	return false
}

func readBounded(reader io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = fail("limit_exceeded", fmt.Sprintf("Input exceeds the %d-byte limit.", limit))
	}
	return data, err
}

func classifyPath(meta policy.ToolMeta, roots *RootSet, key, path string, write, attachment bool, summary string) (policy.ActionInfo, error) {
	if ref, ok := strings.CutPrefix(path, attachmentPrefix); attachment && ok {
		if !validAttachment(ref) {
			return policy.ActionInfo{}, fail(policy.InvalidArgs, "Invalid attachment reference.")
		}
		return action(meta, key, path, path), nil
	}
	resolved, _, err := roots.resolve(path, write)
	if err != nil {
		return policy.ActionInfo{}, err
	}
	if summary == "" {
		summary = resolved
	}
	return action(meta, key, resolved, summary), nil
}

type fileWriteArgs struct {
	Path, Content string
}

func NewFileWrite(roots *RootSet) policy.Tool {
	meta := policy.ToolMeta{Name: "file_write", Idempotent: true, Risk: policy.Medium}
	return classifiedTool[fileWriteArgs]{
		tool: tool[fileWriteArgs]{meta, "Atomically replace the contents of a writable file.",
			object(schema{"path": described("File path or staged attachment reference.", nonempty()), "content": described("Text to write.", str())}, "path", "content"),
			func(ctx context.Context, args fileWriteArgs) (policy.ToolResult, error) {
				return mutateFile(ctx, roots, args.Path, false, func(_ string) (string, string, error) {
					return args.Content, fmt.Sprintf("Wrote %d bytes.", len(args.Content)), nil
				})
			}},
		classify: func(args fileWriteArgs) (policy.ActionInfo, error) {
			return classifyPath(meta, roots, "write", args.Path, true, false,
				fmt.Sprintf("Write %d bytes to %s", len(args.Content), args.Path))
		},
	}
}

type fileEditArgs struct {
	Path       string `json:"path"`
	OldText    string `json:"old_text"`
	NewText    string `json:"new_text"`
	ReplaceAll bool   `json:"replace_all"`
}

func NewFileEdit(roots *RootSet) policy.Tool {
	meta := policy.ToolMeta{Name: "file_edit", Risk: policy.Medium}
	return classifiedTool[fileEditArgs]{
		tool: tool[fileEditArgs]{meta, "Replace an exact match in a writable file and return surrounding lines.",
			object(schema{"path": described("File path or staged attachment reference.", nonempty()), "old_text": described("Exact text to replace.", nonempty()), "new_text": described("Replacement text.", str()), "replace_all": described("Replace every occurrence of the matching text.", boolean())}, "path", "old_text", "new_text"),
			func(ctx context.Context, args fileEditArgs) (policy.ToolResult, error) {
				return mutateFile(ctx, roots, args.Path, true, func(old string) (string, string, error) {
					return editText(ctx, old, args)
				})
			}},
		classify: func(args fileEditArgs) (policy.ActionInfo, error) {
			key := "replace_one"
			if args.ReplaceAll {
				key = "replace_all"
			}
			return classifyPath(meta, roots, key, args.Path, true, false, "")
		},
	}
}

func mutateFile(ctx context.Context, roots *RootSet, path string, edit bool, replace func(string) (string, string, error)) (policy.ToolResult, error) {
	p, err := roots.file(path, true)
	if err != nil {
		return policy.ToolResult{}, err
	}
	defer p.root.Close()
	roots.writeMu.Lock()
	defer roots.writeMu.Unlock()
	before, err := p.stat()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return policy.ToolResult{}, err
	}
	var mtime time.Time
	if before != nil {
		mtime = before.ModTime()
	}
	session := ScopeFromContext(ctx).SessionID
	if err := roots.mtime.CheckUnchanged(session, p.path, mtime); err != nil {
		return policy.ToolResult{}, err
	}
	if edit && before == nil {
		return policy.ToolResult{}, err
	}
	var old string
	if edit {
		file, info, err := p.open()
		if err != nil {
			return policy.ToolResult{}, err
		}
		data, err := readBounded(file, 32<<20)
		file.Close()
		if err != nil {
			return policy.ToolResult{}, err
		}
		if !os.SameFile(before, info) || !mtime.Equal(info.ModTime()) {
			return policy.ToolResult{}, changedFile(p.path)
		}
		if !utf8.Valid(data) {
			return policy.ToolResult{}, fail(policy.InvalidArgs, "The file contains invalid UTF-8.")
		}
		old = string(data)
	}
	content, text, err := replace(old)
	if err != nil {
		return policy.ToolResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return policy.ToolResult{}, err
	}
	mtime, err = p.write(content, before)
	if err != nil {
		return policy.ToolResult{}, err
	}
	roots.mtime.RecordRead(session, p.path, mtime)
	return policy.ToolResult{Text: text}, nil
}

func editText(ctx context.Context, old string, args fileEditArgs) (string, string, error) {
	var lines []int
	line, offset := 1, 0
	count := strings.Count(old, args.OldText)
	if count == 0 {
		return "", "", fail(policy.NotFound, "No exact match found. Matching lines: [].")
	}
	for offset < len(old) && (!args.ReplaceAll || len(lines) == 0) {
		at := strings.Index(old[offset:], args.OldText)
		if at < 0 {
			break
		}
		line += strings.Count(old[offset:offset+at], "\n")
		lines = append(lines, line)
		if count == 1 {
			break
		}
		offset += at + len(args.OldText)
		line += strings.Count(args.OldText, "\n")
	}
	if !args.ReplaceAll && count > 1 {
		return "", "", retry(policy.Conflict, fmt.Sprintf("Found %d matches on lines %v. Use a unique match or set replace_all.", count, lines))
	}
	updated := strings.ReplaceAll(old, args.OldText, args.NewText)
	start := max(1, lines[0]-2)
	page, err := readLinePage(ctx, strings.NewReader(updated), int64(start), 5+min(20, strings.Count(args.NewText, "\n")), 4096)
	if err != nil {
		var envelope *policy.ErrorEnvelope
		if errors.As(err, &envelope) && envelope.Category == "limit_exceeded" {
			page.body = fmt.Sprintf("%d: [Line exceeds the context budget.]", start)
		} else {
			return "", "", err
		}
	}
	return updated, fmt.Sprintf("Replaced %d occurrence(s).\n%s", count, page.body), nil
}

// IsVirtualDoc matches paths strictly belonging to the embedded document set.
func IsVirtualDoc(workDir, p string) bool {
	name, ok := virtualDoc(&RootSet{workDir: workDir}, p)
	if !ok {
		return false
	}
	_, exists := docs.Read(name)
	return exists
}

func NewFileDelete(roots *RootSet) policy.Tool {
	type arguments struct{ Path string }
	meta := policy.ToolMeta{Name: "file_delete", Risk: policy.High}
	return classifiedTool[arguments]{
		tool: tool[arguments]{meta, "Delete a regular file from a writable mount.", object(schema{"path": described("File path or staged attachment reference.", nonempty())}, "path"),
			func(ctx context.Context, args arguments) (policy.ToolResult, error) {
				roots.writeMu.Lock()
				defer roots.writeMu.Unlock()
				if err := ctx.Err(); err != nil {
					return policy.ToolResult{}, err
				}
				file, err := roots.file(args.Path, true)
				if err != nil {
					return policy.ToolResult{}, err
				}
				defer file.root.Close()
				info, err := file.stat()
				if err != nil {
					return policy.ToolResult{}, err
				}
				if err := roots.mtime.CheckUnchanged(ScopeFromContext(ctx).SessionID, file.path, info.ModTime()); err != nil {
					return policy.ToolResult{}, err
				}
				if err := file.root.Remove(file.name); err != nil {
					return policy.ToolResult{}, err
				}
				roots.mtime.Forget(ScopeFromContext(ctx).SessionID, file.path)
				return policy.ToolResult{Text: "Deleted the file."}, nil
			}},
		classify: func(args arguments) (policy.ActionInfo, error) {
			return classifyPath(meta, roots, "delete", args.Path, true, false, "")
		},
	}
}
