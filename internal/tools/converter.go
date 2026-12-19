package tools

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"ageage/internal/policy"
	"ageage/internal/sandbox"
)

type ConverterCommand struct {
	Command string
	// Args may contain {input} and {output} placeholders. Empty Args uses the
	// input filename as the sole argument and reads text from standard output.
	Args    []string
	Timeout time.Duration
}

type ConverterOptions struct {
	Sandbox  sandbox.Config
	TempDir  string
	Commands map[string]ConverterCommand
}

type conversionKey struct {
	digest    [sha256.Size]byte
	extension string
}

type Converter struct {
	options ConverterOptions
	mu      sync.Mutex
	cache   map[conversionKey]string
	order   []conversionKey
}

func NewConverter(options ConverterOptions) *Converter {
	options.Commands = maps.Clone(options.Commands)
	for extension, command := range options.Commands {
		command.Args = append([]string(nil), command.Args...)
		options.Commands[extension] = command
	}
	return &Converter{options: options, cache: make(map[conversionKey]string)}
}

func inputExtension(name string) string {
	return strings.TrimPrefix(strings.ToLower(filepath.Ext(name)), ".")
}

func (c *Converter) extension(input openedInput, detectedType string) string {
	if c == nil {
		return ""
	}
	extension := inputExtension(input.name)
	if c.options.Commands[extension].Command != "" {
		return extension
	}
	if detectedType == "application/pdf" && c.options.Commands["pdf"].Command != "" {
		return "pdf"
	}
	mediaType, _, _ := mime.ParseMediaType(input.mediaType)
	switch mediaType {
	case "application/vnd.openxmlformats-officedocument.wordprocessingml.document":
		extension = "docx"
	case "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":
		extension = "xlsx"
	case "application/vnd.openxmlformats-officedocument.presentationml.presentation":
		extension = "pptx"
	default:
		return ""
	}
	if c.options.Commands[extension].Command != "" {
		return extension
	}
	return ""
}

func (c *Converter) convert(ctx context.Context, input openedInput, extension string) (string, error) {
	const maxInput = 32 << 20
	const maxOutput = 4 << 20
	command := c.options.Commands[extension]
	ctx, cancel := context.WithTimeout(ctx, defaultDuration(command.Timeout, time.Minute))
	defer cancel()
	if input.info.Size() > maxInput {
		return "", fail("limit_exceeded", "The document exceeds the 32 MiB converter input limit.")
	}
	dir, err := os.MkdirTemp(c.options.TempDir, "ageage-convert-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	dir, err = filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	in := filepath.Join(dir, "input."+extension)
	outDir := filepath.Join(dir, "output")
	if err := os.Mkdir(outDir, 0700); err != nil {
		return "", err
	}
	out := filepath.Join(outDir, "text.txt")
	copyFile, err := os.OpenFile(in, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(copyFile, hash), io.LimitReader(cancelReader{ctx, input.file}, maxInput+1))
	if err := errors.Join(err, copyFile.Close()); err != nil {
		return "", err
	}
	if n > maxInput {
		return "", fail("limit_exceeded", "The document exceeds the 32 MiB converter input limit.")
	}
	key := conversionKey{extension: extension}
	copy(key.digest[:], hash.Sum(nil))
	c.mu.Lock()
	cached, ok := c.cache[key]
	c.mu.Unlock()
	if ok {
		return cached, nil
	}

	args := []string{command.Command}
	if len(command.Args) == 0 {
		args = append(args, in)
	}
	writesFile := false
	for _, arg := range command.Args {
		writesFile = writesFile || strings.Contains(arg, "{output}")
		args = append(args, strings.NewReplacer("{input}", in, "{output}", out).Replace(arg))
	}
	cfg := c.options.Sandbox
	cfg.RO, cfg.RW = nil, nil
	spec := sandbox.RunSpec{Args: args, WorkDir: outDir}
	if cfg.Backend == "bwrap" {
		spec.ExtraRO, spec.ExtraRW, spec.DenyNet = []string{in}, []string{outDir}, true
	}
	label := fmt.Sprintf("Document converter %q for .%s", filepath.Base(command.Command), extension)
	cmd, err := sandbox.BuildCommand(ctx, cfg, spec)
	if err != nil {
		return "", fail(policy.SandboxError, label+": "+err.Error())
	}
	stdout, stderr, truncated, err := sandbox.RunCaptured(ctx, cmd, maxOutput)
	if err != nil {
		return "", processFailure(ctx, err, stderr, label)
	}
	if writesFile {
		root, err := os.OpenRoot(outDir)
		if err != nil {
			return "", err
		}
		defer root.Close()
		p := rootedPath{root: root, name: filepath.Base(out), path: out}
		file, _, err := p.open()
		if errors.Is(err, os.ErrNotExist) {
			return "", fail("upstream_error", label+" exited successfully without creating the requested {output} file.")
		}
		if err != nil {
			return "", err
		}
		defer file.Close()
		stdout, err = readBounded(file, maxOutput)
		if err != nil {
			return "", err
		}
	} else if truncated {
		return "", fail("limit_exceeded", label+" exceeded the 4 MiB capture limit.")
	}
	if !utf8.Valid(stdout) {
		return "", fail("upstream_error", label+" did not return UTF-8 text.")
	}
	result := string(stdout)
	c.mu.Lock()
	defer c.mu.Unlock()
	if previous, ok := c.cache[key]; ok {
		return previous, nil
	}
	const cacheEntries = 8
	if len(c.order) == cacheEntries {
		delete(c.cache, c.order[0])
		c.order = c.order[1:]
	}
	c.cache[key] = result
	c.order = append(c.order, key)
	return result, nil
}

type cancelReader struct {
	ctx context.Context
	io.Reader
}

func (r cancelReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func defaultDuration(value, fallback time.Duration) time.Duration {
	if value <= 0 {
		return fallback
	}
	return value
}
