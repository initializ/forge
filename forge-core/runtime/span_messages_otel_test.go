package runtime

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/initializ/forge/forge-core/llm"
	"github.com/initializ/forge/forge-core/observability"
)

func assertOTelJSON(t *testing.T, got, want string) {
	t.Helper()
	var actual, expected any
	if err := json.Unmarshal([]byte(got), &actual); err != nil {
		t.Fatalf("invalid JSON %q: %v", got, err)
	}
	if err := json.Unmarshal([]byte(want), &expected); err != nil {
		t.Fatalf("invalid expectation: %v", err)
	}
	if !reflect.DeepEqual(actual, expected) {
		t.Errorf("JSON = %s, want %s", got, want)
	}
}

func TestOTelSpanInputMessageMapping(t *testing.T) {
	messages := []llm.ChatMessage{
		{Role: llm.RoleSystem, Content: "instructions"},
		{Role: llm.RoleUser, Name: "operator", Content: "describe this", Parts: []llm.ContentPart{
			llm.NewTextContentPart("describe this"),
			llm.NewMediaContentPart(llm.ContentPartImage, llm.MediaRef{MimeType: "image/png", URI: "file.png", Bytes: []byte("private")}),
			llm.NewMediaContentPart(llm.ContentPartImage, llm.MediaRef{MimeType: "video/mp4", URI: "file.mp4"}),
			llm.NewMediaContentPart(llm.ContentPartDocument, llm.MediaRef{MimeType: "audio/mpeg", Bytes: []byte("private")}),
			llm.NewMediaContentPart(llm.ContentPartDocument, llm.MediaRef{MimeType: "application/pdf"}),
		}},
		{Role: llm.RoleAssistant, Content: "checking", ToolCalls: []llm.ToolCall{
			{ID: "call-1", Function: llm.FunctionCall{Name: "lookup", Arguments: `{"name":"image","page":1}`}},
			{ID: "call-2", Function: llm.FunctionCall{Name: "lookup", Arguments: "image"}},
			{ID: "call-3", Function: llm.FunctionCall{Name: "lookup", Arguments: "null"}},
		}},
		{Role: llm.RoleTool, Name: "lookup", ToolCallID: "call-1", Content: `{"found":true}`, Parts: []llm.ContentPart{
			llm.NewMediaContentPart(llm.ContentPartImage, llm.MediaRef{MimeType: "image/png", URI: "result.png"}),
		}},
		{Role: llm.RoleAssistant, Content: "here's the result", Parts: []llm.ContentPart{
			llm.NewMediaContentPart(llm.ContentPartImage, llm.MediaRef{MimeType: "image/png", Bytes: []byte("private")}),
		}},
	}
	var fields []otelFields
	for _, msg := range messages {
		fields = append(fields, otelInputMessage(msg))
	}
	assertOTelJSON(t, serializeOTelFields(fields, false, 0, true), `[
		{"role":"system","parts":[{"type":"text","content":"instructions"}]},
		{"role":"user","name":"operator","parts":[
			{"type":"text","content":"describe this"},
			{"type":"uri","uri":"file.png","mime_type":"image/png","modality":"image"},
			{"type":"uri","uri":"file.mp4","mime_type":"video/mp4","modality":"video"},
			{"type":"blob","mime_type":"audio/mpeg","modality":"audio"},
			{"type":"blob","mime_type":"application/pdf","modality":"document"}
		]},
		{"role":"assistant","parts":[
			{"type":"text","content":"checking"},
			{"type":"tool_call","id":"call-1","name":"lookup","arguments":{"name":"image","page":1}},
			{"type":"tool_call","id":"call-2","name":"lookup","arguments":"image"},
			{"type":"tool_call","id":"call-3","name":"lookup","arguments":null}
		]},
		{"role":"tool","name":"lookup","parts":[
			{"type":"tool_call_response","id":"call-1","response":"{\"found\":true}"},
			{"type":"uri","uri":"result.png","mime_type":"image/png","modality":"image"}
		]},
		{"role":"assistant","parts":[
			{"type":"text","content":"here's the result"},
			{"type":"blob","mime_type":"image/png","modality":"image"}
		]}
	]`)
}

func TestOTelSpanOutputFinishReason(t *testing.T) {
	for _, tc := range []struct {
		input, want string
		calls       bool
	}{
		{"stop", "stop", false}, {"end_turn", "stop", false}, {"stop_sequence", "stop", false}, {"COMPLETE", "stop", false},
		{"tool_calls", "tool_call", true}, {"tool_use", "tool_call", true}, {"function_call", "tool_call", true},
		{"length", "length", false}, {"max_tokens", "length", false},
		{"content_filter", "content_filter", false}, {"SAFETY", "content_filter", false}, {"refusal", "content_filter", false},
		{"error", "error", false}, {"", "tool_call", true}, {"", "stop", false},
		{"compaction", "compaction", false}, {"Custom", "Custom", false},
	} {
		if got := otelFinishReason(tc.input, tc.calls); got != tc.want {
			t.Errorf("finish reason for %q (calls=%v) = %q, want %q", tc.input, tc.calls, got, tc.want)
		}
	}
	msg := llm.ChatMessage{Content: "checking", ToolCalls: []llm.ToolCall{{
		ID: "call-1", Function: llm.FunctionCall{Name: "lookup", Arguments: `[1,true]`},
	}}}
	assertOTelJSON(t, serializeOTelFields([]otelFields{otelOutputMessage(msg, "tool_calls")}, false, 0, true), `[
		{"role":"assistant","finish_reason":"tool_call","parts":[
			{"type":"text","content":"checking"},
			{"type":"tool_call","id":"call-1","name":"lookup","arguments":[1,true]}
		]}
	]`)
}

func TestOTelSpanSystemInstructionsByProvider(t *testing.T) {
	for _, tc := range []struct {
		name     string
		separate bool
	}{
		{"anthropic", true}, {"bedrock", true}, {"gemini", true}, {"openai-responses", true},
		{"openai", false}, {"ollama", false}, {"compatible", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tp, rec := observability.NewTestTracerProvider()
			_, span := tp.Tracer("test").Start(t.Context(), "llm.completion")
			exec := NewLLMExecutor(LLMExecutorConfig{Provider: tc.name, TracingConfig: observability.TracingConfig{
				CaptureContent: true, MessageFormat: "otel", Redact: true,
			}})
			exec.setLLMSpanInput(span, []llm.ChatMessage{
				{Role: llm.RoleSystem, Content: awsKeyFixture},
				{Role: llm.RoleUser, Content: "question"},
			})
			span.End()
			recorded := requireContentSpan(t, rec, "llm.completion")
			input, _ := findAttr(recorded, observability.AttrGenAIInputMessages)
			instructions, ok := findAttr(recorded, observability.AttrGenAISystemInstructions)
			if ok != tc.separate {
				t.Fatalf("system instructions present = %v, want %v", ok, tc.separate)
			}
			if tc.separate {
				assertOTelJSON(t, instructions, `[{"type":"text","content":"[REDACTED]"}]`)
				assertOTelJSON(t, input, `[{"role":"user","parts":[{"type":"text","content":"question"}]}]`)
			} else {
				assertOTelJSON(t, input, `[
					{"role":"system","parts":[{"type":"text","content":"[REDACTED]"}]},
					{"role":"user","parts":[{"type":"text","content":"question"}]}
				]`)
			}
		})
	}
}

func TestExecute_OTelAgentSpanContent(t *testing.T) {
	tools := &mockToolExecutor{toolDefs: []llm.ToolDefinition{{Type: "function", Function: llm.FunctionSchema{
		Name: "find", Description: "Find a record", Parameters: json.RawMessage(`{"type":"object"}`),
	}}}}
	cfg := observability.TracingConfig{CaptureContent: true, MessageFormat: "OTEL"}
	rec, _ := runContentTrace(t, cfg, "current question", llm.ChatMessage{Role: llm.RoleAssistant, Content: "final answer"}, tools)
	agent := requireContentSpan(t, rec, "agent.execute")
	input, _ := findAttr(agent, observability.AttrGenAIInputMessages)
	output, _ := findAttr(agent, observability.AttrGenAIOutputMessages)
	defs, _ := findAttr(agent, observability.AttrGenAIToolDefinitions)
	assertOTelJSON(t, input, `[{"role":"user","parts":[{"type":"text","content":"current question"}]}]`)
	assertOTelJSON(t, output, `[{"role":"assistant","finish_reason":"stop","parts":[{"type":"text","content":"final answer"}]}]`)
	assertOTelJSON(t, defs, `[{"type":"function","name":"find","description":"Find a record","parameters":{"type":"object"}}]`)
	completion := requireContentSpan(t, rec, "llm.completion")
	got, _ := findAttr(completion, observability.AttrGenAIOutputMessages)
	assertOTelJSON(t, got, output)

	cfg.CaptureContent = false
	rec, _ = runContentTrace(t, cfg, "current question", llm.ChatMessage{Role: llm.RoleAssistant, Content: "final answer"}, tools)
	for _, name := range []string{"agent.execute", "llm.completion"} {
		span := requireContentSpan(t, rec, name)
		for _, key := range []string{observability.AttrGenAIInputMessages, observability.AttrGenAIOutputMessages,
			observability.AttrGenAISystemInstructions, observability.AttrGenAIToolDefinitions} {
			if _, ok := findAttr(span, key); ok {
				t.Errorf("%s: %s present with capture disabled", name, key)
			}
		}
	}
}

func TestOTelSpanRedactsContentFields(t *testing.T) {
	fields := []otelFields{
		otelInputMessage(llm.ChatMessage{Role: llm.RoleUser, Content: awsKeyFixture}),
		otelInputMessage(llm.ChatMessage{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
			{ID: "a", Function: llm.FunctionCall{Arguments: `{"nested":["` + awsKeyFixture + `"]}`}},
			{ID: "b", Function: llm.FunctionCall{Arguments: "key=" + awsKeyFixture}},
		}}),
		otelInputMessage(llm.ChatMessage{Role: llm.RoleTool, Content: awsKeyFixture}),
	}
	got := serializeOTelFields(fields, true, 0, true)
	if strings.Contains(got, awsKeyFixture) || strings.Count(got, RedactionMarker) != 4 || !json.Valid([]byte(got)) {
		t.Errorf("redacted JSON = %s", got)
	}
}

func TestOTelSpanTruncationKeepsNewestMessages(t *testing.T) {
	var fields []otelFields
	for _, prefix := range []string{"oldest ", "middle ", "newest "} {
		fields = append(fields, otelInputMessage(llm.ChatMessage{Role: llm.RoleUser, Content: prefix + strings.Repeat("🙂", 100)}))
	}
	for _, tc := range []struct {
		cap  int
		want []string
	}{
		{300, []string{"oldest", "middle", "newest"}},
		{220, []string{"middle", "newest"}},
		{150, []string{"newest"}},
	} {
		got := serializeOTelFields(fields, false, tc.cap, true)
		var messages []struct {
			Parts []struct{ Content string }
		}
		if len(got) > tc.cap || !utf8.ValidString(got) || json.Unmarshal([]byte(got), &messages) != nil {
			t.Fatalf("cap %d: invalid output %q", tc.cap, got)
		}
		if len(messages) != len(tc.want) {
			t.Fatalf("cap %d: got %d messages, want %d (%s)", tc.cap, len(messages), len(tc.want), got)
		}
		for i, prefix := range tc.want {
			content := messages[i].Parts[0].Content
			if !strings.HasPrefix(content, prefix) || !strings.HasSuffix(content, "…[truncated:407]") {
				t.Errorf("cap %d: message %d = %q, want truncated %s", tc.cap, i, content, prefix)
			}
		}
	}
}

func TestOTelSpanTruncatesDecodedArgumentsAsRawString(t *testing.T) {
	args := `{ "value": "` + strings.Repeat("a", 400) + `" }`
	msg := otelOutputMessage(llm.ChatMessage{ToolCalls: []llm.ToolCall{{
		ID: "call-1", Function: llm.FunctionCall{Name: "lookup", Arguments: args},
	}}}, "")
	const capBytes = 220
	got := serializeOTelFields([]otelFields{msg}, false, capBytes, true)
	var messages []struct {
		Parts []struct{ Arguments string }
	}
	if len(got) > capBytes || json.Unmarshal([]byte(got), &messages) != nil {
		t.Fatalf("invalid capped arguments: %s", got)
	}
	cut := messages[0].Parts[0].Arguments
	if !strings.HasPrefix(cut, `{ "value": "`) || !strings.HasSuffix(cut, "…[truncated:415]") {
		t.Errorf("arguments = %q, want truncated original JSON", cut)
	}
	for _, cap := range []int{1, 20} {
		if got := serializeOTelFields([]otelFields{msg}, false, cap, true); len(got) > cap {
			t.Errorf("byte-cut fallback = %q exceeds cap %d", got, cap)
		}
	}
}
