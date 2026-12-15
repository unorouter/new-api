package constant

type ContextKey string

const (
	ContextKeyTokenCountMeta  ContextKey = "token_count_meta"
	ContextKeyBFFRequest      ContextKey = "bff_request"
	ContextKeyPromptTokens    ContextKey = "prompt_tokens"
	ContextKeyEstimatedTokens ContextKey = "estimated_tokens"

	ContextKeyOriginalModel ContextKey = "original_model"
	// The :free model serving a free-auto request now, and the ones passed over before it.
	ContextKeyFreeAutoServed   ContextKey = "free_auto_served"
	ContextKeyFreeAutoSkipped  ContextKey = "free_auto_skipped"
	ContextKeyRequestStartTime ContextKey = "request_start_time"

	/* token related keys */
	ContextKeyTokenUnlimited         ContextKey = "token_unlimited_quota"
	ContextKeyTokenKey               ContextKey = "token_key"
	ContextKeyTokenId                ContextKey = "token_id"
	ContextKeyTokenGroup             ContextKey = "token_group"
	ContextKeyOriginTasks            ContextKey = "origin_tasks"
	ContextKeyChannelConstraints     ContextKey = "channel_constraints"
	ContextKeyTokenModelLimitEnabled ContextKey = "token_model_limit_enabled"
	ContextKeyTokenModelLimit        ContextKey = "token_model_limit"
	ContextKeyTokenCrossGroupRetry   ContextKey = "token_cross_group_retry"
	ContextKeyTokenReasoningEffort   ContextKey = "token_reasoning_effort"
	ContextKeyTokenPromptCache       ContextKey = "token_prompt_cache"
	ContextKeyTokenMaxInputPrice     ContextKey = "token_max_input_price"
	ContextKeyTokenMaxOutputPrice    ContextKey = "token_max_output_price"
	// Set when a lane was passed over because it costs more than the key's ceiling.
	ContextKeyTokenPriceCapped         ContextKey = "token_price_capped"
	ContextKeyTokenGroupMapping        ContextKey = "token_group_mapping"
	ContextKeyTokenGroupMappingApplied ContextKey = "token_group_mapping_applied"
	ContextKeyTokenGroupOrdered        ContextKey = "token_group_ordered"
	ContextKeyTokenBlockedGroups       ContextKey = "token_blocked_groups"
	ContextKeyTokenAutoGroups          ContextKey = "token_auto_groups"

	/* channel related keys */
	ContextKeyChannelId                ContextKey = "channel_id"
	ContextKeyChannelName              ContextKey = "channel_name"
	ContextKeyChannelCreateTime        ContextKey = "channel_create_time"
	ContextKeyChannelBaseUrl           ContextKey = "base_url"
	ContextKeyChannelType              ContextKey = "channel_type"
	ContextKeyChannelSetting           ContextKey = "channel_setting"
	ContextKeyChannelOtherSetting      ContextKey = "channel_other_setting"
	ContextKeyChannelParamOverride     ContextKey = "param_override"
	ContextKeyChannelHeaderOverride    ContextKey = "header_override"
	ContextKeyChannelOrganization      ContextKey = "channel_organization"
	ContextKeyChannelAutoBan           ContextKey = "auto_ban"
	ContextKeyChannelModelMapping      ContextKey = "model_mapping"
	ContextKeyChannelStatusCodeMapping ContextKey = "status_code_mapping"
	ContextKeyChannelIsMultiKey        ContextKey = "channel_is_multi_key"
	ContextKeyChannelMultiKeyIndex     ContextKey = "channel_multi_key_index"
	ContextKeyChannelKey               ContextKey = "channel_key"
	ContextKeyChannelWorkflowTemplates ContextKey = "channel_workflow_templates"
	// ContextKeyProviderPlugin holds the jsplugin.PinnedPlugin whose relay
	// routes serve this request on a task plugin channel.
	ContextKeyProviderPlugin ContextKey = "provider_plugin"

	// ContextKeyUpstreamRequestOrigin is the scheme and host of the last upstream
	// request, which differs from the base URL for absolute Advanced Custom routes
	// and for adaptors that build official endpoints themselves.
	ContextKeyUpstreamRequestOrigin ContextKey = "upstream_request_origin"

	ContextKeyAutoGroup           ContextKey = "auto_group"
	ContextKeyAutoGroupIndex      ContextKey = "auto_group_index"
	ContextKeyAutoGroupRetryIndex ContextKey = "auto_group_retry_index"
	// The ratio of the first auto group a request drew a channel from, and whether
	// a pricier group was passed over because of AutoGroupFailoverMaxRatio.
	ContextKeyAutoGroupAnchorRatio ContextKey = "auto_group_anchor_ratio"
	ContextKeyAutoGroupPriceCapped ContextKey = "auto_group_price_capped"
	ContextKeyResolvedAutoGroups   ContextKey = "resolved_auto_groups"
	// Set only where a request admitted as free is re-priced onto a paid group
	// mid-chain. Nothing else may infer failover: the auto list is not ordered by
	// ratio, so a paid group at index 0 is the common case, not evidence of one.
	ContextKeyFreeFailoverReprice ContextKey = "free_failover_reprice"

	/* user related keys */
	ContextKeyUserId                ContextKey = "id"
	ContextKeyUserSetting           ContextKey = "user_setting"
	ContextKeyUserQuota             ContextKey = "user_quota"
	ContextKeyUserStatus            ContextKey = "user_status"
	ContextKeyUserEmail             ContextKey = "user_email"
	ContextKeyUserGroup             ContextKey = "user_group"
	ContextKeyUsingGroup            ContextKey = "group"
	ContextKeyUserName              ContextKey = "username"
	ContextKeyUserCreatedAt         ContextKey = "user_created_at"
	ContextKeyUserHasIdentity       ContextKey = "user_has_identity"
	ContextKeyUserHasStrongIdentity ContextKey = "user_has_strong_identity"
	ContextKeyUserUsedQuota         ContextKey = "user_used_quota"
	ContextKeyUserRole              ContextKey = "user_role"

	ContextKeyLocalCountTokens ContextKey = "local_count_tokens"

	ContextKeySystemPromptOverride ContextKey = "system_prompt_override"

	// ContextKeyFileSourcesToCleanup stores file sources that need cleanup when request ends
	ContextKeyFileSourcesToCleanup ContextKey = "file_sources_to_cleanup"

	// ContextKeyMediaFetchBudget counts the media URLs one request has downloaded
	ContextKeyMediaFetchBudget ContextKey = "media_fetch_budget"

	// ContextKeyAdminRejectReason stores an admin-only reject/block reason extracted from upstream responses.
	// It is not returned to end users, but can be persisted into consume/error logs for debugging.
	ContextKeyAdminRejectReason ContextKey = "admin_reject_reason"

	// ContextKeyLanguage stores the user's language preference for i18n
	ContextKeyLanguage             ContextKey = "language"
	ContextKeyIsStream             ContextKey = "is_stream"
	ContextKeyResponseStreamStatus ContextKey = "response_stream_status"
	// ContextKeyConsumeLog holds the *model.RecordConsumeLogParams of the
	// request's last consume log, which request plugin report hooks read.
	ContextKeyConsumeLog ContextKey = "consume_log"

	/* request capability keys (set by distributor for capability-aware routing) */
	ContextKeyRequestNeedsTools     ContextKey = "request_needs_tools"
	ContextKeyRequestNeedsStreaming ContextKey = "request_needs_streaming"
	ContextKeyRequestNeedsHTTP      ContextKey = "request_needs_http"

	// ContextKeyAuditLogged marks that the current request has already recorded
	// a manage/operation audit log inside the handler. When set, the admin-audit
	// fallback in authHelper (finishAdminAudit) skips its record to avoid
	// duplicate entries.
	ContextKeyAuditLogged ContextKey = "audit_logged"

	// ContextKeyTokenAuditParams contains only the API token operation's safe metadata.
	ContextKeyTokenAuditParams ContextKey = "token_audit_params"
	// ContextKeyTokenAuditSucceeded disambiguates token responses that exceed the audit buffer.
	ContextKeyTokenAuditSucceeded ContextKey = "token_audit_succeeded"
)
