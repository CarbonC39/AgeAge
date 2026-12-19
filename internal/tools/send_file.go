package tools

import (
	"context"
	"fmt"
	"io"
	"mime"
	"path/filepath"
	"strings"

	"ageage/internal/policy"
	"ageage/internal/store"
)

// SendFileRequest provides a verified open file for the lifetime of the callback.
type SendFileRequest struct {
	Path, Filename, MIMEType, Caption string
	Size                              int64
	Reader                            io.Reader
}

type SendFileFunc func(context.Context, SendFileRequest) (string, error)

type SendFileOptions struct {
	Roots       *RootSet
	Store       *store.Store
	MaxBytes    int64
	CrossDomain bool
	Send        SendFileFunc
}

type sendFileArgs struct {
	Path, Caption string
}

func NewSendFile(options SendFileOptions) policy.Tool {
	meta := policy.ToolMeta{Name: "send_file", Risk: policy.High, SensitiveData: true}
	return classifiedTool[sendFileArgs]{
		tool: tool[sendFileArgs]{meta, "Send a local file or a staged attachment to the current destination.",
			object(schema{"path": described("File or directory path, or a staged reference where supported.", nonempty()), "caption": described("Caption accompanying the file.", schema{"type": "string", "maxLength": 1000})}, "path"),
			func(ctx context.Context, args sendFileArgs) (policy.ToolResult, error) {
				if options.Send == nil {
					return policy.ToolResult{}, fail(policy.PermissionDenied, "The current destination does not support file delivery.")
				}
				input, err := openInput(ctx, options.Roots, options.Store, args.Path)
				if err != nil {
					return policy.ToolResult{}, err
				}
				defer input.file.Close()
				size := input.info.Size()
				limit := options.MaxBytes
				if limit <= 0 {
					limit = 32 << 20
				}
				if size > limit {
					return policy.ToolResult{}, fail("limit_exceeded", fmt.Sprintf("File size is %d bytes and the upload limit is %d bytes.", size, limit))
				}
				mediaType, err := sniff(input.file)
				if err != nil {
					return policy.ToolResult{}, err
				}
				mediaType = deliveryMIME(input.name, input.mediaType, mediaType)
				text, err := options.Send(ctx, SendFileRequest{
					Path: input.path, Filename: input.name, Size: size, MIMEType: mediaType, Caption: args.Caption,
					Reader: io.NewSectionReader(input.file, 0, size),
				})
				return policy.ToolResult{Text: text}, err
			}},
		classify: func(args sendFileArgs) (policy.ActionInfo, error) {
			info, err := classifyPath(meta, options.Roots, "send", args.Path, false, true, "")
			info.CrossDomain = options.CrossDomain
			return info, err
		},
	}
}

// deliveryMIME keeps specific sniffed types and resolves generic containers
// and text using staged metadata or a known filename extension.
func deliveryMIME(name, staged, detected string) string {
	if !genericDeliveryMIME(detected) {
		return detected
	}
	mediaType, _, _ := mime.ParseMediaType(staged)
	if !genericDeliveryMIME(mediaType) {
		return mediaType
	}
	extension := strings.ToLower(filepath.Ext(name))
	switch extension {
	case ".docx":
		return "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	case ".xlsx":
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	case ".csv":
		return "text/csv"
	case ".json":
		return "application/json"
	case ".md":
		return "text/markdown"
	case ".svg":
		return "image/svg+xml"
	}
	if mediaType, _, _ := mime.ParseMediaType(mime.TypeByExtension(extension)); mediaType != "" {
		return mediaType
	}
	return detected
}

func genericDeliveryMIME(mediaType string) bool {
	switch mediaType {
	case "", "application/zip", "application/octet-stream", "text/plain":
		return true
	default:
		return false
	}
}
