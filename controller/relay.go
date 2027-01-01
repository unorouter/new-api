package controller

import (
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/notify"
	pluginruntime "github.com/QuantumNous/new-api/pkg/jsplugin"
	perfmetrics "github.com/QuantumNous/new-api/pkg/perf_metrics"
	"github.com/QuantumNous/new-api/relay"
	"github.com/QuantumNous/new-api/relay/channel/task/taskcommon"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relay/requestplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/tokenkit"
	hosttypes "github.com/QuantumNous/new-api/types"

	"github.com/bytedance/gopkg/util/gopool"
	"github.com/samber/lo"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

// relayHandler dispatches a prepared request to the handler for its relay format.
func relayHandler(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	var err *types.NewAPIError
	switch info.RelayMode {
	case relayconstant.RelayModeImagesGenerations, relayconstant.RelayModeImagesEdits:
		// A task-plugin channel has no synchronous adaptor, so ImageHelper would
		// resolve api type -1 and 500. Serve it through the task system instead.
		// The channel type comes from the context because info.ChannelMeta is
		// only populated by InitChannelMeta inside the handler.
		if IsImageTaskChannel(common.GetContextKeyInt(c, constant.ContextKeyChannelType)) {
			err = ServeImageAsTask(c, info)
		} else {
			err = relay.ImageHelper(c, info)
		}
	case relayconstant.RelayModeChatCompletions:
		// The web chat posts these image models as chat completions, which lands in
		// TextHelper and hits the same missing adaptor. Serve them as tasks too and
		// answer with the image as markdown.
		if IsImageTaskChannel(common.GetContextKeyInt(c, constant.ContextKeyChannelType)) {
			err = ServeImageAsTask(c, info)
		} else {
			err = relay.TextHelper(c, info)
		}
	case relayconstant.RelayModeAudioSpeech:
		fallthrough
	case relayconstant.RelayModeAudioTranslation:
		fallthrough
	case relayconstant.RelayModeAudioTranscription:
		err = relay.AudioHelper(c, info)
	case relayconstant.RelayModeDecisions:
		err = relay.DecisionsHelper(c, info)
	case relayconstant.RelayModeRerank:
		err = relay.RerankHelper(c, info)
	case relayconstant.RelayModeEmbeddings:
		err = relay.EmbeddingHelper(c, info)
	case relayconstant.RelayModeResponses, relayconstant.RelayModeResponsesCompact:
		err = relay.ResponsesHelper(c, info)
	case relayconstant.RelayModeAlphaSearch:
		err = relay.AlphaSearchHelper(c, info)
	case relayconstant.RelayModeToolsSearch, relayconstant.RelayModeToolsFetch:
		err = relay.DeepSeekToolsHelper(c, info)
	default:
		err = relay.TextHelper(c, info)
	}
	return err
}

// isModeratableRelayMode reports whether a relay mode generates content that
// Stripe strict-mode moderation should screen: text (chat/completions/responses)
// AND image generation/edits. Stripe prohibits adult/AI content across text and
// imagery, so both are gated. Audio/embeddings carry no such content. (Video task
// submission flows through RelayTask, gated separately there.)
func isModeratableRelayMode(mode int) bool {
	switch mode {
	case relayconstant.RelayModeChatCompletions,
		relayconstant.RelayModeCompletions,
		relayconstant.RelayModeResponses,
		relayconstant.RelayModeResponsesCompact,
		relayconstant.RelayModeImagesGenerations,
		relayconstant.RelayModeImagesEdits,
		relayconstant.RelayModeDecisions:
		return true
	default:
		return false
	}
}

// isMediaRelayMode reports whether a relay mode produces media (image/audio/video)
// rather than text. Catalog-probe scrapers hammer many distinct free MEDIA models
// that mostly fail; the distinct-failing-media abuse signal targets exactly these
// modes and leaves text (chat/completions/responses/embeddings) untouched.
func isMediaRelayMode(mode int) bool {
	switch mode {
	case relayconstant.RelayModeImagesGenerations,
		relayconstant.RelayModeImagesEdits,
		relayconstant.RelayModeAudioSpeech,
		relayconstant.RelayModeAudioTranscription,
		relayconstant.RelayModeAudioTranslation,
		relayconstant.RelayModeVideoSubmit:
		return true
	default:
		return false
	}
}

// moderationGateError maps a moderation result to a client error and, on a
// denial, records a user-visible error log (LogTypeError) so the prompt's
// rejection - including the triggering category and score - shows up in the
// user's usage logs. Returns nil when modErr is nil (allowed).
func moderationGateError(c *gin.Context, relayInfo *relaycommon.RelayInfo, surface string, modErr error) *types.NewAPIError {
	if modErr == nil {
		return nil
	}
	if errors.Is(modErr, service.ErrPromptDenied) {
		reason := service.ModerationDenyReason(modErr)
		if reason == "" {
			reason = "Inappropriate prompt: blocked by content moderation. Reword the prompt and retry."
		}
		other := model.NewLogOther()
		other.SetPublic("error_type", "moderation_rejected")
		other.SetPublic("surface", surface)
		other.SetPublic("request_path", c.Request.URL.Path)
		if denyErr := new(service.ModerationDenyError); errors.As(modErr, &denyErr) {
			other.SetPublic("moderation_category", denyErr.Category)
			other.SetPublic("moderation_score", denyErr.Score)
			other.SetPublic("moderation_threshold", denyErr.Threshold)
		}
		model.RecordErrorLog(c, relayInfo.UserId, c.GetInt("channel_id"),
			c.GetString("original_model"), c.GetString("token_name"), reason,
			c.GetInt("token_id"), 0, false, c.GetString("group"),
			tokenkit.Count(c.GetString("original_model"), relaycommon.ExtractPromptText(c)), other)
		return types.NewErrorWithStatusCode(errors.New(reason), types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
	}
	return types.NewErrorWithStatusCode(modErr, types.ErrorCodeBadResponse, http.StatusServiceUnavailable, types.ErrOptionWithSkipRetry())
}

func geminiRelayHandler(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	var err *types.NewAPIError
	if strings.Contains(c.Request.URL.Path, "embed") {
		err = relay.GeminiEmbeddingHandler(c, info)
	} else {
		err = relay.GeminiHelper(c, info)
	}
	return err
}

// Whether an already-committed response is an OpenAI-format SSE stream, the one
// shape a bare {"error":{...}} chunk is valid in. Claude and Responses streams
// name every event, so an unnamed chunk would be a protocol violation there, and
// a committed NON-stream response has no frame to append to at all.
func isCommittedSSE(c *gin.Context, relayFormat types.RelayFormat) bool {
	if relayFormat != types.RelayFormatOpenAI {
		return false
	}
	// A stream that already sent [DONE] is closed; appending past it is the same
	// corruption the JSON write was skipped to avoid.
	if helper.StreamDoneSent(c) {
		return false
	}
	return strings.HasPrefix(c.Writer.Header().Get("Content-Type"), "text/event-stream")
}

func jsonKeepaliveFormat(f types.RelayFormat) bool {
	switch f {
	case types.RelayFormatOpenAI, types.RelayFormatClaude, types.RelayFormatGemini,
		types.RelayFormatOpenAIResponses, types.RelayFormatOpenAIResponsesCompaction, types.RelayFormatOpenAIImage:
		return true
	}
	return false
}

func Relay(c *gin.Context, relayFormat types.RelayFormat) {

	requestId := c.GetString(common.RequestIdKey)
	//group := common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
	//originalModel := common.GetContextKeyString(c, constant.ContextKeyOriginalModel)

	var (
		newAPIError *types.NewAPIError
		ws          *websocket.Conn
	)

	if relayFormat == types.RelayFormatOpenAIRealtime {
		var err error
		ws, err = upgrader.Upgrade(c.Writer, c.Request, nil)
		if err != nil {
			helper.WssError(c, ws, types.NewError(err, types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry()).ToOpenAIError())
			return
		}
		defer ws.Close()
	}

	var relayInfo *relaycommon.RelayInfo
	var ingressRecord []relaycommon.RequestPluginRecord
	// Registered first so that it runs last: the request plugins' report
	// hooks receive the request once the client has the whole response and
	// the request has settled.
	defer func() {
		requestplugin.Report(c, relayFormat, relayInfo, ingressRecord, newAPIError)
	}()

	defer func() {
		if newAPIError != nil {
			service.RecordRequestPolicyTermination(c, newAPIError)
			logger.LogError(c, common.LogText("relay error: %s", common.LocalLogPreview(newAPIError.Error())))
			recordQuotaRejection(c, newAPIError)
			// Say it in our own words. Upstreams write their errors for their own
			// users: a Chinese content filter answers with the model apologising in
			// Chinese, and the customer cannot tell a filter fired at all. Applied
			// after both log writers above, so the upstream's exact text is still what
			// triage reads.
			upstreamClass := service.ClassifyUpstreamError(newAPIError)
			freeAutoFull := common.GetContextKeyString(c, constant.ContextKeyFreeAutoServed) != "" && freeCapacityFailure(c, newAPIError)
			capacity := false
			if userMessage, ok := service.UpstreamUserMessage(newAPIError); ok {
				newAPIError.SetMessage(userMessage)
				capacity = service.IsCapacityUserMessage(userMessage)
			}
			// An upstream that refuses with an empty body left the client a message
			// that was only our request id.
			if strings.TrimSpace(newAPIError.Error()) == "" {
				if newAPIError.StatusCode == http.StatusTooManyRequests {
					newAPIError.SetMessage("Every provider for this model is busy right now. Nothing is used up on your side. Try again in a moment or switch models.")
				} else {
					newAPIError.SetMessage(fmt.Sprintf("The provider failed with status %d and gave no reason. Nothing is used up on your side. Try again or switch models.", newAPIError.StatusCode))
				}
			}
			requested := common.GetContextKeyString(c, constant.ContextKeyOriginalModel)
			switch {
			case freeAutoFull && (!c.Writer.Written() || helper.OnlyKeepaliveWritten(c)):
				newAPIError.SetMessage(i18n.T(c, i18n.MsgFreeAutoFull))
			case notify.IsFreeModel(requested) && (!c.Writer.Written() || helper.OnlyJSONKeepaliveWritten(c)) &&
				(capacity || newAPIError.Error() == fmt.Sprintf(allProvidersBusyMessage, requested)):
				if suggestion := service.FreeCapacitySuggestion(c, requested); suggestion != "" {
					newAPIError.SetMessage(newAPIError.Error() + " " + suggestion)
				}
			}
			// A 402 from an upstream is that lane's billing problem. Clients render
			// 402 as the customer being out of credits, so it leaves as a 503.
			if newAPIError.StatusCode == http.StatusPaymentRequired && newAPIError.GetErrorType() != types.ErrorTypeNewAPIError {
				newAPIError.StatusCode = http.StatusServiceUnavailable
			}
			// Cloudflare replaces any 502 body from the origin with its own "Bad
			// gateway" page, so the customer saw that instead of the reason; a 503
			// passes through intact.
			if newAPIError.StatusCode == http.StatusBadGateway {
				newAPIError.StatusCode = http.StatusServiceUnavailable
			}
			// A quota that refills on the clock is a rate limit whatever status the
			// upstream picked: a marketplace sends its per minute cap as a 404, which
			// clients render as "model not found".
			if upstreamClass.Window > 0 && newAPIError.StatusCode < http.StatusInternalServerError {
				newAPIError.StatusCode = http.StatusTooManyRequests
			}
			// Response already streamed to the client. A JSON body would corrupt the
			// committed stream, so it stays skipped, but returning nothing ends the
			// SSE with no [DONE] and no error and every client then reports only that
			// the stream stopped ("response ended without a finish reason") while the
			// real cause lives in our logs alone. An error event IS legal mid-SSE, so
			// send the masked one; masked because this path reaches the user, where
			// the uncommitted path below can afford the raw text.
			if c.Writer.Written() {
				if isCommittedSSE(c, relayFormat) {
					newAPIError.SetMessage(common.MessageWithRequestId(newAPIError.MaskSensitiveErrorWithStatusCode(), requestId))
					// Shaped as a chunk, as OpenRouter sends it: clients that read
					// choices on every event (JanitorAI) crashed on a bare error object
					// and showed "[object Object]".
					_ = helper.ObjectData(c, gin.H{
						"id":      "chatcmpl-" + requestId,
						"object":  "chat.completion.chunk",
						"created": time.Now().Unix(),
						"model":   common.GetContextKeyString(c, constant.ContextKeyOriginalModel),
						"choices": []gin.H{{"index": 0, "delta": gin.H{}, "finish_reason": "error"}},
						"error":   newAPIError.ToOpenAIError(),
					})
					helper.Done(c)
				}
				// Keepalive padding already committed a 200; the error still goes out as
				// the JSON body, or the client would parse whitespace as an empty reply.
				if helper.OnlyJSONKeepaliveWritten(c) {
					newAPIError.SetMessage(common.MessageWithRequestId(newAPIError.MaskSensitiveErrorWithStatusCode(), requestId))
					body := gin.H{"error": newAPIError.ToOpenAIError()}
					if relayFormat == types.RelayFormatClaude {
						body = gin.H{"type": "error", "error": newAPIError.ToClaudeError()}
					}
					c.Status(newAPIError.StatusCode)
					if data, err := common.Marshal(body); err == nil {
						_, _ = c.Writer.Write(data)
					}
				}
				return
			}
			newAPIError.SetMessage(common.MessageWithRequestId(newAPIError.Error(), requestId))
			// Nothing was streamed, so this is a plain JSON error; the SSE headers set
			// ahead of the upstream call would otherwise label it text/event-stream and
			// clients that branch on content type show "network error" for it.
			helper.ResetEventStreamHeaders(c)
			upstreamURLs := common.UpstreamAddresses(c)
			switch relayFormat {
			case types.RelayFormatOpenAIRealtime:
				helper.WssError(c, ws, newAPIError.ToOpenAIError(upstreamURLs...))
			case types.RelayFormatClaude:
				c.JSON(newAPIError.StatusCode, gin.H{
					"type":  "error",
					"error": newAPIError.ToClaudeError(upstreamURLs...),
				})
			default:
				c.JSON(newAPIError.StatusCode, gin.H{
					"error": newAPIError.ToOpenAIError(upstreamURLs...),
				})
			}
		}
	}()

	// Ingress takes the request plugin plan and may patch the stored body
	// before it is parsed. A Realtime session runs its instances on its
	// events instead.
	var ingressSteps []relaycommon.RequestPluginStep
	if relayFormat == types.RelayFormatOpenAIRealtime {
		requestplugin.StartRealtime(c)
	} else if ingressSteps, ingressRecord, newAPIError = requestplugin.Ingress(c, relayFormat); newAPIError != nil {
		// The request reached no channel; its error log shows what the
		// plugins did.
		ingress := &relaycommon.RelayInfo{}
		ingress.SetRequestPluginIngress(ingressSteps, ingressRecord)
		service.RecordRelayErrorLog(c, 0, newAPIError, ingress)
		return
	}

	request, err := helper.GetAndValidateRequest(c, relayFormat)
	if err != nil {
		// Map "request body too large" to 413 so clients can handle it correctly
		if common.IsRequestBodyTooLargeError(err) || errors.Is(err, common.ErrRequestBodyTooLarge) {
			newAPIError = types.NewErrorWithStatusCode(err, types.ErrorCodeReadRequestBodyFailed, http.StatusRequestEntityTooLarge, types.ErrOptionWithSkipRetry())
		} else if errors.Is(err, common.ErrLargeBodyBusy) {
			newAPIError = types.NewErrorWithStatusCode(err, types.ErrorCodeReadRequestBodyFailed, http.StatusServiceUnavailable, types.ErrOptionWithSkipRetry())
		} else {
			newAPIError = types.NewError(err, types.ErrorCodeInvalidRequest, types.ErrOptionWithStatusCode(http.StatusBadRequest), types.ErrOptionWithSkipRetry())
		}
		return
	}

	// A decisions model answers POST /v1/decisions only. Clients pick it from
	// /v1/models and send chat, which used to leave as a 500 counted against the lane.
	if relayFormat != types.RelayFormatDecisions && common.GetContextKeyInt(c, constant.ContextKeyChannelType) == constant.ChannelTypeTypeSafe {
		newAPIError = types.NewErrorWithStatusCode(fmt.Errorf("model %s only serves POST /v1/decisions", common.GetContextKeyString(c, constant.ContextKeyOriginalModel)), types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
		return
	}

	helper.ApplyTokenReasoningDefault(c, request)
	helper.ApplyTokenPromptCache(c, request)

	relayInfo, err = relaycommon.GenRelayInfo(c, relayFormat, request, ws)
	if err != nil {
		newAPIError = types.NewError(err, types.ErrorCodeGenRelayInfoFailed)
		return
	}
	relayInfo.SetRequestPluginIngress(ingressSteps, ingressRecord)

	// A client waiting on one JSON reply hears nothing while a slow upstream or a
	// failover chain runs, and the edge cuts it at 125 s.
	if !relayInfo.ClientWantsStream && jsonKeepaliveFormat(relayFormat) {
		defer helper.StartJSONKeepalive(c)()
	}

	defer func() {
		recovered := recover()
		resultErr := newAPIError
		if recovered != nil {
			resultErr = types.NewError(fmt.Errorf("relay panic: %v", recovered), types.ErrorCodeBadResponse)
		}
		if relayFormat != types.RelayFormatOpenAIRealtime {
			perfmetrics.RecordRelayResult(c.Request.Context(), relayInfo, resultErr)
		}
		if recovered != nil {
			panic(recovered)
		}
	}()

	needCountToken := constant.CountToken
	// Stripe strict-mode moderation gates ALL generation (text + image + video) -
	// Stripe prohibits adult/AI content across "literature, pictures and other media",
	// so every generative surface is screened, not just text. Needs CombineText built.
	needStripeModeration := setting.StripeTextModerationEnabled && !service.ModerationExempt(c) && isModeratableRelayMode(relayInfo.RelayMode)
	// Avoid building huge CombineText (strings.Join) when neither token counting nor moderation needs it.
	var meta *types.TokenCountMeta
	if needCountToken || needStripeModeration {
		meta = request.GetTokenCountMeta()
	} else {
		meta = fastTokenCountMetaForPricing(request)
	}

	// Image-generation moderation (merchant-of-record content-safety requirement).
	// Screens the image prompt through OpenAI omni-moderation before dispatch; fails
	// closed when enabled. Image prompt is meta.CombineText.
	if setting.CreemModerationEnabled && !service.ModerationExempt(c) &&
		(relayInfo.RelayMode == relayconstant.RelayModeImagesGenerations ||
			relayInfo.RelayMode == relayconstant.RelayModeImagesEdits) {
		moderationMeta := meta
		if moderationMeta == nil {
			moderationMeta = request.GetTokenCountMeta()
		}
		prompt := ""
		if moderationMeta != nil {
			prompt = moderationMeta.CombineText
		}
		if modErr := service.AssertPromptAllowed(c.Request.Context(), service.ModerationSurfaceImage, prompt); modErr != nil {
			newAPIError = moderationGateError(c, relayInfo, service.ModerationSurfaceImage, modErr)
			return
		}
	}

	// Stripe strict-mode moderation - gates text AND image generation (Stripe MoR
	// holds the merchant liable for AI outputs across text + imagery). Dynamic: only
	// when StripeTextModerationEnabled is on; applies to all traffic, free + paid.
	// meta.CombineText is the prompt. The surface picks the provider chain: image
	// modes use the media chain (OpenAI->Creem), text modes the text chain (OpenAI).
	// (Image is also covered by the image gate above; they never run simultaneously.)
	if needStripeModeration && meta != nil {
		surface := service.ModerationSurfaceText
		if relayInfo.RelayMode == relayconstant.RelayModeImagesGenerations ||
			relayInfo.RelayMode == relayconstant.RelayModeImagesEdits {
			surface = service.ModerationSurfaceImage
		}
		if modErr := service.AssertPromptAllowed(c.Request.Context(), surface, meta.CombineText); modErr != nil {
			newAPIError = moderationGateError(c, relayInfo, surface, modErr)
			return
		}
	}

	tokens, err := service.EstimateRequestToken(c, meta, relayInfo)
	if err != nil {
		newAPIError = types.NewError(err, types.ErrorCodeCountTokenFailed)
		return
	}

	relayInfo.SetEstimatePromptTokens(tokens)
	relayInfo.SetRequestShape(meta, service.RequestBodyBytes(c, relayInfo))

	freeAuto := common.GetContextKeyString(c, constant.ContextKeyFreeAutoServed) != ""
	if freeAuto {
		if _, fitErr := freeAutoModelFits(c, relayInfo, tokens, meta); fitErr != nil {
			next, _, walkErr := advanceFreeAuto(c, relayInfo, tokens, meta)
			switch {
			case walkErr != nil:
				newAPIError = walkErr
				return
			case next == "" && fitErr.GetErrorCode() == "context_length_exceeded":
				newAPIError = fitErr
				return
			case next == "":
				newAPIError = freeAutoFullError(c)
				return
			}
		}
	}

	// A prompt past the model's window fails on every lane, and each lane it visits
	// waits out a first-byte timeout and takes a failure for it. The margin covers
	// estimator error.
	// Generation only: an embedding or rerank batch is many inputs, each under the
	// window, and its total says nothing about any of them.
	generation := relayInfo.RelayMode == relayconstant.RelayModeChatCompletions || relayInfo.RelayMode == relayconstant.RelayModeCompletions ||
		relayInfo.RelayMode == relayconstant.RelayModeResponses || relayInfo.RelayMode == relayconstant.RelayModeDecisions ||
		relayInfo.RelayFormat == types.RelayFormatClaude || relayInfo.RelayFormat == types.RelayFormatGemini
	if windowErr := contextWindowError(relayInfo.OriginModelName, tokens); generation && windowErr != nil {
		newAPIError = windowErr
		return
	}

	priceData, err := helper.ModelPriceHelper(c, relayInfo, tokens, meta)
	if err != nil {
		newAPIError = types.NewError(err, types.ErrorCodeModelPriceError, types.ErrOptionWithStatusCode(http.StatusBadRequest))
		return
	}

	// common.SetContextKey(c, constant.ContextKeyTokenCountMeta, meta)

	// freeAutoModelFits priced this model free, so only a price change in between lands here.
	if freeAuto && !priceData.FreeModel {
		newAPIError = freeAutoFullError(c)
		return
	}

	if priceData.FreeModel {
		// Two independent routes to the same shadow ban: the per-account abuse flag,
		// and an account farm identified by the network the account registered from.
		// The farm verdict is held in memory rather than written to the account, so
		// a stockpile dies one request at a time instead of at a single timestamp.
		// Tracked before the ban check on purpose: a banned account must keep
		// counting toward its host's window, otherwise a farm shrinks to just under
		// the threshold and its last accounts leak forever.
		// A bound login, any spend or a verified email exempts an account from the
		// farm verdict. The block flag binds everyone: binding a login or paying
		// already clears one earned before (model.LiftShadowBan), so a flag still set
		// was earned or set by an admin after the account proved itself.
		freeVerified := service.FreeUserVerified(relayInfo.UserHasIdentity, relayInfo.UserUsedQuota, relayInfo.UserEmail)
		farmBanned := relayInfo.UserId > 0 && !relayInfo.UserSetting.UnlimitedFreeModels && relayInfo.UserQuota <= 0 &&
			service.FreeFarmBanned(c, relayInfo.UserId, freeVerified, relayInfo.UserHasStrongIdentity, relayInfo.UserUsedQuota)
		if relayInfo.UserQuota <= 0 && (relayInfo.UserSetting.BlockFreeWhenNoQuota || farmBanned) && freeAuto {
			newAPIError = freeAutoFullError(c)
			return
		}
		if relayInfo.UserQuota <= 0 && (relayInfo.UserSetting.BlockFreeWhenNoQuota || farmBanned) {
			// Shadow ban: return the same 429 rate-limit response a throttled free
			// user gets, so an abuser cannot tell they are specifically blocked.
			newAPIError = types.NewErrorWithStatusCode(
				errors.New(shadowBanRateLimitMessage(c, relayInfo.UserId, relayInfo.OriginModelName)),
				types.ErrorCodeRateLimitExceeded, http.StatusTooManyRequests,
				types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
			return
		}
		spent := relayInfo.UserUsedQuota > 0 || relayInfo.UserQuota > 0
		// A free-auto model passed the fair share check when it was picked.
		if !freeAuto && relayInfo.UserId > 0 && !relayInfo.UserSetting.UnlimitedFreeModels &&
			!service.FreeFairShareAdmit(relayInfo.UserId, relayInfo.OriginModelName,
				service.FreeFairShareWeightPct(spent, relayInfo.UserHasIdentity, freeVerified)) {
			newAPIError = types.NewErrorWithStatusCode(
				errors.New(shadowBanRateLimitMessage(c, relayInfo.UserId, relayInfo.OriginModelName)),
				types.ErrorCodeRateLimitExceeded, http.StatusTooManyRequests,
				types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
			return
		}
		if relayInfo.UserId > 0 && !relayInfo.UserSetting.UnlimitedFreeModels {
			service.TrackFreeModelUsage(relayInfo.UserId, relayInfo.UserQuota, relayInfo.OriginModelName, freeVerified)
		}
		logger.LogInfo(c, fmt.Sprintf("model %s is free, skipping pre-consume billing", relayInfo.OriginModelName))
	} else {
		newAPIError = service.PreConsumeBilling(c, priceData.QuotaToPreConsume, relayInfo)
		if newAPIError != nil {
			if newAPIError.GetErrorCode() == types.ErrorCodeInsufficientUserQuota && relayInfo.UserUsedQuota <= 0 {
				service.TrackPaidProbe(relayInfo.UserId, relayInfo.OriginModelName)
			}
			return
		}
	}

	defer func() {
		// Only return quota if downstream failed and quota was actually pre-consumed
		if newAPIError != nil {
			newAPIError = service.NormalizeViolationFeeError(newAPIError)
			if relayInfo.Billing != nil && !shouldChargeOnError(newAPIError) {
				relayInfo.Billing.Refund(c)
			}
			service.ChargeViolationFeeIfNeeded(c, relayInfo, newAPIError)
			if priceData.FreeModel && relayInfo.UserId > 0 && !relayInfo.UserSetting.UnlimitedFreeModels &&
				(newAPIError.StatusCode == http.StatusRequestTimeout || newAPIError.StatusCode == http.StatusTooManyRequests || newAPIError.StatusCode >= 500) {
				service.UntrackFreeModelUsage(relayInfo.UserId)
			}
			// Retry-spam signal: a free-model request that failed because the user
			// hammered a disabled/nonexistent model counts toward the hourly
			// free-error budget. A bot retries relentlessly; a human gives up.
			// Transient upstream infra faults (5xx/429/timeout) are OUR capacity
			// failing, not abuse, so they must NOT count: a heavy legit user hitting
			// an overloaded free model would otherwise be auto-blocked for our outage.
			if priceData.FreeModel && relayInfo.UserId > 0 &&
				!relayInfo.UserSetting.UnlimitedFreeModels &&
				!isTransientInfraError(newAPIError) &&
				!isModerationRejection(newAPIError) {
				service.TrackFreeModelError(relayInfo.UserId, relayInfo.UserQuota,
					relayInfo.OriginModelName, isMediaRelayMode(relayInfo.RelayMode),
					service.FreeUserVerified(relayInfo.UserHasIdentity, relayInfo.UserUsedQuota, relayInfo.UserEmail))
			}
		}
		// Unlike the abuse counters above, capacity failures are the point here:
		// they are how a congested lane is recognised, and a retry against one
		// spends the caller's share.
		if priceData.FreeModel && relayInfo.UserId > 0 && !relayInfo.UserSetting.UnlimitedFreeModels && !isModerationRejection(newAPIError) {
			capacityFailure := newAPIError != nil && (newAPIError.StatusCode == http.StatusTooManyRequests ||
				newAPIError.StatusCode == http.StatusRequestTimeout || newAPIError.StatusCode >= 500)
			service.RecordFreeFairShareAttempt(relayInfo.UserId, relayInfo.OriginModelName, capacityFailure)
		}
	}()

	retryParam := &service.RetryParam{
		Ctx:         c,
		TokenGroup:  relayInfo.TokenGroup,
		ModelName:   relayInfo.OriginModelName,
		RequestPath: common.NormalizeRelayPath(c.Request.URL.Path),
		Retry:       common.GetPointer(0),
	}
	relayInfo.RetryIndex = 0
	relayInfo.LastError = nil

	// Channels already tried by this request. A retry that re-picks the channel that
	// just failed wastes the only failover attempt, since the disable it triggered is
	// dispatched asynchronously and has usually not landed in abilities yet.
	triedChannels := make(map[int]bool)
	// Counted here rather than read from retryParam: cross-group auto-retry resets
	// that counter on every group switch, so only a tally the switch cannot reach
	// bounds the whole chain.
	attempts := 0
	retryBudget := common.RetryTimes
	if notify.IsFreeModel(relayInfo.OriginModelName) && common.FreeRetryTimes > retryBudget {
		retryBudget = common.FreeRetryTimes
	}
	// The picked model lost its last lane before routing, so free-auto moves on at once.
	skipAttempts := freeAuto && c.GetString(middleware.FreeAutoNoLaneKey) == relayInfo.OriginModelName
	if skipAttempts {
		c.Set(freeCapacityExhaustedKey, true)
		newAPIError = freeAutoFullError(c)
	}
	for {
		for ; !skipAttempts && retryParam.GetRetry() <= retryBudget; retryParam.IncreaseRetry() {
			if attempts >= common.MaxTotalRelayAttempts {
				logger.LogError(c, fmt.Sprintf("relay attempt ceiling reached (%d attempts across groups), giving up", attempts))
				break
			}
			// Opt-in per-user ceiling on how long the whole chain may spend hunting for
			// a first byte. Checked before starting another attempt rather than
			// interrupting one in flight: an attempt that already has headers is
			// streaming a real answer and must be left alone.
			if chainWait := hosttypes.ClampFirstTokenSeconds(relayInfo.UserSetting.MaxChainFirstTokenSeconds); chainWait > 0 && attempts > 0 {
				elapsed := time.Since(common.GetContextKeyTime(c, constant.ContextKeyRequestStartTime))
				if elapsed >= time.Duration(chainWait)*time.Second {
					logger.LogError(c, fmt.Sprintf("relay chain first-token budget reached (%s of %ds after %d attempts), giving up", elapsed.Truncate(time.Millisecond), chainWait, attempts))
					break
				}
			}
			attempts++
			relayInfo.StreamStatus = nil
			relayInfo.PerformanceBusinessRejection = false
			relayInfo.PerformanceOutputTokens = 0
			relayInfo.PerformanceInputTokens = 0
			relayInfo.PerformanceCacheReadTokens = 0
			relayInfo.RetryIndex = retryParam.GetRetry()
			channel, channelErr := getChannel(c, relayInfo, retryParam, triedChannels)
			if channelErr != nil {
				logger.LogError(c, channelErr.Error())
				if relayInfo.LastError != nil {
					newAPIError = relayInfo.LastError
				} else {
					newAPIError = channelErr
				}
				break
			}

			// getChannel may switch auto-group to a paid group on retry (free channel
			// failed first). If the request was admitted free (no billing session) but
			// now resolves to a paid group, run pre-consume so the wallet/subscription
			// gate applies before hitting upstream. Without this a negative-balance user
			// rides free on the initial ratio-0 group and gets charged post-hoc.
			if relayInfo.Billing == nil {
				repriced, priceErr := helper.ModelPriceHelper(c, relayInfo, tokens, meta)
				if priceErr != nil {
					newAPIError = types.NewError(priceErr, types.ErrorCodeModelPriceError, types.ErrOptionWithStatusCode(http.StatusBadRequest))
					break
				}
				// free-auto must never charge, so a paid group means this model has no free room.
				if !repriced.FreeModel && freeAuto {
					c.Set(freeCapacityExhaustedKey, true)
					newAPIError = types.NewErrorWithStatusCode(fmt.Errorf("no free group has room for model %s", relayInfo.OriginModelName), types.ErrorCodeGetChannelFailed, http.StatusServiceUnavailable, types.ErrOptionWithSkipRetry())
					break
				}
				if !repriced.FreeModel {
					common.SetContextKey(c, constant.ContextKeyFreeFailoverReprice, true)
					newAPIError = service.PreConsumeBilling(c, repriced.QuotaToPreConsume, relayInfo)
					if newAPIError != nil {
						break
					}
				}
			}

			service.AppendUsedChannel(c, channel.Id)
			if billingErr := service.PrepareTieredBillingForSelectedGroup(c, relayInfo); billingErr != nil {
				newAPIError = billingErr
				break
			}
			triedChannels[channel.Id] = true
			bodyStorage, bodyErr := common.GetBodyStorage(c)
			if bodyErr != nil {
				// Ensure consistent 413 for oversized bodies even when error occurs later (e.g., retry path)
				if common.IsRequestBodyTooLargeError(bodyErr) || errors.Is(bodyErr, common.ErrRequestBodyTooLarge) {
					newAPIError = types.NewErrorWithStatusCode(bodyErr, types.ErrorCodeReadRequestBodyFailed, http.StatusRequestEntityTooLarge, types.ErrOptionWithSkipRetry())
				} else if errors.Is(bodyErr, common.ErrLargeBodyBusy) {
					newAPIError = types.NewErrorWithStatusCode(bodyErr, types.ErrorCodeReadRequestBodyFailed, http.StatusServiceUnavailable, types.ErrOptionWithSkipRetry())
				} else {
					newAPIError = types.NewErrorWithStatusCode(bodyErr, types.ErrorCodeReadRequestBodyFailed, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
				}
				break
			}
			c.Request.Body = io.NopCloser(bodyStorage)

			// The request plugins' reply checks read the answer this attempt
			// writes; without a reply instance nothing changes.
			finishReply := requestplugin.Reply(c, relayFormat, relayInfo)
			switch relayFormat {
			case types.RelayFormatOpenAIRealtime:
				newAPIError = relay.WssHelper(c, relayInfo)
			case types.RelayFormatClaude:
				newAPIError = relay.ClaudeHelper(c, relayInfo)
			case types.RelayFormatGemini:
				newAPIError = geminiRelayHandler(c, relayInfo)
			default:
				newAPIError = relayHandler(c, relayInfo)
			}
			finishReply()

			service.ReleaseLane(channel)

			if newAPIError == nil {
				service.MarkRequestPolicySuccess(c, relayInfo.StreamStatus)
				relayInfo.LastError = nil
				// Denominator for every rate-based disable gate, so it must be recorded
				// regardless of which of those gates happens to be enabled.
				// channel.Id, not relayInfo.ChannelId: image task channels succeed
				// without InitChannelMeta, so relayInfo.ChannelMeta can still be nil here.
				service.RecordChannelSuccess(channel.Id)
				if cleared := service.RecordLanePromptServed(channel.Id, relayInfo.GetEstimatePromptTokens()); cleared > 0 {
					logger.LogInfo(c, fmt.Sprintf("channel-guard: lane #%d (%s) served %d tokens, cleared %d long-prompt stall(s)", channel.Id, channel.Name, relayInfo.GetEstimatePromptTokens(), cleared))
				}
				// A long request that finished is the denominator the truncation gate
				// measures against: only requests old enough to meet whatever cuts long
				// streams belong in that window.
				if requestRanAtLeast(c, service.ChannelTruncationMinDuration()) {
					service.RecordChannelLongRequest(channel.Id)
				}
				if observed := relayInfo.ResponseModel; observed.Downgrade() {
					reason := fmt.Sprintf("upstream answered %s with lighter model %s", observed.RequestedModel, observed.ReturnedModel)
					logger.LogWarn(c, fmt.Sprintf("channel-guard: lane #%d (%s) %s", channel.Id, channel.Name, reason))
					service.DisableChannel(*types.NewChannelError(channel.Id, channel.Type, channel.Name, channel.ChannelInfo.IsMultiKey, common.GetContextKeyString(c, constant.ContextKeyChannelKey), channel.GetAutoBan()), reason)
				}
				return
			}

			newAPIError = service.NormalizeViolationFeeError(newAPIError)
			relayInfo.LastError = newAPIError
			// The rest of a shared-filter shard series would refuse the same prompt.
			if types.IsUpstreamModerationError(newAPIError) || service.ClassifyUpstreamError(newAPIError).SeriesWide {
				for _, id := range model.SharedFilterSiblingIDs(channel.Id) {
					triedChannels[id] = true
				}
			}

			willRetry := shouldRetry(c, newAPIError, retryBudget-retryParam.GetRetry())
			decision := service.DecideRelayRetry(c, newAPIError, retryBudget-retryParam.GetRetry())
			if willRetry != (decision.Action == "retry") {
				// The fork classifies the upstream text, so the recorded decision follows
				// shouldRetry rather than contradicting what the chain actually did.
				if willRetry {
					decision = service.PolicyDecision{Action: "retry", Reason: "upstream_class_failover", Source: "system"}
				} else {
					decision = service.PolicyDecision{Action: "stop", Reason: "upstream_class_final", Source: "system"}
				}
			}
			service.RecordPolicyFailure(c, channel.Id, newAPIError, decision)
			processChannelError(c, *types.NewChannelError(channel.Id, channel.Type, channel.Name, channel.ChannelInfo.IsMultiKey, common.GetContextKeyString(c, constant.ContextKeyChannelKey), channel.GetAutoBan()), newAPIError, relayInfo)

			if !willRetry {
				break
			}
		}

		// Success returns from inside the loop, so nil here means the switched model was never tried.
		if newAPIError == nil && freeAuto {
			newAPIError = freeAutoFullError(c)
			break
		}
		skipAttempts = false
		if !freeAutoShouldWalk(c, newAPIError, attempts) {
			break
		}
		from := relayInfo.OriginModelName
		next, repriced, walkErr := advanceFreeAuto(c, relayInfo, tokens, meta)
		if walkErr != nil {
			newAPIError = walkErr
			break
		}
		if next == "" {
			break
		}
		logger.LogInfo(c, fmt.Sprintf("free-auto: %s had no capacity, serving with %s", from, next))
		if relayInfo.UserId > 0 && !relayInfo.UserSetting.UnlimitedFreeModels {
			service.RecordFreeFairShareAttempt(relayInfo.UserId, from, true)
		}
		c.Set(freeCapacityExhaustedKey, false)
		priceData = repriced
		retryParam.ModelName = next
		retryParam.TokenGroup = relayInfo.TokenGroup
		retryParam.SetRetry(0)
		clear(triedChannels)
		newAPIError = nil
	}

	useChannel := c.GetStringSlice("use_channel")
	if len(useChannel) > 1 {
		retryLogStr := common.LogText("retry: %s", strings.Trim(strings.Join(strings.Fields(fmt.Sprint(useChannel)), "->"), "[]"))
		logger.LogInfo(c, retryLogStr)
	}
}

// CountClaudeTokens implements Anthropic's token-counting utility endpoint.
// It deliberately skips upstream generation and billing; callers use this
// endpoint to size prompts before creating a Message.
func CountClaudeTokens(c *gin.Context) {
	request, err := helper.GetAndValidateClaudeRequest(c)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"type": "error",
			"error": gin.H{
				"type":    "invalid_request_error",
				"message": common.MessageWithRequestId(common.PublicError(err).Error(), c.GetString(common.RequestIdKey)),
			},
		})
		return
	}

	info := relaycommon.GenRelayInfoClaude(c, request)
	inputTokens, err := service.CountRequestToken(c, request.GetTokenCountMeta(), info)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"type": "error",
			"error": gin.H{
				"type":    "api_error",
				"message": common.MessageWithRequestId(common.PublicError(err).Error(), c.GetString(common.RequestIdKey)),
			},
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{"input_tokens": inputTokens})
}

var upgrader = websocket.Upgrader{
	Subprotocols: []string{"realtime", "responses"}, // WS 握手支持的协议，如果有使用 Sec-WebSocket-Protocol，则必须在此声明对应的 Protocol
	CheckOrigin: func(r *http.Request) bool {
		return true // 允许跨域
	},
}

func fastTokenCountMetaForPricing(request dto.Request) *types.TokenCountMeta {
	if request == nil {
		return &types.TokenCountMeta{}
	}
	meta := &types.TokenCountMeta{
		TokenType: types.TokenTypeTokenizer,
	}
	switch r := request.(type) {
	case *dto.GeneralOpenAIRequest:
		maxCompletionTokens := lo.FromPtrOr(r.MaxCompletionTokens, uint(0))
		maxTokens := lo.FromPtrOr(r.MaxTokens, uint(0))
		if maxCompletionTokens > maxTokens {
			meta.MaxTokens = int(maxCompletionTokens)
		} else {
			meta.MaxTokens = int(maxTokens)
		}
	case *dto.OpenAIResponsesRequest:
		meta.MaxTokens = int(lo.FromPtrOr(r.MaxOutputTokens, uint(0)))
	case *dto.ClaudeRequest:
		meta.MaxTokens = int(lo.FromPtr(r.MaxTokens))
	case *dto.ImageRequest:
		// Pricing for image requests depends on ImagePriceRatio; safe to compute even when CountToken is disabled.
		return r.GetTokenCountMeta()
	default:
		// Best-effort: leave CombineText empty to avoid large allocations.
	}
	return meta
}

func getChannel(c *gin.Context, info *relaycommon.RelayInfo, retryParam *service.RetryParam, skipChannels ...map[int]bool) (*model.Channel, *types.NewAPIError) {
	if info.ChannelMeta == nil {
		autoBan := c.GetBool("auto_ban")
		autoBanInt := 1
		if !autoBan {
			autoBanInt = 0
		}
		picked := &model.Channel{
			Id:      c.GetInt("channel_id"),
			Type:    c.GetInt("channel_type"),
			Name:    c.GetString("channel_name"),
			AutoBan: &autoBanInt,
		}
		// The distributor picks before the prompt is measured, so the first attempt
		// can land on a lane its own 413 already proved too small, and a paid model
		// has no retry budget to recover with. Fall through to the selection below,
		// which passes over capped lanes. A pinned channel was asked for by name.
		// A long prompt also leaves an unproven first pick: the hunt below finds a
		// lane that has served this size, and comes back to an unproven one if none has.
		if _, pinned, _ := service.GetChannelConstraints(c).ResolvedPin(); pinned {
			service.RequestPolicy(c).BeginAttempt(picked, info.UsingGroup)
			return picked, nil
		}
		fit := service.LanePromptFit(picked.Id, info.GetEstimatePromptTokens())
		hostStalling := service.HostStallingFor(c.GetInt("id"), service.UpstreamHostOf(c.GetString(string(constant.ContextKeyChannelBaseUrl))))
		if !hostStalling && (fit == service.LaneFitProven || (fit == service.LaneFitUnknown && info.GetEstimatePromptTokens() < service.LongPromptFloor)) {
			service.RequestPolicy(c).BeginAttempt(picked, info.UsingGroup)
			return picked, nil
		}
	}
	// Most lanes stall on a long prompt, so it goes to one that has completed this
	// size. An unproven lane is held as the second choice, and one request in ten
	// takes it outright so new lanes can earn the mark. After a stall the second
	// choice is gone wherever a proven lane exists: another blind 90 s wait is worse
	// for the caller than the error. A model with no proven lane yet keeps hunting,
	// bounded at three stalls.
	promptTokens := info.GetEstimatePromptTokens()
	longPrompt := promptTokens >= service.LongPromptFloor
	if longPrompt && info.LongPromptStalls >= 3 {
		return nil, types.NewError(fmt.Errorf("%d lanes stalled on %d prompt tokens for model %s", info.LongPromptStalls, promptTokens, info.OriginModelName), types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry())
	}
	stalled := longPrompt && info.LongPromptStalls > 0
	explore := longPrompt && !stalled && rand.Intn(10) == 0
	sawProven := false
	maxHops := 8
	if longPrompt {
		maxHops = 32
	}
	var unproven *model.Channel
	unprovenGroup := ""
	channel, selectGroup, err := service.CacheGetRandomSatisfiedChannel(retryParam, skipChannels...)
	// A lane or provider under cooldown stays enabled but is passed over while a
	// sibling can serve; when nothing else can, the cooled lane still beats no lane.
	var cooled *model.Channel
	cooledGroup := selectGroup
	skipCooled := map[int]bool{}
	for _, tried := range skipChannels {
		for id := range tried {
			skipCooled[id] = true
		}
	}
	// A saturated lane (its own concurrency or rate cap) is skipped the same way,
	// but never used as the fallback: the cap is what keeps the upstream from
	// answering 429 to everyone.
	acquired, acquiredProven := false, false
	for hops := 0; hops < maxHops && err == nil && channel != nil; hops++ {
		fit := service.LanePromptFit(channel.Id, promptTokens)
		sawProven = sawProven || fit == service.LaneFitProven
		host := service.UpstreamHostOf(channel.GetBaseURL())
		if service.LaneCooled(channel.Id) || service.HostCooled(host) || service.HostStallingFor(c.GetInt("id"), host) || fit == service.LaneFitRejected {
			if cooled == nil {
				cooled, cooledGroup = channel, selectGroup
			}
		} else if longPrompt && !explore && fit != service.LaneFitProven {
			if unproven == nil {
				unproven, unprovenGroup = channel, selectGroup
			}
		} else if service.TryAcquireLane(channel) {
			acquired, acquiredProven = true, fit == service.LaneFitProven
			break
		}
		skipCooled[channel.Id] = true
		channel, selectGroup, err = service.CacheGetRandomSatisfiedChannel(retryParam, skipCooled)
	}
	if stalled && sawProven && (!acquired || info.LongPromptStalls >= 2) {
		if acquired {
			service.ReleaseLane(channel)
		}
		return nil, types.NewError(fmt.Errorf("no lane proven at %d prompt tokens answered for model %s after %d stall(s)", promptTokens, info.OriginModelName, info.LongPromptStalls), types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry())
	}
	if !acquired && unproven != nil && service.TryAcquireLane(unproven) {
		channel, selectGroup, err, acquired = unproven, unprovenGroup, nil, true
	}
	if longPrompt && acquired {
		logger.LogInfo(c, fmt.Sprintf("long-prompt: %d tokens to lane #%d (%s), proven=%t, proven lane seen=%t, stalls so far=%d", promptTokens, channel.Id, channel.Name, acquiredProven, sawProven, info.LongPromptStalls))
	}
	if !acquired && cooled != nil && service.TryAcquireLane(cooled) {
		channel, selectGroup, err, acquired = cooled, cooledGroup, nil, true
	}
	// The hunt leaves the auto group of its LAST draw in the context, and billing
	// reads the ratio from there: a held lane is charged at its own group.
	if acquired && common.GetContextKeyString(c, constant.ContextKeyAutoGroup) != "" {
		common.SetContextKey(c, constant.ContextKeyAutoGroup, selectGroup)
	}
	// Excluding the tried channels can empty the candidate set when the model has no
	// untried sibling left; retrying the same channel still beats failing outright,
	// except after a first-byte timeout, where it only makes the caller wait out
	// the same deadline a second time.
	firstByteTimeout := info.LastError != nil && info.LastError.GetErrorCode() == types.ErrorCodeChannelResponseTimeExceeded
	// A lane that refused the request itself refuses it again: a token pinned to one
	// lane sat through four identical 400s once the retry budget went to 3.
	capacityFault := info.LastError == nil || info.LastError.StatusCode == http.StatusTooManyRequests || info.LastError.StatusCode >= http.StatusInternalServerError
	if !acquired && !firstByteTimeout && capacityFault && len(skipChannels) > 0 && len(skipChannels[0]) > 0 {
		channel, selectGroup, err = service.CacheGetRandomSatisfiedChannel(retryParam)
		if err == nil && channel != nil && !service.TryAcquireLane(channel) {
			channel = nil
		}
		acquired = err == nil && channel != nil
	}
	if !acquired {
		channel = nil
	}

	info.PriceData.GroupRatioInfo = helper.HandleGroupRatio(c, info)

	if err != nil {
		return nil, types.NewError(fmt.Errorf("failed to get an available channel for model %s in group %s (retry): %s", info.OriginModelName, selectGroup, err.Error()), types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry())
	}
	if channel == nil {
		if msg, capped := service.TokenPriceCapMessage(c, info.OriginModelName); capped {
			return nil, types.NewErrorWithStatusCode(errors.New(msg), types.ErrorCodeGetChannelFailed, http.StatusPaymentRequired, types.ErrOptionWithSkipRetry())
		}
		// A pinned token whose groups are all down gets a targeted error when the
		// model is still served elsewhere - the OVERRIDE is the lockout, not the
		// platform. Pins come in two shapes: a per-model GroupMapping (flag below)
		// and a plain token.group set to a specific group (never flagged, which
		// left real pin lockouts wearing the generic "all providers busy" message).
		// When nothing serves the model, the generic busy message is the truthful one.
		pinUserGroup := common.GetContextKeyString(c, constant.ContextKeyUserGroup)
		tokenPinned := common.GetContextKeyBool(c, constant.ContextKeyTokenGroupMappingApplied) ||
			(info.TokenGroup != "" && info.TokenGroup != "auto" && info.TokenGroup != "default" && info.TokenGroup != pinUserGroup)
		if tokenPinned &&
			model.HasEnabledChannelForModelOutsideGroups(info.OriginModelName, service.ParseTokenGroups(info.TokenGroup)) {
			return nil, types.NewErrorWithStatusCode(fmt.Errorf("This API key is pinned to a billing group that currently has no available provider for \"%s\" - the model itself is online and served by other groups. This is a problem with the key, not the model: open your token settings and set its group to \"auto\" (or delete the pin), then retry.", info.OriginModelName), types.ErrorCodeGetChannelFailed, http.StatusServiceUnavailable, types.ErrOptionWithSkipRetry())
		}
		// The model exists but every channel serving it is currently disabled
		// (auto-disabled on rate limit / maintenance). Tell the user it is busy,
		// not that they mistyped the model name. Auto and composite tokens land
		// here too: exhausting every group is a capacity condition, and answering
		// it as a quota error told paying users to top up over a busy provider.
		if common.GetContextKeyBool(c, constant.ContextKeyAutoGroupPriceCapped) {
			return nil, types.NewErrorWithStatusCode(fmt.Errorf("The low-cost providers for model \"%s\" are busy right now. The others serving it cost more than %g times as much, so this request was not sent to them and nothing was charged. Retry in a little while, or pin a pricier group on your key to allow them.", info.OriginModelName, common.AutoGroupFailoverMaxRatio), types.ErrorCodeGetChannelFailed, http.StatusServiceUnavailable, types.ErrOptionWithSkipRetry())
		}
		if model.ModelHasAnyChannel(info.OriginModelName) {
			c.Set(freeCapacityExhaustedKey, true)
			return nil, types.NewErrorWithStatusCode(fmt.Errorf(allProvidersBusyMessage, info.OriginModelName), types.ErrorCodeGetChannelFailed, http.StatusServiceUnavailable, types.ErrOptionWithSkipRetry())
		}
		return nil, types.NewError(fmt.Errorf("no available channel for model %s in group %s (retry)", info.OriginModelName, selectGroup), types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry())
	}

	info.PriceData.GroupRatioInfo = helper.HandleGroupRatio(c, info)

	service.RequestPolicy(c).BeginAttempt(channel, selectGroup)
	newAPIError := middleware.SetupContextForSelectedChannel(c, channel, info.OriginModelName)
	if newAPIError != nil {
		service.ReleaseLane(channel)
		return nil, newAPIError
	}
	return channel, nil
}

// freeCapacityExhaustedKey marks a request whose model had no lane left at all.
const freeCapacityExhaustedKey = "free_capacity_exhausted"

// Running out of lanes outranks the last lane's own fault unless the caller caused it.
func freeCapacityFailure(c *gin.Context, err *types.NewAPIError) bool {
	if service.IsFreeCapacityFailure(err) {
		return true
	}
	if err.GetErrorCode() == types.ErrorCodeDoRequestFailed && !service.IsCallerFault(err) {
		return true
	}
	return c.GetBool(freeCapacityExhaustedKey) && !service.IsCallerFault(err)
}

func contextWindowError(modelName string, tokens int) *types.NewAPIError {
	window := model.GetCachedModelLimits(modelName).ContextLength
	if window <= 0 || tokens <= window+window/10 {
		return nil
	}
	return types.NewErrorWithStatusCode(
		fmt.Errorf("This request is about %d tokens and %s accepts at most %d. Shorten the conversation or start a new session, then retry.", tokens, modelName, window),
		"context_length_exceeded", http.StatusBadRequest, types.ErrOptionWithSkipRetry())
}

func freeAutoFullError(c *gin.Context) *types.NewAPIError {
	c.Header("Retry-After", "60")
	return newFreeAutoFullError(c)
}

func newFreeAutoFullError(c *gin.Context) *types.NewAPIError {
	return types.NewErrorWithStatusCode(errors.New(i18n.T(c, i18n.MsgFreeAutoFull)), types.ErrorCodeRateLimitExceeded,
		http.StatusTooManyRequests, types.ErrOptionWithSkipRetry())
}

func freeAutoModelFits(c *gin.Context, info *relaycommon.RelayInfo, tokens int, meta *types.TokenCountMeta) (hosttypes.PriceData, *types.NewAPIError) {
	if windowErr := contextWindowError(info.OriginModelName, tokens); windowErr != nil {
		return hosttypes.PriceData{}, windowErr
	}
	price, err := helper.ModelPriceHelper(c, info, tokens, meta)
	if err != nil || !price.FreeModel {
		return hosttypes.PriceData{}, newFreeAutoFullError(c)
	}
	return price, nil
}

func freeAutoShouldWalk(c *gin.Context, err *types.NewAPIError, attempts int) bool {
	if common.GetContextKeyString(c, constant.ContextKeyFreeAutoServed) == "" || err == nil || c.Request.Context().Err() != nil {
		return false
	}
	if attempts >= common.MaxTotalRelayAttempts {
		return false
	}
	if !freeCapacityFailure(c, err) {
		return false
	}
	return !c.Writer.Written() || helper.OnlyKeepaliveWritten(c)
}

func advanceFreeAuto(c *gin.Context, info *relaycommon.RelayInfo, tokens int, meta *types.TokenCountMeta) (string, hosttypes.PriceData, *types.NewAPIError) {
	models := setting.FreeAutoModels()
	at := slices.Index(models, info.OriginModelName)
	if at < 0 {
		return "", hosttypes.PriceData{}, nil
	}
	skipped, _ := common.GetContextKeyType[[]string](c, constant.ContextKeyFreeAutoSkipped)
	skipped = append(slices.Clone(skipped), info.OriginModelName)
	for _, candidate := range models[at+1:] {
		if verdict, _ := middleware.CheckFreeAutoCandidate(c, candidate); verdict != middleware.FreeAutoUsable {
			skipped = append(skipped, candidate)
			continue
		}
		if err := middleware.RewriteBodyModel(c, candidate); err != nil {
			middleware.ReleaseFreeModelSlot(c)
			return "", hosttypes.PriceData{}, types.NewErrorWithStatusCode(err, types.ErrorCodeReadRequestBodyFailed, middleware.BodyErrorStatus(err), types.ErrOptionWithSkipRetry())
		}
		middleware.MarkFreeAutoServed(c, candidate, skipped)
		info.Request.SetModelName(candidate)
		info.OriginModelName = candidate
		info.BillingModelName = ""
		info.UsingGroup = common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
		info.TokenGroup = common.GetContextKeyString(c, constant.ContextKeyTokenGroup)
		if info.TokenGroup == "" {
			info.TokenGroup = info.UserGroup
		}
		// An empty channel meta makes getChannel select for this model instead of reusing the distributor's pick.
		info.ChannelMeta = &relaycommon.ChannelMeta{}
		info.LastError = nil
		info.LongPromptStalls = 0
		info.ResponseModel = nil
		common.SetContextKey(c, constant.ContextKeyAutoGroupIndex, 0)
		common.SetContextKey(c, constant.ContextKeyAutoGroupRetryIndex, 0)
		if price, fitErr := freeAutoModelFits(c, info, tokens, meta); fitErr == nil {
			return candidate, price, nil
		}
		skipped = append(skipped, candidate)
	}
	return "", hosttypes.PriceData{}, nil
}

const allProvidersBusyMessage = "All providers for model \"%s\" are busy right now (they hit their rate limit). This is not a spelling error. Please try again in a little while, or switch to another model."

// shadowBanRateLimitMessage is the limiter's own rejection, byte for byte, with
// the model's real limit, the headers the limiter sets, and a countdown that
// behaves like a sliding window. See service.ShadowBanRetryAfter.
func shadowBanRateLimitMessage(c *gin.Context, userId int, modelName string) string {
	count, window := middleware.FreeModelLimitFor(c, modelName)
	retryAfter := service.ShadowBanRetryAfter(userId, modelName, window)
	c.Header("Retry-After", strconv.FormatInt(retryAfter, 10))
	c.Header("X-RateLimit-Limit", strconv.Itoa(count))
	c.Header("X-RateLimit-Remaining", "0")
	c.Header("X-RateLimit-Reset", strconv.FormatInt(time.Now().Unix()+retryAfter, 10))
	return middleware.FreeLimitMessage(c, count, window, modelName, retryAfter)
}

func shouldRetry(c *gin.Context, openaiErr *types.NewAPIError, retryTimes int) bool {
	if openaiErr == nil {
		return false
	}
	if c.Request != nil && c.Request.Context().Err() != nil {
		return false
	}
	if service.ShouldSkipRetryAfterChannelAffinityFailure(c) {
		return false
	}
	if types.IsChannelError(openaiErr) {
		return true
	}
	if types.IsSkipRetryError(openaiErr) {
		return false
	}
	// The upstream's own text outranks its status code: the marketplace masks "pinned
	// merchant busy" as 400 and a rate limiter's 429 is not a request fault.
	class := service.ClassifyUpstreamError(openaiErr)
	if class.Known && !class.Failover {
		return false
	}
	// Upstream 400 = malformed request; retrying other channels yields the same
	// rejection. Fail fast, never failover.
	if !class.Known && types.IsDeterministicUpstreamError(openaiErr) {
		return false
	}
	if retryTimes <= 0 {
		return false
	}
	if service.GetChannelConstraints(c).SuppressesRetry() {
		return false
	}
	if class.Known {
		return true
	}
	// A moderation verdict from a filter every sibling shares (those shards all
	// front the same guest endpoint) repeats identically on failover, so the chain
	// only delays the refusal the user needs to see.
	if types.IsSharedFilterModerationError(openaiErr) {
		return false
	}
	// An out-of-range parameter value is in the request body every sibling gets,
	// so the chain reproduces the same rejection on each channel.
	if types.IsInvalidParamError(openaiErr) {
		return false
	}
	// PROD-ONLY (fork): force failover for per-channel 400s that a sibling can
	// still serve - moderation is per-upstream (one channel's content-policy reject
	// passes on a laxer sibling), and a capacity/degradation 400 (NVIDIA DEGRADED,
	// a reseller's masked "retry later") is transient. 400 is excluded from the
	// generic retry ranges, so ShouldRetryByStatusCode would otherwise drop these.
	if types.IsUpstreamModerationError(openaiErr) || types.IsTransientUpstream400(openaiErr) {
		return true
	}
	code := openaiErr.StatusCode
	if code >= 200 && code < 300 {
		return false
	}
	if code < 100 || code > 599 {
		return true
	}
	if operation_setting.IsAlwaysSkipRetryCode(openaiErr.GetErrorCode()) {
		return false
	}
	return operation_setting.ShouldRetryByStatusCode(code)
}

// shouldChargeOnError reports whether a failed request should keep its
// pre-consumed quota instead of refunding. Only true when the ChargeOnError
// setting is on AND the error came back from an upstream (the upstream actually
// processed the request). Local new_api_error failures (no available channel,
// invalid request, model-mapping, param-override, etc.) never reached an
// upstream, so they are always refunded regardless of the toggle.
//
// Deterministic upstream rejections (400/415/422/451: malformed request,
// unsupported param, validation, policy block) are ALSO always refunded even
// though they carry an upstream error type: the upstream rejected the request
// up front and did no billable work (zero tokens), so charging the user the
// full pre-consumed estimate for a client-side mistake would be a phantom
// charge. ChargeOnError is meant for requests the upstream actually processed
// before failing, not for instant validation rejections.
func shouldChargeOnError(err *types.NewAPIError) bool {
	if err == nil || !operation_setting.GetQuotaSetting().ChargeOnError {
		return false
	}
	if types.IsDeterministicUpstreamError(err) {
		return false
	}
	if isTransientInfraError(err) {
		return false
	}
	return err.GetErrorType() != types.ErrorTypeNewAPIError
}

// isTransientInfraError reports whether a failed upstream call is an
// infrastructure fault (timeout, saturation, gateway/server error) that
// delivered nothing to the user, so the pre-consumed quota must be refunded even
// with ChargeOnError on. Deterministic user-side rejections (400/415/422/451)
// are handled separately and are not included here.
// isModerationRejection reports an upstream content-filter refusal. These arrive
// as 400s, so isTransientInfraError never covers them, yet they are not abuse:
// the filter refuses ONE prompt the user typed, and each refusal is a different
// message rather than a retry. Counting them auto-blocked real users, because the
// one upstream serving every free lane rejects ordinary roleplay often enough to cross
// FreeAbuseMaxErrorsPerHour in a single sitting.
func isModerationRejection(err *types.NewAPIError) bool {
	return types.IsUpstreamModerationError(err) || types.IsSharedFilterModerationError(err)
}

func isTransientInfraError(err *types.NewAPIError) bool {
	if err == nil || err.GetErrorType() == types.ErrorTypeNewAPIError {
		return false
	}
	switch err.StatusCode {
	case http.StatusRequestTimeout, // 408
		http.StatusTooManyRequests: // 429
		return true
	}
	return err.StatusCode >= 500
}

// relayInfo may be nil (the scheduled channel test has no relay); statusOpts is
// prod's channel-status provenance, which the test path supplies instead.
// requestRanAtLeast reports whether this request has been in flight for at least
// d. A zero or negative d means the duration filter is off and everything counts.
func requestRanAtLeast(c *gin.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	started := common.GetContextKeyTime(c, constant.ContextKeyRequestStartTime)
	if started.IsZero() {
		return false
	}
	return time.Since(started) >= d
}

// recordQuotaRejection writes a refusal-for-money into the user's own log. The
// error-log path inside processChannelError cannot: it runs only after an
// upstream attempt, and a request refused for money never makes one, so until
// now a blocked user appeared nowhere except the edge's 403 counter. Deduped per
// user and model, because a client that loops on the 403 would otherwise write
// tens of thousands of identical rows a day.
func recordQuotaRejection(c *gin.Context, err *types.NewAPIError) {
	if !constant.ErrorLogEnabled || !types.IsRecordErrorLog(err) {
		return
	}
	if err.GetErrorCode() != types.ErrorCodeInsufficientUserQuota {
		return
	}
	userId := c.GetInt("id")
	if userId <= 0 {
		return
	}
	// Shadow-banned farms rotate paid models past the per-model dedupe, so they leave no row.
	if setting, settingErr := model.GetUserSetting(userId, false); settingErr == nil && setting.BlockFreeWhenNoQuota {
		return
	}
	modelName := c.GetString("original_model")
	if common.RedisEnabled {
		fresh, redisErr := common.RedisSetNX(fmt.Sprintf("quota_reject_log:%d:%s", userId, modelName), "1", time.Minute)
		if redisErr != nil {
			common.SysError("quota rejection log dedupe failed: " + redisErr.Error())
		} else if !fresh {
			return
		}
	}
	other := model.NewLogOther()
	if c.Request != nil && c.Request.URL != nil {
		other.SetPublic("request_path", c.Request.URL.Path)
	}
	other.SetPublic("error_type", err.GetErrorType())
	other.SetPublic("error_code", err.GetErrorCode())
	other.SetPublic("status_code", err.StatusCode)
	startTime := common.GetContextKeyTime(c, constant.ContextKeyRequestStartTime)
	useTimeSeconds := 0
	if !startTime.IsZero() {
		useTimeSeconds = int(time.Since(startTime).Seconds())
	}
	model.RecordErrorLog(c, userId, 0, modelName, c.GetString("token_name"), err.MaskSensitiveErrorWithStatusCode(),
		c.GetInt("token_id"), useTimeSeconds, common.GetContextKeyBool(c, constant.ContextKeyIsStream), c.GetString("group"), 0, other)
}

func processChannelError(c *gin.Context, channelError types.ChannelError, err *types.NewAPIError, relayInfo *relaycommon.RelayInfo, statusOpts ...model.ChannelStatusChangeOpt) {
	if c.Request != nil && c.Request.Context().Err() != nil {
		return
	}
	logger.LogError(c, fmt.Sprintf("channel error (channel #%d, status code: %d): %s", channelError.ChannelId, err.StatusCode, common.LocalLogPreview(err.Error())))
	// 不要使用context获取渠道信息，异步处理时可能会出现渠道信息不一致的情况
	// do not use context to get channel info, there may be inconsistent channel info when processing asynchronously
	shouldDisable := service.ShouldDisableChannel(err)
	// The upstream's own text decides before the status-code rules: a rate limit
	// counts nothing, a lane-fatal state disables now, the rest feeds the guard.
	class := service.ClassifyUpstreamError(err)
	if err.GetErrorCode() == types.ErrorCodeChannelResponseTimeExceeded {
		if stalled, cacheErr := model.CacheGetChannel(channelError.ChannelId); cacheErr == nil && stalled != nil {
			service.RecordHostStall(service.UpstreamHostOf(stalled.GetBaseURL()), channelError.ChannelId)
		}
	}
	// A credential fault keeps its immediate disable: a drained key does not recover.
	if service.IsCredentialFault(err) {
		class = service.UpstreamClass{}
	}
	if relayInfo != nil && service.IsFreePrepayRefusal(relayInfo.OriginModelName, relayInfo.GetEstimatePromptTokens(), err) {
		class = service.UpstreamClass{Known: true, Failover: true, Count: service.CountNone, ContextCap: true}
		shouldDisable = false
	}
	// A CountNone class means "not an instant fault", not "never a fault": it governs
	// failover and cooldown, and must not veto the operator's disable policy. Holding
	// it to the rate gate alone is what setting/operation_setting/operation_setting.go
	// promises when it says a bare capacity 429 "stays rate-gated" - without this the
	// guard never even counts the failure, and a lane failing 100% stays enabled.
	if relayInfo != nil && service.IsTransientCapacityCode(err) && relayInfo.GetEstimatePromptTokens() >= service.LongPromptFloor {
		relayInfo.LongPromptStalls++
		if stalls := service.RecordLaneStall(channelError.ChannelId, relayInfo.GetEstimatePromptTokens(), c.GetString(common.RequestIdKey)); stalls > 0 {
			logger.LogInfo(c, fmt.Sprintf("channel-guard: lane #%d (%s) stalled on %d tokens, %d long-prompt stall(s) above its proven size", channelError.ChannelId, channelError.ChannelName, relayInfo.GetEstimatePromptTokens(), stalls))
		}
	}
	softFailure := false
	if class.Known {
		switch {
		// A Window lane already sits out until its quota refills, as the scheduled test assumes.
		case class.Shared, class.Window > 0:
			shouldDisable = false
		case class.DisableNow, class.Count == service.CountFailure:
			shouldDisable = true
		default:
			softFailure = true
		}
		if class.Cooldown && !class.DisableNow {
			if d := service.CoolLane(channelError.ChannelId); d > 0 {
				logger.LogInfo(c, fmt.Sprintf("channel-guard: lane #%d (%s) cooled for %s: %s", channelError.ChannelId, channelError.ChannelName, d, common.LocalLogPreview(err.Error())))
			}
		}
		if class.ContextCap && relayInfo != nil {
			service.RecordLanePromptCap(channelError.ChannelId, relayInfo.GetEstimatePromptTokens())
		}
		if class.Window > 0 {
			window := service.UpstreamWindow(class, err.Error())
			service.CoolLaneFor(channelError.ChannelId, window)
			logger.LogInfo(c, fmt.Sprintf("channel-guard: lane #%d (%s) sits out %s: %s", channelError.ChannelId, channelError.ChannelName, window, common.LocalLogPreview(err.Error())))
		}
		if class.Provider {
			host := service.UpstreamHostOf(c.GetString(string(constant.ContextKeyChannelBaseUrl)))
			if d := service.CoolHost(host); d > 0 {
				logger.LogInfo(c, fmt.Sprintf("channel-guard: provider %s cooled for %s: %s", host, d, common.LocalLogPreview(err.Error())))
			}
		}
	}
	// A lane failure of any class, repeated with no success in between, is a lane
	// answering everyone the same failure. It is pulled on that run alone (still
	// subject to the last-upstream guard), whatever its class otherwise decides, so
	// neither a new wording nor a class that only fails over keeps a dead lane live.
	deadStreak := false
	if service.CountsTowardDeadLane(err) {
		if n := service.RecordDeadLaneFailure(channelError.ChannelId); n >= service.DeadLaneStreakFloor {
			if _, oks := service.ChannelFailureWindow(channelError.ChannelId); oks == 0 && service.NoSuccessWithin(channelError.ChannelId, service.DeadLaneQuietPeriod) {
				deadStreak = true
				shouldDisable = true
				logger.LogInfo(c, fmt.Sprintf("channel-guard: %d lane failures on channel #%d (%s) with no success, disabling status=%d known=%t: %s",
					n, channelError.ChannelId, channelError.ChannelName, err.StatusCode, class.Known, common.LocalLogPreview(err.Error())))
			}
		}
	}
	// PROD-ONLY (fork): spare non-recoverable media/native-image channels from disable on
	// user-caused request errors (the channel-test cron has no probe path for them, so a
	// false-disable is permanent). Genuine channel faults are channel:* coded and NOT skipped.
	// A lane-fatal upstream state (out of credit, model gone) is dead for every
	// modality, so the media spare and a channel's auto_ban=0 do not hold it.
	if shouldDisable && !class.DisableNow && shouldSkipDisableForModality(c.GetString("original_model"), err) {
		logger.LogError(c, fmt.Sprintf("PROD-ONLY(fork): skip auto-disable channel #%d non-recoverable modality model=%s code=%s status=%d",
			channelError.ChannelId, c.GetString("original_model"), err.GetErrorCode(), err.StatusCode))
		shouldDisable = false
	}
	// A single upstream fault is not evidence a channel is dead. Require the failure
	// to be a sustained share of the channel's recent traffic before pulling it, so a
	// capacity blip on a busy lane fails over instead of removing it for everyone.
	// Credential faults are exempt: those cannot recover on their own.
	rateGated := shouldDisable && !class.DisableNow && !service.IsCredentialFault(err) && !deadStreak
	if rateGated && !service.RecordChannelFailure(channelError.ChannelId, softFailure) {
		fails, oks := service.ChannelFailureWindow(channelError.ChannelId)
		// A lane failing half its requests at a few an hour never fills the fast
		// window; the slow one catches it.
		if sfails, soks, over := service.SlowWindowExceeded(channelError.ChannelId); over {
			logger.LogInfo(c, fmt.Sprintf("channel-guard: slow window on channel #%d (%s): fail=%d ok=%d over %dh, disabling status=%d code=%s",
				channelError.ChannelId, channelError.ChannelName, sfails, soks, operation_setting.GetMonitorSetting().ChannelSlowWindowHours, err.StatusCode, err.GetErrorCode()))
		} else {
			logger.LogInfo(c, fmt.Sprintf("channel-guard: kept channel #%d (%s) enabled, fault below threshold: fail=%d ok=%d slow fail=%d ok=%d status=%d code=%s",
				channelError.ChannelId, channelError.ChannelName, fails, oks, sfails, soks, err.StatusCode, err.GetErrorCode()))
			shouldDisable = false
		}
	}
	// Never pull the last upstream serving a model on a rate verdict: with it
	// gone the model errors just the same, and enabled it serves again the
	// moment the upstream recovers. Credential and instant faults still disable.
	// Unless the lane is dead in all but name: a sole 3 rpm lane served 9 of 300
	// requests an hour on 2026-09-21 and hung the rest on the deadline first.
	// A relapse on probation is pulled even here: one tiny probe re-enabled it, and
	// that probe's success kept the dead check below from ever firing (one kimi-k3 lane
	// cycled 190 probes an hour while real requests failed on 2026-09-24).
	if shouldDisable && (rateGated || deadStreak) && !service.InChannelProbation(channelError.ChannelId) && !service.HasEnabledSiblingUpstream(c.GetString("original_model"), channelError.ChannelId, c.GetString(string(constant.ContextKeyChannelBaseUrl))) {
		if dfails, doks, dead := service.SoleLaneDead(channelError.ChannelId); dead {
			logger.LogInfo(c, fmt.Sprintf("channel-guard: last upstream serving %s but dead: fail=%d ok=%d, disabling channel #%d (%s) status=%d code=%s",
				c.GetString("original_model"), dfails, doks, channelError.ChannelId, channelError.ChannelName, err.StatusCode, err.GetErrorCode()))
		} else {
			logger.LogInfo(c, fmt.Sprintf("channel-guard: kept channel #%d (%s) enabled, last upstream serving %s status=%d code=%s",
				channelError.ChannelId, channelError.ChannelName, c.GetString("original_model"), err.StatusCode, err.GetErrorCode()))
			shouldDisable = false
		}
	}
	// A truncation cannot fail over: the client is already reading the answer when
	// the upstream cuts it. It is therefore counted on its own, far tighter window
	// instead of the shared fault rate, which a lane that is perfect on short
	// requests and fatal on long ones never trips.
	if types.IsStreamTruncatedError(err) && requestRanAtLeast(c, service.ChannelTruncationMinDuration()) {
		truncations, total, exceeded := service.RecordChannelTruncation(channelError.ChannelId)
		logger.LogInfo(c, fmt.Sprintf("channel-guard: truncation on channel #%d (%s): %d/%d long requests cut, exceeded=%t status=%d code=%s",
			channelError.ChannelId, channelError.ChannelName, truncations, total, exceeded, err.StatusCode, err.GetErrorCode()))
		if exceeded {
			shouldDisable = true
		}
	}
	// The credential override above clears the class, so it has to reach auto_ban 0
	// lanes itself: image lanes kept answering a dead key or an empty wallet all day.
	if shouldDisable && (class.DisableNow || service.IsCredentialFault(err)) {
		channelError.AutoBan = true
	}
	if shouldDisable && channelError.AutoBan {
		// Default the status-history trigger to a live relay request; the
		// scheduled-test caller overrides it via statusOpts. Model name comes
		// from the request context when present.
		opts := append([]model.ChannelStatusChangeOpt{
			model.WithChannelStatusTrigger(model.ChannelStatusTriggerLiveRequest),
			model.WithChannelStatusModel(c.GetString("original_model")),
		}, statusOpts...)
		gopool.Go(func() {
			service.DisableChannel(channelError, err.ErrorWithStatusCode(), opts...)
		})
	}

	if constant.ErrorLogEnabled && types.IsRecordErrorLog(err) {
		// 保存错误日志到mysql中
		userId := c.GetInt("id")
		tokenName := c.GetString("token_name")
		modelName := c.GetString("original_model")
		tokenId := c.GetInt("token_id")
		userGroup := c.GetString("group")
		other := model.NewLogOther()
		if c.Request != nil && c.Request.URL != nil {
			other.SetPublic("request_path", c.Request.URL.Path)
		}
		other.SetPublic("error_type", err.GetErrorType())
		other.SetPublic("error_code", err.GetErrorCode())
		other.SetPublic("status_code", err.StatusCode)
		service.AppendRelayLogAdminInfo(c, relayInfo, other)
		service.AppendRequestPluginRecord(relayInfo, other)
		// A generic upstream 400 names no field, so without this the log says only
		// that the request was rejected: which knob did it, and whether the
		// channel's param_override even ran, both had to be guessed at. Scalars
		// and shapes only, never message content.
		if shape := relaycommon.DescribeRequestShape(c); len(shape) > 0 {
			other.SetAdmin("request_shape", shape)
		}
		service.AppendClientAttribution(c, other)
		service.AppendTaskPluginContextAuditInfo(c, other)
		startTime := common.GetContextKeyTime(c, constant.ContextKeyRequestStartTime)
		if startTime.IsZero() {
			startTime = time.Now()
		}
		useTimeSeconds := int(time.Since(startTime).Seconds())
		// Size of the request that failed. Without it the log cannot tell a
		// 200-token prompt from a 200k one, which is the first thing worth knowing
		// about a timeout or a context-length rejection. Counted with the
		// model-aware tokenizer, so it matches what the model would have seen.
		// Only the INPUT: a failed request produced no completion, and quota stays
		// zero, so nothing here reaches billing or the tokens-served total (both
		// are scoped to consume logs).
		// The estimate the relay routed and guarded on, when there is one: a second
		// count from the raw body disagreed with it by an order of magnitude on
		// Responses traffic, and a log that contradicts the guard sends whoever reads
		// it after the wrong cause.
		promptTokens := common.GetContextKeyInt(c, constant.ContextKeyPromptTokens)
		if promptTokens <= 0 {
			promptTokens = tokenkit.Count(modelName, relaycommon.ExtractPromptText(c))
		}
		// Users read their own error logs, so the row says what the client was told;
		// the upstream's own wording stays with admins for triage.
		content := err.MaskSensitiveErrorWithStatusCode()
		if userMessage, ok := service.UpstreamUserMessage(err); ok {
			other.SetAdmin("upstream_message", content)
			content = fmt.Sprintf("status_code=%d, %s", err.StatusCode, userMessage)
		}
		model.RecordErrorLog(c, userId, channelError.ChannelId, modelName, tokenName, content, tokenId, useTimeSeconds, common.GetContextKeyBool(c, constant.ContextKeyIsStream), userGroup, promptTokens, other)
	}
}

func RelayMidjourney(c *gin.Context) {
	policy := service.RequestPolicy(c)
	defer func() {
		if policy.Attempts > 0 && !policy.Successful {
			service.RecordRequestPolicyTermination(c, types.NewErrorWithStatusCode(errors.New("Midjourney submission failed"), types.ErrorCodeBadResponseStatusCode, http.StatusBadGateway, types.ErrOptionWithSkipRetry()))
		}
	}()
	var relayInfo *relaycommon.RelayInfo
	var reportErr *types.NewAPIError
	// Registered first so that it runs last: the request plugins' report
	// hooks receive a submission once the client has the response.
	defer func() {
		requestplugin.Report(c, types.RelayFormatMjProxy, relayInfo, nil, reportErr)
	}()
	relayInfo, err := relaycommon.GenRelayInfo(c, types.RelayFormatMjProxy, nil, nil)

	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"description": fmt.Sprintf("failed to generate relay info: %s", common.PublicError(err)),
			"type":        "upstream_error",
			"code":        4,
		})
		return
	}

	var mjErr *taskdto.MidjourneyResponse
	switch relayInfo.RelayMode {
	case relayconstant.RelayModeMidjourneyNotify:
		mjErr = relay.RelayMidjourneyNotify(c)
	case relayconstant.RelayModeMidjourneyTaskFetch, relayconstant.RelayModeMidjourneyTaskFetchByCondition:
		mjErr = relay.RelayMidjourneyTask(c, relayInfo.RelayMode)
	case relayconstant.RelayModeMidjourneyTaskImageSeed:
		mjErr = relay.RelayMidjourneyTaskImageSeed(c)
	default:
		if reportErr = midjourneyRequestPlugins(c, relayInfo); reportErr != nil {
			code := constant.MjRequestError
			if reportErr.StatusCode >= http.StatusInternalServerError {
				code = constant.MjErrorUnknown
			}
			c.JSON(reportErr.StatusCode, gin.H{
				"description": common.MessageWithRequestId(reportErr.Error(), c.GetString(common.RequestIdKey)),
				"type":        string(reportErr.GetErrorCode()),
				"code":        code,
			})
			return
		}
		if relayInfo.RelayMode == relayconstant.RelayModeSwapFace {
			mjErr = relay.RelaySwapFace(c, relayInfo)
		} else {
			mjErr = relay.RelayMidjourneySubmit(c, relayInfo)
		}
	}
	//err = relayMidjourneySubmit(c, relayMode)
	log.Println(mjErr)
	if mjErr != nil {
		policy.Successful = false
		statusCode := http.StatusBadRequest
		if mjErr.Code == 30 {
			mjErr.Result = i18n.T(c, i18n.MsgRelayGroupSaturated)
			statusCode = http.StatusTooManyRequests
		}
		reportErr = types.NewErrorWithStatusCode(fmt.Errorf("%s %s", mjErr.Description, mjErr.Result), types.ErrorCodeBadResponseStatusCode, statusCode)
		c.JSON(statusCode, gin.H{
			"description": common.PublicErrorText(fmt.Sprintf("%s %s", mjErr.Description, mjErr.Result)),
			"type":        "upstream_error",
			"code":        mjErr.Code,
		})
		channelId := c.GetInt("channel_id")
		logger.LogError(c, common.LogText("relay error (channel #%d, status code %d): %s", channelId, statusCode, fmt.Sprintf("%s %s", mjErr.Description, mjErr.Result)))
	}
}

// midjourneyRequestPlugins runs the request plugins of a Midjourney
// submission on its client body before the body is read: the request's
// ingress, then the late ingress of its channel. A Midjourney submission
// has one attempt, so the late record stays with the request's. A stop is
// written to the error log.
func midjourneyRequestPlugins(c *gin.Context, relayInfo *relaycommon.RelayInfo) *types.NewAPIError {
	_, steps, record, apiErr := requestplugin.SubmitIngress(c, types.RelayFormatMjProxy, common.GetContextKeyString(c, constant.ContextKeyOriginalModel))
	relayInfo.SetRequestPluginIngress(steps, record)
	channelID := 0
	if apiErr == nil {
		relayInfo.InitChannelMeta(c)
		channelID = relayInfo.ChannelId
		_, apiErr = requestplugin.TaskAttempt(c, relayInfo)
		relayInfo.SetRequestPluginIngress(relayInfo.RequestPluginSteps, relayInfo.RequestPluginRecord)
	}
	if apiErr != nil {
		service.RecordRelayErrorLog(c, channelID, apiErr, relayInfo)
	}
	return apiErr
}

func RelayNotImplemented(c *gin.Context) {
	err := types.OpenAIError{
		Message: "API not implemented",
		Type:    "new_api_error",
		Param:   "",
		Code:    "api_not_implemented",
	}
	c.JSON(http.StatusNotImplemented, gin.H{
		"error": err,
	})
}

func RelayNotFound(c *gin.Context) {
	// The web fallback may already have applied static-asset cache headers.
	// A missing API or asset can appear after an upgrade; never cache its 404.
	c.Header("Cache-Control", "no-store, no-cache, must-revalidate, private, max-age=0")
	c.Header("Pragma", "no-cache")
	c.Header("Expires", "0")
	err := types.OpenAIError{
		Message: fmt.Sprintf("Invalid URL (%s %s)", c.Request.Method, c.Request.URL.Path),
		Type:    "invalid_request_error",
		Param:   "",
		Code:    "",
	}
	c.JSON(http.StatusNotFound, gin.H{
		"error": err,
	})
}

// RelayTaskPluginEndpoint keeps unclaimed shared-endpoint traffic on its
// existing handler while claimed requests enter the generation-pinned
// host-owned protocol bridge.
func RelayTaskPluginEndpoint(c *gin.Context, fallback gin.HandlerFunc) {
	pinnedValue, exists := c.Get(pluginruntime.ContextKeyPinnedEndpoint)
	if !exists {
		fallback(c)
		return
	}
	pinned, ok := pinnedValue.(pluginruntime.PinnedEndpoint)
	if !ok || pinned.Plugin == nil || pinned.Generation == nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": gin.H{
				"message": "Task protocol request failed",
				"type":    "new_api_error",
				"code":    "task_protocol_error",
			},
		})
		return
	}
	switch pinned.Protocol {
	case "openai_responses":
		serveTaskPluginProtocol(c, pinned, defaultPluginProtocolBridgeDeps())
	case pluginruntime.ProtocolOpenAIImage:
		serveTaskPluginImageProtocol(c, pinned, defaultPluginProtocolBridgeDeps())
	default:
		fallback(c)
	}
}

func RelayTaskFetch(c *gin.Context) {
	relayInfo, err := relaycommon.GenRelayInfo(c, types.RelayFormatTask, nil, nil)
	if err != nil {
		respondTaskError(c, &taskdto.TaskError{
			Code:       "gen_relay_info_failed",
			Message:    err.Error(),
			StatusCode: http.StatusInternalServerError,
		})
		return
	}
	if taskErr := relay.RelayTaskFetch(c, relayInfo.RelayMode); taskErr != nil {
		respondTaskError(c, taskErr)
	}
}

type taskSubmissionOutcome struct {
	Result    *relay.TaskSubmitResult
	Task      *model.Task
	RelayInfo *relaycommon.RelayInfo
}

func RelayTask(c *gin.Context) {
	var relayInfo *relaycommon.RelayInfo
	var taskErr *taskdto.TaskError
	// Registered first so that it runs last: the request plugins' report
	// hooks receive the submission once the client has the response.
	defer func() {
		requestplugin.Report(c, types.RelayFormatTask, relayInfo, nil, taskReportError(taskErr))
	}()
	relayInfo, err := relaycommon.GenRelayInfo(c, types.RelayFormatTask, nil, nil)
	if err != nil {
		respondTaskSubmissionError(c, &taskdto.TaskError{
			Code:       "gen_relay_info_failed",
			Message:    err.Error(),
			StatusCode: http.StatusInternalServerError,
		})
		return
	}
	if action := c.GetString("task_action"); action != "" {
		relayInfo.Action = action
	}

	if taskErr = relay.ResolveOriginTask(c, relayInfo); taskErr != nil {
		respondTaskSubmissionError(c, taskErr)
		return
	}
	if taskErr = relay.ApplyOriginTaskAffinity(c, relayInfo); taskErr != nil {
		respondTaskSubmissionError(c, taskErr)
		return
	}

	var outcome *taskSubmissionOutcome
	outcome, taskErr = executeTaskSubmission(c, relayInfo)
	if taskErr != nil {
		respondTaskSubmissionError(c, taskErr)
		return
	}
	presentTaskSubmission(c, outcome)
}

// taskReportError is the error a task submission's client received, as the
// request plugins' report record shows it; nil when it succeeded.
func taskReportError(taskErr *taskdto.TaskError) *types.NewAPIError {
	if taskErr == nil {
		return nil
	}
	err := taskErr.Error
	if err == nil {
		err = errors.New(taskErr.Message)
	}
	return types.NewErrorWithStatusCode(err, types.ErrorCode(taskErr.Code), taskErr.StatusCode)
}

// executeTaskSubmission owns the retry, billing, and persistence lifecycle.
// It deliberately performs no client response writes so JSON and protocol
// presenters share the same durable task barrier. Its cancellation semantics
// come from c.Request.Context: native task endpoints use the client context,
// while the Responses bridge supplies an independently bounded context.
func executeTaskSubmission(c *gin.Context, relayInfo *relaycommon.RelayInfo) (*taskSubmissionOutcome, *taskdto.TaskError) {
	if !IsImageTaskChannel(common.GetContextKeyInt(c, constant.ContextKeyChannelType)) {
		return executeTaskSubmissionWith(c, relayInfo, relay.RelayTaskSubmit)
	}
	if refusal := service.ImagePromptRefusal(c, relayInfo.UserId); refusal != nil {
		return nil, service.TaskErrorWrapperLocal(refusal, string(types.ErrorCodeInvalidRequest), http.StatusBadRequest)
	}
	outcome, taskErr := executeTaskSubmissionWith(c, relayInfo, relay.RelayTaskSubmit)
	if taskErr != nil {
		service.RecordImagePromptRejection(c, relayInfo.UserId, taskErr.Message)
	}
	return outcome, taskErr
}

type taskSubmitAttempt func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *taskdto.TaskError)

func executeTaskSubmissionWith(
	c *gin.Context,
	relayInfo *relaycommon.RelayInfo,
	submit taskSubmitAttempt,
) (*taskSubmissionOutcome, *taskdto.TaskError) {
	policy := service.RequestPolicy(c)
	diagnostics := newTaskPluginSubmitDiagnostics(c)
	diagnostics.start(relayInfo)
	var result *relay.TaskSubmitResult
	var taskErr *taskdto.TaskError
	durable := false
	stage := "start"
	defer func() {
		// The client of a relayed event stream already holds the vendor's
		// work, so the submission is billed instead of refunded.
		if !durable && relayInfo.Billing != nil && !c.Writer.Written() {
			diagnostics.refund(stage)
			relayInfo.Billing.Refund(c)
		}
	}()
	stage = "before_attempt"
	if requestErr := c.Request.Context().Err(); requestErr != nil {
		diagnostics.cancelled("before_attempt", 0)
		return nil, service.TaskErrorWrapperLocal(requestErr, "request_cancelled", http.StatusRequestTimeout)
	}

	// The same shadow ban the chat relay applies to free models, on the path that
	// never reached it. It sits ahead of the retry loop because RelayTaskSubmit
	// prices the request, and shouldRetryTaskRelay retries every 429 before it
	// checks LocalError, so a ban raised downstream would fan out to every
	// channel instead of refusing once. Keyed on the model name rather than
	// PriceData.FreeModel: the tiered branch in relay/relay_task.go builds
	// PriceData by hand and never sets that flag.
	if notify.IsFreeModel(relayInfo.OriginModelName) {
		// Tracked before the ban check on purpose: a banned account must keep
		// counting toward its host's window, otherwise a farm shrinks to just under
		// the threshold and its last accounts leak forever.
		// A bound login, any spend or a verified email exempts an account from the
		// farm verdict. The block flag binds everyone: binding a login or paying
		// already clears one earned before (model.LiftShadowBan), so a flag still set
		// was earned or set by an admin after the account proved itself.
		freeVerified := service.FreeUserVerified(relayInfo.UserHasIdentity, relayInfo.UserUsedQuota, relayInfo.UserEmail)
		farmBanned := relayInfo.UserId > 0 && !relayInfo.UserSetting.UnlimitedFreeModels && relayInfo.UserQuota <= 0 &&
			service.FreeFarmBanned(c, relayInfo.UserId, freeVerified, relayInfo.UserHasStrongIdentity, relayInfo.UserUsedQuota)
		if relayInfo.UserQuota <= 0 && (relayInfo.UserSetting.BlockFreeWhenNoQuota || farmBanned) {
			return nil, service.TaskErrorWrapperLocal(
				errors.New(shadowBanRateLimitMessage(c, relayInfo.UserId, relayInfo.OriginModelName)),
				string(types.ErrorCodeRateLimitExceeded), http.StatusTooManyRequests)
		}
		if relayInfo.UserId > 0 && !relayInfo.UserSetting.UnlimitedFreeModels {
			service.TrackFreeModelUsage(relayInfo.UserId, relayInfo.UserQuota, relayInfo.OriginModelName, freeVerified)
		}
	}

	// The request plugins' ingress runs once, on the client body, before the
	// submission is validated, priced or reserved; a changed body is decoded
	// again.
	stage = "request_plugins"
	var format types.RelayFormat = types.RelayFormatTask
	if pinnedValue, exists := c.Get(pluginruntime.ContextKeyPinnedEndpoint); exists {
		if pinned, ok := pinnedValue.(pluginruntime.PinnedEndpoint); ok && (pinned.Protocol == string(types.RelayFormatOpenAIResponses) || pinned.Protocol == pluginruntime.ProtocolOpenAIImage) {
			format = types.RelayFormat(pinned.Protocol)
		}
	}
	ingressModel := relayInfo.OriginModelName
	if ingressModel == "" {
		ingressModel = common.GetContextKeyString(c, constant.ContextKeyOriginalModel)
	}
	changed, ingressSteps, ingressRecord, ingressErr := requestplugin.SubmitIngress(c, format, ingressModel)
	relayInfo.SetRequestPluginIngress(ingressSteps, ingressRecord)
	if ingressErr != nil {
		// The submission reached no channel and reserved nothing; its error
		// log shows what the plugins did.
		service.RecordRelayErrorLog(c, 0, ingressErr, relayInfo)
		taskErr = requestplugin.TaskError(ingressErr)
		diagnostics.failed(stage, "request_plugin", taskErr, false)
		return nil, taskErr
	}
	if changed {
		if taskErr = middleware.RefreshTaskPluginRequest(c); taskErr != nil {
			diagnostics.failed(stage, "request_decode", taskErr, false)
			return nil, taskErr
		}
	}

	retryParam := &service.RetryParam{
		Ctx:         c,
		TokenGroup:  relayInfo.TokenGroup,
		ModelName:   relayInfo.OriginModelName,
		RequestPath: common.NormalizeRelayPath(c.Request.URL.Path),
		Retry:       common.GetPointer(0),
	}

	for ; retryParam.GetRetry() <= common.RetryTimes; retryParam.IncreaseRetry() {
		relayInfo.RetryIndex = retryParam.GetRetry()
		relayInfo.RuntimeHeadersOverride = nil
		relayInfo.UseRuntimeHeadersOverride = false

		stage = "select_channel"
		if requestErr := c.Request.Context().Err(); requestErr != nil {
			diagnostics.cancelled("before_attempt", retryParam.GetRetry()+1)
			taskErr = service.TaskErrorWrapperLocal(requestErr, "request_cancelled", http.StatusRequestTimeout)
			break
		}
		var channel *model.Channel

		if lockedCh, ok := relayInfo.LockedChannel.(*model.Channel); ok && lockedCh != nil {
			channel = lockedCh
			policy.BeginAttempt(channel, relayInfo.UsingGroup)
			if retryParam.GetRetry() > 0 {
				if setupErr := middleware.SetupContextForSelectedChannel(c, channel, relayInfo.OriginModelName); setupErr != nil {
					taskErr = service.TaskErrorWrapperLocal(setupErr.Err, "setup_locked_channel_failed", http.StatusInternalServerError)
					break
				}
			}
		} else {
			var channelErr *types.NewAPIError
			channel, channelErr = getChannel(c, relayInfo, retryParam)
			if channelErr != nil {
				logger.LogError(c, channelErr.Error())
				taskErr = service.TaskErrorWrapperLocal(channelErr.Err, "get_channel_failed", channelErr.StatusCode)
				break
			}
		}
		diagnostics.attempt(retryParam.GetRetry()+1, channel, relayInfo.LockedChannel != nil)

		service.AppendUsedChannel(c, channel.Id)
		bodyStorage, bodyErr := common.GetBodyStorage(c)
		if bodyErr != nil {
			stage = "read_body"
			if common.IsRequestBodyTooLargeError(bodyErr) || errors.Is(bodyErr, common.ErrRequestBodyTooLarge) {
				taskErr = service.TaskErrorWrapperLocal(bodyErr, "read_request_body_failed", http.StatusRequestEntityTooLarge)
			} else {
				taskErr = service.TaskErrorWrapperLocal(bodyErr, "read_request_body_failed", http.StatusBadRequest)
			}
			break
		}
		c.Request.Body = io.NopCloser(bodyStorage)

		stage = "submit"
		result, taskErr = submit(c, relayInfo)
		if requestErr := c.Request.Context().Err(); requestErr != nil {
			diagnostics.cancelled("after_submit", retryParam.GetRetry()+1)
			taskErr = service.TaskErrorWrapperLocal(requestErr, "request_cancelled", http.StatusRequestTimeout)
			break
		}
		if taskErr == nil {
			diagnostics.attemptSucceeded(retryParam.GetRetry()+1, result)
			break
		}

		taskAPIError := taskSubmissionAPIError(taskErr)
		relayInfo.LastError = taskAPIError
		decision := decideTaskRetry(c, taskErr, common.RetryTimes-retryParam.GetRetry())
		service.RecordPolicyFailure(c, channel.Id, taskAPIError, decision)
		if !taskErr.LocalError {
			processChannelError(c,
				*types.NewChannelError(channel.Id, channel.Type, channel.Name, channel.ChannelInfo.IsMultiKey,
					common.GetContextKeyString(c, constant.ContextKeyChannelKey), channel.GetAutoBan()),
				taskAPIError,
				relayInfo)
		} else if requestplugin.Stopped(taskErr) {
			// A request plugin stopped the attempt; its error log shows what
			// the plugins did.
			service.RecordRelayErrorLog(c, channel.Id, taskReportError(taskErr), relayInfo)
		}

		willRetry := decision.Action == "retry"
		diagnostics.attemptFailed(retryParam.GetRetry()+1, channel, taskErr, willRetry)
		if !willRetry {
			break
		}
	}

	useChannel := c.GetStringSlice("use_channel")
	if len(useChannel) > 1 {
		retryLogStr := common.LogText("retry: %s", strings.Trim(strings.Join(strings.Fields(fmt.Sprint(useChannel)), "->"), "[]"))
		logger.LogInfo(c, retryLogStr)
	}

	if taskErr != nil {
		diagnostics.failed(stage, "task_error", taskErr, false)
		return nil, taskErr
	}
	if result == nil {
		taskErr = service.TaskErrorWrapperLocal(errors.New("task submission returned no result"), "task_submit_failed", http.StatusInternalServerError)
		diagnostics.failed("submit", "missing_result", taskErr, false)
		return nil, taskErr
	}
	if requestErr := c.Request.Context().Err(); requestErr != nil {
		diagnostics.cancelled("before_reserve", retryParam.GetRetry()+1)
		return nil, service.TaskErrorWrapperLocal(requestErr, "request_cancelled", http.StatusRequestTimeout)
	}

	// Reserve any submit-time upward billing adjustment before persistence.
	// This keeps insertion failures fully refundable while ensuring settlement
	// after the barrier normally has a zero positive delta. A relayed event
	// stream is billed even when this reserve fails: settlement then charges
	// past the available quota, as it does for any usage above its reservation.
	if relayInfo.Billing != nil {
		stage = "reserve"
		diagnostics.reserve("reserve_start", result.Quota)
		if reserveErr := relayInfo.Billing.Reserve(result.Quota); reserveErr != nil {
			common.SysError(common.LogText("reserve adjusted task billing error: %s", reserveErr.Error()))
			if !c.Writer.Written() {
				taskErr = service.TaskErrorWrapperLocal(errors.New("insufficient quota for adjusted task cost"), string(types.ErrorCodeInsufficientUserQuota), http.StatusForbidden)
				diagnostics.failed("reserve", "insufficient_quota", taskErr, false)
				return nil, taskErr
			}
		} else {
			diagnostics.reserve("reserve_complete", result.Quota)
		}
	}
	if requestErr := c.Request.Context().Err(); requestErr != nil {
		diagnostics.cancelled("before_insert", retryParam.GetRetry()+1)
		return nil, service.TaskErrorWrapperLocal(requestErr, "request_cancelled", http.StatusRequestTimeout)
	}

	stage = "insert"
	task := model.InitTask(result.Platform, relayInfo)
	task.PrivateData.Execution = service.TaskExecutionSnapshotFromContext(c)
	task.PrivateData.UpstreamTaskID = result.UpstreamTaskID
	task.PrivateData.BillingSource = relayInfo.BillingSource
	task.PrivateData.SubscriptionId = relayInfo.SubscriptionId
	task.PrivateData.TokenId = relayInfo.TokenId
	task.PrivateData.NodeName = common.NodeName
	task.PrivateData.BillingContext = &model.TaskBillingContext{
		ModelPrice:      relayInfo.PriceData.ModelPrice,
		GroupRatio:      relayInfo.PriceData.GroupRatioInfo.GroupRatio,
		ModelRatio:      relayInfo.PriceData.ModelRatio,
		OtherRatios:     relayInfo.PriceData.OtherRatios(),
		OriginModelName: relayInfo.OriginModelName,
		PerCallBilling:  common.StringsContains(constant.TaskPricePatches, relayInfo.OriginModelName) || relayInfo.PriceData.UsePrice,
		TieredSnapshot:  relayInfo.TieredBillingSnapshot,
	}
	task.Quota = result.Quota
	task.Data = result.TaskData
	if len(result.PluginState) > 0 {
		task.PrivateData.PluginState = result.PluginState
	}
	// A request plugin instance that may report the task gets it once, at
	// its final state.
	task.PrivateData.RequestPlugins = requestplugin.TaskReport(c, relayInfo)
	task.Action = relayInfo.Action
	if immediate := result.Immediate; immediate != nil {
		task.Status = model.TaskStatus(immediate.Status)
		task.Progress = immediate.Progress
		if immediate.Status == model.TaskStatusSuccess || immediate.Status == model.TaskStatusFailure {
			task.FinishTime = time.Now().Unix()
		}
		if immediate.Status == model.TaskStatusFailure {
			task.FailReason = immediate.Reason
		}
		if immediate.Url != "" {
			task.PrivateData.ResultURL = immediate.Url
		} else if immediate.Status == model.TaskStatusSuccess {
			task.PrivateData.ResultURL = taskcommon.BuildProxyURL(task.TaskID)
		}
	}
	// The presenter reads the in-memory snapshot. Asynchronous tasks also
	// need it in storage for polling and retrieval.
	var insertOmits []string
	immediateTerminal := result.Immediate != nil && (result.Immediate.Status == model.TaskStatusSuccess || result.Immediate.Status == model.TaskStatusFailure)
	if pluginruntime.DiscardsImmediateResult(c) {
		if immediateTerminal {
			task.PrivateData.ResultDiscarded = true
			insertOmits = append(insertOmits, "data")
		} else if pinned, ok := common.GetContextKeyType[pluginruntime.PinnedRoute](c, pluginruntime.ContextKeyPinnedRoute); ok {
			logger.LogWarn(c, common.LogText("task plugin route %s %s declares retainResult: false but returned an asynchronous result; retaining task %s", pinned.Route.Method, pinned.Route.Path, task.TaskID))
		}
	}
	diagnostics.insertStart(task)
	if insertErr := task.InsertWithContext(c.Request.Context(), insertOmits...); insertErr != nil {
		common.SysError(common.LogText("insert task error: %s", insertErr.Error()))
		taskErr = service.TaskErrorWrapperLocal(errors.New("failed to persist task"), "task_insert_failed", http.StatusInternalServerError)
		diagnostics.failed("insert", "database_error", taskErr, false)
		// The client of a relayed event stream already holds the vendor's
		// work, so it is settled and logged without a task row.
		if c.Writer.Written() {
			if settleErr := service.SettleBilling(c, relayInfo, result.Quota); settleErr != nil {
				common.SysError(common.LogText("settle task billing error: %s", settleErr.Error()))
				return nil, taskErr
			}
			service.LogTaskConsumption(c, relayInfo, task)
		}
		return nil, taskErr
	}
	durable = true
	requestplugin.TaskCreated(c)
	if immediateTerminal {
		// Reported once settled, whatever the settlement did.
		defer requestplugin.ReportTask(task)
	}
	stage = "settle"
	diagnostics.durable(task)
	diagnostics.settleStart(task, result.Quota)

	if settleErr := service.SettleBilling(c, relayInfo, result.Quota); settleErr != nil {
		common.SysError(common.LogText("settle task billing error: %s", settleErr.Error()))
		taskErr = service.TaskErrorWrapperLocal(errors.New("failed to settle task billing"), "task_billing_settlement_failed", http.StatusInternalServerError)
		diagnostics.failed("settle", "billing_error", taskErr, true)
		return nil, taskErr
	}
	perfmetrics.RecordImmediateTaskResult(relayInfo, result.Immediate)
	if task.Status != model.TaskStatusFailure {
		service.MarkRequestPolicySuccess(c, nil)
	} else {
		policy.AddEvent(service.PolicyEvent{Decision: service.PolicyDecision{Action: "stop", Reason: "task_failed", Source: "upstream"}})
	}
	service.LogTaskConsumption(c, relayInfo, task)
	diagnostics.complete(task, result.Quota)

	return &taskSubmissionOutcome{Result: result, Task: task, RelayInfo: relayInfo}, nil
}

func presentTaskSubmission(c *gin.Context, outcome *taskSubmissionOutcome) {
	diagnostics := newTaskPluginSubmitDiagnostics(c)
	// A native route that relayed the vendor's event stream has answered.
	if c.Writer.Written() {
		diagnostics.present(outcome.Task, "native_stream")
		return
	}
	otherRatios := outcome.RelayInfo.PriceData.OtherRatios()
	if otherRatios == nil {
		otherRatios = map[string]float64{}
	}
	if ratiosJSON, err := common.Marshal(otherRatios); err == nil {
		c.Header("X-New-Api-Other-Ratios", string(ratiosJSON))
	}
	if pinnedValue, exists := c.Get(pluginruntime.ContextKeyPinnedRoute); exists {
		if pinned, ok := pinnedValue.(pluginruntime.PinnedRoute); ok && pinned.Plugin != nil && pinned.Route.Render != "" {
			view, err := service.BuildTaskPluginView(outcome.Task)
			requestValue, _ := c.Get(pluginruntime.ContextKeyRouteRequest)
			requestContext, _ := requestValue.(pluginruntime.RouteRequestContext)
			if err == nil {
				viewValue, valueErr := taskPluginProtocolJSONValue(view)
				if valueErr == nil {
					if body, callErr := pinned.Plugin.Engine.CallPath(c.Request.Context(), "native", []string{pinned.Route.Render}, requestContext.JSValue(), viewValue); callErr == nil {
						if replyErr := middleware.WriteNativeReply(c, http.StatusOK, body); replyErr == nil {
							diagnostics.present(outcome.Task, "native_presenter")
							return
						} else {
							logger.LogError(c, common.LogText("task plugin native submit presenter failed: %s", replyErr.Error()))
						}
					} else {
						logger.LogError(c, common.LogText("task plugin native submit presenter failed: %s", callErr.Error()))
					}
				} else {
					logger.LogError(c, common.LogText("encode task plugin native submit view failed: %s", valueErr.Error()))
				}
			} else {
				logger.LogError(c, common.LogText("build task plugin native submit view failed: %s", err.Error()))
			}
		}
	}
	if pinnedValue, exists := c.Get(pluginruntime.ContextKeyPinnedEndpoint); exists {
		if pinned, ok := pinnedValue.(pluginruntime.PinnedEndpoint); ok && pinned.Protocol == "openai_video" && pinned.Operation.Name == "create" {
			diagnostics.present(outcome.Task, "openai_video_create")
			c.JSON(http.StatusOK, outcome.Task.ToOpenAIVideo())
			return
		}
	}
	createdAt := outcome.Task.CreatedAt
	if createdAt == 0 {
		createdAt = outcome.Task.SubmitTime
	}
	diagnostics.present(outcome.Task, "host_fallback")
	c.JSON(http.StatusOK, map[string]any{
		"id":         outcome.Task.TaskID,
		"task_id":    outcome.Task.TaskID,
		"status":     "queued",
		"model":      outcome.RelayInfo.OriginModelName,
		"created_at": createdAt,
	})
}

func respondTaskSubmissionError(c *gin.Context, taskErr *taskdto.TaskError) {
	service.RecordRequestPolicyTermination(c, taskSubmissionAPIError(taskErr))
	newTaskPluginSubmitDiagnostics(c).presentError(taskErr)
	// The client of a relayed event stream already has the vendor's events,
	// including any error event; nothing can follow them.
	if c.Writer.Written() {
		return
	}
	if middleware.RespondTaskPluginError(c, taskErr) {
		return
	}
	respondTaskError(c, taskErr)
}

// respondTaskError 统一输出 Task 错误响应（含 429 限流提示改写）
func respondTaskError(c *gin.Context, taskErr *taskdto.TaskError) {
	public := *taskErr
	public.Message = common.PublicErrorText(taskErr.Message)
	if taskErr.StatusCode == http.StatusTooManyRequests {
		public.Message = i18n.T(c, i18n.MsgRelayGroupUpstreamSaturated)
	}
	c.JSON(public.StatusCode, &public)
}

// taskSubmissionAPIError adapts a task error for the shared relay error paths.
// TaskError.Error is nil for many local rejections, so fall back to the message.
func taskSubmissionAPIError(taskErr *taskdto.TaskError) *types.NewAPIError {
	err := taskErr.Error
	if err == nil {
		err = errors.New(taskErr.Message)
	}
	return types.NewOpenAIError(err, types.ErrorCodeBadResponseStatusCode, taskErr.StatusCode)
}

// decideTaskRetry is the single retry decision for task submissions. The
// reason is recorded in the request policy decision events of the log details.
func decideTaskRetry(c *gin.Context, taskErr *taskdto.TaskError, retryTimes int) service.PolicyDecision {
	stop := service.PolicyDecision{Action: "stop", Source: "system"}
	retry := service.PolicyDecision{Action: "retry", Reason: "retry_status_matched", Source: "system"}
	switch {
	case taskErr == nil:
		stop.Reason = "request_completed"
	case taskErr.NoRetry:
		stop.Reason = "task_accepted"
	case requestplugin.Stopped(taskErr):
		stop.Reason, stop.Source = "local_rejection", "plugin"
	case service.ShouldSkipRetryAfterChannelAffinityFailure(c):
		stop.Reason, stop.Source = "strict_session", "session_rule"
		if source := service.RequestPolicy(c).SessionModeSource; source != "" {
			stop.Source = source
		}
	case retryTimes <= 0:
		stop.Reason, stop.Source = "attempt_budget_exhausted", "global"
	case service.GetChannelConstraints(c).SuppressesRetry():
		stop.Reason, stop.Source = "pinned_channel", "channel_constraint"
	case taskErr.StatusCode == http.StatusTooManyRequests, taskErr.StatusCode == 307:
		return retry
	case taskErr.StatusCode/100 == 5:
		// 超时不重试
		if operation_setting.IsAlwaysSkipRetryStatusCode(taskErr.StatusCode) {
			stop.Reason = "system_retry_exclusion"
			break
		}
		return retry
	case taskErr.StatusCode == http.StatusBadRequest, taskErr.StatusCode == 408:
		// azure处理超时不重试
		stop.Reason = "status_not_retryable"
	case taskErr.LocalError:
		stop.Reason = "local_rejection"
	case taskErr.StatusCode/100 == 2:
		stop.Reason = "system_retry_exclusion"
	default:
		return retry
	}
	return stop
}
