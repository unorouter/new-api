package service

import (
	"fmt"
	"strings"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
)

// A lane that answers every prompt with a fixed notice (a shut down relay, an
// expired seller) returns 200, so the error classifier never sees it. A shut down
// relay sent 3,114 such replies on 2026-12-17, rotating six notices of 48 to 70
// tokens and reporting 1 prompt token. Replayed over 796k real replies on 1,115
// lanes, "30 replies, at most 8 lengths, at least 5 users" caught each of its
// busy lanes within 43 replies and nothing else.
const (
	cannedWindow    = 30
	cannedMaxLength = 8
	cannedMinUsers  = 5
	cannedMinTokens = 20
	cannedMaxTokens = 300
)

type cannedReply struct {
	user       int
	completion int
}

var (
	cannedMu      sync.Mutex
	cannedReplies = map[int][]cannedReply{}
)

// ObserveCannedReply records a finished text reply and disables the channel once
// its recent replies look like a fixed set of notices.
func ObserveCannedReply(relayInfo *relaycommon.RelayInfo, usage *dto.Usage) {
	if relayInfo == nil || usage == nil || relayInfo.ChannelMeta == nil || relayInfo.ChannelId <= 0 {
		return
	}
	// A reply cut at the caller's max_tokens has a fixed length by design.
	switch strings.ToLower(relayInfo.FinishReason) {
	case "length", "max_tokens":
		return
	}
	lengths, users, tripped := recordCannedReply(relayInfo.ChannelId, cannedReply{user: relayInfo.UserId, completion: usage.CompletionTokens})
	if !tripped {
		return
	}
	channel, err := model.CacheGetChannel(relayInfo.ChannelId)
	if err != nil || channel == nil {
		return
	}
	reason := fmt.Sprintf("canned reply: the last %d replies to %d users had only %d different lengths", cannedWindow, users, lengths)
	common.SysLog(fmt.Sprintf("channel-guard: lane #%d (%s) %s", channel.Id, channel.Name, reason))
	DisableChannel(*types.NewChannelError(channel.Id, channel.Type, channel.Name, channel.ChannelInfo.IsMultiKey, relayInfo.ApiKey, channel.GetAutoBan()), reason)
}

// recordCannedReply returns how many lengths and users the window holds when it
// trips, and clears the window so one trip disables once.
func recordCannedReply(channelID int, reply cannedReply) (int, int, bool) {
	cannedMu.Lock()
	defer cannedMu.Unlock()
	// A long answer or a one-word one is not a notice and breaks the run.
	if reply.completion < cannedMinTokens || reply.completion > cannedMaxTokens {
		delete(cannedReplies, channelID)
		return 0, 0, false
	}
	window := append(cannedReplies[channelID], reply)
	if len(window) > cannedWindow {
		window = window[len(window)-cannedWindow:]
	}
	cannedReplies[channelID] = window
	if len(window) < cannedWindow {
		return 0, 0, false
	}
	lengths := map[int]bool{}
	users := map[int]bool{}
	for _, r := range window {
		lengths[r.completion] = true
		users[r.user] = true
	}
	if len(lengths) > cannedMaxLength || len(users) < cannedMinUsers {
		return 0, 0, false
	}
	delete(cannedReplies, channelID)
	return len(lengths), len(users), true
}
