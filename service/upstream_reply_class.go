package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
)

type replyRule struct {
	markers []string
	// refusal marks a notice about this prompt, not the lane: the lane stays in
	// rotation and the error text is classified by upstreamRules.
	refusal bool
}

// The counterpart of upstreamRules for answers that arrive as a clean 200: the
// upstream (or a product it was scraped from) wrote its own notice into the
// assistant message, so no status code or error body ever says the lane is
// broken and every such reply was counted as a success and billed.
//
// Every marker is lowercase; the reply is lowercased before matching. Matched on
// the text alone, like upstreamRules, and only on a short reply: a long answer
// that happens to quote one of these sentences is the model talking.
var replyRules = []replyRule{
	{markers: []string{"flagged as having abnormal activity"}},
	{markers: append([]string{"如果您有服务器运维、云资源管理"}, operation_setting.CannedReplyMarkers...)},
	{markers: []string{"please retry later, or reduce the request parameters/content"}},
	{markers: []string{"this version of antigravity is no longer supported"}},
	{markers: []string{"account restrictions for prohibited use policy"}},
	// Gemini web's transient refusal, resold behind a marketplace supplier.
	{markers: []string{"i encountered an error doing what you asked"}},
	// A supplier's own "abnormal network requests, access temporarily restricted"
	// notice, served at 200 to 40 users on one lane in two hours (2026-11-25).
	{markers: []string{"已被临时限制访问", "当前网络的请求存在异常"}},
	// A relay whose own supplier key ran dry: "Your quota is exhausted. API key
	// status: exceeded ... USDT balance: -0.000959", served as the answer for 22h.
	{markers: []string{"api key status: exceeded", "your quota is exhausted"}},
	// The same relay family once its supplier subscription lapsed: "Your subscription
	// has expired. API key status: expired", with the supplier account's name and quota.
	{markers: []string{"api key status: expired", "your subscription has expired"}},
	// Google's prompt filter, written into the answer by an Antigravity relay and
	// billed as 99 tokens (2026-12-21).
	{markers: []string{promptFilterNotice}, refusal: true},
	// Gemini's stock filter reply, served at 200 without reasoning and billed as 15 tokens (2026-12-23).
	{markers: []string{geminiRefusalNotice}, refusal: true},
}

const (
	promptFilterNotice  = "the prompt contains sensitive words that violate google"
	geminiRefusalNotice = "i'm just a language model and can't help with that"
)

const cannedReplyMaxRunes = 600

// CannedReplyMaxBytes is how much of a stream a caller buffers to tell a short reply from a long one.
const CannedReplyMaxBytes = cannedReplyMaxRunes * utf8.UTFMax

const (
	// A user can make a model write any notice, so one account never proves a lane
	// broken: that many different ones within the window do.
	cannedReplyUsersToDisable = 3
	cannedReplyLaneWindow     = 6 * time.Hour
	// Unbilled notices one account gets in the window; a real lane notice moves the
	// account to another lane long before that.
	cannedReplyRefundsPerUser = 10
	cannedReplyRefundWindow   = 24 * time.Hour
)

// requestCarries reports whether the client's own prompt holds the notice, which
// makes the reply an answer to it.
func requestCarries(info *relaycommon.RelayInfo, marker string) bool {
	if info.Request == nil {
		return false
	}
	return strings.Contains(strings.ToLower(info.Request.GetTokenCountMeta().CombineText), marker)
}

// A free request has nothing to refund, and every guest shares one account.
func cannedReplyRefundAllowed(info *relaycommon.RelayInfo) bool {
	if !common.RedisEnabled || info.PriceData.FreeModel {
		return true
	}
	n, err := common.RedisIncrExpire(context.Background(), fmt.Sprintf("cannedReplyRefunds:user:%d", info.UserId), cannedReplyRefundWindow)
	return err != nil || n <= cannedReplyRefundsPerUser
}

func cannedReplyConfirmed(channelId int, userId int) bool {
	if !common.RedisEnabled {
		return false
	}
	ctx := context.Background()
	key := fmt.Sprintf("cannedReplyUsers:channel:%d", channelId)
	if err := common.RDB.SAdd(ctx, key, userId).Err(); err != nil {
		return false
	}
	if ttl, err := common.RDB.TTL(ctx, key).Result(); err == nil && ttl < 0 {
		common.RDB.Expire(ctx, key, cannedReplyLaneWindow)
	}
	users, err := common.RDB.SCard(ctx, key).Result()
	return err == nil && users >= cannedReplyUsersToDisable
}

// CannedReplyError is non-nil when a successful reply is a provider notice. A
// committed reply is already on the client's screen and cannot fail over. reasoned
// marks a reply with reasoning in front of it: a notice has none, so the model wrote it.
func CannedReplyError(info *relaycommon.RelayInfo, reply string, reasoned bool, committed bool) *types.NewAPIError {
	text := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(reply)), "’", "'")
	if text == "" || utf8.RuneCountInString(text) > cannedReplyMaxRunes {
		return nil
	}
	for i := range replyRules {
		for _, marker := range replyRules[i].markers {
			if !strings.Contains(text, marker) {
				continue
			}
			if !info.IsChannelTest && (reasoned || requestCarries(info, marker) || !cannedReplyRefundAllowed(info)) {
				return nil
			}
			if replyRules[i].refusal {
				opts := []types.NewAPIErrorOptions{types.ErrOptionWithSkipDisable()}
				if committed {
					opts = append(opts, types.ErrOptionWithSkipRetry())
				}
				return types.NewOpenAIError(errors.New(marker), types.ErrorCodeBadResponse, http.StatusBadRequest, opts...)
			}
			err := fmt.Errorf("a provider answered with its own notice instead of the model's reply (%q). This request was not charged. Send it again", marker)
			var opts []types.NewAPIErrorOptions
			if !info.IsChannelTest && !cannedReplyConfirmed(info.ChannelId, info.UserId) {
				opts = append(opts, types.ErrOptionWithSkipDisable())
			}
			if committed {
				opts = append(opts, types.ErrOptionWithSkipRetry())
			}
			return types.NewOpenAIError(err, types.ErrorCodeChannelCannedReply, http.StatusTooManyRequests, opts...)
		}
	}
	return nil
}
