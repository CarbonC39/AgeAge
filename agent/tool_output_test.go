package agent

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"ageage/llm"
	"ageage/tools"
)

func TestLargeToolOutputIsArchivedAndCanBeReadPastPreview(t *testing.T) {
	output := strings.Repeat("log line\n", 9000) + "FINAL-RESULT"
	client := &fakeChatClient{steps: []fakeChatStep{{message: toolCallMessage("capture", `{}`, "large")}, {message: finishMessage("done")}}}
	ag := resourceTestAgent(t, client)
	ag.registry.Register(&loopCaptureTool{result: output})
	if _, err := ag.Run(context.Background(), "collect logs", nil); err != nil {
		t.Fatal(err)
	}
	var preview string
	for _, m := range client.calls[1].messages {
		if m.ToolCallID == "large" {
			preview = m.Content
		}
	}
	refs := attachmentReferences([]llm.Message{{Content: preview}})
	if len(refs) != 1 || !strings.Contains(preview, "FINAL-RESULT") {
		t.Fatalf("preview lost full-output reference or tail: %q", preview)
	}
	path, err := ag.tmpMgr.resolveReference(refs[0])
	if err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(path)
	if err != nil || string(saved) != output {
		t.Fatal("full output was truncated on disk", err)
	}
	ctx := withAttachmentAccess(context.Background(), refs)
	ag.cfg.Multimodal.MaxAttachmentBytes = 4 // output artifacts page independently of upload limits
	result, _, err := ag.readResource(ctx, refs[0], 9001, 9001)
	if err != nil || !strings.Contains(result.Text, "FINAL-RESULT") {
		t.Fatalf("tail not readable: %#v %v", result, err)
	}
	result, _, err = ag.readResource(tools.WithFileByteRange(ctx, int64(len(output)-12), 32), refs[0], 0, 0)
	if err != nil || !strings.Contains(result.Text, "FINAL-RESULT") {
		t.Fatalf("byte tail not readable: %#v %v", result, err)
	}
}

func TestFileReadResultIsNotSilentlyClippedAt4000Characters(t *testing.T) {
	client := &fakeChatClient{}
	ag := resourceTestAgent(t, client)
	text := strings.Repeat("text ", 2000) + "VISIBLE-BEYOND-4000"
	in, ref := stageTestResource(t, ag, "notes.txt", []byte(text))
	args, _ := json.Marshal(map[string]string{"path": ref})
	client.steps = []fakeChatStep{{message: toolCallMessage("file_read", string(args), "read")}, {message: finishMessage("done")}}
	if _, err := ag.RunInput(context.Background(), in, nil); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range client.calls[1].messages {
		if m.ToolCallID == "read" {
			found = strings.Contains(m.Content, "VISIBLE-BEYOND-4000")
		}
	}
	if !found {
		t.Fatal("first model follow-up did not receive the requested file page")
	}
}

func TestOutputBytePagesRecoverSingleLongLine(t *testing.T) {
	ag := resourceTestAgent(t, &fakeChatClient{})
	text := strings.Repeat("x", 100000) + "JSON-END"
	preview := ag.retainToolOutput("capture", text)
	refs := attachmentReferences([]llm.Message{{Content: preview}})
	ctx := withAttachmentAccess(context.Background(), refs)
	result, _, err := ag.readResource(tools.WithFileByteRange(ctx, 99990, 64), refs[0], 0, 0)
	if err != nil || !strings.Contains(result.Text, "JSON-END") {
		t.Fatalf("single-line tail lost: %#v %v", result, err)
	}
}

func TestNarrativeCompressionRetainsFullOutputReference(t *testing.T) {
	ag := resourceTestAgent(t, &fakeChatClient{})
	preview := ag.retainToolOutput("capture", strings.Repeat("x", 10000))
	refs := attachmentReferences([]llm.Message{{Content: preview}})
	narrative := buildTurnNarrative(toolCallMessage("capture", `{}`, "call"), []string{preview})
	if len(refs) != 1 || !strings.Contains(narrative, refs[0]) {
		t.Fatal("narrative dropped recovery reference")
	}
}
