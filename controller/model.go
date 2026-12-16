package controller

import (
	"cmp"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay"
	"github.com/QuantumNous/new-api/relay/channel/ai360"
	"github.com/QuantumNous/new-api/relay/channel/lingyiwanwu"
	"github.com/QuantumNous/new-api/relay/channel/minimax"
	"github.com/QuantumNous/new-api/relay/channel/moonshot"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	relaydto "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/go-fuego/fuego"
	"github.com/samber/lo"
)

// https://platform.openai.com/docs/api-reference/models/list

var openAIModels []relaydto.OpenAIModels
var openAIModelsMap map[string]relaydto.OpenAIModels
var channelId2Models map[int][]string

func init() {
	// https://platform.openai.com/docs/models/model-endpoint-compatibility
	for i := range constant.APITypeDummy {
		if i == constant.APITypeAIProxyLibrary {
			continue
		}
		adaptor := relay.GetAdaptor(i)
		if adaptor == nil {
			// an APIType with no GetAdaptor case: dereferencing it here panics during
			// package init, so the binary dies before serving anything
			continue
		}
		channelName := adaptor.GetChannelName()
		modelNames := adaptor.GetModelList()
		for _, modelName := range modelNames {
			openAIModels = append(openAIModels, relaydto.OpenAIModels{
				Id:      modelName,
				Object:  "model",
				Created: 1626777600,
				OwnedBy: channelName,
			})
		}
	}
	for _, modelName := range ai360.ModelList {
		openAIModels = append(openAIModels, relaydto.OpenAIModels{
			Id:      modelName,
			Object:  "model",
			Created: 1626777600,
			OwnedBy: ai360.ChannelName,
		})
	}
	for _, modelName := range moonshot.ModelList {
		openAIModels = append(openAIModels, relaydto.OpenAIModels{
			Id:      modelName,
			Object:  "model",
			Created: 1626777600,
			OwnedBy: moonshot.ChannelName,
		})
	}
	for _, modelName := range lingyiwanwu.ModelList {
		openAIModels = append(openAIModels, relaydto.OpenAIModels{
			Id:      modelName,
			Object:  "model",
			Created: 1626777600,
			OwnedBy: lingyiwanwu.ChannelName,
		})
	}
	for _, modelName := range minimax.ModelList {
		openAIModels = append(openAIModels, relaydto.OpenAIModels{
			Id:      modelName,
			Object:  "model",
			Created: 1626777600,
			OwnedBy: minimax.ChannelName,
		})
	}
	for modelName, _ := range constant.MidjourneyModel2Action {
		openAIModels = append(openAIModels, relaydto.OpenAIModels{
			Id:      modelName,
			Object:  "model",
			Created: 1626777600,
			OwnedBy: "midjourney",
		})
	}
	openAIModelsMap = make(map[string]relaydto.OpenAIModels)
	for _, aiModel := range openAIModels {
		openAIModelsMap[aiModel.Id] = aiModel
	}
	channelId2Models = make(map[int][]string)
	for i := 1; i <= constant.ChannelTypeDummy; i++ {
		apiType, success := common.ChannelType2APIType(i)
		if !success || apiType == constant.APITypeAIProxyLibrary {
			if models := channelTypePluginModels(i); len(models) > 0 {
				channelId2Models[i] = models
			}
			continue
		}
		meta := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType: i,
		}}
		adaptor := relay.GetAdaptor(apiType)
		if adaptor == nil {
			continue
		}
		adaptor.Init(meta)
		channelId2Models[i] = adaptor.GetModelList()
		if len(channelId2Models[i]) == 0 {
			if models := channelTypePluginModels(i); len(models) > 0 {
				channelId2Models[i] = models
			}
		}
	}
	openAIModels = lo.UniqBy(openAIModels, func(m relaydto.OpenAIModels) string {
		return m.Id
	})
}

// channelTypePluginModels lists the models of every plugin declaring a
// built-in channel type, each once, in plugin key order.
func channelTypePluginModels(channelType int) []string {
	var models []string
	for _, plugin := range jsplugin.DefaultRegistry.PluginsByChannelType(channelType) {
		for _, name := range plugin.Meta.Models {
			if !slices.Contains(models, name) {
				models = append(models, name)
			}
		}
	}
	return models
}

func channelOwnerName(channelType int) string {
	apiType, success := common.ChannelType2APIType(channelType)
	if !success {
		return strings.ToLower(constant.GetChannelTypeName(channelType))
	}
	adaptor := relay.GetAdaptor(apiType)
	if adaptor == nil {
		return strings.ToLower(constant.GetChannelTypeName(channelType))
	}
	adaptor.Init(&relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{
		ChannelType: channelType,
	}})
	if name := strings.TrimSpace(adaptor.GetChannelName()); name != "" {
		return name
	}
	return strings.ToLower(constant.GetChannelTypeName(channelType))
}

func getPreferredModelOwners(modelNames []string, groups []string) map[string]string {
	channelTypes, err := model.GetPreferredModelOwnerChannelTypes(modelNames, groups)
	if err != nil {
		common.SysLog(common.LogText("GetPreferredModelOwnerChannelTypes error: %v", err))
		return map[string]string{}
	}

	ownerByChannelType := make(map[int]string)
	owners := make(map[string]string, len(channelTypes))
	for modelName, channelType := range channelTypes {
		owner, ok := ownerByChannelType[channelType]
		if !ok {
			owner = channelOwnerName(channelType)
			ownerByChannelType[channelType] = owner
		}
		if owner != "" {
			owners[modelName] = owner
		}
	}
	return owners
}

func buildOpenAIModel(modelName string, ownerByModel map[string]string) relaydto.OpenAIModels {
	var oaiModel relaydto.OpenAIModels
	if staticModel, ok := openAIModelsMap[modelName]; ok {
		oaiModel = staticModel
	} else {
		oaiModel = relaydto.OpenAIModels{
			Id:      modelName,
			Object:  "model",
			Created: 1626777600,
			OwnedBy: "custom",
		}
	}
	if owner, ok := ownerByModel[modelName]; ok && owner != "" {
		oaiModel.OwnedBy = owner
	}
	oaiModel.SupportedEndpointTypes = model.GetModelSupportEndpointTypes(modelName)
	limits := model.GetModelLimits(modelName)
	oaiModel.ContextLength = limits.ContextLength
	oaiModel.MaxOutputTokens = limits.MaxOutputTokens
	return oaiModel
}

type modelListGroups struct {
	userGroup   string
	tokenGroup  string
	ownerGroups []string
	// anonymous asks the model list for every enabled model rather than for a
	// group's, since a caller with no token belongs to no group.
	anonymous bool
}

const defaultModelListGroup = "default"

func getModelListGroups(c *gin.Context) (modelListGroups, error) {
	tokenGroup := common.GetContextKeyString(c, constant.ContextKeyTokenGroup)
	userGroup := common.GetContextKeyString(c, constant.ContextKeyUserGroup)
	if userGroup == "" && (tokenGroup == "" || tokenGroup == "auto" || service.IsCompositeTokenGroup(tokenGroup)) {
		// No credential at all: /v1/models is readable without a token. The
		// public list is every model a channel serves to the default group,
		// read straight from abilities: expanding the auto-group list instead
		// walks 4k group names per request and took 2m36s in production.
		if c.GetInt("id") == 0 {
			return modelListGroups{
				userGroup:   defaultModelListGroup,
				ownerGroups: nil,
				anonymous:   true,
			}, nil
		}
		var err error
		userGroup, err = model.GetUserGroup(c.GetInt("id"), false)
		if err != nil {
			return modelListGroups{}, err
		}
	}

	// A token's per-model mapping may pin groups outside the auto set; union them
	// in so mapped models still appear in the token's model list.
	mappedGroups := func() []string {
		mappingJSON := common.GetContextKeyString(c, constant.ContextKeyTokenGroupMapping)
		if mappingJSON == "" {
			return nil
		}
		seen := make(map[string]bool)
		flat := make([]string, 0)
		// Only the explicitly pinned groups are unioned here. A price band is
		// per model and would need one abilities scan per banded model to
		// expand; the banded lanes already surface through the auto set below,
		// so the model list stays correct without that cost on a page load.
		for _, entry := range service.ParseTokenGroupMapping(mappingJSON) {
			if entry.Auto {
				continue
			}
			for _, g := range entry.Groups {
				if g != "" && !seen[g] {
					seen[g] = true
					flat = append(flat, g)
				}
			}
		}
		if len(flat) == 0 {
			return nil
		}
		return service.GetTokenAutoGroups(c, userGroup, strings.Join(flat, ","))
	}()

	if tokenGroup == "auto" || service.IsCompositeTokenGroup(tokenGroup) {
		ownerGroups := service.GetTokenAutoGroups(c, userGroup, tokenGroup)
		for _, g := range mappedGroups {
			if !common.StringsContains(ownerGroups, g) {
				ownerGroups = append(ownerGroups, g)
			}
		}
		return modelListGroups{
			userGroup:   userGroup,
			tokenGroup:  tokenGroup,
			ownerGroups: ownerGroups,
		}, nil
	}

	group := userGroup
	if tokenGroup != "" {
		group = tokenGroup
	}
	return modelListGroups{
		userGroup:   userGroup,
		tokenGroup:  tokenGroup,
		ownerGroups: []string{group},
	}, nil
}

// modelListPolicy applies the same token and pricing visibility rules to
// the host model lists and to plugin-native model discovery.
type modelListPolicy struct {
	acceptUnsetPrice bool
	limited          bool
	models           map[string]bool
}

func requestModelListPolicy(c *gin.Context) modelListPolicy {
	acceptUnsetRatioModel := operation_setting.SelfUseModeEnabled
	if !acceptUnsetRatioModel {
		userId := c.GetInt("id")
		if userId > 0 {
			userSettings, _ := model.GetUserSetting(userId, false)
			if userSettings.AcceptUnsetRatioModel {
				acceptUnsetRatioModel = true
			}
		}
	}

	limits, _ := common.GetContextKeyType[map[string]bool](c, constant.ContextKeyTokenModelLimit)
	return modelListPolicy{
		acceptUnsetPrice: acceptUnsetRatioModel,
		limited:          common.GetContextKeyBool(c, constant.ContextKeyTokenModelLimitEnabled),
		models:           limits,
	}
}

func (p modelListPolicy) allows(name string) bool {
	if p.limited && !p.models[name] && !p.models[ratio_setting.RoutingMatchModelName(name)] {
		return false
	}
	return p.acceptUnsetPrice || helper.HasModelBillingConfig(name)
}

// callableModelNames is the model set a caller's key may use, shared by every
// model listing so they never disagree.
func callableModelNames(c *gin.Context) ([]string, modelListGroups, error) {
	policy := requestModelListPolicy(c)
	groups, err := getModelListGroups(c)
	if err != nil {
		return nil, groups, err
	}
	models := service.GetGroupsEnabledModels(groups.ownerGroups)
	if groups.anonymous {
		models = model.GetEnabledModels()
	}
	names := make([]string, 0, len(models))
	for _, modelName := range models {
		if policy.allows(modelName) {
			names = append(names, modelName)
		}
	}
	return names, groups, nil
}

func ListModels(c *gin.Context, modelType int) {
	userModelNames, groups, err := callableModelNames(c)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{
			"success": false,
			"message": "get user group failed",
		})
		return
	}
	ownerGroups := groups.ownerGroups

	ownerByModel := map[string]string{}
	if len(ownerGroups) > 0 {
		ownerByModel = getPreferredModelOwners(userModelNames, ownerGroups)
	}
	userOpenAiModels := make([]relaydto.OpenAIModels, 0, len(userModelNames))
	for _, modelName := range userModelNames {
		userOpenAiModels = append(userOpenAiModels, buildOpenAIModel(modelName, ownerByModel))
	}

	switch modelType {
	case constant.ChannelTypeAnthropic:
		useranthropicModels := make([]relaydto.AnthropicModel, len(userOpenAiModels))
		for i, model := range userOpenAiModels {
			useranthropicModels[i] = relaydto.AnthropicModel{
				ID:          model.Id,
				CreatedAt:   time.Unix(int64(model.Created), 0).UTC().Format(time.RFC3339),
				DisplayName: model.Id,
				Type:        "model",
			}
		}
		resp := dto.AnthropicModelList{
			Data:    useranthropicModels,
			HasMore: false,
		}
		if len(useranthropicModels) > 0 {
			resp.FirstID = useranthropicModels[0].ID
			resp.LastID = useranthropicModels[len(useranthropicModels)-1].ID
		}
		c.JSON(200, resp)
	case constant.ChannelTypeGemini:
		userGeminiModels := make([]relaydto.GeminiModel, len(userOpenAiModels))
		for i, model := range userOpenAiModels {
			userGeminiModels[i] = relaydto.GeminiModel{
				Name:        model.Id,
				DisplayName: model.Id,
			}
		}
		c.JSON(200, dto.GeminiModelList{
			Models:        userGeminiModels,
			NextPageToken: nil,
		})
	default:
		// free-auto only routes chat completions, so only the OpenAI list names it.
		if setting.FreeAutoEnabled() && slices.ContainsFunc(userModelNames, func(name string) bool {
			return slices.Contains(setting.FreeAutoModels(), name)
		}) {
			userOpenAiModels = append(userOpenAiModels, buildOpenAIModel(setting.FreeAutoModelName, ownerByModel))
		}
		c.JSON(200, dto.OpenAIModelList{
			Object: "list",
			Data:   userOpenAiModels,
		})
	}
}

// ListModelInfo answers LiteLLM's /v1/model/info, so clients built for it
// (OpenCode's LiteLLM provider) load our catalog with working tools, limits and
// prices, and pick up new models on their own.
func ListModelInfo(c *gin.Context) {
	names, groups, err := callableModelNames(c)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": "get user group failed"}})
		return
	}
	pricing := make(map[string]model.Pricing)
	for _, p := range model.GetPricing() {
		pricing[p.ModelName] = p
	}
	groupRatio := ratio_setting.GetGroupRatioCopy()
	data := make([]dto.LiteLLMModelInfo, 0, len(names))
	for _, name := range names {
		p := pricing[name]
		var meta dto.ModelMetadata
		if p.Metadata != "" {
			_ = common.UnmarshalJsonStr(p.Metadata, &meta)
		}
		detail := dto.LiteLLMModelDetail{
			Mode:                    meta.Mode,
			SupportsFunctionCalling: meta.SupportsTools,
			SupportsVision:          meta.SupportsVision,
			SupportsPdfInput:        meta.SupportsPdf,
			SupportsReasoning:       meta.IsReasoning,
		}
		// Image and video models list "chat" nowhere, so a chat client skips them.
		if len(meta.OutputModalities) > 0 && !slices.Contains(meta.OutputModalities, "text") {
			detail.Mode = "image_generation"
		}
		if detail.Mode == "" {
			detail.Mode = "chat"
		}
		if limit := cmp.Or(meta.MaxInputTokens, meta.ContextWindow); limit > 0 {
			detail.MaxInputTokens = &limit
		}
		if meta.MaxOutputTokens > 0 {
			detail.MaxOutputTokens = &meta.MaxOutputTokens
		}
		if p.QuotaType == 0 && p.ModelRatio > 0 {
			// The cheapest group the caller may route to, as auto routing would pick.
			best := 0.0
			for _, g := range p.EnableGroup {
				if !groups.anonymous && !slices.Contains(groups.ownerGroups, g) {
					continue
				}
				if r, ok := groupRatio[g]; ok && (best == 0 || r < best) {
					best = r
				}
			}
			if best == 0 {
				best = 1
			}
			// A model ratio of 1 is $0.002 per 1K tokens.
			input := p.ModelRatio * best * 0.000002
			output := input * p.CompletionRatio
			detail.InputCostPerToken = &input
			detail.OutputCostPerToken = &output
			if p.CacheRatio != nil {
				cached := input * *p.CacheRatio
				detail.CacheReadInputTokenCost = &cached
			}
		}
		data = append(data, dto.LiteLLMModelInfo{
			ModelName:     name,
			LiteLLMParams: dto.LiteLLMParams{Model: name},
			ModelInfo:     detail,
		})
	}
	c.JSON(http.StatusOK, dto.LiteLLMModelInfoList{Data: data})
}

func ChannelListModels(c fuego.ContextNoBody) (*dto.Response[[]relaydto.OpenAIModels], error) {
	return dto.Ok(openAIModels)
}

// ChannelModelsMap is map[channelID]→modelNames, used for the dashboard models endpoint.
type ChannelModelsMap = map[int][]string

func DashboardListModels(c fuego.ContextNoBody) (*dto.Response[ChannelModelsMap], error) {
	modelsByChannel := make(ChannelModelsMap, len(channelId2Models))
	for channelType, models := range channelId2Models {
		modelsByChannel[channelType] = append([]string(nil), models...)
	}
	for channelType := 1; channelType <= constant.ChannelTypeDummy; channelType++ {
		if models := channelTypePluginModels(channelType); len(models) > 0 {
			modelsByChannel[channelType] = models
		}
	}
	return dto.Ok(modelsByChannel)
}

func EnabledListModels(c fuego.ContextNoBody) (*dto.Response[[]string], error) {
	return dto.Ok(model.GetEnabledModels())
}

func RetrieveModel(c *gin.Context, modelType int) {
	modelId := c.Param("model")
	if aiModel, ok := openAIModelsMap[modelId]; ok {
		switch modelType {
		case constant.ChannelTypeAnthropic:
			c.JSON(200, relaydto.AnthropicModel{
				ID:          aiModel.Id,
				CreatedAt:   time.Unix(int64(aiModel.Created), 0).UTC().Format(time.RFC3339),
				DisplayName: aiModel.Id,
				Type:        "model",
			})
		default:
			c.JSON(200, aiModel)
		}
	} else {
		openAIError := types.OpenAIError{
			Message: fmt.Sprintf("The model '%s' does not exist", modelId),
			Type:    "invalid_request_error",
			Param:   "model",
			Code:    "model_not_found",
		}
		c.JSON(200, gin.H{
			"error": openAIError,
		})
	}
}
