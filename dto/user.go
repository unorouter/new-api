package dto

// RegisterRequest is the request body for POST /api/user/register.
type RegisterRequest struct {
	Username         string `json:"username" validate:"max=64"`
	Password         string `json:"password" validate:"min=8,max=72"`
	Email            string `json:"email,omitempty" validate:"max=50"`
	VerificationCode string `json:"verification_code,omitempty"`
	AffCode          string `json:"aff_code,omitempty"`
	// "consumer" or "business"; optional so older clients still register and are
	// asked later.
	CustomerType string `json:"customer_type,omitempty" validate:"omitempty,oneof=consumer business"`
	// The terms notice the form showed; recorded as the accepted terms version.
	TermsVersion string `json:"terms_version,omitempty" validate:"max=16"`
	TermsLocale  string `json:"terms_locale,omitempty" validate:"max=16"`
	TermsText    string `json:"terms_text,omitempty" validate:"max=20000"`
	// The website or campaign that brought the visitor, and the first page they opened.
	SignupSource  string `json:"signup_source,omitempty"`
	SignupLanding string `json:"signup_landing,omitempty"`
}

// LoginRequest is the request body for POST /api/user/login.
type LoginRequest struct {
	Username          string `json:"username"`
	Password          string `json:"password"`
	PasswordEncrypted string `json:"password_encrypted,omitempty"`
	EncryptionKeyID   string `json:"encryption_key_id,omitempty"`
}

// TopUpRequest is the request body for POST /api/user/topup.
type TopUpRequest struct {
	Key string `json:"key"`
}

// UpdateUserSettingRequest is the request body for POST /api/user/setting.
type UpdateUserSettingRequest struct {
	QuotaWarningEnabled              bool    `json:"quota_warning_enabled"`
	QuotaWarningType                 string  `json:"notify_type"`
	QuotaWarningThreshold            float64 `json:"quota_warning_threshold"`
	WebhookUrl                       string  `json:"webhook_url,omitempty"`
	WebhookSecret                    string  `json:"webhook_secret,omitempty"`
	NotificationEmail                string  `json:"notification_email,omitempty"`
	BarkUrl                          string  `json:"bark_url,omitempty"`
	GotifyUrl                        string  `json:"gotify_url,omitempty"`
	GotifyToken                      string  `json:"gotify_token,omitempty"`
	GotifyPriority                   int     `json:"gotify_priority,omitempty"`
	UpstreamModelUpdateNotifyEnabled *bool   `json:"upstream_model_update_notify_enabled,omitempty"`
	ChannelNotifyEnabled             *bool   `json:"channel_notify_enabled,omitempty"`
	AcceptUnsetModelRatioModel       bool    `json:"accept_unset_model_ratio_model"`
	RecordIpLog                      bool    `json:"record_ip_log"`
}

// ManageRequest is the request body for POST /api/user/manage.
type ManageRequest struct {
	Id     int      `json:"id"`
	Action string   `json:"action"`
	Value  int      `json:"value"`
	Mode   string   `json:"mode"`
	Groups []string `json:"groups"` // for action=set_usable_groups
}

// ManageUserData is the response data for POST /api/user/manage.
type ManageUserData struct {
	Role     int                `json:"role"`
	Status   int                `json:"status"`
	RewardIp *RewardIpCheckData `json:"reward_ip,omitempty"`
}

// RewardIpCheckData describes the accounts that share a user's register IP, for
// staff deciding whether a duplicate IP reward refusal is a shared VPN or an alt.
type RewardIpCheckData struct {
	Cleared          bool `json:"cleared"`
	EarlierAccounts  int  `json:"earlier_accounts"`
	EarlierRewarded  int  `json:"earlier_rewarded"`
	EarlierWithEmail int  `json:"earlier_same_email"`
}

// GrantDiscordQuotaRequest is the request body for POST /api/user/discord_grant.
type GrantDiscordQuotaRequest struct {
	DiscordId string `json:"discord_id"`
	Quota     int    `json:"quota"`
	// CheckIpUnique refuses the grant when another account shares the target's register IP.
	CheckIpUnique bool `json:"check_ip_unique,omitempty"`
	// Source, Reason and GrantedBy only label the grant log line, so an alert can say why it happened.
	Source    string `json:"source,omitempty"`
	Reason    string `json:"reason,omitempty"`
	GrantedBy string `json:"granted_by,omitempty"`
	// DryRun only resolves the linked user and moves no quota, so the bot can claim
	// a once-per-account reward against that user id before paying it.
	DryRun bool `json:"dry_run,omitempty"`
	// ExpectedUserId refuses the grant when the Discord ID is now linked to a
	// different user than the one the caller claimed the reward for.
	ExpectedUserId int `json:"expected_user_id,omitempty"`
}

// GrantDiscordQuotaData is the response data for POST /api/user/discord_grant.
type GrantDiscordQuotaData struct {
	UserId int  `json:"user_id"`
	Linked bool `json:"linked"`
	// IpDuplicate is true when the grant was refused because another account shares the register IP.
	IpDuplicate bool `json:"ip_duplicate,omitempty"`
	// UserMismatch is true when ExpectedUserId was set and the Discord ID is linked to another user.
	UserMismatch bool `json:"user_mismatch,omitempty"`
}

// TransferDiscordQuotaRequest is the request body for POST /api/user/discord_transfer.
type TransferDiscordQuotaRequest struct {
	FromDiscordId string `json:"from_discord_id"`
	ToDiscordId   string `json:"to_discord_id"`
	Quota         int    `json:"quota"`
}

// TransferDiscordQuotaData is the response data for POST /api/user/discord_transfer.
// FromLinked/ToLinked are false when no user has bound that Discord ID; Insufficient
// is true when the sender's balance is below the requested amount. FromBalance is the
// sender's quota after a successful transfer.
type TransferDiscordQuotaData struct {
	FromUserId   int  `json:"from_user_id"`
	ToUserId     int  `json:"to_user_id"`
	FromLinked   bool `json:"from_linked"`
	ToLinked     bool `json:"to_linked"`
	Insufficient bool `json:"insufficient"`
	FromBalance  int  `json:"from_balance"`
}

// TransferAffQuotaRequest is the request body for POST /api/user/aff_transfer.
type TransferAffQuotaRequest struct {
	Quota int `json:"quota" binding:"required"`
}

// UserSelfData is the response data for GET /api/user/self.
type UserSelfData struct {
	Id                int     `json:"id"`
	FreeVerified      bool    `json:"free_verified"`
	Username          string  `json:"username"`
	DisplayName       string  `json:"display_name"`
	Role              int     `json:"role"`
	Status            int     `json:"status"`
	Email             string  `json:"email"`
	GitHubId          string  `json:"github_id"`
	DiscordId         string  `json:"discord_id"`
	GoogleId          string  `json:"google_id"`
	OidcId            string  `json:"oidc_id"`
	WeChatId          string  `json:"wechat_id"`
	TelegramId        string  `json:"telegram_id"`
	Group             string  `json:"group"`
	Quota             int     `json:"quota"`
	UsedQuota         int     `json:"used_quota"`
	RequestCount      int     `json:"request_count"`
	AffCode           string  `json:"aff_code"`
	AffCount          int     `json:"aff_count"`
	AffQuota          int     `json:"aff_quota"`
	AffHistoryQuota   int     `json:"aff_history_quota"`
	AffCommissionRate float64 `json:"aff_commission_rate"`
	// Negotiated enterprise top-up bonus, 0 when the account has none. Also what
	// the dashboard keys the partner-only gift card section off.
	TopUpBonusPercent         float64 `json:"topup_bonus_percent"`
	AffCommissionMaxRecharges int     `json:"aff_commission_max_recharges"`
	InviterId                 int     `json:"inviter_id"`
	LinuxDOId                 string  `json:"linux_do_id"`
	Setting                   string  `json:"setting"`
	StripeCustomer            string  `json:"stripe_customer"`
	CustomerType              string  `json:"customer_type"`
	CustomerTypeAt            int64   `json:"customer_type_at"`
	SidebarModules            string  `json:"sidebar_modules"`
	Permissions               any     `json:"permissions"`
	// False for OAuth-only accounts that never set a local password.
	HasPassword bool `json:"has_password"`
	// Set only when the current access token is past halfway through its life,
	// so a client that keeps polling /self never reaches the hard expiry. Empty
	// otherwise, and absent for callers that authenticate with an API key.
	AccessToken     string `json:"access_token,omitempty"`
	AccessExpiresAt int64  `json:"access_expires_at,omitempty"`
}

// TimeoutPreferenceData is the response data for PUT /api/user/self/timeout.
type TimeoutPreferenceData struct {
	MaxFirstTokenSeconds      int `json:"max_first_token_seconds"`
	MaxChainFirstTokenSeconds int `json:"max_chain_first_token_seconds"`
}

// TimeoutPreferenceRequest is the request body for PUT /api/user/self/timeout.
// Zero disables a limit, so both fields are plain ints rather than pointers:
// "absent" and "off" are the same state here.
type TimeoutPreferenceRequest struct {
	MaxFirstTokenSeconds      int `json:"max_first_token_seconds"`
	MaxChainFirstTokenSeconds int `json:"max_chain_first_token_seconds"`
}

// Partner (enterprise reseller) API payloads.

type PartnerRedemptionRequest struct {
	Name string `json:"name"`
	// Quota is the card's face value in quota units, deducted from the creator.
	Quota       int   `json:"quota"`
	ExpiredTime int64 `json:"expired_time,omitempty"`
}

type PartnerRedemptionData struct {
	Key   string `json:"key"`
	Quota int    `json:"quota"`
}

type PartnerVoidData struct {
	Refunded int `json:"refunded"`
}

type PartnerGrantRequest struct {
	UserId int `json:"user_id"`
	Quota  int `json:"quota"`
}

type PartnerGrantData struct {
	Granted      int `json:"granted"`
	BalanceAfter int `json:"balance_after"`
}

// ContactRequest is the request body for POST /api/contact.
type ContactRequest struct {
	Name    string `json:"name" validate:"max=100"`
	Email   string `json:"email" validate:"required,email,max=254"`
	Subject string `json:"subject" validate:"max=200"`
	Message string `json:"message" validate:"required,min=10,max=5000"`
}
