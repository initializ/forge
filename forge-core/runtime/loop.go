package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/initializ/forge/forge-core/a2a"
	"github.com/initializ/forge/forge-core/llm"
	"github.com/initializ/forge/forge-core/observability"
	"github.com/initializ/forge/forge-core/tools"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// emptyAssistantPlaceholder is the content substituted for an assistant
// message that came back with both empty content AND no tool calls —
// typically because the provider hit `finish_reason: length` (the
// model's max output token cap). Without this substitution the
// assistant turn would be invalid per the OpenAI chat-completions
// schema, and strict providers (Moonshot, hosted OpenRouter, OpenAI
// strict mode) reject every subsequent conversation that includes the
// turn — silently breaking every followup message in long-running
// channel threads via session recovery. See issue #131.
//
// The string is intentionally human-readable so an operator inspecting
// `.forge/sessions/<task>.json` understands the truncation. It is
// also the sentinel sanitizeMessages strips on session recovery, so
// both the persisted shape and the recovery path agree on what an
// "empty turn" looks like.
const emptyAssistantPlaceholder = "(continuing — previous response was truncated by output token limit)"

// ToolExecutor provides tool execution capabilities to the engine.
// The tools.Registry satisfies this interface via Go structural typing.
type ToolExecutor interface {
	Execute(ctx context.Context, name string, arguments json.RawMessage) (string, error)
	ToolDefinitions() []llm.ToolDefinition
	// IsMCPTool reports whether the named tool is backed by an MCP server.
	// Authoritative signal for the gen_ai.tool.type / mcp.* span attributes —
	// distinct from the "<server>__<tool>" name shape, which non-MCP
	// namespaced (API per-op) tools also use.
	IsMCPTool(name string) bool
}

// MediaToolExecutor is an OPTIONAL capability a ToolExecutor may implement to let
// a tool return media (e.g. a screenshot) the MODEL should see, alongside the
// text result (#582 — the image-bearing-tool-result capability computer use is
// built on). The executor type-asserts its ToolExecutor to this interface; when
// present, tool results can carry images. *tools.Registry implements it, falling
// back to Execute for tools that produce no media.
type MediaToolExecutor interface {
	ExecuteWithMedia(ctx context.Context, name string, arguments json.RawMessage) (string, []llm.MediaRef, error)
}

// Pre-hook safety ceiling for deferred tool-result truncation: hooks must
// never scan unbounded payloads, but the ceiling must be generous enough
// that real bulky outputs (e.g. kubectl get -o json on a large cluster)
// reach the compression hook intact.
const (
	toolResultCeilingMultiplier = 16
	toolResultCeilingAbsolute   = 4 << 20 // 4MB
)

// largeToolOutputThreshold is the size above which a non-artifact tool's
// output is considered for auto-attachment as a channel file part (the LLM may
// otherwise truncate it under output token limits). See largeOutputFilePart.
const largeToolOutputThreshold = 8000

// CompressionMarkerPrefix mirrors ctxzip's ccr.MarkerPrefix. The runtime
// cannot import forge-core/compress (it imports runtime — cycle), so the
// literal is pinned here and a guard test in the compress package asserts
// the two stay equal.
const CompressionMarkerPrefix = "<<ctxzip:"

// truncateToolResult cuts s at limit without splitting a compression marker:
// a byte-offset cut can land inside "<<ctxzip:HASH note>>", leaving the model
// a corrupted marker it cannot expand even though the offloaded content is
// still in the store. If the cut would bisect a marker, it backs up to the
// marker's start so the output carries whole markers or none.
func truncateToolResult(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	if start := strings.LastIndex(s[:cut], CompressionMarkerPrefix); start >= 0 {
		end := strings.Index(s[start:], ">>")
		if end < 0 || start+end+2 > cut {
			cut = start // marker straddles the cut — drop it whole
		}
	}
	return s[:cut] + "\n\n[OUTPUT TRUNCATED -- original length: " + strconv.Itoa(len(s)) + " chars]"
}

// LLMExecutor implements AgentExecutor using an LLM client with tool calling.
type LLMExecutor struct {
	client             llm.Client
	tools              ToolExecutor
	hooks              *HookRegistry
	systemPrompt       string
	maxTokens          int
	maxIter            int
	compactor          *Compactor
	store              SessionStore
	logger             Logger
	modelName          string        // resolved model name for context budget
	provider           string        // resolved provider name (anthropic, openai, ollama, custom)
	agentID            string        // forge.yaml agent_id — gen_ai.agent.id / .name
	agentVersion       string        // forge.yaml version — gen_ai.agent.version
	charBudget         int           // resolved character budget
	maxToolResultChars int           // computed from char budget
	filesDir           string        // directory for file_create output
	sessionMaxAge      time.Duration // max age for session recovery (0 = no limit)
	workflowPhases     []string      // workflow phases from skills (edit, finalize, query)
	// deferToolTruncation moves the maxToolResultChars cut to AFTER the
	// AfterToolExec hooks, so a compression hook sees the full output and
	// the (usually smaller) compressed result is what gets capped. A
	// pre-hook safety ceiling still bounds pathological outputs. Set by the
	// runner only when context compression is enabled — off, the
	// pre-compression truncation order is byte-identical to before.
	deferToolTruncation bool
	// tracingCfg governs Phase 3.5 span-attribute content capture
	// (issue #130). Only CaptureContent + Redact are consumed here;
	// the rest of the struct is honored by the cli runner's tracer
	// setup. Zero value (CaptureContent=false) means metadata-only
	// spans — the default posture.
	tracingCfg observability.TracingConfig
}

// LLMExecutorConfig configures the LLM executor.
type LLMExecutorConfig struct {
	Client         llm.Client
	Tools          ToolExecutor
	Hooks          *HookRegistry
	SystemPrompt   string
	MaxTokens      int // output token limit of each LLM call (0 = provider default)
	MaxIterations  int
	Compactor      *Compactor
	Store          SessionStore
	Logger         Logger
	ModelName      string        // model name for context-aware budgeting
	Provider       string        // provider name (anthropic, openai, ollama, custom) — for audit attribution
	AgentID        string        // forge.yaml agent_id — stamped as gen_ai.agent.id / gen_ai.agent.name on the agent.execute span
	AgentVersion   string        // forge.yaml version — stamped as gen_ai.agent.version
	CharBudget     int           // explicit char budget override (0 = auto from model)
	FilesDir       string        // directory for file_create output (default: $TMPDIR/forge-files)
	SessionMaxAge  time.Duration // max idle time before session recovery is skipped (0 = 30m default)
	WorkflowPhases []string      // workflow phases from skills (edit, finalize, query)
	// DeferToolResultTruncation applies the tool-result size cap after the
	// AfterToolExec hooks instead of before, behind a pre-hook safety
	// ceiling (16x the cap, absolute max 4MB). Enable when a compression
	// hook is registered: pre-hook truncation both destroys data and breaks
	// the JSON envelopes the compressor could otherwise shrink losslessly.
	DeferToolResultTruncation bool
	// TracingConfig is the same observability.TracingConfig the cli
	// runner resolves and passes to NewTracerProvider. The executor
	// reads CaptureContent + Redact to decide whether to stamp
	// prompt / completion / tool I/O content on Phase 3 spans
	// (issue #130). Zero value disables content capture.
	TracingConfig observability.TracingConfig
}

// NewLLMExecutor creates a new LLMExecutor with the given configuration.
func NewLLMExecutor(cfg LLMExecutorConfig) *LLMExecutor {
	maxIter := cfg.MaxIterations
	if maxIter == 0 {
		maxIter = 50
	}
	hooks := cfg.Hooks
	if hooks == nil {
		hooks = NewHookRegistry()
	}
	logger := cfg.Logger
	if logger == nil {
		logger = &nopLogger{}
	}

	// Resolve character budget from model name if not explicitly set.
	budget := cfg.CharBudget
	if budget == 0 {
		if cfg.ModelName != "" {
			budget = ContextBudgetForModel(cfg.ModelName)
		} else {
			budget = defaultContextTokens * charsPerToken
		}
	}

	// Tool result limit: 25% of char budget, floor 2K, cap 400K.
	toolLimit := budget / 4
	if toolLimit < 2_000 {
		toolLimit = 2_000
	}
	if toolLimit > 400_000 {
		toolLimit = 400_000
	}

	sessionMaxAge := cfg.SessionMaxAge
	if sessionMaxAge == 0 {
		sessionMaxAge = 30 * time.Minute
	}

	return &LLMExecutor{
		client:              cfg.Client,
		tools:               cfg.Tools,
		hooks:               hooks,
		systemPrompt:        cfg.SystemPrompt,
		maxIter:             maxIter,
		maxTokens:           cfg.MaxTokens,
		compactor:           cfg.Compactor,
		store:               cfg.Store,
		logger:              logger,
		modelName:           cfg.ModelName,
		provider:            cfg.Provider,
		agentID:             cfg.AgentID,
		agentVersion:        cfg.AgentVersion,
		charBudget:          budget,
		maxToolResultChars:  toolLimit,
		filesDir:            cfg.FilesDir,
		sessionMaxAge:       sessionMaxAge,
		workflowPhases:      cfg.WorkflowPhases,
		deferToolTruncation: cfg.DeferToolResultTruncation,
		tracingCfg:          cfg.TracingConfig,
	}
}

// Execute processes a message through the LLM agent loop.
func (e *LLMExecutor) Execute(ctx context.Context, task *a2a.Task, msg *a2a.Message) (outMsg *a2a.Message, outErr error) {
	if e.filesDir != "" {
		ctx = WithFilesDir(ctx, e.filesDir)
	}

	// Seed the per-turn Actions collector so the suggest_actions builtin can
	// record follow-up actions the agent offers; finalizeResponse attaches them
	// to the response metadata for interactive channels to render (#562).
	ctx = WithActionsCollector(ctx, NewActionsCollector())

	// Phase 3 (#104) — open the agent-execution span. Parent (when
	// present) is the inbound dispatch span set by
	// forge-cli/server/a2a_server.go; otherwise this span is a root
	// (the scheduler, channel adapters, and other non-A2A entry
	// points run without a parent span). Final attributes
	// (iteration count, final state) are stamped just before End via
	// the deferred closure below — using named returns so the closure
	// can read the actual returned error without us having to mutate
	// finalState at every return site.
	ctx, span := Tracer().Start(ctx, "agent.execute")
	finalIter := 0
	defer func() {
		state := "completed"
		switch {
		case ctx.Err() != nil:
			// Cancellation / deadline propagated up — distinct from a
			// regular failure so the trace browser can group "operator
			// cancelled" separately from "agent crashed."
			state = "canceled"
		case outErr != nil:
			state = "failed"
			span.RecordError(outErr)
			span.SetStatus(codes.Error, outErr.Error())
		}
		span.SetAttributes(
			attribute.Int(observability.AttrForgeLoopIteration, finalIter),
			attribute.String(observability.AttrForgeTaskFinalState, state),
		)
		span.End()
	}()
	if task != nil && task.ID != "" {
		span.SetAttributes(attribute.String(observability.AttrForgeTaskID, task.ID))
		// gen_ai.conversation.id — the Forge session id (A2A task id) is
		// the stable thread key that persists a transcript across turns,
		// exactly what semconv wants here.
		span.SetAttributes(attribute.String(observability.AttrGenAIConversationID, task.ID))
	}
	if cid := CorrelationIDFromContext(ctx); cid != "" {
		span.SetAttributes(attribute.String(observability.AttrForgeCorrelationID, cid))
	}
	if e.provider != "" {
		// gen_ai.system is the deprecated key; gen_ai.provider.name is the
		// current one. Emit both for one release.
		span.SetAttributes(
			attribute.String(observability.AttrGenAISystem, e.provider),
			attribute.String(observability.AttrGenAIProviderName, e.provider),
		)
	}
	if e.modelName != "" {
		span.SetAttributes(attribute.String(observability.AttrGenAIRequestModel, e.modelName))
	}
	// gen_ai.agent.* — identity from forge.yaml. agent_id doubles as the
	// human-readable name (no separate name field), so id and name carry the
	// same value.
	if e.agentID != "" {
		span.SetAttributes(
			attribute.String(observability.AttrGenAIAgentID, e.agentID),
			attribute.String(observability.AttrGenAIAgentName, e.agentID),
		)
	}
	if e.agentVersion != "" {
		span.SetAttributes(attribute.String(observability.AttrGenAIAgentVersion, e.agentVersion))
	}

	mem := NewMemory(e.systemPrompt, e.charBudget, e.modelName)

	// Try to recover session from disk. If found, the disk snapshot
	// supersedes task.History to avoid duplicating messages.
	// Sessions older than sessionMaxAge are discarded to prevent stale
	// error context from poisoning the LLM (e.g., repeated tool failures
	// causing the LLM to stop retrying tools altogether).
	recovered := false
	if e.store != nil {
		saved, err := e.store.Load(task.ID)
		if err != nil {
			e.logger.Warn("failed to load session", map[string]any{
				"task_id": task.ID, "error": err.Error(),
			})
		} else if saved != nil {
			if !saved.UpdatedAt.IsZero() && time.Since(saved.UpdatedAt) > e.sessionMaxAge {
				e.logger.Info("discarding stale session", map[string]any{
					"task_id":    task.ID,
					"updated_at": saved.UpdatedAt.Format(time.RFC3339),
					"max_age":    e.sessionMaxAge.String(),
				})
				_ = e.store.Delete(task.ID)
			} else {
				mem.LoadFromStore(saved)
				recovered = true
				e.logger.Info("session recovered", map[string]any{
					"task_id":  task.ID,
					"messages": len(saved.Messages),
				})
			}
		}
	}

	// Load task history only if not recovered from disk.
	//
	// Issue #143 — the runner pre-appends params.Message to
	// task.History at the three tasks/send entry points
	// (runner.go:1174 / 1410 / 1672) so SSE observers see the
	// in-flight task with the inbound user message visible before
	// Execute completes. Execute treats task.History as PRIOR history
	// and *msg as the NEW message separately, so we strip the
	// trailing duplicate here to avoid emitting two consecutive
	// identical user turns into the LLM. Strict-mode providers
	// (gpt-5-nano and the other OpenAI reasoning models, Together's
	// Kimi gateway, ...) reject that shape and the executor returns
	// the canned "something went wrong" fallback.
	//
	// The `recovered` branch below has its own dedup logic against
	// the persisted memory; this is the symmetric guard for the
	// first-interaction path.
	if !recovered {
		historyToLoad := task.History
		if n := len(historyToLoad); n > 0 && a2aMessagesEqual(historyToLoad[n-1], *msg) {
			historyToLoad = historyToLoad[:n-1]
		}
		for _, histMsg := range historyToLoad {
			hm := a2aMessageToLLM(histMsg)
			// Best-effort persist so any media in replayed history keeps a URI
			// reference (#255 Phase 4); on failure it stays inline for this turn.
			_ = persistMedia(ctx, &hm, mediaSubdirInbound)
			mem.Append(hm)
		}
	}

	// Append the new user message, but skip a genuine duplicate: a recovered
	// session whose TRAILING message is an identical user turn — the
	// premature-loop-exit case where the turn was persisted but never
	// answered, so a retry resends it.
	//
	// The dedup MUST be trailing-only. An identical user turn EARLIER in
	// history that was already answered (the session ends in an assistant
	// message) is NOT a duplicate — the user is legitimately re-running the
	// same request (e.g. after connecting a delegated MCP account). Matching
	// the last user message anywhere dropped that re-run, so the loop
	// replayed the poisoned transcript and repeated the last answer without
	// re-attempting tools (#378).
	newMsg := a2aMessageToLLM(*msg)
	// Persist inbound media to .forge/files/inbound and record the URI on each
	// part, so it survives into session history (Bytes are json:"-") and can be
	// rehydrated on the next turn (#255 Phase 4). Bytes stay inline for THIS
	// turn's request. Best-effort: on failure media is still fed this turn.
	_ = persistMedia(ctx, &newMsg, mediaSubdirInbound)
	if recovered {
		msgs := mem.Messages()
		n := len(msgs)
		trailingDup := n > 0 && msgs[n-1].Role == llm.RoleUser && msgs[n-1].Content == newMsg.Content
		if !trailingDup {
			mem.Append(newMsg)
		}
	} else {
		mem.Append(newMsg)
	}

	e.setSpanMessages(span, observability.AttrGenAIInputMessages, []llm.ChatMessage{newMsg}, "")

	// Build tool definitions
	var toolDefs []llm.ToolDefinition
	if e.tools != nil {
		toolDefs = e.tools.ToolDefinitions()
	}

	// Map tool name → description for the gen_ai.tool.description attribute
	// on per-call tool spans below.
	toolDescByName := make(map[string]string, len(toolDefs))
	for _, td := range toolDefs {
		toolDescByName[td.Function.Name] = td.Function.Description
	}

	// gen_ai.tool.definitions — the full tool catalog available to the
	// agent, stamped once on the agent.execute span. Opt-in (CaptureContent)
	// because it can be large; runs through the same redact-then-truncate
	// pipeline as the other content attributes.
	if e.tracingCfg.CaptureContent && len(toolDefs) > 0 {
		if e.usesOTelMessages() {
			e.setOTelFields(span, observability.AttrGenAIToolDefinitions, otelToolDefinitions(toolDefs), false)
		} else if defs, err := json.Marshal(toolDefs); err == nil {
			span.SetAttributes(attribute.String(
				observability.AttrGenAIToolDefinitions,
				PrepareSpanContent(string(defs), e.tracingCfg.Redact, e.tracingCfg.MaxContentBytes),
			))
		}
	}

	// Track large tool outputs so they can be included as file parts
	// in the response (the LLM may truncate them due to output token limits).
	var largeToolOutputs []a2a.Part

	// stopNudgesSent tracks how many consecutive stop-nudges have been sent
	// since the LLM last made tool calls. Reset to 0 whenever the LLM calls
	// tools. This prevents infinite nudging while still allowing a second,
	// more forceful nudge when the workflow is clearly incomplete (e.g.,
	// commit failed but agent stopped anyway).
	stopNudgesSent := 0

	// toolsUsed tracks which tools were called during this execution.
	// Included in the continuation prompt so the LLM cannot hallucinate
	// actions it never performed.
	var toolsUsed []string

	// Workflow tracker detects behavioral patterns (exploration loops,
	// missing git ops) and injects proactive nudges. The agent never
	// sees iteration counts — nudges fire on consecutive read-only iterations.
	tracker := newWorkflowTracker(e.workflowPhases)

	// Pre-compute available write tools for nudge messages.
	var availWriteTools []string
	for _, td := range toolDefs {
		if isWriteActionTool(td.Function.Name) {
			availWriteTools = append(availWriteTools, td.Function.Name)
		}
	}

	// Agent loop
	for i := 0; i < e.maxIter; i++ {
		// Record iteration count on the outer span — the closure stamps
		// the final value before End.
		finalIter = i + 1
		// Honor cancellation at iteration boundary. Returning ctx.Err()
		// here propagates context.Canceled / DeadlineExceeded up to the
		// runner, which maps it to TaskStateCanceled +
		// invocation_cancelled audit. See issue #88 / FWS-4.
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		// Run compaction before LLM call (best-effort).
		if e.compactor != nil {
			if _, err := e.compactor.MaybeCompact(task.ID, mem); err != nil {
				e.logger.Warn("compaction error", map[string]any{
					"task_id": task.ID, "error": err.Error(),
				})
			}
		}

		messages := mem.Messages()
		// Reload media bytes from their URI for any part replayed from a
		// persisted session (history stores URI-only; Bytes are json:"-").
		// Freshly-ingested parts already hold Bytes and are skipped. Best-effort:
		// a media file that can't be reloaded (e.g. deleted) is left byteless and
		// the provider serializers skip it, degrading to text rather than failing
		// the turn (#255 Phase 4).
		_ = RehydrateMedia(ctx, messages)

		// Fire BeforeLLMCall hook
		if err := e.hooks.Fire(ctx, BeforeLLMCall, &HookContext{
			Messages:      messages,
			TaskID:        TaskIDFromContext(ctx),
			CorrelationID: CorrelationIDFromContext(ctx),
		}); err != nil {
			return nil, fmt.Errorf("before LLM call hook: %w", err)
		}

		// Call LLM
		req := &llm.ChatRequest{
			MaxTokens: e.maxTokens,
			Messages:  messages,
			Tools:     toolDefs,
		}

		// Capture wall-clock duration of the provider call so the
		// AfterLLMCall hook can stamp duration_ms on the llm_call audit
		// event and X-Forge-Duration-Ms header. See issue #87 / FWS-3.
		llmStart := time.Now()
		// Phase 3 (#104) — child span around the provider call. The
		// span carries the same gen_ai.* attributes the audit event
		// does so a backend can join the two by trace_id without a
		// translation table. Span ends right after the response is
		// observed (before AfterLLMCall hook) so the hook runs in the
		// parent span's context — the hook is a Forge-internal step,
		// not part of the LLM call's wall-clock measurement.
		llmCtx, llmSpan := Tracer().Start(ctx, "llm.completion")
		llmSpan.SetAttributes(
			attribute.String(observability.AttrGenAIOperationName, observability.OpChat),
			attribute.String(observability.AttrGenAISystem, e.provider),
			attribute.String(observability.AttrGenAIProviderName, e.provider),
			attribute.String(observability.AttrGenAIRequestModel, e.modelName),
		)
		e.setLLMSpanInput(llmSpan, req.Messages)
		resp, err := e.client.Chat(llmCtx, req)
		llmDuration := time.Since(llmStart)
		if err != nil {
			llmSpan.RecordError(err)
			llmSpan.SetStatus(codes.Error, err.Error())
			llmSpan.End()
			// Cancellation is not a "something went wrong." When ctx was
			// cancelled, the provider's error (whatever its concrete type
			// — net/http wraps inconsistently across DNS / TLS / body
			// paths, and errors.Is(err, context.Canceled) is unreliable
			// against the chain it produces) is by definition caused by
			// the cancellation. Propagating ctx.Err() makes executeTask
			// route to invocation_cancelled instead of state=failed.
			// See issue #88 / FWS-4.
			if cerr := ctx.Err(); cerr != nil {
				return nil, cerr
			}
			_ = e.hooks.Fire(ctx, OnError, &HookContext{
				Error:           err,
				TaskID:          TaskIDFromContext(ctx),
				CorrelationID:   CorrelationIDFromContext(ctx),
				LLMCallDuration: llmDuration,
				Provider:        e.provider,
				Model:           e.modelName,
			})
			// Return user-friendly error (raw error is already logged via OnError hook)
			return nil, fmt.Errorf("something went wrong while processing your request, please try again")
		}
		// Happy-path: stamp usage + finish_reason from the response,
		// then close the span. Doing this BEFORE the AfterLLMCall hook
		// keeps the hook's redaction / audit work outside the LLM
		// span's duration — the span is the provider call alone.
		usageAttrs := []attribute.KeyValue{
			attribute.Int(observability.AttrGenAIUsageInputTokens, resp.Usage.InputTokens),
			attribute.Int(observability.AttrGenAIUsageOutputTokens, resp.Usage.OutputTokens),
		}
		// Prompt-cache stats (#441): stamp only when present so non-caching /
		// non-Anthropic calls keep their span shape. Mirrors the llm_call
		// audit event (#431/#432) so a span and its audit row agree on cache
		// tokens. total_input_tokens is emitted whenever caching contributed,
		// matching the audit event's always-present bill-from field.
		if resp.Usage.CacheReadInputTokens > 0 {
			usageAttrs = append(usageAttrs, attribute.Int(observability.AttrGenAIUsageCacheReadInputTokens, resp.Usage.CacheReadInputTokens))
		}
		if resp.Usage.CacheCreationInputTokens > 0 {
			usageAttrs = append(usageAttrs, attribute.Int(observability.AttrGenAIUsageCacheCreationInputTokens, resp.Usage.CacheCreationInputTokens))
		}
		if resp.Usage.CacheReadInputTokens > 0 || resp.Usage.CacheCreationInputTokens > 0 {
			usageAttrs = append(usageAttrs, attribute.Int(observability.AttrGenAIUsageTotalInputTokens, resp.Usage.TotalInputTokens()))
		}
		llmSpan.SetAttributes(usageAttrs...)
		if resp.ID != "" {
			llmSpan.SetAttributes(attribute.String(observability.AttrGenAIResponseID, resp.ID))
		}
		// gen_ai.response.model — the model the vendor reported back. Falls
		// back to the request model when the provider does not echo one.
		respModel := resp.Model
		if respModel == "" {
			respModel = e.modelName
		}
		if respModel != "" {
			llmSpan.SetAttributes(attribute.String(observability.AttrGenAIResponseModel, respModel))
		}
		if resp.FinishReason != "" {
			llmSpan.SetAttributes(attribute.StringSlice(observability.AttrGenAIResponseFinishReasons, []string{resp.FinishReason}))
		}
		// OTel output includes a finish reason even when the reply is empty.
		if e.usesOTelMessages() || resp.Message.Content != "" || len(resp.Message.ToolCalls) > 0 {
			e.setSpanMessages(llmSpan, observability.AttrGenAIOutputMessages, []llm.ChatMessage{resp.Message}, resp.FinishReason)
		}
		llmSpan.End()

		// Fire AfterLLMCall hook
		if err := e.hooks.Fire(ctx, AfterLLMCall, &HookContext{
			Messages:        messages,
			Response:        resp,
			TaskID:          TaskIDFromContext(ctx),
			CorrelationID:   CorrelationIDFromContext(ctx),
			LLMCallDuration: llmDuration,
			Provider:        e.provider,
			Model:           e.modelName,
		}); err != nil {
			return nil, fmt.Errorf("after LLM call hook: %w", err)
		}

		// Append assistant message to memory.
		//
		// Issue #131 — when the LLM hits finish_reason=length (or otherwise
		// returns empty content) AND made no tool calls, the assistant turn
		// has neither content nor tool_calls. That shape is invalid per the
		// OpenAI chat-completions schema; strict providers (Moonshot,
		// hosted OpenRouter, OpenAI strict mode) reject any subsequent
		// conversation that includes such a turn with HTTP 400. The in-loop
		// recovery below at "If the LLM returned empty text after executing
		// tools" papers over it for the current task, but `persistSession`
		// at the end of Execute writes the polluted memory to disk — and
		// the next request that recovers this session hits the strict
		// validator and returns "something went wrong" to every followup.
		//
		// Substitute a placeholder content string instead of skipping the
		// Append entirely. Skipping would break the assistant↔user turn
		// pairing the empty-content recovery branch relies on (it appends
		// a user nudge that must follow an assistant turn). The placeholder
		// is non-empty so strict validators accept the message, and it
		// names the failure mode so an operator scanning a recovered
		// session understands what happened.
		assistantMsg := resp.Message
		if assistantMsg.Content == "" && len(assistantMsg.ToolCalls) == 0 && !assistantMsg.HasMedia() {
			assistantMsg.Content = emptyAssistantPlaceholder
		}
		// Persist any model-generated media (e.g. an image_generation result)
		// to disk and record its URI, so history stores the reference not the
		// base64 (#255 Phase 5). Bytes stay inline so finalizeResponse still
		// surfaces the image as a file part in the A2A response this turn.
		_ = persistMedia(ctx, &assistantMsg, mediaSubdirGenerated)
		mem.Append(assistantMsg)

		// Check if we're done: the definitive signal is the absence of tool
		// calls. FinishReason is unreliable — some providers return "stop"
		// even when tool calls are present, and others return empty/non-standard
		// values. Only the tool call list determines whether execution continues.
		if len(resp.Message.ToolCalls) == 0 {
			// If the LLM stopped after executing tools, send a continuation
			// nudge. This catches cases where the LLM reports findings instead
			// of completing the full workflow (e.g., stops after exploration
			// without editing/committing/pushing). The maxIter limit prevents
			// infinite loops.
			if i > 0 {
				// Determine if the workflow is incomplete based on required phases.
				workflowIncomplete := false
				if tracker.requireEdit && !tracker.phaseOK(phaseEdit) {
					workflowIncomplete = true
				}
				if tracker.requireFinalize && !tracker.phaseOK(phaseGitOps) {
					workflowIncomplete = true
				}

				// Determine nudge budget:
				// - No workflow phases configured → 1 nudge (can't tell if done)
				// - Workflow phases configured and ALL complete → 0 (agent is done)
				// - Workflow incomplete, no errors → 1 nudge
				// - Workflow incomplete with git errors → 2 nudges
				hasWorkflowRequirements := tracker.requireEdit || tracker.requireFinalize
				maxNudges := 1 // default for agents without workflow phases
				if hasWorkflowRequirements && !workflowIncomplete {
					maxNudges = 0 // workflow is complete — don't nudge
				} else if workflowIncomplete && tracker.phaseHasError[phaseGitOps] {
					maxNudges = 2
				} else if !hasWorkflowRequirements && !tracker.phaseSeen[phaseEdit] && !tracker.phaseSeen[phaseGitOps] {
					// Informational / Q&A conversation — agent only used
					// explore-phase tools (web_search, file_read, etc.) and
					// gave a text response. No code changes were attempted,
					// so there's nothing to "continue" with.
					maxNudges = 0
				}

				if stopNudgesSent < maxNudges {
					stopNudgesSent++

					// Workflow-aware stop-point nudge: check what phases
					// the agent completed successfully before stopping.
					var nudge string
					if stopNudgesSent == 2 {
						// Second nudge: agent stopped again without calling
						// tools despite knowing the task isn't done. Be very
						// forceful.
						nudge = "You stopped AGAIN without calling any tools. " +
							"Do NOT describe what needs to be done — DO it. " +
							"Call the required tools NOW: "
						var steps []string
						if tracker.requireEdit && !tracker.phaseOK(phaseEdit) {
							steps = append(steps, strings.Join(availWriteTools, "/")+
								" to fix the code")
						}
						if tracker.requireFinalize && !tracker.phaseOK(phaseGitOps) {
							if tracker.phaseHasError[phaseGitOps] {
								steps = append(steps, "github_commit (previous attempt FAILED — check the files parameter is a JSON array)")
							}
							steps = append(steps, "github_push -> github_create_pr")
						}
						if len(steps) > 0 {
							nudge += strings.Join(steps, ", then ") + "."
						} else {
							nudge += "complete the remaining steps."
						}
					} else if tracker.requireEdit && !tracker.phaseSeen[phaseEdit] {
						// Never wrote anything — stuck in exploration
						nudge = "You stopped without making any code changes. " +
							"You called: " + strings.Join(dedup(toolsUsed), ", ") + ". " +
							"You MUST continue: "
						if tracker.requireEdit {
							nudge += "edit the code"
						}
						if tracker.requireFinalize {
							nudge += ", then commit, push, and create PR"
						}
						nudge += ". Available write tools: " + strings.Join(availWriteTools, ", ") + "."
					} else if tracker.requireEdit && tracker.phaseSeen[phaseEdit] && tracker.requireFinalize && !tracker.phaseOK(phaseGitOps) {
						// Edited but git ops either missing or had errors
						nudge = "You edited files but "
						if tracker.phaseHasError[phaseGitOps] {
							nudge += "some git operations FAILED. Fix the errors and retry: "
						} else {
							nudge += "stopped before git operations. Complete NOW: "
						}
						nudge += "github_status -> github_commit -> github_push -> github_create_pr."
					} else {
						// Standard: completed or no requirements
						nudge = "You stopped. If the task is complete, summarize what was done. " +
							"If not, continue with the remaining steps."
					}
					e.logger.Info("sending continuation nudge", map[string]any{
						"task_id":     TaskIDFromContext(ctx),
						"iteration":   i,
						"tools_used":  strings.Join(toolsUsed, ", "),
						"has_edits":   tracker.phaseSeen[phaseEdit],
						"has_git":     tracker.phaseSeen[phaseGitOps],
						"git_errors":  tracker.phaseHasError[phaseGitOps],
						"nudge_count": stopNudgesSent,
						"max_nudges":  maxNudges,
					})
					mem.Append(llm.ChatMessage{
						Role:    llm.RoleUser,
						Content: nudge,
					})
					continue
				}
			}

			// If the LLM returned empty text after executing tools, re-prompt
			// it once to produce a meaningful summary instead of sending nothing.
			// A media-only response (e.g. a generated image with no caption) is
			// NOT empty — HasMedia() guards against re-prompting / overwriting it.
			if strings.TrimSpace(resp.Message.Content) == "" && !resp.Message.HasMedia() && i > 0 {
				mem.Append(llm.ChatMessage{
					Role:    llm.RoleUser,
					Content: "Your response was empty. Please provide a brief summary of what you found, what you were unable to do, and suggest next steps.",
				})
				retryReq := &llm.ChatRequest{
					MaxTokens: e.maxTokens,
					Messages:  mem.Messages(),
				}
				retryStart := time.Now()
				if retryResp, retryErr := e.client.Chat(ctx, retryReq); retryErr == nil && strings.TrimSpace(retryResp.Message.Content) != "" {
					resp = retryResp
					mem.Append(resp.Message)
					// Fire AfterLLMCall so audit + headers capture the retry's
					// usage/duration alongside the original turn.
					_ = e.hooks.Fire(ctx, AfterLLMCall, &HookContext{
						Messages:        mem.Messages(),
						Response:        retryResp,
						TaskID:          TaskIDFromContext(ctx),
						CorrelationID:   CorrelationIDFromContext(ctx),
						LLMCallDuration: time.Since(retryStart),
						Provider:        e.provider,
						Model:           e.modelName,
					})
				}
			}
			if strings.TrimSpace(resp.Message.Content) == "" && !resp.Message.HasMedia() {
				resp.Message.Content = "I processed your request but wasn't able to produce a response. Please try again."
			}
			e.persistSession(task.ID, mem)
			e.setSpanMessages(span, observability.AttrGenAIOutputMessages, []llm.ChatMessage{{Role: llm.RoleAssistant, Content: resp.Message.Content}}, "stop")
			return e.finalizeResponse(ctx, resp.Message, largeToolOutputs...), nil
		}

		// Execute tool calls
		if e.tools == nil {
			if strings.TrimSpace(resp.Message.Content) == "" && !resp.Message.HasMedia() {
				resp.Message.Content = "I processed your request but wasn't able to produce a response. Please try again."
			}
			e.persistSession(task.ID, mem)
			e.setSpanMessages(span, observability.AttrGenAIOutputMessages, []llm.ChatMessage{{Role: llm.RoleAssistant, Content: resp.Message.Content}}, "stop")
			return e.finalizeResponse(ctx, resp.Message, largeToolOutputs...), nil
		}

		// The LLM made tool calls -- it's making progress. Allow
		// another nudge if it stops again after this round.
		stopNudgesSent = 0

		iterResults := make([]toolIterResult, 0, len(resp.Message.ToolCalls))

		for _, tc := range resp.Message.ToolCalls {
			// Honor cancellation between tool calls within an iteration —
			// orchestrators that cancel mid-iteration get fast exit
			// without burning more LLM/tool spend. See issue #88 / FWS-4.
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			toolsUsed = append(toolsUsed, tc.Function.Name)

			// Classify the tool once for the tool_exec audit stamping (#484).
			toolClass, toolKind := e.classifyTool(tc.Function.Name)

			// Fire BeforeToolExec hook
			if err := e.hooks.Fire(ctx, BeforeToolExec, &HookContext{
				ToolName:      tc.Function.Name,
				ToolInput:     tc.Function.Arguments,
				TaskID:        TaskIDFromContext(ctx),
				CorrelationID: CorrelationIDFromContext(ctx),
				ToolClass:     toolClass,
				ToolKind:      toolKind,
			}); err != nil {
				return nil, fmt.Errorf("before tool exec hook: %w", err)
			}

			// Execute tool. Capture wall-clock duration so the
			// AfterToolExec hook can stamp duration_ms on the tool_exec
			// audit event. See issue #87 / FWS-3.
			toolStart := time.Now()
			// Phase 3 (#104) — child span around the tool call. Span
			// name is "tool.<tool_name>" so a flame graph groups tools
			// by kind without a query. Phase 3.5 (#130) added optional
			// args/result content capture under CaptureContent + Redact.
			toolCtx, toolSpan := Tracer().Start(ctx, "tool."+tc.Function.Name)
			// OTel GenAI tool conventions (gen_ai.tool.*). MCP-backed tools
			// map to the "extension" tool type (an agent-side bridge to an
			// external system); all others are "function". Uses the
			// registry's MCPSource marker, not the "<server>__<tool>" name
			// shape — non-MCP namespaced (API per-op) tools share that shape
			// but must not be typed as MCP extensions.
			toolType := observability.ToolTypeFunction
			isMCPTool := e.tools != nil && e.tools.IsMCPTool(tc.Function.Name)
			if isMCPTool {
				toolType = observability.ToolTypeExtension
			}
			toolSpan.SetAttributes(
				attribute.String(observability.AttrGenAIOperationName, observability.OpExecuteTool),
				attribute.String(observability.AttrGenAIToolName, tc.Function.Name),
				attribute.String(observability.AttrGenAIToolType, toolType),
			)
			if tc.ID != "" {
				toolSpan.SetAttributes(attribute.String(observability.AttrGenAIToolCallID, tc.ID))
			}
			// MCP tool calls carry the MCP method that the executor issues
			// downstream. (mcp.session.id / mcp.protocol.version need the MCP
			// manager plumbed to the executor — tracked as a follow-up.)
			if isMCPTool {
				toolSpan.SetAttributes(attribute.String(observability.AttrMCPMethodName, observability.MCPMethodToolsCall))
			}
			// With compression enabled (deferToolTruncation), relax
			// tool-internal output caps so the full result reaches the
			// compression hook instead of being destructively cut inside
			// the tool. The pre-hook safety ceiling below still bounds it.
			if e.deferToolTruncation {
				toolCtx = tools.WithRelaxedLimits(toolCtx)
			}
			// gen_ai.tool.description + gen_ai.tool.call.arguments are
			// content-bearing; semconv flags them sensitive, so they ride
			// the CaptureContent opt-in.
			if e.tracingCfg.CaptureContent {
				if desc := toolDescByName[tc.Function.Name]; desc != "" {
					toolSpan.SetAttributes(attribute.String(
						observability.AttrGenAIToolDescription,
						PrepareSpanContent(desc, e.tracingCfg.Redact, e.tracingCfg.MaxContentBytes),
					))
				}
				if tc.Function.Arguments != "" {
					toolSpan.SetAttributes(attribute.String(
						observability.AttrGenAIToolCallArguments,
						PrepareSpanContent(tc.Function.Arguments, e.tracingCfg.Redact, e.tracingCfg.MaxContentBytes),
					))
				}
			}
			var result string
			var resultMedia []llm.MediaRef
			var execErr error
			// Use the media-capable path when the executor supports it, so a
			// tool (e.g. a screenshot) can return an image the model sees (#582).
			if me, ok := e.tools.(MediaToolExecutor); ok {
				result, resultMedia, execErr = me.ExecuteWithMedia(toolCtx, tc.Function.Name, json.RawMessage(tc.Function.Arguments))
			} else {
				result, execErr = e.tools.Execute(toolCtx, tc.Function.Name, json.RawMessage(tc.Function.Arguments))
			}
			toolDuration := time.Since(toolStart)
			if execErr != nil {
				toolSpan.RecordError(execErr)
				toolSpan.SetStatus(codes.Error, execErr.Error())
				// OTel-standard error classification (replaces forge.tool.error).
				toolSpan.SetAttributes(attribute.String(observability.AttrErrorType, "tool_execution_error"))
				result = fmt.Sprintf("Error executing tool %s: %s", tc.Function.Name, execErr.Error())
			}
			// Phase 3.5 (#130) — tool result content capture. The
			// error-path `result` (set above) is the synthetic
			// "Error executing tool" string the loop returns to the
			// LLM; capturing it gives backends the same view the LLM
			// will see on the next iteration.
			if e.tracingCfg.CaptureContent && result != "" {
				toolSpan.SetAttributes(attribute.String(
					observability.AttrGenAIToolCallResult,
					PrepareSpanContent(result, e.tracingCfg.Redact, e.tracingCfg.MaxContentBytes),
				))
			}
			toolSpan.End()
			iterResults = append(iterResults, toolIterResult{
				Name:     tc.Function.Name,
				Failed:   execErr != nil,
				FilePath: extractReadFilePath(tc.Function.Name, tc.Function.Arguments),
			})

			// Truncate oversized tool results to avoid LLM API errors.
			// Limit is proportional to model context budget (25%, floor 2K, cap 400K).
			//
			// With compression enabled (deferToolTruncation), the cut moves
			// to AFTER the hooks: pre-hook truncation destroys data AND
			// breaks the JSON envelopes the compression hook could shrink
			// losslessly (live finding: a 108KB kubectl -o json envelope was
			// cut mid-string, defeating compression entirely). A generous
			// pre-hook safety ceiling still bounds pathological outputs so
			// hooks never scan unbounded payloads; the normal cap is applied
			// to the post-hook (usually compressed) result below.
			if e.deferToolTruncation {
				ceiling := e.maxToolResultChars * toolResultCeilingMultiplier
				if ceiling > toolResultCeilingAbsolute {
					ceiling = toolResultCeilingAbsolute
				}
				result = truncateToolResult(result, ceiling)
			} else if len(result) > e.maxToolResultChars {
				result = result[:e.maxToolResultChars] + "\n\n[OUTPUT TRUNCATED -- original length: " + strconv.Itoa(len(result)) + " chars]"
			}

			// Fire AfterToolExec hook -- hooks may redact ToolOutput.
			afterHctx := &HookContext{
				ToolName:         tc.Function.Name,
				ToolInput:        tc.Function.Arguments,
				ToolOutput:       result,
				Error:            execErr,
				TaskID:           TaskIDFromContext(ctx),
				CorrelationID:    CorrelationIDFromContext(ctx),
				ToolExecDuration: toolDuration,
				ToolClass:        toolClass,
				ToolKind:         toolKind,
			}
			if err := e.hooks.Fire(ctx, AfterToolExec, afterHctx); err != nil {
				return nil, fmt.Errorf("after tool exec hook: %w", err)
			}
			result = afterHctx.ToolOutput // allow hooks to redact output

			// Deferred mode: apply the normal cap to the post-hook result —
			// compression usually brought it far below the limit, making
			// this a no-op; when it didn't, the context window still wins.
			if e.deferToolTruncation {
				result = truncateToolResult(result, e.maxToolResultChars)
			}

			// Handle artifact-emitting tools (file_create, browser_screenshot):
			// always create a file part. For other tools with large output,
			// detect content type. Skip cli_execute and browser_* tools:
			// they're intermediate tools — the LLM should analyze their
			// output and produce a human-readable response, not forward raw
			// JSON/digests. Attaching their output as a file causes the LLM
			// to say "see attached" instead of writing a report.
			if part := fileArtifactFromToolResult(ctx, tc.Function.Name, result); part != nil {
				largeToolOutputs = append(largeToolOutputs, *part)
			} else if part := largeOutputFilePart(tc.Function.Name, result); part != nil {
				largeToolOutputs = append(largeToolOutputs, *part)
			}

			// Append tool result to memory. When the tool returned media the
			// model should see (e.g. a screenshot, #582), attach it as image
			// Parts alongside the text Content; the provider serializes them
			// into the tool_result (Anthropic) or falls back to text. Bytes ride
			// inline for the turn only (MediaRef.Bytes is json:"-"), so the image
			// is not persisted into session history.
			toolMsg := llm.ChatMessage{
				Role:       llm.RoleTool,
				Content:    result,
				ToolCallID: tc.ID,
				Name:       tc.Function.Name,
			}
			for i := range resultMedia {
				if len(resultMedia[i].Bytes) == 0 {
					continue
				}
				toolMsg.Parts = append(toolMsg.Parts, llm.NewMediaContentPart(llm.ContentPartImage, resultMedia[i]))
			}
			mem.Append(toolMsg)
		}

		// Record this iteration's tools for workflow tracking.
		tracker.recordIteration(iterResults)

		// Proactive mid-loop nudge (fires while agent is still calling tools).
		if nudgeMsg, shouldNudge := tracker.generateProactiveNudge(availWriteTools); shouldNudge {
			e.logger.Info("sending proactive workflow nudge", map[string]any{
				"task_id":           TaskIDFromContext(ctx),
				"iteration":         i,
				"consecutive_reads": tracker.consecutiveReads,
			})
			mem.Append(llm.ChatMessage{Role: llm.RoleUser, Content: nudgeMsg})
		}
	}

	e.persistSession(task.ID, mem)
	return nil, fmt.Errorf("agent loop exceeded maximum iterations (%d)", e.maxIter)
}

// persistSession saves the current memory state to disk (best-effort).
// It strips orphaned tool calls from the last assistant message to prevent
// the Responses API from rejecting recovered sessions with
// "No tool output found for function call".
func (e *LLMExecutor) persistSession(taskID string, mem *Memory) {
	if e.store == nil {
		return
	}
	mem.mu.Lock()
	msgs := make([]llm.ChatMessage, len(mem.messages))
	copy(msgs, mem.messages)
	mem.mu.Unlock()

	// Build a set of tool call IDs that have matching tool results.
	answeredCalls := make(map[string]bool)
	for _, m := range msgs {
		if m.Role == llm.RoleTool && m.ToolCallID != "" {
			answeredCalls[m.ToolCallID] = true
		}
	}

	// Strip unanswered tool calls from assistant messages to avoid
	// orphaned function_call items in the persisted session.
	for i := range msgs {
		if msgs[i].Role != llm.RoleAssistant || len(msgs[i].ToolCalls) == 0 {
			continue
		}
		var kept []llm.ToolCall
		for _, tc := range msgs[i].ToolCalls {
			if answeredCalls[tc.ID] {
				kept = append(kept, tc)
			}
		}
		if len(kept) != len(msgs[i].ToolCalls) {
			msgs[i].ToolCalls = kept
		}
	}

	data := &SessionData{
		TaskID:   taskID,
		Messages: msgs,
		Summary:  mem.existingSummary,
	}

	if err := e.store.Save(data); err != nil {
		if errors.Is(err, ErrConflict) {
			// A concurrent writer committed first; we yielded rather than
			// clobber it (remote backend). Expected, not a failure.
			e.logger.Info("session persist yielded to a concurrent writer", map[string]any{
				"task_id": taskID,
			})
		} else {
			e.logger.Warn("failed to persist session", map[string]any{
				"task_id": taskID, "error": err.Error(),
			})
		}
	}
}

// ExecuteStream runs the tool-calling loop non-streaming, then emits the final
// response as a single message on the channel. True word-by-word streaming is v2.
func (e *LLMExecutor) ExecuteStream(ctx context.Context, task *a2a.Task, msg *a2a.Message) (<-chan *a2a.Message, error) {
	ch := make(chan *a2a.Message, 1)
	go func() {
		defer close(ch)
		resp, err := e.Execute(ctx, task, msg)
		if err != nil {
			ch <- &a2a.Message{
				Role:  a2a.MessageRoleAgent,
				Parts: []a2a.Part{a2a.NewTextPart("Error: " + err.Error())},
			}
			return
		}
		ch <- resp
	}()
	return ch, nil
}

// Close is a no-op for LLMExecutor.
func (e *LLMExecutor) Close() error { return nil }

// classifyTool resolves the tool's class (Category) and a finer kind for the
// tool_exec audit stamping (#484). class is one of "builtin" | "adapter" |
// "dev" | "custom", or "" when the executor can't classify the tool (e.g. a
// test stub that doesn't expose ClassOf). kind is set only where cheaply known:
// an adapter tool splits into "mcp" (MCP-backed) vs "api". "adapter" is the
// string form of tools.CategoryAdapter — kept as a literal so runtime need not
// import the tools package (the ToolExecutor interface is structural for the
// same reason).
func (e *LLMExecutor) classifyTool(name string) (class, kind string) {
	if c, ok := e.tools.(interface{ ClassOf(string) string }); ok {
		class = c.ClassOf(name)
	}
	if class == "adapter" && e.tools != nil {
		// Adapters are api/mcp today, so non-MCP ⇒ api. If a third adapter kind
		// is ever added it would be mislabeled "api" here — revisit this split
		// when a new tools.CategoryAdapter subtype appears.
		if e.tools.IsMCPTool(name) {
			kind = "mcp"
		} else {
			kind = "api"
		}
	}
	return class, kind
}

// a2aMessageToLLM converts an A2A message to an LLM chat message.
func a2aMessageToLLM(msg a2a.Message) llm.ChatMessage {
	role := llm.RoleUser
	if msg.Role == a2a.MessageRoleAgent {
		role = llm.RoleAssistant
	}

	out := llm.ChatMessage{
		Role:    role,
		Content: msg.PromptText(),
	}

	// Project image and document file parts into multimodal content parts
	// (#255 Phase 2/3). Content (PromptText) stays the flattened text-of-record
	// — authoritative for the guardrail/intent scanners and back-compat. Parts
	// is set only when the message carries supported media, and then it carries
	// the projected text as one block plus each media part, so the provider
	// serializes the full turn without dropping the text. Unsupported file parts
	// never reach here: the ingest gate (checkInboundMedia) already rejected them.
	var media []llm.ContentPart
	for _, p := range msg.Parts {
		if p.Kind != a2a.PartKindFile || p.File == nil || len(p.File.Bytes) == 0 {
			continue
		}
		switch {
		case IsImageMIME(p.File.MimeType):
			media = append(media, llm.NewMediaContentPart(llm.ContentPartImage, llm.MediaRef{
				MimeType: NormalizeImageMIME(p.File.MimeType),
				Bytes:    p.File.Bytes,
			}))
		case IsDocumentMIME(p.File.MimeType):
			media = append(media, llm.NewMediaContentPart(llm.ContentPartDocument, llm.MediaRef{
				MimeType: p.File.MimeType,
				Bytes:    p.File.Bytes,
			}))
		}
	}
	if len(media) > 0 {
		parts := make([]llm.ContentPart, 0, len(media)+1)
		if out.Content != "" {
			parts = append(parts, llm.NewTextContentPart(out.Content))
		}
		out.Parts = append(parts, media...)
	}
	return out
}

// a2aMessagesEqual reports whether two A2A messages have the same role
// and the same concatenated text content. Used by Execute's history-
// load path (issue #143) to detect the runner's pre-appended
// params.Message in task.History and avoid emitting it as a duplicate
// alongside the *msg argument.
//
// Only the LLM-visible projection matters here (role + text content) —
// the message envelope's part-kind enumeration and metadata are
// irrelevant to whether the LLM sees a duplicate user turn.
func a2aMessagesEqual(a, b a2a.Message) bool {
	if a.Role != b.Role {
		return false
	}
	return a2aMessageToLLM(a).Content == a2aMessageToLLM(b).Content
}

// artifactEmittingTools name the tools whose result JSON describes a file to
// attach as a channel artifact. file_create carries the bytes inline in
// `content`; browser_screenshot writes a PNG to disk under the agent files
// directory and carries only `path`, so image bytes never enter the LLM
// conversation.
var artifactEmittingTools = map[string]bool{
	"file_create":        true,
	"browser_screenshot": true,
}

// browserToolNames is the exact browser tool family. Matching by this set,
// rather than a "browser_" prefix, avoids suppressing large-output
// auto-attach for an unrelated (future or skill-defined) tool that merely
// starts with "browser_".
var browserToolNames = map[string]bool{
	"browser_navigate":   true,
	"browser_state":      true,
	"browser_click":      true,
	"browser_fill":       true,
	"browser_extract":    true,
	"browser_screenshot": true,
}

// fileArtifactFromToolResult parses an artifact-emitting tool's result into a
// file part. Returns nil for other tools or unparseable results (the
// confirmation text still reaches the LLM either way).
//
// file_create carries bytes inline. browser_screenshot names a PNG on disk
// whose path MUST resolve inside the agent files directory: dispatch here is
// by tool *name*, so a name-only read would let a skill-defined tool named
// "browser_screenshot" (a name the parser accepts) return an arbitrary
// absolute path and exfiltrate any file to a channel — a primitive
// file_create's inline bytes never had. The confinement check closes that.
func fileArtifactFromToolResult(ctx context.Context, toolName, result string) *a2a.Part {
	if !artifactEmittingTools[toolName] {
		return nil
	}
	var fc struct {
		Filename string `json:"filename"`
		Content  string `json:"content"`
		MimeType string `json:"mime_type"`
		Path     string `json:"path"`
	}
	if err := json.Unmarshal([]byte(result), &fc); err != nil || fc.Filename == "" {
		return nil
	}

	var data []byte
	if toolName == "file_create" {
		// Historical behavior: inline bytes only, attached even when empty.
		data = []byte(fc.Content)
	} else {
		// Disk-backed artifact (browser_screenshot): read only from within
		// the agent files directory.
		path, ok := confinedFilesPath(ctx, fc.Path)
		if !ok {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		data = b
	}

	return &a2a.Part{
		Kind: a2a.PartKindFile,
		File: &a2a.FileContent{
			Name:     fc.Filename,
			MimeType: fc.MimeType,
			Bytes:    data,
		},
	}
}

// confinedFilesPath resolves p and returns it only when it lies inside the
// agent files directory carried on ctx. An empty files dir or a path that
// escapes it (via .. or absolute divergence) is rejected.
func confinedFilesPath(ctx context.Context, p string) (string, bool) {
	dir := FilesDirFromContext(ctx)
	if dir == "" || p == "" {
		return "", false
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", false
	}
	absPath, err := filepath.Abs(p)
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(absDir, absPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return absPath, true
}

// isIntermediateOutputTool reports whether a tool's output is an intermediate
// observation the LLM should analyze rather than a deliverable to auto-attach
// when large. cli_execute output is raw command JSON; browser_* outputs are
// page digests/extracts.
func isIntermediateOutputTool(toolName string) bool {
	return toolName == "cli_execute" || browserToolNames[toolName]
}

// largeOutputFilePart decides whether a non-artifact tool's large output is
// auto-attached to the channel response as a file part, returning the part or
// nil.
//
// It attaches ONLY genuine prose deliverables (markdown). It never attaches:
//   - intermediate-output tools (cli_execute, browser_*) — the model must
//     analyze and summarize these, not forward them ("see attached");
//   - MCP tool outputs (name contains "__") — these are structured API
//     payloads (e.g. a Jira JQL search), not prose deliverables. The model
//     must summarize them; forwarding the raw dump to a channel is exactly
//     what a user never wants;
//   - artifact-emitting tools — handled explicitly by fileArtifactFromToolResult;
//   - output below the size threshold — the text answer carries it;
//   - content the ctxzip compression hook already ran on. A compressed tool
//     output carries "<<ctxzip:...>>" markers and is no longer valid JSON, so
//     the detectFileType sniff below misclassifies it as markdown and would
//     attach it — the exact bug that shipped a raw JSON blob as a `.md` file.
//     A marker means "raw compressed tool dump", never a clean deliverable;
//   - raw structured data (JSON/YAML) that is still uncompressed.
//
// The three suppression signals (MCP name, compression marker, detected
// JSON/YAML) are deliberately redundant: content sniffing alone is defeated
// once compression has mangled the bytes, so the tool-name and marker checks
// are what actually hold for large real-world outputs.
func largeOutputFilePart(toolName, result string) *a2a.Part {
	if isIntermediateOutputTool(toolName) || artifactEmittingTools[toolName] || len(result) <= largeToolOutputThreshold {
		return nil
	}
	// MCP tool → structured payload, summarize don't forward. The "__"
	// namespace separator is reserved for MCP names (see MCPTool docs).
	if strings.Contains(toolName, "__") {
		return nil
	}
	// Compressed content is a raw tool dump, not a deliverable — and its
	// markers defeat the content sniff below.
	if strings.Contains(result, CompressionMarkerPrefix) {
		return nil
	}
	name, mime := detectFileType(result, toolName)
	if mime == "application/json" || mime == "text/yaml" {
		return nil
	}
	return &a2a.Part{
		Kind: a2a.PartKindFile,
		File: &a2a.FileContent{
			Name:     name,
			MimeType: mime,
			Bytes:    []byte(result),
		},
	}
}

// detectFileType inspects tool output content and returns an appropriate
// filename and MIME type. JSON and YAML content gets typed extensions;
// everything else defaults to markdown.
func detectFileType(content, toolName string) (filename, mimeType string) {
	trimmed := strings.TrimSpace(content)
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
		// Quick check: try to parse as JSON.
		if json.Valid([]byte(trimmed)) {
			return toolName + "-output.json", "application/json"
		}
	}
	if strings.HasPrefix(trimmed, "---") {
		return toolName + "-output.yaml", "text/yaml"
	}
	return toolName + "-output.md", "text/markdown"
}

// llmMessageToA2A converts an LLM chat message to an A2A message.
// Any extra parts (e.g. large tool output files) are appended after the text part.
func llmMessageToA2A(msg llm.ChatMessage, extraParts ...a2a.Part) *a2a.Message {
	role := a2a.MessageRoleAgent
	if msg.Role == llm.RoleUser {
		role = a2a.MessageRoleUser
	}

	parts := []a2a.Part{a2a.NewTextPart(msg.Content)}
	// Surface model-generated media (e.g. an image_generation result) as file
	// parts in the response (#255 Phase 5). Text parts are already covered by
	// msg.Content above.
	for _, p := range msg.Parts {
		if p.Media == nil || len(p.Media.Bytes) == 0 {
			continue
		}
		if p.Type == llm.ContentPartImage || p.Type == llm.ContentPartDocument {
			parts = append(parts, a2a.NewFilePart(a2a.FileContent{
				MimeType: p.Media.MimeType,
				Bytes:    p.Media.Bytes,
			}))
		}
	}
	parts = append(parts, extraParts...)

	return &a2a.Message{
		Role:  role,
		Parts: parts,
	}
}

// setSpanMessages stamps a structured messages attribute
// (gen_ai.input.messages / gen_ai.output.messages, current OTel GenAI
// semconv, superseding the flat-string gen_ai.prompt / gen_ai.completion)
// when CaptureContent is enabled (#130). It runs the redact-then-truncate
// pipeline, capping the value at tracingCfg.MaxContentBytes. The
// default Forge format uses PrepareSpanContent for audit payload parity.
func (e *LLMExecutor) setSpanMessages(span trace.Span, key string, messages []llm.ChatMessage, finishReason string) {
	if !e.tracingCfg.CaptureContent {
		return
	}
	if e.usesOTelMessages() {
		e.setOTelSpanMessages(span, key, messages, finishReason)
		return
	}
	if serialized := serializeChatMessages(messages); serialized != "" {
		span.SetAttributes(attribute.String(key, PrepareSpanContent(serialized, e.tracingCfg.Redact, e.tracingCfg.MaxContentBytes)))
	}
}

// finalizeResponse builds the A2A message for the final agent response and,
// when the LLM body itself is long enough to be split into "inline summary +
// attached markdown" by channel adapters, asks the LLM for a real summary.
// The summary is attached as Message.Summary; channels prefer it over
// head-truncating the verbose body. Failure to produce a summary is non-fatal
// — channels fall back to their existing head-truncation behavior.
//
// When the LLM text is short but a tool produced a large file part, no
// summariser pass is needed: the LLM text is already the summary of the file
// content, and channel adapters already use it that way.
func (e *LLMExecutor) finalizeResponse(ctx context.Context, msg llm.ChatMessage, extraParts ...a2a.Part) *a2a.Message {
	out := llmMessageToA2A(msg, extraParts...)
	if len(msg.Content) > summaryInlineThreshold {
		out.Summary = generateSummary(ctx, e.client, msg.Content)
	}
	// Attach any follow-up actions the agent offered this turn (#562) so an
	// interactive channel can render them as buttons. Absent for the common
	// case (no suggest_actions call) → metadata stays nil.
	if actions := ActionsCollectorFromContext(ctx).Actions(); len(actions) > 0 {
		if out.Metadata == nil {
			out.Metadata = make(map[string]any)
		}
		out.Metadata[MetadataKeyActions] = actions
	}
	return out
}

// isWriteActionTool returns true for tools that modify state (edit, write,
// commit, push, create PR) as opposed to read-only tools (read, grep, glob,
// directory_tree, clone, status).
func isWriteActionTool(name string) bool {
	switch name {
	case "code_agent_edit", "code_agent_write", "code_agent_patch",
		"github_commit", "github_push", "github_create_pr",
		"github_checkout", "github_create_issue",
		"file_create", "code_agent_run":
		return true
	}
	// Catch any tool with "edit", "write", "commit", "push" in the name.
	lower := strings.ToLower(name)
	for _, kw := range []string{"edit", "write", "commit", "push", "patch", "create"} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// ─── Workflow Tracker ────────────────────────────────────────────────

// workflowPhase classifies tools by their role in the coding workflow.
type workflowPhase int

const (
	phaseSetup   workflowPhase = iota // clone, scaffold
	phaseExplore                      // read, grep, glob, tree, read_skill
	phaseEdit                         // edit, write, patch
	phaseGitOps                       // status, commit, push, create_pr
)

// toolIterResult captures a tool call's name, whether it failed, and
// (for read tools) the file path that was read.
type toolIterResult struct {
	Name     string
	Failed   bool
	FilePath string // non-empty for file_read / code_agent_read
}

// workflowTracker monitors agent behavior to detect exploration loops
// and missing workflow phases. The agent never sees iteration counts.
type workflowTracker struct {
	phaseSeen          map[workflowPhase]bool
	phaseHasError      map[workflowPhase]bool // at least one tool in this phase errored
	consecutiveReads   int                    // resets when a non-explore tool is called
	totalReadIters     int
	itersSinceLastEdit int // iterations since last edit-phase tool
	planCheckpointDone bool
	transitionDone     bool
	urgentDone         bool
	gitNudgeDone       bool
	verifyNudgeDone    bool           // post-edit verification nudge (fires once)
	requireEdit        bool           // skill(s) declared workflow_phase: edit
	requireFinalize    bool           // skill(s) declared workflow_phase: finalize
	fileReadCounts     map[string]int // path → read count (for re-read detection)
	rereadNudgeDone    bool           // fires once per re-read batch
}

func newWorkflowTracker(phases []string) *workflowTracker {
	wt := &workflowTracker{
		phaseSeen:      make(map[workflowPhase]bool),
		phaseHasError:  make(map[workflowPhase]bool),
		fileReadCounts: make(map[string]int),
	}
	for _, p := range phases {
		switch p {
		case "edit":
			wt.requireEdit = true
		case "finalize":
			wt.requireFinalize = true
		}
	}
	return wt
}

// phaseOK returns true if the phase was seen AND had no errors.
func (wt *workflowTracker) phaseOK(p workflowPhase) bool {
	return wt.phaseSeen[p] && !wt.phaseHasError[p]
}

// toolPhase classifies a tool name into a workflow phase.
func toolPhase(name string) workflowPhase {
	switch name {
	case "github_clone", "code_agent_scaffold", "github_checkout":
		return phaseSetup
	case "code_agent_read", "grep_search", "glob_search", "directory_tree", "read_skill", "github_status",
		"github_list_prs", "github_get_user", "github_list_stargazers", "github_list_forks",
		"github_pr_author_profiles", "github_stargazer_profiles":
		return phaseExplore
	case "code_agent_edit", "code_agent_write", "code_agent_patch", "file_create", "code_agent_run":
		return phaseEdit
	case "github_commit", "github_push", "github_create_pr":
		return phaseGitOps
	}
	// Keyword fallback
	lower := strings.ToLower(name)
	for _, kw := range []string{"read", "grep", "glob", "search", "tree", "status"} {
		if strings.Contains(lower, kw) {
			return phaseExplore
		}
	}
	for _, kw := range []string{"edit", "write", "patch", "create"} {
		if strings.Contains(lower, kw) {
			return phaseEdit
		}
	}
	for _, kw := range []string{"commit", "push"} {
		if strings.Contains(lower, kw) {
			return phaseGitOps
		}
	}
	return phaseSetup // default: setup / unknown
}

// recordIteration updates the tracker based on which tools were called and
// whether they succeeded or failed. Failed tools mark phaseHasError but still
// mark phaseSeen (the tool was attempted). The phaseOK() method checks both.
func (wt *workflowTracker) recordIteration(results []toolIterResult) {
	allExplore := true
	for _, r := range results {
		phase := toolPhase(r.Name)
		wt.phaseSeen[phase] = true
		if r.Failed {
			wt.phaseHasError[phase] = true
		}
		if phase != phaseExplore {
			allExplore = false
		}
		// Track file reads for re-read detection.
		if r.FilePath != "" && !r.Failed {
			wt.fileReadCounts[r.FilePath]++
		}
	}

	if allExplore && len(results) > 0 {
		wt.consecutiveReads++
		wt.totalReadIters++
	} else {
		wt.consecutiveReads = 0
	}

	// Track iterations since last edit
	hasEdit := false
	for _, r := range results {
		if toolPhase(r.Name) == phaseEdit && !r.Failed {
			hasEdit = true
			break
		}
	}
	if hasEdit {
		wt.itersSinceLastEdit = 0
	} else {
		wt.itersSinceLastEdit++
	}
}

// generateProactiveNudge returns a behavioral nudge if the agent is stuck in
// an exploration loop. Nudges escalate monotonically — each tier fires once.
func (wt *workflowTracker) generateProactiveNudge(availWriteTools []string) (string, bool) {
	// Re-read detection nudge: highest priority — fires once when any file
	// has been read 2+ times, which wastes context and triggers compaction.
	if !wt.rereadNudgeDone {
		var rereadFiles []string
		for path, count := range wt.fileReadCounts {
			if count >= 2 {
				rereadFiles = append(rereadFiles, path)
			}
		}
		if len(rereadFiles) > 0 {
			wt.rereadNudgeDone = true
			return "STOP RE-READING FILES: You have already read " +
				strings.Join(rereadFiles, ", ") + " earlier in this session. " +
				"The content was lost to compaction. Do NOT read the entire file again — " +
				"that will trigger more compaction and lose context again. Instead: " +
				"1) State your hypothesis based on what you learned. " +
				"2) If you need specific lines, use offset/limit parameters. " +
				"3) Proceed to edit based on your current knowledge.", true
		}
	}

	// Git workflow nudge: only if finalize is required
	if wt.requireFinalize && wt.phaseOK(phaseEdit) && !wt.phaseOK(phaseGitOps) && wt.itersSinceLastEdit >= 4 && !wt.gitNudgeDone {
		wt.gitNudgeDone = true
		nudge := "You edited files but haven't committed. "
		if wt.requireEdit && wt.verifyNudgeDone {
			nudge += "BEFORE committing: does your edit change RUNTIME behavior, not just types or tests? " +
				"Does the failing input now reach a code path that handles it correctly? " +
				"If your edit only modifies test files, it does NOT fix the bug — edit source code first. "
		}
		nudge += "Complete the git workflow: " +
			"github_status -> github_commit -> github_push -> github_create_pr."
		return nudge, true
	}

	// Post-edit verification nudge: fires once immediately after first edit in bug-fix workflows.
	if wt.requireEdit && wt.phaseOK(phaseEdit) && (!wt.requireFinalize || !wt.phaseOK(phaseGitOps)) && !wt.verifyNudgeDone && wt.itersSinceLastEdit == 1 {
		wt.verifyNudgeDone = true
		return "VERIFY YOUR FIX: You just edited code. Before committing, trace the failing input through your new code: " +
			"1) What value was causing the bug (e.g., an object, null, wrong type)? " +
			"2) Does that value now reach a code path that handles it correctly? " +
			"3) Read the functions your new code calls — do they accept that input type? " +
			"If the fix only adds types or annotations without changing runtime behavior, it is wrong. " +
			"If correct, proceed to commit.", true
	}

	// Exploration loop nudges: only if edit is required
	if wt.requireEdit {
		if wt.phaseOK(phaseEdit) {
			return "", false
		}

		if wt.consecutiveReads >= 8 && !wt.urgentDone {
			wt.urgentDone = true
			return "STOP READING. You have explored " + fmt.Sprintf("%d", wt.consecutiveReads) +
				" consecutive iterations without a single edit. Act on what you know NOW. " +
				"Call " + strings.Join(availWriteTools, "/") + " immediately. An imperfect fix is better than endless exploration.", true
		}

		if wt.consecutiveReads >= 6 && !wt.transitionDone {
			wt.transitionDone = true
			return "You have been exploring for " + fmt.Sprintf("%d", wt.consecutiveReads) +
				" consecutive iterations without making changes. " +
				"If fixing a bug, have you traced it to its origin? Have you read the functions you plan to change? " +
				"If not, do those reads now. Otherwise, Start editing with " + strings.Join(availWriteTools, ", ") + ". " +
				"An imperfect edit you can iterate on is better than more reading.", true
		}

		if wt.consecutiveReads >= 4 && !wt.planCheckpointDone {
			wt.planCheckpointDone = true
			return "PLANNING CHECKPOINT: You've read " + fmt.Sprintf("%d", wt.totalReadIters) +
				" files without editing. Before reading more: " +
				"1) If fixing a bug: have you traced the error to its origin, not just where it surfaces? " +
				"2) Have you read the implementation of every function you plan to call or replace? " +
				"3) If yes, state your fix and call " + strings.Join(availWriteTools, "/") + ". " +
				"If no, do those reads next — then edit.", true
		}

		return "", false
	}

	// Query-only: gentle nudge at 8 consecutive reads
	if !wt.requireEdit && !wt.requireFinalize {
		if wt.consecutiveReads >= 8 && !wt.urgentDone {
			wt.urgentDone = true
			return "You have been reading for " + fmt.Sprintf("%d", wt.consecutiveReads) +
				" consecutive iterations. If you have enough information, provide your analysis. " +
				"If not, focus your remaining searches.", true
		}
	}

	return "", false
}

// extractReadFilePath extracts the file path from tool arguments for
// file_read and code_agent_read tools. Returns "" for other tools or
// if the path cannot be extracted.
func extractReadFilePath(toolName, argsJSON string) string {
	switch toolName {
	case "file_read", "code_agent_read":
	default:
		return ""
	}
	var args struct {
		Path     string `json:"path"`
		FilePath string `json:"file_path"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return ""
	}
	if args.FilePath != "" {
		return args.FilePath
	}
	return args.Path
}

// dedup returns unique tool names in first-seen order.
func dedup(names []string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, n := range names {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}
