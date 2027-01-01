package openai

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relay/channel/openrouter"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/tokenkit"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// OpenAIResponseHasOutput reports whether a non-stream OpenAI chat response
// carries usable output in any choice: text content, reasoning, a tool call, or
// a legacy text completion. Mirrors chatChoiceHasOutput in the channel autotest
// so the live path and the scheduled test agree on "empty".
func OpenAIResponseHasOutput(resp *dto.OpenAITextResponse) bool {
	for i := range resp.Choices {
		msg := &resp.Choices[i].Message
		if meaningfulRunes(msg.StringContent()) > 0 {
			return true
		}
		if len(msg.ParseToolCalls()) > 0 {
			return true
		}
		// Reasoning-only counts as output only when the turn actually completed
		// (a thinking model whose reasoning IS the answer, e.g. Qwen). A
		// finish_reason=length with empty content means the model ran out of
		// budget mid-reasoning and never produced an answer (GLM with thinking
		// left on) - blank to the user, so treat it as empty and auto-disable.
		if meaningfulRunes(msg.GetReasoningContent()) > 0 &&
			resp.Choices[i].FinishReason != constant.FinishReasonLength {
			return true
		}
	}
	return false
}

// streamHadOutput is the streaming twin of OpenAIResponseHasOutput: reasoning
// counts as the answer only when the turn actually completed (Qwen-style models
// whose reasoning IS the reply). A stream that ends mid-reasoning - on a length
// ceiling, or with no finish_reason at all because the upstream just stopped -
// rendered blank to the reader, so it is an empty response no matter how many
// reasoning tokens it burned.
func streamHadOutput(stats *StreamOutputStats, toolCount int) bool {
	if toolCount > 0 {
		return true
	}
	if stats == nil {
		return false
	}
	if meaningfulRunes(stats.Content.String()) > 0 {
		return true
	}
	return stats.ReasoningChars > 0 && stats.FinishReason == constant.FinishReasonStop
}

// readerLeftMidReasoning reports a client that hung up after reasoning reached it.
// The missing answer is its own doing: refunding that as an empty reply sold the
// reasoning of every model for free.
func readerLeftMidReasoning(info *relaycommon.RelayInfo, stats *StreamOutputStats, streamed bool) bool {
	if !streamed || stats.ReasoningChars == 0 || info.StreamStatus == nil {
		return false
	}
	return info.StreamStatus.EndReason == relaycommon.StreamEndReasonClientGone ||
		info.StreamStatus.EndReason == relaycommon.StreamEndReasonPingFail
}

// clientCappedOutput reports whether the caller set its own output ceiling. A
// reasoning-only reply cut by that ceiling is what they asked for: refunding it as
// empty let a small max_tokens buy a model's reasoning for free.
func clientCappedOutput(info *relaycommon.RelayInfo) bool {
	r, ok := info.Request.(*dto.GeneralOpenAIRequest)
	if !ok {
		return false
	}
	return (r.MaxTokens != nil && *r.MaxTokens > 0) || (r.MaxCompletionTokens != nil && *r.MaxCompletionTokens > 0)
}

func responseHasReasoning(resp *dto.OpenAITextResponse) bool {
	for i := range resp.Choices {
		if meaningfulRunes(resp.Choices[i].Message.GetReasoningContent()) > 0 {
			return true
		}
	}
	return false
}

// upstreamCostFields carry the provider's own price (OpenRouter usage.cost), which
// callers read as their charge although it is what we pay.
var upstreamCostFields = []string{"usage.cost", "usage.cost_details", "usage.is_byok"}

func stripUpstreamCost(data string) string {
	for _, path := range upstreamCostFields {
		if !gjson.Get(data, path).Exists() {
			continue
		}
		if stripped, err := ojson.Delete(data, path); err == nil {
			data = stripped
		}
	}
	return data
}

// flattenTypedContent turns content sent as typed parts into plain strings. Mistral
// puts its thinking inside content as
// [{"type":"thinking","thinking":[{"type":"text","text":...}]}], and our DTOs and most
// chat clients treat content as a string ("n.map is not a function"), so text parts
// become content and thinking parts become reasoning_content. field is "delta" for a
// stream chunk and "message" for a full reply.
func flattenTypedContent(data string, field string) string {
	for i, choice := range gjson.Get(data, "choices").Array() {
		content := choice.Get(field + ".content")
		if !content.IsArray() {
			continue
		}
		var text, thinking strings.Builder
		for _, part := range content.Array() {
			switch part.Get("type").String() {
			case "text":
				text.WriteString(part.Get("text").String())
			case "thinking":
				inner := part.Get("thinking")
				if !inner.IsArray() {
					thinking.WriteString(inner.String())
					continue
				}
				for _, piece := range inner.Array() {
					thinking.WriteString(piece.Get("text").String())
				}
			}
		}
		target := fmt.Sprintf("choices.%d.%s", i, field)
		if flattened, err := ojson.Set(data, target+".content", text.String()); err == nil {
			data = flattened
		}
		if thinking.Len() > 0 {
			reasoning := choice.Get(field+".reasoning_content").String() + thinking.String()
			if withReasoning, err := ojson.Set(data, target+".reasoning_content", reasoning); err == nil {
				data = withReasoning
			}
		}
	}
	return data
}

// normalizeStreamChoices makes an upstream's OpenAI stream chunk read the way
// clients expect. It strips per-choice fields some upstreams add (an empty legacy
// function_call on the last chunk of a text reply, a Mistral-hosted seller's
// response_error report and stray delta.index).
func normalizeStreamChoices(data string) string {
	for i, choice := range gjson.Get(data, "choices").Array() {
		var paths []string
		call := choice.Get("delta.function_call")
		if call.Exists() && call.Get("name").String() == "" && call.Get("arguments").String() == "" {
			paths = append(paths, fmt.Sprintf("choices.%d.delta.function_call", i))
		}
		if choice.Get("response_error").Exists() {
			paths = append(paths, fmt.Sprintf("choices.%d.response_error", i))
		}
		if choice.Get("delta.index").Exists() {
			paths = append(paths, fmt.Sprintf("choices.%d.delta.index", i))
		}
		for _, path := range paths {
			if stripped, err := ojson.Delete(data, path); err == nil {
				data = stripped
			}
		}
	}
	return data
}

func sendStreamData(c *gin.Context, info *relaycommon.RelayInfo, data string, forceFormat bool, thinkToContent bool) error {
	if data == "" {
		return nil
	}

	// PROD-ONLY (fork): some upstreams (one relay's gemini-2.5-pro adaptor) always emit a
	// trailing usage-only chunk with `"choices":[]`, even when the client did NOT send
	// stream_options.include_usage. Fragile clients do chunk.choices[0].delta and crash
	// ("Cannot read properties of undefined (reading 'delta')"). Drop the choices-empty
	// usage chunk unless the client EXPLICITLY asked for usage (default is true but that
	// is new-api's own default, not the client's intent).
	if !info.ClientRequestedStreamUsage && gjson.Get(data, "choices").IsArray() &&
		len(gjson.Get(data, "choices").Array()) == 0 {
		return nil
	}

	if !forceFormat && !thinkToContent {
		return helper.StringData(c, normalizeStreamChoices(stripUpstreamCost(data)))
	}

	var lastStreamResponse dto.ChatCompletionsStreamResponse
	if err := common.UnmarshalJsonStr(data, &lastStreamResponse); err != nil {
		return err
	}

	if !thinkToContent {
		return helper.ObjectData(c, lastStreamResponse)
	}

	hasThinkingContent := false
	hasContent := false
	var thinkingContent strings.Builder
	for _, choice := range lastStreamResponse.Choices {
		if len(choice.Delta.GetReasoningContent()) > 0 {
			hasThinkingContent = true
			thinkingContent.WriteString(choice.Delta.GetReasoningContent())
		}
		if len(choice.Delta.GetContentString()) > 0 {
			hasContent = true
		}
	}

	// Handle think to content conversion
	if info.ThinkingContentInfo.IsFirstThinkingContent {
		if hasThinkingContent {
			response := lastStreamResponse.Copy()
			for i := range response.Choices {
				// send `think` tag with thinking content
				response.Choices[i].Delta.SetContentString("<think>\n" + thinkingContent.String())
				response.Choices[i].Delta.ReasoningContent = nil
				response.Choices[i].Delta.Reasoning = nil
			}
			info.ThinkingContentInfo.IsFirstThinkingContent = false
			info.ThinkingContentInfo.HasSentThinkingContent = true
			return helper.ObjectData(c, response)
		}
	}

	if lastStreamResponse.Choices == nil || len(lastStreamResponse.Choices) == 0 {
		return helper.ObjectData(c, lastStreamResponse)
	}

	// Process each choice
	for i, choice := range lastStreamResponse.Choices {
		// Handle transition from thinking to content
		// only send `</think>` tag when previous thinking content has been sent
		if hasContent && !info.ThinkingContentInfo.SendLastThinkingContent && info.ThinkingContentInfo.HasSentThinkingContent {
			response := lastStreamResponse.Copy()
			for j := range response.Choices {
				response.Choices[j].Delta.SetContentString("\n</think>\n")
				response.Choices[j].Delta.ReasoningContent = nil
				response.Choices[j].Delta.Reasoning = nil
			}
			info.ThinkingContentInfo.SendLastThinkingContent = true
			helper.ObjectData(c, response)
		}

		// Convert reasoning content to regular content if any
		if len(choice.Delta.GetReasoningContent()) > 0 {
			lastStreamResponse.Choices[i].Delta.SetContentString(choice.Delta.GetReasoningContent())
			lastStreamResponse.Choices[i].Delta.ReasoningContent = nil
			lastStreamResponse.Choices[i].Delta.Reasoning = nil
		} else if !hasThinkingContent && !hasContent {
			// flush thinking content
			lastStreamResponse.Choices[i].Delta.ReasoningContent = nil
			lastStreamResponse.Choices[i].Delta.Reasoning = nil
		}
	}

	return helper.ObjectData(c, lastStreamResponse)
}

// SendPendingThinkClose closes a `<think>` block left open when the stream died
// during reasoning (budget exhausted before any answer text). The closing tag is
// normally emitted on the reasoning-to-content transition, so a reasoning-only
// stream never sends it, and tag-stripping clients (JanitorAI, SillyTavern)
// cannot strip an unterminated block: the raw chain of thought renders as the
// bot's reply.
func SendPendingThinkClose(c *gin.Context, info *relaycommon.RelayInfo, responseId string, createAt int64) {
	if !info.ChannelSetting.ThinkingToContent ||
		!info.ThinkingContentInfo.HasSentThinkingContent ||
		info.ThinkingContentInfo.SendLastThinkingContent {
		return
	}
	response := dto.ChatCompletionsStreamResponse{
		Id:      responseId,
		Object:  "chat.completion.chunk",
		Created: createAt,
		Model:   info.UpstreamModelName,
		Choices: []dto.ChatCompletionsStreamResponseChoice{{}},
	}
	response.Choices[0].Delta.SetContentString("\n</think>\n")
	info.ThinkingContentInfo.SendLastThinkingContent = true
	_ = helper.ObjectData(c, &response)
}

// closeThinkForNextAttempt ends a thinking-to-content `<think>` block before a
// failover, so the next lane, with or without that setting, opens its own.
func closeThinkForNextAttempt(c *gin.Context, info *relaycommon.RelayInfo, lastStreamData string) {
	SendPendingThinkClose(c, info, gjson.Get(lastStreamData, "id").String(), gjson.Get(lastStreamData, "created").Int())
	info.ThinkingContentInfo = relaycommon.ThinkingContentInfo{IsFirstThinkingContent: true}
}

func OaiStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		logger.LogError(c, common.LogText("invalid response or response body"))
		return nil, types.NewOpenAIError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}

	defer service.CloseResponseBodyGracefully(resp)

	model := info.UpstreamModelName
	var responseId string
	var createAt int64 = 0
	var systemFingerprint string
	var containStreamUsage bool
	var responseTextBuilder strings.Builder
	var outputStats StreamOutputStats
	var toolCount int
	var usage = &dto.Usage{}
	var lastStreamData string
	var secondLastStreamData string // 保留倒数第二个stream data；部分兼容网关把完整usage放在倒数第二个事件
	seenStreamToolCalls := make(map[string]struct{})
	var streamFunctionCallNames []string

	// Hold the leading role/empty opener chunks until the first real content (or
	// tool-call, or reasoning - responseTextBuilder counts all three) arrives, so a
	// stream that produces nothing usable never commits a 200 to the client and can
	// still fail over to a sibling channel. Once real content appears, the buffered
	// openers are flushed in order and streaming proceeds normally. Guarded by the
	// operator flag; disabled -> original passthrough behavior.
	bufferEmptyOpener := info.RelayFormat == types.RelayFormatOpenAI &&
		operation_setting.GetMonitorSetting().DisableOnEmptyResponse
	streamingStarted := !bufferEmptyOpener
	var pendingFlush []string
	var streamErrChunk string // PROD-ONLY (fork): raw mid-stream error chunk; "" = none
	var timeoutGuardCut bool
	// A failed attempt that showed the reader only reasoning can hand the stream to
	// the next lane, which keeps writing chunks into it. Other formats carry
	// per-message protocol state, so there any sent byte pins the attempt.
	answerSent := info.RelayFormat != types.RelayFormatOpenAI || info.RelayMode != relayconstant.RelayModeChatCompletions
	sendChunk := func(sr *helper.StreamResult, data string) {
		if err := HandleStreamFormat(c, info, data, info.ChannelSetting.ForceFormat, info.ChannelSetting.ThinkingToContent); err != nil {
			common.SysLog("error handling stream format: " + err.Error())
			sr.Error(err)
		}
	}

	if streamErr := helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
		if lastStreamData != "" {
			// Whitespace-only content must not count: a Vertex safety block streams a
			// lone "\n" and would otherwise commit the response before it is judged empty.
			if !streamingStarted && (toolCount > 0 || outputStats.ReasoningChars > 0 ||
				meaningfulRunes(outputStats.Content.String()) > 0) {
				// First real content has landed: release the held openers, then stream live.
				streamingStarted = true
				for _, d := range pendingFlush {
					sendChunk(sr, d)
				}
				pendingFlush = pendingFlush[:0]
			}
			if streamingStarted {
				sendChunk(sr, lastStreamData)
				if !answerSent && (toolCount > 0 || meaningfulRunes(outputStats.Content.String()) > 0) {
					answerSent = true
				}
			} else {
				pendingFlush = append(pendingFlush, lastStreamData)
			}
		}
		if len(data) > 0 {
			// PROD-ONLY (fork): an upstream that rejects mid-stream (Aliyun content
			// moderation "data_inspection_failed", a provider 5xx after first byte)
			// sends a top-level {"error":{...}} SSE chunk. The success DTO has no
			// error field, so processTokenData would parse it to an empty struct and
			// the chunk would forward verbatim - leaking the raw upstream body/URL to
			// the client and never logging a type=5 row. Intercept it here, before it
			// becomes lastStreamData or is forwarded; the post-stream block returns it
			// as a real NewAPIError (masked + logged + failover).
			if gjson.Get(data, "error").Exists() {
				streamErrChunk = data
				sr.Stop(errors.New("upstream stream error chunk"))
				return
			}
			if isUpstreamTimeoutGuard(data) {
				timeoutGuardCut = true
				sr.Stop(errors.New("upstream timeout guard"))
				return
			}

			data = flattenTypedContent(data, "delta")

			// 保留倒数第二个stream data；部分兼容网关把完整usage放在倒数第二个事件
			if lastStreamData != "" {
				secondLastStreamData = lastStreamData
			}

			lastStreamData = data
			observeStreamChoices(info, data, seenStreamToolCalls, &streamFunctionCallNames)
			if err := processTokenData(info, data, &responseTextBuilder, &toolCount, &outputStats); err != nil {
				logger.LogError(c, "error processing stream token data: "+err.Error())
				sr.Error(err)
			}
		}
	}, helper.WithFirstResponsePredicate(hasOpenAIStreamOutput)); streamErr != nil {
		return nil, streamErr
	}

	// PROD-ONLY (fork): a mid-stream error chunk was intercepted. Return it as a
	// real error BEFORE the empty-response classification and before any forward of
	// lastStreamData, so it flows through processChannelError (masking + type=5 log
	// + failover). usage is still the zero &dto.Usage{} - nothing billable.
	if streamErrChunk != "" || timeoutGuardCut {
		if !answerSent {
			closeThinkForNextAttempt(c, info, lastStreamData)
		}
		if streamErrChunk != "" {
			return usage, buildStreamErrorAPIError(streamErrChunk, answerSent)
		}
		return usage, upstreamTimeoutGuardError(answerSent)
	}

	info.StreamStatus.RequireTerminal()

	// A stream that finished with no usable output (empty content, no tool calls):
	// either the upstream sent nothing usable at all (a silent free-tier reseller
	// under load), or only reasoning that never reached an answer (GLM with thinking
	// left on burning its budget on reasoning_content). Neither showed the reader an
	// answer, so both fail over before the final chunk or [DONE] is written.
	//
	// Judged on outputStats, NOT responseTextBuilder: the builder also holds
	// reasoning because it feeds billing, so testing it for emptiness only ever
	// caught the first shape and was blind to every reasoning-only stream.
	// A content_filter finish with nothing behind it is still a blank reply for the
	// reader (Vertex safety blocks look exactly like this), so it fails over like
	// any other empty; it just must not count toward disabling the lane.
	// 429, not 5xx: chat frontends replace any 5xx body with their own generic text,
	// so the reason never reaches the reader. 429 is rendered verbatim by those
	// clients and by Cloudflare, and it points at the correct action (retry).
	// A legacy completion answers in choices[].text, which this check does not read.
	if info.RelayFormat == types.RelayFormatOpenAI && info.RelayMode != relayconstant.RelayModeCompletions &&
		operation_setting.GetMonitorSetting().DisableOnEmptyResponse &&
		!streamHadOutput(&outputStats, toolCount) &&
		!readerLeftMidReasoning(info, &outputStats, streamingStarted) &&
		!(clientCappedOutput(info) && outputStats.ReasoningChars > 0) {
		contentFiltered := streamFinishedOnContentFilter(lastStreamData)
		closeThinkForNextAttempt(c, info, lastStreamData)
		return usage, types.NewOpenAIError(
			errors.New(emptyResponseMessage(contentFiltered)),
			types.ErrorCodeChannelEmptyResponse, http.StatusTooManyRequests,
			emptyResponseOptions(info, contentFiltered)...)
	}

	// 处理最后的响应
	shouldSendLastResp := true
	if err := handleLastResponse(lastStreamData, &responseId, &createAt, &systemFingerprint, &model, &usage,
		&containStreamUsage, info, &shouldSendLastResp); err != nil {
		logger.LogError(c, common.LogText("error handling last response: %s, lastStreamData: [%s]", err.Error(), lastStreamData))
	}

	// 部分兼容网关把完整的累计usage附在倒数第二个事件上，随后发送一个空的最后事件。
	// 仅当最后一个事件没有有效usage时，回退到倒数第二个事件的完整快照。
	usageFrame := lastStreamData
	if !containStreamUsage && secondLastStreamData != "" {
		var streamResp struct {
			Usage *dto.Usage `json:"usage"`
		}
		err := common.Unmarshal([]byte(secondLastStreamData), &streamResp)
		if err == nil && streamResp.Usage != nil &&
			streamResp.Usage.PromptTokens > 0 &&
			(streamResp.Usage.CompletionTokens > 0 || streamResp.Usage.TotalTokens > 0) {
			usage = dto.MergeUsageNonZero(usage, streamResp.Usage)
			containStreamUsage = true
			usageFrame = secondLastStreamData

			if common.DebugEnabled {
				logger.LogDebug(c, "usage extracted from second last SSE: PromptTokens=%d, CompletionTokens=%d, TotalTokens=%d, InputTokens=%d, OutputTokens=%d",
					usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens,
					usage.InputTokens, usage.OutputTokens)
			}
		}
	}

	if info.RelayFormat == types.RelayFormatOpenAI {
		if shouldSendLastResp {
			_ = sendStreamData(c, info, lastStreamData, info.ChannelSetting.ForceFormat, info.ChannelSetting.ThinkingToContent)
		}
		SendPendingThinkClose(c, info, responseId, createAt)
	}

	if !containStreamUsage {
		usage = service.ResponseText2Usage(c, responseTextBuilder.String(), info.UpstreamModelName, info.GetEstimatePromptTokens())
		usage.CompletionTokens += toolCount * 7
	} else {
		info.StreamedOutputBytes = responseTextBuilder.Len()
	}

	applyUsagePostProcessing(info, usage, common.StringToByteSlice(usageFrame))

	for _, name := range streamFunctionCallNames {
		info.CountBillableToolCall(dto.BuildInCallFunctionCall, name)
	}

	var cannedErr *types.NewAPIError
	if toolCount == 0 {
		cannedErr = service.CannedReplyError(info, outputStats.Content.String(), outputStats.ReasoningChars > 0, true)
	}
	// An OpenAI stream must stay open for the controller to append the error
	// event; after [DONE] the client keeps the canned text as an ordinary reply.
	if cannedErr != nil && info.RelayFormat == types.RelayFormatOpenAI {
		return usage, cannedErr
	}

	HandleFinalResponse(c, info, lastStreamData, responseId, createAt, model, systemFingerprint, usage, containStreamUsage)

	if cannedErr != nil {
		return usage, cannedErr
	}
	return usage, nil
}

// emptyResponseOptions: a content-filter empty is the content being refused, not
// the lane being dead, so it never feeds the empty-response disable counter.
// EmptyResponseOptions is the shared rule for every adapter: a content block
// never counts against the lane, any other empty reply feeds its counter.
func EmptyResponseOptions(info *relaycommon.RelayInfo, contentFiltered bool) []types.NewAPIErrorOptions {
	return emptyResponseOptions(info, contentFiltered)
}

func EmptyResponseMessage(contentFiltered bool) string {
	return emptyResponseMessage(contentFiltered)
}

func emptyResponseOptions(info *relaycommon.RelayInfo, contentFiltered bool) []types.NewAPIErrorOptions {
	if contentFiltered {
		return []types.NewAPIErrorOptions{types.ErrOptionWithSkipDisable()}
	}
	return emptyResponseDisableOption(info)
}

func emptyResponseMessage(contentFiltered bool) string {
	if contentFiltered {
		return "the upstream provider blocked this content and returned nothing. The request has already been failed over to any other provider serving this model"
	}
	return "the upstream provider returned an empty reply. The request has already been failed over to any other provider serving this model. Retry once. If it keeps happening, a content filter is probably blocking this chat, so edit the last messages or try another model"
}

// emptyResponseDisableOption returns ErrOptionWithSkipDisable while the channel is
// below the empty-response disable threshold: a lone transient empty fails over
// without banning the channel, but a dead channel still disables once it
// accumulates enough empties (counted in Redis across replicas - required because
// the autotest cron only probes DISABLED channels, so live disable is the only way
// a dead-but-enabled channel leaves rotation).
func emptyResponseDisableOption(info *relaycommon.RelayInfo) []types.NewAPIErrorOptions {
	if service.RecordEmptyResponseFailure(info.ChannelId) {
		return nil
	}
	return []types.NewAPIErrorOptions{types.ErrOptionWithSkipDisable()}
}

// buildStreamErrorAPIError turns an intercepted mid-stream {"error":{...}} chunk
// into a NewAPIError. PROD-ONLY (fork). The message is left RAW: masking happens
// downstream in processChannelError -> MaskSensitiveErrorWithStatusCode. A
// moderation reject (inappropriate content / data_inspection_failed) is mapped to
// 400 so IsUpstreamModerationError matches - failover to a sibling, do NOT disable
// the channel. WithOpenAIError marks ErrorTypeOpenAIError (required for those
// classifiers). Once answer text or a tool call reached the client, skip retry to
// avoid a double-send; the type=5 log still runs.
func buildStreamErrorAPIError(errChunk string, answerSent bool) *types.NewAPIError {
	e := gjson.Get(errChunk, "error")
	msg := e.Get("message").String()
	if msg == "" {
		msg = "upstream returned an error mid-stream"
	}
	status := http.StatusBadGateway
	if n := e.Get("code"); n.Type == gjson.Number && n.Int() >= 100 && n.Int() <= 599 {
		status = int(n.Int())
	} else {
		lower := strings.ToLower(msg + " " + e.Get("code").String() + " " + e.Get("type").String())
		if strings.Contains(lower, "inappropriate") || strings.Contains(lower, "data_inspection") ||
			strings.Contains(lower, "datainspectionfailed") {
			status = http.StatusBadRequest
		}
	}
	oaiErr := types.OpenAIError{
		Message: msg,
		Type:    e.Get("type").String(),
		Code:    e.Get("code").Value(),
	}
	var opts []types.NewAPIErrorOptions
	if answerSent {
		// Content already reached the client, so the answer is truncated and no
		// sibling lane can rescue it. Flag it so the guard can weigh a truncation
		// far more heavily than a fault that failed over invisibly.
		opts = append(opts, types.ErrOptionWithSkipRetry(), types.ErrOptionWithStreamTruncated())
	}
	return types.WithOpenAIError(oaiErr, status, opts...)
}

// A reseller that cuts long replies at its own deadline ends the stream with a
// synthetic chunk of this id: finish_reason "stop" and a flat 1000/1000 usage
// stub. Read as a real ending, a half answer passed as complete and billed the
// stub (one merchant at ~297s, 2026-09-28).
const upstreamTimeoutGuardChunkID = "chatcmpl-timeout-guard"

func isUpstreamTimeoutGuard(data string) bool {
	return gjson.Get(data, "id").String() == upstreamTimeoutGuardChunkID
}

func upstreamTimeoutGuardError(answerSent bool) *types.NewAPIError {
	err := errors.New("the provider cut this reply off at its own time limit before it finished, so it was not charged. Send it again")
	if !answerSent {
		return types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusGatewayTimeout)
	}
	return types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusGatewayTimeout,
		types.ErrOptionWithSkipRetry(), types.ErrOptionWithStreamTruncated())
}

// streamFinishedOnContentFilter reports whether the final stream chunk carried a
// content_filter finish reason, i.e. a legitimate upstream refusal rather than a
// dead/empty channel.
func streamFinishedOnContentFilter(lastStreamData string) bool {
	if lastStreamData == "" {
		return false
	}
	payload := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lastStreamData), "data:"))
	if payload == "" || payload == "[DONE]" || payload[0] != '{' {
		return false
	}
	for _, choice := range gjson.Get(payload, "choices").Array() {
		if choice.Get("finish_reason").String() == constant.FinishReasonContentFilter {
			return true
		}
	}
	return false
}

// observeStreamChoices collects billable function call names and records the
// finish reason facts used by health sampling from one parsed chunk.
func observeStreamChoices(info *relaycommon.RelayInfo, data string, seen map[string]struct{}, names *[]string) {
	var streamResponse dto.ChatCompletionsStreamResponse
	if err := common.UnmarshalJsonStr(data, &streamResponse); err != nil {
		return
	}
	for _, choice := range streamResponse.Choices {
		if choice.FinishReason != nil && *choice.FinishReason != "" {
			info.ObserveFinishReason(*choice.FinishReason)
			if *choice.FinishReason == constant.FinishReasonContentFilter {
				info.PerformanceBusinessRejection = true
			}
			info.StreamStatus.MarkCompleted()
		}
		for i, tc := range choice.Delta.ToolCalls {
			name := strings.TrimSpace(tc.Function.Name)
			if name == "" {
				continue
			}
			toolIdx := i
			if tc.Index != nil {
				toolIdx = *tc.Index
			}
			fallbackKey := fmt.Sprintf("index\x00%d\x00%d\x00%s", choice.Index, toolIdx, name)
			activeKey := fmt.Sprintf("active\x00%d\x00%d\x00%s", choice.Index, toolIdx, name)
			callID := strings.TrimSpace(tc.ID)
			if callID != "" {
				idKey := fmt.Sprintf("id\x00%d\x00%s", choice.Index, callID)
				if _, ok := seen[idKey]; ok {
					continue
				}
				seen[idKey] = struct{}{}
				seen[activeKey] = struct{}{}
				if _, delayedID := seen[fallbackKey]; delayedID {
					delete(seen, fallbackKey)
					continue
				}
			} else {
				if _, ok := seen[fallbackKey]; ok {
					continue
				}
				if _, ok := seen[activeKey]; ok {
					continue
				}
				seen[fallbackKey] = struct{}{}
				seen[activeKey] = struct{}{}
			}
			*names = append(*names, name)
		}
	}
}

func OpenaiHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	var simpleResponse dto.OpenAITextResponse
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}
	logger.LogDebug(c, "upstream response body: %s", common.ElideBase64(string(responseBody)))
	// Unmarshal to simpleResponse
	if info.ChannelType == constant.ChannelTypeOpenRouter && info.ChannelOtherSettings.IsOpenRouterEnterprise() {
		// 尝试解析为 openrouter enterprise
		var enterpriseResponse openrouter.OpenRouterEnterpriseResponse
		err = common.Unmarshal(responseBody, &enterpriseResponse)
		if err != nil {
			return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
		}
		if enterpriseResponse.Success {
			responseBody = enterpriseResponse.Data
		} else {
			logger.LogError(c, common.LogText("openrouter enterprise response success=false, data: %s", enterpriseResponse.Data))
			return nil, types.NewOpenAIError(fmt.Errorf("openrouter response success=false"), types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
		}
	}

	responseBody = []byte(flattenTypedContent(string(responseBody), "message"))

	err = common.Unmarshal(responseBody, &simpleResponse)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}

	if oaiError := simpleResponse.GetOpenAIError(); oaiError != nil && oaiError.Type != "" {
		return nil, types.WithOpenAIError(*oaiError, resp.StatusCode)
	}

	info.ObserveResponseModel(simpleResponse.Model)

	contentFiltered := false
	for _, choice := range simpleResponse.Choices {
		info.ObserveFinishReason(choice.FinishReason)
	}
	for _, choice := range simpleResponse.Choices {
		if choice.FinishReason == constant.FinishReasonContentFilter {
			info.PerformanceBusinessRejection = true
			common.SetContextKey(c, constant.ContextKeyAdminRejectReason, "openai_finish_reason=content_filter")
			contentFiltered = true
			break
		}
	}

	info.BufferedOutputBytes = 0
	for _, choice := range simpleResponse.Choices {
		info.BufferedOutputBytes += len(choice.Message.StringContent()) + len(choice.Message.GetReasoningContent())
		for _, tc := range choice.Message.ParseToolCalls() {
			info.CountBillableToolCall(dto.BuildInCallFunctionCall, tc.Function.Name)
		}
	}
	info.ApplyVendorToolUsage(responseBody)

	// A 200 with no usable output (empty choices / blank content, no tool call)
	// means the channel is effectively dead (e.g. an upstream quota wall that still
	// returns 200). Classify it as a channel-empty-response fault so the request fails
	// over to a sibling. The full body is buffered here (nothing committed to the
	// client yet), so failover is always clean.
	// Guarded: only OpenAI-format chat, only when the operator flag is on. A
	// content-filter refusal WITH text is a real reply and passes; one with no
	// text is blank to the reader and fails over, without counting against the lane.
	if info.RelayFormat == types.RelayFormatOpenAI && info.RelayMode != relayconstant.RelayModeCompletions &&
		operation_setting.GetMonitorSetting().DisableOnEmptyResponse &&
		!OpenAIResponseHasOutput(&simpleResponse) &&
		!(clientCappedOutput(info) && responseHasReasoning(&simpleResponse)) {
		return nil, types.NewOpenAIError(
			errors.New(emptyResponseMessage(contentFiltered)),
			types.ErrorCodeChannelEmptyResponse, http.StatusTooManyRequests,
			emptyResponseOptions(info, contentFiltered)...)
	}
	if len(simpleResponse.Choices) > 0 && len(simpleResponse.Choices[0].Message.ParseToolCalls()) == 0 {
		if cannedErr := service.CannedReplyError(info, simpleResponse.Choices[0].Message.StringContent(), responseHasReasoning(&simpleResponse), false); cannedErr != nil {
			return nil, cannedErr
		}
	}

	forceFormat := false
	if info.ChannelSetting.ForceFormat {
		forceFormat = true
	}

	usageModified := false
	// Each side is repaired independently: an upstream can report a real prompt
	// count alongside a stub completion count (some report every completion as
	// 0 while all the output rides in reasoning), and nesting the completion
	// repair under the prompt check billed those responses as free.
	promptStubbed := service.IsStubTokenCount(simpleResponse.Usage.PromptTokens)
	completionStubbed := service.IsStubTokenCount(simpleResponse.Usage.CompletionTokens)
	if promptStubbed || completionStubbed {
		promptTokens := simpleResponse.Usage.PromptTokens
		if promptStubbed {
			promptTokens = info.GetEstimatePromptTokens()
		}
		completionTokens := simpleResponse.Usage.CompletionTokens
		if completionStubbed {
			completionTokens = 0
			for _, choice := range simpleResponse.Choices {
				ctkm := tokenkit.Count(info.UpstreamModelName, choice.Message.StringContent()+choice.Message.GetReasoningContent())
				completionTokens += ctkm
			}
			common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
		}
		fallbackUsage := &dto.Usage{
			PromptTokens:     promptTokens,
			CompletionTokens: completionTokens,
			TotalTokens:      promptTokens + completionTokens,
		}
		simpleResponse.Usage = *fallbackUsage
		usageModified = true
	}

	applyUsagePostProcessing(info, &simpleResponse.Usage, responseBody)

	switch info.RelayFormat {
	case types.RelayFormatOpenAI:
		responseBody = []byte(stripUpstreamCost(string(responseBody)))
		if usageModified {
			usageJSON, err := common.Marshal(simpleResponse.Usage)
			if err != nil {
				return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
			}
			responseBody, err = ojson.SetRawBytes(responseBody, "usage", usageJSON)
			if err != nil {
				return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
			}
		}
		if forceFormat {
			responseBody, err = common.Marshal(simpleResponse)
			if err != nil {
				return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
			}
		} else {
			break
		}
	case types.RelayFormatClaude:
		convertResult, err := service.ConvertResponse(c, info, types.RelayFormatClaude, &simpleResponse)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		claudeRespStr, err := common.Marshal(convertResult.Value)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		responseBody = claudeRespStr
	case types.RelayFormatGemini:
		convertResult, err := service.ConvertResponse(c, info, types.RelayFormatGemini, &simpleResponse)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		geminiRespStr, err := common.Marshal(convertResult.Value)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		responseBody = geminiRespStr
	}

	service.IOCopyBytesGracefully(c, resp, responseBody)

	return &simpleResponse.Usage, nil
}
