package controller

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/oauth"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/console_setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/go-fuego/fuego"
	"golang.org/x/sync/semaphore"
)

func TestStatus(c fuego.ContextNoBody) (*dto.Response[dto.TestStatusData], error) {
	err := model.PingDB()
	if err != nil {
		return dto.Fail[dto.TestStatusData]("Database connection failed")
	}
	// 获取HTTP统计信息
	httpStats := middleware.GetStats()
	return dto.Ok(dto.TestStatusData{HttpStats: httpStats})
}

func GetStatus(c fuego.ContextNoBody) (*dto.Response[dto.StatusData], error) {
	cs := console_setting.GetConsoleSetting()
	passkeySetting := system_setting.PasskeySettingsSnapshot()
	common.OptionMapRWMutex.RLock()
	defer common.OptionMapRWMutex.RUnlock()

	legalSetting := system_setting.GetLegalSettings()

	data := dto.StatusData{
		Version:                  common.Version,
		StartTime:                common.StartTime,
		EmailVerification:        common.EmailVerificationEnabled,
		GitHubOAuth:              common.GitHubOAuthEnabled,
		GitHubClientId:           common.GitHubClientId,
		DiscordOAuth:             system_setting.GetDiscordSettings().Enabled,
		DiscordClientId:          system_setting.GetDiscordSettings().ClientId,
		GoogleOAuth:              system_setting.GetGoogleSettings().Enabled,
		GoogleClientId:           system_setting.GetGoogleSettings().ClientId,
		LinuxDOOAuth:             common.LinuxDOOAuthEnabled,
		LinuxDOClientId:          common.LinuxDOClientId,
		LinuxDOMinimumTrustLevel: common.LinuxDOMinimumTrustLevel,
		TelegramOAuth:            common.TelegramOAuthEnabled,
		TelegramOAuthConfigured:  oauth.TelegramConfigurationError() == nil,
		TelegramBotName:          common.TelegramBotName,
		Theme:                    system_setting.GetThemeSettings().Frontend,
		SystemName:               common.SystemName,
		Logo:                     common.Logo,
		FooterHtml:               common.Footer,
		WeChatQrcode:             common.WeChatAccountQRCodeImageURL,
		WeChatLogin:              common.WeChatAuthEnabled,
		ServerAddress:            system_setting.ServerAddress,
		TurnstileCheck:           common.TurnstileCheckEnabled,
		ConsentEnforced:          common.ConsentEnforcementEnabled,
		ConsentEnforcedSince:     common.ConsentEnforcedSince,
		TurnstileSiteKey:         common.TurnstileSiteKey,
		TopUpLink:                common.TopUpLink,
		DocsLink:                 operation_setting.GetGeneralSetting().DocsLink,
		QuotaPerUnit:             common.QuotaPerUnit,
		// 兼容旧前端：保留 display_in_currency，同时提供新的 quota_display_type
		DisplayInCurrency:              operation_setting.IsCurrencyDisplay(),
		QuotaDisplayType:               operation_setting.GetQuotaDisplayType(),
		CustomCurrencySymbol:           operation_setting.GetGeneralSetting().CustomCurrencySymbol,
		CustomCurrencyExchangeRate:     operation_setting.GetGeneralSetting().CustomCurrencyExchangeRate,
		EnableBatchUpdate:              common.BatchUpdateEnabled,
		EnableDrawing:                  common.DrawingEnabled,
		EnableTask:                     common.TaskEnabled,
		EnableDataExport:               common.DataExportEnabled,
		DataExportDefaultTime:          common.DataExportDefaultTime,
		DefaultCollapseSidebar:         common.DefaultCollapseSidebar,
		MjNotifyEnabled:                setting.MjNotifyEnabled,
		Chats:                          setting.Chats,
		DemoSiteEnabled:                operation_setting.DemoSiteEnabled,
		SelfUseModeEnabled:             operation_setting.SelfUseModeEnabled,
		RegisterEnabled:                common.RegisterEnabled,
		PasswordLoginEncryptionEnabled: common.PasswordLoginEncryptionEnabled,
		DefaultUseAutoGroup:            setting.DefaultUseAutoGroup,
		UsdExchangeRate:                operation_setting.USDExchangeRate,
		Price:                          operation_setting.Price,
		StripeUnitPrice:                setting.StripeUnitPrice,
		// 面板启用开关
		ApiInfoEnabled:       cs.ApiInfoEnabled,
		UptimeKumaEnabled:    cs.UptimeKumaEnabled,
		AnnouncementsEnabled: cs.AnnouncementsEnabled,
		FaqEnabled:           cs.FAQEnabled,
		// 模块管理配置
		HeaderNavModules:          common.OptionMap["HeaderNavModules"],
		SidebarModulesAdmin:       common.OptionMap["SidebarModulesAdmin"],
		OidcEnabled:               system_setting.GetOIDCSettings().Enabled,
		OidcClientId:              system_setting.GetOIDCSettings().ClientId,
		OidcAuthorizationEndpoint: system_setting.GetOIDCSettings().AuthorizationEndpoint,
		OidcDisplayName:           system_setting.GetOIDCSettings().GetEffectiveDisplayName(),
		PasskeyLogin:              passkeySetting.Enabled,
		PasskeyDisplayName:        passkeySetting.RPDisplayName,
		PasskeyRpId:               passkeySetting.EffectiveRPID(),
		PasskeyRpIds:              passkeySetting.RelyingPartyIDs(),
		PasskeyAllowInsecure:      passkeySetting.AllowInsecureOrigin,
		PasskeyUserVerification:   passkeySetting.UserVerification,
		PasskeyAttachment:         passkeySetting.AttachmentPreference,
		Setup:                     constant.Setup,
		UserAgreementEnabled:      legalSetting.UserAgreement != "",
		UserAgreementUrl:          externalDocUrl(legalSetting.UserAgreement),
		PrivacyPolicyEnabled:      legalSetting.PrivacyPolicy != "",
		PrivacyPolicyUrl:          externalDocUrl(legalSetting.PrivacyPolicy),
		AboutUrl:                  externalDocUrl(common.Interface2String(common.OptionMap["About"])),
		CheckinEnabled:            operation_setting.GetCheckinSetting().Enabled,
		PasswordLoginEnabled:      common.PasswordLoginEnabled,
		PasswordRegisterEnabled:   common.PasswordRegisterEnabled,
		LogExportEnabled:          operation_setting.GetLogSetting().UserExportEnabled,
		LogMaxRangeDays:           operation_setting.GetLogSetting().MaxRangeDays,
		QuotaRemindEnabled:        common.QuotaRemindEnabled,
		QuotaRemindThreshold:      common.QuotaRemindThreshold,
		QN:                        "new-api",
	}

	// 根据启用状态注入可选内容
	if cs.ApiInfoEnabled {
		data.ApiInfo = console_setting.GetApiInfo()
	}
	if cs.AnnouncementsEnabled {
		data.Announcements = console_setting.GetAnnouncements()
	}
	if cs.FAQEnabled {
		data.FAQ = console_setting.GetFAQ()
	}

	// Add enabled custom OAuth providers
	customProviders := oauth.GetEnabledCustomProviders()
	if len(customProviders) > 0 {
		providersInfo := make([]dto.CustomOAuthInfo, 0, len(customProviders))
		for _, p := range customProviders {
			config := p.GetConfig()
			providersInfo = append(providersInfo, dto.CustomOAuthInfo{
				Id:                    config.Id,
				Name:                  config.Name,
				Slug:                  config.Slug,
				Icon:                  config.Icon,
				ClientId:              config.ClientId,
				AuthorizationEndpoint: config.AuthorizationEndpoint,
				Scopes:                config.Scopes,
			})
		}
		data.CustomOAuthProviders = providersInfo
	}

	return dto.Ok(data)
}

func GetNotice(c fuego.ContextNoBody) (*dto.Response[string], error) {
	common.OptionMapRWMutex.RLock()
	defer common.OptionMapRWMutex.RUnlock()
	return dto.Ok(common.Interface2String(common.OptionMap["Notice"]))
}

func GetAbout(c fuego.ContextNoBody) (*dto.Response[string], error) {
	common.OptionMapRWMutex.RLock()
	defer common.OptionMapRWMutex.RUnlock()
	return dto.Ok(common.Interface2String(common.OptionMap["About"]))
}

// externalDocUrl returns the trimmed content when it is a plain http(s) URL,
// otherwise an empty string. Used to let the login/register pages and nav bar
// link directly to an external document instead of the internal viewer route.
func externalDocUrl(content string) string {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return ""
	}
	if parsed.Host == "" {
		return ""
	}
	return trimmed
}

func GetUserAgreement(c fuego.ContextNoBody) (*dto.Response[string], error) {
	return dto.Ok(system_setting.GetLegalSettings().UserAgreement)
}

func GetPrivacyPolicy(c fuego.ContextNoBody) (*dto.Response[string], error) {
	return dto.Ok(system_setting.GetLegalSettings().PrivacyPolicy)
}

func GetMidjourney(c fuego.ContextNoBody) (*dto.Response[string], error) {
	common.OptionMapRWMutex.RLock()
	defer common.OptionMapRWMutex.RUnlock()
	return dto.Ok(common.Interface2String(common.OptionMap["Midjourney"]))
}

func GetHomePageContent(c fuego.ContextNoBody) (*dto.Response[string], error) {
	common.OptionMapRWMutex.RLock()
	defer common.OptionMapRWMutex.RUnlock()
	return dto.Ok(common.Interface2String(common.OptionMap["HomePageContent"]))
}

// Limit anonymous email work independently of the per-IP request limits.
const maxAccountEmails = 32

var accountEmailSlots = semaphore.NewWeighted(maxAccountEmails)

// WaitForAccountEmails drains accepted work after HTTP shutdown, before the DB closes.
func WaitForAccountEmails(ctx context.Context) error {
	if err := accountEmailSlots.Acquire(ctx, maxAccountEmails); err != nil {
		return err
	}
	accountEmailSlots.Release(maxAccountEmails)
	return nil
}

// dispatchAccountEmail keeps both the account lookup and provider latency out
// of the HTTP response, so the answer never reveals whether an address is
// registered. Never pass a pooled Gin context or the original request to the worker.
func dispatchAccountEmail(c *gin.Context, email string, deliver func(email, lang, requestID string)) (dto.MessageResponse, error) {
	lang, requestID := i18n.StatedLang(c), c.GetString(common.RequestIdKey)
	if !accountEmailSlots.TryAcquire(1) {
		return dto.FailMsg("Please try again later.")
	}
	go func() {
		defer accountEmailSlots.Release(1)
		defer func() {
			if recover() != nil {
				common.SysError(common.LogText("Account email worker panicked (request %s)", requestID))
			}
		}()
		deliver(email, lang, requestID)
	}()
	return dto.Msg("")
}

func SendEmailVerification(c fuego.ContextWithParams[dto.EmailParams]) (dto.MessageResponse, error) {
	p, err := dto.ParseParams[dto.EmailParams](c)
	if err != nil {
		return dto.FailMsg("Invalid parameters")
	}
	requireEmail, err := passwordRegistrationPolicy()
	if err != nil {
		return dto.FailMsg(err.Error())
	}
	if !requireEmail {
		return dto.FailMsg("Email verification for registration is disabled")
	}
	email, err := service.ValidateAccountEmail(p.Email)
	if err != nil {
		return dto.FailMsg(err.Error())
	}
	return dispatchAccountEmail(dto.GinCtx(c), email, deliverRegistrationEmail)
}

func deliverRegistrationEmail(email, lang, requestID string) {
	count, err := model.CountUsersByEmail(email)
	if err != nil {
		common.SysError(common.LogText("Registration email lookup failed (request %s)", requestID))
		return
	}
	if count > 0 {
		return
	}
	// Registration may have closed while the lookup was in flight.
	if requireEmail, err := passwordRegistrationPolicy(); err != nil || !requireEmail {
		return
	}
	common.OptionMapRWMutex.RLock()
	systemName := map[string]any{"SystemName": common.SystemName}
	common.OptionMapRWMutex.RUnlock()
	code := common.GenerateVerificationCode(6)
	subject := i18n.Translate(lang, i18n.MsgEmailVerificationSubject, systemName)
	content := fmt.Sprintf("<p>%s</p><p>%s</p><p>%s</p>",
		i18n.Translate(lang, i18n.MsgEmailVerificationGreeting, systemName),
		i18n.Translate(lang, i18n.MsgEmailVerificationCode, map[string]any{"Code": code}),
		i18n.Translate(lang, i18n.MsgEmailVerificationValidity, map[string]any{"Minutes": common.VerificationValidMinutes}))
	common.RegisterVerificationCodeWithKey(email, code, common.EmailVerificationPurpose)
	if err := common.SendEmail(subject, email, content); err != nil {
		// A later delivery may already have replaced this code.
		common.ConsumeCodeWithKey(email, code, common.EmailVerificationPurpose)
		common.SysError(common.LogText("Registration email delivery failed (request %s, error %T)", requestID, err))
	}
}

func SendPasswordResetEmail(c fuego.ContextWithParams[dto.EmailParams]) (dto.MessageResponse, error) {
	p, err := dto.ParseParams[dto.EmailParams](c)
	if err != nil {
		return dto.FailMsg("Invalid parameters")
	}
	if !passwordLoginEnabled() {
		return dto.FailMsg("Password login has been disabled by administrator")
	}
	email := model.NormalizeEmail(p.Email)
	if err := common.Validate.Var(email, "required,email"); err != nil {
		return dto.FailMsg("Invalid parameters")
	}
	return dispatchAccountEmail(dto.GinCtx(c), email, deliverPasswordResetEmail)
}

func deliverPasswordResetEmail(email, lang, requestID string) {
	user, err := model.GetUniqueUserForPasswordReset(email)
	if err != nil {
		if !errors.Is(err, model.ErrEmailNotFound) {
			common.SysError(common.LogText("Password reset email lookup failed (request %s)", requestID))
		}
		return
	}
	// An account without an email is reached at the address it uses as its username.
	mailbox := strings.TrimSpace(user.Email)
	if mailbox == "" {
		mailbox = strings.TrimSpace(user.Username)
	}
	storedEmail := model.NormalizeEmail(mailbox)
	if storedEmail == "" || storedEmail != email {
		return
	}
	if !passwordLoginEnabled() {
		return
	}
	if preferred := user.GetSetting().Language; preferred != "" {
		lang = preferred
	}
	common.OptionMapRWMutex.RLock()
	systemName := map[string]any{"SystemName": common.SystemName}
	common.OptionMapRWMutex.RUnlock()
	code := common.GenerateVerificationCode(0)
	// The bundled UI serves the confirm page at /user/reset; a separate
	// frontend owns its own route, so the path follows the base.
	resetPath := "/user/reset"
	if system_setting.FrontendAddress != "" {
		resetPath = "/reset"
	}
	link := fmt.Sprintf("%s%s?email=%s&token=%s", system_setting.UserLinkBase(), resetPath, url.QueryEscape(storedEmail), url.QueryEscape(code))
	linkParams := map[string]any{"Link": link}
	subject := i18n.Translate(lang, i18n.MsgEmailPasswordResetSubject, systemName)
	content := fmt.Sprintf("<p>%s</p><p>%s</p><p>%s </p><p>%s</p>",
		i18n.Translate(lang, i18n.MsgEmailPasswordResetGreeting, systemName),
		i18n.Translate(lang, i18n.MsgEmailPasswordResetLink, linkParams),
		i18n.Translate(lang, i18n.MsgEmailPasswordResetLinkFallback, linkParams),
		i18n.Translate(lang, i18n.MsgEmailPasswordResetValidity, map[string]any{"Minutes": common.VerificationValidMinutes}))
	// Keep the mailbox spelling on file for delivery, including legacy mixed-case local parts.
	common.RegisterVerificationCodeWithKey(storedEmail, code, common.PasswordResetPurpose)
	if err := common.SendEmail(subject, mailbox, content); err != nil {
		common.ConsumeCodeWithKey(storedEmail, code, common.PasswordResetPurpose)
		common.SysError(common.LogText("Password reset email delivery failed (request %s, error %T)", requestID, err))
	}
}

func passwordLoginEnabled() bool {
	common.OptionMapRWMutex.RLock()
	defer common.OptionMapRWMutex.RUnlock()
	return common.PasswordLoginEnabled
}

func ResetPassword(c fuego.ContextWithBody[dto.PasswordResetRequest]) (*dto.Response[string], error) {
	if !passwordLoginEnabled() {
		return dto.Fail[string]("Password login has been disabled by administrator")
	}
	req, err := c.Body()
	if err != nil {
		return dto.Fail[string]("Invalid parameters")
	}
	req.Email = model.NormalizeEmail(req.Email)
	if req.Email == "" || req.Token == "" {
		return dto.Fail[string]("Invalid parameters")
	}
	if !common.ConsumeCodeWithKey(req.Email, req.Token, common.PasswordResetPurpose) {
		return dto.Fail[string]("Reset link is invalid or has expired")
	}
	password := common.GenerateVerificationCode(12)
	err = model.ResetUserPasswordByEmail(req.Email, password)
	if err != nil {
		common.SysError("failed to reset password for " + req.Email + ": " + err.Error())
		return dto.Fail[string]("Failed to reset password, please try again later")
	}
	return dto.Ok(password)
}
