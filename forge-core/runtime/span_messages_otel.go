package runtime

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/initializ/forge/forge-core/llm"
	"github.com/initializ/forge/forge-core/observability"
	"github.com/initializ/forge/forge-core/types"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type otelFields map[string]any

// otelArgument keeps a decoded argument and its JSON text for field truncation.
type otelArgument struct {
	value any
	raw   string
}

func (e *LLMExecutor) usesOTelMessages() bool {
	return strings.EqualFold(e.tracingCfg.MessageFormat, types.TracingMessageFormatOTel)
}

func providerSeparatesSystemInstructions(provider string) bool {
	switch strings.ToLower(provider) {
	case "anthropic", llm.ProviderBedrock, "gemini", llm.ProviderOpenAIResponses:
		return true
	default:
		return false
	}
}

func (e *LLMExecutor) setLLMSpanInput(span trace.Span, messages []llm.ChatMessage) {
	if !e.tracingCfg.CaptureContent {
		return
	}
	if e.usesOTelMessages() && providerSeparatesSystemInstructions(e.provider) {
		var instructions []otelFields
		chat := make([]llm.ChatMessage, 0, len(messages))
		for _, msg := range messages {
			if msg.Role == llm.RoleSystem {
				instructions = append(instructions, otelText(msg.Content))
			} else {
				chat = append(chat, msg)
			}
		}
		e.setOTelFields(span, observability.AttrGenAISystemInstructions, instructions, false)
		messages = chat
	}
	e.setSpanMessages(span, observability.AttrGenAIInputMessages, messages, "")
}

func (e *LLMExecutor) setOTelSpanMessages(span trace.Span, key string, messages []llm.ChatMessage, finishReason string) {
	fields := make([]otelFields, 0, len(messages))
	for _, msg := range messages {
		if key == observability.AttrGenAIOutputMessages {
			fields = append(fields, otelOutputMessage(msg, finishReason))
		} else {
			fields = append(fields, otelInputMessage(msg))
		}
	}
	e.setOTelFields(span, key, fields, true)
}

func otelText(content string) otelFields {
	return otelFields{"type": "text", "content": content}
}

func otelInputMessage(msg llm.ChatMessage) otelFields {
	parts := make([]otelFields, 0, len(msg.Parts)+len(msg.ToolCalls)+1)
	if msg.Role == llm.RoleTool {
		parts = append(parts, otelFields{"type": "tool_call_response", "id": msg.ToolCallID, "response": msg.Content})
	} else if msg.Content != "" && !slices.ContainsFunc(msg.Parts, func(part llm.ContentPart) bool {
		return part.Type == llm.ContentPartText
	}) {
		parts = append(parts, otelText(msg.Content))
	}
	for _, part := range msg.Parts {
		switch {
		case part.Media != nil:
			parts = append(parts, otelMedia(part.Media))
		case part.Type == llm.ContentPartText && msg.Role != llm.RoleTool:
			parts = append(parts, otelText(part.Text))
		}
	}
	if msg.Role == llm.RoleAssistant {
		parts = appendOTelToolCalls(parts, msg.ToolCalls)
	}
	return otelMessage(msg.Role, msg.Name, parts)
}

func otelOutputMessage(msg llm.ChatMessage, finishReason string) otelFields {
	parts := make([]otelFields, 0, len(msg.ToolCalls)+1)
	if msg.Content != "" {
		parts = append(parts, otelText(msg.Content))
	}
	parts = appendOTelToolCalls(parts, msg.ToolCalls)
	out := otelMessage(llm.RoleAssistant, msg.Name, parts)
	out["finish_reason"] = otelFinishReason(finishReason, len(msg.ToolCalls) > 0)
	return out
}

func otelMessage(role, name string, parts []otelFields) otelFields {
	msg := otelFields{"role": role, "parts": parts}
	if name != "" {
		msg["name"] = name
	}
	return msg
}

func otelMedia(media *llm.MediaRef) otelFields {
	modality, _, hasSubtype := strings.Cut(strings.ToLower(media.MimeType), "/")
	if !hasSubtype {
		modality = "document"
	}
	switch modality {
	case "image", "video", "audio":
	default:
		modality = "document"
	}
	part := otelFields{"type": "blob", "mime_type": media.MimeType, "modality": modality}
	if media.URI != "" {
		part["type"] = "uri"
		part["uri"] = media.URI
	}
	return part
}

func appendOTelToolCalls(parts []otelFields, calls []llm.ToolCall) []otelFields {
	for _, call := range calls {
		var arguments any = call.Function.Arguments
		if value, ok := decodeOTelJSON(call.Function.Arguments); ok {
			arguments = otelArgument{value: value, raw: call.Function.Arguments}
		}
		parts = append(parts, otelFields{
			"type": "tool_call", "id": call.ID, "name": call.Function.Name, "arguments": arguments,
		})
	}
	return parts
}

func decodeOTelJSON(raw string) (any, bool) {
	if !json.Valid([]byte(raw)) {
		return nil, false
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	var value any
	err := decoder.Decode(&value)
	return value, err == nil
}

func otelFinishReason(reason string, hasToolCalls bool) string {
	switch strings.ToLower(reason) {
	case "stop", "end_turn", "stop_sequence", "complete":
		return "stop"
	case "tool_calls", "tool_use", "function_call":
		return "tool_call"
	case "length", "max_tokens":
		return "length"
	case "content_filter", "safety", "refusal":
		return "content_filter"
	case "error":
		return "error"
	case "":
		if hasToolCalls {
			return "tool_call"
		}
		return "stop"
	default:
		return reason
	}
}

func otelToolDefinitions(defs []llm.ToolDefinition) []otelFields {
	fields := make([]otelFields, 0, len(defs))
	for _, def := range defs {
		f := def.Function
		tool := otelFields{"type": "function", "name": f.Name, "description": f.Description}
		if parameters, ok := decodeOTelJSON(string(f.Parameters)); ok {
			tool["parameters"] = parameters
		}
		fields = append(fields, tool)
	}
	return fields
}

func (e *LLMExecutor) setOTelFields(span trace.Span, key string, fields []otelFields, dropOldest bool) {
	if len(fields) != 0 {
		span.SetAttributes(attribute.String(key, serializeOTelFields(fields, e.tracingCfg.Redact, e.tracingCfg.MaxContentBytes, dropOldest)))
	}
}

func serializeOTelFields(fields []otelFields, redact bool, capBytes int, dropOldest bool) string {
	if capBytes <= 0 {
		capBytes = DefaultSpanContentCapBytes
	}
	if redact {
		fields = mapOTelFields(fields, RedactSecrets, nil)
	}

	// A cut argument changes from JSON to a string at its raw byte length.
	// Search each interval separately since that change can reduce its size.
	const minFieldBytes = 32
	var boundaries []int
	render := func(fields []otelFields, limit int, collectBoundaries bool) string {
		rendered := mapOTelFields(fields, func(s string) string { return truncateOTelField(s, limit) }, func(arg otelArgument) any {
			if collectBoundaries && len(arg.raw) > minFieldBytes && len(arg.raw) <= capBytes {
				boundaries = append(boundaries, len(arg.raw))
			}
			if limit > 0 && len(arg.raw) > limit {
				return truncateOTelField(arg.raw, limit)
			}
			return arg.value
		})
		encoded, _ := json.Marshal(rendered)
		return string(encoded)
	}

	full := render(fields, 0, true)
	if len(full) <= capBytes {
		return full
	}
	floorBytes := len(render(fields, minFieldBytes, false))
	if dropOldest && floorBytes > capBytes {
		// A single-item array adds two brackets. Removing an item from
		// the full array also removes one comma.
		for len(fields) > 1 && floorBytes > capBytes {
			floorBytes -= len(render(fields[:1], minFieldBytes, false)) - 1
			fields = fields[1:]
		}
		full = render(fields, 0, false)
		if len(full) <= capBytes {
			return full
		}
	}
	if floorBytes > capBytes {
		return truncateOTelBytes(TruncateForAudit(full, capBytes), capBytes)
	}

	slices.Sort(boundaries)
	boundaries = slices.Compact(boundaries)
	high := capBytes
	for i := len(boundaries) - 1; i >= -1; i-- {
		low := minFieldBytes
		if i >= 0 {
			low = boundaries[i]
		}
		if len(render(fields, low, false)) <= capBytes {
			return largestOTelEncoding(low, high, capBytes, func(limit int) string {
				return render(fields, limit, false)
			})
		}
		high = low - 1
	}
	// The floor fits, so the search always finds an encoding.
	return render(fields, minFieldBytes, false)
}

func largestOTelEncoding(low, high, capBytes int, render func(int) string) string {
	var best string
	for low <= high {
		mid := low + (high-low)/2
		if candidate := render(mid); len(candidate) <= capBytes {
			best = candidate
			low = mid + 1
		} else {
			high = mid - 1
		}
	}
	return best
}

func mapOTelFields(fields []otelFields, mapString func(string) string, mapArg func(otelArgument) any) []otelFields {
	out := make([]otelFields, len(fields))
	for i, field := range fields {
		out[i] = mapOTelValue(field, mapString, mapArg).(otelFields)
	}
	return out
}

func mapOTelValue(value any, mapString func(string) string, mapArg func(otelArgument) any) any {
	switch v := value.(type) {
	case string:
		return mapString(v)
	case otelArgument:
		if mapArg != nil {
			return mapArg(v)
		}
		redacted := mapOTelValue(v.value, mapString, nil)
		before, _ := json.Marshal(v.value)
		after, _ := json.Marshal(redacted)
		if string(before) != string(after) {
			v.raw = string(after)
		}
		v.value = redacted
		return v
	case []otelFields:
		return mapOTelFields(v, mapString, mapArg)
	case otelFields:
		out := make(otelFields, len(v))
		for k, field := range v {
			out[k] = mapOTelValue(field, mapString, mapArg)
		}
		return out
	case map[string]any:
		return mapOTelValue(otelFields(v), mapString, mapArg)
	case []any:
		out := make([]any, len(v))
		for i, field := range v {
			out[i] = mapOTelValue(field, mapString, mapArg)
		}
		return out
	default:
		return value
	}
}

func truncateOTelField(s string, limit int) string {
	if limit <= 0 || len(s) <= limit {
		return s
	}
	suffix := "…[truncated:" + strconv.Itoa(len(s)) + "]"
	return truncateOTelBytes(s, limit-len(suffix)) + suffix
}

func truncateOTelBytes(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit]
}
