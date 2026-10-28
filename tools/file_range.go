package tools

import (
	"context"
	"fmt"
	"io"
	"unicode"
	"unicode/utf8"
)

const (
	defaultFileReadMaxBytes = 16 * 1024
	fileReadMaxBytes        = 64 * 1024
)

type fileByteRangeKey struct{}

// WithFileByteRange marks a file_read call as a byte range request. The key is
// private so resource readers can consume it without changing their signature.
func WithFileByteRange(ctx context.Context, start int64, max int) context.Context {
	return context.WithValue(ctx, fileByteRangeKey{}, [2]int64{start, int64(max)})
}

// FileByteRange returns the byte range associated with a file_read context.
func FileByteRange(ctx context.Context) (start int64, max int, ok bool) {
	value, ok := ctx.Value(fileByteRangeKey{}).([2]int64)
	if !ok {
		return 0, 0, false
	}
	return value[0], int(value[1]), true
}

// ReadTextByteRange reads a bounded UTF-8 text range. Offsets in the appended
// header are half-open, and next start_byte can be used to fetch the next page.
// If a page boundary splits a rune, incomplete leading/trailing bytes are
// trimmed. A page may exceed max by up to three bytes to return one full rune.
func ReadTextByteRange(ctx context.Context, reader io.ReadSeeker, start int64, max int) (string, error) {
	if start < 0 {
		return "", fmt.Errorf("start byte must be non-negative")
	}
	if max <= 0 {
		return "", fmt.Errorf("maximum bytes must be greater than zero")
	}
	if max > fileReadMaxBytes {
		max = fileReadMaxBytes
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	total, err := reader.Seek(0, io.SeekEnd)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if start > total {
		return fmt.Sprintf("(start_byte %d is past end of file; file has %d bytes)", start, total), nil
	}
	if _, err := reader.Seek(start, io.SeekStart); err != nil {
		return "", err
	}
	window := make([]byte, max+4)
	n, readErr := io.ReadFull(reader, window)
	if readErr != nil && readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
		return "", readErr
	}
	window = window[:n]
	actualAt := 0
	for actualAt < len(window) && !utf8.RuneStart(window[actualAt]) {
		actualAt++
	}
	actual := start + int64(actualAt)
	end := total
	if int64(max) < total-actual {
		end = actual + int64(max)
	}
	endAt := int(end - start)
	if endAt > len(window) {
		endAt = len(window)
	}
	for endAt > actualAt && endAt < len(window) && !utf8.RuneStart(window[endAt]) {
		endAt--
	}
	if endAt == actualAt && actualAt < len(window) {
		_, size := utf8.DecodeRune(window[actualAt:])
		if size == 1 && window[actualAt] >= utf8.RuneSelf {
			return "", fmt.Errorf("byte range is not valid UTF-8 text")
		}
		endAt = actualAt + size
		if endAt > len(window) || start+int64(endAt) > total {
			endAt = len(window)
			if start+int64(endAt) > total {
				endAt = int(total - start)
			}
		}
	}
	end = start + int64(endAt)
	text := string(window[actualAt:endAt])
	if !utf8.ValidString(text) {
		return "", fmt.Errorf("byte range is not valid UTF-8 text")
	}
	for _, r := range text {
		if unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' {
			return "", fmt.Errorf("byte range contains binary control data")
		}
	}
	page := fmt.Sprintf("%s\n[Bytes %d-%d; next start_byte: %d]", text, actual, end, end)
	if end == total {
		page += "\n[End of file]"
	}
	return page, nil
}
