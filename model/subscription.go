package model

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/cachex"
	"github.com/samber/hot"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// Subscription duration units
const (
	SubscriptionDurationYear   = "year"
	SubscriptionDurationMonth  = "month"
	SubscriptionDurationDay    = "day"
	SubscriptionDurationHour   = "hour"
	SubscriptionDurationCustom = "custom"
)

// Subscription quota reset period
const (
	SubscriptionResetNever   = "never"
	SubscriptionResetDaily   = "daily"
	SubscriptionResetWeekly  = "weekly"
	SubscriptionResetMonthly = "monthly"
	SubscriptionResetCustom  = "custom"
)

var (
	ErrSubscriptionOrderNotFound      = errors.New("subscription order not found")
	ErrSubscriptionOrderStatusInvalid = errors.New("subscription order status invalid")
)

const (
	subscriptionPlanCacheNamespace     = "new-api:subscription_plan:v1"
	subscriptionPlanInfoCacheNamespace = "new-api:subscription_plan_info:v1"
)

var (
	subscriptionPlanCacheOnce     sync.Once
	subscriptionPlanInfoCacheOnce sync.Once

	subscriptionPlanCache     *cachex.HybridCache[SubscriptionPlan]
	subscriptionPlanInfoCache *cachex.HybridCache[SubscriptionPlanInfo]
)

func subscriptionPlanCacheTTL() time.Duration {
	ttlSeconds := common.GetEnvOrDefault("SUBSCRIPTION_PLAN_CACHE_TTL", 300)
	if ttlSeconds <= 0 {
		ttlSeconds = 300
	}
	return time.Duration(ttlSeconds) * time.Second
}

func subscriptionPlanInfoCacheTTL() time.Duration {
	ttlSeconds := common.GetEnvOrDefault("SUBSCRIPTION_PLAN_INFO_CACHE_TTL", 120)
	if ttlSeconds <= 0 {
		ttlSeconds = 120
	}
	return time.Duration(ttlSeconds) * time.Second
}

func subscriptionPlanCacheCapacity() int {
	capacity := common.GetEnvOrDefault("SUBSCRIPTION_PLAN_CACHE_CAP", 5000)
	if capacity <= 0 {
		capacity = 5000
	}
	return capacity
}

func subscriptionPlanInfoCacheCapacity() int {
	capacity := common.GetEnvOrDefault("SUBSCRIPTION_PLAN_INFO_CACHE_CAP", 10000)
	if capacity <= 0 {
		capacity = 10000
	}
	return capacity
}

func getSubscriptionPlanCache() *cachex.HybridCache[SubscriptionPlan] {
	subscriptionPlanCacheOnce.Do(func() {
		ttl := subscriptionPlanCacheTTL()
		subscriptionPlanCache = cachex.NewHybridCache[SubscriptionPlan](cachex.HybridCacheConfig[SubscriptionPlan]{
			Namespace: cachex.Namespace(subscriptionPlanCacheNamespace),
			Redis:     common.RDB,
			RedisEnabled: func() bool {
				return common.RedisEnabled && common.RDB != nil
			},
			RedisCodec: cachex.JSONCodec[SubscriptionPlan]{},
			Memory: func() *hot.HotCache[string, SubscriptionPlan] {
				return hot.NewHotCache[string, SubscriptionPlan](hot.LRU, subscriptionPlanCacheCapacity()).
					WithTTL(ttl).
					WithJanitor().
					Build()
			},
		})
	})
	return subscriptionPlanCache
}

func getSubscriptionPlanInfoCache() *cachex.HybridCache[SubscriptionPlanInfo] {
	subscriptionPlanInfoCacheOnce.Do(func() {
		ttl := subscriptionPlanInfoCacheTTL()
		subscriptionPlanInfoCache = cachex.NewHybridCache[SubscriptionPlanInfo](cachex.HybridCacheConfig[SubscriptionPlanInfo]{
			Namespace: cachex.Namespace(subscriptionPlanInfoCacheNamespace),
			Redis:     common.RDB,
			RedisEnabled: func() bool {
				return common.RedisEnabled && common.RDB != nil
			},
			RedisCodec: cachex.JSONCodec[SubscriptionPlanInfo]{},
			Memory: func() *hot.HotCache[string, SubscriptionPlanInfo] {
				return hot.NewHotCache[string, SubscriptionPlanInfo](hot.LRU, subscriptionPlanInfoCacheCapacity()).
					WithTTL(ttl).
					WithJanitor().
					Build()
			},
		})
	})
	return subscriptionPlanInfoCache
}

func subscriptionPlanCacheKey(id int) string {
	if id <= 0 {
		return ""
	}
	return strconv.Itoa(id)
}

// InvalidateSubscriptionPlanCache drops a plan written on this node from the
// cache and tells the other nodes to drop their copies.
func InvalidateSubscriptionPlanCache(planId int) {
	if planId <= 0 {
		return
	}
	cache := getSubscriptionPlanCache()
	_, _ = cache.DeleteMany([]string{subscriptionPlanCacheKey(planId)})
	infoCache := getSubscriptionPlanInfoCache()
	_ = infoCache.Purge()
	BumpSyncTopic(SyncTopicSubscriptionPlans)
}

// PurgeSubscriptionPlanCache drops every cached plan, so the next reads load
// them from the database.
func PurgeSubscriptionPlanCache() error {
	if err := getSubscriptionPlanCache().Purge(); err != nil {
		return err
	}
	return getSubscriptionPlanInfoCache().Purge()
}

// Subscription plan
type SubscriptionPlan struct {
	Id int `json:"id"`

	Title    string `json:"title" gorm:"type:varchar(128);not null"`
	Subtitle string `json:"subtitle" gorm:"type:varchar(255);default:''"`

	// Display money amount (follow existing code style: float64 for money)
	PriceAmount float64 `json:"price_amount" gorm:"type:decimal(10,6);not null;default:0"`
	Currency    string  `json:"currency" gorm:"type:varchar(8);not null;default:'USD'"`

	DurationUnit  string `json:"duration_unit" gorm:"type:varchar(16);not null;default:'month'"`
	DurationValue int    `json:"duration_value" gorm:"type:int;not null;default:1"`
	CustomSeconds int64  `json:"custom_seconds" gorm:"type:bigint;not null;default:0"`

	Enabled   bool `json:"enabled" gorm:"default:true"`
	SortOrder int  `json:"sort_order" gorm:"type:int;default:0"`

	AllowBalancePay *bool `json:"allow_balance_pay"`

	// Allow falling back to wallet balance after subscription quota is exhausted (empty = true)
	AllowWalletOverflow *bool `json:"allow_wallet_overflow"`

	StripePriceId         string `json:"stripe_price_id" gorm:"type:varchar(128);default:''"`
	CreemProductId        string `json:"creem_product_id" gorm:"type:varchar(128);default:''"`
	WaffoPancakeProductId string `json:"waffo_pancake_product_id" gorm:"type:varchar(128);default:''"`
	NowPaymentsPlanId     string `json:"nowpayments_plan_id" gorm:"type:varchar(128);default:''"`

	// Max purchases per user (0 = unlimited)
	MaxPurchasePerUser int `json:"max_purchase_per_user" gorm:"type:int;default:0"`

	// Upgrade user group after purchase (empty = no change)
	UpgradeGroup string `json:"upgrade_group" gorm:"type:varchar(64);default:''"`

	// Downgrade user group on expiry (empty = revert to the group held before purchase)
	DowngradeGroup string `json:"downgrade_group" gorm:"type:varchar(64);default:''"`

	// Percent shaved off the free-model rate-limit window while subscribed
	// (0 = none, 100 = no wait). Shares one field on the user with the Discord
	// server-tag perk, so the higher of the two applies.
	FreeRateLimitWindowPct int `json:"free_rate_limit_window_pct" gorm:"type:int;default:0"`

	// Total quota (amount in quota units, 0 = unlimited)
	TotalAmount int64 `json:"total_amount" gorm:"type:bigint;not null;default:0"`

	// Quota reset period for plan
	QuotaResetPeriod        string `json:"quota_reset_period" gorm:"type:varchar(16);default:'never'"`
	QuotaResetCustomSeconds int64  `json:"quota_reset_custom_seconds" gorm:"type:bigint;default:0"`

	CreatedAt int64 `json:"created_at" gorm:"bigint"`
	UpdatedAt int64 `json:"updated_at" gorm:"bigint"`
}

func (p *SubscriptionPlan) BeforeCreate(tx *gorm.DB) error {
	now := common.GetTimestamp()
	p.CreatedAt = now
	p.UpdatedAt = now
	return nil
}

func (p *SubscriptionPlan) BeforeUpdate(tx *gorm.DB) error {
	p.UpdatedAt = common.GetTimestamp()
	return nil
}

func (p *SubscriptionPlan) NormalizeDefaults() {
	if p.AllowBalancePay == nil {
		p.AllowBalancePay = common.GetPointer(true)
	}
	if p.AllowWalletOverflow == nil {
		p.AllowWalletOverflow = common.GetPointer(true)
	}
}

// Subscription order (payment -> webhook -> create UserSubscription)
type SubscriptionOrder struct {
	Id     int     `json:"id"`
	UserId int     `json:"user_id" gorm:"index"`
	PlanId int     `json:"plan_id" gorm:"index"`
	Money  float64 `json:"money"`

	TradeNo         string `json:"trade_no" gorm:"unique;type:varchar(255);index"`
	PaymentMethod   string `json:"payment_method" gorm:"type:varchar(50)"`
	PaymentProvider string `json:"payment_provider" gorm:"type:varchar(50);default:''"`
	Status          string `json:"status"`
	CreateTime      int64  `json:"create_time"`
	CompleteTime    int64  `json:"complete_time"`
	InvoiceUrl      string `json:"invoice_url" gorm:"type:varchar(512);default:''"`
	// Provider-side payment id, the only handle a stalled order can be polled by.
	ProviderPaymentId string `json:"-" gorm:"type:varchar(64);default:'';index"`

	// Raw provider webhook event, includes customer email/name. Never serialized to clients.
	ProviderPayload string `json:"-" gorm:"type:text"`
}

func (o *SubscriptionOrder) Insert() error {
	if o.CreateTime == 0 {
		o.CreateTime = common.GetTimestamp()
	}
	return DB.Create(o).Error
}

func (o *SubscriptionOrder) Update() error {
	return DB.Save(o).Error
}

func GetSubscriptionOrderByTradeNo(tradeNo string) *SubscriptionOrder {
	if tradeNo == "" {
		return nil
	}
	var order SubscriptionOrder
	if err := DB.Where("trade_no = ?", tradeNo).First(&order).Error; err != nil {
		return nil
	}
	return &order
}

func SetSubscriptionOrderProviderPaymentId(tradeNo string, paymentId string) error {
	if tradeNo == "" || paymentId == "" {
		return nil
	}
	return DB.Model(&SubscriptionOrder{}).
		Where("trade_no = ? AND provider_payment_id = ?", tradeNo, "").
		Update("provider_payment_id", paymentId).Error
}

func GetPendingSubscriptionOrdersWithProviderPaymentId(provider string, newerThan int64, olderThan int64, limit int) ([]*SubscriptionOrder, error) {
	var orders []*SubscriptionOrder
	err := DB.Where("payment_provider = ? AND status = ? AND provider_payment_id <> '' AND create_time BETWEEN ? AND ?",
		provider, common.TopUpStatusPending, newerThan, olderThan).
		Order("create_time asc").Limit(limit).Find(&orders).Error
	return orders, err
}

func GetUserSubscriptionOrders(userId int, pageInfo *common.PageInfo) (orders []*SubscriptionOrder, total int64, err error) {
	tx := DB.Begin()
	if tx.Error != nil {
		return nil, 0, tx.Error
	}
	defer func() {
		if r := recover(); r != nil {
			tx.Rollback()
		}
	}()

	err = tx.Model(&SubscriptionOrder{}).Where("user_id = ?", userId).Count(&total).Error
	if err != nil {
		tx.Rollback()
		return nil, 0, err
	}

	err = tx.Where("user_id = ?", userId).Order("id desc").Limit(pageInfo.GetPageSize()).Offset(pageInfo.GetStartIdx()).Find(&orders).Error
	if err != nil {
		tx.Rollback()
		return nil, 0, err
	}

	if err = tx.Commit().Error; err != nil {
		return nil, 0, err
	}

	return orders, total, nil
}

// User subscription instance
type UserSubscription struct {
	Id     int `json:"id"`
	UserId int `json:"user_id" gorm:"index;index:idx_user_sub_active,priority:1"`
	PlanId int `json:"plan_id" gorm:"index"`

	AmountTotal int64 `json:"amount_total" gorm:"type:bigint;not null;default:0"`
	AmountUsed  int64 `json:"amount_used" gorm:"type:bigint;not null;default:0"`

	StartTime int64  `json:"start_time" gorm:"bigint"`
	EndTime   int64  `json:"end_time" gorm:"bigint;index;index:idx_user_sub_active,priority:3"`
	Status    string `json:"status" gorm:"type:varchar(32);index;index:idx_user_sub_active,priority:2"` // active/expired/cancelled

	Source string `json:"source" gorm:"type:varchar(32);default:'order'"` // order/admin/balance/creem_renewal

	// Creem's own subscription id (sub_XXXX). Empty on wallet, admin and legacy
	// rows: only a subscription Creem bills carries one, and it is what ties a
	// Creem lifecycle event to the row it is actually about.
	ProviderSubscriptionId string `json:"-" gorm:"type:varchar(64);default:'';index"`

	LastResetTime int64 `json:"last_reset_time" gorm:"type:bigint;default:0"`
	NextResetTime int64 `json:"next_reset_time" gorm:"type:bigint;default:0;index"`

	UpgradeGroup  string `json:"upgrade_group" gorm:"type:varchar(64);default:''"`
	PrevUserGroup string `json:"prev_user_group" gorm:"type:varchar(64);default:''"`

	// Downgrade target group on expiry (snapshot from plan; empty = revert to PrevUserGroup)
	DowngradeGroup string `json:"downgrade_group" gorm:"type:varchar(64);default:''"`

	// Whether wallet fallback is allowed after this subscription's quota is exhausted (snapshot from plan)
	AllowWalletOverflow bool `json:"allow_wallet_overflow"`

	CreatedAt int64 `json:"created_at" gorm:"bigint"`
	UpdatedAt int64 `json:"updated_at" gorm:"bigint"`
}

func (s *UserSubscription) BeforeCreate(tx *gorm.DB) error {
	now := common.GetTimestamp()
	s.CreatedAt = now
	s.UpdatedAt = now
	return nil
}

func (s *UserSubscription) BeforeUpdate(tx *gorm.DB) error {
	s.UpdatedAt = common.GetTimestamp()
	return nil
}

type SubscriptionSummary struct {
	Subscription *UserSubscription `json:"subscription"`
	PlanTitle    string            `json:"plan_title"`
}

type SubscriptionResetResult struct {
	PlanId           int    `json:"plan_id"`
	MatchedCount     int    `json:"matched_count"`
	ResetCount       int    `json:"reset_count"`
	UserCount        int    `json:"user_count"`
	AdvanceResetTime bool   `json:"advance_reset_time"`
	PlanTitle        string `json:"-"`
	AffectedUserIds  []int  `json:"-"`
}

func calcPlanEndTime(start time.Time, plan *SubscriptionPlan) (int64, error) {
	if plan == nil {
		return 0, errors.New("plan is nil")
	}
	if plan.DurationValue <= 0 && plan.DurationUnit != SubscriptionDurationCustom {
		return 0, errors.New("duration_value must be > 0")
	}
	switch plan.DurationUnit {
	case SubscriptionDurationYear:
		return start.AddDate(plan.DurationValue, 0, 0).Unix(), nil
	case SubscriptionDurationMonth:
		return start.AddDate(0, plan.DurationValue, 0).Unix(), nil
	case SubscriptionDurationDay:
		return start.Add(time.Duration(plan.DurationValue) * 24 * time.Hour).Unix(), nil
	case SubscriptionDurationHour:
		return start.Add(time.Duration(plan.DurationValue) * time.Hour).Unix(), nil
	case SubscriptionDurationCustom:
		if plan.CustomSeconds <= 0 {
			return 0, errors.New("custom_seconds must be > 0")
		}
		return start.Add(time.Duration(plan.CustomSeconds) * time.Second).Unix(), nil
	default:
		return 0, fmt.Errorf("invalid duration_unit: %s", plan.DurationUnit)
	}
}

func NormalizeResetPeriod(period string) string {
	switch strings.TrimSpace(period) {
	case SubscriptionResetDaily, SubscriptionResetWeekly, SubscriptionResetMonthly, SubscriptionResetCustom:
		return strings.TrimSpace(period)
	default:
		return SubscriptionResetNever
	}
}

func calcNextResetTime(base time.Time, plan *SubscriptionPlan, endUnix int64) int64 {
	if plan == nil {
		return 0
	}
	period := NormalizeResetPeriod(plan.QuotaResetPeriod)
	if period == SubscriptionResetNever {
		return 0
	}
	var next time.Time
	switch period {
	case SubscriptionResetDaily:
		next = base.AddDate(0, 0, 1)
	case SubscriptionResetWeekly:
		next = base.AddDate(0, 0, 7)
	case SubscriptionResetMonthly:
		next = base.AddDate(0, 1, 0)
	case SubscriptionResetCustom:
		if plan.QuotaResetCustomSeconds <= 0 {
			return 0
		}
		next = base.Add(time.Duration(plan.QuotaResetCustomSeconds) * time.Second)
	default:
		return 0
	}
	if endUnix > 0 && next.Unix() > endUnix {
		return 0
	}
	return next.Unix()
}

func GetSubscriptionPlanById(id int) (*SubscriptionPlan, error) {
	return getSubscriptionPlanByIdTx(nil, id)
}

func getSubscriptionPlanByIdTx(tx *gorm.DB, id int) (*SubscriptionPlan, error) {
	if id <= 0 {
		return nil, errors.New("invalid plan id")
	}
	key := subscriptionPlanCacheKey(id)
	if key != "" {
		if cached, found, err := getSubscriptionPlanCache().Get(key); err == nil && found {
			cached.NormalizeDefaults()
			return &cached, nil
		}
	}
	var plan SubscriptionPlan
	query := DB
	if tx != nil {
		query = tx
	}
	if err := query.Where("id = ?", id).First(&plan).Error; err != nil {
		return nil, err
	}
	plan.NormalizeDefaults()
	_ = getSubscriptionPlanCache().SetWithTTL(key, plan, subscriptionPlanCacheTTL())
	return &plan, nil
}

func CountUserSubscriptionsByPlan(userId int, planId int) (int64, error) {
	if userId <= 0 || planId <= 0 {
		return 0, errors.New("invalid userId or planId")
	}
	var count int64
	if err := DB.Model(&UserSubscription{}).
		Where("user_id = ? AND plan_id = ?", userId, planId).
		Count(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}

func getUserGroupByIdTx(tx *gorm.DB, userId int) (string, error) {
	if userId <= 0 {
		return "", errors.New("invalid userId")
	}
	if tx == nil {
		tx = DB
	}
	var group string
	if err := lockForUpdate(tx).Model(&User{}).Where("id = ?", userId).Select(commonGroupCol).Find(&group).Error; err != nil {
		return "", err
	}
	return group, nil
}

func downgradeUserGroupForSubscriptionTx(tx *gorm.DB, sub *UserSubscription, now int64) (string, error) {
	if tx == nil || sub == nil {
		return "", errors.New("invalid downgrade args")
	}
	downgradeGroup := strings.TrimSpace(sub.DowngradeGroup)
	upgradeGroup := strings.TrimSpace(sub.UpgradeGroup)
	// Nothing to do if neither an explicit downgrade target nor an upgrade snapshot exists.
	if downgradeGroup == "" && upgradeGroup == "" {
		return "", nil
	}
	currentGroup, err := getUserGroupByIdTx(tx, sub.UserId)
	if err != nil {
		return "", err
	}
	// If another active upgraded subscription exists, keep the current group.
	var activeSub UserSubscription
	activeQuery := tx.Where("user_id = ? AND status = ? AND end_time > ? AND id <> ? AND upgrade_group <> ''",
		sub.UserId, "active", now, sub.Id).
		Order("end_time desc, id desc").
		Limit(1).
		Find(&activeSub)
	if activeQuery.Error == nil && activeQuery.RowsAffected > 0 {
		return "", nil
	}
	// Determine the downgrade target: an explicit downgrade group takes precedence,
	// otherwise revert to the group held before purchase (legacy behavior).
	target := downgradeGroup
	if target == "" {
		// Legacy behavior: only revert when the subscription actually elevated the user.
		if currentGroup != upgradeGroup {
			return "", nil
		}
		target = strings.TrimSpace(sub.PrevUserGroup)
	}
	if target == "" || target == currentGroup {
		return "", nil
	}
	if err := tx.Model(&User{}).Where("id = ?", sub.UserId).
		Update("group", target).Error; err != nil {
		return "", err
	}
	return target, nil
}

func CreateUserSubscriptionFromPlanTx(tx *gorm.DB, userId int, plan *SubscriptionPlan, source string) (*UserSubscription, error) {
	if tx == nil {
		return nil, errors.New("tx is nil")
	}
	if plan == nil || plan.Id == 0 {
		return nil, errors.New("invalid plan")
	}
	if userId <= 0 {
		return nil, errors.New("invalid user id")
	}
	if plan.MaxPurchasePerUser > 0 {
		var count int64
		if err := tx.Model(&UserSubscription{}).
			Where("user_id = ? AND plan_id = ?", userId, plan.Id).
			Count(&count).Error; err != nil {
			return nil, err
		}
		if count >= int64(plan.MaxPurchasePerUser) {
			return nil, errors.New("purchase limit for this plan has been reached")
		}
	}
	nowUnix := GetDBTimestamp()
	now := time.Unix(nowUnix, 0)
	endUnix, err := calcPlanEndTime(now, plan)
	if err != nil {
		return nil, err
	}
	resetBase := now
	nextReset := calcNextResetTime(resetBase, plan, endUnix)
	lastReset := int64(0)
	if nextReset > 0 {
		lastReset = now.Unix()
	}
	upgradeGroup := strings.TrimSpace(plan.UpgradeGroup)
	prevGroup := ""
	if upgradeGroup != "" {
		currentGroup, err := getUserGroupByIdTx(tx, userId)
		if err != nil {
			return nil, err
		}
		if currentGroup != upgradeGroup {
			prevGroup = currentGroup
			if err := tx.Model(&User{}).Where("id = ?", userId).
				Update("group", upgradeGroup).Error; err != nil {
				return nil, err
			}
		}
	}
	allowWalletOverflow := true
	if plan.AllowWalletOverflow != nil {
		allowWalletOverflow = *plan.AllowWalletOverflow
	}
	sub := &UserSubscription{
		UserId:              userId,
		PlanId:              plan.Id,
		AmountTotal:         plan.TotalAmount,
		AmountUsed:          0,
		StartTime:           now.Unix(),
		EndTime:             endUnix,
		Status:              "active",
		Source:              source,
		LastResetTime:       lastReset,
		NextResetTime:       nextReset,
		UpgradeGroup:        upgradeGroup,
		PrevUserGroup:       prevGroup,
		DowngradeGroup:      strings.TrimSpace(plan.DowngradeGroup),
		AllowWalletOverflow: allowWalletOverflow,
		CreatedAt:           common.GetTimestamp(),
		UpdatedAt:           common.GetTimestamp(),
	}
	if err := tx.Create(sub).Error; err != nil {
		return nil, err
	}
	return sub, nil
}

func refreshSubscriptionUserGroupCache(userId int, operation string) {
	if err := RefreshUserGroupCache(userId); err != nil {
		common.SysError(common.LogText("failed to refresh user group cache after %s for user %d: %v", operation, userId, err))
	}
}

// Complete a subscription order (idempotent). Creates a UserSubscription snapshot from the plan.
// expectedPaymentProvider guards against cross-gateway callback attacks (empty skips the check).
// actualPaymentMethod updates the order's PaymentMethod to reflect the real payment type used (empty skips update).
func CompleteSubscriptionOrder(tradeNo string, providerPayload string, expectedPaymentProvider string, actualPaymentMethod string) error {
	if tradeNo == "" {
		return errors.New("tradeNo is empty")
	}
	refCol := "`trade_no`"
	if common.UsingMainDatabase(common.DatabaseTypePostgreSQL) {
		refCol = `"trade_no"`
	}
	var logUserId int
	var logPlanTitle string
	var logMoney float64
	var logPaymentMethod string
	var logOrderId int
	var logTopUpId int
	var upgradeGroup string
	err := DB.Transaction(func(tx *gorm.DB) error {
		var order SubscriptionOrder
		if err := lockForUpdate(tx).Where(refCol+" = ?", tradeNo).First(&order).Error; err != nil {
			return ErrSubscriptionOrderNotFound
		}
		if expectedPaymentProvider != "" && order.PaymentProvider != expectedPaymentProvider {
			return ErrPaymentMethodMismatch
		}
		if order.Status == common.TopUpStatusSuccess {
			return nil
		}
		if order.Status != common.TopUpStatusPending {
			return ErrSubscriptionOrderStatusInvalid
		}
		plan, err := GetSubscriptionPlanById(order.PlanId)
		if err != nil {
			return err
		}
		if !plan.Enabled {
			// still allow completion for already purchased orders
		}
		// 锁定用户行：并发完成同一用户的不同订单（包括多实例部署下）时，
		// 使 CreateUserSubscriptionFromPlanTx 的 MaxPurchasePerUser 检查按用户串行。
		var userRow User
		if err := lockForUpdate(tx).Select("id").Where("id = ?", order.UserId).First(&userRow).Error; err != nil {
			return err
		}
		subscription, err := CreateUserSubscriptionFromPlanTx(tx, order.UserId, plan, "order")
		if err != nil {
			return err
		}
		if subscription.PrevUserGroup != "" {
			upgradeGroup = strings.TrimSpace(subscription.UpgradeGroup)
		}
		ledgerTopUpId, err := upsertSubscriptionTopUpTx(tx, &order)
		if err != nil {
			return err
		}
		logTopUpId = ledgerTopUpId
		order.Status = common.TopUpStatusSuccess
		order.CompleteTime = common.GetTimestamp()
		if providerPayload != "" {
			order.ProviderPayload = providerPayload
		}
		if actualPaymentMethod != "" && order.PaymentMethod != actualPaymentMethod {
			order.PaymentMethod = actualPaymentMethod
		}
		if err := tx.Save(&order).Error; err != nil {
			return err
		}
		logUserId = order.UserId
		logPlanTitle = plan.Title
		logMoney = order.Money
		logPaymentMethod = order.PaymentMethod
		logOrderId = order.Id
		return nil
	})
	if err != nil {
		return err
	}
	if upgradeGroup != "" && logUserId > 0 {
		refreshSubscriptionUserGroupCache(logUserId, common.LogText("subscription payment completion"))
	}
	if logUserId > 0 {
		clearFreeBlockOnGrant(logUserId)
		RecordLog(logUserId, LogTypeTopup, common.NewMessage("Subscription purchased, plan: {{plan}}, payment amount: {{amount}}, payment method: {{method}}", map[string]any{
			"plan":   logPlanTitle,
			"amount": fmt.Sprintf("%.2f", logMoney),
			"method": logPaymentMethod,
		}))
		common.CaptureSubscriptionSuccess(logUserId, logMoney, logPlanTitle, logPaymentMethod, logOrderId)

		// Keyed on the top_ups row this order was mirrored into, NOT the order
		// id: the commission uniqueness key is (invitee_id, top_up_id,
		// payment_method), and the two tables share an id range.
		if err := CreditReferralCommission(logUserId, logMoney, logPaymentMethod, logTopUpId); err != nil {
			common.SysLog(fmt.Sprintf("subscription referral commission failed for user %d: %v", logUserId, err))
		}
	}
	return nil
}

// SetStripeCustomerForSubscriptionOrder stores the customer on the buyer, the
// billing portal and the dispute matching both look it up there.
func SetStripeCustomerForSubscriptionOrder(tradeNo string, customerId string) error {
	if tradeNo == "" || customerId == "" {
		return nil
	}
	var order SubscriptionOrder
	if err := DB.Select("user_id").Where("trade_no = ?", tradeNo).First(&order).Error; err != nil {
		return err
	}
	return DB.Model(&User{}).Where("id = ?", order.UserId).Update("stripe_customer", customerId).Error
}

// upsertSubscriptionTopUpTx mirrors the paid order into the top_ups ledger and
// returns that row's id. The id is what the referral commission must be keyed
// on: its uniqueness key is (invitee_id, top_up_id, payment_method), so keying
// a subscription payout on the SubscriptionOrder id borrows an unrelated
// table's id space and can silently collide with a genuine top-up of the same
// number, suppressing a real payout.
func upsertSubscriptionTopUpTx(tx *gorm.DB, order *SubscriptionOrder) (int, error) {
	if tx == nil || order == nil {
		return 0, errors.New("invalid subscription order")
	}
	now := common.GetTimestamp()
	var topup TopUp
	if err := tx.Where("trade_no = ?", order.TradeNo).First(&topup).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			topup = TopUp{
				UserId:          order.UserId,
				Amount:          0,
				Money:           order.Money,
				TradeNo:         order.TradeNo,
				PaymentMethod:   order.PaymentMethod,
				PaymentProvider: order.PaymentProvider,
				CreateTime:      order.CreateTime,
				CompleteTime:    now,
				Status:          common.TopUpStatusSuccess,
			}
			if err := tx.Create(&topup).Error; err != nil {
				return 0, err
			}
			return topup.Id, nil
		}
		return 0, err
	}
	topup.Money = order.Money
	if topup.PaymentMethod == "" {
		topup.PaymentMethod = order.PaymentMethod
	} else if topup.PaymentMethod != order.PaymentMethod {
		return 0, ErrPaymentMethodMismatch
	}
	if topup.CreateTime == 0 {
		topup.CreateTime = order.CreateTime
	}
	topup.CompleteTime = now
	topup.Status = common.TopUpStatusSuccess
	if err := tx.Save(&topup).Error; err != nil {
		return 0, err
	}
	return topup.Id, nil
}

func ExpireSubscriptionOrder(tradeNo string, expectedPaymentProvider string) error {
	if tradeNo == "" {
		return errors.New("tradeNo is empty")
	}
	refCol := "`trade_no`"
	if common.UsingMainDatabase(common.DatabaseTypePostgreSQL) {
		refCol = `"trade_no"`
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		var order SubscriptionOrder
		if err := lockForUpdate(tx).Where(refCol+" = ?", tradeNo).First(&order).Error; err != nil {
			return ErrSubscriptionOrderNotFound
		}
		if expectedPaymentProvider != "" && order.PaymentProvider != expectedPaymentProvider {
			return ErrPaymentMethodMismatch
		}
		if order.Status != common.TopUpStatusPending {
			return nil
		}
		order.Status = common.TopUpStatusExpired
		order.CompleteTime = common.GetTimestamp()
		return tx.Save(&order).Error
	})
}

// Admin bind (no payment). Creates a UserSubscription from a plan.
func AdminBindSubscription(userId int, planId int, sourceNote string) (*common.Message, error) {
	if userId <= 0 || planId <= 0 {
		return nil, errors.New("invalid userId or planId")
	}
	plan, err := GetSubscriptionPlanById(planId)
	if err != nil {
		return nil, err
	}
	groupChanged := false
	err = DB.Transaction(func(tx *gorm.DB) error {
		// 与 CompleteSubscriptionOrder 一致：先锁用户行，再做购买次数检查。
		var userRow User
		if err := lockForUpdate(tx).Select("id").Where("id = ?", userId).First(&userRow).Error; err != nil {
			return err
		}
		subscription, err := CreateUserSubscriptionFromPlanTx(tx, userId, plan, "admin")
		if err == nil {
			groupChanged = subscription.PrevUserGroup != ""
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if groupChanged {
		refreshSubscriptionUserGroupCache(userId, common.LogText("admin subscription creation"))
		return common.NewMessage("User group will be upgraded to {{group}}", map[string]any{"group": plan.UpgradeGroup}), nil
	}
	return nil, nil
}

func calcSubscriptionBalanceQuota(priceAmount float64) (int, error) {
	if priceAmount <= 0 {
		return 0, nil
	}
	if common.QuotaPerUnit <= 0 {
		return 0, errors.New("quota unit configuration error")
	}
	quota := decimal.NewFromFloat(priceAmount).
		Mul(decimal.NewFromFloat(common.QuotaPerUnit)).
		Ceil()
	return common.WalletQuotaFromDecimalStrict(quota)
}

// PurchaseSubscriptionWithBalance creates a subscription by deducting the user's wallet quota.
func PurchaseSubscriptionWithBalance(userId int, planId int) error {
	if userId <= 0 || planId <= 0 {
		return errors.New("invalid userId or planId")
	}

	var logPlanTitle string
	var logMoney float64
	var chargedQuota int
	var upgradeGroup string
	err := DB.Transaction(func(tx *gorm.DB) error {
		plan, err := getSubscriptionPlanByIdTx(tx, planId)
		if err != nil {
			return err
		}
		if !plan.Enabled {
			return errors.New("plan is not enabled")
		}
		if plan.PriceAmount < 0 {
			return errors.New("plan price cannot be negative")
		}
		if plan.AllowBalancePay != nil && !*plan.AllowBalancePay {
			return errors.New("this plan cannot be redeemed with wallet balance")
		}

		requiredQuota, err := calcSubscriptionBalanceQuota(plan.PriceAmount)
		if err != nil {
			return err
		}

		var user User
		if err := lockForUpdate(tx).Where("id = ?", userId).First(&user).Error; err != nil {
			return err
		}
		if requiredQuota > 0 && user.Quota < requiredQuota {
			return errors.New("insufficient balance")
		}
		if requiredQuota > 0 {
			if err := tx.Model(&User{}).Where("id = ?", userId).
				Update("quota", gorm.Expr("quota - ?", requiredQuota)).Error; err != nil {
				return err
			}
		}

		subscription, err := CreateUserSubscriptionFromPlanTx(tx, userId, plan, PaymentMethodBalance)
		if err != nil {
			return err
		}

		now := common.GetTimestamp()
		tradeNo := fmt.Sprintf("SUBBALUSR%dNO%s%d", userId, common.GetRandomString(6), time.Now().UnixNano())
		order := &SubscriptionOrder{
			UserId:          userId,
			PlanId:          plan.Id,
			Money:           plan.PriceAmount,
			TradeNo:         tradeNo,
			PaymentMethod:   PaymentMethodBalance,
			PaymentProvider: PaymentProviderBalance,
			Status:          common.TopUpStatusSuccess,
			CreateTime:      now,
			CompleteTime:    now,
			ProviderPayload: fmt.Sprintf("charged_quota=%d", requiredQuota),
		}
		if err := tx.Create(order).Error; err != nil {
			return err
		}

		logPlanTitle = plan.Title
		logMoney = plan.PriceAmount
		chargedQuota = requiredQuota
		if subscription.PrevUserGroup != "" {
			upgradeGroup = strings.TrimSpace(subscription.UpgradeGroup)
		}
		return nil
	})
	if err != nil {
		return err
	}

	if chargedQuota > 0 {
		if err := cacheDecrUserQuota(userId, int64(chargedQuota)); err != nil {
			common.SysLog(common.LogText("failed to decrease user quota cache after subscription balance purchase: %s", err.Error()))
		}
	}
	if upgradeGroup != "" {
		refreshSubscriptionUserGroupCache(userId, common.LogText("subscription balance purchase"))
	}
	RecordLog(userId, LogTypeTopup, common.NewMessage("Subscription purchased with balance, plan: {{plan}}, payment amount: {{amount}}, quota deducted: {{quota}}", map[string]any{
		"plan":   logPlanTitle,
		"amount": fmt.Sprintf("%.2f", logMoney),
		"quota":  chargedQuota,
	}))
	return nil
}

// GetAllActiveUserSubscriptions returns all active subscriptions for a user.
func GetAllActiveUserSubscriptions(userId int) ([]SubscriptionSummary, error) {
	if userId <= 0 {
		return nil, errors.New("invalid userId")
	}
	now := common.GetTimestamp()
	var subs []UserSubscription
	err := DB.Where("user_id = ? AND status = ? AND end_time > ?", userId, "active", now).
		Order("end_time desc, id desc").
		Find(&subs).Error
	if err != nil {
		return nil, err
	}
	return buildSubscriptionSummaries(subs), nil
}

// HasActiveUserSubscription returns whether the user has any active subscription.
// This is a lightweight existence check to avoid heavy pre-consume transactions.
func HasActiveUserSubscription(userId int) (bool, error) {
	if userId <= 0 {
		return false, errors.New("invalid userId")
	}
	now := common.GetTimestamp()
	var count int64
	if err := DB.Model(&UserSubscription{}).
		Where("user_id = ? AND status = ? AND end_time > ?", userId, "active", now).
		Count(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

// HasActiveUserSubscriptionForPlan gates a checkout: a plan is held at most once
// at a time, different plans stack. Two of the same plan made Creem's first
// charge for the second look like a renewal of the first.
func HasActiveUserSubscriptionForPlan(userId int, planId int) (bool, error) {
	if userId <= 0 || planId <= 0 {
		return false, errors.New("invalid userId or planId")
	}
	var count int64
	if err := DB.Model(&UserSubscription{}).
		Where("user_id = ? AND plan_id = ? AND status = ? AND end_time > ?", userId, planId, "active", common.GetTimestamp()).
		Count(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

// UserActiveSubscriptionsAllowWalletOverflow returns whether wallet balance may be used
// after the user's subscription quota is exhausted. A single active subscription that
// disallows wallet overflow (allow_wallet_overflow = false) blocks the fallback.
func UserActiveSubscriptionsAllowWalletOverflow(userId int) (bool, error) {
	if userId <= 0 {
		return false, errors.New("invalid userId")
	}
	now := common.GetTimestamp()
	var strictCount int64
	if err := DB.Model(&UserSubscription{}).
		Where("user_id = ? AND status = ? AND end_time > ? AND allow_wallet_overflow = ?",
			userId, "active", now, false).
		Count(&strictCount).Error; err != nil {
		return false, err
	}
	return strictCount == 0, nil
}

// GetAllUserSubscriptions returns all subscriptions (active and expired) for a user.
func GetAllUserSubscriptions(userId int) ([]SubscriptionSummary, error) {
	if userId <= 0 {
		return nil, errors.New("invalid userId")
	}
	var subs []UserSubscription
	err := DB.Where("user_id = ?", userId).
		Order("end_time desc, id desc").
		Find(&subs).Error
	if err != nil {
		return nil, err
	}
	return buildSubscriptionSummaries(subs), nil
}

func buildSubscriptionSummaries(subs []UserSubscription) []SubscriptionSummary {
	if len(subs) == 0 {
		return []SubscriptionSummary{}
	}
	result := make([]SubscriptionSummary, 0, len(subs))
	for _, sub := range subs {
		subCopy := sub
		title := ""
		if plan, err := GetSubscriptionPlanById(sub.PlanId); err == nil && plan != nil {
			title = plan.Title
		}
		result = append(result, SubscriptionSummary{
			Subscription: &subCopy,
			PlanTitle:    title,
		})
	}
	return result
}

// AdminInvalidateUserSubscription marks a user subscription as cancelled and ends it immediately.
func AdminInvalidateUserSubscription(userSubscriptionId int) (*common.Message, error) {
	if userSubscriptionId <= 0 {
		return nil, errors.New("invalid userSubscriptionId")
	}
	now := common.GetTimestamp()
	cacheGroup := ""
	downgradeGroup := ""
	var userId int
	err := DB.Transaction(func(tx *gorm.DB) error {
		var sub UserSubscription
		if err := lockForUpdate(tx).
			Where("id = ?", userSubscriptionId).First(&sub).Error; err != nil {
			return err
		}
		userId = sub.UserId
		if err := tx.Model(&sub).Updates(map[string]any{
			"status":     "cancelled",
			"end_time":   now,
			"updated_at": now,
		}).Error; err != nil {
			return err
		}
		target, err := downgradeUserGroupForSubscriptionTx(tx, &sub, now)
		if err != nil {
			return err
		}
		if target != "" {
			cacheGroup = target
			downgradeGroup = target
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if cacheGroup != "" && userId > 0 {
		refreshSubscriptionUserGroupCache(userId, common.LogText("admin subscription update"))
	}
	if downgradeGroup != "" {
		return common.NewMessage("User group will be reverted to {{group}}", map[string]any{"group": downgradeGroup}), nil
	}
	return nil, nil
}

// AdminDeleteUserSubscription hard-deletes a user subscription.
func AdminDeleteUserSubscription(userSubscriptionId int) (*common.Message, error) {
	if userSubscriptionId <= 0 {
		return nil, errors.New("invalid userSubscriptionId")
	}
	now := common.GetTimestamp()
	cacheGroup := ""
	downgradeGroup := ""
	var userId int
	err := DB.Transaction(func(tx *gorm.DB) error {
		var sub UserSubscription
		if err := lockForUpdate(tx).
			Where("id = ?", userSubscriptionId).First(&sub).Error; err != nil {
			return err
		}
		userId = sub.UserId
		target, err := downgradeUserGroupForSubscriptionTx(tx, &sub, now)
		if err != nil {
			return err
		}
		if target != "" {
			cacheGroup = target
			downgradeGroup = target
		}
		if err := tx.Where("id = ?", userSubscriptionId).Delete(&UserSubscription{}).Error; err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if cacheGroup != "" && userId > 0 {
		refreshSubscriptionUserGroupCache(userId, common.LogText("admin subscription deletion"))
	}
	if downgradeGroup != "" {
		return common.NewMessage("User group will be reverted to {{group}}", map[string]any{"group": downgradeGroup}), nil
	}
	return nil, nil
}

func resetUserSubscriptionTx(tx *gorm.DB, sub *UserSubscription, plan *SubscriptionPlan, now int64, advanceResetTime bool) error {
	if tx == nil || sub == nil || plan == nil {
		return errors.New("invalid reset args")
	}
	sub.AmountUsed = 0
	if advanceResetTime {
		nextReset := calcNextResetTime(time.Unix(now, 0), plan, sub.EndTime)
		sub.NextResetTime = nextReset
		if nextReset > 0 {
			sub.LastResetTime = now
		} else {
			sub.LastResetTime = 0
		}
	}
	if err := tx.Save(sub).Error; err != nil {
		return err
	}
	// Re-arm the low-balance warning: the reset refilled this subscription, so
	// the next drain may warn once more. Key mirrors subscriptionWarnLatchKey in
	// service/quota.go (literal here to avoid a model->service import cycle).
	if common.RedisEnabled {
		_ = common.RedisDel(fmt.Sprintf("subscription_quota_warned:%d", sub.Id))
	}
	clearFreeBlockOnGrant(sub.UserId)
	return nil
}

// CreemRenewalInput carries the fields a Creem subscription.paid webhook needs to
// extend a recurring subscription. ReferenceId is the original checkout order's
// trade_no (from event metadata); CreemCustomerId / CreemProductId are fallbacks
// when the metadata is absent on a renewal charge.
type CreemRenewalInput struct {
	ReferenceId            string
	CreemCustomerId        string
	CreemProductId         string
	ProviderSubscriptionId string
	LastTransactionId      string
	CreemOrderId           string
	ProviderPayload        string
	Money                  float64
	// Empty means creem. Other recurring providers reuse the same renewal path
	// and only differ in how the ledger row is labelled.
	Provider string
}

func (in CreemRenewalInput) provider() string {
	if in.Provider == "" {
		return PaymentProviderCreem
	}
	return in.Provider
}

// How long after a checkout order completes its own first subscription.paid can
// still arrive. A real renewal comes a billing period later.
const creemFirstChargeWindowSeconds = 3600

// creemRenewalDedupKey guards against Creem's webhook retries (30s/1m/5m/1h)
// double-extending a subscription: each renewal charge has a unique
// last_transaction_id, so we process a given transaction at most once.
func creemRenewalDedupKey(transactionId string) string {
	return fmt.Sprintf("creem_renewal_done:%s", transactionId)
}

// RenewUserSubscriptionByCreem extends (or restarts) a user's recurring
// subscription when Creem reports a successful renewal charge. It resolves the
// plan + user from the original order (by ReferenceId) or from creem_customer /
// creem_product_id fallbacks, then rolls the subscription forward one billing
// period and refills its quota. Idempotent on LastTransactionId.
//
// Returns (userId, subscriptionId, nil) on success. ErrSubscriptionOrderNotFound
// signals "could not map this renewal to a user" so the caller can log + 200
// (Creem retries otherwise) without treating it as a server error.
func RenewUserSubscriptionByCreem(in CreemRenewalInput) (int, int, error) {
	dedupKeyHeld := ""
	if in.LastTransactionId != "" && common.RedisEnabled {
		key := creemRenewalDedupKey(in.LastTransactionId)
		ok, err := common.RedisSetNX(key, "1", 30*24*time.Hour)
		if err == nil && !ok {
			// Already processed this renewal charge (webhook retry).
			return 0, 0, nil
		}
		if err == nil {
			dedupKeyHeld = key
		}
	}

	// The dedup key is claimed BEFORE the work, so it has to be released when
	// the work does not happen. Holding it for its full 30 day TTL after a
	// failure makes every later retry report "already processed", so a renewal
	// that failed once is suppressed forever and the customer's paid period is
	// never extended.
	renewed := false
	defer func() {
		if dedupKeyHeld != "" && !renewed {
			_ = common.RedisDel(dedupKeyHeld)
		}
	}()

	var resolvedUserId, resolvedSubId, resolvedOrderId int
	err := DB.Transaction(func(tx *gorm.DB) error {
		// 1) Resolve the plan + user. Prefer the original order (authoritative
		//    plan + user), fall back to creem_customer / creem_product_id.
		var planId, userId int
		var order SubscriptionOrder
		if in.ReferenceId != "" {
			refCol := "`trade_no`"
			if common.UsingMainDatabase(common.DatabaseTypePostgreSQL) {
				refCol = `"trade_no"`
			}
			if err := tx.Where(refCol+" = ?", in.ReferenceId).First(&order).Error; err == nil {
				planId = order.PlanId
				userId = order.UserId
			}
		}
		if userId == 0 && in.CreemCustomerId != "" {
			var user User
			if err := tx.Where("creem_customer = ?", in.CreemCustomerId).First(&user).Error; err == nil {
				userId = user.Id
			}
		}
		if planId == 0 && in.CreemProductId != "" {
			var plan SubscriptionPlan
			if err := tx.Where("creem_product_id = ?", in.CreemProductId).First(&plan).Error; err == nil {
				planId = plan.Id
			}
		}
		if userId == 0 || planId == 0 {
			return ErrSubscriptionOrderNotFound
		}

		plan, err := getSubscriptionPlanByIdTx(tx, planId)
		if err != nil {
			return err
		}

		// 2) Find the user's subscription for this plan (newest), or create one
		//    if none exists (edge case: sub row was pruned but user re-subscribed).
		var sub UserSubscription
		findErr := gorm.ErrRecordNotFound
		if in.ProviderSubscriptionId != "" {
			findErr = lockForUpdate(tx).
				Where("provider_subscription_id = ?", in.ProviderSubscriptionId).
				Order("id DESC").First(&sub).Error
		}
		if findErr != nil && order.Id != 0 {
			// Creem sends subscription.paid for the FIRST charge of a purchase too.
			// The checkout order owns that grant, so an unknown Creem subscription
			// whose order is still open or only just completed is not a renewal.
			// Read as one, a second purchase of a plan rolled the customer's
			// EARLIER subscription forward a month and froze its weekly reset
			// until that later month began.
			if order.Status == common.TopUpStatusPending {
				return nil
			}
			if GetDBTimestamp()-order.CompleteTime < creemFirstChargeWindowSeconds {
				if in.ProviderSubscriptionId == "" {
					return nil
				}
				var granted UserSubscription
				if err := lockForUpdate(tx).
					Where("user_id = ? AND plan_id = ? AND coalesce(provider_subscription_id, '') = ? AND created_at >= ?",
						userId, planId, "", order.CompleteTime-60).
					Order("id DESC").First(&granted).Error; err != nil {
					return nil
				}
				return tx.Model(&UserSubscription{}).Where("id = ?", granted.Id).
					Update("provider_subscription_id", in.ProviderSubscriptionId).Error
			}
		}
		if findErr != nil {
			// No id yet (first renewal after the column shipped, or a legacy row).
			// A row already claimed by a different Creem subscription is never
			// rolled forward here.
			untagged := lockForUpdate(tx).
				Where("user_id = ? AND plan_id = ? AND coalesce(provider_subscription_id, '') = ?", userId, planId, "")
			if order.Id != 0 {
				// Only the row this renewal's own order created: the newest untagged row can be a later
				// purchase of the same plan, and rolling that forward stacked a month on it and froze its reset.
				findErr = untagged.Where("created_at BETWEEN ? AND ?", order.CompleteTime-60, order.CompleteTime+60).
					Order("id DESC").First(&sub).Error
			} else {
				findErr = untagged.Order("id DESC").First(&sub).Error
			}
		}
		if findErr != nil {
			// Creem sends subscription.paid for the INITIAL charge as well, and it
			// races checkout.completed (different webhooks, different lock keys). A
			// still-pending order for this user+plan means the purchase path owns the
			// grant, so creating here would hand out a second subscription for one
			// payment. Leave it to CompleteSubscriptionOrder; this transaction is a
			// no-op renewal.
			pending, pendErr := hasPendingSubscriptionOrderTx(tx, userId, planId)
			if pendErr != nil {
				return pendErr
			}
			if pending {
				return nil
			}
			created, cErr := CreateUserSubscriptionFromPlanTx(tx, userId, plan, in.provider()+"_renewal")
			if cErr != nil {
				return cErr
			}
			if in.ProviderSubscriptionId != "" {
				if err := tx.Model(&UserSubscription{}).Where("id = ?", created.Id).
					Update("provider_subscription_id", in.ProviderSubscriptionId).Error; err != nil {
					return err
				}
			}
			renewalOrderId, err := recordCreemRenewalOrderTx(tx, userId, planId, in)
			if err != nil {
				return err
			}
			resolvedOrderId = renewalOrderId
			resolvedUserId, resolvedSubId = userId, created.Id
			return nil
		}

		// 3) Roll forward one billing period. Stack onto the current end when the
		//    sub is still active (renewed early), else restart from now so a
		//    lapsed-then-renewed sub gets a full fresh period.
		nowUnix := GetDBTimestamp()
		now := time.Unix(nowUnix, 0)
		periodStart := now
		if sub.EndTime > nowUnix {
			periodStart = time.Unix(sub.EndTime, 0)
		}
		endUnix, err := calcPlanEndTime(periodStart, plan)
		if err != nil {
			return err
		}
		nextReset := calcNextResetTime(periodStart, plan, endUnix)
		lastReset := int64(0)
		if nextReset > 0 {
			lastReset = periodStart.Unix()
		}

		sub.Status = "active"
		sub.AmountTotal = plan.TotalAmount
		sub.AmountUsed = 0
		sub.EndTime = endUnix
		if in.ProviderSubscriptionId != "" {
			// Creem fires subscription.paid on the first charge too, so this
			// backfills rows created before the column existed.
			sub.ProviderSubscriptionId = in.ProviderSubscriptionId
		}
		sub.NextResetTime = nextReset
		sub.LastResetTime = lastReset
		sub.UpdatedAt = common.GetTimestamp()
		if err := tx.Save(&sub).Error; err != nil {
			return err
		}
		renewalOrderId, err := recordCreemRenewalOrderTx(tx, userId, planId, in)
		if err != nil {
			return err
		}
		resolvedOrderId = renewalOrderId
		resolvedUserId, resolvedSubId = userId, sub.Id
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	// Only a renewal that actually rolled a subscription forward may keep the
	// dedup key; an unmappable charge returns (0, 0, nil) and must stay
	// retryable once the missing order or customer link shows up.
	renewed = resolvedSubId > 0

	// Re-arm the low-balance warning for the refilled subscription.
	if resolvedSubId > 0 && common.RedisEnabled {
		_ = common.RedisDel(fmt.Sprintf("subscription_quota_warned:%d", resolvedSubId))
	}
	if resolvedUserId > 0 {
		clearFreeBlockOnGrant(resolvedUserId)
		refreshSubscriptionUserGroupCache(resolvedUserId, in.provider()+" subscription renewal")
	}
	// Only the first charge went through CompleteSubscriptionOrder, so inviters were
	// paid once per subscriber and never on a renewal. Keyed on the renewal order
	// under its own method: order and top_up ids share a range.
	if resolvedUserId > 0 && resolvedOrderId > 0 {
		if err := CreditReferralCommission(resolvedUserId, in.Money, in.provider()+"_renewal", resolvedOrderId); err != nil {
			common.SysLog(fmt.Sprintf("subscription renewal referral commission failed for user %d: %v", resolvedUserId, err))
		}
	}
	return resolvedUserId, resolvedSubId, nil
}

// hasPendingSubscriptionOrderTx reports whether the user has an unfinished
// checkout order for this plan, i.e. a purchase whose subscription is about to
// be granted by CompleteSubscriptionOrder.
func hasPendingSubscriptionOrderTx(tx *gorm.DB, userId, planId int) (bool, error) {
	var count int64
	if err := tx.Model(&SubscriptionOrder{}).
		Where("user_id = ? AND plan_id = ? AND status = ?", userId, planId, common.TopUpStatusPending).
		Count(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

// recordCreemRenewalOrderTx writes a success SubscriptionOrder for a renewal
// charge so the payment shows in the billing ledger (the initial signup already
// has its checkout order; auto-renewals otherwise leave no order row). TradeNo
// is the Creem transaction id, so a webhook retry that slips past the Redis
// dedup still cannot double-insert (unique constraint). Best-effort on the
// order id: renewals are identified by transaction, not our reference.
func recordCreemRenewalOrderTx(tx *gorm.DB, userId, planId int, in CreemRenewalInput) (int, error) {
	if in.LastTransactionId == "" {
		// No stable idempotency key for the ledger row; skip rather than risk a
		// duplicate. The subscription itself is already extended.
		return 0, nil
	}
	provider := in.provider()
	tradeNo := provider + "_renewal:" + in.LastTransactionId
	now := common.GetTimestamp()
	order := SubscriptionOrder{
		UserId:          userId,
		PlanId:          planId,
		Money:           in.Money,
		TradeNo:         tradeNo,
		PaymentMethod:   provider,
		PaymentProvider: provider,
		Status:          common.TopUpStatusSuccess,
		CreateTime:      now,
		CompleteTime:    now,
		ProviderPayload: in.ProviderPayload,
	}
	// Ignore duplicate-key: a retry that reaches here is a no-op ledger write.
	var stored SubscriptionOrder
	if err := tx.Where("trade_no = ?", tradeNo).
		Attrs(order).FirstOrCreate(&stored).Error; err != nil {
		return 0, err
	}
	return stored.Id, nil
}

func buildSubscriptionResetResult(plan *SubscriptionPlan, subs []UserSubscription, advanceResetTime bool) *SubscriptionResetResult {
	userIds := make([]int, 0, len(subs))
	seenUsers := make(map[int]struct{}, len(subs))
	for _, sub := range subs {
		if _, ok := seenUsers[sub.UserId]; ok {
			continue
		}
		seenUsers[sub.UserId] = struct{}{}
		userIds = append(userIds, sub.UserId)
	}
	return &SubscriptionResetResult{
		PlanId:           plan.Id,
		MatchedCount:     len(subs),
		ResetCount:       len(subs),
		UserCount:        len(userIds),
		AdvanceResetTime: advanceResetTime,
		PlanTitle:        plan.Title,
		AffectedUserIds:  userIds,
	}
}

func adminResetUserSubscriptionsByPlanTx(tx *gorm.DB, userId int, plan *SubscriptionPlan, now int64, advanceResetTime bool) (*SubscriptionResetResult, error) {
	if tx == nil || plan == nil {
		return nil, errors.New("invalid reset args")
	}
	var subs []UserSubscription
	if err := lockForUpdate(tx).
		Where("user_id = ? AND plan_id = ? AND status = ? AND end_time > ?", userId, plan.Id, "active", now).
		Order("end_time asc, id asc").
		Find(&subs).Error; err != nil {
		return nil, err
	}
	if len(subs) == 0 {
		return nil, errors.New("the user has no active subscription for this plan")
	}
	for i := range subs {
		if err := resetUserSubscriptionTx(tx, &subs[i], plan, now, advanceResetTime); err != nil {
			return nil, err
		}
	}
	return buildSubscriptionResetResult(plan, subs, advanceResetTime), nil
}

func adminResetPlanSubscriptionsTx(tx *gorm.DB, plan *SubscriptionPlan, now int64, advanceResetTime bool) (*SubscriptionResetResult, error) {
	if tx == nil || plan == nil {
		return nil, errors.New("invalid reset args")
	}
	var subs []UserSubscription
	if err := lockForUpdate(tx).
		Where("plan_id = ? AND status = ? AND end_time > ?", plan.Id, "active", now).
		Order("user_id asc, end_time asc, id asc").
		Find(&subs).Error; err != nil {
		return nil, err
	}
	for i := range subs {
		if err := resetUserSubscriptionTx(tx, &subs[i], plan, now, advanceResetTime); err != nil {
			return nil, err
		}
	}
	return buildSubscriptionResetResult(plan, subs, advanceResetTime), nil
}

func AdminResetUserSubscriptionsByPlan(userId int, planId int, advanceResetTime bool) (*SubscriptionResetResult, error) {
	if userId <= 0 || planId <= 0 {
		return nil, errors.New("invalid userId or planId")
	}
	var result *SubscriptionResetResult
	now := GetDBTimestamp()
	err := DB.Transaction(func(tx *gorm.DB) error {
		plan, err := getSubscriptionPlanByIdTx(tx, planId)
		if err != nil {
			return err
		}
		result, err = adminResetUserSubscriptionsByPlanTx(tx, userId, plan, now, advanceResetTime)
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func AdminResetPlanSubscriptions(planId int, advanceResetTime bool) (*SubscriptionResetResult, error) {
	if planId <= 0 {
		return nil, errors.New("invalid planId")
	}
	var result *SubscriptionResetResult
	now := GetDBTimestamp()
	err := DB.Transaction(func(tx *gorm.DB) error {
		plan, err := getSubscriptionPlanByIdTx(tx, planId)
		if err != nil {
			return err
		}
		result, err = adminResetPlanSubscriptionsTx(tx, plan, now, advanceResetTime)
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

type SubscriptionPreConsumeResult struct {
	UserSubscriptionId int
	PreConsumed        int64
	AmountTotal        int64
	AmountUsedBefore   int64
	AmountUsedAfter    int64
}

// ActiveSubscriberPerkTier is a user holding an active subscription, paired with
// the best discount among the plans they hold.
type ActiveSubscriberPerkTier struct {
	UserId int `gorm:"column:user_id"`
	Pct    int `gorm:"column:pct"`
}

// ActiveSubscribersForPerk lists users with an active subscription and the
// highest free-model discount their plans grant, so holding two plans gives the
// better of the two.
//
// Bounded by `startedSince` seconds so the routine tick only looks at recent
// activations. Pass 0 to sweep every active subscriber, which is what a one-off
// backfill wants.
func ActiveSubscribersForPerk(limit int, startedSince int64) []ActiveSubscriberPerkTier {
	if limit <= 0 {
		limit = 200
	}
	now := GetDBTimestamp()
	q := DB.Model(&UserSubscription{}).
		Select("user_subscriptions.user_id AS user_id, MAX(subscription_plans.free_rate_limit_window_pct) AS pct").
		Joins("JOIN subscription_plans ON subscription_plans.id = user_subscriptions.plan_id").
		// Deleted accounts keep their subscription rows, and the grant then fails
		// silently because the user cannot be loaded. Excluded here so the sweep
		// count means what it says.
		Joins("JOIN users ON users.id = user_subscriptions.user_id AND users.deleted_at IS NULL").
		Where("user_subscriptions.status = ? AND (user_subscriptions.end_time = 0 OR user_subscriptions.end_time > ?)", "active", now).
		Where("subscription_plans.free_rate_limit_window_pct > 0")
	if startedSince > 0 {
		q = q.Where("user_subscriptions.start_time >= ?", now-startedSince)
	}
	var rows []ActiveSubscriberPerkTier
	if err := q.Group("user_subscriptions.user_id").Limit(limit).Scan(&rows).Error; err != nil {
		return nil
	}
	return rows
}

// UsersWithLapsedSubscriptionPerk lists users holding a free-model rate limit
// discount whose subscription ended inside the last `since` seconds and who
// have no active one left. Both endings count: a refund writes "cancelled" and
// only a run to term writes "expired", so matching expiry alone left every
// refunded subscriber holding the discount their money bought. The discount lives on the user, not the subscription
// row, so expiring the row does not revoke it.
//
// Scoped to RECENT expiries on purpose. Selecting every user who holds a
// discount without a subscription would match every server-tag wearer forever
// (147 of them today), and each one costs a lookup against the bot to conclude
// nothing changed.
//
// Matched on the raw setting JSON so it works on SQLite, MySQL and PostgreSQL
// alike: the field is only present when non-zero (omitempty).
func UsersWithLapsedSubscriptionPerk(limit int, since int64) []int {
	if limit <= 0 {
		limit = 200
	}
	now := GetDBTimestamp()
	var ids []int
	err := DB.Model(&User{}).
		Where("setting LIKE ?", "%free_rate_limit_window_pct%").
		Where("EXISTS (?)",
			DB.Model(&UserSubscription{}).
				Select("1").
				Where("user_subscriptions.user_id = users.id").
				Where("status IN ? AND updated_at >= ?", []string{"expired", "cancelled"}, now-since),
		).
		Where("NOT EXISTS (?)",
			DB.Model(&UserSubscription{}).
				Select("1").
				Where("user_subscriptions.user_id = users.id").
				Where("status = ? AND (end_time = 0 OR end_time > ?)", "active", now),
		).
		Limit(limit).
		Pluck("id", &ids).Error
	if err != nil {
		return nil
	}
	return ids
}

// ExpireDueSubscriptions marks expired subscriptions and handles group downgrade.
func ExpireDueSubscriptions(limit int) (int, error) {
	if limit <= 0 {
		limit = 200
	}
	now := GetDBTimestamp()
	var subs []UserSubscription
	if err := DB.Where("status = ? AND end_time > 0 AND end_time <= ?", "active", now).
		Order("end_time asc, id asc").
		Limit(limit).
		Find(&subs).Error; err != nil {
		return 0, err
	}
	if len(subs) == 0 {
		return 0, nil
	}
	expiredCount := 0
	userIds := make(map[int]struct{}, len(subs))
	for _, sub := range subs {
		if sub.UserId > 0 {
			userIds[sub.UserId] = struct{}{}
		}
	}
	for userId := range userIds {
		cacheGroup := ""
		err := DB.Transaction(func(tx *gorm.DB) error {
			res := tx.Model(&UserSubscription{}).
				Where("user_id = ? AND status = ? AND end_time > 0 AND end_time <= ?", userId, "active", now).
				Updates(map[string]any{
					"status":     "expired",
					"updated_at": common.GetTimestamp(),
				})
			if res.Error != nil {
				return res.Error
			}
			expiredCount += int(res.RowsAffected)

			// If there's an active upgraded subscription, keep current group.
			var activeSub UserSubscription
			activeQuery := tx.Where("user_id = ? AND status = ? AND end_time > ? AND upgrade_group <> ''",
				userId, "active", now).
				Order("end_time desc, id desc").
				Limit(1).
				Find(&activeSub)
			if activeQuery.Error == nil && activeQuery.RowsAffected > 0 {
				return nil
			}

			// Find the most recently expired subscription that defines a group transition
			// (an explicit downgrade target or an upgrade snapshot to revert).
			var lastExpired UserSubscription
			expiredQuery := tx.Where("user_id = ? AND status = ? AND (downgrade_group <> '' OR upgrade_group <> '')",
				userId, "expired").
				Order("end_time desc, id desc").
				Limit(1).
				Find(&lastExpired)
			if expiredQuery.Error != nil || expiredQuery.RowsAffected == 0 {
				return nil
			}
			currentGroup, err := getUserGroupByIdTx(tx, userId)
			if err != nil {
				return err
			}
			// An explicit downgrade group takes precedence; otherwise revert to the
			// group held before purchase (legacy behavior, only when the subscription
			// actually elevated the user).
			target := strings.TrimSpace(lastExpired.DowngradeGroup)
			if target == "" {
				upgradeGroup := strings.TrimSpace(lastExpired.UpgradeGroup)
				prevGroup := strings.TrimSpace(lastExpired.PrevUserGroup)
				if upgradeGroup == "" || prevGroup == "" {
					return nil
				}
				if currentGroup != upgradeGroup {
					return nil
				}
				target = prevGroup
			}
			if target == "" || target == currentGroup {
				return nil
			}
			if err := tx.Model(&User{}).Where("id = ?", userId).
				Update("group", target).Error; err != nil {
				return err
			}
			cacheGroup = target
			return nil
		})
		if err != nil {
			return expiredCount, err
		}
		if cacheGroup != "" {
			refreshSubscriptionUserGroupCache(userId, common.LogText("subscription expiration"))
		}
	}
	return expiredCount, nil
}

// SubscriptionPreConsumeRecord stores idempotent pre-consume operations per request.
type SubscriptionPreConsumeRecord struct {
	Id                 int    `json:"id"`
	RequestId          string `json:"request_id" gorm:"type:varchar(64);uniqueIndex"`
	UserId             int    `json:"user_id" gorm:"index"`
	UserSubscriptionId int    `json:"user_subscription_id" gorm:"index"`
	PreConsumed        int64  `json:"pre_consumed" gorm:"type:bigint;not null;default:0"`
	Status             string `json:"status" gorm:"type:varchar(32);index"` // consumed/refunded
	CreatedAt          int64  `json:"created_at" gorm:"bigint"`
	UpdatedAt          int64  `json:"updated_at" gorm:"bigint;index"`
}

func (r *SubscriptionPreConsumeRecord) BeforeCreate(tx *gorm.DB) error {
	now := common.GetTimestamp()
	r.CreatedAt = now
	r.UpdatedAt = now
	return nil
}

func (r *SubscriptionPreConsumeRecord) BeforeUpdate(tx *gorm.DB) error {
	r.UpdatedAt = common.GetTimestamp()
	return nil
}

func maybeResetUserSubscriptionWithPlanTx(tx *gorm.DB, sub *UserSubscription, plan *SubscriptionPlan, now int64) error {
	if tx == nil || sub == nil || plan == nil {
		return errors.New("invalid reset args")
	}
	if sub.NextResetTime > 0 && sub.NextResetTime > now {
		return nil
	}
	if NormalizeResetPeriod(plan.QuotaResetPeriod) == SubscriptionResetNever {
		return nil
	}
	baseUnix := sub.LastResetTime
	if baseUnix <= 0 {
		baseUnix = sub.StartTime
	}
	base := time.Unix(baseUnix, 0)
	next := calcNextResetTime(base, plan, sub.EndTime)
	advanced := false
	for next > 0 && next <= now {
		advanced = true
		base = time.Unix(next, 0)
		next = calcNextResetTime(base, plan, sub.EndTime)
	}
	if !advanced {
		if sub.NextResetTime == 0 && next > 0 {
			sub.NextResetTime = next
			sub.LastResetTime = base.Unix()
			return tx.Save(sub).Error
		}
		if next > 0 && next != sub.NextResetTime {
			sub.NextResetTime = next
			return tx.Save(sub).Error
		}
		return nil
	}
	sub.AmountUsed = 0
	sub.LastResetTime = base.Unix()
	sub.NextResetTime = next
	if err := tx.Save(sub).Error; err != nil {
		return err
	}
	if common.RedisEnabled {
		_ = common.RedisDel(fmt.Sprintf("subscription_quota_warned:%d", sub.Id))
	}
	clearFreeBlockOnGrant(sub.UserId)
	return nil
}

// PreConsumeUserSubscription pre-consumes from any active subscription total quota.
func PreConsumeUserSubscription(requestId string, userId int, modelName string, quotaType int, amount int64) (*SubscriptionPreConsumeResult, error) {
	if userId <= 0 {
		return nil, errors.New("invalid userId")
	}
	if strings.TrimSpace(requestId) == "" {
		return nil, errors.New("requestId is empty")
	}
	if amount <= 0 {
		return nil, errors.New("amount must be > 0")
	}
	now := GetDBTimestamp()

	returnValue := &SubscriptionPreConsumeResult{}

	err := DB.Transaction(func(tx *gorm.DB) error {
		var existing SubscriptionPreConsumeRecord
		query := tx.Where("request_id = ?", requestId).Limit(1).Find(&existing)
		if query.Error != nil {
			return query.Error
		}
		if query.RowsAffected > 0 {
			if existing.Status == "refunded" {
				return errors.New("subscription pre-consume already refunded")
			}
			var sub UserSubscription
			if err := tx.Where("id = ?", existing.UserSubscriptionId).First(&sub).Error; err != nil {
				return err
			}
			returnValue.UserSubscriptionId = sub.Id
			returnValue.PreConsumed = existing.PreConsumed
			returnValue.AmountTotal = sub.AmountTotal
			returnValue.AmountUsedBefore = sub.AmountUsed
			returnValue.AmountUsedAfter = sub.AmountUsed
			return nil
		}

		var subs []UserSubscription
		if err := lockForUpdate(tx).
			Where("user_id = ? AND status = ? AND end_time > ?", userId, "active", now).
			// Spend the allowance that is lost first: a plan in its last period has no
			// next reset but expires before the others reset, so it goes first.
			Order("CASE WHEN next_reset_time > 0 AND next_reset_time < end_time THEN next_reset_time ELSE end_time END asc, id asc").
			Find(&subs).Error; err != nil {
			return errors.New("no active subscription")
		}
		if len(subs) == 0 {
			return errors.New("no active subscription")
		}
		for _, candidate := range subs {
			sub := candidate
			plan, err := getSubscriptionPlanByIdTx(tx, sub.PlanId)
			if err != nil {
				return err
			}
			if err := maybeResetUserSubscriptionWithPlanTx(tx, &sub, plan, now); err != nil {
				return err
			}
			usedBefore := sub.AmountUsed
			if sub.AmountTotal > 0 {
				remain := sub.AmountTotal - usedBefore
				if remain < amount {
					continue
				}
			}
			record := &SubscriptionPreConsumeRecord{
				RequestId:          requestId,
				UserId:             userId,
				UserSubscriptionId: sub.Id,
				PreConsumed:        amount,
				Status:             "consumed",
			}
			if err := tx.Create(record).Error; err != nil {
				var dup SubscriptionPreConsumeRecord
				if err2 := tx.Where("request_id = ?", requestId).First(&dup).Error; err2 == nil {
					if dup.Status == "refunded" {
						return errors.New("subscription pre-consume already refunded")
					}
					returnValue.UserSubscriptionId = sub.Id
					returnValue.PreConsumed = dup.PreConsumed
					returnValue.AmountTotal = sub.AmountTotal
					returnValue.AmountUsedBefore = sub.AmountUsed
					returnValue.AmountUsedAfter = sub.AmountUsed
					return nil
				}
				return err
			}
			sub.AmountUsed += amount
			if err := tx.Save(&sub).Error; err != nil {
				return err
			}
			returnValue.UserSubscriptionId = sub.Id
			returnValue.PreConsumed = amount
			returnValue.AmountTotal = sub.AmountTotal
			returnValue.AmountUsedBefore = usedBefore
			returnValue.AmountUsedAfter = sub.AmountUsed
			return nil
		}
		return fmt.Errorf("subscription quota insufficient, need=%d", amount)
	})
	if err != nil {
		return nil, err
	}
	return returnValue, nil
}

// RefundSubscriptionPreConsume is idempotent and refunds pre-consumed subscription quota by requestId.
func RefundSubscriptionPreConsume(requestId string) error {
	if strings.TrimSpace(requestId) == "" {
		return errors.New("requestId is empty")
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		var record SubscriptionPreConsumeRecord
		if err := lockForUpdate(tx).
			Where("request_id = ?", requestId).First(&record).Error; err != nil {
			return err
		}
		if record.Status == "refunded" {
			return nil
		}
		if record.PreConsumed <= 0 {
			record.Status = "refunded"
			return tx.Save(&record).Error
		}
		if err := PostConsumeUserSubscriptionDelta(record.UserSubscriptionId, -record.PreConsumed); err != nil {
			return err
		}
		record.Status = "refunded"
		return tx.Save(&record).Error
	})
}

// ResetDueSubscriptions resets subscriptions whose next_reset_time has passed.
func ResetDueSubscriptions(limit int) (int, error) {
	if limit <= 0 {
		limit = 200
	}
	now := GetDBTimestamp()
	var subs []UserSubscription
	if err := DB.Where("next_reset_time > 0 AND next_reset_time <= ? AND status = ?", now, "active").
		Order("next_reset_time asc").
		Limit(limit).
		Find(&subs).Error; err != nil {
		return 0, err
	}
	if len(subs) == 0 {
		return 0, nil
	}
	resetCount := 0
	for _, sub := range subs {
		subCopy := sub
		plan, err := getSubscriptionPlanByIdTx(nil, sub.PlanId)
		if err != nil || plan == nil {
			continue
		}
		err = DB.Transaction(func(tx *gorm.DB) error {
			var locked UserSubscription
			if err := lockForUpdate(tx).
				Where("id = ? AND next_reset_time > 0 AND next_reset_time <= ?", subCopy.Id, now).
				First(&locked).Error; err != nil {
				return nil
			}
			if err := maybeResetUserSubscriptionWithPlanTx(tx, &locked, plan, now); err != nil {
				return err
			}
			resetCount++
			return nil
		})
		if err != nil {
			return resetCount, err
		}
	}
	return resetCount, nil
}

// CleanupSubscriptionPreConsumeRecords removes old idempotency records to keep table small.
func CleanupSubscriptionPreConsumeRecords(olderThanSeconds int64) (int64, error) {
	if olderThanSeconds <= 0 {
		olderThanSeconds = 7 * 24 * 3600
	}
	cutoff := GetDBTimestamp() - olderThanSeconds
	res := DB.Where("updated_at < ?", cutoff).Delete(&SubscriptionPreConsumeRecord{})
	return res.RowsAffected, res.Error
}

type SubscriptionPlanInfo struct {
	PlanId    int
	PlanTitle string
}

func GetSubscriptionPlanInfoByUserSubscriptionId(userSubscriptionId int) (*SubscriptionPlanInfo, error) {
	if userSubscriptionId <= 0 {
		return nil, errors.New("invalid userSubscriptionId")
	}
	cacheKey := fmt.Sprintf("sub:%d", userSubscriptionId)
	if cached, found, err := getSubscriptionPlanInfoCache().Get(cacheKey); err == nil && found {
		return &cached, nil
	}
	var sub UserSubscription
	if err := DB.Where("id = ?", userSubscriptionId).First(&sub).Error; err != nil {
		return nil, err
	}
	plan, err := getSubscriptionPlanByIdTx(nil, sub.PlanId)
	if err != nil {
		return nil, err
	}
	info := &SubscriptionPlanInfo{
		PlanId:    sub.PlanId,
		PlanTitle: plan.Title,
	}
	_ = getSubscriptionPlanInfoCache().SetWithTTL(cacheKey, *info, subscriptionPlanInfoCacheTTL())
	return info, nil
}

// Update subscription used amount by delta (positive consume more, negative refund).
func PostConsumeUserSubscriptionDelta(userSubscriptionId int, delta int64) error {
	if userSubscriptionId <= 0 {
		return errors.New("invalid userSubscriptionId")
	}
	if delta == 0 {
		return nil
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		var sub UserSubscription
		if err := lockForUpdate(tx).
			Where("id = ?", userSubscriptionId).
			First(&sub).Error; err != nil {
			return err
		}
		newUsed := max(sub.AmountUsed+delta, 0)
		if sub.AmountTotal > 0 && newUsed > sub.AmountTotal {
			return fmt.Errorf("subscription used exceeds total, used=%d total=%d", newUsed, sub.AmountTotal)
		}
		sub.AmountUsed = newUsed
		return tx.Save(&sub).Error
	})
}

// CreemTerminationInput identifies the subscription a Creem lifecycle event
// (refund.created / subscription.canceled / subscription.expired) refers to.
type CreemTerminationInput struct {
	ReferenceId            string
	CreemCustomerId        string
	CreemProductId         string
	ProviderSubscriptionId string
	Reason                 string
}

// TerminateUserSubscriptionByCreem ends a user's subscription when Creem reports
// a refund, cancellation or expiry. Creem delivers these events already, but
// nothing consumed them: a refunded customer kept a live subscription and its
// full quota pool until end_time, so the money went back and the access stayed.
//
// The subscription's own quota pool is zeroed rather than deducted from the
// wallet: the pool is separate from the user's balance, so clearing it removes
// exactly what the subscription granted and never touches credit the user
// bought with a top-up.
//
// Idempotent: a subscription that is already terminated resolves to no rows.
// Returns (userId, subscriptionId, nil); ErrSubscriptionOrderNotFound when the
// event cannot be mapped, so the caller can log the payload and still 200.
func TerminateUserSubscriptionByCreem(in CreemTerminationInput) (int, int, error) {
	status := "cancelled"
	if in.Reason == "subscription.expired" {
		status = "expired"
	}

	var resolvedUserId, resolvedSubId int
	var groupChanged bool
	err := DB.Transaction(func(tx *gorm.DB) error {
		userId, target, err := resolveCreemTerminationTarget(tx, in)
		if err != nil {
			return err
		}
		resolvedUserId = userId
		if target == nil {
			// Already terminated, never active, or nothing that Creem paid for
			// could be tied to this event. Leave it alone.
			return nil
		}
		sub := *target

		if err := tx.Model(&UserSubscription{}).Where("id = ?", sub.Id).
			Updates(map[string]interface{}{
				"status":      status,
				"end_time":    time.Now().Unix(),
				"amount_used": sub.AmountTotal,
			}).Error; err != nil {
			return err
		}

		// Mark the originating order so it stops looking like a live purchase.
		if in.ReferenceId != "" {
			refCol := "`trade_no`"
			if common.UsingMainDatabase(common.DatabaseTypePostgreSQL) {
				refCol = `"trade_no"`
			}
			// The chargeback rate alert counts disputed orders; "cancelled" would hide one among refunds.
			orderStatus := status
			if in.Reason == "dispute.created" {
				orderStatus = common.TopUpStatusDisputed
			}
			if err := tx.Model(&SubscriptionOrder{}).Where(refCol+" = ?", in.ReferenceId).
				Update("status", orderStatus).Error; err != nil {
				return err
			}
		}

		changed, err := revertSubscriptionGroupTx(tx, userId, sub)
		if err != nil {
			return err
		}
		groupChanged = changed

		resolvedUserId = userId
		resolvedSubId = sub.Id
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	if resolvedSubId != 0 {
		if groupChanged {
			refreshSubscriptionUserGroupCache(resolvedUserId, "subscription termination")
		}
		if err := invalidateUserCache(resolvedUserId); err != nil {
			common.SysLog(fmt.Sprintf("failed to invalidate user cache after subscription termination user_id=%d: %s", resolvedUserId, err.Error()))
		}
	}
	return resolvedUserId, resolvedSubId, nil
}

// resolveCreemSubscriptionUser maps a Creem lifecycle event to a local user and,
// when the reference names one, the plan that order was for: the original order
// is authoritative, creem_customer / creem_product_id are the fallbacks for
// events that carry no reference id.
func resolveCreemSubscriptionUser(tx *gorm.DB, in CreemTerminationInput) (int, int, *SubscriptionOrder, error) {
	userId, planId := 0, 0
	var refOrder *SubscriptionOrder
	if in.ReferenceId != "" {
		var order SubscriptionOrder
		refCol := "`trade_no`"
		if common.UsingMainDatabase(common.DatabaseTypePostgreSQL) {
			refCol = `"trade_no"`
		}
		if err := tx.Where(refCol+" = ?", in.ReferenceId).First(&order).Error; err == nil {
			userId, planId = order.UserId, order.PlanId
			refOrder = &order
		}
	}
	if userId == 0 && in.CreemCustomerId != "" {
		var user User
		if err := tx.Where("creem_customer = ?", in.CreemCustomerId).First(&user).Error; err == nil {
			userId = user.Id
		}
	}
	if planId == 0 && in.CreemProductId != "" {
		var plan SubscriptionPlan
		if err := tx.Where("creem_product_id = ?", in.CreemProductId).First(&plan).Error; err == nil {
			planId = plan.Id
		}
	}
	if userId == 0 {
		return 0, 0, nil, ErrSubscriptionOrderNotFound
	}
	return userId, planId, refOrder, nil
}

// creemOrderStartSlack is how far an order's completion may sit from the start
// of the subscription it opened; both are stamped in the same webhook.
const creemOrderStartSlack int64 = 300

// creemPaidSubscriptionTx reports whether Creem is what paid for this
// subscription. A wallet purchase and an admin grant are recorded with their own
// source, and an "order" row can belong to any payment provider, so a Creem
// order for the same user and plan is what makes it Creem's.
func creemPaidSubscriptionTx(tx *gorm.DB, sub *UserSubscription) (bool, error) {
	switch sub.Source {
	case "creem_renewal":
		return true, nil
	case "order":
	default:
		// admin grants, wallet purchases and anything else Creem never billed.
		return false, nil
	}
	// The Creem order must be the one that opened THIS row. Any Creem order of
	// the same plan made a DeloPay month look Creem's, and on 2026-10-22 a stale
	// expiry for a customer's September Creem subscription ended it.
	var count int64
	err := tx.Model(&SubscriptionOrder{}).
		Where("user_id = ? AND plan_id = ? AND payment_provider = ? AND complete_time BETWEEN ? AND ?",
			sub.UserId, sub.PlanId, PaymentProviderCreem,
			sub.StartTime-creemOrderStartSlack, sub.StartTime+creemOrderStartSlack).
		Count(&count).Error
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// resolveCreemTerminationTarget finds the subscription a Creem lifecycle event is
// actually about. The Creem subscription id is exact and settles it outright.
// Without one (rows predating the column) the event is matched by user and plan,
// and only ever to a subscription Creem paid for: on 2026-09-16 a stale expiry
// event for a customer's finished August card subscription ended the September
// one he had bought from his wallet, because the handler simply took his newest
// active row. An ambiguous match ends nothing. Terminating the wrong row destroys
// a month somebody paid for, while skipping one leaves access until end_time,
// which ExpireDueSubscriptions closes anyway.
func resolveCreemTerminationTarget(tx *gorm.DB, in CreemTerminationInput) (int, *UserSubscription, error) {
	if in.ProviderSubscriptionId != "" {
		var sub UserSubscription
		q := tx.Where("provider_subscription_id = ?", in.ProviderSubscriptionId).
			Order("id desc").Limit(1).Find(&sub)
		if q.Error != nil {
			return 0, nil, q.Error
		}
		if q.RowsAffected > 0 {
			if sub.Status != "active" {
				return sub.UserId, nil, nil
			}
			return sub.UserId, &sub, nil
		}
	}

	userId, planId, refOrder, err := resolveCreemSubscriptionUser(tx, in)
	if err != nil {
		return 0, nil, err
	}

	// A row carrying a different Creem id belongs to another subscription; the
	// exact match above would have found it.
	q := tx.Where("user_id = ? AND status = ? AND coalesce(provider_subscription_id, '') = ?",
		userId, "active", "")
	if planId > 0 {
		q = q.Where("plan_id = ?", planId)
	}
	var candidates []UserSubscription
	if err := q.Order("end_time desc, id desc").Find(&candidates).Error; err != nil {
		return userId, nil, err
	}
	var matched *UserSubscription
	for i := range candidates {
		// The event names its checkout: only the row that checkout opened is its.
		if refOrder != nil && (refOrder.CompleteTime < candidates[i].StartTime-creemOrderStartSlack ||
			refOrder.CompleteTime > candidates[i].StartTime+creemOrderStartSlack) {
			continue
		}
		paid, err := creemPaidSubscriptionTx(tx, &candidates[i])
		if err != nil {
			return userId, nil, err
		}
		if !paid {
			continue
		}
		if matched != nil {
			// Two subscriptions Creem could have paid for and no id to tell them
			// apart: end neither.
			return userId, nil, nil
		}
		matched = &candidates[i]
	}
	return userId, matched, nil
}

// revertSubscriptionGroupTx mirrors the group handling in ExpireDueSubscriptions:
// an explicit downgrade target wins, otherwise revert to the group held before
// the subscription elevated the user. Reports whether the group actually moved.
func revertSubscriptionGroupTx(tx *gorm.DB, userId int, sub UserSubscription) (bool, error) {
	// Another live subscription still entitles the user; leave the group alone.
	var other UserSubscription
	q := tx.Where("user_id = ? AND status = ? AND id <> ? AND upgrade_group <> ''",
		userId, "active", sub.Id).Limit(1).Find(&other)
	if q.Error != nil {
		return false, q.Error
	}
	if q.RowsAffected > 0 {
		return false, nil
	}

	currentGroup, err := getUserGroupByIdTx(tx, userId)
	if err != nil {
		return false, err
	}
	target := strings.TrimSpace(sub.DowngradeGroup)
	if target == "" {
		upgradeGroup := strings.TrimSpace(sub.UpgradeGroup)
		prevGroup := strings.TrimSpace(sub.PrevUserGroup)
		if upgradeGroup == "" || prevGroup == "" || currentGroup != upgradeGroup {
			return false, nil
		}
		target = prevGroup
	}
	if target == "" || target == currentGroup {
		return false, nil
	}
	if err := tx.Model(&User{}).Where("id = ?", userId).Update("group", target).Error; err != nil {
		return false, err
	}
	return true, nil
}

// SettleUserSubscriptionDelta applies a post-request settlement delta and
// returns the amount actually applied to AmountUsed. Unlike
// PostConsumeUserSubscriptionDelta, which refuses overruns during reservation,
// a positive delta that exceeds the remaining allowance fills the subscription
// to AmountTotal and logs the uncovered part so subsequent requests do not keep
// passing small pre-consumes on an unexhausted plan.
func SettleUserSubscriptionDelta(userSubscriptionId int, delta int64) (applied int64, err error) {
	if userSubscriptionId <= 0 {
		return 0, errors.New("invalid userSubscriptionId")
	}
	if delta == 0 {
		return 0, nil
	}
	err = DB.Transaction(func(tx *gorm.DB) error {
		var sub UserSubscription
		if err := lockForUpdate(tx).
			Where("id = ?", userSubscriptionId).
			First(&sub).Error; err != nil {
			return err
		}
		charge := delta
		if charge > 0 {
			limit := int64(math.MaxInt64)
			if sub.AmountTotal > 0 {
				limit = sub.AmountTotal
			}
			charge = min(charge, max(limit-max(sub.AmountUsed, 0), 0))
		}
		newUsed := max(sub.AmountUsed+charge, 0)
		applied = newUsed - sub.AmountUsed
		sub.AmountUsed = newUsed
		return tx.Save(&sub).Error
	})
	if err != nil {
		return 0, err
	}
	if delta > 0 && applied < delta {
		common.SysLog(common.LogText("subscription %d exhausted at settlement, %d quota of the final delta uncovered", userSubscriptionId, delta-applied))
	}
	return applied, nil
}
