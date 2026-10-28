package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ageage/attachment"
	"ageage/config"
	"ageage/llm"
)

func TestNormalizeUserInputStagesAttachmentsWithoutReadingThem(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Multimodal.Vision = true
	cfg.Multimodal.Converters = []config.ConverterConfig{{Extensions: []string{"docx"}, Command: "/definitely/not/a/real/converter"}}
	mgr := newTmpManager(t.TempDir())
	png := []byte("\x89PNG\r\n\x1a\nTOP-SECRET-IMAGE-BYTES")
	doc := []byte("CONVERTER-MUST-NOT-RUN")
	input := NormalizeUserInput(context.Background(), "look", []attachment.Attachment{
		attachmentFromBytes("photo.png", "image/png", png),
		attachmentFromBytes("report.docx", "application/octet-stream", doc),
	}, cfg, mgr)
	joined := strings.Join(texts(input.Parts), " ")
	if len(input.Warnings) != 0 || !strings.Contains(joined, `Attachment "photo.png"`) || !strings.Contains(joined, "attachment:att-") {
		t.Fatalf("metadata reference missing: parts=%#v warnings=%v", input.Parts, input.Warnings)
	}
	if strings.Contains(joined, "TOP-SECRET") || strings.Contains(joined, "CONVERTER-MUST-NOT-RUN") || strings.Contains(joined, "base64,") || len(input.Parts) != 3 {
		t.Fatalf("upload leaked attachment payload: %#v", input.Parts)
	}
	entries, err := os.ReadDir(mgr.StagingDir())
	if err != nil || len(entries) != 2 {
		t.Fatalf("staged entries=%d err=%v", len(entries), err)
	}
	staged := ""
	for _, entry := range entries {
		path := filepath.Join(mgr.StagingDir(), entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(data) == string(png) {
			staged = path
		}
	}
	if staged == "" {
		t.Fatal("original image was not staged unchanged")
	}
	ref := ""
	for _, part := range input.Parts {
		if strings.Contains(part.Text, `Attachment "photo.png"`) {
			i := strings.Index(part.Text, "ref: attachment:")
			ref = strings.TrimSpace(strings.SplitN(part.Text[i+5:], "]", 2)[0])
		}
	}
	if ref == "" {
		t.Fatal("attachment reference missing")
	}
	mgr.GC([]llm.Message{{Role: "user", Parts: input.Parts}})
	if _, err := os.Stat(staged); err != nil {
		t.Fatalf("GC removed referenced staged image: %v", err)
	}
	resolved, err := mgr.resolveReference(ref)
	if err != nil || resolved != staged {
		t.Fatalf("reference invalid or unstable: ref=%q path=%q want=%q err=%v", ref, resolved, staged, err)
	}
}

func TestNormalizeUserInputNilManagerReportsUnavailableStorage(t *testing.T) {
	input := NormalizeUserInput(context.Background(), "caption", []attachment.Attachment{attachmentFromBytes("note.txt", "text/plain", []byte("payload"))}, config.DefaultConfig(), nil)
	if len(input.Warnings) == 0 || !strings.Contains(strings.Join(input.Warnings, " "), "persistent storage is unavailable") {
		t.Fatalf("missing storage warning: %#v", input)
	}
	if strings.Contains(strings.Join(texts(input.Parts), " "), "payload") {
		t.Fatalf("attachment contents included without storage: %#v", input.Parts)
	}
}
