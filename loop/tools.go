package loop

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"runtime/debug"
	"slices"
	"strings"
	"sync"

	"charm.land/fantasy"
	"charm.land/fantasy/jsonrepair"
	"charm.land/fantasy/schema"
)

var (
	errInterrupted = errors.New("tool execution was interrupted before its result was recorded; side effects may or may not have happened, check before retrying")
	errCanceled    = errors.New("tool call was not executed: the run was canceled before it started")
	errCanceledRun = errors.New("tool call was canceled while running; side effects may or may not have happened, check before retrying")
)

// SchemaTool 提供完整的 input schema（保留 $defs 等），优先于 Info 的 Parameters/Required。
// 返回值会被原地规范化，每次须返回新的 map。
type SchemaTool interface {
	InputSchema() map[string]any
}

type toolSet map[string]fantasy.AgentTool

func newToolSet(tools []fantasy.AgentTool) (toolSet, error) {
	ts := make(toolSet, len(tools))
	for _, t := range tools {
		name := t.Info().Name
		if _, dup := ts[name]; dup {
			return nil, fmt.Errorf("%w: %s", ErrDuplicateTool, name)
		}
		ts[name] = t
	}
	return ts, nil
}

func wireTools(tools []fantasy.AgentTool) []fantasy.Tool {
	out := make([]fantasy.Tool, 0, len(tools))
	for _, t := range tools {
		info := t.Info()
		input := map[string]any{"type": "object", "properties": info.Parameters, "required": info.Required}
		if st, ok := t.(SchemaTool); ok {
			if s := st.InputSchema(); s != nil {
				input = s
			}
		}
		schema.Normalize(input)
		out = append(out, fantasy.FunctionTool{
			Name:            info.Name,
			Description:     info.Description,
			InputSchema:     input,
			ProviderOptions: t.ProviderOptions(),
		})
	}
	return out
}

func validateAndRepair(call fantasy.ToolCallContent, ts toolSet) fantasy.ToolCallContent {
	err := validate(call, ts)
	if err == nil {
		return call
	}
	if fixed, rerr := jsonrepair.RepairJSON(call.Input); rerr == nil && fixed != call.Input {
		repaired := call
		repaired.Input = fixed
		if validate(repaired, ts) == nil {
			return repaired
		}
	}
	call.Invalid = true
	call.ValidationError = err
	return call
}

func validate(call fantasy.ToolCallContent, ts toolSet) error {
	t, ok := ts[call.ToolName]
	if !ok {
		names := slices.Sorted(maps.Keys(ts))
		return fmt.Errorf("tool not found: %s. Available tools: %s", call.ToolName, strings.Join(names, ", "))
	}
	var input map[string]any
	if err := json.Unmarshal([]byte(call.Input), &input); err != nil {
		return fmt.Errorf("invalid JSON input: %w", err)
	}
	for _, req := range t.Info().Required {
		if _, ok := input[req]; !ok {
			return fmt.Errorf("missing required parameter: %s", req)
		}
	}
	return nil
}

// execute 执行一批调用，返回顺序与 calls 一致。Info().Parallel 的工具并发（受 MaxParallel 限制），其余按序执行。
// 工具自身的失败、panic 都转成错误结果交给模型，不中止 Run。
func (r *run) execute(ctx context.Context, calls []fantasy.ToolCallContent) []fantasy.ToolResultContent {
	results := make([]fantasy.ToolResultContent, len(calls))
	maxPar := r.a.MaxParallel
	if maxPar <= 0 {
		maxPar = DefaultMaxParallel
	}
	sem := make(chan struct{}, maxPar)
	var wg sync.WaitGroup
	one := func(i int) {
		results[i] = r.stamp(r.executeOne(ctx, calls[i]))
		r.req.Emit(r.resultEvent(results[i]))
	}
	for i, c := range calls {
		if t, ok := r.ts[c.ToolName]; ok && !c.Invalid && t.Info().Parallel {
			sem <- struct{}{}
			wg.Go(func() {
				defer func() { <-sem }()
				one(i)
			})
			continue
		}
		one(i)
	}
	wg.Wait()
	return results
}

func (r *run) executeOne(ctx context.Context, c fantasy.ToolCallContent) fantasy.ToolResultContent {
	if c.Invalid {
		return errorResult(c, c.ValidationError)
	}
	if ctx.Err() != nil {
		return errorResult(c, errCanceled)
	}
	call := fantasy.ToolCall{ID: c.ToolCallID, Name: c.ToolName, Input: c.Input}
	resp, err := runSafely(withProgress(ctx, call, ToolResultID(r.toolRow, call.ID), r.req.Emit), r.ts[c.ToolName], call)
	if err != nil {
		resp = fantasy.NewTextErrorResponse(err.Error())
	}
	// 执行中被取消：工具各自的报错（如 "context canceled"）换成统一文案，正常返回的结果照留。
	if resp.IsError && ctx.Err() != nil {
		resp = fantasy.NewTextErrorResponse(errCanceledRun.Error())
	}
	resp.Content = r.overflow(context.WithoutCancel(ctx), resp.Content)
	out := fantasy.ToolResultContent{ToolCallID: c.ToolCallID, ToolName: c.ToolName, ClientMetadata: resp.Metadata, StopTurn: resp.StopTurn}
	switch {
	case resp.IsError:
		out.Result = fantasy.ToolResultOutputContentError{Error: errors.New(resp.Content)}
	case resp.Type == "image", resp.Type == "media":
		out.Result = fantasy.ToolResultOutputContentMedia{Data: base64.StdEncoding.EncodeToString(resp.Data), MediaType: resp.MediaType, Text: resp.Content}
	default:
		out.Result = fantasy.ToolResultOutputContentText{Text: resp.Content}
	}
	return out
}

func runSafely(ctx context.Context, t fantasy.AgentTool, call fantasy.ToolCall) (resp fantasy.ToolResponse, err error) {
	defer func() {
		if p := recover(); p != nil {
			resp, err = fantasy.NewTextErrorResponse(fmt.Sprintf("tool %q panicked: %v\n\n%s", call.Name, p, debug.Stack())), nil
		}
	}()
	return t.Run(ctx, call)
}

func (r *run) stamp(res fantasy.ToolResultContent) fantasy.ToolResultContent {
	if !r.a.StampTime {
		return res
	}
	return stampResult(res, now())
}

func errorResult(c fantasy.ToolCallContent, err error) fantasy.ToolResultContent {
	return fantasy.ToolResultContent{ToolCallID: c.ToolCallID, ToolName: c.ToolName, Result: fantasy.ToolResultOutputContentError{Error: err}}
}

func (r *run) resultEvent(res fantasy.ToolResultContent) Event {
	return Event{Type: EventToolResult, MessageID: ToolResultID(r.toolRow, res.ToolCallID), ToolCallID: res.ToolCallID, ToolName: res.ToolName,
		Output: outputText(res.Result), IsError: IsErrorResult(res.Result), Metadata: res.ClientMetadata}
}

// IsErrorResult 是工具结果"出错"的唯一判断，流式事件与落库后的快照都用它。
func IsErrorResult(o fantasy.ToolResultOutputContent) bool {
	_, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentError](o)
	return ok
}

// outputText 取工具结果的文本：错误取错误信息，媒体取附带的说明。
func outputText(o fantasy.ToolResultOutputContent) string {
	if v, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](o); ok {
		return v.Text
	}
	if v, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentError](o); ok && v.Error != nil {
		return v.Error.Error()
	}
	if v, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentMedia](o); ok {
		return v.Text
	}
	return ""
}

func toolMessage(results []fantasy.ToolResultContent) fantasy.Message {
	parts := make([]fantasy.MessagePart, 0, len(results))
	for _, r := range results {
		parts = append(parts, toolResultPart(r))
	}
	return fantasy.Message{Role: fantasy.MessageRoleTool, Content: parts}
}

func toolResultPart(r fantasy.ToolResultContent) fantasy.ToolResultPart {
	return fantasy.ToolResultPart{
		ToolCallID:       r.ToolCallID,
		Output:           r.Result,
		ProviderExecuted: r.ProviderExecuted,
		ProviderOptions:  fantasy.ProviderOptions(r.ProviderMetadata),
		ClientMetadata:   r.ClientMetadata,
	}
}
