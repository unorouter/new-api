package types

type UserSetting struct {
	QuotaWarningEnabled              bool     `json:"quota_warning_enabled,omitempty"`                // 额度预警总开关，默认关闭：必须显式开启才会发送，仅填写通知邮箱不生效
	NotifyType                       string   `json:"notify_type,omitempty"`                          // QuotaWarningType 额度预警类型
	QuotaWarningThreshold            float64  `json:"quota_warning_threshold,omitempty"`              // QuotaWarningThreshold 额度预警阈值
	WebhookUrl                       string   `json:"webhook_url,omitempty"`                          // WebhookUrl webhook地址
	WebhookSecret                    string   `json:"webhook_secret,omitempty"`                       // WebhookSecret webhook密钥
	NotificationEmail                string   `json:"notification_email,omitempty"`                   // NotificationEmail 通知邮箱地址
	BarkUrl                          string   `json:"bark_url,omitempty"`                             // BarkUrl Bark推送URL
	GotifyUrl                        string   `json:"gotify_url,omitempty"`                           // GotifyUrl Gotify服务器地址
	GotifyToken                      string   `json:"gotify_token,omitempty"`                         // GotifyToken Gotify应用令牌
	GotifyPriority                   int      `json:"gotify_priority"`                                // GotifyPriority Gotify消息优先级
	UpstreamModelUpdateNotifyEnabled bool     `json:"upstream_model_update_notify_enabled,omitempty"` // 是否接收上游模型更新定时检测通知（仅管理员）
	ChannelNotifyEnabled             *bool    `json:"channel_notify_enabled,omitempty"`               // 是否接收渠道通知（仅管理员），未设置时 root 接收、其他管理员不接收
	AcceptUnsetRatioModel            bool     `json:"accept_unset_model_ratio_model,omitempty"`       // AcceptUnsetRatioModel 是否接受未设置价格的模型
	RecordIpLog                      bool     `json:"record_ip_log,omitempty"`                        // 是否记录请求和错误日志IP
	SidebarModules                   string   `json:"sidebar_modules,omitempty"`                      // SidebarModules 左侧边栏模块配置
	BillingPreference                string   `json:"billing_preference,omitempty"`                   // BillingPreference 扣费策略（订阅/钱包）
	Language                         string   `json:"language,omitempty"`                             // Language 用户语言偏好 (zh, en)
	BlockFreeWhenNoQuota             bool     `json:"block_free_when_no_quota,omitempty"`             // 余额为零时禁止调用免费模型（手动或自动检测滥用后置位）
	UsableGroups                     []string `json:"usable_groups,omitempty"`                        // 该用户额外可用的分组（私有分组授权，按用户ID生效，叠加在全局可用分组之上）
	UnlimitedFreeModels              bool     `json:"unlimited_free_models,omitempty"`                // 管理员授予：免除免费模型的按模型限流
	ModerationExempt                 bool     `json:"moderation_exempt,omitempty"`                    // 管理员授予：免除图像/视频生成提示词审核
	GuestConsentDelegated            bool     `json:"free_consent_delegated,omitempty"`               // 管理员授予：同意由聊天 BFF 按访客检查（访客密钥所属账户）
	ConsentEnforced                  bool     `json:"consent_enforced,omitempty"`                     // 管理员设置：全局开关关闭时也对该账户强制同意检查（分批上线）
	FreeRateLimitWindowPct           int      `json:"free_rate_limit_window_pct,omitempty"`           // 免费模型限流窗口缩短百分比（0 = 不缩短）
	MaxFirstTokenSeconds             int      `json:"max_first_token_seconds,omitempty"`              // 单次尝试等待首字节的上限，秒（0 = 使用全局值）
	MaxChainFirstTokenSeconds        int      `json:"max_chain_first_token_seconds,omitempty"`        // 整条重试链等待首字节的总上限，秒（0 = 不限制）
	RewardIpCleared                  bool     `json:"reward_ip_cleared,omitempty"`                    // 已通过一次奖励的注册IP检查，此后不再因共享IP被拒
	UnvouchedGitHub                  bool     `json:"unvouched_github,omitempty"`                     // 绑定的 GitHub 账号注册不足 30 天，不算作身份证明
	OwnPurposeObjection              bool     `json:"own_purpose_objection,omitempty"`                // 用户异议（GDPR 第 21 条）：不向将输入用于自身目的（训练或留存）的提供方转发
	CreemAffiliateCode               string   `json:"creem_affiliate_code,omitempty"`                 // 首次被 Creem 接受的联盟推广码（先到先得），之后每次 Creem 结账都带上
}

// First-token limits bound only the wait for the upstream's FIRST BYTE, never a
// generation already in progress: a slow reply is slow because it is long (past
// measurement: replies over 90s averaged 2,033 output tokens against 928 for
// fast ones), so cutting on total duration would kill working requests. Once
// headers arrive, StreamingTimeout governs the rest.
//
// Both are opt-in. Zero means "no per-user limit", which leaves the global
// RESPONSE_HEADER_TIMEOUT as the only ceiling, exactly as before.
const (
	// MinFirstTokenSeconds keeps a value from being tightened into uselessness:
	// under this, ordinary healthy channels would be cut off mid-handshake.
	MinFirstTokenSeconds = 5
	// MaxFirstTokenSecondsLimit is above any first-byte wait the global ceiling
	// would allow, so the effective deadline is always the smaller of the two.
	MaxFirstTokenSecondsLimit = 600
)

// ClampFirstTokenSeconds normalizes a stored per-user first-token limit. Shared
// by the write path and the request path so a value saved before the band
// changed still enforces the current one.
func ClampFirstTokenSeconds(seconds int) int {
	if seconds <= 0 {
		return 0
	}
	if seconds < MinFirstTokenSeconds {
		return MinFirstTokenSeconds
	}
	if seconds > MaxFirstTokenSecondsLimit {
		return MaxFirstTokenSecondsLimit
	}
	return seconds
}

// MaxFreeRateLimitWindowPct is a percentage, so 100 would zero the window and
// remove the rate limit outright. The enforcement path floors the result at one
// second, which is what actually keeps a 99 usable rather than unlimited.
const MaxFreeRateLimitWindowPct = 100

// ClampFreeRateLimitWindowPct keeps a discount inside the allowed band. Shared by
// the admin write path and the request path so a value stored before the ceiling
// changed still enforces the current one.
func ClampFreeRateLimitWindowPct(pct int) int {
	if pct <= 0 {
		return 0
	}
	if pct > MaxFreeRateLimitWindowPct {
		return MaxFreeRateLimitWindowPct
	}
	return pct
}

var (
	NotifyTypeEmail   = "email"   // Email 邮件
	NotifyTypeWebhook = "webhook" // Webhook
	NotifyTypeBark    = "bark"    // Bark 推送
	NotifyTypeGotify  = "gotify"  // Gotify 推送
)
