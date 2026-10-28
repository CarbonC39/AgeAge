package server

import (
	"bytes"
	"testing"

	"ageage/llm"
	"ageage/tools"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPContentsFromToolResultPreservesTextAndImage(t *testing.T) {
	result := tools.Result{
		Text: "Image loaded",
		Parts: []llm.ContentPart{
			{Type: "text", Text: "Description"},
			{Type: "image_url", ImageURL: &llm.ImageURLPart{URL: "data:image/png;base64,aGVsbG8="}},
		},
	}
	content, err := mcpContentsFromToolResult(result)
	if err != nil {
		t.Fatal(err)
	}
	if len(content) != 3 {
		t.Fatalf("got %d content parts, want 3", len(content))
	}
	if got, ok := content[0].(*mcp.TextContent); !ok || got.Text != "Image loaded" {
		t.Fatalf("first content = %#v, want result text", content[0])
	}
	if got, ok := content[1].(*mcp.TextContent); !ok || got.Text != "Description" {
		t.Fatalf("second content = %#v, want text part", content[1])
	}
	image, ok := content[2].(*mcp.ImageContent)
	if !ok || image.MIMEType != "image/png" || !bytes.Equal(image.Data, []byte("hello")) {
		t.Fatalf("image content = %#v, want decoded PNG image", content[2])
	}
}

func TestMCPContentsFromToolResultRejectsUnsupportedImageURLs(t *testing.T) {
	for _, imageURL := range []string{
		"https://example.com/image.png",
		"data:image/png,not-base64",
		"data:image/png;base64,%%%",
	} {
		t.Run(imageURL, func(t *testing.T) {
			content, err := mcpContentsFromToolResult(tools.Result{
				Text:  "image result",
				Parts: []llm.ContentPart{{Type: "image_url", ImageURL: &llm.ImageURLPart{URL: imageURL}}},
			})
			if err == nil {
				t.Fatalf("expected unsupported image URL error; got content %#v", content)
			}
		})
	}
}
