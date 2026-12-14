package middleware

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	hosttypes "github.com/QuantumNous/new-api/types"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/sjson"
)

const (
	freeAutoClaimedMark = "free_auto_claimed"
	freeAutoBaseKey     = "free_auto_base_groups"
	// FreeAutoNoLaneKey names the free-auto model that lost its last lane between the check and routing.
	FreeAutoNoLaneKey = "free_auto_no_lane"
	FreeAutoHeader    = "X-UnoRouter-Served-By"
)

type FreeAutoVerdict int

const (
	FreeAutoUsable FreeAutoVerdict = iota
	FreeAutoFull
	FreeAutoConsent
	FreeAutoForbidden
	FreeAutoGroupForbidden
	FreeAutoUnserved
)

type freeAutoBaseGroups struct {
	using          string
	token          string
	mappingApplied bool
	ordered        bool
}

// FreeAutoResolve rewrites a chat completion for free-auto to the first FreeAutoModels entry this caller could use right now.
func FreeAutoResolve() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !setting.FreeAutoEnabled() || c.Request.Method != http.MethodPost ||
			c.Request.URL.Path != "/v1/chat/completions" ||
			!strings.HasPrefix(c.Request.Header.Get("Content-Type"), "application/json") {
			c.Next()
			return
		}
		req, err := getModelFromRequest(c)
		if err != nil || req.Model != setting.FreeAutoModelName {
			c.Next()
			return
		}
		c.Set(freeAutoBaseKey, freeAutoBaseGroups{
			using:          common.GetContextKeyString(c, constant.ContextKeyUsingGroup),
			token:          common.GetContextKeyString(c, constant.ContextKeyTokenGroup),
			mappingApplied: common.GetContextKeyBool(c, constant.ContextKeyTokenGroupMappingApplied),
			ordered:        common.GetContextKeyBool(c, constant.ContextKeyTokenGroupOrdered),
		})
		var skipped []string
		seen := map[FreeAutoVerdict]bool{}
		var consent *ConsentRefusalError
		for _, candidate := range setting.FreeAutoModels() {
			verdict, refusal := CheckFreeAutoCandidate(c, candidate)
			// The distributor resolves the chosen model's groups again from the key's own.
			restoreFreeAutoGroups(c)
			if verdict != FreeAutoUsable {
				seen[verdict] = true
				if consent == nil {
					consent = refusal
				}
				skipped = append(skipped, candidate)
				continue
			}
			if err := RewriteBodyModel(c, candidate); err != nil {
				ReleaseFreeModelSlot(c)
				abortWithOpenAiMessage(c, BodyErrorStatus(err), err.Error(), types.ErrorCodeReadRequestBodyFailed)
				return
			}
			c.Set(freeAutoClaimedMark, true)
			MarkFreeAutoServed(c, candidate, skipped)
			c.Writer = &servedByWriter{ResponseWriter: c.Writer, c: c}
			c.Next()
			return
		}
		refuseFreeAuto(c, seen, consent, skipped)
	}
}

// refuseFreeAuto answers with the reason that a retry could change first, so a full list never reads as forbidden.
func refuseFreeAuto(c *gin.Context, seen map[FreeAutoVerdict]bool, consent *ConsentRefusalError, skipped []string) {
	status, code, param := http.StatusNotFound, string(types.ErrorCodeModelNotFound), ""
	msg := i18n.T(c, i18n.MsgFreeAutoUnavailable)
	switch {
	case seen[FreeAutoFull]:
		status, code = http.StatusTooManyRequests, string(types.ErrorCodeRateLimitExceeded)
		msg = i18n.T(c, i18n.MsgFreeAutoFull)
		c.Header("Retry-After", "60")
	case seen[FreeAutoConsent] && consent != nil:
		status, code, param, msg = http.StatusForbidden, consent.Code, consent.Param, consent.Message
	case seen[FreeAutoGroupForbidden]:
		status, code, msg = http.StatusForbidden, "", headerGroupForbiddenMessage
	case seen[FreeAutoForbidden]:
		status, code = http.StatusForbidden, ""
		msg = i18n.T(c, i18n.MsgDistributorTokenModelForbidden, map[string]any{"Model": setting.FreeAutoModelName})
	}
	if model.DB != nil && rateLimitRejectionLoggable("freeauto:"+strconv.Itoa(c.GetInt("id"))+":"+strconv.Itoa(status), 60) {
		other := model.NewLogOther()
		other.SetPublic("status_code", status)
		other.SetPublic("free_auto", true)
		other.SetPublic("free_auto_skipped", skipped)
		model.RecordErrorLog(c, c.GetInt("id"), 0, setting.FreeAutoModelName, c.GetString("token_name"), msg,
			c.GetInt("token_id"), 0, false, c.GetString("group"), 0, other)
	}
	abortWithOpenAiError(c, status, msg, code, param)
}

func CheckFreeAutoCandidate(c *gin.Context, modelName string) (FreeAutoVerdict, *ConsentRefusalError) {
	restoreFreeAutoGroups(c)
	if !strings.HasSuffix(modelName, ":free") || !model.ModelHasAnyChannel(modelName) {
		return FreeAutoUnserved, nil
	}
	if common.GetContextKeyBool(c, constant.ContextKeyTokenModelLimitEnabled) {
		limit, _ := common.GetContextKey(c, constant.ContextKeyTokenModelLimit)
		allowed, _ := limit.(map[string]bool)
		if !allowed[setting.FreeAutoModelName] && !TokenModelLimitAllows(allowed, modelName) {
			return FreeAutoForbidden, nil
		}
	}
	usingGroup, groupRefused := resolveRequestGroup(c, modelName)
	if groupRefused != nil {
		if groupRefused.status == http.StatusForbidden {
			return FreeAutoGroupForbidden, nil
		}
		return FreeAutoFull, nil
	}
	if refusal := ConsentRefusal(c, modelName); refusal != nil {
		return FreeAutoConsent, refusal
	}
	if !freeAutoHasLane(c, modelName, usingGroup) {
		return FreeAutoFull, nil
	}
	userSetting, _ := common.GetContextKeyType[hosttypes.UserSetting](c, constant.ContextKeyUserSetting)
	if userId := c.GetInt("id"); userId > 0 && !userSetting.UnlimitedFreeModels {
		hasIdentity := common.GetContextKeyBool(c, constant.ContextKeyUserHasIdentity)
		usedQuota := common.GetContextKeyInt(c, constant.ContextKeyUserUsedQuota)
		verified := service.FreeUserVerified(hasIdentity, usedQuota, common.GetContextKeyString(c, constant.ContextKeyUserEmail))
		spent := usedQuota > 0 || common.GetContextKeyInt(c, constant.ContextKeyUserQuota) > 0
		if !service.FreeFairShareAdmit(userId, modelName, service.FreeFairShareWeightPct(spent, hasIdentity, verified)) {
			return FreeAutoFull, nil
		}
	}
	if !ClaimFreeModelSlot(c, modelName) {
		return FreeAutoFull, nil
	}
	return FreeAutoUsable, nil
}

func freeAutoHasLane(c *gin.Context, modelName, usingGroup string) bool {
	groups := []string{usingGroup}
	if usingGroup == "auto" || service.IsCompositeTokenGroup(usingGroup) {
		groups = service.GetTokenAutoGroups(c, common.GetContextKeyString(c, constant.ContextKeyUserGroup), usingGroup)
	}
	for _, group := range groups {
		if model.GetChannelForLog(group, modelName, c.Request.URL.Path) != nil {
			return true
		}
	}
	return false
}

func restoreFreeAutoGroups(c *gin.Context) {
	value, ok := c.Get(freeAutoBaseKey)
	if !ok {
		return
	}
	base, _ := value.(freeAutoBaseGroups)
	common.SetContextKey(c, constant.ContextKeyUsingGroup, base.using)
	common.SetContextKey(c, constant.ContextKeyTokenGroup, base.token)
	common.SetContextKey(c, constant.ContextKeyTokenGroupMappingApplied, base.mappingApplied)
	common.SetContextKey(c, constant.ContextKeyTokenGroupOrdered, base.ordered)
}

// freeAutoWithoutLane hands a free-auto request whose model has no lane to the relay, which moves on to the next model.
func freeAutoWithoutLane(c *gin.Context, modelName string) bool {
	if common.GetContextKeyString(c, constant.ContextKeyFreeAutoServed) == "" {
		return false
	}
	c.Set(FreeAutoNoLaneKey, modelName)
	common.SetContextKey(c, constant.ContextKeyRequestStartTime, time.Now())
	c.Set("original_model", modelName)
	c.Next()
	return true
}

func BodyErrorStatus(err error) int {
	switch {
	case common.IsRequestBodyTooLargeError(err) || errors.Is(err, common.ErrRequestBodyTooLarge):
		return http.StatusRequestEntityTooLarge
	case errors.Is(err, common.ErrLargeBodyBusy):
		return http.StatusServiceUnavailable
	}
	return http.StatusBadRequest
}

// RewriteBodyModel replaces the stored body's model so every later reader asks for modelName.
func RewriteBodyModel(c *gin.Context, modelName string) error {
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return err
	}
	body, err := io.ReadAll(common.NewReplayableBodyReader(storage))
	if err != nil {
		return err
	}
	body, err = sjson.SetBytes(body, "model", modelName)
	if err != nil {
		return err
	}
	replaced, err := common.CreateBodyStorage(body)
	if err != nil {
		return err
	}
	storage.Close()
	c.Set(common.KeyBodyStorage, replaced)
	c.Request.Body = io.NopCloser(replaced)
	return nil
}

func MarkFreeAutoServed(c *gin.Context, modelName string, skipped []string) {
	common.SetContextKey(c, constant.ContextKeyFreeAutoServed, modelName)
	common.SetContextKey(c, constant.ContextKeyFreeAutoSkipped, skipped)
	common.SetContextKey(c, constant.ContextKeyOriginalModel, modelName)
}

// servedByWriter names the model in the header only when its answer commits the headers, since a later switch could not correct them.
type servedByWriter struct {
	gin.ResponseWriter
	c       *gin.Context
	decided bool
}

func (w *servedByWriter) decide(first []byte) {
	if w.decided {
		return
	}
	w.decided = true
	if w.ResponseWriter.Written() || w.ResponseWriter.Status() >= http.StatusBadRequest ||
		string(first) == " " || bytes.HasPrefix(first, []byte(": PING")) {
		return
	}
	if served := common.GetContextKeyString(w.c, constant.ContextKeyFreeAutoServed); served != "" {
		w.ResponseWriter.Header().Set(FreeAutoHeader, served)
	}
}

func (w *servedByWriter) Write(data []byte) (int, error) {
	w.decide(data)
	return w.ResponseWriter.Write(data)
}

func (w *servedByWriter) WriteString(s string) (int, error) {
	w.decide([]byte(s))
	return w.ResponseWriter.WriteString(s)
}

func (w *servedByWriter) WriteHeaderNow() {
	w.decide(nil)
	w.ResponseWriter.WriteHeaderNow()
}

func (w *servedByWriter) Flush() {
	w.decide(nil)
	w.ResponseWriter.Flush()
}

func (w *servedByWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
