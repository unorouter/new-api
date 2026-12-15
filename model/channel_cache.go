package model

import (
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/notify"
	kitdto "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
)

var group2model2channels map[string]map[string][]int // enabled channel
var channelsIDM map[int]*Channel                     // all channels include disabled
// channel2advancedCustomConfig caches parsed Advanced Custom (type 58) configs so
// path-aware selection avoids re-parsing JSON per request. Refreshed on full sync.
var channel2advancedCustomConfig map[int]*kitdto.AdvancedCustomConfig
var channelSyncLock sync.RWMutex

// channelCacheReloadLock runs one channel cache reload at a time, so a reload
// that read the database earlier never publishes over a later one.
var channelCacheReloadLock sync.Mutex

func InitChannelCache() {
	channelCacheReloadLock.Lock()
	defer channelCacheReloadLock.Unlock()
	if !common.MemoryCacheEnabled {
		InvalidatePricingCache()
		rebuildTaskAliasView()
		return
	}
	newChannelId2channel := make(map[int]*Channel)
	newChannel2advancedCustomConfig := make(map[int]*kitdto.AdvancedCustomConfig)
	var channels []*Channel
	DB.Find(&channels)
	for _, channel := range channels {
		newChannelId2channel[channel.Id] = channel
		if channel.Type == constant.ChannelTypeAdvancedCustom {
			if config := channel.GetOtherSettings().AdvancedCustom; config != nil {
				newChannel2advancedCustomConfig[channel.Id] = config
			}
		}
	}
	var abilities []*Ability
	DB.Find(&abilities)
	groups := make(map[string]bool)
	for _, ability := range abilities {
		groups[ability.Group] = true
	}
	newGroup2model2channels := make(map[string]map[string][]int)
	for group := range groups {
		newGroup2model2channels[group] = make(map[string][]int)
	}
	for _, channel := range channels {
		if channel.Status != common.ChannelStatusEnabled {
			continue // skip disabled channels
		}
		groups := strings.SplitSeq(channel.Group, ",")
		for group := range groups {
			if newGroup2model2channels[group] == nil {
				newGroup2model2channels[group] = make(map[string][]int)
			}
			models := channel.GetModels()
			for _, model := range models {
				if _, ok := newGroup2model2channels[group][model]; !ok {
					newGroup2model2channels[group][model] = make([]int, 0)
				}
				newGroup2model2channels[group][model] = append(newGroup2model2channels[group][model], channel.Id)
			}
		}
	}

	// sort by priority
	for group, model2channels := range newGroup2model2channels {
		for model, channels := range model2channels {
			sort.Slice(channels, func(i, j int) bool {
				return newChannelId2channel[channels[i]].GetPriority() > newChannelId2channel[channels[j]].GetPriority()
			})
			newGroup2model2channels[group][model] = channels
		}
	}

	channelSyncLock.Lock()
	group2model2channels = newGroup2model2channels
	//channelsIDM = newChannelId2channel
	for i, channel := range newChannelId2channel {
		if channel.ChannelInfo.IsMultiKey {
			channel.Keys = channel.GetKeys()
			if channel.ChannelInfo.MultiKeyMode == constant.MultiKeyModePolling {
				if oldChannel, ok := channelsIDM[i]; ok {
					// 存在旧的渠道，如果是多key且轮询，保留轮询索引信息
					if oldChannel.ChannelInfo.IsMultiKey && oldChannel.ChannelInfo.MultiKeyMode == constant.MultiKeyModePolling {
						channel.ChannelInfo.MultiKeyPollingIndex = oldChannel.ChannelInfo.MultiKeyPollingIndex
					}
				}
			}
		}
	}
	channelsIDM = newChannelId2channel
	channel2advancedCustomConfig = newChannel2advancedCustomConfig
	channelSyncLock.Unlock()
	invalidateGroupDataPolicies()
	// Lock ordering: InvalidatePricingCache acquires updatePricingLock, and
	// GetPricing (holding updatePricingLock) nests channelSyncLock.RLock via
	// loadPricingAdvancedCustomConfigs. channelSyncLock MUST be released before
	// invalidating the pricing cache, otherwise the reversed order deadlocks.
	InvalidatePricingCache()
	rebuildTaskAliasView()
	common.SysLog("channels synced from database")
	notify.MarkDirty("channel_cache")
}

func SyncChannelCache(frequency int) {
	for {
		time.Sleep(time.Duration(frequency) * time.Second)
		common.SysLog(common.LogText("syncing channels from database"))
		InitChannelCache()
	}
}

func GetRandomSatisfiedChannel(
	group string,
	model string,
	retry int,
	filters []dto.ChannelFilter,
	skipIDs ...map[int]bool,
) (*Channel, error) {
	// if memory cache is disabled, get channel directly from database
	if !common.MemoryCacheEnabled {
		return GetChannel(group, model, retry, filters, skipIDs...)
	}

	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()

	// First, try to find channels with the exact model name.
	channels, _ := filterCandidateIDs(group2model2channels[group][model], model, filters)

	// If no channels found, try to find channels with the normalized model name.
	if len(channels) == 0 {
		normalizedModel := ratio_setting.RoutingMatchModelName(model)
		channels, _ = filterCandidateIDs(group2model2channels[group][normalizedModel], model, filters)
	}

	if len(channels) == 0 {
		return nil, nil
	}

	// helper to check if a channel ID should be skipped
	shouldSkip := func(id int) bool {
		return len(skipIDs) > 0 && skipIDs[0] != nil && skipIDs[0][id]
	}

	if len(channels) == 1 {
		if shouldSkip(channels[0]) {
			return nil, nil
		}
		if channel, ok := channelsIDM[channels[0]]; ok {
			return channel, nil
		}
		return nil, fmt.Errorf("database consistency error: channel# %d does not exist, please contact the administrator to fix", channels[0])
	}

	uniquePriorities := make(map[int]bool)
	for _, channelId := range channels {
		if channel, ok := channelsIDM[channelId]; ok {
			uniquePriorities[int(channel.GetPriority())] = true
		} else {
			return nil, fmt.Errorf("database consistency error: channel# %d does not exist, please contact the administrator to fix", channelId)
		}
	}
	var sortedUniquePriorities []int
	for priority := range uniquePriorities {
		sortedUniquePriorities = append(sortedUniquePriorities, priority)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(sortedUniquePriorities)))

	if retry >= len(uniquePriorities) {
		retry = len(uniquePriorities) - 1
	}
	targetPriority := int64(sortedUniquePriorities[retry])

	// get the priority for the given retry number
	var targetChannels []*Channel
	for _, channelId := range channels {
		if shouldSkip(channelId) {
			continue
		}
		if channel, ok := channelsIDM[channelId]; ok {
			if channel.GetPriority() == targetPriority {
				targetChannels = append(targetChannels, channel)
			}
		} else {
			return nil, fmt.Errorf("database consistency error: channel# %d does not exist, please contact the administrator to fix", channelId)
		}
	}

	if len(targetChannels) == 0 {
		return nil, errors.New(fmt.Sprintf("no channel found, group: %s, model: %s, priority: %d", group, model, targetPriority))
	}

	return PickWeightedChannel(targetChannels)
}

// PickWeightedChannel selects among channels at the same priority. A set
// with only zero weights is distributed uniformly.
func PickWeightedChannel(targetChannels []*Channel) (*Channel, error) {
	if len(targetChannels) == 0 {
		return nil, errors.New("no channel found")
	}
	sumWeight := 0
	for _, channel := range targetChannels {
		sumWeight += channel.GetWeight()
	}
	// smoothing factor and adjustment
	smoothingFactor := 1
	smoothingAdjustment := 0

	if sumWeight == 0 {
		// when all channels have weight 0, set sumWeight to the number of channels and set smoothing adjustment to 100
		// each channel's effective weight = 100
		sumWeight = len(targetChannels) * 100
		smoothingAdjustment = 100
	} else if sumWeight/len(targetChannels) < 10 {
		// when the average weight is less than 10, set smoothing factor to 100
		smoothingFactor = 100
	}

	// Calculate the total weight of all channels up to endIdx
	totalWeight := sumWeight * smoothingFactor

	// Generate a random value in the range [0, totalWeight)
	randomWeight := rand.Intn(totalWeight)

	// Find a channel based on its weight
	for _, channel := range targetChannels {
		randomWeight -= channel.GetWeight()*smoothingFactor + smoothingAdjustment
		if randomWeight < 0 {
			return channel, nil
		}
	}
	// return null if no channel is not found
	return nil, errors.New("channel not found")
}

// GetChannelForLog resolves a channel serving the model for log attribution only,
// used before the distributor has selected a channel (e.g. rate-limit rejections).
// Unlike GetRandomSatisfiedChannel it is auto-group aware: when group is "auto" the
// plain group2model2channels lookup misses, so scan every group for the model. Best
// effort, no error surface: returns nil when nothing matches.
func GetChannelForLog(group, model, requestPath string) *Channel {
	pathFilters := []dto.ChannelFilter{{Kind: dto.FilterRequestPath, RequestPath: requestPath}}
	if group != "auto" || !common.MemoryCacheEnabled {
		ch, _ := GetRandomSatisfiedChannel(group, model, 0, pathFilters)
		return ch
	}
	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()
	normalizedModel := ratio_setting.FormatMatchingModelName(model)
	for _, model2channels := range group2model2channels {
		ids, _ := filterCandidateIDs(model2channels[model], model, pathFilters)
		if len(ids) == 0 {
			ids, _ = filterCandidateIDs(model2channels[normalizedModel], model, pathFilters)
		}
		for _, id := range ids {
			if ch, ok := channelsIDM[id]; ok {
				return ch
			}
		}
	}
	return nil
}

// GetCapabilitySkipSet returns channel IDs that are explicitly marked as not
// supporting the requested capabilities. Channels with unknown/nil capabilities
// are NOT skipped (assumed capable for backward compatibility).
// When group is "auto", all groups are scanned so that the skip set covers
// every channel the auto-group loop might encounter.
func GetCapabilitySkipSet(group, model string, needsTools, needsStreaming, needsHTTP bool) map[int]bool {
	if !needsTools && !needsStreaming && !needsHTTP {
		return nil
	}
	if !common.MemoryCacheEnabled {
		return nil
	}

	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()

	// Collect channel IDs to inspect. For "auto", scan all groups.
	var channelIDs []int
	if group == "auto" {
		seen := make(map[int]bool)
		for _, modelChannels := range group2model2channels {
			ids := modelChannels[model]
			if len(ids) == 0 {
				normalizedModel := ratio_setting.FormatMatchingModelName(model)
				ids = modelChannels[normalizedModel]
			}
			for _, id := range ids {
				if !seen[id] {
					seen[id] = true
					channelIDs = append(channelIDs, id)
				}
			}
		}
	} else {
		channelIDs = group2model2channels[group][model]
		if len(channelIDs) == 0 {
			normalizedModel := ratio_setting.FormatMatchingModelName(model)
			channelIDs = group2model2channels[group][normalizedModel]
		}
	}

	skip := make(map[int]bool)
	for _, id := range channelIDs {
		ch, ok := channelsIDM[id]
		if !ok {
			continue
		}
		setting := ch.GetSetting()
		if setting.Capabilities == nil {
			continue // unknown = don't skip
		}
		if needsTools && setting.Capabilities.ToolCalling != nil && !*setting.Capabilities.ToolCalling {
			skip[id] = true
		}
		if needsStreaming && setting.Capabilities.Streaming != nil && !*setting.Capabilities.Streaming {
			skip[id] = true
		}
		if needsHTTP && setting.Capabilities.HTTP != nil && !*setting.Capabilities.HTTP {
			skip[id] = true
		}
	}
	return skip
}

// ModelHasAnyChannel reports whether any channel (enabled or disabled), in any
// group, serves the model. Used to distinguish "all providers rate-limited"
// (channel exists but is auto/manually disabled) from "model does not exist"
// (typo / not offered) when channel selection returns nil. Group is intentionally
// ignored: a model's only channel often lives in its own dedicated group that the
// request's token group never matches, so a group-scoped check would wrongly
// report a known-but-disabled model as unknown.
func ModelHasAnyChannel(modelName string) bool {
	normalizedModel := ratio_setting.FormatMatchingModelName(modelName)
	if !common.MemoryCacheEnabled {
		var count int64
		DB.Model(&Ability{}).Where("model = ? or model = ?", modelName, normalizedModel).Limit(1).Count(&count)
		return count > 0
	}
	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()
	for _, channel := range channelsIDM {
		for _, m := range channel.GetModels() {
			if m == modelName || m == normalizedModel {
				return true
			}
		}
	}
	return false
}

// ResolveModelNameVariant returns the served model whose name matches modelName
// apart from separators (dot vs dash vs underscore), for use only when the exact
// name serves nothing. Callers get ("", false) when nothing matches or when the
// fold is ambiguous, so a typo still fails loudly instead of routing to a model
// the caller did not ask for.
func ResolveModelNameVariant(modelName string) (string, bool) {
	key := common.ModelNameFoldKey(modelName)
	if key == "" {
		return "", false
	}
	match := ""
	if !common.MemoryCacheEnabled {
		var abilities []Ability
		if err := DB.Model(&Ability{}).Distinct("model").Find(&abilities).Error; err != nil {
			return "", false
		}
		for _, a := range abilities {
			if a.Model == modelName || common.ModelNameFoldKey(a.Model) != key {
				continue
			}
			if match != "" && match != a.Model {
				return "", false
			}
			match = a.Model
		}
		return match, match != ""
	}
	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()
	for _, channel := range channelsIDM {
		for _, m := range channel.GetModels() {
			if m == modelName || common.ModelNameFoldKey(m) != key {
				continue
			}
			if match != "" && match != m {
				return "", false
			}
			match = m
		}
	}
	return match, match != ""
}

func CacheGetChannel(id int) (*Channel, error) {
	if !common.MemoryCacheEnabled {
		return GetChannelById(id, true)
	}
	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()

	c, ok := channelsIDM[id]
	if !ok {
		return nil, fmt.Errorf("channel# %d no longer exists", id)
	}
	return c, nil
}

func CacheGetChannelInfo(id int) (*ChannelInfo, error) {
	if !common.MemoryCacheEnabled {
		channel, err := GetChannelById(id, true)
		if err != nil {
			return nil, err
		}
		return &channel.ChannelInfo, nil
	}
	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()

	c, ok := channelsIDM[id]
	if !ok {
		return nil, fmt.Errorf("channel# %d no longer exists", id)
	}
	return &c.ChannelInfo, nil
}

func CacheUpdateChannelStatus(id int, status int) {
	if !common.MemoryCacheEnabled {
		return
	}
	channelSyncLock.Lock()
	defer channelSyncLock.Unlock()
	if channel, ok := channelsIDM[id]; ok {
		channel.Status = status
	}
	if status != common.ChannelStatusEnabled {
		// delete the channel from group2model2channels
		for group, model2channels := range group2model2channels {
			for model, channels := range model2channels {
				for i, channelId := range channels {
					if channelId == id {
						// remove the channel from the slice
						group2model2channels[group][model] = append(channels[:i], channels[i+1:]...)
						break
					}
				}
			}
		}
	}
}

func CacheUpdateChannel(channel *Channel) {
	if !common.MemoryCacheEnabled {
		return
	}
	channelSyncLock.Lock()
	if channel == nil {
		channelSyncLock.Unlock()
		return
	}

	if channelsIDM == nil {
		channelsIDM = make(map[int]*Channel)
	}
	if oldChannel, ok := channelsIDM[channel.Id]; ok {
		logger.LogDebug(nil, "CacheUpdateChannel before: id=%d, name=%s, status=%d, polling_index=%d", channel.Id, channel.Name, channel.Status, oldChannel.ChannelInfo.MultiKeyPollingIndex)
	}
	channelsIDM[channel.Id] = channel
	if channel2advancedCustomConfig == nil {
		channel2advancedCustomConfig = make(map[int]*kitdto.AdvancedCustomConfig)
	}
	delete(channel2advancedCustomConfig, channel.Id)
	if channel.Type == constant.ChannelTypeAdvancedCustom {
		if config := channel.GetOtherSettings().AdvancedCustom; config != nil {
			channel2advancedCustomConfig[channel.Id] = config
		}
	}
	logger.LogDebug(nil, "CacheUpdateChannel after: id=%d, name=%s, status=%d, polling_index=%d", channel.Id, channel.Name, channel.Status, channel.ChannelInfo.MultiKeyPollingIndex)
	// Lock ordering: do NOT hold channelSyncLock while calling
	// InvalidatePricingCache. GetPricing acquires updatePricingLock first and then
	// channelSyncLock.RLock (via loadPricingAdvancedCustomConfigs); acquiring
	// updatePricingLock while holding channelSyncLock would be an AB-BA deadlock.
	channelSyncLock.Unlock()
	invalidateGroupDataPolicies()
	InvalidatePricingCache()
}
