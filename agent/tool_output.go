package agent

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
)

// Archive before applying any model-facing preview or narrative compression.
// The reference is first so subsequent summaries retain a route to the full data.
func (a *Agent) retainToolOutput(name, result string) string {
	if len([]rune(result)) <= 1500 || a.tmpMgr == nil {
		return result
	}
	path, err := a.tmpMgr.NewStagedFile(name + "-output.txt")
	if err == nil {
		err = os.WriteFile(path, []byte(result), 0600)
	}
	if err == nil {
		err = a.tmpMgr.saveResourceMetadata(path, attachmentMetadata{Filename: name + "-output.txt", MIMEType: "text/plain", ToolOutput: true})
	}
	if err != nil {
		if path != "" {
			a.tmpMgr.Remove(path)
		}
		return "[Full output could not be archived; retained inline.]\n" + result
	}
	ref := a.tmpMgr.Reference(path)
	header := fmt.Sprintf("[Full %s output: %d lines; ref: %s]\nUse file_read with this reference and start_line/end_line to read more.\n\n", name, countLines(result), ref)
	runes := []rune(result)
	if name == "file_read" && len(runes) <= 32768 {
		return header + result
	}
	if len(runes) <= maxToolResultInHistory {
		return header + result
	}
	return header + string(runes[:3000]) + "\n\n[... output preview omitted; use file_read line ranges or start_byte/max_bytes for the full output ...]\n\n" + string(runes[len(runes)-700:])
}

// Output artifacts may exceed upload limits. Page them without reading the full
// file into memory, and retain a fixed byte bound even for a single huge line.
func readOutputLines(ctx context.Context, r io.Reader, start, end int) (string, error) {
	if start <= 0 {
		start = 1
	}
	if end > 0 && end < start {
		return "", fmt.Errorf("end_line must not precede start_line")
	}
	if end <= 0 || end-start >= 500 {
		end = start + 499
	}
	reader := bufio.NewReaderSize(r, 32*1024)
	var out strings.Builder
	line := 1
	for line <= end {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		fragment, err := reader.ReadSlice('\n')
		if line >= start {
			remaining := maxAttachmentTextBytes - out.Len()
			if len(fragment) > remaining {
				out.Write(fragment[:remaining])
				return truncateAttachmentText(out.String()+" ", maxAttachmentTextBytes), nil
			}
			out.Write(fragment)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		line++
	}
	if out.Len() == 0 && line < start {
		return fmt.Sprintf("(start_line %d is out of range)", start), nil
	}
	if _, err := reader.Peek(1); err == nil {
		out.WriteString(fmt.Sprintf("\n... (read from line %d; request start_line %d to continue)", start, end+1))
	}
	return out.String(), nil
}
