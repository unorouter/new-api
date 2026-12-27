package middleware

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/notify"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"
	hosttypes "github.com/QuantumNous/new-api/types"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
)

type ModelRequest struct {
	Model  string          `json:"model"`
	Group  string          `json:"group,omitempty"`
	Tools  json.RawMessage `json:"tools,omitempty"`
	Stream *bool           `json:"stream,omitempty"`
}

func Distribute() func(c *gin.Context) {
	return func(c *gin.Context) {
		var channel *model.Channel
		defer func() {
			if c.Writer.Status() >= 400 {
				service.RecordRequestPolicyTermination(c, types.NewErrorWithStatusCode(errors.New("request rejected"), types.ErrorCodeInvalidRequest, c.Writer.Status(), types.ErrOptionWithSkipRetry()))
			}
		}()
		requestPath := common.NormalizeRelayPath(c.Request.URL.Path)
		constraints := service.GetChannelConstraints(c)
		constraints.AddFilter(taskdto.ChannelFilter{
			Kind:        taskdto.FilterRequestPath,
			RequestPath: requestPath,
		})
		service.AppendTaskPluginIdentityFilter(c, c.GetString("expected_task_plugin_key"))
		modelRequest, shouldSelectChannel, err := getModelRequest(c)
		if err != nil {
			abortWithOpenAiMessage(c, invalidRequestStatus(err), i18n.T(c, i18n.MsgDistributorInvalidRequest, map[string]any{"Error": err.Error()}))
			return
		}
		// detect request capabilities for capability-aware routing
		detectRequestCapabilities(c, modelRequest)

		// The token's model allow-list applies before any channel pin: a pinned
		// channel used to skip it, so an admin-owned token with a model list
		// (the guest key) reached any model by appending "-<channelId>" to the key
		// (2026-09-07, from Tor).
		if !tokenModelAllowed(c, modelRequest.Model) {
			return
		}
		pin, pinFound, overridden := constraints.ResolvedPin()
		// A key's per-model pin resolves further down, and the consent scope follows it.
		if pinFound || !shouldSelectChannel {
			if refusal := ConsentRefusal(c, modelRequest.Model); refusal != nil {
				abortWithOpenAiError(c, http.StatusForbidden, refusal.Message, refusal.Code, refusal.Param)
				return
			}
		}

		if pinFound {
			for _, lost := range overridden {
				logger.LogWarn(c, fmt.Sprintf(
					"channel pin overridden: winning_source=%s winning_channel_id=%d overridden_source=%s overridden_channel_id=%d",
					pin.Source, pin.ChannelId, lost.Source, lost.ChannelId,
				))
			}
			channel, err = model.CacheGetChannel(pin.ChannelId)
			if err != nil {
				if pin.Source == taskdto.PinSourceOriginTask {
					abortWithOpenAiMessage(c, http.StatusBadRequest, "origin_task_channel_disabled", types.ErrorCode("origin_task_channel_disabled"))
				} else {
					abortWithOpenAiMessage(c, http.StatusBadRequest, i18n.T(c, i18n.MsgDistributorInvalidChannelId))
				}
				return
			}
			if channel.Status != common.ChannelStatusEnabled {
				if pin.Source == taskdto.PinSourceOriginTask {
					abortWithOpenAiMessage(c, http.StatusBadRequest, "origin_task_channel_disabled", types.ErrorCode("origin_task_channel_disabled"))
				} else {
					abortWithOpenAiMessage(c, http.StatusForbidden, i18n.T(c, i18n.MsgDistributorChannelDisabled))
				}
				return
			}
			if ok, kind := model.ChannelSatisfiesFilters(channel, modelRequest.Model, constraints.Filters); !ok {
				if kind == taskdto.FilterTaskPluginIdentity {
					logTaskPluginChannelDecision(c, channel, modelRequest.Model, "channel_rejected", "identity_mismatch")
				}
				abortWithOpenAiMessage(c, http.StatusBadRequest, i18n.T(c, i18n.MsgDistributorNoAvailableChannel, map[string]any{"Group": common.GetContextKeyString(c, constant.ContextKeyUsingGroup), "Model": modelRequest.Model}), types.ErrorCode(kind))
				return
			}
		} else {
			// Select a channel for the user
			if shouldSelectChannel {
				if modelRequest.Model == "" {
					abortWithOpenAiMessage(c, http.StatusBadRequest, i18n.T(c, i18n.MsgDistributorModelNameRequired))
					return
				}
				usingGroup, refusal := resolveRequestGroup(c, modelRequest.Model)
				if refusal != nil {
					if refusal.status == http.StatusServiceUnavailable && freeAutoWithoutLane(c, modelRequest.Model) {
						return
					}
					if refusal.code != "" {
						abortWithOpenAiMessage(c, refusal.status, refusal.message, refusal.code)
					} else {
						abortWithOpenAiMessage(c, refusal.status, refusal.message)
					}
					return
				}
				// check path is /pg/chat/completions
				if strings.HasPrefix(c.Request.URL.Path, "/pg/chat/completions") {
					playgroundRequest := &dto.PlayGroundRequest{}
					err = common.UnmarshalBodyReusable(c, playgroundRequest)
					if err != nil {
						abortWithOpenAiMessage(c, http.StatusBadRequest, i18n.T(c, i18n.MsgDistributorInvalidPlayground, map[string]any{"Error": err.Error()}))
						return
					}
					if playgroundRequest.Group != "" {
						if !service.GroupInUserUsableGroups(usingGroup, playgroundRequest.Group) && playgroundRequest.Group != usingGroup {
							abortWithOpenAiMessage(c, http.StatusForbidden, i18n.T(c, i18n.MsgDistributorGroupAccessDenied))
							return
						}
						usingGroup = playgroundRequest.Group
						common.SetContextKey(c, constant.ContextKeyUsingGroup, usingGroup)
					}
				}

				if refusal := ConsentRefusal(c, modelRequest.Model); refusal != nil {
					abortWithOpenAiError(c, http.StatusForbidden, refusal.Message, refusal.Code, refusal.Param)
					return
				}
				if preferredChannelID, found := service.GetPreferredChannelByAffinity(c, modelRequest.Model, usingGroup); found {
					affinityUsable := false
					preferred, err := model.CacheGetChannel(preferredChannelID)
					affinitySatisfied := false
					// A session sticks to a lane for its prompt cache, not through a fault:
					// a lane that is cooling down just failed someone, and holding the
					// session there costs a first byte timeout every turn until it recovers.
					// Letting go re-sticks the session to whichever lane answers next.
					if err == nil && preferred != nil && preferred.Status == common.ChannelStatusEnabled &&
						!service.LaneCooled(preferred.Id) && !service.HostCooled(service.UpstreamHostOf(preferred.GetBaseURL())) &&
						!service.HostStallingFor(c.GetInt("id"), service.UpstreamHostOf(preferred.GetBaseURL())) {
						affinitySatisfied, _ = model.ChannelSatisfiesFilters(preferred, modelRequest.Model, constraints.Filters)
					}
					if affinitySatisfied {
						if usingGroup == "auto" || service.IsCompositeTokenGroup(usingGroup) {
							userGroup := common.GetContextKeyString(c, constant.ContextKeyUserGroup)
							autoGroups := service.GetTokenAutoGroups(c, userGroup, usingGroup)
							for _, g := range autoGroups {
								if model.IsChannelEnabledForGroupModel(g, modelRequest.Model, preferred.Id) && !service.LaneExceedsTokenPriceCap(c, g, modelRequest.Model) {
									common.SetContextKey(c, constant.ContextKeyAutoGroup, g)
									channel = preferred
									affinityUsable = true
									service.MarkChannelAffinityUsed(c, g, preferred.Id)
									break
								}
							}
						} else if model.IsChannelEnabledForGroupModel(usingGroup, modelRequest.Model, preferred.Id) && !service.LaneExceedsTokenPriceCap(c, usingGroup, modelRequest.Model) {
							channel = preferred
							affinityUsable = true
							service.MarkChannelAffinityUsed(c, usingGroup, preferred.Id)
						}
					}
					if !affinityUsable && !service.ShouldKeepChannelAffinityOnChannelDisabled() {
						service.ClearCurrentChannelAffinityCache(c)
					}
					if !affinityUsable && service.RequestPolicy(c).SessionMode == "strict" {
						abortWithOpenAiMessage(c, http.StatusServiceUnavailable, "strict_session_binding_unavailable", types.ErrorCodeGetChannelFailed)
						return
					}
				}

				if channel == nil {
					// build capability skip set to avoid channels that strip required features
					capSkip := model.GetCapabilitySkipSet(
						usingGroup, modelRequest.Model,
						common.GetContextKeyBool(c, constant.ContextKeyRequestNeedsTools),
						common.GetContextKeyBool(c, constant.ContextKeyRequestNeedsStreaming),
						common.GetContextKeyBool(c, constant.ContextKeyRequestNeedsHTTP),
					)

					retryParam := &service.RetryParam{
						Ctx:         c,
						ModelName:   modelRequest.Model,
						TokenGroup:  usingGroup,
						RequestPath: c.Request.URL.Path,
						Retry:       common.GetPointer(0),
					}
					channel, _, err = service.CacheGetRandomSatisfiedChannel(retryParam, capSkip)

					// fallback: if no capable channel found, retry without the filter.
					// The capability-filtered pass advanced ContextKeyAutoGroupIndex past
					// the end of the auto-group list while exhausting candidates, so reset
					// the auto-group iteration state before retrying or the second call
					// would start past the end and find nothing.
					if channel == nil && len(capSkip) > 0 {
						common.SetContextKey(c, constant.ContextKeyAutoGroupIndex, 0)
						common.SetContextKey(c, constant.ContextKeyAutoGroupRetryIndex, 0)
						retryParam.SetRetry(0)
						channel, _, err = service.CacheGetRandomSatisfiedChannel(retryParam)
					}

					if err != nil || channel == nil {
						if freeAutoWithoutLane(c, modelRequest.Model) {
							return
						}
						if msg, capped := service.TokenPriceCapMessage(c, modelRequest.Model); capped {
							abortWithOpenAiMessage(c, http.StatusPaymentRequired, msg, types.ErrorCodeGetChannelFailed)
							return
						}
						// A pinned token whose groups are all down gets a targeted error
						// when the model is still served elsewhere - the OVERRIDE is the
						// lockout, not the platform. Pins come as a per-model GroupMapping
						// (flag) or a plain token.group set to a specific group (never
						// flagged, which left real pin lockouts wearing the generic
						// "all providers busy" message).
						pinUserGroup := common.GetContextKeyString(c, constant.ContextKeyUserGroup)
						tokenPinned := common.GetContextKeyBool(c, constant.ContextKeyTokenGroupMappingApplied) ||
							(usingGroup != "" && usingGroup != "auto" && usingGroup != "default" && usingGroup != pinUserGroup)
						if tokenPinned &&
							model.HasEnabledChannelForModelOutsideGroups(modelRequest.Model, service.ParseTokenGroups(usingGroup)) {
							abortWithOpenAiMessage(c, http.StatusServiceUnavailable, fmt.Sprintf("This API key is pinned to a billing group that currently has no available provider for %q - the model itself is online and served by other groups. This is a problem with the key, not the model: open your token settings and set its group to \"auto\" (or delete the pin), then retry.", modelRequest.Model), types.ErrorCodeGetChannelFailed)
							return
						}
						if blocked := service.RequestBlockedGroups(c); len(blocked) > 0 && model.ModelHasAnyChannel(modelRequest.Model) {
							abortWithOpenAiMessage(c, http.StatusServiceUnavailable, fmt.Sprintf("No provider for %q is available right now outside the groups this API key blocks for it (%s). Unblock a group in your key settings, or try again in a little while.", modelRequest.Model, strings.Join(blocked, ", ")), types.ErrorCodeGetChannelFailed)
							return
						}
						// A name that differs from a served model only in separators
						// ("claude-opus-4-6" for "claude-opus-4.6") is a typo we can fix
						// rather than reject: resolve it and select again. Only an
						// unambiguous match resolves, so a real typo still 404s.
						if !model.ModelHasAnyChannel(modelRequest.Model) {
							if resolved, ok := model.ResolveModelNameVariant(modelRequest.Model); ok {
								modelRequest.Model = resolved
								retryParam.ModelName = resolved
								retryParam.SetRetry(0)
								common.SetContextKey(c, constant.ContextKeyAutoGroupIndex, 0)
								common.SetContextKey(c, constant.ContextKeyAutoGroupRetryIndex, 0)
								channel, _, err = service.CacheGetRandomSatisfiedChannel(retryParam)
							}
						}
					}
					if err != nil || channel == nil {
						// distinguish a model that exists but has all channels disabled
						// (e.g. auto-disabled on rate limit) from a model that is unknown.
						if model.ModelHasAnyChannel(modelRequest.Model) {
							msg := fmt.Sprintf("All providers for model %q are busy right now (they hit their rate limit). This is not a spelling error. Please try again in a little while, or switch to another model.", modelRequest.Model)
							if notify.IsFreeModel(modelRequest.Model) {
								if suggestion := service.FreeCapacitySuggestion(c, modelRequest.Model); suggestion != "" {
									msg += " " + suggestion
								}
							}
							abortWithOpenAiMessage(c, http.StatusServiceUnavailable, msg, types.ErrorCodeGetChannelFailed)
						} else {
							// 404, not 503: an unknown model name is the caller's to fix, and
							// clients (our model tester included) treat 5xx as "retry later"
							// and never surface the typo.
							abortWithOpenAiMessage(c, http.StatusNotFound, fmt.Sprintf("Model %q is not offered here. Check the model name for typos, or switch to a model from our supported list.", modelRequest.Model), types.ErrorCodeModelNotFound)
						}
						return
					}
				}
			}
		}
		if channel != nil {
			if ok, kind := model.ChannelSatisfiesFilters(channel, modelRequest.Model, constraints.Filters); !ok {
				if kind == taskdto.FilterTaskPluginIdentity {
					logTaskPluginChannelDecision(c, channel, modelRequest.Model, "channel_rejected", "identity_mismatch")
				}
				abortWithOpenAiMessage(c, http.StatusServiceUnavailable, noAvailableChannelMessage(c, common.GetContextKeyString(c, constant.ContextKeyUsingGroup), modelRequest.Model), types.ErrorCodeModelNotFound)
				return
			}
		}
		common.SetContextKey(c, constant.ContextKeyRequestStartTime, time.Now())
		SetupContextForSelectedChannel(c, channel, modelRequest.Model)
		c.Next()
		if channel != nil && c.Writer != nil && c.Writer.Status() < http.StatusBadRequest {
			service.RecordChannelAffinity(c, channel.Id)
		}
	}
}

const headerGroupForbiddenMessage = "No permission to access this group"

type groupRefusal struct {
	status  int
	message string
	code    types.ErrorCode
}

// resolveRequestGroup applies the key's per model group pin and the X-Group header for modelName.
func resolveRequestGroup(c *gin.Context, modelName string) (string, *groupRefusal) {
	usingGroup := common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
	var blocked []string
	// Per-model group override from the token's mapping: resolves to a
	// comma-separated scoped-auto group the channel-select engine already
	// handles. Unmapped models keep the base (usually auto) behavior; an
	// explicit X-Group header below still wins.
	if mappingJSON := common.GetContextKeyString(c, constant.ContextKeyTokenGroupMapping); mappingJSON != "" {
		mapping := service.ParseTokenGroupMapping(mappingJSON)
		accountGroup := common.GetContextKeyString(c, constant.ContextKeyUserGroup)
		// Resolved at most once per request and shared by both lookups:
		// expanding a price band is a sequential scan over abilities (the
		// primary key leads with group, so a model filter cannot use it),
		// and only an entry that actually sets a band ever calls this.
		var candidates []string
		var candidatesLoaded bool
		candidatesFor := func(modelName string) func() []string {
			return func() []string {
				if candidatesLoaded {
					return candidates
				}
				candidatesLoaded = true
				groups, err := model.GroupsServingModel(modelName)
				if err != nil {
					common.SysError("failed to load groups serving model " + modelName + ": " + err.Error())
					return nil
				}
				candidates = groups
				return candidates
			}
		}
		matchName := ratio_setting.FormatMatchingModelName(modelName)
		mappedGroup, mappedOrdered := service.ResolveTokenPinForModel(mapping, accountGroup, modelName, "", candidatesFor(modelName))
		if mappedGroup == "" {
			mappedGroup, mappedOrdered = service.ResolveTokenPinForModel(mapping, accountGroup, matchName, "", candidatesFor(matchName))
		}
		// A catalog-hidden preview name is the same model the key pinned under its
		// public name: SillyTavern still sends gemini-3.1-pro-preview while the pin
		// picker only offers gemini-3.1-pro, so the pin silently fell through.
		publicName := ""
		if model_setting.IsCatalogHiddenModel(modelName) {
			publicName = strings.Replace(modelName, "-preview", "", 1)
		}
		if mappedGroup == "" && publicName != "" {
			mappedGroup, mappedOrdered = service.ResolveTokenPinForModel(mapping, accountGroup, publicName, "", candidatesFor(modelName))
		}
		// The pin must follow the name routing serves: x@temperature:1, x-thinking
		// and a case or separator variant are all served as x, so they get x's pin.
		servedName := ratio_setting.RoutingMatchModelName(modelName)
		if variant, ok := model.ResolveModelNameVariant(servedName); ok {
			servedName = variant
		}
		if servedName == modelName || servedName == matchName {
			servedName = ""
		}
		if mappedGroup == "" && servedName != "" {
			mappedGroup, mappedOrdered = service.ResolveTokenPinForModel(mapping, accountGroup, servedName, "", candidatesFor(servedName))
		}
		blocked = service.TokenBlockedGroupsForModel(mapping, modelName, matchName, publicName, servedName)
		if mappedGroup != "" {
			usingGroup = mappedGroup
			common.SetContextKey(c, constant.ContextKeyUsingGroup, mappedGroup)
			common.SetContextKey(c, constant.ContextKeyTokenGroup, mappedGroup)
			common.SetContextKey(c, constant.ContextKeyTokenGroupMappingApplied, true)
			common.SetContextKey(c, constant.ContextKeyTokenGroupOrdered, mappedOrdered)
		} else if service.TokenPinsModel(mapping, modelName) ||
			service.TokenPinsModel(mapping, matchName) ||
			(publicName != "" && service.TokenPinsModel(mapping, publicName)) ||
			(servedName != "" && service.TokenPinsModel(mapping, servedName)) {
			// Nothing the pin allows is enabled right now. Falling through here
			// dropped the pin and billed the caller on the open chain, so a price
			// ceiling stopped existing exactly when every lane under it went down.
			return usingGroup, &groupRefusal{http.StatusServiceUnavailable,
				fmt.Sprintf("No provider for \"%s\" is available within the limits pinned on this API key right now. The model is served by other providers outside those limits. Widen or clear the pin in your key settings, or wait for the pinned providers to come back.", modelName),
				types.ErrorCodeGetChannelFailed}
		}
	}
	// per-request group override via header (any relay path).
	// Authorize against the user's ACCOUNT group (ContextKeyUserGroup),
	// not usingGroup: the latter is the token-effective group (often
	// "auto" or a token-pinned group), so the user's special-group
	// grants would be missed.
	if headerGroup := c.GetHeader("X-Group"); headerGroup != "" {
		userGroup := common.GetContextKeyString(c, constant.ContextKeyUserGroup)
		if headerGroup != usingGroup &&
			headerGroup != "auto" &&
			!service.GroupInUserUsableGroups(userGroup, headerGroup) {
			return usingGroup, &groupRefusal{status: http.StatusForbidden, message: headerGroupForbiddenMessage}
		}
		usingGroup = headerGroup
		common.SetContextKey(c, constant.ContextKeyUsingGroup, usingGroup)
		// The channel-select retry pool (RetryParam.TokenGroup) reads
		// ContextKeyTokenGroup, not usingGroup. Without this, a header
		// pin selected the first channel correctly but a forced retry
		// (e.g. a per-upstream moderation 400 that fails over) fell back
		// to the token's auto group and served an out-of-pin channel
		// (pinned to one relay, rejected, retried onto another). Mirror
		// the per-model GroupMapping pin: scope BOTH keys to the header.
		common.SetContextKey(c, constant.ContextKeyTokenGroup, usingGroup)
		common.SetContextKey(c, constant.ContextKeyTokenGroupMappingApplied, true)
		common.SetContextKey(c, constant.ContextKeyTokenGroupOrdered, false)
	}
	// Set on every call, free-auto resolves several models on one request.
	common.SetContextKey(c, constant.ContextKeyTokenBlockedGroups, blocked)
	if !service.IsCompositeTokenGroup(usingGroup) && slices.Contains(blocked, usingGroup) {
		return usingGroup, &groupRefusal{status: http.StatusForbidden,
			message: fmt.Sprintf("This API key blocks the group \"%s\" for \"%s\". Unblock it in your key settings or route the request to another group.", usingGroup, modelName)}
	}
	return usingGroup, nil
}

// noAvailableChannelMessage explains a 503 for a task-plugin-claimed model.
// The response tells the caller the model is plugin-claimed without naming the
// plugin; the candidate plugin keys go to the server log under the request id.
func noAvailableChannelMessage(c *gin.Context, group, modelName string) string {
	value, exists := c.Get(jsplugin.ContextKeyPinnedPlugin)
	pinned, ok := value.(jsplugin.PinnedPlugin)
	if exists && ok && pinned.Plugin != nil {
		keys := []string{pinned.Plugin.Meta.Key}
		if _, candidates := pinnedCandidatePlugins(c); len(candidates) > 0 {
			keys = nil
			for _, candidate := range candidates {
				if candidate != nil {
					keys = append(keys, candidate.Meta.Key)
				}
			}
		}
		logger.LogWarn(c, common.LogText("task_plugin subsystem=distribution event=no_available_channel group=%q model=%q plugins=%q reason=no_eligible_channel", group, modelName, strings.Join(keys, ",")))
		return i18n.T(c, i18n.MsgDistributorNoAvailableChannelTaskPlugin, map[string]any{"Group": group, "Model": modelName})
	}
	return i18n.T(c, i18n.MsgDistributorNoAvailableChannel, map[string]any{"Group": group, "Model": modelName})
}

func channelMatchesExpectedTaskPlugin(c *gin.Context, channel *model.Channel, expected string) bool {
	if channel == nil {
		return false
	}
	if c != nil {
		if _, matched := pinnedEndpointCandidateForChannel(c, channel, expected); matched {
			return true
		}
	}
	if expected == "" {
		return channel.Type != constant.ChannelTypeTaskPlugin
	}
	if channel.Type == constant.ChannelTypeTaskPlugin || channel.Type == constant.ChannelTypeNewAPI {
		return channel.GetSetting().BindsTaskPlugin(expected)
	}

	if c == nil {
		return false
	}
	value, exists := c.Get(jsplugin.ContextKeyPinnedPlugin)
	pinned, ok := value.(jsplugin.PinnedPlugin)
	if !exists || !ok || pinned.Generation == nil || pinned.Plugin == nil || pinned.Plugin.Meta.Key != expected {
		return false
	}
	return slices.Contains(pinned.Plugin.Meta.ChannelTypes, channel.Type)
}

// pinnedCandidatePlugins returns the plugins a pinned shared host endpoint, or
// a native route several plugins declare, may execute, in ascending key order.
func pinnedCandidatePlugins(c *gin.Context) (*jsplugin.RoutingGeneration, []*jsplugin.LoadedPlugin) {
	if value, exists := c.Get(jsplugin.ContextKeyPinnedEndpoint); exists {
		pinned, ok := value.(jsplugin.PinnedEndpoint)
		if !ok || pinned.Generation == nil || pinned.Plugin == nil {
			return nil, nil
		}
		if len(pinned.Candidates) == 0 {
			return pinned.Generation, []*jsplugin.LoadedPlugin{pinned.Plugin}
		}
		plugins := make([]*jsplugin.LoadedPlugin, 0, len(pinned.Candidates))
		for _, candidate := range pinned.Candidates {
			plugins = append(plugins, candidate.Plugin)
		}
		return pinned.Generation, plugins
	}
	if value, exists := c.Get(jsplugin.ContextKeyPinnedRoute); exists {
		pinned, ok := value.(jsplugin.PinnedRoute)
		if !ok || pinned.Generation == nil || len(pinned.Candidates) < 2 {
			return nil, nil
		}
		plugins := make([]*jsplugin.LoadedPlugin, 0, len(pinned.Candidates))
		for _, candidate := range pinned.Candidates {
			plugins = append(plugins, candidate.Plugin)
		}
		return pinned.Generation, plugins
	}
	return nil, nil
}

// pinnedEndpointCandidateForChannel returns the index, among
// pinnedCandidatePlugins, of the candidate that executes on channel.
func pinnedEndpointCandidateForChannel(c *gin.Context, channel *model.Channel, expected string) (int, bool) {
	if c == nil || channel == nil || expected == "" {
		return -1, false
	}
	generation, candidates := pinnedCandidatePlugins(c)
	if generation == nil {
		return -1, false
	}
	expectedOwned := false
	selected := -1
	setting := channel.GetSetting()
	for index, candidate := range candidates {
		if candidate == nil {
			continue
		}
		if candidate.Meta.Key == expected {
			expectedOwned = true
		}
		// A New API channel may bind several candidates, and a built-in
		// channel type may be declared by several. The first candidate in
		// generation order that the channel serves executes, so the billing
		// provider depends only on the channel and the request, never on
		// which channels an earlier retry attempt happened to try.
		if selected >= 0 {
			continue
		}
		if channel.Type == constant.ChannelTypeTaskPlugin || channel.Type == constant.ChannelTypeNewAPI {
			if setting.BindsTaskPlugin(candidate.Meta.Key) {
				selected = index
			}
			continue
		}
		if slices.Contains(candidate.Meta.ChannelTypes, channel.Type) {
			selected = index
		}
	}
	return selected, expectedOwned && selected >= 0
}

// getModelFromRequest 从请求中读取模型信息
// 根据 Content-Type 自动处理：
// - application/json
// - application/x-www-form-urlencoded
// - multipart/form-data
func getModelFromRequest(c *gin.Context) (*ModelRequest, error) {
	if cached, exists := c.Get(contextKeyTaskPluginEndpointModel); exists {
		if modelRequest, ok := cached.(ModelRequest); ok {
			cachedRequest := modelRequest
			return &cachedRequest, nil
		}
	}
	if strings.HasPrefix(c.Request.Header.Get("Content-Type"), "application/json") {
		return getModelFromJSONBody(c)
	}

	var modelRequest ModelRequest
	err := common.UnmarshalBodyReusable(c, &modelRequest)
	if err != nil {
		return nil, err
	}
	return &modelRequest, nil
}

func getModelFromJSONBody(c *gin.Context) (*ModelRequest, error) {
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return nil, err
	}
	var keys jsonModelKeyCounter
	if storage.IsDisk() {
		reader, err := storage.NewReader()
		if err != nil {
			return nil, err
		}
		defer reader.Close()
		valid, err := ojson.ValidReader(io.TeeReader(reader, &keys))
		if err != nil {
			return nil, err
		}
		if !valid {
			return nil, errors.New("invalid JSON request body")
		}
	} else {
		requestBody, err := storage.Bytes()
		if err != nil {
			return nil, err
		}
		if !ojson.ValidBytes(requestBody) {
			return nil, errors.New("invalid JSON request body")
		}
		_, _ = keys.Write(requestBody)
	}
	if keys.count > 1 {
		return nil, errors.New("model must be provided once")
	}
	values, err := common.ReadBodyJSONFields(storage, "model", "group")
	if err != nil {
		return nil, err
	}
	model, err := getJSONStringValue(values[0], "model")
	if err != nil {
		return nil, err
	}
	group, err := getJSONStringValue(values[1], "group")
	if err != nil {
		return nil, err
	}

	if _, seekErr := storage.Seek(0, io.SeekStart); seekErr != nil {
		return nil, seekErr
	}
	c.Request.Body = io.NopCloser(storage)

	return &ModelRequest{
		Model: model,
		Group: group,
	}, nil
}

// jsonModelKeyCounter counts top-level model keys, in any letter case since
// Go's decoder matches "Model" to the model field, while JSON validation reads
// the body. An escaped spelling of "model" occupies at most 32 bytes with quotes.
type jsonModelKeyCounter struct {
	depth        int
	rootObject   bool
	inString     bool
	escaped      bool
	expectingKey bool
	isKey        bool
	key          [32]byte
	keyLen       int
	count        int
}

func (c *jsonModelKeyCounter) Write(data []byte) (int, error) {
	for _, current := range data {
		if c.inString {
			if c.isKey {
				if c.keyLen < len(c.key) {
					c.key[c.keyLen] = current
				}
				c.keyLen++
			}
			if c.escaped {
				c.escaped = false
				continue
			}
			if current == '\\' {
				c.escaped = true
				continue
			}
			if current != '"' {
				continue
			}
			c.inString = false
			if c.isKey {
				var key string
				if c.keyLen <= len(c.key) && common.Unmarshal(c.key[:c.keyLen], &key) == nil && strings.EqualFold(key, "model") {
					c.count++
				}
				c.expectingKey = false
				c.isKey = false
			}
			continue
		}
		switch current {
		case '"':
			c.inString = true
			c.isKey = c.rootObject && c.depth == 1 && c.expectingKey
			if c.isKey {
				c.key[0], c.keyLen = '"', 1
			}
		case '{':
			c.depth++
			if c.depth == 1 {
				c.rootObject, c.expectingKey = true, true
			}
		case '[':
			c.depth++
		case '}', ']':
			c.depth--
		case ',':
			if c.depth == 1 {
				c.expectingKey = true
			}
		}
	}
	return len(data), nil
}

func getJSONStringValue(result ojson.Result, field string) (string, error) {
	if !result.Exists() || result.Type == ojson.Null {
		return "", nil
	}
	if result.Type != ojson.String {
		return "", fmt.Errorf("field %s must be a string", field)
	}
	return result.String(), nil
}

func getModelRequest(c *gin.Context) (*ModelRequest, bool, error) {
	var modelRequest ModelRequest
	shouldSelectChannel := true
	var err error
	if modelName := c.GetString("resolved_task_model"); modelName != "" {
		modelRequest.Model = modelName
	} else if strings.Contains(c.Request.URL.Path, "/mj/") {
		relayMode := relayconstant.Path2RelayModeMidjourney(c.Request.URL.Path)
		if relayMode == relayconstant.RelayModeMidjourneyTaskFetch ||
			relayMode == relayconstant.RelayModeMidjourneyTaskFetchByCondition ||
			relayMode == relayconstant.RelayModeMidjourneyNotify ||
			relayMode == relayconstant.RelayModeMidjourneyTaskImageSeed {
			shouldSelectChannel = false
		} else {
			midjourneyRequest := taskdto.MidjourneyRequest{}
			err = common.UnmarshalBodyReusable(c, &midjourneyRequest)
			if err != nil {
				return nil, false, err
			}
			midjourneyModel, mjErr, success := service.GetMjRequestModel(relayMode, &midjourneyRequest)
			if mjErr != nil {
				return nil, false, fmt.Errorf("%s", mjErr.Description)
			}
			if midjourneyModel == "" {
				if !success {
					return nil, false, fmt.Errorf("%s", i18n.T(c, i18n.MsgDistributorInvalidParseModel))
				} else {
					// task fetch, task fetch by condition, notify
					shouldSelectChannel = false
				}
			}
			modelRequest.Model = midjourneyModel
		}
		c.Set("relay_mode", relayMode)
	} else if strings.Contains(c.Request.URL.Path, "/v1/videos/") && strings.HasSuffix(c.Request.URL.Path, "/remix") {
		relayMode := relayconstant.RelayModeVideoSubmit
		c.Set("relay_mode", relayMode)
		shouldSelectChannel = false
	} else if strings.Contains(c.Request.URL.Path, "/v1/videos") {
		//curl https://api.openai.com/v1/videos \
		//  -H "Authorization: Bearer $OPENAI_API_KEY" \
		//  -F "model=sora-2" \
		//  -F "prompt=A calico cat playing a piano on stage"
		//	-F input_reference="@image.jpg"
		relayMode := relayconstant.RelayModeUnknown
		if c.Request.Method == http.MethodPost {
			relayMode = relayconstant.RelayModeVideoSubmit
			req, err := getModelFromRequest(c)
			if err != nil {
				return nil, false, err
			}
			if req != nil {
				modelRequest.Model = req.Model
			}
		} else if c.Request.Method == http.MethodGet {
			relayMode = relayconstant.RelayModeVideoFetchByID
			shouldSelectChannel = false
			modelRequest.Model = getTaskOriginModelName(c)
		}
		c.Set("relay_mode", relayMode)
	} else if strings.Contains(c.Request.URL.Path, "/v1/video/generations") {
		relayMode := relayconstant.RelayModeUnknown
		if c.Request.Method == http.MethodPost {
			req, err := getModelFromRequest(c)
			if err != nil {
				return nil, false, err
			}
			modelRequest.Model = req.Model
			relayMode = relayconstant.RelayModeVideoSubmit
		} else if c.Request.Method == http.MethodGet {
			relayMode = relayconstant.RelayModeVideoFetchByID
			shouldSelectChannel = false
			modelRequest.Model = getTaskOriginModelName(c)
		}
		if _, ok := c.Get("relay_mode"); !ok {
			c.Set("relay_mode", relayMode)
		}
	} else if strings.HasPrefix(c.Request.URL.Path, "/v1beta/models/") || strings.HasPrefix(c.Request.URL.Path, "/v1/models/") {
		// Gemini API 路径处理: /v1beta/models/gemini-2.0-flash:generateContent
		relayMode := relayconstant.RelayModeGemini
		modelName := extractModelNameFromGeminiPath(c.Request.URL.Path)
		if modelName != "" {
			modelRequest.Model = modelName
		}
		c.Set("relay_mode", relayMode)
	} else if !strings.HasPrefix(c.Request.URL.Path, "/v1/audio/transcriptions") && !strings.Contains(c.Request.Header.Get("Content-Type"), "multipart/form-data") {
		req, err := getModelFromRequest(c)
		if err != nil {
			return nil, false, err
		}
		modelRequest = *req
	}
	if strings.HasPrefix(c.Request.URL.Path, "/v1/realtime") {
		//wss://api.openai.com/v1/realtime?model=gpt-4o-realtime-preview-2024-10-01
		modelRequest.Model = c.Query("model")
	}
	if strings.HasPrefix(c.Request.URL.Path, "/v1/moderations") {
		if modelRequest.Model == "" {
			modelRequest.Model = "text-moderation-stable"
		}
	}
	if strings.HasSuffix(c.Request.URL.Path, "embeddings") {
		if modelRequest.Model == "" {
			modelRequest.Model = c.Param("model")
		}
	}
	// The routing name is also the billing name, so a model named in the body
	// must not replace it: DeepSeek ignores that field.
	if strings.HasPrefix(c.Request.URL.Path, "/v1/tools/search") {
		modelRequest.Model = constant.DeepSeekSearchModel
	} else if strings.HasPrefix(c.Request.URL.Path, "/v1/tools/fetch") {
		modelRequest.Model = constant.DeepSeekFetchModel
	}
	if strings.HasPrefix(c.Request.URL.Path, "/v1/images/generations") {
		modelRequest.Model = common.GetStringIfEmpty(modelRequest.Model, "dall-e")
	} else if strings.HasPrefix(c.Request.URL.Path, "/v1/images/edits") {
		//modelRequest.Model = common.GetStringIfEmpty(c.PostForm("model"), "gpt-image-1")
		contentType := c.ContentType()
		if slices.Contains([]string{gin.MIMEPOSTForm, gin.MIMEMultipartPOSTForm}, contentType) {
			req, err := getModelFromRequest(c)
			if err == nil && req.Model != "" {
				modelRequest.Model = req.Model
			}
		}
	}
	if strings.HasPrefix(c.Request.URL.Path, "/v1/audio") {
		relayMode := relayconstant.RelayModeAudioSpeech
		if strings.HasPrefix(c.Request.URL.Path, "/v1/audio/speech") {

			modelRequest.Model = common.GetStringIfEmpty(modelRequest.Model, "tts-1")
		} else if strings.HasPrefix(c.Request.URL.Path, "/v1/audio/translations") {
			// 先尝试从请求读取
			if req, err := getModelFromRequest(c); err == nil && req.Model != "" {
				modelRequest.Model = req.Model
			}
			modelRequest.Model = common.GetStringIfEmpty(modelRequest.Model, "whisper-1")
			relayMode = relayconstant.RelayModeAudioTranslation
		} else if strings.HasPrefix(c.Request.URL.Path, "/v1/audio/transcriptions") {
			// 先尝试从请求读取
			if req, err := getModelFromRequest(c); err == nil && req.Model != "" {
				modelRequest.Model = req.Model
			}
			modelRequest.Model = common.GetStringIfEmpty(modelRequest.Model, "whisper-1")
			relayMode = relayconstant.RelayModeAudioTranscription
		}
		c.Set("relay_mode", relayMode)
	}
	if strings.HasPrefix(c.Request.URL.Path, "/pg/chat/completions") {
		// playground chat completions
		req, err := getModelFromRequest(c)
		if err != nil {
			return nil, false, err
		}
		modelRequest.Model = req.Model
		modelRequest.Group = req.Group
		common.SetContextKey(c, constant.ContextKeyTokenGroup, modelRequest.Group)
	}

	if strings.HasPrefix(c.Request.URL.Path, "/v1/responses/compact") && modelRequest.Model != "" {
		modelRequest.Model = ratio_setting.WithCompactModelSuffix(modelRequest.Model)
	}
	// The message must not repeat the value: errors and model names end up in the logs.
	if apiKeyShape.MatchString(modelRequest.Model) {
		return nil, false, errors.New("the model field contains an API key, not a model name. Put the key into the API key field of your app and a model name into the model field, for example free-auto")
	}
	modelRequest.Model = normalizeContext1MSuffix(modelRequest.Model)
	return &modelRequest, shouldSelectChannel, nil
}

var apiKeyShape = regexp.MustCompile(`^(Bearer\s+)?(sk-[A-Za-z0-9_-]{28,}|(gsk|hf|xai|nvapi|pplx)[-_][A-Za-z0-9_]{28,}|AIza[A-Za-z0-9_-]{30,})$`)

// context1MSuffix is published lowercase (model ids are lowercased at sync), but
// Anthropic documents the window as "1M" so clients configure it that way. Match
// the suffix case-insensitively and rewrite it to the published form, otherwise
// the request misses the model entirely AND the param_override that appends the
// context-1m beta header (a suffix condition) never fires.
const context1MSuffix = "[1m]"

func normalizeContext1MSuffix(modelName string) string {
	if len(modelName) <= len(context1MSuffix) {
		return modelName
	}
	tail := modelName[len(modelName)-len(context1MSuffix):]
	if tail == context1MSuffix || !strings.EqualFold(tail, context1MSuffix) {
		return modelName
	}
	return modelName[:len(modelName)-len(context1MSuffix)] + context1MSuffix
}

// TokenModelLimitAllows reports whether a token model-limit map authorizes
// model. Exact name, wildcard-normalized name, and routing-normalized name
// (modifiers and legacy aliases stripped) are all accepted. The Responses
// WebSocket relay shares this rule so both transports admit the same names.
func TokenModelLimitAllows(limit map[string]bool, model string) bool {
	if limit[model] {
		return true
	}
	if formatted := ratio_setting.FormatMatchingModelName(model); limit[formatted] {
		return true
	}
	return limit[ratio_setting.RoutingMatchModelName(model)]
}

// 修复 #4834: GET /v1/video/generations/:task_id && /v1/video/:task_id 此前不解析 model，
// 当 token 启用「可用模型限制」时，下游 modelLimitEnable 校验会因
// modelRequest.Model 为空而误报 "This token has no access to model"。
// 从已存储的任务记录中回填 OriginModelName 即可让校验走在正确的模型上。
func getTaskOriginModelName(c *gin.Context) string {
	if !common.GetContextKeyBool(c, constant.ContextKeyTokenModelLimitEnabled) {
		return ""
	}

	taskId := c.Param("task_id")
	if taskId == "" {
		return ""
	}

	userId := c.GetInt("id")
	if task, exist, err := model.GetByTaskId(userId, taskId); err == nil && exist && task != nil {
		return task.Properties.OriginModelName
	}
	return ""
}

func SetupContextForSelectedChannel(c *gin.Context, channel *model.Channel, modelName string) *types.NewAPIError {
	c.Set("original_model", modelName) // for retry
	expectedPlugin := c.GetString("expected_task_plugin_key")
	if channel == nil {
		logTaskPluginChannelDecision(c, nil, modelName, "channel_rejected", "nil_channel")
		return types.NewError(errors.New("channel is nil"), types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry())
	}
	if expectedPlugin != "" && !channelMatchesExpectedTaskPlugin(c, channel, expectedPlugin) {
		logTaskPluginChannelDecision(c, channel, modelName, "channel_rejected", "identity_mismatch")
		return types.NewError(
			errors.New("selected channel does not match the pinned task plugin"),
			types.ErrorCodeGetChannelFailed,
			types.ErrOptionWithSkipRetry(),
		)
	}
	if index, matched := pinnedEndpointCandidateForChannel(c, channel, expectedPlugin); matched {
		previousPlugin := ""
		var selected *jsplugin.LoadedPlugin
		var generation *jsplugin.RoutingGeneration
		if value, exists := c.Get(jsplugin.ContextKeyPinnedEndpoint); exists {
			if pinned, ok := value.(jsplugin.PinnedEndpoint); ok && index < len(pinned.Candidates) && pinned.Candidates[index].Plugin != pinned.Plugin {
				candidate := pinned.Candidates[index]
				previousPlugin, selected, generation = pinned.Plugin.Meta.Key, candidate.Plugin, pinned.Generation
				pinned.Plugin = candidate.Plugin
				pinned.Protocol = candidate.Protocol
				pinned.Operation = candidate.Operation
				c.Set(jsplugin.ContextKeyPinnedEndpoint, pinned)
			}
		} else if value, exists := c.Get(jsplugin.ContextKeyPinnedRoute); exists {
			if pinned, ok := value.(jsplugin.PinnedRoute); ok && pinned.Plugin != nil && pinned.Candidates[index].Plugin != pinned.Plugin {
				candidate := pinned.Candidates[index]
				previousPlugin, selected, generation = pinned.Plugin.Meta.Key, candidate.Plugin, pinned.Generation
				pinned.Plugin = candidate.Plugin
				pinned.Route = candidate.Route
				c.Set(jsplugin.ContextKeyPinnedRoute, pinned)
			}
		}
		if selected != nil {
			c.Set(jsplugin.ContextKeyPinnedPlugin, jsplugin.PinnedPlugin{Generation: generation, Plugin: selected})
			c.Set("expected_task_plugin_key", selected.Meta.Key)
			c.Set("task_plugin_key", selected.Meta.Key)
			c.Set("platform", selected.Meta.Key)
			logger.LogDebug(
				c,
				"task_plugin subsystem=endpoint event=provider_selected generation=%d previous_plugin=%q plugin=%q model=%q channel_id=%d channel_type=%d",
				generation.Number,
				previousPlugin,
				selected.Meta.Key,
				modelName,
				channel.Id,
				channel.Type,
			)
		}
	}
	common.SetContextKey(c, constant.ContextKeyChannelId, channel.Id)
	common.SetContextKey(c, constant.ContextKeyChannelName, channel.Name)
	common.SetContextKey(c, constant.ContextKeyChannelType, channel.Type)
	common.SetContextKey(c, constant.ContextKeyChannelCreateTime, channel.CreatedTime)
	common.SetContextKey(c, constant.ContextKeyChannelSetting, channel.GetSetting())
	otherSettings := channel.GetOtherSettings()
	// An ordinary request on a task plugin channel runs on the relay routes of
	// its plugin, pinned for the request like a task relay pins its plugin.
	var providerPlugin any
	if channel.Type == constant.ChannelTypeTaskPlugin && c.GetString("expected_task_plugin_key") == "" {
		generation := jsplugin.DefaultRegistry.Generation()
		if plugin, ok := generation.Get(channel.GetSetting().TaskPluginKey); ok && plugin.Meta.HasProviderPart() {
			providerPlugin = jsplugin.PinnedPlugin{Generation: generation, Plugin: plugin}
			otherSettings.AdvancedCustom = plugin.Meta.ChannelRelayConfig(plugin.ChannelConfigFor(otherSettings.PluginConfig), otherSettings.PluginRoutes)
		}
	}
	common.SetContextKey(c, constant.ContextKeyChannelOtherSetting, otherSettings)
	common.SetContextKey(c, constant.ContextKeyChannelWorkflowTemplates, channel.GetWorkflowTemplatesRaw())
	common.SetContextKey(c, constant.ContextKeyProviderPlugin, providerPlugin)
	switch channel.Type {
	case constant.ChannelTypeTaskPlugin:
		c.Set("task_plugin_key", channel.GetSetting().TaskPluginKey)
	case constant.ChannelTypeNewAPI:
		// The bound plugin verified above executes; ordinary requests through
		// the same gateway channel carry no pinned plugin.
		if executing := c.GetString("expected_task_plugin_key"); executing != "" {
			c.Set("task_plugin_key", executing)
		}
	}
	logTaskPluginChannelDecision(c, channel, modelName, "channel_selected", "")
	paramOverride := channel.GetParamOverride()
	headerOverride := channel.GetHeaderOverride()
	if mergedParam, applied := service.ApplyChannelAffinityOverrideTemplate(c, paramOverride); applied {
		paramOverride = mergedParam
	}
	common.SetContextKey(c, constant.ContextKeyChannelParamOverride, paramOverride)
	common.SetContextKey(c, constant.ContextKeyChannelHeaderOverride, headerOverride)
	if nil != channel.OpenAIOrganization && *channel.OpenAIOrganization != "" {
		common.SetContextKey(c, constant.ContextKeyChannelOrganization, *channel.OpenAIOrganization)
	}
	common.SetContextKey(c, constant.ContextKeyChannelAutoBan, channel.GetAutoBan())
	common.SetContextKey(c, constant.ContextKeyChannelModelMapping, channel.GetModelMapping())
	common.SetContextKey(c, constant.ContextKeyChannelStatusCodeMapping, channel.GetStatusCodeMapping())

	key, index, newAPIError := channel.GetNextEnabledKey()
	if newAPIError != nil {
		return newAPIError
	}
	if channel.ChannelInfo.IsMultiKey {
		common.SetContextKey(c, constant.ContextKeyChannelIsMultiKey, true)
		common.SetContextKey(c, constant.ContextKeyChannelMultiKeyIndex, index)
	} else {
		// 必须设置为 false，否则在重试到单个 key 的时候会导致日志显示错误
		common.SetContextKey(c, constant.ContextKeyChannelIsMultiKey, false)
	}
	// c.Request.Header.Set("Authorization", fmt.Sprintf("Bearer %s", key))
	common.SetContextKey(c, constant.ContextKeyChannelKey, key)
	common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, channel.GetBaseURL())

	common.SetContextKey(c, constant.ContextKeySystemPromptOverride, false)

	// TODO: api_version统一
	switch channel.Type {
	case constant.ChannelTypeAzure:
		c.Set("api_version", channel.Other)
	case constant.ChannelTypeVertexAi:
		c.Set("region", channel.Other)
	case constant.ChannelTypeXunfei:
		c.Set("api_version", channel.Other)
	case constant.ChannelTypeGemini:
		c.Set("api_version", channel.Other)
	case constant.ChannelTypeAli:
		c.Set("plugin", channel.Other)
	case constant.ChannelCloudflare:
		c.Set("api_version", channel.Other)
	case constant.ChannelTypeMokaAI:
		c.Set("api_version", channel.Other)
	case constant.ChannelTypeCoze:
		c.Set("bot_id", channel.Other)
	}
	return nil
}

// detectRequestCapabilities inspects the parsed request to determine what
// capabilities are needed (tools, streaming) and stores them in the gin context
// for capability-aware channel routing.
func detectRequestCapabilities(c *gin.Context, req *ModelRequest) {
	if req == nil {
		return
	}
	if len(req.Tools) > 2 { // longer than "[]" or "null"
		common.SetContextKey(c, constant.ContextKeyRequestNeedsTools, true)
	}
	if req.Stream != nil && *req.Stream {
		common.SetContextKey(c, constant.ContextKeyRequestNeedsStreaming, true)
	} else {
		common.SetContextKey(c, constant.ContextKeyRequestNeedsHTTP, true)
	}
}

// extractModelNameFromGeminiPath 从 Gemini API URL 路径中提取模型名
// 输入格式: /v1beta/models/gemini-2.0-flash:generateContent
// 输出: gemini-2.0-flash
func extractModelNameFromGeminiPath(path string) string {
	// 查找 "/models/" 的位置
	modelsPrefix := "/models/"
	modelsIndex := strings.Index(path, modelsPrefix)
	if modelsIndex == -1 {
		return ""
	}

	// 从 "/models/" 之后开始提取
	startIndex := modelsIndex + len(modelsPrefix)
	if startIndex >= len(path) {
		return ""
	}

	// 查找最后一个 ":" 的位置，模型名在其之前。模型名本身可以含有 ":"
	// (例如 glm-5.3-flash:free)，而动作总是最后一段。
	colonIndex := strings.LastIndex(path[startIndex:], ":")
	if colonIndex == -1 {
		// 如果没有找到 ":"，返回从 "/models/" 到路径结尾的部分
		return path[startIndex:]
	}

	// 返回模型名部分
	return path[startIndex : startIndex+colonIndex]
}

// tokenModelAllowed enforces the token's model allow-list when it is enabled,
// aborting the request with 403 when the model is not on it.
func tokenModelAllowed(c *gin.Context, requestedModel string) bool {
	if !common.GetContextKeyBool(c, constant.ContextKeyTokenModelLimitEnabled) {
		return true
	}
	s, ok := common.GetContextKey(c, constant.ContextKeyTokenModelLimit)
	if !ok {
		// token model limit is empty, all models are not allowed
		abortWithOpenAiMessage(c, http.StatusForbidden, i18n.T(c, i18n.MsgDistributorTokenNoModelAccess))
		return false
	}
	tokenModelLimit, ok := s.(map[string]bool)
	if !ok {
		tokenModelLimit = map[string]bool{}
	}
	// free-auto on the key's list covers the model it was resolved to, never a direct request for that model.
	freeAutoPick := tokenModelLimit[setting.FreeAutoModelName] && common.GetContextKeyString(c, constant.ContextKeyFreeAutoServed) == requestedModel
	if !freeAutoPick && !TokenModelLimitAllows(tokenModelLimit, requestedModel) {
		abortWithOpenAiMessage(c, http.StatusForbidden, i18n.T(c, i18n.MsgDistributorTokenModelForbidden, map[string]any{"Model": requestedModel}))
		return false
	}
	return true
}

// ConsentRefusal is the 403 for a request the consent rules refuse, nil when
// it may pass. An objection is honoured on every attempt of the request, before
// any pin or affinity and whatever the switch says. A missing consent is
// refused while ConsentEnforcementEnabled is on, for an account with
// consent_enforced or created since ConsentEnforcedSince; the message names
// the providers still missing and Param carries their aliases. The guest key's
// owner is delegated: the chat BFF checks each guest's own consent.
func ConsentRefusal(c *gin.Context, requestedModel string) *ConsentRefusalError {
	userSetting, _ := common.GetContextKeyType[hosttypes.UserSetting](c, constant.ContextKeyUserSetting)
	createdAt, _ := common.GetContextKeyType[int64](c, constant.ContextKeyUserCreatedAt)
	since := common.ConsentEnforcedSince
	enforced := common.ConsentEnforcementEnabled || userSetting.ConsentEnforced || (since > 0 && createdAt >= since)
	if userSetting.OwnPurposeObjection {
		service.GetChannelConstraints(c).AddFilter(taskdto.ChannelFilter{Kind: taskdto.FilterOwnPurposeObjection})
	} else if !enforced {
		return nil
	}
	scope := model.ConsentScopeFor(requestedModel)
	if pinned := pinnedConsentGroups(c); pinned != nil {
		scope = model.ConsentScopeWithin(requestedModel, pinned)
	}
	if enforced && scope.Required && !userSetting.GuestConsentDelegated {
		userId := c.GetInt("id")
		access, missing := model.ConsentGapFor(userId, "", scope.Providers)
		switch access {
		case model.ConsentAccessBusiness:
			return &ConsentRefusalError{Message: i18n.T(c, i18n.MsgDistributorConsentBusiness), Code: "consent_business"}
		case model.ConsentAccessNeedsConsent:
			// A lane added after the consent locked out everyone who had given it,
			// so route to the providers already consented to and refuse only when
			// none of them can serve the model.
			if !model.ModelServableWithoutProviders(scope.Model, pinnedConsentGroups(c), missing) {
				return consentRequiredError(c, userId, scope)
			}
			service.GetChannelConstraints(c).AddFilter(taskdto.ChannelFilter{Kind: taskdto.FilterProviderConsent, Providers: missing})
		}
	}
	if userSetting.OwnPurposeObjection && requestedModel != "" && scope.TrainsOrRetains && !scope.ServableWithoutOwnPurpose {
		return ownPurposeObjectedError(c, requestedModel, scope)
	}
	return nil
}

// pinnedConsentGroups is the groups a pinned key routes to, nil when the key
// routes the whole model (auto, the account group or no group).
func pinnedConsentGroups(c *gin.Context) []string {
	usingGroup := common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
	pinned := common.GetContextKeyBool(c, constant.ContextKeyTokenGroupMappingApplied) ||
		(usingGroup != "" && usingGroup != "auto" && usingGroup != "default" && usingGroup != common.GetContextKeyString(c, constant.ContextKeyUserGroup))
	if !pinned || usingGroup == "" || usingGroup == "auto" {
		return nil
	}
	return service.ParseTokenGroups(usingGroup)
}

type ConsentRefusalError struct {
	Message string
	Code    string
	Param   string
}

// consentRequiredListLimit caps the providers a refusal names.
const consentRequiredListLimit = 5

func consentRequiredError(c *gin.Context, userId int, scope model.ConsentScope) *ConsentRefusalError {
	link := system_setting.UserLinkBase() + "/consents"
	// Consents granted on a second account were the usual cause, so the refusal
	// names the account the key belongs to. Email-like names are masked since
	// whoever holds the key reads this.
	account := common.GetContextKeyString(c, constant.ContextKeyUserName)
	if local, domain, isEmail := strings.Cut(account, "@"); isEmail {
		account = local[:min(3, len(local))] + "***@" + domain
	}
	account = fmt.Sprintf("%s (ID %d)", account, userId)
	missing, err := model.MissingConsentProviders(userId, "", scope.Providers)
	if err != nil || len(missing) == 0 {
		return &ConsentRefusalError{Message: i18n.T(c, i18n.MsgDistributorConsentRequiredGeneric, map[string]any{"Model": scope.Model, "Url": link, "Account": account}), Code: "consent_required"}
	}
	aliases := make([]string, 0, len(missing))
	for _, p := range missing {
		aliases = append(aliases, p.Alias)
	}
	return &ConsentRefusalError{
		Message: i18n.T(c, i18n.MsgDistributorConsentRequired, map[string]any{"Model": scope.Model, "Providers": providerList(c, missing), "Url": link, "Account": account}),
		Code:    "consent_required",
		Param:   strings.Join(aliases, ","),
	}
}

func ownPurposeObjectedError(c *gin.Context, requestedModel string, scope model.ConsentScope) *ConsentRefusalError {
	link := system_setting.UserLinkBase() + "/consents"
	named := model.ProviderNames(scope.Providers)
	if len(named) == 0 {
		return &ConsentRefusalError{Message: i18n.T(c, i18n.MsgDistributorOwnPurposeObjectedGeneric, map[string]any{"Model": requestedModel, "Url": link}), Code: "own_purpose_objected"}
	}
	// Param lets a client name the providers in its own language.
	param := make([]objectedProvider, 0, len(named))
	for _, p := range named {
		param = append(param, objectedProvider{Label: p.Label, Country: p.Country})
	}
	raw, _ := common.Marshal(param)
	return &ConsentRefusalError{
		Message: i18n.T(c, i18n.MsgDistributorOwnPurposeObjected, map[string]any{"Model": requestedModel, "Providers": providerList(c, named), "Url": link}),
		Code:    "own_purpose_objected",
		Param:   string(raw),
	}
}

type objectedProvider struct {
	Label   string `json:"label"`
	Country string `json:"country"`
}

// providerList names up to consentRequiredListLimit providers with their
// country and counts the rest.
func providerList(c *gin.Context, providers []model.NamedProvider) string {
	lang := i18n.StatedLang(c)
	if lang == "" {
		lang = common.DefaultLanguage
	}
	names := make([]string, 0, consentRequiredListLimit)
	for _, p := range providers[:min(len(providers), consentRequiredListLimit)] {
		if p.Country == "" {
			names = append(names, p.Label)
			continue
		}
		// A label already told apart by its country code gets the country name instead.
		label := strings.TrimSuffix(p.Label, " ("+p.Country+")")
		names = append(names, i18n.T(c, i18n.MsgDistributorConsentProvider, map[string]any{"Label": label, "Country": i18n.CountryName(lang, p.Country)}))
	}
	list := strings.Join(names, i18n.T(c, i18n.MsgDistributorConsentProviderSeparator))
	if extra := len(providers) - len(names); extra > 0 {
		list += i18n.T(c, i18n.MsgDistributorConsentMore, map[string]any{"Count": extra})
	}
	return list
}
