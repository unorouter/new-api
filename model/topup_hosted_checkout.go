package model

import (
	"errors"
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// Hosted checkouts (Freemius, Digistore24) sell fixed priced items and may lose
// our reference, so a payment can be matched to the order the buyer opened: same
// account email and the same priced item, newest first, within this window.
const hostedCheckoutOrderMatchWindowSeconds = 48 * 3600

// FindPendingTopUpByEmail returns the trade_no of the newest open top-up of this
// provider and amount placed by an account with this email.
func FindPendingTopUpByEmail(provider string, email string, amount int64) (string, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return "", ErrTopUpNotFound
	}
	var topUp TopUp
	err := DB.Model(&TopUp{}).
		Joins("JOIN users ON users.id = top_ups.user_id").
		Where("LOWER(users.email) = ? AND top_ups.payment_provider = ? AND top_ups.status = ? AND top_ups.amount = ? AND top_ups.create_time >= ?",
			email, provider, common.TopUpStatusPending, amount, common.GetTimestamp()-hostedCheckoutOrderMatchWindowSeconds).
		Order("top_ups.id DESC").
		Select("top_ups.trade_no").
		First(&topUp).Error
	if err != nil {
		return "", ErrTopUpNotFound
	}
	return topUp.TradeNo, nil
}

// FindPendingSubscriptionOrderByEmail returns the trade_no of the newest open
// subscription order of this provider and plan placed by an account with this email.
func FindPendingSubscriptionOrderByEmail(provider string, email string, planId int) (string, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return "", ErrSubscriptionOrderNotFound
	}
	var order SubscriptionOrder
	err := DB.Model(&SubscriptionOrder{}).
		Joins("JOIN users ON users.id = subscription_orders.user_id").
		Where("LOWER(users.email) = ? AND subscription_orders.payment_provider = ? AND subscription_orders.status = ? AND subscription_orders.plan_id = ? AND subscription_orders.create_time >= ?",
			email, provider, common.TopUpStatusPending, planId, common.GetTimestamp()-hostedCheckoutOrderMatchWindowSeconds).
		Order("subscription_orders.id DESC").
		Select("subscription_orders.trade_no").
		First(&order).Error
	if err != nil {
		return "", ErrSubscriptionOrderNotFound
	}
	return order.TradeNo, nil
}

// A buyer paying with a PayPal or checkout account under another email arrives
// unmatched; it is still theirs when one account alone opened that item lately.
// The short window breaks a tie with someone else's checkout abandoned earlier.
var hostedCheckoutSoleBuyerWindows = []int64{30 * 60, 5 * 60}

// FindSolePendingTopUp returns the newest open top-up of this provider and amount
// when every such order of the last 30, else the last 5 minutes belongs to one account.
func FindSolePendingTopUp(provider string, amount int64) (string, error) {
	for _, window := range hostedCheckoutSoleBuyerWindows {
		var rows []TopUp
		err := DB.Model(&TopUp{}).
			Where("payment_provider = ? AND status = ? AND amount = ? AND create_time >= ? AND user_id > 0",
				provider, common.TopUpStatusPending, amount, common.GetTimestamp()-window).
			Order("id DESC").Select("trade_no, user_id").Find(&rows).Error
		if err != nil || len(rows) == 0 {
			return "", ErrTopUpNotFound
		}
		if soleBuyer(len(rows), func(i int) int { return rows[i].UserId }) {
			return rows[0].TradeNo, nil
		}
	}
	return "", ErrTopUpNotFound
}

func soleBuyer(n int, userAt func(int) int) bool {
	for i := 1; i < n; i++ {
		if userAt(i) != userAt(0) {
			return false
		}
	}
	return true
}

// FindSolePendingSubscriptionOrder is FindSolePendingTopUp for subscription orders.
func FindSolePendingSubscriptionOrder(provider string, planId int) (string, error) {
	for _, window := range hostedCheckoutSoleBuyerWindows {
		var rows []SubscriptionOrder
		err := DB.Model(&SubscriptionOrder{}).
			Where("payment_provider = ? AND status = ? AND plan_id = ? AND create_time >= ?",
				provider, common.TopUpStatusPending, planId, common.GetTimestamp()-window).
			Order("id DESC").Select("trade_no, user_id").Find(&rows).Error
		if err != nil || len(rows) == 0 {
			return "", ErrSubscriptionOrderNotFound
		}
		if soleBuyer(len(rows), func(i int) int { return rows[i].UserId }) {
			return rows[0].TradeNo, nil
		}
	}
	return "", ErrSubscriptionOrderNotFound
}

// ProviderPaymentProcessed reports whether a provider payment id was already
// applied to a top-up or a subscription order (webhook redelivery).
func ProviderPaymentProcessed(providerPaymentId string) bool {
	var n int64
	DB.Model(&TopUp{}).Where("provider_payment_id = ?", providerPaymentId).Count(&n)
	if n > 0 {
		return true
	}
	DB.Model(&SubscriptionOrder{}).Where("provider_payment_id = ?", providerPaymentId).Count(&n)
	return n > 0
}

// GetSubscriptionOrderByProviderPaymentId returns the order whose provider
// payment id matches, e.g. the first Freemius order of a subscription.
func GetSubscriptionOrderByProviderPaymentId(providerPaymentId string) *SubscriptionOrder {
	var order SubscriptionOrder
	if err := DB.Where("provider_payment_id = ?", providerPaymentId).First(&order).Error; err != nil {
		return nil
	}
	return &order
}

func GetTopUpByProviderPaymentId(provider string, providerPaymentId string) *TopUp {
	var topUp TopUp
	if err := DB.Where("provider_payment_id = ? AND payment_provider = ?", providerPaymentId, provider).First(&topUp).Error; err != nil {
		return nil
	}
	return &topUp
}

// RecordUnclaimedHostedTopUp stores a paid hosted checkout that matched no open
// order as a pending top-up of no account (user_id 0). A redelivered payment
// returns the row already stored.
func RecordUnclaimedHostedTopUp(topUp *TopUp) (*TopUp, error) {
	if existing := GetTopUpByProviderPaymentId(topUp.PaymentProvider, topUp.ProviderPaymentId); existing != nil {
		return existing, nil
	}
	topUp.UserId = 0
	topUp.Status = common.TopUpStatusPending
	topUp.PayerEmail = NormalizeEmail(topUp.PayerEmail)
	if err := DB.Create(topUp).Error; err != nil {
		if existing := GetTopUpByProviderPaymentId(topUp.PaymentProvider, topUp.ProviderPaymentId); existing != nil {
			return existing, nil
		}
		return nil, err
	}
	return topUp, nil
}

// ListUnclaimedHostedTopUps returns the stored payments of a provider that still wait for an account.
func ListUnclaimedHostedTopUps(provider string) ([]TopUp, error) {
	var rows []TopUp
	err := DB.Where("payment_provider = ? AND user_id = 0 AND status = ? AND payer_email <> ''", provider, common.TopUpStatusPending).
		Order("id").Find(&rows).Error
	return rows, err
}

// ClaimHostedCheckoutTopUp credits a stored unclaimed payment to userId exactly
// as a matched order is credited.
func ClaimHostedCheckoutTopUp(provider string, label string, referenceId string, userId int) error {
	if userId <= 0 {
		return errors.New(label + " claim without an account")
	}
	return rechargeHostedCheckout(provider, label, referenceId, "", userId)
}

// RechargeHostedCheckout credits a pending fixed priced top-up of this provider:
// Money is the USD price, so the credit is Money times QuotaPerUnit.
func RechargeHostedCheckout(provider string, label string, referenceId string, providerPaymentId string) error {
	return rechargeHostedCheckout(provider, label, referenceId, providerPaymentId, 0)
}

func rechargeHostedCheckout(provider string, label string, referenceId string, providerPaymentId string, claimUserId int) (err error) {
	if referenceId == "" {
		return errors.New(label + " order reference not provided")
	}

	var quota int
	var bonusPercent float64
	topUp := &TopUp{}

	refCol := "`trade_no`"
	if common.UsingMainDatabase(common.DatabaseTypePostgreSQL) {
		refCol = `"trade_no"`
	}

	err = DB.Transaction(func(tx *gorm.DB) error {
		if err := lockForUpdate(tx).Where(refCol+" = ?", referenceId).First(topUp).Error; err != nil {
			return errors.New(label + " order not found")
		}
		if topUp.PaymentProvider != provider {
			return ErrPaymentMethodMismatch
		}
		if topUp.Status == common.TopUpStatusSuccess {
			return nil
		}
		if topUp.Status != common.TopUpStatusPending {
			return errors.New(label + " order status error")
		}
		if topUp.UserId == 0 {
			if claimUserId <= 0 {
				return errors.New(label + " payment has no account yet")
			}
			topUp.UserId = claimUserId
		} else if claimUserId > 0 && topUp.UserId != claimUserId {
			return errors.New(label + " payment belongs to another account")
		}

		topUp.CompleteTime = common.GetTimestamp()
		topUp.Status = common.TopUpStatusSuccess
		if providerPaymentId != "" {
			topUp.ProviderPaymentId = providerPaymentId
		}
		if err := tx.Save(topUp).Error; err != nil {
			return err
		}

		quota, err = common.WalletQuotaFromDecimalStrict(
			decimal.NewFromFloat(topUp.Money).Mul(decimal.NewFromFloat(common.QuotaPerUnit)),
		)
		if err != nil || quota <= 0 {
			return ErrInvalidTopUpQuota
		}
		quota, bonusPercent = applyTopUpBonus(tx, topUp.UserId, quota)
		return creditTopUpQuota(tx, topUp.UserId, quota, nil)
	})

	if err != nil {
		common.SysError(label + " top-up processing failed: " + err.Error())
		return errors.New(label + " top-up failed")
	}

	if quota > 0 {
		syncCreditUserQuotaCache(topUp.UserId, quota, common.LogText("%s topup", provider))
		RecordTopupLog(topUp.UserId, withTopUpBonus(common.NewMessage("{{provider}} top-up succeeded, amount added: {{quota}}, payment amount: {{amount}}", map[string]any{"provider": label, "quota": logger.FormatQuota(quota), "amount": fmt.Sprintf("%.2f", topUp.Money)}), bonusPercent), "", topUp.PaymentMethod, provider)
		common.CapturePaymentSuccess(topUp.UserId, topUp.Money, provider, topUp.Id)
	}

	if err := CreditReferralCommission(topUp.UserId, topUp.Money, provider, topUp.Id); err != nil {
		common.SysLog(fmt.Sprintf("referral commission failed for user %v: %v", topUp.UserId, err))
	}
	return nil
}
