package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ageage/attachment"
	"ageage/config"
	"ageage/llm"
	"ageage/security"
	"ageage/tools"
)

func resourceTestAgent(t *testing.T, client ChatClient) *Agent {
	t.Helper()
	ag := newLoopTestAgent(t, client, nil)
	ag.tmpMgr = newTmpManager(t.TempDir())
	ag.registry.Register(&tools.FileReadTool{ResourceReader: ag.readResource})
	t.Cleanup(ag.ClearHistory)
	return ag
}

func stageTestResource(t *testing.T, ag *Agent, name string, content []byte) (UserInput, string) {
	t.Helper()
	in := NormalizeUserInput(context.Background(), "inspect the attachment", []attachment.Attachment{attachmentFromBytes(name, "application/octet-stream", content)}, ag.cfg, ag.tmpMgr)
	refs := attachmentReferences([]llm.Message{{Role: "user", Content: in.Text, Parts: in.Parts}})
	if len(in.Warnings) != 0 || len(refs) != 1 {
		t.Fatalf("staging failed: %#v", in)
	}
	return in, refs[0]
}

func TestFileReadImageInjectsResourceAfterWholeToolBatch(t *testing.T) {
	client := &fakeChatClient{}
	ag := resourceTestAgent(t, client)
	png := []byte("\x89PNG\r\n\x1a\nimage-payload")
	in, ref := stageTestResource(t, ag, "截图.png", png)
	args, _ := json.Marshal(map[string]string{"path": ref})
	ag.registry.Register(&loopCaptureTool{result: "other tool finished"})
	client.steps = []fakeChatStep{
		{message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{
			{ID: "image", Type: "function", Function: llm.FunctionCall{Name: "file_read", Arguments: string(args)}},
			{ID: "other", Type: "function", Function: llm.FunctionCall{Name: "capture", Arguments: `{}`}},
		}}},
		{message: finishMessage("image inspected")},
	}
	if _, err := ag.RunInput(context.Background(), in, nil); err != nil {
		t.Fatal(err)
	}
	for _, m := range client.calls[0].messages {
		for _, part := range m.Parts {
			if part.Type == "image_url" {
				t.Fatal("image was read before file_read")
			}
		}
	}
	messages := client.calls[1].messages
	firstTool, secondTool, resource := -1, -1, -1
	for i, m := range messages {
		if m.ToolCallID == "image" {
			firstTool = i
		}
		if m.ToolCallID == "other" {
			secondTool = i
		}
		if m.ResourceInput {
			resource = i
			if m.Role != "user" {
				t.Fatalf("resource role = %q", m.Role)
			}
			found := false
			for _, part := range m.Parts {
				if part.Type == "image_url" && part.ImageURL != nil {
					found = true
				}
			}
			if !found {
				t.Fatal("resource lost image content")
			}
		}
	}
	if firstTool < 0 || secondTool != firstTool+1 || resource != secondTool+1 {
		t.Fatalf("tool/resource ordering: %d %d %d", firstTool, secondTool, resource)
	}
	if strings.Contains(messages[firstTool].Content, "base64,") {
		t.Fatal("image bytes leaked into text tool result")
	}
	if _, err := ag.tmpMgr.resolveReference(ref); err != nil {
		t.Fatal("image original was removed:", err)
	}
	last, ok := ag.LastTurnUserMessage()
	if !ok || last.ResourceInput || !strings.Contains(last.TextContent(), ref) {
		t.Fatalf("resource replaced external turn: %#v", last)
	}
	if len(ag.conv.ToolHistory()) != 3 {
		t.Fatalf("resource broke tool history: %#v", ag.conv.ToolHistory())
	}
}

func TestFileReadAttachmentTextRangesAndConversationScope(t *testing.T) {
	ag := resourceTestAgent(t, &fakeChatClient{})
	_, ref := stageTestResource(t, ag, "notes.txt", []byte("first\nsecond\nthird"))
	ctx := withAttachmentAccess(context.Background(), []string{ref})
	result, handled, err := ag.readResource(ctx, ref, 2, 2)
	if err != nil || !handled || !strings.HasPrefix(result.Text, "second\n... (2-2") {
		t.Fatalf("range result = %#v, %v", result, err)
	}
	if _, _, err := ag.readResource(context.Background(), ref, 1, 1); err == nil {
		t.Fatal("reference from another conversation was accepted")
	}
	if _, err := ag.tmpMgr.resolveReference(ref + "/../secret"); err == nil {
		t.Fatal("reference traversal was accepted")
	}
	if _, _, err := ag.readResource(ctx, ref, 3, 2); err == nil {
		t.Fatal("invalid range accepted")
	}
	other := resourceTestAgent(t, &fakeChatClient{})
	// A delegated task can access the explicitly passed capability using the
	// shared storage root, without granting general config-directory access.
	other.tmpMgr = newTmpManager(filepath.Dir(filepath.Dir(ag.tmpMgr.dir)))
	other.tmpMgr.dir = ag.tmpMgr.dir
	result, _, err = other.readResource(ctx, ref, 1, 1)
	if err != nil || !strings.HasPrefix(result.Text, "first\n... (1-1") {
		t.Fatalf("child reference read = %#v, %v", result, err)
	}
}

func TestFileReadDocumentConvertsOnDemandAndCaches(t *testing.T) {
	ag := resourceTestAgent(t, &fakeChatClient{})
	marker := filepath.Join(t.TempDir(), "invocations")
	ag.cfg.Multimodal.Converters = []config.ConverterConfig{{Extensions: []string{"pdf"}, Command: os.Args[0] + " -test.run=TestResourceDocumentConverterHelper -- {input} {output} " + marker}}
	_, ref := stageTestResource(t, ag, "report.pdf", []byte("%PDF-1.4\nexample"))
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("upload executed converter")
	}
	ctx := withAttachmentAccess(context.Background(), []string{ref})
	for i := 0; i < 2; i++ {
		result, _, err := ag.readResource(ctx, ref, 2, 2)
		if err != nil || result.Text != "parsed second line" {
			t.Fatalf("converted read = %#v, %v", result, err)
		}
	}
	calls, err := os.ReadFile(marker)
	if err != nil || string(calls) != "x" {
		t.Fatalf("converter invocations = %q, %v", calls, err)
	}
}

func TestFileReadRestoresDeclaredMIMEForExtensionlessDocument(t *testing.T) {
	ag := resourceTestAgent(t, &fakeChatClient{})
	ag.cfg.Multimodal.Converters = []config.ConverterConfig{{Extensions: []string{"pdf"}, Command: os.Args[0] + " -test.run=TestAttachmentConverterHelper -- {input} {output}"}}
	in := NormalizeUserInput(context.Background(), "inspect", []attachment.Attachment{attachmentFromBytes("report", "application/pdf", []byte("\x00opaque-document"))}, ag.cfg, ag.tmpMgr)
	refs := attachmentReferences([]llm.Message{{Parts: in.Parts}})
	if len(refs) != 1 {
		t.Fatalf("missing reference: %#v", in)
	}
	result, _, err := ag.readResource(withAttachmentAccess(context.Background(), refs), refs[0], 0, 0)
	if err != nil || !strings.Contains(result.Text, "converted-text") {
		t.Fatalf("declared MIME was lost: %#v %v", result, err)
	}
}

func TestFileReadEmptyTextAttachment(t *testing.T) {
	ag := resourceTestAgent(t, &fakeChatClient{})
	_, ref := stageTestResource(t, ag, "empty.txt", nil)
	result, _, err := ag.readResource(withAttachmentAccess(context.Background(), []string{ref}), ref, 0, 0)
	if err != nil || result.Text != "" {
		t.Fatalf("empty text read = %#v %v", result, err)
	}
}

func TestResourceDocumentConverterHelper(t *testing.T) {
	if !testingHelperMode("TestResourceDocumentConverterHelper") {
		return
	}
	args := os.Args[len(os.Args)-3:]
	f, err := os.OpenFile(args[2], os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("x")
	_ = f.Close()
	if err := os.WriteFile(args[1], []byte("parsed first line\nparsed second line"), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestFileReadVisionDisabledAndOrdinaryPathSecurity(t *testing.T) {
	ag := resourceTestAgent(t, &fakeChatClient{})
	ag.cfg.Multimodal.Vision = false
	_, ref := stageTestResource(t, ag, "image.png", []byte("\x89PNG\r\n\x1a\npayload"))
	ctx := withAttachmentAccess(context.Background(), []string{ref})
	if _, _, err := ag.readResource(ctx, ref, 0, 0); err == nil || !strings.Contains(err.Error(), "vision") {
		t.Fatalf("disabled vision = %v", err)
	}
	root := t.TempDir()
	ag.deps = &AgentFactory{SecurityChecker: security.NewChecker(root, nil, nil, nil)}
	if _, _, err := ag.readResource(ctx, filepath.Join(t.TempDir(), "private.png"), 0, 0); err == nil {
		t.Fatal("ordinary path escaped security boundary")
	}
	image := filepath.Join(root, "image.png")
	if err := os.WriteFile(image, []byte("\x89PNG\r\n\x1a\npayload"), 0600); err != nil {
		t.Fatal(err)
	}
	ag.cfg.Multimodal.Vision = true
	result, _, err := ag.readResource(ctx, image, 0, 0)
	if err != nil || len(result.Parts) < 2 {
		t.Fatalf("ordinary image path = %#v, %v", result, err)
	}
}

func TestFactoryFileReadPreservesImageResultAndToolRestrictions(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Workspace, cfg.WorkDir = t.TempDir(), ""
	cfg.WorkDir = cfg.Workspace
	cfg.Agent.Mode = config.AgentModeFull
	factory := &AgentFactory{Config: cfg, SecurityChecker: security.NewChecker(cfg.Workspace, nil, nil, nil)}
	ag := factory.CreateAgentFiltered(nil, "", []string{"file_read"})
	t.Cleanup(ag.ClearHistory)
	in, ref := stageTestResource(t, ag, "photo.png", []byte("\x89PNG\r\n\x1a\npayload"))
	ag.SetMessages([]llm.Message{{Role: "user", Content: in.Text, Parts: in.Parts}})
	args, _ := json.Marshal(map[string]string{"path": ref})
	result, err := ag.ExecuteToolResult(context.Background(), "file_read", args)
	if err != nil || len(result.Parts) < 2 {
		t.Fatalf("factory file_read discarded image: %#v %v", result, err)
	}
	blocked := factory.CreateAgentFiltered(nil, "", []string{"bash"})
	if _, err := blocked.ExecuteToolResult(context.Background(), "file_read", args); err == nil {
		t.Fatal("structured dispatch bypassed the tool allowlist")
	}
}

func TestResourceSessionRoundtripRestoresReferencesAndInternalMarker(t *testing.T) {
	ag := resourceTestAgent(t, &fakeChatClient{})
	in, ref := stageTestResource(t, ag, "notes.txt", []byte("kept source"))
	store := NewSessionManager(t.TempDir())
	messages := []llm.Message{
		{Role: "user", Content: in.Text, Parts: in.Parts},
		{Role: "user", Content: "internal image result", ResourceInput: true},
		{Role: "assistant", Content: "done"},
	}
	if err := store.SaveHistory("resource", messages); err != nil {
		t.Fatal(err)
	}
	restored, err := store.LoadHistory("resource")
	if err != nil || !restored[1].ResourceInput {
		t.Fatalf("resource marker lost: %#v %v", restored, err)
	}
	list, err := store.List()
	if err != nil || len(list) != 1 || list[0].TurnCount != 1 || list[0].Preview != in.Text {
		t.Fatalf("resource affected session metadata: %#v %v", list, err)
	}
	wire, _ := json.Marshal(restored[1])
	if strings.Contains(string(wire), "ResourceInput") || strings.Contains(string(wire), "resource_input") {
		t.Fatalf("local marker leaked: %s", wire)
	}
	mgr := newTmpManager(t.TempDir())
	mgr.dir = ag.tmpMgr.dir
	mgr.adoptReferences(restored)
	ctx := withAttachmentAccess(context.Background(), attachmentReferences(restored))
	ag.tmpMgr = mgr
	result, _, err := ag.readResource(ctx, ref, 0, 0)
	if err != nil || result.Text != "kept source" {
		t.Fatalf("restored reference = %#v %v", result, err)
	}
	mgr.GC(restored)
	if _, err := mgr.resolveReference(ref); err != nil {
		t.Fatal("GC removed referenced source")
	}
	mgr.ClearAll()
	if _, err := mgr.resolveReference(ref); err == nil {
		t.Fatal("ClearAll retained restored source")
	}
}

func TestResourceReferencesSurviveSummaryAndReload(t *testing.T) {
	ag := resourceTestAgent(t, &fakeChatClient{})
	in, ref := stageTestResource(t, ag, "report.txt", []byte("source"))
	summarySawReference := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Messages []llm.Message `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		for _, m := range request.Messages {
			if strings.Contains(m.TextContent(), ref) {
				summarySawReference = true
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "Earlier work completed."}}}})
	}))
	defer server.Close()
	ag.cfg.Summarize.KeepRecent = 2
	summarizer := NewSummarizer(ag.cfg, llm.NewClient("", server.URL, "fake", false, 0), false)
	messages := []llm.Message{
		{Role: "system", Content: "system"},
		{Role: "user", Content: in.Text, Parts: in.Parts},
		{Role: "assistant", Content: "old answer"},
		{Role: "user", Content: "new request"},
		{Role: "assistant", Content: "new answer"},
	}
	compressed, err := summarizer.Summarize(context.Background(), messages)
	if err != nil {
		t.Fatal(err)
	}
	if !summarySawReference {
		t.Fatal("summarizer ignored user content parts")
	}
	if refs := attachmentReferences(compressed); len(refs) != 1 || refs[0] != ref {
		t.Fatalf("summary discarded attachment reference: %#v", compressed)
	}
	store := NewSessionManager(t.TempDir())
	if err := store.SaveHistory("summary", compressed); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.LoadHistory("summary")
	if err != nil {
		t.Fatal(err)
	}
	if refs := attachmentReferences(loaded); len(refs) != 1 || refs[0] != ref {
		t.Fatal("summary reference inventory was not persisted")
	}
	ag.tmpMgr.GC(loaded)
	if _, err := ag.tmpMgr.resolveReference(ref); err != nil {
		t.Fatal("summary GC lost source:", err)
	}
}
