package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"ageage/internal/policy"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkjson"
	"go.starlark.net/starlarkstruct"
	"go.starlark.net/syntax"
)

type Engine struct {
	CallTool      func(context.Context, string, map[string]any) (any, error)
	IsIdempotent  func(context.Context, string, map[string]any) bool
	CallLLM       func(context.Context, string, string, bool) (any, error)
	Notify        func(string)
	NotifyContext func(context.Context, string) error
}

const defaultTimeout = 2 * time.Minute

type Limits struct {
	MaxTokens int
	MaxSteps  uint64
	MaxCalls  int64
	Timeout   time.Duration
}

type execution struct {
	engine *Engine
	limits Limits
	calls  atomic.Int64
}

type threadState struct {
	ctx            context.Context
	worker         bool
	idempotentOnly bool
	stepLimited    bool
}

const stateKey = "workflow"

func (e *Engine) RunFile(ctx context.Context, path, input string, limits Limits) (string, error) {
	return e.run(ctx, path, nil, input, limits)
}

func (e *Engine) RunSource(ctx context.Context, path string, source []byte, input string, limits Limits) (string, error) {
	return e.run(ctx, path, source, input, limits)
}

func (e *Engine) run(ctx context.Context, path string, source any, input string, limits Limits) (string, error) {
	if limits.MaxSteps == 0 {
		limits.MaxSteps = 100000
	}
	if limits.MaxCalls <= 0 {
		limits.MaxCalls = 100
	}
	if limits.Timeout <= 0 {
		limits.Timeout = defaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, limits.Timeout)
	defer cancel()
	if limits.MaxTokens > 0 {
		ctx = context.WithValue(ctx, modelBudgetKey{}, &modelBudget{remaining: limits.MaxTokens})
	}
	exec := &execution{engine: e, limits: limits}
	thread, stop := exec.thread(threadState{ctx: ctx})
	defer stop()
	globals, err := starlark.ExecFileOptions(&syntax.FileOptions{}, thread, path, source, exec.globals())
	if err != nil {
		return "", evaluationError(err)
	}
	fn, ok := globals["run"].(starlark.Callable)
	if !ok {
		return "", fmt.Errorf("%s: expected a callable run(input) entry point", path)
	}
	val, err := starlark.Call(thread, fn, starlark.Tuple{starlark.String(input)}, nil)
	if err != nil {
		return "", evaluationError(err)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if value, ok := starlark.AsString(val); ok {
		return value, nil
	}
	encoded, err := jsonCall(thread, "encode", val)
	if err != nil {
		return "", err
	}
	return string(encoded.(starlark.String)), nil
}

func evaluationError(err error) error {
	var evaluation *starlark.EvalError
	if errors.As(err, &evaluation) {
		return fmt.Errorf("%s: %w", evaluation.Backtrace(), err)
	}
	return err
}

func (e *execution) thread(state threadState) (*starlark.Thread, func() bool) {
	t := &starlark.Thread{Name: "workflow", Print: func(*starlark.Thread, string) {}}
	t.SetLocal(stateKey, &state)
	t.SetMaxExecutionSteps(e.limits.MaxSteps)
	t.OnMaxSteps = func(thread *starlark.Thread) {
		state.stepLimited = true
		thread.Cancel("too many steps")
	}
	stop := context.AfterFunc(state.ctx, func() { t.Cancel(state.ctx.Err().Error()) })
	return t, stop
}

func (e *execution) globals() starlark.StringDict {
	values := starlark.StringDict{
		"json":   starlarkjson.Module,
		"struct": starlark.NewBuiltin("struct", starlarkstruct.Make),
	}
	for name, fn := range map[string]primitive{
		"tool": e.tool, "llm": e.llm, "notify": e.notify, "pmap": e.pmap, "attempt": attempt, "retry": retry,
	} {
		values[name] = starlark.NewBuiltin(name, fn.safely)
	}
	return values
}

type primitive func(*starlark.Thread, *starlark.Builtin, starlark.Tuple, []starlark.Tuple) (starlark.Value, error)

func (fn primitive) safely(t *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (value starlark.Value, err error) {
	defer func() {
		if recover() != nil {
			err = fmt.Errorf("%s: host callback panicked", b.Name())
		}
	}()
	return fn(t, b, args, kwargs)
}

func stateFor(t *starlark.Thread) *threadState { return t.Local(stateKey).(*threadState) }

func (e *execution) charge(state *threadState) error {
	if err := state.ctx.Err(); err != nil {
		return err
	}
	if e.calls.Add(1) > e.limits.MaxCalls {
		return errors.New("workflow host call limit exceeded")
	}
	return nil
}

func (e *execution) tool(t *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var name string
	if err := starlark.UnpackPositionalArgs("tool", args, nil, 1, &name); err != nil {
		return nil, err
	}
	state := stateFor(t)
	if e.engine.CallTool == nil {
		return nil, errors.New("tool callback is unavailable")
	}
	dict := starlark.NewDict(len(kwargs))
	for _, pair := range kwargs {
		if err := dict.SetKey(pair[0], pair[1]); err != nil {
			return nil, err
		}
	}
	encoded, err := jsonCall(t, "encode", dict)
	if err != nil {
		return nil, err
	}
	var mapped map[string]any
	decoder := json.NewDecoder(bytes.NewBufferString(string(encoded.(starlark.String))))
	decoder.UseNumber()
	if err := decoder.Decode(&mapped); err != nil {
		return nil, err
	}
	if state.idempotentOnly && (e.engine.IsIdempotent == nil || !e.engine.IsIdempotent(state.ctx, name, mapped)) {
		return nil, fmt.Errorf("%w: tool %q", errNonIdempotent, name)
	}
	if err := e.charge(state); err != nil {
		return nil, err
	}
	value, err := e.engine.CallTool(state.ctx, name, mapped)
	return hostValue(t, value, err, false)
}

func (e *execution) llm(t *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var prompt string
	tier := "base"
	var jsonMode bool
	if err := starlark.UnpackArgs("llm", args, kwargs, "prompt", &prompt, "tier?", &tier, "json?", &jsonMode); err != nil {
		return nil, err
	}
	state := stateFor(t)
	if state.idempotentOnly {
		return nil, fmt.Errorf("%w: llm", errNonIdempotent)
	}
	if e.engine.CallLLM == nil {
		return nil, errors.New("LLM callback is unavailable")
	}
	if err := e.charge(state); err != nil {
		return nil, err
	}
	value, err := e.engine.CallLLM(state.ctx, prompt, tier, jsonMode)
	return hostValue(t, value, err, jsonMode)
}

func (e *execution) notify(t *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var message string
	if err := starlark.UnpackArgs("notify", args, kwargs, "text", &message); err != nil {
		return nil, err
	}
	state := stateFor(t)
	if state.idempotentOnly {
		return nil, fmt.Errorf("%w: notify", errNonIdempotent)
	}
	if err := e.charge(state); err != nil {
		return nil, err
	}
	if e.engine.NotifyContext != nil {
		if err := e.engine.NotifyContext(state.ctx, message); err != nil {
			return nil, err
		}
		return starlark.None, nil
	}
	if e.engine.Notify == nil {
		return nil, errors.New("notify callback is unavailable")
	}
	e.engine.Notify(message)
	return starlark.None, nil
}

func hostValue(t *starlark.Thread, value any, err error, parse bool) (starlark.Value, error) {
	if err != nil {
		return nil, err
	}
	if parse {
		switch raw := value.(type) {
		case string:
			return jsonCall(t, "decode", starlark.String(raw))
		case []byte:
			return jsonCall(t, "decode", starlark.String(raw))
		case starlark.String:
			return jsonCall(t, "decode", raw)
		}
	}
	if val, ok := value.(starlark.Value); ok {
		return val, nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return jsonCall(t, "decode", starlark.String(encoded))
}

func jsonCall(t *starlark.Thread, name string, value starlark.Value) (starlark.Value, error) {
	fn, err := starlarkjson.Module.Attr(name)
	if err != nil {
		return nil, err
	}
	return starlark.Call(t, fn, starlark.Tuple{value}, nil)
}

func attempt(t *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	fn, err := callable("attempt", args)
	if err != nil {
		return nil, err
	}
	value, err := starlark.Call(t, fn, args[1:], kwargs)
	state := stateFor(t)
	if ctxErr := state.ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if state.stepLimited {
		return nil, err
	}
	var message, category, retryable starlark.Value = starlark.None, starlark.None, starlark.None
	if err != nil {
		value = starlark.None
		message = starlark.String(err.Error())
		if failure, ok := classifiedFailure(err); ok {
			category = starlark.String(failure.Category)
			retryable = starlark.Bool(failure.Retryable)
		}
	}
	return starlarkstruct.FromStringDict(starlark.String("result"), starlark.StringDict{
		"ok": starlark.Bool(err == nil), "value": value, "error": message,
		"category": category, "retryable": retryable,
	}), nil
}

// Starlark wraps host errors in EvalError. Keep unclassified errors distinct
// from a host explicitly saying that a retry is unsafe.
func classifiedFailure(err error) (policy.ErrorEnvelope, bool) {
	var pointer *policy.ErrorEnvelope
	if errors.As(err, &pointer) && pointer != nil {
		return *pointer, true
	}
	var value policy.ErrorEnvelope
	if errors.As(err, &value) {
		return value, true
	}
	return policy.ErrorEnvelope{}, false
}

var errNonIdempotent = errors.New("retry requires idempotent operations; set allow_non_idempotent=True to opt in")

func retry(t *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	fn, err := callable("retry", args)
	if err != nil {
		return nil, err
	}
	// Named controls leave positional arguments available to the called function.
	var options, forwarded []starlark.Tuple
	for _, kw := range kwargs {
		switch string(kw[0].(starlark.String)) {
		case "times", "backoff", "allow_non_idempotent":
			options = append(options, kw)
		default:
			forwarded = append(forwarded, kw)
		}
	}
	arguments := args[1:]
	times, backoff, allow := 3, 2.0, false
	if err := starlark.UnpackArgs("retry", nil, options, "times?", &times, "backoff?", &backoffNumber{&backoff}, "allow_non_idempotent?", &allow); err != nil {
		return nil, err
	}
	if times < 1 || times > 100 || math.IsNaN(backoff) || backoff < 0 || backoff > 60 {
		return nil, errors.New("retry requires 1 to 100 attempts and a backoff between 0 and 60 seconds")
	}
	state := stateFor(t)
	previous := state.idempotentOnly
	state.idempotentOnly = previous || !allow
	defer func() { state.idempotentOnly = previous }()
	delay := time.Duration(backoff * float64(time.Second))
	for i := 0; i < times; i++ {
		if err := state.ctx.Err(); err != nil {
			return nil, err
		}
		var value starlark.Value
		value, err = starlark.Call(t, fn, arguments, forwarded)
		if err == nil || state.stepLimited || errors.Is(err, errNonIdempotent) {
			return value, err
		}
		if failure, ok := classifiedFailure(err); ok && !failure.Retryable {
			return nil, err
		}
		if i+1 == times {
			break
		}
		timer := time.NewTimer(delay)
		select {
		case <-state.ctx.Done():
			timer.Stop()
			return nil, state.ctx.Err()
		case <-timer.C:
		}
		delay = min(delay*2, 60*time.Second)
	}
	return nil, err
}

type backoffNumber struct{ target *float64 }

func (n *backoffNumber) Unpack(value starlark.Value) error {
	number, ok := starlark.AsFloat(value)
	if !ok {
		return errors.New("expected a number")
	}
	*n.target = number
	return nil
}

func callable(name string, args starlark.Tuple) (starlark.Callable, error) {
	if len(args) != 0 {
		if fn, ok := args[0].(starlark.Callable); ok {
			return fn, nil
		}
	}
	return nil, fmt.Errorf("%s requires a callable first argument", name)
}

func (e *execution) pmap(t *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	state := stateFor(t)
	if state.worker {
		return nil, errors.New("nested pmap is forbidden")
	}
	var items starlark.Iterable
	var fn starlark.Callable
	concurrency := 4
	var ignore bool
	if err := starlark.UnpackArgs("pmap", args, kwargs, "items", &items, "fn", &fn, "concurrency?", &concurrency, "ignore_errors?", &ignore); err != nil {
		return nil, err
	}
	if concurrency < 1 || concurrency > 64 {
		return nil, errors.New("pmap concurrency must be between 1 and 64")
	}
	iter := items.Iterate()
	defer iter.Done()
	var inputs []starlark.Value
	var value starlark.Value
	for iter.Next(&value) {
		if err := state.ctx.Err(); err != nil {
			return nil, err
		}
		if len(inputs) == 10000 {
			return nil, errors.New("pmap accepts at most 10000 items")
		}
		inputs = append(inputs, value)
	}
	for _, value := range inputs {
		value.Freeze()
	}
	if function, ok := fn.(*starlark.Function); ok {
		function.Globals().Freeze()
	}
	fn.Freeze()
	ctx, cancel := context.WithCancel(state.ctx)
	defer cancel()
	worker := threadState{ctx: ctx, worker: true, idempotentOnly: state.idempotentOnly}
	values := make([]starlark.Value, len(inputs))
	var next atomic.Int64
	var group sync.WaitGroup
	var once sync.Once
	var failure error
	for range min(concurrency, len(inputs)) {
		group.Go(func() {
			for ctx.Err() == nil {
				index := int(next.Add(1) - 1)
				if index >= len(inputs) {
					return
				}
				value, err := e.mapItem(worker, fn, inputs[index])
				if err != nil {
					value = starlark.None
					if !ignore {
						once.Do(func() { failure = fmt.Errorf("pmap item %d: %w", index, evaluationError(err)); cancel() })
						return
					}
				}
				values[index] = value
			}
		})
	}
	group.Wait()
	if failure != nil {
		return nil, failure
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return starlark.NewList(values), nil
}

func (e *execution) mapItem(state threadState, fn starlark.Callable, input starlark.Value) (value starlark.Value, err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("pmap worker panicked")
		}
	}()
	thread, stop := e.thread(state)
	defer stop()
	return starlark.Call(thread, fn, starlark.Tuple{input}, nil)
}
