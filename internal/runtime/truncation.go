package runtime

import (
	"bytes"
	"context"
	"encoding/base64"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"ageage/internal/llm"
	"ageage/internal/policy"
	"ageage/internal/store"
)

const (
	toolInlineBytes   = 8 << 10
	filePageBytes     = 20 << 10
	fileHeaderBytes   = 128
	parallelInlineCap = 64 << 10
	toolHeadBytes     = 2 << 10
	maxTurnImages     = 8

	attachmentPrefix = "attachment:"
	visionOffNotice  = "[Image omitted: vision is disabled for this model]"
)

var pageHeader = regexp.MustCompile(`^eof=(true|false) total_bytes=[0-9]+ next_(line|start_byte)=[0-9]+$`)

func inlineBudget(tool string) int {
	if tool == "file_read" {
		return filePageBytes + fileHeaderBytes
	}
	return toolInlineBytes
}

// truncateResult keeps tool-managed file pages intact, including their cursor.
func truncateResult(ctx context.Context, storage *store.Store, sessionID, tool string, result policy.ToolResult, notices ...string) policy.ToolResult {
	if tool == "file_read" {
		header, body, paged := strings.Cut(result.Text, "\n")
		paged = paged && len(header)+1 <= fileHeaderBytes && pageHeader.MatchString(header)
		if paged && len(body) <= filePageBytes {
			return result
		}
		if len(result.Text) > filePageBytes {
			const notice = "\n[File page exceeded the inline limit; request a smaller page]"
			if paged {
				result.Text = body
			}
			result.Text = truncateUTF8(result.Text, filePageBytes-len(notice)) + notice
		}
		return result
	}
	prefix := truncateUTF8(strings.Join(notices, "\n"), toolHeadBytes-1)
	if result.Text == "" {
		result.Text = prefix
		return result
	}
	if prefix != "" {
		prefix += "\n"
	}
	if len(result.Text)+len(prefix) <= toolInlineBytes {
		result.Text = prefix + result.Text
		return result
	}

	notice := "\n[Output truncated; full output could not be archived: storage unavailable (retryable=false)]"
	if storage != nil {
		file, err := storage.StageStream(ctx, sessionID, "tool_output", "output.txt", "text/plain",
			strings.NewReader(result.Text), int64(len(result.Text)))
		if err == nil {
			ref := attachmentPrefix + file.Ref
			result.Resources = append(result.Resources, ref)
			notice = "\n[Full output archived; ref: " + ref + "; use file_read to inspect]"
		} else {
			notice = "\n[Output truncated; full output could not be archived: " + failureNotice(err) + "]"
		}
	}
	const gap = "\n[... output omitted ...]\n"
	head := truncateUTF8(result.Text, max(0, toolHeadBytes-len(prefix)))
	tail := len(result.Text) - max(0, toolInlineBytes-len(prefix)-len(head)-len(gap)-len(notice))
	for tail < len(result.Text) && !utf8.RuneStart(result.Text[tail]) {
		tail++
	}
	result.Text = prefix + head + gap + result.Text[tail:] + notice
	return result
}

type visionGuard struct {
	mu             sync.Mutex
	enabled        bool
	maxImageBytes  int64
	remainingBytes int64
	remainingCount int
}

func newVisionGuard(enabled bool, perImage, perTurn int64) *visionGuard {
	if perImage <= 0 {
		perImage = 10 << 20
	}
	if perTurn <= 0 {
		perTurn = 40 << 20
	}
	return &visionGuard{enabled: enabled, maxImageBytes: perImage, remainingBytes: perTurn, remainingCount: maxTurnImages}
}

// take accounts for decoded bytes before accepting inline data. Remote URLs
// cannot be accepted because their decoded size is unknown.
func (g *visionGuard) take(image policy.ImagePart) ([]byte, string, string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.enabled {
		return nil, "", visionOffNotice
	}
	const limitNotice = "[Image omitted: turn image count or decoded byte limit exceeded]"
	if g.remainingCount == 0 {
		return nil, "", limitNotice
	}
	data, mime := image.Data, image.MIMEType
	limit := min(g.maxImageBytes, g.remainingBytes)
	if len(data) == 0 {
		header, encoded, ok := strings.Cut(image.URL, ",")
		if !ok || !strings.HasPrefix(header, "data:image/") || !strings.HasSuffix(header, ";base64") {
			return nil, "", "[Image omitted: decoded size is unavailable]"
		}
		mime = strings.TrimSuffix(strings.TrimPrefix(header, "data:"), ";base64")
		size := base64.StdEncoding.DecodedLen(len(encoded))
		switch {
		case strings.HasSuffix(encoded, "=="):
			size -= 2
		case strings.HasSuffix(encoded, "="):
			size--
		}
		if int64(size) > limit {
			return nil, "", limitNotice
		}
		var err error
		data, err = base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return nil, "", "[Image omitted: invalid base64 image]"
		}
	}
	switch mime {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
	default:
		return nil, "", "[Image omitted: unsupported image format]"
	}
	if int64(len(data)) > limit {
		return nil, "", limitNotice
	}
	if len(data) == 0 {
		return nil, "", "[Image omitted: image is empty]"
	}
	g.remainingCount--
	g.remainingBytes -= int64(len(data))
	return data, mime, ""
}

// toolImages turns tool images into a separate user resource message so tool
// replies remain contiguous and text-only for both LLM providers.
func (g *visionGuard) toolImages(ctx context.Context, storage *store.Store, sessionID string, images []policy.ImagePart, pin func(string)) (llm.Message, []string, []string) {
	var parts []llm.ContentPart
	var refs, notices []string
	for _, image := range images {
		data, mime, notice := g.take(image)
		if notice != "" {
			if !slices.Contains(notices, notice) {
				notices = append(notices, notice)
			}
			continue
		}
		label := "[Image returned by tool]"
		if storage != nil {
			file, err := storage.StageStream(ctx, sessionID, "tool_output", "image", mime, bytes.NewReader(data), int64(len(data)))
			if err == nil {
				label = "[Image returned by tool; ref: " + attachmentPrefix + file.Ref + "]"
				pin(file.Ref)
				refs = append(refs, file.Ref)
			} else {
				label = "[Image returned inline. Could not archive image: " + failureNotice(err) + "]"
			}
		}
		parts = append(parts, llm.ContentPart{Type: "text", Text: label}, imageContent(data, mime))
	}
	return llm.Message{Role: "user", Parts: parts, ResourceInput: true}, refs, notices
}

func imageContent(data []byte, mime string) llm.ContentPart {
	return llm.ContentPart{Type: "image_url", ImageURL: &llm.ImageURLPart{
		URL: "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data),
	}}
}
