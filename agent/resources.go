package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"ageage/attachment"
	"ageage/llm"
	"ageage/tools"
)

var attachmentReferencePattern = regexp.MustCompile(`attachment:att-[a-f0-9]{32}`)

type attachmentMetadata struct {
	Filename   string `json:"filename"`
	MIMEType   string `json:"mime_type"`
	ToolOutput bool   `json:"tool_output,omitempty"`
}

type cachedRead struct {
	Text    string
	Warning string
}

func readTextResult(content cachedRead, ref string, start, end int) (tools.Result, bool, error) {
	text, err := resourceLines(content.Text, start, end)
	if content.Warning != "" {
		text += "\n[Read warning: " + content.Warning + "]"
	}
	return tools.Result{Text: text, Resources: resourceList(ref)}, true, err
}

func (t *TmpManager) metadataPath(ref string) string {
	return filepath.Join(t.dir, "metadata", strings.TrimPrefix(ref, "attachment:")+".json")
}

func (t *TmpManager) saveMetadata(path string, att attachment.Attachment) error {
	return t.saveResourceMetadata(path, attachmentMetadata{Filename: att.Filename, MIMEType: cleanMIME(att.MIMEType)})
}

func (t *TmpManager) saveResourceMetadata(path string, metadata attachmentMetadata) error {
	metadataPath := t.metadataPath(t.Reference(path))
	data, err := json.Marshal(metadata)
	if err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(metadataPath), 0700); err != nil {
		return err
	}
	if err := os.WriteFile(metadataPath, data, 0600); err != nil {
		return err
	}
	t.files = append(t.files, metadataPath)
	return nil
}

func (t *TmpManager) loadMetadata(ref string) attachmentMetadata {
	var metadata attachmentMetadata
	f, err := os.Open(t.metadataPath(ref))
	if err != nil {
		return metadata
	}
	defer f.Close()
	_ = json.NewDecoder(io.LimitReader(f, 4096)).Decode(&metadata)
	return metadata
}

// References are opaque capabilities. Resolve only references admitted to the
// current conversation (or explicitly passed to an isolated child).
type attachmentAccessKey struct{}

func attachmentReferences(messages []llm.Message) []string {
	set := make(map[string]bool)
	for _, message := range messages {
		for _, ref := range attachmentReferencePattern.FindAllString(message.TextContent(), -1) {
			set[ref] = true
		}
	}
	refs := make([]string, 0, len(set))
	for ref := range set {
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	return refs
}

func withAttachmentAccess(ctx context.Context, refs []string) context.Context {
	set := make(map[string]bool, len(refs))
	for _, ref := range refs {
		set[ref] = true
	}
	return context.WithValue(ctx, attachmentAccessKey{}, set)
}

func resourceReaderFor(current func() *Agent) func(context.Context, string, int, int) (tools.Result, bool, error) {
	return func(ctx context.Context, path string, start, end int) (tools.Result, bool, error) {
		if current == nil || current() == nil {
			return tools.Result{}, false, nil
		}
		return current().readResource(ctx, path, start, end)
	}
}

func (t *TmpManager) Reference(path string) string {
	// Use only the random file token as the reference. The original filename
	// may contain spaces, Unicode or punctuation unsuitable for an identifier.
	name := filepath.Base(path)
	if len(name) >= 36 {
		name = name[:36]
	}
	return "attachment:" + name
}

func (t *TmpManager) resolveReference(ref string) (string, error) {
	if attachmentReferencePattern.FindString(ref) != ref || !strings.HasPrefix(ref, "attachment:att-") {
		return "", fmt.Errorf("invalid attachment reference")
	}
	// NewStagedFile adds the sanitized filename after the random token. Match
	// the exact token boundary so one reference cannot select another prefix.
	token := strings.TrimPrefix(ref, "attachment:")
	entries, err := os.ReadDir(t.StagingDir())
	if err != nil {
		return "", fmt.Errorf("attachment is no longer available")
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), token+"-") {
			continue
		}
		path := filepath.Join(t.StagingDir(), entry.Name())
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			return "", fmt.Errorf("attachment is not a regular file")
		}
		return path, nil
	}
	return "", fmt.Errorf("attachment is no longer available")
}

// Track restored attachments too, so clearing or compacting a loaded session
// has the same lifetime behavior as a freshly uploaded file.
func (t *TmpManager) adoptReferences(messages []llm.Message) {
	for _, ref := range attachmentReferences(messages) {
		path, err := t.resolveReference(ref)
		if err != nil {
			continue
		}
		t.mu.Lock()
		found := false
		for _, live := range t.files {
			if live == path {
				found = true
				break
			}
		}
		if !found {
			t.files = append(t.files, path)
			if _, err := os.Stat(t.metadataPath(ref)); err == nil {
				t.files = append(t.files, t.metadataPath(ref))
			}
		}
		t.mu.Unlock()
	}
}

func (a *Agent) readResource(ctx context.Context, path string, startLine, endLine int) (tools.Result, bool, error) {
	if err := ctx.Err(); err != nil {
		return tools.Result{}, true, err
	}
	ref := ""
	metadata := attachmentMetadata{}
	if strings.HasPrefix(path, "attachment:") {
		ref = path
		allowed, _ := ctx.Value(attachmentAccessKey{}).(map[string]bool)
		if !allowed[ref] {
			return tools.Result{}, true, fmt.Errorf("attachment reference is not available in this conversation")
		}
		resolved, err := a.tmpMgr.resolveReference(ref)
		if err != nil {
			return tools.Result{}, true, err
		}
		path = resolved
		metadata = a.tmpMgr.loadMetadata(ref)
	} else {
		// The resource adapter must enforce the same path boundary as ordinary
		// file_read before opening anything or probing its content.
		if a.deps == nil || a.deps.GetSecurity() == nil {
			return tools.Result{}, false, nil
		}
		resolved, err := a.deps.GetSecurity().CheckPath(path)
		if err != nil {
			return tools.Result{}, true, err
		}
		path = resolved
	}
	f, err := os.Open(path)
	if err != nil {
		if ref == "" {
			return tools.Result{}, false, nil
		} // embedded docs fallback
		return tools.Result{}, true, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return tools.Result{}, true, fmt.Errorf("not a regular file")
	}
	if start, max, ok := tools.FileByteRange(ctx); ok {
		var header [512]byte
		n, readErr := f.Read(header[:])
		if readErr != nil && readErr != io.EOF {
			return tools.Result{}, true, readErr
		}
		if !metadata.ToolOutput && n > 0 && !strings.HasPrefix(http.DetectContentType(header[:n]), "text/") {
			return tools.Result{}, true, fmt.Errorf("byte ranges require a text file; read this document or image without byte parameters")
		}
		text, err := tools.ReadTextByteRange(ctx, f, start, max)
		return tools.Result{Text: text, Resources: resourceList(ref)}, true, err
	}
	if metadata.ToolOutput {
		text, err := readOutputLines(ctx, f, startLine, endLine)
		return tools.Result{Text: text, Resources: resourceList(ref)}, true, err
	}
	var header [512]byte
	n, err := f.Read(header[:])
	if err != nil && err != io.EOF {
		return tools.Result{}, true, err
	}
	mimeType := cleanMIME(http.DetectContentType(header[:n]))
	filename := filepath.Base(path)
	if metadata.Filename != "" {
		filename = metadata.Filename
	}
	converter := attachmentConverter(a.cfg, filename, mimeType, metadata.MIMEType)
	if ref == "" && isTextAttachment(header[:n], mimeType) && converter == nil {
		return tools.Result{}, false, nil // preserve ordinary text line behavior
	}
	limit, _ := a.cfg.Multimodal.AttachmentLimits()
	if limit == int64(^uint64(0)>>1) {
		limit--
	}
	if info.Size() > limit {
		return tools.Result{}, true, fmt.Errorf("file exceeds attachment read limit of %d bytes", limit)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return tools.Result{}, true, err
	}
	data, err := io.ReadAll(io.LimitReader(&attachmentContextReader{ctx: ctx, r: f}, limit+1))
	if err != nil {
		return tools.Result{}, true, err
	}
	if int64(len(data)) > limit {
		return tools.Result{}, true, fmt.Errorf("file exceeds attachment read limit")
	}
	if (len(data) == 0 || isTextAttachment(data, mimeType)) && converter == nil {
		text, err := resourceLines(string(data), startLine, endLine)
		return tools.Result{Text: text, Resources: resourceList(ref)}, true, err
	}
	// Text converters are cached by content and configuration. Images stay
	// uncached to avoid retaining another base64 copy for every upload.
	configuration, _ := json.Marshal(a.cfg.Multimodal)
	key := fmt.Sprintf("%x:%s:%s:%s", sha256.Sum256(data), filepath.Ext(filename), metadata.MIMEType, configuration)
	a.tmpMgr.readMu.Lock()
	defer a.tmpMgr.readMu.Unlock()
	if err := ctx.Err(); err != nil {
		return tools.Result{}, true, err
	}
	if text, ok := a.tmpMgr.cache[key]; ok {
		return readTextResult(text, ref, startLine, endLine)
	}
	dir, err := os.MkdirTemp("", "ageage-read-*")
	if err != nil {
		return tools.Result{}, true, err
	}
	defer os.RemoveAll(dir)
	mgr := newTmpManager(dir)
	defer mgr.ClearAll()
	declaredMIME := metadata.MIMEType
	if declaredMIME == "" {
		declaredMIME = mimeType
	}
	att := attachment.Attachment{Filename: filename, MIMEType: declaredMIME, Size: int64(len(data)), Open: func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(string(data))), nil
	}}
	parts, warnings, _ := normalizeAttachment(ctx, att, a.cfg, mgr, limit, false, false)
	for _, part := range parts {
		if part.Type == "image_url" {
			return tools.Result{Text: "Image loaded. See the following resource message.", Parts: append([]llm.ContentPart{{Type: "text", Text: "Image read from " + resourceLabel(ref, path)}}, parts...), Resources: resourceList(ref)}, true, nil
		}
	}
	// Unsupported media and failed conversions must be explicit read failures.
	if len(parts) == 0 || !strings.HasPrefix(parts[0].Text, "[File ") {
		return tools.Result{}, true, fmt.Errorf("cannot read file: %s", strings.Join(warnings, "; "))
	}
	text := parts[0].Text
	if split := strings.SplitN(text, "\n\n", 2); len(split) == 2 {
		text = split[1]
	}
	if a.tmpMgr.cache == nil {
		a.tmpMgr.cache = make(map[string]cachedRead)
	}
	// Bound the cache as well as each parsed document.
	if len(a.tmpMgr.cache) >= 16 {
		clear(a.tmpMgr.cache)
	}
	content := cachedRead{Text: text, Warning: strings.Join(warnings, "; ")}
	a.tmpMgr.cache[key] = content
	return readTextResult(content, ref, startLine, endLine)
}

func resourceList(ref string) []string {
	if ref == "" {
		return nil
	}
	return []string{ref}
}
func resourceLabel(ref, path string) string {
	if ref != "" {
		return ref
	}
	return path
}

func resourceLines(text string, start, end int) (string, error) {
	if start <= 0 {
		start = 1
	}
	if end > 0 && end < start {
		return "", fmt.Errorf("end_line must not precede start_line")
	}
	lines := strings.Split(text, "\n")
	if start > len(lines) {
		return fmt.Sprintf("(file has %d lines; start_line %d is out of range)", len(lines), start), nil
	}
	if end <= 0 || end-start+1 > 500 {
		end = start + 499
	}
	if end > len(lines) {
		end = len(lines)
	}
	result := truncateAttachmentText(strings.Join(lines[start-1:end], "\n"), maxAttachmentTextBytes)
	if end < len(lines) {
		result += fmt.Sprintf("\n... (%d-%d of %d lines shown)", start, end, len(lines))
	}
	return result, nil
}
