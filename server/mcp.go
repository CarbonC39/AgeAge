package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"mime"
	"strings"

	"ageage/agent"
	"ageage/tools"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// MCPServer wraps AgeAge as an MCP server.
type MCPServer struct {
	factory *agent.AgentFactory
}

// NewMCPServer creates a new AgeAge MCP server.
func NewMCPServer(factory *agent.AgentFactory) *MCPServer {
	return &MCPServer{
		factory: factory,
	}
}

// Start runs the MCP server over stdio.
func (s *MCPServer) Start() error {
	server := mcp.NewServer(
		&mcp.Implementation{
			Name:    "AgeAge",
			Version: "1.0.0",
		},
		nil,
	)

	// Create a temporary agent to get all tools for registration.
	ag := s.factory.CreateAgent(nil, "")
	internalTools := ag.GetRegistry().ListAll()

	for _, t := range internalTools {
		// Skip internal finish_task and external MCP tools to avoid loops.
		if t.Name() == "finish_task" {
			continue
		}
		if _, ok := t.(*tools.MCPTool); ok {
			continue
		}

		tool := t // Capture for closure
		mcpTool := &mcp.Tool{
			Name:        tool.Name(),
			Description: tool.Description(),
			InputSchema: tool.Parameters(),
		}

		// Use a generic handler since AgeAge tools already handle JSON RawMessage.
		mcp.AddTool(server, mcpTool, func(ctx context.Context, req *mcp.CallToolRequest, args map[string]any) (*mcp.CallToolResult, any, error) {
			// Create a fresh agent for each tool call (stateless server).
			callAg := s.factory.CreateAgent(nil, "")

			argBytes, _ := json.Marshal(args)
			result, err := callAg.ExecuteToolResult(ctx, tool.Name(), argBytes)

			if err != nil {
				return &mcp.CallToolResult{
					Content: []mcp.Content{
						&mcp.TextContent{
							Text: fmt.Sprintf("Error: %v\nOutput: %s", err, result.Text),
						},
					},
					IsError: true,
				}, nil, nil
			}
			content, err := mcpContentsFromToolResult(result)
			if err != nil {
				return &mcp.CallToolResult{
					Content: []mcp.Content{&mcp.TextContent{Text: "Error: " + err.Error()}},
					IsError: true,
				}, nil, nil
			}

			return &mcp.CallToolResult{
				Content: content,
			}, nil, nil
		})
	}

	// Run over stdio.
	return server.Run(context.Background(), &mcp.StdioTransport{})
}

// mcpContentsFromToolResult preserves text and supported image parts in an MCP
// tool response. MCP image content carries raw bytes which the SDK base64 encodes.
func mcpContentsFromToolResult(result tools.Result) ([]mcp.Content, error) {
	content := make([]mcp.Content, 0, 1+len(result.Parts))
	if result.Text != "" || len(result.Parts) == 0 && len(result.Resources) == 0 {
		content = append(content, &mcp.TextContent{Text: result.Text})
	}
	for i, part := range result.Parts {
		switch part.Type {
		case "text":
			content = append(content, &mcp.TextContent{Text: part.Text})
		case "image_url":
			if part.ImageURL == nil {
				return nil, fmt.Errorf("unsupported image part %d: missing image URL", i)
			}
			data, mimeType, err := decodeImageDataURL(part.ImageURL.URL)
			if err != nil {
				return nil, fmt.Errorf("unsupported image part %d: %w", i, err)
			}
			content = append(content, &mcp.ImageContent{Data: data, MIMEType: mimeType})
		default:
			return nil, fmt.Errorf("unsupported tool result content part type %q", part.Type)
		}
	}
	return content, nil
}

func decodeImageDataURL(value string) ([]byte, string, error) {
	if !strings.HasPrefix(value, "data:") {
		return nil, "", fmt.Errorf("image URL must be a base64 data URL")
	}
	header, encoded, ok := strings.Cut(strings.TrimPrefix(value, "data:"), ",")
	if !ok {
		return nil, "", fmt.Errorf("malformed image data URL")
	}
	// The data URL metadata requires an image media type and a literal ;base64
	// marker. Extra parameters are rejected because file_read does not emit them.
	if len(header) <= len(";base64") || !strings.EqualFold(header[len(header)-len(";base64"):], ";base64") {
		return nil, "", fmt.Errorf("expected data:image/...;base64 URL")
	}
	mimeType := header[:len(header)-len(";base64")]
	parsedType, params, err := mime.ParseMediaType(mimeType)
	if err != nil || len(params) != 0 || !strings.HasPrefix(strings.ToLower(parsedType), "image/") {
		return nil, "", fmt.Errorf("expected data:image/...;base64 URL")
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, "", fmt.Errorf("malformed base64 image data: %w", err)
	}
	return data, parsedType, nil
}
