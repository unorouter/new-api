package controller

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/gin-gonic/gin"
	"github.com/go-fuego/fuego"
	"github.com/shopspring/decimal"
)

// sanitizeTokenGroupMapping checks a token's per-model group mapping: valid
// bounded JSON with sane price bands. A newly added group this account cannot
// use is dropped rather than refused. A group the token already pinned for that
// model stays even while unusable: lanes go dormant and come back, saving the
// key must not erase the owner's choice, and request time skips it meanwhile
// (ResolveTokenPinForModel). A group both pinned and blocked stays blocked only.
// An entry left with no groups, no band, no auto flag and no block is dropped,
// which sends that model back to the token's base group.
func sanitizeTokenGroupMapping(userId int, mappingJSON string, previousJSON string) (string, error) {
	mappingJSON = strings.TrimSpace(mappingJSON)
	if mappingJSON == "" || mappingJSON == "{}" {
		return "", nil
	}
	if len(mappingJSON) > 65536 {
		return "", errors.New("group_mapping too large")
	}
	mapping := service.ParseTokenGroupMapping(mappingJSON)
	if mapping == nil {
		return "", errors.New("invalid group_mapping")
	}
	userGroup, err := model.GetUserGroup(userId, false)
	if err != nil {
		return "", err
	}
	usable := service.GetUserUsableGroups(userGroup)
	previous := service.ParseTokenGroupMapping(previousJSON)
	for m, entry := range mapping {
		if strings.TrimSpace(m) == "" {
			return "", errors.New("group_mapping contains an empty model name")
		}
		if entry.Min != nil && *entry.Min < 0 {
			return "", fmt.Errorf("model %q has a negative price band minimum", m)
		}
		if entry.Max != nil && *entry.Max < 0 {
			return "", fmt.Errorf("model %q has a negative price band maximum", m)
		}
		if entry.Min != nil && entry.Max != nil && *entry.Min > *entry.Max {
			return "", fmt.Errorf("model %q has a price band whose minimum exceeds its maximum", m)
		}
		switch entry.Order {
		case "", "price":
			entry.Order = ""
		case service.TokenPinOrderCustom:
		default:
			return "", fmt.Errorf("model %q has an unknown failover order %q", m, entry.Order)
		}
		blocked := make([]string, 0, len(entry.Exclude))
		for _, g := range entry.Exclude {
			g = strings.TrimSpace(g)
			if g == "" || g == "auto" || slices.Contains(blocked, g) {
				continue
			}
			_, ok := usable[g]
			if (!ok || !ratio_setting.ContainsGroupRatio(g)) && !slices.Contains(previous[m].Exclude, g) {
				continue
			}
			blocked = append(blocked, g)
		}
		entry.Exclude = blocked
		kept := make([]string, 0, len(entry.Groups))
		for _, g := range entry.Groups {
			g = strings.TrimSpace(g)
			if g == "" || slices.Contains(blocked, g) {
				continue
			}
			if g == "auto" {
				kept = append(kept, g)
				continue
			}
			_, ok := usable[g]
			if (!ok || !ratio_setting.ContainsGroupRatio(g)) && !slices.Contains(previous[m].Groups, g) {
				continue
			}
			kept = append(kept, g)
		}
		if len(kept) == 0 && !entry.HasBand() && !entry.Auto && len(blocked) == 0 {
			delete(mapping, m)
			continue
		}
		entry.Groups = kept
		mapping[m] = entry
	}
	if len(mapping) == 0 {
		return "", nil
	}
	encoded, err := common.Marshal(mapping)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

// TokenResponse is a token with its resolved auto-group order.
// tokenReasoningEfforts are the choices the key settings selector offers; "" is off.
var tokenReasoningEfforts = map[string]bool{"": true, "low": true, "medium": true, "high": true, "max": true}

func normalizeTokenReasoningEffort(value string) (string, bool) {
	effort := strings.ToLower(strings.TrimSpace(value))
	return effort, tokenReasoningEfforts[effort]
}

// validTokenPriceCap accepts a key's price ceiling in USD per 1M tokens; 0 clears it.
func validTokenPriceCap(value float64) bool {
	return !math.IsNaN(value) && value >= 0 && value <= 100000
}

// tokenPromptCacheModes are the key settings prompt cache choices; "" is auto.
var tokenPromptCacheModes = map[string]bool{"": true, "on": true, "off": true}

type TokenResponse struct {
	*model.Token
	AutoGroups []string `json:"auto_groups"`
}

func maxTokenQuota() int {
	quota, err := common.WalletQuotaFromDecimalStrict(
		decimal.NewFromInt(1_000_000_000).Mul(decimal.NewFromFloat(common.QuotaPerUnit)),
	)
	if err != nil {
		return common.MaxWalletQuota
	}
	return quota
}

func buildMaskedTokenResponse(token *model.Token) *TokenResponse {
	if token == nil {
		return nil
	}
	maskedToken := *token
	maskedToken.Key = token.GetMaskedKey()
	autoGroups, err := token.GetAutoGroups()
	if err != nil {
		common.SysError(common.LogText("failed to parse auto groups for token %d: %v", token.Id, err))
		autoGroups = nil
	}
	if len(autoGroups) == 0 {
		autoGroups = nil
	}
	return &TokenResponse{Token: &maskedToken, AutoGroups: autoGroups}
}

func buildMaskedTokenResponses(tokens []*model.Token) []*TokenResponse {
	maskedTokens := make([]*TokenResponse, 0, len(tokens))
	for _, token := range tokens {
		maskedTokens = append(maskedTokens, buildMaskedTokenResponse(token))
	}
	return maskedTokens
}

func getTokenRequestUserGroup(c *gin.Context) (string, error) {
	if userGroup := common.GetContextKeyString(c, constant.ContextKeyUserGroup); userGroup != "" {
		return userGroup, nil
	}
	if userGroup := c.GetString("group"); userGroup != "" {
		return userGroup, nil
	}
	return model.GetUserGroup(c.GetInt("id"), false)
}

func setTokenAutoGroups(c *gin.Context, token *model.Token, groups []string) error {
	if len(groups) == 0 {
		return token.SetAutoGroups(nil)
	}

	maxCount := setting.GetMaxTokenAutoGroups()
	if len(groups) > maxCount {
		return fmt.Errorf("at most %d auto groups are allowed", maxCount)
	}

	userGroup, err := getTokenRequestUserGroup(c)
	if err != nil {
		return err
	}
	seen := make(map[string]struct{}, len(groups))
	for _, group := range groups {
		if _, ok := seen[group]; ok {
			return fmt.Errorf("group %q is duplicated", group)
		}
		seen[group] = struct{}{}
		if !service.IsUserSelectableGroup(userGroup, group) {
			return fmt.Errorf("group %q is not available for this account", group)
		}
	}

	return token.SetAutoGroups(groups)
}

func GetAllTokens(c fuego.ContextNoBody) (*dto.Response[dto.PageData[*TokenResponse]], error) {
	page := dto.PageInfo(c)
	tokens, err := model.GetAllUserTokens(dto.UserID(c), page.GetStartIdx(), page.GetPageSize())
	if err != nil {
		return dto.FailPage[*TokenResponse](err.Error())
	}
	total, _ := model.CountUserTokens(dto.UserID(c))
	return dto.OkPage(page, buildMaskedTokenResponses(tokens), int(total))
}

func SearchTokens(c fuego.ContextWithParams[dto.SearchTokensParams]) (*dto.Response[dto.PageData[*TokenResponse]], error) {
	p, _ := dto.ParseParams[dto.SearchTokensParams](c)
	page := dto.PageInfo(c)

	tokens, total, err := model.SearchUserTokens(dto.UserID(c), p.Keyword, p.Token, page.GetStartIdx(), page.GetPageSize())
	if err != nil {
		return dto.FailPage[*TokenResponse](err.Error())
	}
	return dto.OkPage(page, buildMaskedTokenResponses(tokens), int(total))
}

func GetToken(c fuego.ContextNoBody) (*dto.Response[TokenResponse], error) {
	id, err := c.PathParamIntErr("id")
	if err != nil {
		return dto.Fail[TokenResponse](err.Error())
	}
	token, err := model.GetTokenByIds(id, dto.UserID(c))
	if err != nil {
		return dto.Fail[TokenResponse](err.Error())
	}
	return dto.Ok(*buildMaskedTokenResponse(token))
}

func GetTokenAutoGroups(c fuego.ContextNoBody) (*dto.Response[dto.TokenAutoGroupsData], error) {
	userGroup, err := getTokenRequestUserGroup(dto.GinCtx(c))
	if err != nil {
		return dto.Fail[dto.TokenAutoGroupsData](err.Error())
	}
	return dto.Ok(dto.TokenAutoGroupsData{
		Groups:   service.GetUserAutoGroup(userGroup),
		MaxCount: setting.GetMaxTokenAutoGroups(),
	})
}

func GetTokenKey(c fuego.ContextNoBody) (*dto.Response[map[string]string], error) {
	id, err := c.PathParamIntErr("id")
	if err != nil {
		return dto.Fail[map[string]string](err.Error())
	}
	token, err := model.GetTokenByIds(id, dto.UserID(c))
	if err != nil {
		return dto.Fail[map[string]string](err.Error())
	}
	// Handing out a plaintext API key is the highest-value read in the product,
	// and it sits under UserAuth, so the admin audit fallback never covers it.
	// Without this an attacker inside a hijacked account can drain every key the
	// account owns and leave no trace at all.
	// The chat BFF resolving a key to relay a request is not a reveal to a
	// person; see middleware.ResolvedByBFF for why that is a secret, not a flag.
	if !middleware.ResolvedByBFF(dto.GinCtx(c)) {
		recordUserSecurityAudit(dto.GinCtx(c), dto.UserID(c), "token.key_view", map[string]interface{}{
			"id":   token.Id,
			"name": token.Name,
		})
	}
	return dto.Ok(map[string]string{
		"key": token.GetFullKey(),
	})
}

func GetTokenStatus(c *gin.Context) {
	tokenId := c.GetInt("token_id")
	userId := c.GetInt("id")
	token, err := model.GetTokenByIds(tokenId, userId)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	expiredAt := token.ExpiredTime
	if expiredAt == -1 {
		expiredAt = 0
	}
	c.JSON(200, dto.CreditSummary{
		Object:         "credit_summary",
		TotalGranted:   token.RemainQuota,
		TotalUsed:      0,
		TotalAvailable: token.RemainQuota,
		ExpiresAt:      expiredAt * 1000,
	})
}

func GetTokenUsage(c fuego.ContextNoBody) (*dto.Response[dto.TokenUsageData], error) {
	authHeader := c.Header("Authorization")
	if authHeader == "" {
		return dto.Fail[dto.TokenUsageData]("No Authorization header")
	}

	parts := strings.Split(authHeader, " ")
	if len(parts) != 2 || strings.ToLower(parts[0]) != "bearer" {
		return dto.Fail[dto.TokenUsageData]("Invalid Bearer token")
	}
	tokenKey := parts[1]

	token, err := model.GetTokenByKey(strings.TrimPrefix(tokenKey, "sk-"), false)
	if err != nil {
		common.SysError("failed to get token by key: " + err.Error())
		return dto.Fail[dto.TokenUsageData]("Failed to get token info, please try again later")
	}

	expiredAt := token.ExpiredTime
	if expiredAt == -1 {
		expiredAt = 0
	}

	data := dto.TokenUsageData{
		Object:             "token_usage",
		Name:               token.Name,
		TotalGranted:       token.RemainQuota + token.UsedQuota,
		TotalUsed:          token.UsedQuota,
		TotalAvailable:     token.RemainQuota,
		UnlimitedQuota:     token.UnlimitedQuota,
		ModelLimits:        token.GetModelLimitsMap(),
		ModelLimitsEnabled: token.ModelLimitsEnabled,
		ExpiresAt:          expiredAt,
	}
	// An admin-owned key is in public hands (the guest key), so it never reveals the account balance.
	if token.AllowUserQuotaQuery {
		owner, err := model.GetUserById(token.UserId, false)
		if err != nil {
			return dto.Fail[dto.TokenUsageData]("Failed to get token info, please try again later")
		}
		if owner.Role < common.RoleAdminUser {
			usedQuota, err := model.GetUserUsedQuota(token.UserId)
			if err != nil {
				common.SysError(common.LogText("failed to get user quota: %s", err.Error()))
				return dto.Fail[dto.TokenUsageData]("Failed to get token info, please try again later")
			}
			data.UserQuota = &dto.TokenUserQuota{TotalAvailable: owner.Quota, TotalUsed: usedQuota}
		}
	}
	return dto.Ok(data)
}

func AddToken(c fuego.ContextWithBody[dto.CreateTokenRequest]) (dto.MessageResponse, error) {
	token, err := c.Body()
	if err != nil {
		return dto.FailMsg(err.Error())
	}
	if len(token.Name) > 50 {
		return dto.FailMsg("Token name is too long")
	}
	if !token.UnlimitedQuota {
		if token.RemainQuota <= 0 {
			return dto.FailMsg("Token quota must be greater than 0. Enable unlimited quota for a free-tier key.")
		}
		maxQuotaValue := maxTokenQuota()
		if token.RemainQuota > maxQuotaValue {
			return dto.FailMsg(fmt.Sprintf("Quota value exceeds valid range, maximum is %s", logger.FormatQuota(maxQuotaValue)))
		}
	}
	maxTokens := operation_setting.GetMaxUserTokens()
	count, err := model.CountUserTokens(dto.UserID(c))
	if err != nil {
		return dto.FailMsg(err.Error())
	}
	if int(count) >= maxTokens {
		return dto.FailMsg(fmt.Sprintf("maximum token limit reached (%d)", maxTokens))
	}
	crossGroupRetry := token.Group == "auto" && token.CrossGroupRetry != nil && *token.CrossGroupRetry
	groupMapping := ""
	if token.GroupMapping != nil {
		groupMapping = *token.GroupMapping
	}
	key, err := common.GenerateKey()
	if err != nil {
		common.SysLog("failed to generate token key: " + err.Error())
		return dto.FailMsg("Failed to generate token")
	}
	groupMapping, err = sanitizeTokenGroupMapping(dto.UserID(c), groupMapping, "")
	if err != nil {
		return dto.FailMsg(err.Error())
	}
	cleanToken := model.Token{
		UserId:             dto.UserID(c),
		Name:               token.Name,
		Key:                key,
		CreatedTime:        common.GetTimestamp(),
		AccessedTime:       common.GetTimestamp(),
		ExpiredTime:        token.ExpiredTime,
		RemainQuota:        token.RemainQuota,
		UnlimitedQuota:     token.UnlimitedQuota,
		ModelLimitsEnabled: token.ModelLimitsEnabled,
		ModelLimits:        token.ModelLimits,
		AllowIps:           token.AllowIps,
		Group:              token.Group,
		CrossGroupRetry:    crossGroupRetry,
		GroupMapping:       groupMapping,
	}
	if token.Group == "auto" && token.AutoGroups != nil {
		if err := setTokenAutoGroups(dto.GinCtx(c), &cleanToken, *token.AutoGroups); err != nil {
			return dto.FailMsg(err.Error())
		}
	}
	cleanToken.AllowUserQuotaQuery = token.AllowUserQuotaQuery == nil || *token.AllowUserQuotaQuery
	if token.DefaultReasoningEffort != nil {
		effort, ok := normalizeTokenReasoningEffort(*token.DefaultReasoningEffort)
		if !ok {
			return dto.FailMsg("Invalid default reasoning effort")
		}
		cleanToken.DefaultReasoningEffort = effort
	}
	if token.PromptCache != nil {
		mode := strings.ToLower(strings.TrimSpace(*token.PromptCache))
		if !tokenPromptCacheModes[mode] {
			return dto.FailMsg("Invalid prompt cache mode")
		}
		cleanToken.PromptCache = mode
	}
	if token.MaxInputPrice != nil {
		if !validTokenPriceCap(*token.MaxInputPrice) {
			return dto.FailMsg("Invalid max input price")
		}
		cleanToken.MaxInputPrice = *token.MaxInputPrice
	}
	if token.MaxOutputPrice != nil {
		if !validTokenPriceCap(*token.MaxOutputPrice) {
			return dto.FailMsg("Invalid max output price")
		}
		cleanToken.MaxOutputPrice = *token.MaxOutputPrice
	}
	err = cleanToken.Insert()
	if err != nil {
		return dto.FailMsg(err.Error())
	}
	// Creating a key inside a hijacked account is how an intruder converts a
	// session into credentials that outlive it. On 2026-08-27 one was minted and
	// read back 23 seconds later, and only the read was recorded: reconstructing
	// the create needed a database restore.
	recordUserSecurityAudit(dto.GinCtx(c), dto.UserID(c), "token.create", map[string]interface{}{
		"id":              cleanToken.Id,
		"name":            cleanToken.Name,
		"unlimited_quota": cleanToken.UnlimitedQuota,
		"expired_time":    cleanToken.ExpiredTime,
		"group":           cleanToken.Group,
	})
	return dto.Msg("")
}

func DeleteToken(c fuego.ContextNoBody) (dto.MessageResponse, error) {
	id := c.PathParamInt("id")
	// Read before the delete: afterwards the row is gone and the audit could
	// only name an opaque id.
	name := ""
	if existing, lookupErr := model.GetTokenByIds(id, dto.UserID(c)); lookupErr == nil {
		name = existing.Name
	}
	err := model.DeleteTokenById(id, dto.UserID(c))
	if err != nil {
		return dto.FailMsg(err.Error())
	}
	recordUserSecurityAudit(dto.GinCtx(c), dto.UserID(c), "token.delete", map[string]interface{}{
		"id":   id,
		"name": name,
	})
	return dto.Msg("")
}

func UpdateToken(c fuego.Context[dto.UpdateTokenRequest, dto.StatusOnlyParams]) (*dto.Response[TokenResponse], error) {
	p, _ := dto.ParseParams[dto.StatusOnlyParams](c)
	token, err := c.Body()
	if err != nil {
		return dto.Fail[TokenResponse](err.Error())
	}
	if len(token.Name) > 50 {
		return dto.Fail[TokenResponse]("Token name is too long")
	}
	if !token.UnlimitedQuota {
		if token.RemainQuota <= 0 {
			return dto.Fail[TokenResponse]("Token quota must be greater than 0. Enable unlimited quota for a free-tier key.")
		}
		maxQuotaValue := maxTokenQuota()
		if token.RemainQuota > maxQuotaValue {
			return dto.Fail[TokenResponse](fmt.Sprintf("Quota value exceeds valid range, maximum is %s", logger.FormatQuota(maxQuotaValue)))
		}
	}
	cleanToken, err := model.GetTokenByIds(token.Id, dto.UserID(c))
	if err != nil {
		return dto.Fail[TokenResponse](err.Error())
	}
	if token.Status == common.TokenStatusEnabled {
		if cleanToken.Status == common.TokenStatusExpired && cleanToken.ExpiredTime <= common.GetTimestamp() && cleanToken.ExpiredTime != -1 {
			return dto.Fail[TokenResponse]("Token has expired and cannot be enabled. Please modify the expiration time or set it to never expire")
		}
		if cleanToken.Status == common.TokenStatusExhausted && cleanToken.RemainQuota <= 0 && !cleanToken.UnlimitedQuota {
			return dto.Fail[TokenResponse]("Token quota is exhausted and cannot be enabled. Please modify the remaining quota or set it to unlimited")
		}
	}
	before := map[string]interface{}{
		"status":                 cleanToken.Status,
		"group":                  cleanToken.Group,
		"group_mapping":          cleanToken.GroupMapping,
		"cross_group_retry":      cleanToken.CrossGroupRetry,
		"allow_user_quota_query": cleanToken.AllowUserQuotaQuery,
	}
	if p.StatusOnly != "" {
		cleanToken.Status = token.Status
	} else {
		if token.GroupMapping != nil {
			cleaned, err := sanitizeTokenGroupMapping(dto.UserID(c), *token.GroupMapping, cleanToken.GroupMapping)
			if err != nil {
				return dto.Fail[TokenResponse](err.Error())
			}
			token.GroupMapping = &cleaned
		}
		cleanToken.Name = token.Name
		cleanToken.ExpiredTime = token.ExpiredTime
		cleanToken.RemainQuota = token.RemainQuota
		cleanToken.UnlimitedQuota = token.UnlimitedQuota
		cleanToken.ModelLimitsEnabled = token.ModelLimitsEnabled
		cleanToken.ModelLimits = token.ModelLimits
		cleanToken.AllowIps = token.AllowIps
		if token.AllowUserQuotaQuery != nil {
			cleanToken.AllowUserQuotaQuery = *token.AllowUserQuotaQuery
		}
		if token.DefaultReasoningEffort != nil {
			effort, ok := normalizeTokenReasoningEffort(*token.DefaultReasoningEffort)
			if !ok {
				return dto.Fail[TokenResponse]("Invalid default reasoning effort")
			}
			cleanToken.DefaultReasoningEffort = effort
		}
		if token.PromptCache != nil {
			mode := strings.ToLower(strings.TrimSpace(*token.PromptCache))
			if !tokenPromptCacheModes[mode] {
				return dto.Fail[TokenResponse]("Invalid prompt cache mode")
			}
			cleanToken.PromptCache = mode
		}
		if token.MaxInputPrice != nil {
			if !validTokenPriceCap(*token.MaxInputPrice) {
				return dto.Fail[TokenResponse]("Invalid max input price")
			}
			cleanToken.MaxInputPrice = *token.MaxInputPrice
		}
		if token.MaxOutputPrice != nil {
			if !validTokenPriceCap(*token.MaxOutputPrice) {
				return dto.Fail[TokenResponse]("Invalid max output price")
			}
			cleanToken.MaxOutputPrice = *token.MaxOutputPrice
		}
		cleanToken.Group = token.Group
		if token.CrossGroupRetry != nil {
			cleanToken.CrossGroupRetry = *token.CrossGroupRetry
		}
		if token.GroupMapping != nil {
			cleanToken.GroupMapping = *token.GroupMapping
		}
		if token.Group != "auto" {
			cleanToken.CrossGroupRetry = false
			_ = cleanToken.SetAutoGroups(nil)
		} else if token.AutoGroups != nil {
			if err := setTokenAutoGroups(dto.GinCtx(c), cleanToken, *token.AutoGroups); err != nil {
				return dto.Fail[TokenResponse](err.Error())
			}
		}
	}
	err = cleanToken.Update()
	if err != nil {
		return dto.Fail[TokenResponse](err.Error())
	}
	after := map[string]interface{}{
		"status":                 cleanToken.Status,
		"group":                  cleanToken.Group,
		"group_mapping":          cleanToken.GroupMapping,
		"cross_group_retry":      cleanToken.CrossGroupRetry,
		"allow_user_quota_query": cleanToken.AllowUserQuotaQuery,
	}
	changed := map[string]interface{}{}
	for k, v := range after {
		if before[k] != v {
			changed[k] = map[string]interface{}{"from": before[k], "to": v}
		}
	}
	if len(changed) > 0 {
		recordUserSecurityAudit(dto.GinCtx(c), dto.UserID(c), "token.update", map[string]interface{}{
			"id":      cleanToken.Id,
			"name":    cleanToken.Name,
			"changed": changed,
		})
	}
	return dto.Ok(*buildMaskedTokenResponse(cleanToken))
}

// UpdateGuestTokenModelLimits sets ONLY model_limits on the token whose key is
// supplied, and only for the sync credential.
//
// The guest token is the key the logged-out web chat runs on, and its allowlist
// has to track the free catalogue: a free model added by a sync run 403s for
// guests until the token lists it. The sync used to do this through
// /api/token/search + PUT /api/token/, which need UserAuth; since the sync moved
// to a service token that owns no account those calls 401 and the refresh
// silently stopped (three free models were unreachable for guests before this).
//
// Restoring it must not restore admin reach, so this route exists instead of
// widening the token group: it takes a key rather than an id (no enumeration),
// writes one column, and refuses any caller that is not the sync.
func UpdateGuestTokenModelLimits(c fuego.ContextWithBody[dto.GuestTokenLimitsRequest]) (*dto.Response[dto.MessageResponse], error) {
	ginCtx := dto.GinCtx(c)
	if !middleware.AuthenticatedViaSyncToken(ginCtx) {
		return dto.Fail[dto.MessageResponse]("this route is limited to the sync service credential")
	}
	body, err := c.Body()
	if err != nil {
		return dto.Fail[dto.MessageResponse](err.Error())
	}
	key := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(body.Key), "sk-"))
	if key == "" {
		return dto.Fail[dto.MessageResponse]("token key is required")
	}
	token, err := model.GetTokenByKey(key, true)
	if err != nil || token == nil {
		return dto.Fail[dto.MessageResponse]("token not found")
	}
	before := token.ModelLimits
	if before == body.ModelLimits {
		return dto.Ok(dto.MessageResponse{Message: "unchanged"})
	}
	if err := token.UpdateModelLimitsOnly(body.ModelLimits); err != nil {
		return dto.Fail[dto.MessageResponse](err.Error())
	}
	// The key itself never enters the audit row; the id and the sizes are what
	// makes a surprise change legible later.
	recordUserSecurityAudit(ginCtx, token.UserId, "token.guest_model_limits", map[string]interface{}{
		"id":          token.Id,
		"name":        token.Name,
		"model_count": len(strings.Split(body.ModelLimits, ",")),
	})
	return dto.Ok(dto.MessageResponse{Message: "ok"})
}

// RenameTokenGroup moves every token pin from one group name to another when the
// sync renames a lane, so pinned users keep the lane instead of falling back to auto.
func RenameTokenGroup(c fuego.ContextWithBody[dto.TokenGroupRenameRequest]) (*dto.Response[dto.TokenGroupRenameResponse], error) {
	ginCtx := dto.GinCtx(c)
	if !middleware.AuthenticatedViaSyncToken(ginCtx) {
		return dto.Fail[dto.TokenGroupRenameResponse]("this route is limited to the sync service credential")
	}
	body, err := c.Body()
	if err != nil {
		return dto.Fail[dto.TokenGroupRenameResponse](err.Error())
	}
	if strings.TrimSpace(body.From) == "" || strings.TrimSpace(body.To) == "" {
		return dto.Fail[dto.TokenGroupRenameResponse]("from and to are required")
	}
	changed, err := model.RenameGroupInTokens(body.From, body.To)
	if err != nil {
		return dto.Fail[dto.TokenGroupRenameResponse](err.Error())
	}
	return dto.Ok(dto.TokenGroupRenameResponse{Changed: changed})
}

func DeleteTokenBatch(c fuego.ContextWithBody[dto.TokenBatch]) (*dto.Response[int], error) {
	tokenBatch, err := c.Body()
	if err != nil || len(tokenBatch.Ids) == 0 {
		return dto.Fail[int]("Invalid parameters")
	}
	count, err := model.BatchDeleteTokens(tokenBatch.Ids, dto.UserID(c))
	if err != nil {
		return dto.Fail[int](err.Error())
	}
	recordUserSecurityAudit(dto.GinCtx(c), dto.UserID(c), "token.delete_batch", map[string]interface{}{
		"count": count,
		"ids":   tokenBatch.Ids,
	})
	return dto.Ok(count)
}

func GetTokenKeysBatch(c *gin.Context) {
	tokenBatch := dto.TokenBatch{}
	if err := c.ShouldBindJSON(&tokenBatch); err != nil || len(tokenBatch.Ids) == 0 {
		common.ApiError(c, common.NewMessage("Invalid parameters"))
		return
	}
	if len(tokenBatch.Ids) > 100 {
		common.ApiErrorT(c, "Too many items in batch request, maximum is {{max}}", map[string]any{"max": 100})
		return
	}
	userId := c.GetInt("id")
	tokens, err := model.GetTokenKeysByIds(tokenBatch.Ids, userId)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	keysMap := make(map[int]string)
	revealed := make([]int, 0, len(tokens))
	for _, t := range tokens {
		keysMap[t.Id] = t.GetFullKey()
		revealed = append(revealed, t.Id)
	}
	// Bulk reveal is the cheaper path to every key an account owns, so it needs
	// the same trail as the single-token route.
	recordUserSecurityAudit(c, userId, "token.key_view_batch", map[string]interface{}{
		"count": len(revealed),
		"ids":   revealed,
	})
	common.ApiSuccess(c, gin.H{"keys": keysMap})
}
