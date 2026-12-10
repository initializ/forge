package runtime

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/initializ/forge/forge-core/a2a"
	"github.com/initializ/forge/forge-core/llm"
	"github.com/initializ/forge/forge-core/observability"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// awsKeyFixture is a deliberately obvious secret shape used across the
// capture-content tests so the scrub-vs-raw assertions stay readable.
const awsKeyFixture = "AKIAIOSFODNN7EXAMPLE"

// findAttr returns the string value of a span attribute by key, with
// `ok=true` only when the key was set on the span. Distinguishes
// "attribute absent" (the metadata-only signal) from "attribute set
// to the empty string" (which the executor should never produce).
func findAttr(span sdktrace.ReadOnlySpan, key string) (string, bool) {
	for _, kv := range span.Attributes() {
		if string(kv.Key) == key {
			return kv.Value.AsString(), true
		}
	}
	return "", false
}

func runOnePromptOneCompletion(t *testing.T, tracingCfg observability.TracingConfig, prompt, completion string) sdktrace.ReadOnlySpan {
	t.Helper()
	rec, _ := runContentTrace(t, tracingCfg, prompt, llm.ChatMessage{Role: llm.RoleAssistant, Content: completion}, &mockToolExecutor{})
	return requireContentSpan(t, rec, "llm.completion")
}

func runContentTrace(t *testing.T, tracingCfg observability.TracingConfig, prompt string, completion llm.ChatMessage, tools ToolExecutor) (*observability.SpanRecorder, *a2a.Message) {
	t.Helper()

	tp, rec := observability.NewTestTracerProvider()
	SetTracerProvider(tp)
	t.Cleanup(func() {
		ResetTracerProviderForTest()
		_ = tp.Shutdown(context.Background())
	})

	client := &mockLLMClient{
		chatFunc: func(_ context.Context, _ *llm.ChatRequest) (*llm.ChatResponse, error) {
			return &llm.ChatResponse{
				Message:      completion,
				Usage:        llm.UsageInfo{InputTokens: 50, OutputTokens: 10},
				FinishReason: "stop",
			}, nil
		},
	}

	exec := NewLLMExecutor(LLMExecutorConfig{
		Client:        client,
		Tools:         tools,
		SystemPrompt:  "system instructions",
		MaxIterations: 3,
		ModelName:     "test-model",
		Provider:      "anthropic",
		TracingConfig: tracingCfg,
	})

	task := &a2a.Task{ID: "task-content", History: []a2a.Message{
		{Role: a2a.MessageRoleUser, Parts: []a2a.Part{a2a.NewTextPart("previous request")}},
		{Role: a2a.MessageRoleAgent, Parts: []a2a.Part{a2a.NewTextPart("previous answer")}},
	}}
	msg := &a2a.Message{Role: a2a.MessageRoleUser, Parts: []a2a.Part{{Kind: a2a.PartKindText, Text: prompt}}}
	answer, err := exec.Execute(context.Background(), task, msg)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	return rec, answer
}

func requireContentSpan(t *testing.T, rec *observability.SpanRecorder, name string) sdktrace.ReadOnlySpan {
	t.Helper()
	span, ok := rec.FindSpan(name)
	if !ok {
		t.Fatalf("missing %s span", name)
	}
	return span
}

// TestExecute_CaptureContentTrue_StampsRedactedPromptOnLLMSpan —
// issue #130 acceptance case. Operator opts in (CaptureContent=true,
// Redact=true), sends a prompt containing an AWS access key shape.
// The gen_ai.input.messages attribute must be present and the raw key must
// NOT appear in its value.
func TestExecute_CaptureContentTrue_StampsRedactedPromptOnLLMSpan(t *testing.T) {
	cfg := observability.TracingConfig{CaptureContent: true, Redact: true}
	span := runOnePromptOneCompletion(t, cfg,
		"deploy with key "+awsKeyFixture+" and reboot",
		"ok",
	)

	got, ok := findAttr(span, observability.AttrGenAIInputMessages)
	if !ok {
		t.Fatal("gen_ai.input.messages attribute missing — CaptureContent=true did not stamp")
	}
	if strings.Contains(got, awsKeyFixture) {
		t.Errorf("raw AWS key survived redaction on gen_ai.input.messages:\n%s", got)
	}
	if !strings.Contains(got, RedactionMarker) {
		t.Errorf("expected redaction marker %q in gen_ai.input.messages; got %q", RedactionMarker, got)
	}
}

// TestExecute_CaptureContentTrue_RedactFalse_StampsRawPromptOnLLMSpan
// is the enterprise raw-capture path — operator explicitly turned
// redaction off, accepting that span attributes will carry verbatim
// content. The cap is still applied but the secret is NOT scrubbed.
func TestExecute_CaptureContentTrue_RedactFalse_StampsRawPromptOnLLMSpan(t *testing.T) {
	cfg := observability.TracingConfig{CaptureContent: true, Redact: false}
	span := runOnePromptOneCompletion(t, cfg,
		"key="+awsKeyFixture,
		"done",
	)

	got, ok := findAttr(span, observability.AttrGenAIInputMessages)
	if !ok {
		t.Fatal("gen_ai.input.messages missing")
	}
	if !strings.Contains(got, awsKeyFixture) {
		t.Errorf("Redact=false must preserve raw content; expected raw key in span attribute, got %q", got)
	}
	if strings.Contains(got, RedactionMarker) {
		t.Errorf("Redact=false must not insert redaction marker; got %q", got)
	}
}

// TestExecute_CaptureContentFalse_NoContentAttribute pins the default
// posture. With no opt-in, the gen_ai.input.messages / gen_ai.output.messages
// attributes are absent — not set to empty string. Backends that
// look for "is the key present?" must see "no" so the
// metadata-only contract holds.
func TestExecute_CaptureContentFalse_NoContentAttribute(t *testing.T) {
	cfg := observability.TracingConfig{CaptureContent: false}
	span := runOnePromptOneCompletion(t, cfg,
		"any prompt with "+awsKeyFixture,
		"any completion",
	)

	if _, ok := findAttr(span, observability.AttrGenAIInputMessages); ok {
		t.Errorf("CaptureContent=false must not set gen_ai.input.messages")
	}
	if _, ok := findAttr(span, observability.AttrGenAIOutputMessages); ok {
		t.Errorf("CaptureContent=false must not set gen_ai.output.messages")
	}
}

// TestExecute_LargePrompt_TruncatesWithSameMarkerAsAudit verifies the
// cross-pipeline parity invariant — span content trimmed by the cap
// produces a marker byte-identical to what the audit
// payload-capture path produces for the same input.
func TestExecute_LargePrompt_TruncatesWithSameMarkerAsAudit(t *testing.T) {
	// 8 KiB of recognizable filler — twice the default span cap.
	bigPrompt := strings.Repeat("payload-", 1024)

	cfg := observability.TracingConfig{CaptureContent: true, Redact: false}
	span := runOnePromptOneCompletion(t, cfg, bigPrompt, "ok")

	got, ok := findAttr(span, observability.AttrGenAIInputMessages)
	if !ok {
		t.Fatal("gen_ai.input.messages missing")
	}

	// The executor serializes the messages into a JSON array, so the
	// audited input we compare against is the same JSON form. We use
	// the same helper the executor uses to produce that string, then
	// apply the same cap, and assert byte equality with the span
	// attribute's value.
	serialized := serializeChatMessages([]llm.ChatMessage{
		{Role: llm.RoleSystem, Content: "system instructions"},
		{Role: llm.RoleUser, Content: "previous request"},
		{Role: llm.RoleAssistant, Content: "previous answer"},
		{Role: llm.RoleUser, Content: bigPrompt},
	})
	wantTruncated := TruncateForAudit(serialized, DefaultSpanContentCapBytes)

	if got != wantTruncated {
		t.Errorf("span content truncation diverged from audit truncation for the same input\n  span:  %q\n  audit: %q",
			got, wantTruncated)
	}
	if !strings.Contains(got, "[truncated:") {
		t.Errorf("expected truncation marker in gen_ai.input.messages; got prefix %q…", got[:64])
	}
}

// TestExecute_CaptureContentTrue_StampsCompletionOnLLMSpan covers the
// happy completion path — when CaptureContent=true, the model's
// response text appears on the llm.completion span (post-success,
// before End) as a structured single-element messages array
// matching the current OTel GenAI semconv.
func TestExecute_CaptureContentTrue_StampsCompletionOnLLMSpan(t *testing.T) {
	cfg := observability.TracingConfig{CaptureContent: true, Redact: false}
	span := runOnePromptOneCompletion(t, cfg, "question", "the answer is 42")

	got, ok := findAttr(span, observability.AttrGenAIOutputMessages)
	if !ok {
		t.Fatal("gen_ai.output.messages missing")
	}

	// Must be JSON: a single-element [{role,content}] array.
	var msgs []llm.ChatMessage
	if err := json.Unmarshal([]byte(got), &msgs); err != nil {
		t.Fatalf("gen_ai.output.messages is not a JSON message array: %v\nvalue: %s", err, got)
	}
	if len(msgs) != 1 {
		t.Fatalf("expected exactly 1 output message, got %d: %v", len(msgs), msgs)
	}
	if msgs[0].Role != llm.RoleAssistant {
		t.Errorf("output message role = %q; want %q", msgs[0].Role, llm.RoleAssistant)
	}
	if msgs[0].Content != "the answer is 42" {
		t.Errorf("output message content = %q; want %q", msgs[0].Content, "the answer is 42")
	}
}

// An assistant reply with neither text nor tool calls omits the output attribute.
func TestExecute_CaptureContentTrue_EmptyCompletion_SkipsAttribute(t *testing.T) {
	cfg := observability.TracingConfig{CaptureContent: true, Redact: false}
	span := runOnePromptOneCompletion(t, cfg, "question", "")

	if _, ok := findAttr(span, observability.AttrGenAIOutputMessages); ok {
		t.Errorf("empty completion must not stamp gen_ai.output.messages attribute")
	}
}

// runOneToolCall exercises the executor with one tool-call iteration
// so the test focuses on the tool.<name> span attributes. Returns the
// recorded tool span.
func runOneToolCall(t *testing.T, tracingCfg observability.TracingConfig, toolArgs, toolResult string) sdktrace.ReadOnlySpan {
	t.Helper()

	tp, rec := observability.NewTestTracerProvider()
	SetTracerProvider(tp)
	t.Cleanup(func() {
		ResetTracerProviderForTest()
		_ = tp.Shutdown(context.Background())
	})

	turn := 0
	client := &mockLLMClient{
		chatFunc: func(_ context.Context, _ *llm.ChatRequest) (*llm.ChatResponse, error) {
			turn++
			if turn == 1 {
				return &llm.ChatResponse{
					Message: llm.ChatMessage{
						Role: llm.RoleAssistant,
						ToolCalls: []llm.ToolCall{{
							ID:       "tc-1",
							Type:     "function",
							Function: llm.FunctionCall{Name: "echo", Arguments: toolArgs},
						}},
					},
					FinishReason: "tool_calls",
				}, nil
			}
			return &llm.ChatResponse{
				Message:      llm.ChatMessage{Role: llm.RoleAssistant, Content: "done"},
				FinishReason: "stop",
			}, nil
		},
	}
	tools := &mockToolExecutor{
		executeFunc: func(_ context.Context, _ string, _ json.RawMessage) (string, error) {
			return toolResult, nil
		},
	}

	exec := NewLLMExecutor(LLMExecutorConfig{
		Client:        client,
		Tools:         tools,
		MaxIterations: 3,
		ModelName:     "test-model",
		Provider:      "anthropic",
		TracingConfig: tracingCfg,
	})
	if _, err := exec.Execute(context.Background(),
		&a2a.Task{ID: "task-tool-content"},
		&a2a.Message{Role: a2a.MessageRoleUser, Parts: []a2a.Part{{Kind: a2a.PartKindText, Text: "go"}}}); err != nil {
		t.Fatalf("Execute: %v", err)
	}

	span, ok := rec.FindSpan("tool.echo")
	if !ok {
		t.Fatal("missing tool.echo span")
	}
	return span
}

// TestExecute_CaptureContentTrue_StampsToolArgsAndResult exercises the
// tool-side mirror of the LLM-span content tests. Args from the
// LLM-emitted tool call land at gen_ai.tool.call.arguments; tool
// stdout/return lands at gen_ai.tool.call.result; both go through the
// same redact + truncate pipeline.
func TestExecute_CaptureContentTrue_StampsToolArgsAndResult(t *testing.T) {
	cfg := observability.TracingConfig{CaptureContent: true, Redact: true}
	span := runOneToolCall(t, cfg, `{"target":"`+awsKeyFixture+`"}`, "deleted "+awsKeyFixture)

	args, ok := findAttr(span, observability.AttrGenAIToolCallArguments)
	if !ok {
		t.Error("gen_ai.tool.call.arguments missing when CaptureContent=true")
	} else {
		if strings.Contains(args, awsKeyFixture) {
			t.Errorf("raw AWS key survived redaction on gen_ai.tool.call.arguments: %q", args)
		}
		if !strings.Contains(args, RedactionMarker) {
			t.Errorf("expected redaction marker in gen_ai.tool.call.arguments; got %q", args)
		}
	}

	result, ok := findAttr(span, observability.AttrGenAIToolCallResult)
	if !ok {
		t.Error("gen_ai.tool.call.result missing when CaptureContent=true")
	} else {
		if strings.Contains(result, awsKeyFixture) {
			t.Errorf("raw AWS key survived redaction on gen_ai.tool.call.result: %q", result)
		}
		if !strings.Contains(result, RedactionMarker) {
			t.Errorf("expected redaction marker in gen_ai.tool.call.result; got %q", result)
		}
	}
}

// TestExecute_CaptureContentFalse_NoToolContentAttributes mirrors the
// default-posture check on the tool-call side.
func TestExecute_CaptureContentFalse_NoToolContentAttributes(t *testing.T) {
	cfg := observability.TracingConfig{CaptureContent: false}
	span := runOneToolCall(t, cfg, `{"target":"foo"}`, "ok")

	if _, ok := findAttr(span, observability.AttrGenAIToolCallArguments); ok {
		t.Errorf("CaptureContent=false must not set gen_ai.tool.call.arguments")
	}
	if _, ok := findAttr(span, observability.AttrGenAIToolCallResult); ok {
		t.Errorf("CaptureContent=false must not set gen_ai.tool.call.result")
	}
}

func TestExecute_CaptureContentTrue_ToolCallOnlyCompletion(t *testing.T) {
	call := llm.ToolCall{ID: "call_1", Type: "function", Function: llm.FunctionCall{
		Name: "lookup", Arguments: `{"query":"status"}`,
	}}
	rec, answer := runContentTrace(t, observability.TracingConfig{CaptureContent: true}, "look it up",
		llm.ChatMessage{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}}, nil)
	span := requireContentSpan(t, rec, "llm.completion")
	raw, _ := findAttr(span, observability.AttrGenAIOutputMessages)
	var messages []llm.ChatMessage
	if err := json.Unmarshal([]byte(raw), &messages); err != nil {
		t.Fatalf("decode completion messages %q: %v", raw, err)
	}
	if len(messages) != 1 || len(messages[0].ToolCalls) != 1 || messages[0].ToolCalls[0] != call {
		t.Fatalf("completion messages = %s, want tool call %+v", raw, call)
	}

	span = requireContentSpan(t, rec, "agent.execute")
	got, _ := findAttr(span, observability.AttrGenAIOutputMessages)
	want := serializeChatMessages([]llm.ChatMessage{{Role: llm.RoleAssistant, Content: answer.PromptText()}})
	if got != want || answer.PromptText() == "" {
		t.Errorf("agent output = %q, want canned answer %q", got, want)
	}
}

func TestExecute_AgentSpanMessages(t *testing.T) {
	for _, tc := range []struct {
		name    string
		capture bool
		reply   string
	}{
		{name: "enabled", capture: true, reply: "answer with " + awsKeyFixture},
		{name: "empty reply fallback", capture: true},
		{name: "disabled", reply: "answer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := observability.TracingConfig{CaptureContent: tc.capture, Redact: true}
			prompt := "new request with " + awsKeyFixture
			rec, answer := runContentTrace(t, cfg, prompt, llm.ChatMessage{Role: llm.RoleAssistant, Content: tc.reply}, &mockToolExecutor{})
			span := requireContentSpan(t, rec, "agent.execute")
			for _, attr := range []struct {
				key     string
				message llm.ChatMessage
			}{
				{observability.AttrGenAIInputMessages, llm.ChatMessage{Role: llm.RoleUser, Content: prompt}},
				{observability.AttrGenAIOutputMessages, llm.ChatMessage{Role: llm.RoleAssistant, Content: answer.PromptText()}},
			} {
				got, ok := findAttr(span, attr.key)
				if ok != tc.capture {
					t.Errorf("%s present = %v, want %v", attr.key, ok, tc.capture)
				}
				if tc.capture {
					want := strings.ReplaceAll(serializeChatMessages([]llm.ChatMessage{attr.message}), awsKeyFixture, RedactionMarker)
					if got != want {
						t.Errorf("%s = %q, want %q", attr.key, got, want)
					}
				}
			}
		})
	}
}

func TestExecute_RaisedSpanContentCap(t *testing.T) {
	prompt := strings.Repeat("x", 5000)
	cfg := observability.TracingConfig{CaptureContent: true, MaxContentBytes: 8192}
	rec, _ := runContentTrace(t, cfg, prompt, llm.ChatMessage{Role: llm.RoleAssistant, Content: "done"}, &mockToolExecutor{})
	for _, name := range []string{"llm.completion", "agent.execute"} {
		span := requireContentSpan(t, rec, name)
		got, _ := findAttr(span, observability.AttrGenAIInputMessages)
		if !strings.Contains(got, prompt) || strings.Contains(got, "[truncated:") {
			t.Errorf("%s did not capture the full %d-byte prompt (attribute length %d)", name, len(prompt), len(got))
		}
	}
}
