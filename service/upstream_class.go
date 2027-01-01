package service

import (
	"fmt"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/gin-gonic/gin"
)

// CountMode says what an upstream fault contributes to the channel's failure
// window: nothing (a rate limit is not evidence the lane is broken), or a failure
// the rate guard weighs like any other.
type CountMode int

const (
	CountFailure CountMode = iota
	CountNone
)

// UpstreamClass is the gateway's reading of one upstream error text. Known is
// false when no rule matched and the generic status-code rules apply.
type UpstreamClass struct {
	Known      bool
	Failover   bool
	Count      CountMode
	DisableNow bool
	// Provider marks a fault every lane of the host shares right now.
	Provider bool
	// OutOfCredit marks our balance at the upstream as spent: the retest holds the
	// lane off for ChannelCreditReenableHoldSeconds instead of trusting a small probe.
	OutOfCredit bool
	// Cooldown skips the lane for a growing period even when the failure still
	// counts: a flapping upstream is passed over, a dead one still trips the guard.
	Cooldown bool
	// ContextCap marks a prompt the lane cannot take: its size becomes the lane's
	// learned ceiling and bigger prompts route past it.
	ContextCap bool
	// Shared marks a state every lane of the upstream is in at once (a guest
	// throttle metered across all exits): pulling the lane that answered changes
	// nothing except shrinking the pool the retry walks, so it is never disabled
	// for it.
	Shared bool
	// SeriesWide marks a refusal of this request that every shard of a shared shard
	// series repeats (they front one endpoint): the retry skips the rest of the series.
	// 148 users got a 6,000 character cap from six cfp shards in a row while the one
	// lane without it was never tried (2026-12-02).
	SeriesWide bool
	// Window skips the lane for this long with no strike: a quota that refills on
	// the clock is spent, not failing, so the doubling Cooldown ladder is wrong for it.
	Window time.Duration
}

// Our own capacity sentences, named so a free model that is full can add what else works.
const (
	rateLimitedMessage          = "This model is rate limited right now. Nothing is used up on your side. Try again in a few moments."
	providersRateLimitedMessage = "The providers for this model are rate limited right now. Nothing is used up on your side. Try again in a little while."
	atCapacityMessage           = "This model is at capacity right now. Nothing is used up on your side. Try again in a few moments."
	providerAtCapacityMessage   = "This provider is at capacity right now. Nothing is used up on your side. Retry in a moment, or pick another provider for this model."
	noCapacityMessage           = "This provider has no capacity for that model right now. Retry and another provider will pick it up."
	providerFullMessage         = "This model's provider is full right now. Nothing is used up on your side. Retry and another provider will take it, or try again in a few minutes."
)

type upstreamRule struct {
	markers []string
	class   UpstreamClass
	// userMessage replaces the upstream's own text on its way to the client. Every
	// rule carries one: the sentence a customer reads is part of deciding what an
	// upstream state means, not an afterthought, and a marker added without one
	// silently ships somebody else's wording (often in Chinese) to our users.
	userMessage string
	// withDetail appends the upstream's own English reason when it names something
	// the customer can act on ("Parameter 'temperature'=1.05 is not supported for
	// kimi-k3 model"): the sentence alone told a customer pinned to one lane to
	// retry, and every retry failed the same way (2026-11-30).
	withDetail bool
}

// Ordered: the first rule whose marker is in the message wins. Every marker is
// lowercase; the message is lowercased before matching.
//
// Matched on the text alone, never on which upstream sent it. These sentences
// say what happened ("circuit breaker cooling", "raised its price", "exceeds the
// processable range") and the right action follows from that meaning wherever it
// comes from, so scoping them to a host would only narrow a correct rule.
//
// Reseller platforms wrap every merchant state in one error type and the only
// stable discriminator is the 原因 sentence. Their statuses lie: "pinned merchant
// busy/cooling" and "merchant rejects the request" arrive as 400, which the
// generic rules read as a malformed request and never fail over.
var upstreamRules = []upstreamRule{
	// Operator markers come first: one is added to override how a built-in rule reads that text.
	{markers: operation_setting.MinuteWindowMarkers, class: UpstreamClass{Known: true, Failover: true, Count: CountNone, Window: time.Minute}, userMessage: "This model is at its provider's per minute limit right now. Nothing is used up on your side. Try again in a minute."},
	{markers: operation_setting.QuarterHourWindowMarkers, class: UpstreamClass{Known: true, Failover: true, Count: CountNone, Window: 15 * time.Minute}, userMessage: "This model is at its provider's hourly limit right now. Nothing is used up on your side. Retry and another provider will take it."},
	// A marketplace lane's discount floor found no seller cheap enough: the market is
	// out of stock at our price, not rate limiting. A minute-window rule used to claim
	// it was a per minute limit (2026-11-25).
	{markers: []string{"no marketplace sellers currently meet the minimum", "below your minimum"}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone, Window: 5 * time.Minute}, userMessage: "This provider has no seller at its price right now. Retry and another provider will pick it up, or pick another provider."},
	// The upstream's own backend crashed and said so at HTTP 400 (a reseller on 2026-10-12:
	// "Database error: (...UndefinedColumn) column users.discord_id does not exist"):
	// nothing about the request is wrong, a sibling serves it, and the SQL stays out
	// of the customer's reply.
	{markers: []string{"database error:", "undefinedcolumn"}, class: UpstreamClass{Known: true, Failover: true, Count: CountFailure, Cooldown: true}, userMessage: "The provider's own server had an internal error. Nothing is wrong with your request: retry and another provider will pick it up."},
	// Reseller, platform-wide protective throttle: every lane on it answers the same 503
	// for the next seconds, so counting it per lane mass-disables healthy merchants.
	{markers: []string{"平台正在进行保护性限流"}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone, Cooldown: true, Provider: true}, userMessage: "The provider is throttling every request right now. Nothing is wrong with your request or your balance. Try again in a moment."},
	// Reseller, request over this merchant's context budget: another merchant serves it.
	{markers: []string{"超过了可处理范围"}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone, ContextCap: true}, userMessage: "This request is longer than the provider could accept. Shorten the conversation or lower max_tokens, then retry."},
	// Reseller, merchant rate limited.
	{markers: []string{"该商家上游正在限流"}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone, Cooldown: true}, userMessage: providersRateLimitedMessage},
	// Reseller, the merchant is fused on their side for a cooldown: every further try
	// during it fails, so the lane leaves rotation now and the probe brings it back.
	{markers: []string{"熔断冷却"}, class: UpstreamClass{Known: true, Failover: true, DisableNow: true}, userMessage: "The provider put this route into a cooldown. We have taken it out of rotation, so retry and another provider will pick it up."},
	// Reseller, lane-fatal states: capability blocked, price raised and the pin
	// suspended, our token refused, model gone from the merchant.
	{markers: []string{"暂时无法访问该商家的上游能力", "上调了价格", "账号或令牌状态不允许", "未开放或找不到该模型"}, class: UpstreamClass{Known: true, Failover: true, DisableNow: true}, userMessage: "This provider can no longer serve this model. We have removed it from rotation, so retry and another provider will take it."},
	// Reseller, pinned merchant busy or cooling (masked as 400 a third of the time)
	// and merchant rejecting the request's parameters or capability: a sibling
	// merchant serves the same body, and a lane doing this all day is dead.
	// Cooled as well as counted: the body says the merchant is busy or cooling, so
	// sending it the next request immediately just buys another failure. A healthy
	// lane sheds the strike on its next success, so only real bursts bite.
	// "该商家没有提供所请求的模型或接口" is the merchant's own upstream answering 404 for a
	// model it lists; one lane alternated it with passes (20 fails, 86 ok) and stayed in rotation.
	{markers: []string{"您固定的商家当前处于繁忙", "该商家拒绝了本次请求", "该商家上游返回了错误", "该商家没有提供所请求的模型或接口"}, class: UpstreamClass{Known: true, Failover: true, Count: CountFailure, Cooldown: true}, userMessage: "The provider is busy or refused this request. Retrying usually lands on a different provider."},
	// Google's paid-tier 403 arrives intermittently on lanes that pass in between
	// (one lane: 9 of these against 50 passes in 12h), so it cools instead of disabling.
	{markers: []string{"requires an eligible paid billing account"}, class: UpstreamClass{Known: true, Failover: true, Count: CountFailure, Cooldown: true}, userMessage: "This provider could not serve that model on this attempt. Retry and another provider will pick it up."},
	// Reseller, the merchant's own wallet or plan cannot fund the call ("请充值").
	// "您已超过输入 tokens 配额" is the same state metered differently: it fires on
	// prompts as small as 2 tokens, so it is the merchant's allowance, not this
	// request's size. Pulled on the first answer, and the whole host cools: on
	// 2026-09-25 our own balance at a reseller ran out and a counted rule kept every lane on it in
	// rotation for five hours while each request walked several of them. A lane that
	// only flapped comes back through the scheduled retest.
	{markers: []string{"可用额度不足", "您已超过输入 tokens 配额", "account quota is insufficient"}, class: UpstreamClass{Known: true, Failover: true, DisableNow: true, OutOfCredit: true, Provider: true}, userMessage: "This provider ran out of credit on their side. That is on us, not you: retry and the request goes to another provider."},
	// The upstream balance is gone (a reseller adds "and will not recover soon"),
	// or our account there is banned.
	{markers: []string{"上游账户余额不足", "账号处于封禁状态", "insufficient balance", "no credits available", "may have insufficient balance", "insufficient free or premium credits", "balance is exhausted (0 tokens remaining)", "credits remaining, not enough to fulfill this request", "api key suspended due to insufficient credit"}, class: UpstreamClass{Known: true, Failover: true, DisableNow: true, OutOfCredit: true}, userMessage: "This provider can no longer take requests from us. We have taken it out of rotation, so please retry."},
	// Our account at the upstream is banned, flagged or deactivated. At 403 the status
	// defaults only rate gate it, and a spared modality never trips that gate: one
	// embedding lane failed 151 times with no success in seven weeks, and ten lanes
	// answered "unusual activity" 2,196 times without one success (to 2026-12-20).
	// A lane that only flapped comes back through the scheduled retest.
	{markers: []string{"user has been banned (request id", "we've detected unusual activity on your account. access has been temporarily restricted", "your account is not active, so this api key can't be used", "your account is suspended, so api requests are refused"}, class: UpstreamClass{Known: true, Failover: true, DisableNow: true}, userMessage: "This provider can no longer take requests from us. We have taken it out of rotation, so please retry."},
	// Reseller, platform-wide faults every lane on the host answers together (auth
	// database degraded, CPU admission, no channel found, platform concurrency):
	// 290 rows across 55 lanes in three minutes on 2026-09-16. Counted per lane
	// they read as 55 broken merchants.
	{markers: []string{"认证数据库降级队列已满", "cpu 使用率超过平台准入阈值", "平台当前没有找到满足", "请求过多、并发过高", "请求体内存保护已触发", "平台公共依赖暂时不可用"}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone, Cooldown: true, Provider: true}, userMessage: "The provider platform is having trouble right now, not your request. Try again in a moment."},
	// Reseller, this merchant's channel cannot speak the request's protocol, and
	// the relay layer between us returned a broken reply (arrives as 404, 502, 400
	// or 520, so no status default covers every form): a sibling serves it and a
	// lane doing it all day is dead.
	{markers: []string{"协议能力与本次请求不匹配", "上游服务、网络链路或代理返回异常响应", "模型请求失败，请稍后重试或更换模型", "当前请求未成功", "对话失败"}, class: UpstreamClass{Known: true, Failover: true, Count: CountFailure, Cooldown: true}, userMessage: "The provider could not handle this request. Retry and it will go to a different one."},
	// The platform already paused a merchant that kept failing this model, or every
	// candidate it could route to failed: the lane is cooling, not dead.
	{markers: []string{"持续失败，平台已暂停", "智能路由候选均请求失败", "所有回退分组均不可用"}, class: UpstreamClass{Known: true, Failover: true, Count: CountFailure, Cooldown: true}, userMessage: "The provider paused this route after repeated failures. Retry and another provider will pick it up."},
	{markers: []string{"负载已饱和", "该模型当前访问量过大", "请求暂时未能完成，请稍后重试", "当前模型服务暂不可用", "请等待其他对话生成完毕", "the selected model is temporarily unavailable", "this model is currently experiencing high demand", "worker local total request limit reached", "upstream connection failed before the request could be processed"}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone, Cooldown: true}, userMessage: "The provider is overloaded right now. Retry and another provider will pick it up."},
	// A relay running new-api answers this when none of its own channels serves the
	// model for that group: the lane is empty, not refusing the request.
	{markers: []string{"的可用渠道不存在", "的可用管道不存在", "无可用渠道", "no available channel for model"}, class: UpstreamClass{Known: true, Failover: true, Count: CountFailure, Cooldown: true}, userMessage: noCapacityMessage},
	// An aggregator key that is not allowed the model or has spent its daily cap, and a
	// pinned host that stopped selling it. Counted, not disabled at once: a caller's own
	// provider preference can produce the last one on a healthy lane.
	{markers: []string{"matching your guardrail restrictions and data policy", "openrouter_guardrail_budget", "no allowed providers are available for the selected model"}, class: UpstreamClass{Known: true, Failover: true, Count: CountFailure, Cooldown: true}, userMessage: "This provider is not available for that model right now. That is on us, not your prompt. Retry and another provider will pick it up."},
	// A marketplace merchant that delisted the model: the pinned lane can never serve it again.
	{markers: []string{"fixed_merchant_marketplace_listing_unavailable", "该商家未上架或未开放本次请求的模型能力"}, class: UpstreamClass{Known: true, Failover: true, DisableNow: true}, userMessage: "This provider no longer offers that model. Retry and another provider will pick it up."},
	{markers: []string{"等待响应超时", "上游响应超时", "未接收到上游响应内容", "upstream failed: no completion within"}, class: UpstreamClass{Known: true, Failover: true, Count: CountFailure, Cooldown: true}, userMessage: "The provider took too long to answer. Retry and another provider will pick it up."},
	{markers: []string{"sensitive words detected", "内容不符合安全策略", "请求内容未通过安全检查", "this request contains content that is not allowed", promptFilterNotice, geminiRefusalNotice}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone}, userMessage: "This provider refused the prompt on content grounds. Retrying may reach one that accepts it; otherwise rephrase it."},
	{markers: []string{"免费点数不足", "预扣费额度失败", "failed to pre-consume quota", "当前商户余额不足", "insufficient user quota", "user quota is not enough", "allowance exhausted"}, class: UpstreamClass{Known: true, Failover: true, DisableNow: true, OutOfCredit: true, Provider: true}, userMessage: "This provider ran out of credit on their side. That is on us, not you: retry and the request goes to another provider."},
	{markers: []string{"的价格尚未由管理员配置", "该商家渠道已暂停、下架或不存在"}, class: UpstreamClass{Known: true, Failover: true, DisableNow: true}, userMessage: "This provider can no longer serve this model. We have removed it from rotation, so retry and another provider will take it."},
	{markers: []string{"智能路由流式响应中途失败"}, class: UpstreamClass{Known: true, Failover: true, Count: CountFailure}, userMessage: "The provider dropped the response partway through. Please send the request again."},
	// A merchant answering a generic "parameters incorrect" to normal requests is faulty,
	// not the request: one seller refused 30 to 80% of requests on four models while its
	// siblings served the same bodies (2026-11-22). Counted and cooled so it leaves rotation.
	{markers: []string{"请求参数不正确，请检查请求体", "请求未能完成，请检查请求参数"}, class: UpstreamClass{Known: true, Failover: true, Count: CountFailure, Cooldown: true}, userMessage: "This provider rejected one of the request's parameters. Retry and it will go to a provider that accepts it."},
	// The reseller wraps its own content filter in the capability sentence below, so
	// it is matched first: the customer has to change the prompt, not a parameter.
	{markers: []string{"datainspectionfailed"}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone}, userMessage: "This provider refused the prompt on content grounds. Retrying may reach one that accepts it; otherwise rephrase it."},
	{markers: []string{"限制小数点", "image_url格式错误", "当前模型或商家不支持请求中的能力", "上游渠道拒绝了图片请求", "inference request is invalid (", "sampling is not supported", "extra inputs are not permitted", "add a supported thinking field to each assistant message"}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone}, userMessage: "This provider rejected one of the request's parameters. Change or drop it, or retry and another provider may accept it.", withDetail: true},
	{markers: []string{"当前会话被上游安全策略封锁"}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone}, userMessage: "The provider's safety policy blocked this conversation. Retry to reach another provider, or start a new chat."},
	{markers: []string{"提示词或参考图此前已被上游内容审核拒绝", "提示词安全审计拒绝了本次请求"}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone}, userMessage: "This provider refused the prompt on content grounds. Retrying may reach one that accepts it; otherwise rephrase it."},
	{markers: []string{"免费请求额度已用完", "额度已用尽"}, class: UpstreamClass{Known: true, Failover: true, DisableNow: true}, userMessage: "This provider's free allowance is used up until it resets. It has left rotation, so please retry and another provider will take it."},
	{markers: []string{"api key 无效", "上游认证失败、密钥无效或账号被限制"}, class: UpstreamClass{Known: true, Failover: true, DisableNow: true}, userMessage: "This provider's credentials stopped working. It has left rotation, so please retry."},

	// Strict schema hosts refuse request shapes other lanes take: non-text
	// content parts, or echoed reasoning_content. The lane is healthy, only this
	// request does not fit it, so a sibling serves it and nothing is counted.
	// One reseller pool answers a PDF file part with a bare 11101 of this text.
	{markers: []string{"type is invalid, allowed values: ['text']", "extra inputs are not permitted", "invalid request parameters. please check and retry"}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone}, userMessage: "This provider cannot take part of your request (an image, file or reasoning block). Retry and it will go to a provider that accepts it."},

	// Any host, the route or model is simply not there: a Go mux "404 page not
	// found" from a relay whose handler is gone, or a gateway naming the model as
	// nonexistent. Deterministic for this lane, and the failure-RATE guard never
	// trips on it while the lane still serves other requests: one free lane answered it 106
	// times against 700 successes on 2026-09-21 and stayed enabled all day. The
	// disabled-channel retest brings the lane back once the route answers again.
	{markers: []string{"404 page not found", "please use an exact model id", "` does not exist", ":free not supported"}, class: UpstreamClass{Known: true, Failover: true, DisableNow: true}, userMessage: "This provider no longer serves that model. It has left rotation, so please retry."},
	// A retired model: NVIDIA answers 410 "has reached its end of life on <date>
	// and is no longer available". Nothing about it clears, and read as an
	// unknown error it counted nothing: three lanes failed 18,600 requests in ten
	// hours on 2026-09-21 and stayed enabled.
	{markers: []string{"reached its end of life", "has been retired", "has been deprecated and is no longer", "has been deprecated. please use one of the available models"}, class: UpstreamClass{Known: true, Failover: true, DisableNow: true}, userMessage: "This provider has retired that model. It has left rotation, so please retry."},
	// Google's answer to a deleted or revoked key comes as a 400, so nothing counted it: one lane passed
	// it to users 5,142 times in 24h to 2026-09-28 and that lane stayed enabled.
	{markers: []string{"api key not found. please pass a valid api key", "api key not valid. please pass a valid api key"}, class: UpstreamClass{Known: true, Failover: true, DisableNow: true}, userMessage: "This provider's credentials stopped working. It has left rotation, so please retry."},
	// A reseller refusing a model outright answers 403, which neither failed over nor counted: both
	// gpt-6-astra lanes of one reseller returned it 253 times in 3h on 2026-09-30 while five other lanes served.
	{markers: []string{"拒绝，服务暂时不可用，请联系管理员"}, class: UpstreamClass{Known: true, Failover: true, DisableNow: true}, userMessage: "This provider stopped serving that model. It has left rotation, so please retry."},
	// xAI refuses a stale Grok CLI identity with 426 until the relay updates it: two relays'
	// grok lanes answered only this from 2026-09-30 20:39, 0 successes, and stayed enabled.
	{markers: []string{"grok cli version"}, class: UpstreamClass{Known: true, Failover: true, DisableNow: true}, userMessage: "This provider's upstream client is out of date. It has left rotation, so please retry."},
	// A free allowance spent until its daily or monthly reset fails every request until then, and a
	// sole lane is never pulled on rate: one sole lane stayed listed through 367 of these in two days.
	{markers: []string{"free tier limit reached", "credits exhausted. please visit the link below to purchase add-on packs", "deepai daily request cap for this account is used up", "deepai daily theos used up", "clixad daily free credits are used up", "clixad daily free budget for", "free usage window reached (", "1min.ai credits are used up", "minimax code daily credits are used up", "accio credits are used up", "zcode daily tokens are used up", "zcode client version refused, lane paused", "daily limit reached and no permanent credit", "too many tokens per day", "daily free quota for the model", "used up your daily free allocation of", "today's free-model token quota", "free-models-per-day", "api calls / month", "reached your monthly usage limit", "you exceeded your current quota", "you have reached the daily limit of", "free requests. they refill at", "бесплатные пользователи могут выполнять не более"}, class: UpstreamClass{Known: true, Failover: true, DisableNow: true}, userMessage: "This provider's free allowance is used up until it resets. It has left rotation, so please retry and another provider will take it."},
	// A demo site fronted by our proxy shards caps the messages per conversation:
	// the customer's long chat is refused, the lane is fine. Its 502 read as a
	// lane failure disabled ten of those lanes on 2026-09-21 at half their traffic.
	{markers: []string{"demo is limited to"}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone, SeriesWide: true}, userMessage: "This provider caps the number of messages in one conversation. Start a new conversation, or retry and another provider will take it."},
	// The same demo caps the LAST user message at 6000 characters (the system
	// prompt and earlier turns are not counted), so it is not a context ceiling:
	// learning one from the whole prompt would route every long chat past a lane
	// that serves them. Arrives as 400, which alone never fails over.
	{markers: []string{"prompt too long (max "}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone, SeriesWide: true}, userMessage: "This provider limits the length of a single message. Shorten your last message, or retry and another provider will take it."},
	// One upstream's per minute cap on one model (3021) is one budget for every caller
	// of the account behind a lane, and it refills each minute. On the doubling
	// Cooldown all eight of its glm-5.3 lanes sat out ten minutes at a time and the
	// model left the catalog (2026-09-21); one window per hit follows the cap.
	{markers: []string{"inference request per min rate reached"}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone, Shared: true, Window: time.Minute}, userMessage: "This model is at its provider's per minute limit right now. Nothing is used up on your side. Try again in a minute."},
	// Per key and per address caps that refill each minute: free tiers metered per key
	// (5 to 6 RPM) or per address (100 a minute per exit, relayed by our proxy), and
	// free keys allowed one request in flight 7s apart (that cap is a 403). The
	// markers that name an upstream come from MINUTE_WINDOW_MARKERS. The generic rate limit rule below would double the
	// sit out up to ten minutes.
	{markers: []string{"free tier rate limit (", "account per-minute rate limit exceeded (", "duck.ai rate limit exceeded (err_rate_limit)", "upstream is rate limited right now. please retry in a moment", "rate limit exceeded: 10/10 requests per minute"}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone, Window: time.Minute}, userMessage: "This model is at its provider's per minute limit right now. Nothing is used up on your side. Try again in a minute."},
	// One upstream admits signed-in and paid accounts first; an anonymous key at peak gets
	// this for minutes at a time, and its text carried its signup link and model
	// list straight to our users (2026-10-04, glm-5.3-flash:free).
	{markers: []string{"at concurrency capacity. signed-in and paid accounts are admitted first", "duck.ai daily limit for this exit is used up"}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone, Window: 5 * time.Minute}, userMessage: providerFullMessage},
	// A free key capped per hour across all its free ids (a 403) disabled six of
	// eight lanes within minutes of their first sync (2026-09-26). Markers from
	// QUARTER_HOUR_WINDOW_MARKERS.
	// An image horde's filter answer. Asking again lengthens the timeout of our address.
	{markers: []string{"this prompt appears to violate our terms of service", "to prevent generation of unethical images"}, class: UpstreamClass{Known: true, Failover: false, Count: CountNone}, userMessage: "The provider of this image model rejected this prompt under its content rules. Please do not send it again. These image models are paused for you for up to 24 hours, other image models still work."},
	// An image horde puts an address into timeout after rejected prompts and says for how
	// long (UpstreamWindow reads it). Each server has its own address and its own clock.
	{markers: []string{"due to abuse prevention, your ip address has been put into timeout"}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone, Window: 5 * time.Minute}, userMessage: providerFullMessage},
	// Our own proxy shards announce an exhausted hourly allowance this way.
	{markers: []string{"shard exit at rph limit", "sign up for free to continue"}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone, Window: 15 * time.Minute}, userMessage: "This model is at its provider's hourly limit right now. Nothing is used up on your side. Retry and another provider will take it."},
	// A free lane whose upstream keeps answering that free capacity is limited
	// and paid credits lift it: a 429 in words, but one lane failed 583
	// requests against 15 successes all day, so it counts toward the guard.
	{markers: []string{"add credits for higher, more stable limits"}, class: UpstreamClass{Known: true, Failover: true, Count: CountFailure, Cooldown: true}, userMessage: atCapacityMessage},
	// Any host, the name did not resolve: nothing this lane serves can be reached
	// until the record is back, so it leaves rotation at the first failure instead
	// of waiting for the rate guard. a reseller host rotates its CNAME between backends
	// and landed on one with no record on 2026-09-16: 2,000 failures in seven
	// minutes on lanes that stayed enabled throughout. Only the lane that saw the
	// error is pulled, and the disabled-channel retest brings it back on its own.
	{markers: []string{"no such host", "server misbehaving"}, class: UpstreamClass{Known: true, Failover: true, DisableNow: true}, userMessage: "We could not reach that provider at all. It has left rotation, so please retry."},
	// Any host, the TLS handshake could not be trusted: nothing may be sent through
	// it, and the answer is never to skip verification (an untrusted certificate and
	// an interception look identical from here). a reseller host began serving a cert from
	// a private "Cyber Inc." CA at 21:23 UTC on 2026-09-15 and every lane on it
	// failed. Same treatment as an unresolvable name: the lane leaves rotation now
	// and the retest brings it back when the chain verifies again.
	{markers: []string{"certificate signed by unknown authority", "failed to verify certificate", "certificate has expired", "certificate is not valid for any names"}, class: UpstreamClass{Known: true, Failover: true, DisableNow: true}, userMessage: "We could not open a trusted connection to that provider, so your request was never sent. It has left rotation, please retry."},
	// Any host, the far end aborted the handshake itself (internal error, handshake
	// failure, unrecognized name): that host emitted these alongside the bad certificate
	// while it was down for maintenance. Nothing can be sent over a handshake that
	// never completed, so the lane leaves rotation and the retest returns it.
	{markers: []string{"remote error: tls:"}, class: UpstreamClass{Known: true, Failover: true, DisableNow: true}, userMessage: "The provider dropped the connection before it was established. It has left rotation, please retry."},

	// Our own lane proxies: the shard's slots are full or the
	// upstream handed back empty frames, which is what a web guest throttle
	// looks like from inside the tunnel. A capacity state of the shard, not a
	// broken lane: 108 of these reached users in five minutes on 2026-09-21 while
	// the generic 503 default counted every one and pulled the lane.
	// Gemini web answers a guest 405 on about one call in seven per shard while
	// busier shards see none; three in a row pulled half the gemini lanes on 2026-10-30.
	{markers: []string{"upstream returned an empty answer", "free model capacity exhausted", "upstream returned http 405"}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone, Cooldown: true}, userMessage: atCapacityMessage},
	// Full slots refill as answers finish; on the rate gate they pulled most lanes
	// of two shard series on 2026-10-30 while those shards were serving.
	{markers: []string{"shard busy, retry on another shard", "shard exit at concurrent limit", "this account already has a request running"}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone, Window: 30 * time.Second}, userMessage: atCapacityMessage},
	// Any host, rate limits and capacity: fail over, count nothing. One host alone
	// produced 190k of these in a week; each one disabled a lane the probe
	// re-enabled five minutes later.
	// A web guest throttle. As DisableNow it held 166 of 167 lanes of a series off on
	// 2026-10-30 while 15 of 53 shards answered; the needed run of passing probes
	// rarely lands at that rate. The proxy now answers it in under a second, so a
	// short window fails over at once without the 2026-09-23 first byte stalls.
	{markers: []string{"请求过于频繁", "当前访客资源不足"}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone, Window: 3 * time.Minute}, userMessage: rateLimitedMessage},
	{markers: []string{"per 1 second", "parallel requests (", "rate limit reached", "rate limit exceeded", "resource has been exhausted", "temporarily overloaded", "this model is busy right now", "rate_limit_exceeded", "并发上限", "总请求数限制", "上游返回频率限制", "上游文件上传额度已达到限制"}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone, Cooldown: true}, userMessage: rateLimitedMessage},
	// Any host, the lane cannot serve this model's requests at all (unsupported
	// parameter, wrong model id, audio model behind a chat route): deterministic
	// for this lane only, so fail over AND let the rate guard pull it.
	{markers: []string{"does not support the requested parameter", "input should be '"}, class: UpstreamClass{Known: true, Failover: true, Count: CountFailure}, userMessage: "The provider rejected one of this request's parameters. Retry to reach a different provider, or drop the unusual parameter."},
	// Any host, the client called an audio model on the chat route: every sibling
	// answers the same, and the lane did nothing wrong.
	// Any host, the upstream's content filter ended the conversation. Arrives as 400
	// and 502 in equal measure across 11 lanes, so the status defaults counted half
	// of it against lanes that did nothing wrong. The prompt caused it, not the lane.
	{markers: []string{"检测到该会话包含敏感信息"}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone}, userMessage: "The provider's content filter closed this conversation. Rephrasing the last message usually clears it."},
	// The gateway's own sentence for a stream the provider cut before its last chunk.
	// Message only: the lane keeps the 5xx default reading.
	{markers: []string{"the provider ended this reply before it finished"}, userMessage: "The provider ended this reply before it finished, so it was not charged. Send it again."},
	{markers: []string{"does not support chat completions", "or is not supported for generatecontent", "model was not found. make sure you are using the correct endpoint"}, class: UpstreamClass{Known: true, Failover: false, Count: CountNone}, userMessage: "This model cannot be called from the chat completions endpoint."},

	// One provider's own length cap, not the request's: duck.ai answers a 20k token chat with
	// "input too long (ERR_CONVERSATION_LIMIT)" at 400, which stopped the request with four
	// longer-context gemma lanes untried (2026-12-01). The size becomes the lane's learned ceiling.
	{markers: []string{"input terlalu besar untuk model gratis", "input too long (err_", "context is too long"}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone, ContextCap: true}, userMessage: "This request is longer than the provider could accept. Shorten the conversation or lower max_tokens, then retry."},

	// Wording only, below this line: these texts reached customers verbatim (7,354
	// failed requests in raw Chinese and 374k in upstream English in November 2026),
	// but how a lane is treated for them is already right under the status defaults,
	// so the class stays zero and ClassifyUpstreamError falls through to those.
	// Last in the table so a rule above that also classifies the text wins.
	{markers: []string{"已达到 maxoutputtokens 上限"}, userMessage: "The model used its whole output budget before writing any visible text. Raise max_tokens and retry."},
	{markers: []string{"缺少有效的 prompt"}, userMessage: "The provider received an empty prompt. Add a description and retry."},
	{markers: []string{"我无法提供关于您提问内容的建议", "安全策略限制", "请求被策略拒绝", "内容安全策略拦截", "生成的图片可能违反", "blocked by gemini's filters", "未能通过内容安全校验", "本次未能生成图片", "image_safety"}, userMessage: "This provider refused the prompt on content grounds. Retrying may reach one that accepts it; otherwise rephrase it."},
	{markers: []string{"附件需要账户 drive 授权"}, userMessage: "This provider cannot read file attachments for this model. Send it without the attachment, or pick another provider for this model."},
	{markers: []string{"该商家近期拒绝过与本次相近大小的请求"}, userMessage: "This provider recently refused requests this large. Shorten the conversation, or pick another provider for this model."},
	{markers: []string{"session_turn_limit_exceeded"}, userMessage: "This provider caps the number of turns in one conversation. Start a new chat or compact the history, or pick another provider for this model."},
	{markers: []string{"roleplay_not_allowed"}, userMessage: "This provider only accepts coding requests and refused this one. Pick another provider for this model."},
	{markers: []string{"用户额度不足"}, userMessage: "This provider ran out of credit on their side. That is on us, not you: retry, or pick another provider for this model."},
	{markers: []string{"规定时间内没有返回有效响应"}, userMessage: "The provider took too long to answer. Retry, or pick another provider for this model. A shorter conversation also helps."},
	// Upstream accounts' own allowances: customers read "your free usage is used
	// up, add credits" as their balance with us.
	{markers: []string{"per day (beijing time) for this key", "免费账号每日最多消耗", "today's free usage is used up", "free model limit reached", "daily free-model limit reached", "the daily free limit of", "daily token limit reached for this free model", "daily request limit reached", "your free token allowance has been reached", "daily token quota exceeded", "daily token quota is insufficient", "you have used up today's text quota", "free model request limit reached"}, userMessage: "This provider's free allowance for this model is used up until it resets. Nothing is used up on your side. Retry, or pick another provider for this model."},
	{markers: []string{"requests in progress. wait for one to finish", "requests in progress. no slot freed up", "your organization reached its limit of concurrent requests", "your account has reached its request budget", "you have reached the request limit: maximum", "you've hit the rate limit for free models", "too many requests after rate-limit", "please wait and consider throttling", "inference exceeds tpm/rpm limit", "the request rate limit has been reached", "您的账户已达到速率限制", "目前请求量超限"}, userMessage: unreadUpstreamMessageRate},
	{markers: []string{"并发容量已满", "号池暂无可用账号容量", "当前模型暂时无可用资源", "当前服务繁忙", "服务繁忙", "服务暂时不可用", "免费账号同时最多执行", "provider capacity is exhausted", "no provider is available", "service temporarily unavailable", "content safety screening is temporarily unavailable", "o modelo grátis está temporariamente indisponível", "free models share a limited site-wide capacity", "the service returned an error. please retry later", "internal error encountered"}, userMessage: providerAtCapacityMessage},
	{markers: []string{"the site owner has blocked access based on your browser's signature", "error code: 1010"}, userMessage: "This provider refused our access right now. Your account is fine. Retry, or pick another provider for this model."},
	{markers: []string{"固定商家的市场商品不可用", "请求的模型不存在或暂未开放", "未指定模型名称", "当前权限不允许使用所请求的模型", "下不允许使用该协议", "refers to a model, but was provided in the 'agent' field", "is deactivated. it needs to be activated"}, userMessage: "This provider does not offer that model right now. Retry, or pick another provider for this model."},
	{markers: []string{"号池上游拒绝了本次请求", "上游拒绝了本次请求的参数", "参数非法", "请求参数无效：", "max_tokens must be at most", "input should be less than or equal to", "invalid reasoning_effort", "not currently supported", "is not supported by any endpoint", "max_tokens parameter is illegal", "is not supported for"}, userMessage: "This provider rejected one of the request's parameters. Change or drop it, or pick another provider for this model.", withDetail: true},
	// The reseller's generic wrappers; the specific reason, when it has one, sits in their 上游说明 or 原因 sentence.
	{markers: []string{"暂时无法连接该商家的上游服务", "上游请求失败", "服务请求错误", "没有可用token", "模型无返回结果", "空回不计费", "发送前渠道守卫拒绝了当前渠道", "限流检查暂时不可用", "当前固定商家暂不可用", "固定商家当前不可用", "当前商家暂时不可用", "no permission to access group", "系统异常"}, userMessage: "This provider could not serve the request right now. Nothing is used up on your side. Retry, or pick another provider for this model.", withDetail: true},
	// Free and daily allowances in each upstream's own wording, read from 60 days of error logs (2026-12-13).
	{markers: []string{"daily token quota exhausted", "free weekly usage limit", "usage limit for the current free model", "today's text quota", "daily free usage limit reached", "day limit(", "included allowance for", "weekly free usage is used up", "daily free model token limit", "free token allowance for this model", "free quota is used up", "daily usage limit exceeded", "daily limit reached", "free-tier daily limit reached", "kuota gratis harian habis", "limit of the free model quota", "hit the rate limit for free models"}, class: UpstreamClass{Known: true, Failover: true, DisableNow: true}, userMessage: "This provider's free allowance is used up until it resets. It has left rotation, so please retry and another provider will take it."},
	{markers: []string{"too many concurrent requests", "concurrent request limit reached", "requests at once and", "rpm exhausted", "temporarily rate-limited upstream", "is rate-limiting requests for this model", "total request limit", "exceeded the call rate limit", "rate limit error", "rate-limited or rejected the request", "retry after the retry-after delay", "the lane is busy right now", "every provider within your price limit is busy", "out of quota or cooling down until their limits reset", "free models are busy right now", "todos os modelos grátis estão no limite"}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone, Cooldown: true}, userMessage: rateLimitedMessage},
	{markers: []string{"server is overloaded", "is overloaded right now", "servers are currently overloaded", "model_queue_full", "model_high_demand", "model_queue_time", "the model is at capacity", "service is busy right now", "at its concurrent-request capacity", "request budgets are temporarily unavailable", "is temporarily unavailable", "no devshard runtimes available", "no available sellers for model", "no upstream target is available", "the model service is temporarily unavailable", "the model provider could not complete the request"}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone, Cooldown: true}, userMessage: atCapacityMessage},
	// Transport faults and error pages: the lane failed, not the request.
	{markers: []string{"websocket error", "econnreset", "timeout awaiting response headers", "stopped after 10 redirects", "invalid character '<' looking for beginning of value", "<!doctype html", "unexpected end of json input", "upstream stream interrupted", "no text found in upstream response", "the origin web server returned an invalid or incomplete response", "refused_stream", "upstream returned an error mid-stream", "upstream request failed", "internal server error", "bad response status code", "answered its own error prose", "invalid typesafe answers", "all accounts failed", "the model failed while generating a response", "the model failed to generate a response", "openai_error", "upstream error"}, class: UpstreamClass{Known: true, Failover: true, Count: CountFailure, Cooldown: true}, userMessage: "The provider is busy or refused this request. Retrying usually lands on a different provider."},
	{markers: []string{"is no longer available on", "unknown provider for model", "has no upstream endpoint url configured", "is currently unavailable.", "the requested model is not available", "degraded function cannot be invoked", "catalog is unavailable", "no worker can fulfill this request"}, class: UpstreamClass{Known: true, Failover: true, DisableNow: true}, userMessage: "This provider can no longer serve this model. We have removed it from rotation, so retry and another provider will take it."},
	{markers: []string{"api token authentication failed", "returned no conduit token"}, class: UpstreamClass{Known: true, Failover: true, DisableNow: true}, userMessage: "This provider's credentials stopped working. It has left rotation, so please retry."},
	{markers: []string{"input_sensitive", "content safety screening", "prompt or image unsafe", "is considered unsafe", "did not pass safety review", "same content was rejected by the upstream provider"}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone}, userMessage: "This provider refused the prompt on content grounds. Retrying may reach one that accepts it; otherwise rephrase it."},
	{markers: []string{"messages you submitted were too long", "request body too large", "maximum context length is", "input token count exceeds the maximum", "exceeded this model cont", "longer than the free tier allows for a single request", "maximum input length is", "beyond the model's context limit", "free plan allows"}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone, ContextCap: true}, userMessage: "This request is longer than the provider could accept. Shorten the conversation or lower max_tokens, then retry."},
	{markers: []string{"is unsupported", "unknown parameter", "must be one of", "invalid value for", "unsupported message field", "must not be empty", "must be a string", "system message must be at the beginning", "requests ending with a model turn", "empty content is not allowed", "thought_signature", "too many messages (max", "must be less than or equal to", "penalty is not enabled", "duplicate field", "is an image model", "does not support vision input", "invalid image or video input", "unsupported input or output modalities", "literal_error", "is invalid, allowed values", "exceeds limit"}, class: UpstreamClass{Known: true, Failover: true, Count: CountNone}, userMessage: "This provider rejected one of the request's parameters. Change or drop it, or retry and another provider may accept it.", withDetail: true},
	{markers: []string{"pre-consumed quota failed", "preconsumedquota", "your free credit does not cover"}, class: UpstreamClass{Known: true, Failover: true, DisableNow: true, OutOfCredit: true, Provider: true}, userMessage: "This provider ran out of credit on their side. That is on us, not you: retry and the request goes to another provider."},
}

var (
	upstreamASCIIRun  = regexp.MustCompile(`[A-Za-z][\x20-\x7E]{15,}`)
	upstreamRequestID = regexp.MustCompile(`(?i)\(?request[ _-]?id[:：]?\s*[\w-]+\)?`)
	// The innermost "message" of a JSON body the upstream wrapped its error in.
	upstreamJSONMessage = regexp.MustCompile(`"message"\s*:\s*"((?:[^"\\]|\\.)*)"`)
	// "max_tokens参数非法：限制数值范围[1,16384]", also behind an English "parameter is illegal".
	upstreamParamRange = regexp.MustCompile(`(?i)([a-z_]+)\s*(?:参数非法|parameter is illegal)[.。]?[：:]\s*限制数值范围\[([^\]]+)\]`)
	// A reseller masks its upstream's name to "***.***." in front of the error code.
	upstreamMaskedPrefix   = regexp.MustCompile(`^(?:<\d{3}>\s*)?(?:\*+\.)*`)
	upstreamErrorCode      = regexp.MustCompile(`^[A-Z][A-Za-z]+(?:\.[A-Za-z]+)*: `)
	upstreamBareStatusOnly = regexp.MustCompile(`(?i)^(?:status_code=|bad response status code\s*|status code\s*)?\d{3}$`)
	upstreamBareStatus     = regexp.MustCompile(`(?i)^(?:bad response status code|upstream|status code)\s*\d{3}$`)
)

// upstreamDetail is the upstream's own English reason, cut down to the clause a
// customer can act on, or "" when it has none worth showing. Resellers put it after
// 上游说明 or 原因; elsewhere it is the first English sentence of the text. Contact
// lines, links and request ids are dropped: they are the upstream's, not ours.
func upstreamDetail(msg string) string {
	if m := upstreamParamRange.FindStringSubmatch(msg); m != nil {
		return fmt.Sprintf("%s must be within [%s].", m[1], m[2])
	}
	if all := upstreamJSONMessage.FindAllStringSubmatch(msg, -1); len(all) > 0 {
		msg = all[len(all)-1][1]
	}
	msg = upstreamRequestID.ReplaceAllString(msg, "")
	text := msg
	for _, label := range []string{"上游说明：", "原因："} {
		if _, after, ok := strings.Cut(msg, label); ok && upstreamASCIIRun.MatchString(after) {
			text = after
			break
		}
	}
	detail := upstreamASCIIRun.FindString(upstreamMaskedPrefix.ReplaceAllString(strings.TrimSpace(text), ""))
	for _, stop := range []string{" Unusual bug?", " (request id", " request_id", "http://", "https://", " Email "} {
		detail, _, _ = strings.Cut(detail, stop)
	}
	detail = upstreamErrorCode.ReplaceAllString(strings.TrimSpace(detail), "")
	detail = strings.TrimRight(detail, " .,;:")
	if len(detail) < 12 || upstreamBareStatus.MatchString(detail) || strings.Contains(detail, "***") {
		return ""
	}
	if len(detail) > 200 {
		detail = strings.TrimSpace(detail[:200])
	}
	return detail + "."
}

// matchUpstreamRule returns the first rule whose marker appears in the message,
// which is the single place the ordered table is walked: the class an error gets
// and the sentence the user reads must never come from two different matchers.
func matchUpstreamRule(msg string) *upstreamRule {
	for i := range upstreamRules {
		for _, marker := range upstreamRules[i].markers {
			if strings.Contains(msg, marker) {
				return &upstreamRules[i]
			}
		}
	}
	return nil
}

// A shared filter is one every sibling fronts, so the refusal is final and saying
// "try again" would be a lie. A per-upstream filter has already cost the request a
// walk through the pool by the time the user sees this, so every provider we hold
// refused it.
const (
	sharedFilterModerationMessage = "The provider's content filter rejected this prompt. Every provider for this model uses the same filter, so retrying will not change the answer. Rephrasing usually does."
	upstreamModerationMessage     = "Every provider we tried refused this prompt on content grounds. That is the provider's own filter, not ours, and it scans the whole chat history, so one flagged word anywhere can trip it. Rephrasing, or another model or provider, usually clears it."
)

// UpstreamUserMessage is the sentence to show the customer in place of the
// upstream's own error text. Upstreams write their errors for their own users, in
// their own language: 7,180 of ours, 26% of everyone active, read raw Chinese in
// the last nine days because whatever the upstream wrote went straight through.
//
// The raw text is not lost. Both error-log writers run before the relay rewrites
// the message, so triage still reads exactly what the upstream said.
func UpstreamUserMessage(err *types.NewAPIError) (string, bool) {
	if err == nil || err.GetErrorType() == types.ErrorTypeNewAPIError {
		return "", false
	}
	// Moderation first: its markers are deployment config rather than rules here,
	// and a refusal is about the prompt, never about the lane that answered.
	if types.IsSharedFilterModerationError(err) {
		return sharedFilterModerationMessage, true
	}
	if types.IsUpstreamModerationError(err) {
		return upstreamModerationMessage, true
	}
	rule := matchUpstreamRule(strings.ToLower(err.Error()))
	if rule == nil || rule.userMessage == "" {
		return unreadUpstreamMessage(err)
	}
	if rule.withDetail {
		if detail := upstreamDetail(err.Error()); detail != "" {
			return rule.userMessage + " The provider said: " + detail, true
		}
	}
	return rule.userMessage, true
}

// Sentences for upstream text no rule names. Whatever the upstream wrote stays in
// the admin log; the customer reads one of these instead. 1.3M errors in 60 days
// reached users in the upstream's own words before this, many in Chinese or
// telling them to add balance at a site they have never heard of.
const (
	unreadUpstreamMessage4xx  = "This provider rejected this request. Nothing is used up on your side. Retry and another provider may accept it, or pick another provider for this model."
	unreadUpstreamMessageRate = "This provider is rate limiting us right now. Nothing is used up on your side. Retry in a moment, or pick another provider for this model."
	unreadUpstreamMessageSize = "This request is longer than the provider could accept. Shorten the conversation or lower max_tokens, then retry."
	unreadUpstreamMessageAny  = "This provider returned an error we could not read. Nothing is used up on your side. Retry and another provider will take it."
)

// unreadUpstreamMessage keeps the gateway's own channel:* wording (lane proxies
// and stream guards write it for customers already) and replaces everything else.
// A 400 or 422 keeps the upstream's English clause, since it may name a parameter
// the customer can change.
func unreadUpstreamMessage(err *types.NewAPIError) (string, bool) {
	if strings.HasPrefix(string(err.GetErrorCode()), "channel:") && strings.TrimSpace(err.Error()) != "" {
		return "", false
	}
	switch {
	case err.StatusCode == 413:
		return unreadUpstreamMessageSize, true
	case err.StatusCode == 429:
		return unreadUpstreamMessageRate, true
	case err.StatusCode == 400 || err.StatusCode == 422:
		if detail := upstreamDetail(err.Error()); detail != "" {
			return unreadUpstreamMessage4xx + " The provider said: " + detail, true
		}
		return unreadUpstreamMessage4xx, true
	}
	return unreadUpstreamMessageAny, true
}

// IsUnreadUpstreamError reports an upstream error whose text no rule names and
// that is not the caller's to fix: the case the unread streak in the channel guard
// counts. A 400, 413 or 422 may be the request itself, so it never counts.
func IsUnreadUpstreamError(err *types.NewAPIError) bool {
	if err == nil || err.GetErrorType() == types.ErrorTypeNewAPIError || err.StatusCode == 0 {
		return false
	}
	if strings.HasPrefix(string(err.GetErrorCode()), "channel:") {
		return false
	}
	switch err.StatusCode {
	case 400, 413, 422:
		return false
	}
	if types.IsSharedFilterModerationError(err) || types.IsUpstreamModerationError(err) {
		return false
	}
	// A bare status with no sentence is the status-code rules' to judge: a bare 429
	// is an ordinary limit, and counting it would pull busy lanes on a burst.
	msg := strings.TrimSpace(err.Error())
	if msg == "" || upstreamBareStatusOnly.MatchString(msg) {
		return false
	}
	return matchUpstreamRule(strings.ToLower(msg)) == nil
}

// A rule whose sentence blames the request (its size, a parameter, its content)
// describes the caller's prompt, so a run of them says nothing about the lane.
var requestFaultSentences = []string{"rejected this prompt under its content rules", "content grounds", "safety policy", "content filter", "only accepts coding requests", "parameter", "longer than", "length of a single message", "requests this large", "number of turns", "number of messages", "part of your request", "file attachments", "chat completions endpoint", "empty prompt", "output budget"}

// CountsTowardDeadLane reports an upstream failure that says something about the
// lane rather than the request, the case the dead lane streak in the channel guard
// counts. Every unread text and every mapped class counts except the caller's own
// fault (size, parameters, content), a content refusal, a state the whole upstream
// shares, and anything the gateway itself produced.
func CountsTowardDeadLane(err *types.NewAPIError) bool {
	if IsUnreadUpstreamError(err) {
		return true
	}
	if err == nil || err.GetErrorType() == types.ErrorTypeNewAPIError || err.StatusCode == 0 {
		return false
	}
	if strings.HasPrefix(string(err.GetErrorCode()), "channel:") {
		return false
	}
	if err.StatusCode == 413 || err.StatusCode == 451 || types.IsSharedFilterModerationError(err) || types.IsUpstreamModerationError(err) {
		return false
	}
	rule := matchUpstreamRule(strings.ToLower(err.Error()))
	if rule == nil || rule.class.ContextCap || rule.class.Shared {
		return false
	}
	sentence := strings.ToLower(rule.userMessage)
	for _, fault := range requestFaultSentences {
		if strings.Contains(sentence, fault) {
			return false
		}
	}
	return true
}

// IsOutOfCreditReason reports whether a recorded disable reason (the upstream's
// raw error text) means our balance at that upstream is spent.
func IsOutOfCreditReason(reason string) bool {
	rule := matchUpstreamRule(strings.ToLower(reason))
	return rule != nil && rule.class.OutOfCredit
}

func upstreamHost(baseURL string) string {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Host == "" {
		return strings.ToLower(baseURL)
	}
	return strings.ToLower(u.Host)
}

// ClassifyUpstreamError reads the upstream's error text for the states the
// status code does not carry. Local errors (our own filters, quota, request
// build) are never upstream faults and return Known false.
func ClassifyUpstreamError(err *types.NewAPIError) UpstreamClass {
	if err == nil {
		return UpstreamClass{}
	}
	// Our own first-byte deadline on the lane: the upstream was slow, not broken,
	// and the largest error class of all (176k a week) must fail over and cool.
	if err.GetErrorCode() == types.ErrorCodeChannelResponseTimeExceeded || err.GetErrorCode() == types.ErrorCodeChannelEmptyResponse {
		return UpstreamClass{Known: true, Failover: true, Count: CountNone, Cooldown: true}
	}
	// A provider notice served as the answer (replyRules): no retest prompt
	// reproduces it reliably, so the lane leaves once several users got one. Until
	// then it is only passed over.
	if err.GetErrorCode() == types.ErrorCodeChannelCannedReply {
		if types.IsSkipDisableError(err) {
			return UpstreamClass{Known: true, Failover: true, Count: CountNone, Cooldown: true}
		}
		return UpstreamClass{Known: true, Failover: true, DisableNow: true}
	}
	if err.GetErrorType() == types.ErrorTypeNewAPIError {
		return UpstreamClass{}
	}
	if rule := matchUpstreamRule(strings.ToLower(err.Error())); rule != nil && rule.class.Known {
		return rule.class
	}
	// Status defaults for texts no rule names. Every upstream 429 is a limit of
	// some kind (rpm, tpm, shards, daily quota): nothing about the lane is broken.
	// A 5xx is capacity or a real fault; the rate guard tells them apart over the
	// window, the cooldown keeps the lane out of rotation while it decides.
	switch {
	case err.StatusCode == 402:
		// An upstream's 402 is its own wallet or pin, never the customer's balance,
		// which this gateway settles itself before any upstream call. Spent money does
		// not come back on a retry, so the lane leaves until the retest passes.
		return UpstreamClass{Known: true, Failover: true, DisableNow: true}
	case err.StatusCode == 410:
		// Gone is permanent by definition: the route or model will not return.
		return UpstreamClass{Known: true, Failover: true, DisableNow: true}
	case err.StatusCode == 401:
		// Users authenticate with us, so an upstream 401 is our own key. DisableNow also
		// reaches auto_ban 0 lanes: two image lanes answered "Invalid token" 279 times in a day.
		return UpstreamClass{Known: true, Failover: true, DisableNow: true}
	case err.StatusCode == 413:
		return UpstreamClass{Known: true, Failover: true, Count: CountNone, ContextCap: true}
	case err.StatusCode == 429:
		return UpstreamClass{Known: true, Failover: true, Count: CountNone, Cooldown: true}
	case err.StatusCode >= 500 && err.StatusCode <= 504, err.StatusCode >= 520 && err.StatusCode <= 530:
		return UpstreamClass{Known: true, Failover: true, Count: CountFailure, Cooldown: true}
	}
	return UpstreamClass{}
}

// IsCapacityUserMessage reports one of our own sentences for a model that is full or rate limited.
func IsCapacityUserMessage(msg string) bool {
	switch msg {
	case rateLimitedMessage, providersRateLimitedMessage, atCapacityMessage, providerAtCapacityMessage,
		noCapacityMessage, providerFullMessage, unreadUpstreamMessageRate:
		return true
	}
	return false
}

// FreeCapacitySuggestion is English like the sentence it extends, so a reader never gets two languages in one message.
func FreeCapacitySuggestion(c *gin.Context, requested string) string {
	userGroup := common.GetContextKeyString(c, constant.ContextKeyUserGroup)
	tokenGroup := common.GetContextKeyString(c, constant.ContextKeyTokenGroup)
	if tokenGroup == "" {
		tokenGroup = userGroup
	}
	groups := []string{tokenGroup}
	if tokenGroup == "auto" || IsCompositeTokenGroup(tokenGroup) {
		groups = GetTokenAutoGroups(c, userGroup, tokenGroup)
	}
	online := map[string]model.Pricing{}
	for _, pricing := range model.GetPricing() {
		online[pricing.ModelName] = pricing
	}
	// Same rule the distributor enforces for the key's model list.
	limitEnabled := common.GetContextKeyBool(c, constant.ContextKeyTokenModelLimitEnabled)
	limitValue, _ := common.GetContextKey(c, constant.ContextKeyTokenModelLimit)
	limit, _ := limitValue.(map[string]bool)
	allowed := func(name string) bool {
		return !limitEnabled || limit[name] || limit[ratio_setting.FormatMatchingModelName(name)] || limit[ratio_setting.RoutingMatchModelName(name)]
	}
	var parts []string
	for _, name := range setting.FreeAutoModels() {
		pricing, ok := online[name]
		if ok && !strings.EqualFold(name, requested) && allowed(name) && slices.ContainsFunc(groups, func(g string) bool { return slices.Contains(pricing.EnableGroup, g) }) {
			parts = append(parts, i18n.Translate(i18n.LangEn, i18n.MsgFreeCapacityTryFree, map[string]any{"Model": name}))
			break
		}
	}
	if c.Request != nil && c.Request.URL.Path == "/v1/chat/completions" && slices.ContainsFunc(setting.FreeAutoModels(), allowed) {
		parts = append(parts, i18n.Translate(i18n.LangEn, i18n.MsgFreeCapacityTryAuto, map[string]any{"Model": setting.FreeAutoModelName}))
	}
	// A free account is never told to pay.
	n := len(requested)
	if n <= 5 || !strings.EqualFold(requested[n-5:], ":free") || common.GetContextKeyInt(c, constant.ContextKeyUserQuota) <= 0 {
		return strings.Join(parts, " ")
	}
	paidName := requested[:n-5]
	paid, listed := online[paidName]
	if !listed || !allowed(paidName) {
		return strings.Join(parts, " ")
	}
	for _, group := range groups {
		if !slices.Contains(paid.EnableGroup, group) {
			continue
		}
		groupRatio := GetUserGroupRatio(userGroup, group)
		if groupRatio <= 0 {
			continue
		}
		// A model ratio of 1 is 2 dollars per 1M tokens.
		perMillion := math.Round(paid.ModelRatio*2*groupRatio*1000) / 1000
		if paid.QuotaType != 0 || paid.BillingMode != "" || paid.BillingExpr != "" || len(paid.GridPricing) > 0 || perMillion <= 0 {
			parts = append(parts, i18n.Translate(i18n.LangEn, i18n.MsgFreeCapacityTryPaidUnpriced, map[string]any{"Model": paidName}))
		} else {
			parts = append(parts, i18n.Translate(i18n.LangEn, i18n.MsgFreeCapacityTryPaid, map[string]any{"Model": paidName, "Price": strconv.FormatFloat(perMillion, 'f', -1, 64)}))
		}
		break
	}
	return strings.Join(parts, " ")
}

// Account faults on our side (auth, billing, suspension) keep their own message.
func IsFreeCapacityFailure(err *types.NewAPIError) bool {
	if err == nil || err.GetErrorType() == types.ErrorTypeNewAPIError {
		return false
	}
	if types.IsUpstreamModerationError(err) || types.IsSharedFilterModerationError(err) {
		return false
	}
	class := ClassifyUpstreamError(err)
	if class.ContextCap || class.DisableNow || class.OutOfCredit {
		return false
	}
	if class.Window > 0 || class.Cooldown {
		return true
	}
	switch err.StatusCode {
	case 408, 429, 503:
		return true
	}
	return false
}

const freePrepayPromptFloor = 10_000

// IsFreePrepayRefusal reports a free model's upstream refusing a long prompt
// because it reserves credit by prompt size and our balance there is zero.
// Shorter prompts still pass, so the lane is healthy.
func IsFreePrepayRefusal(modelName string, promptTokens int, err *types.NewAPIError) bool {
	return err != nil && promptTokens >= freePrepayPromptFloor &&
		strings.HasSuffix(strings.ToLower(modelName), ":free") &&
		strings.Contains(err.Error(), "用户额度不足")
}

// IsCallerFault reports an error only the caller can fix, which no other lane changes.
func IsCallerFault(err *types.NewAPIError) bool {
	if err == nil {
		return false
	}
	if types.IsUpstreamModerationError(err) || types.IsSharedFilterModerationError(err) {
		return true
	}
	class := ClassifyUpstreamError(err)
	if class.ContextCap {
		return true
	}
	if class.Known {
		return !class.Cooldown && !class.DisableNow && class.Window == 0 && class.Count == CountNone
	}
	return err.StatusCode == 400 || err.StatusCode == 413 || err.StatusCode == 422
}
