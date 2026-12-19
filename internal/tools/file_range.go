package tools

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"ageage/internal/policy"
)

const (
	defaultReadLines = 200
	maxReadBytes     = 20480
)

type textPage struct {
	body string
	next int64
	eof  bool
}

func readLinePage(ctx context.Context, input io.Reader, start int64, count, budget int) (textPage, error) {
	reader := bufio.NewReaderSize(input, budget+2)
	var out strings.Builder
	line := int64(1)
	var offset int64
	for ; line < start; line++ {
		for {
			if err := ctx.Err(); err != nil {
				return textPage{}, err
			}
			data, err := reader.ReadSlice('\n')
			offset += int64(len(data))
			if errors.Is(err, io.EOF) {
				if len(data) > 0 {
					line++
				}
				return textPage{next: int64(line), eof: true}, nil
			}
			if !errors.Is(err, bufio.ErrBufferFull) {
				if err != nil {
					return textPage{}, err
				}
				break
			}
		}
	}
	for emitted := 0; emitted < count; emitted++ {
		if err := ctx.Err(); err != nil {
			return textPage{}, err
		}
		data, err := reader.ReadSlice('\n')
		atEnd := errors.Is(err, io.EOF)
		tooLong := errors.Is(err, bufio.ErrBufferFull)
		if err != nil && !atEnd && !tooLong {
			return textPage{}, err
		}
		if atEnd && len(data) == 0 {
			return textPage{out.String(), int64(line), true}, nil
		}
		text := strings.TrimSuffix(string(data), "\n")
		text = strings.TrimSuffix(text, "\r")
		numbered := fmt.Sprintf("%d: %s", line, text)
		separator := 0
		if emitted > 0 {
			separator = 1
		}
		if tooLong || len(numbered)+out.Len()+separator > budget {
			if emitted == 0 {
				return textPage{}, &policy.ErrorEnvelope{
					Category: "limit_exceeded",
					Message:  fmt.Sprintf("Line %d exceeds the %d-byte line budget.", line, budget),
					Hint:     fmt.Sprintf("Use mode=byte with start_byte=%d to read this line in pages.", offset),
				}
			}
			return textPage{out.String(), int64(line), false}, nil
		}
		if !utf8.ValidString(text) {
			return textPage{}, fail(policy.InvalidArgs, "The requested line contains invalid UTF-8.")
		}
		if separator != 0 {
			out.WriteByte('\n')
		}
		out.WriteString(numbered)
		line++
		if atEnd {
			return textPage{out.String(), int64(line), true}, nil
		}
	}
	_, err := reader.Peek(1)
	if err != nil && !errors.Is(err, io.EOF) {
		return textPage{}, err
	}
	return textPage{out.String(), int64(line), errors.Is(err, io.EOF)}, nil
}

func readBytePage(input io.ReadSeeker, start, total int64, budget int) (textPage, error) {
	if start > total {
		return textPage{}, fail(policy.InvalidArgs, "start_byte is beyond the end of the file.")
	}
	if _, err := input.Seek(start, io.SeekStart); err != nil {
		return textPage{}, err
	}
	reader := bufio.NewReaderSize(input, budget+utf8.UTFMax)
	// A caller-supplied offset can be inside a rune. Resume at the next boundary.
	for skipped := 0; start < total && skipped < utf8.UTFMax-1; skipped++ {
		first, err := reader.Peek(1)
		if err != nil {
			return textPage{}, err
		}
		if utf8.RuneStart(first[0]) {
			break
		}
		_, _ = reader.Discard(1)
		start++
	}
	var out strings.Builder
	for start+int64(out.Len()) < total && out.Len() < budget {
		r, size, err := reader.ReadRune()
		if err != nil {
			return textPage{}, err
		}
		if r == utf8.RuneError && size == 1 {
			return textPage{}, fail(policy.InvalidArgs, "The requested byte range contains invalid UTF-8.")
		}
		if out.Len()+size > budget {
			if out.Len() == 0 {
				return textPage{}, fail(policy.InvalidArgs, "max_bytes is too small for the next UTF-8 character.")
			}
			break
		}
		out.WriteRune(r)
	}
	next := start + int64(out.Len())
	return textPage{out.String(), next, next == total}, nil
}
