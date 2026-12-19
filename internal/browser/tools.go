package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"ageage/internal/policy"
	markdown "github.com/JohannesKaufmann/html-to-markdown/v2"
	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

type browserTool struct {
	browser     *Browser
	meta        policy.ToolMeta
	description string
	schema      json.RawMessage
}

type actionTool struct{ browserTool }

var _ policy.Tool = browserTool{}
var _ policy.ActionClassifier = actionTool{}

func (b *Browser) Tools() []policy.Tool {
	return []policy.Tool{
		browserTool{b, policy.ToolMeta{Name: "browser_navigate", Risk: policy.Medium, Network: true, Timeout: b.config.Timeout}, "Navigate the browser to an HTTP or HTTPS URL.", json.RawMessage(`{"type":"object","additionalProperties":false,"required":["url"],"properties":{"url":{"type":"string","format":"uri"},"wait_until":{"type":"string","enum":["load","domcontentloaded","networkidle","none"],"default":"load"}}}`)},
		actionTool{browserTool{b, policy.ToolMeta{Name: "browser_action", Risk: policy.High, Network: true, Timeout: b.config.Timeout}, "Click, type, scroll, or wait on the current page.", json.RawMessage(`{"type":"object","additionalProperties":false,"required":["action"],"properties":{"action":{"type":"string","enum":["click","type","scroll","wait"]},"selector":{"type":"string"},"value":{"type":"string"}}}`)}},
		browserTool{b, policy.ToolMeta{Name: "browser_content", Risk: policy.Low, ReadOnly: true, Idempotent: true, Timeout: b.config.Timeout}, "Read the current page as Markdown or visible text.", json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"format":{"type":"string","enum":["markdown","text"],"default":"markdown"},"selector":{"type":"string"}}}`)},
		browserTool{b, policy.ToolMeta{Name: "browser_screenshot", Risk: policy.Low, ReadOnly: true, Idempotent: true, Timeout: b.config.Timeout}, "Capture the current page as a PNG image.", json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"full_page":{"type":"boolean","default":false}}}`)},
	}
}

func (t browserTool) Name() string          { return t.meta.Name }
func (t browserTool) Description() string   { return t.description }
func (t browserTool) Meta() policy.ToolMeta { return t.meta }
func (t browserTool) Parameters() any       { return t.schema }

type actionArgs struct {
	Action, Selector string
	Value            *string
}

func (t actionTool) ClassifyAction(raw json.RawMessage) (policy.ActionInfo, error) {
	args, err := parseAction(raw)
	if err != nil {
		return policy.ActionInfo{}, err
	}
	return policy.ActionInfo{Meta: t.Meta(), ActionKey: t.Name() + "/" + args.Action, ActionLabel: args.Action, CanonicalScope: args.Selector}, nil
}

func parseAction(raw json.RawMessage) (actionArgs, error) {
	var args actionArgs
	if err := decode(raw, &args); err != nil {
		return args, err
	}
	switch args.Action {
	case "click", "type":
		if args.Selector == "" {
			return args, invalid("A CSS selector is required for click or type.")
		}
		if args.Action == "type" && args.Value == nil {
			return args, invalid("A value is required for type.")
		}
	case "wait":
		if args.Value != nil {
			if duration, err := time.ParseDuration(*args.Value); err != nil || duration < 0 {
				return args, invalid("Wait value must be a nonnegative duration.")
			}
		}
	case "scroll":
		if args.Value != nil {
			if count, err := strconv.ParseFloat(*args.Value, 64); err != nil || math.IsInf(count, 0) || math.IsNaN(count) {
				return args, invalid("Scroll value must be a finite pixel offset.")
			}
		}
	default:
		return args, invalid("Action must be click, type, scroll, or wait.")
	}
	return args, nil
}

func (t browserTool) Execute(ctx context.Context, raw json.RawMessage) (policy.ToolResult, error) {
	switch t.Name() {
	case "browser_navigate":
		var args struct {
			URL  string
			Wait string `json:"wait_until"`
		}
		if err := decode(raw, &args); err != nil {
			return policy.ToolResult{}, err
		}
		target, err := parseURL(args.URL)
		if err != nil {
			return policy.ToolResult{}, invalid(err.Error())
		}
		switch args.Wait {
		case "", "load", "domcontentloaded", "networkidle", "none":
		default:
			return policy.ToolResult{}, invalid("Unsupported navigation wait condition.")
		}
		validationCtx, cancel := context.WithTimeout(ctx, t.browser.config.Timeout)
		defer cancel()
		if err := t.browser.validate(validationCtx, target); err != nil {
			return policy.ToolResult{}, policy.ErrorEnvelope{Category: policy.NetworkBlocked, Message: err.Error()}
		}
		return t.browser.use(validationCtx, true, func(page *rod.Page) (policy.ToolResult, error) {
			if err := navigate(page, target.String(), args.Wait); err != nil {
				return policy.ToolResult{}, err
			}
			info, err := page.Info()
			if err != nil {
				return policy.ToolResult{}, err
			}
			return policy.ToolResult{Text: info.Title + "\n" + info.URL}, nil
		})
	case "browser_action":
		args, err := parseAction(raw)
		if err != nil {
			return policy.ToolResult{}, err
		}
		return t.browser.use(ctx, false, func(page *rod.Page) (policy.ToolResult, error) {
			if err := perform(page, args); err != nil {
				return policy.ToolResult{}, err
			}
			return policy.ToolResult{Text: "Browser action completed."}, nil
		})
	case "browser_content":
		var args struct{ Format, Selector string }
		if err := decode(raw, &args); err != nil {
			return policy.ToolResult{}, err
		}
		if args.Format != "" && args.Format != "markdown" && args.Format != "text" {
			return policy.ToolResult{}, invalid("Format must be markdown or text.")
		}
		return t.browser.use(ctx, false, func(page *rod.Page) (policy.ToolResult, error) {
			selector := args.Selector
			if selector == "" {
				selector = "body"
			}
			element, err := page.Element(selector)
			if err != nil {
				return policy.ToolResult{}, err
			}
			if args.Format == "text" {
				text, err := element.Text()
				return policy.ToolResult{Text: text}, err
			}
			html, err := element.HTML()
			if err != nil {
				return policy.ToolResult{}, err
			}
			text, err := markdown.ConvertString(html)
			return policy.ToolResult{Text: text}, err
		})
	default:
		var args struct {
			FullPage bool `json:"full_page"`
		}
		if err := decode(raw, &args); err != nil {
			return policy.ToolResult{}, err
		}
		return t.browser.use(ctx, false, func(page *rod.Page) (policy.ToolResult, error) {
			data, err := page.Screenshot(args.FullPage, &proto.PageCaptureScreenshot{Format: proto.PageCaptureScreenshotFormatPng})
			if err != nil {
				return policy.ToolResult{}, err
			}
			return policy.ToolResult{Parts: []policy.ImagePart{{Data: data, MIMEType: "image/png"}}}, nil
		})
	}
}

func navigate(page *rod.Page, target, wait string) error {
	ctx, cancel := context.WithCancel(page.GetContext())
	defer cancel()
	page = page.Context(ctx)
	var idle func()
	var domReady func()
	switch wait {
	case "domcontentloaded":
		domReady = page.WaitEvent(&proto.PageDomContentEventFired{})
	case "networkidle":
		idle = page.WaitRequestIdle(500*time.Millisecond, nil, nil, nil)
	}
	if err := page.Navigate(target); err != nil {
		return err
	}
	switch wait {
	case "none":
		return nil
	case "domcontentloaded":
		domReady()
	case "networkidle":
		if err := page.WaitLoad(); err != nil {
			return err
		}
		idle()
	default:
		return page.WaitLoad()
	}
	return ctx.Err()
}

func perform(page *rod.Page, args actionArgs) error {
	var element *rod.Element
	if args.Selector != "" {
		var err error
		element, err = page.Element(args.Selector)
		if err != nil {
			return err
		}
	}
	switch args.Action {
	case "click":
		return element.Click(proto.InputMouseButtonLeft, 1)
	case "type":
		return element.Input(*args.Value)
	case "scroll":
		if args.Value == nil && element != nil {
			return element.ScrollIntoView()
		}
		offset := float64(600)
		if args.Value != nil {
			offset, _ = strconv.ParseFloat(*args.Value, 64)
		}
		if element != nil {
			_, err := element.Eval("(offset) => this.scrollBy(0, offset)", offset)
			return err
		}
		return page.Mouse.Scroll(0, offset, 1)
	case "wait":
		if args.Value == nil {
			if element != nil {
				return element.WaitVisible()
			}
			return page.WaitLoad()
		}
		duration, _ := time.ParseDuration(*args.Value)
		timer := time.NewTimer(duration)
		defer timer.Stop()
		select {
		case <-timer.C:
			return nil
		case <-page.GetContext().Done():
			return page.GetContext().Err()
		}
	default:
		return fmt.Errorf("unknown browser action %q", args.Action)
	}
}

func decode(raw json.RawMessage, dest any) error {
	if !json.Valid(raw) || !strings.HasPrefix(strings.TrimSpace(string(raw)), "{") {
		return invalid("Expected a JSON object.")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dest); err != nil {
		return invalid(err.Error())
	}
	return nil
}

func invalid(message string) error {
	return policy.ErrorEnvelope{Category: policy.InvalidArgs, Message: message}
}
