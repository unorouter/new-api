package service

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
)

type CreemAffiliateVerdict int

const (
	// CreemAffiliateSend passes the partner code on this checkout.
	CreemAffiliateSend CreemAffiliateVerdict = iota
	// CreemAffiliateDefer keeps the stored code but leaves this checkout unattributed.
	CreemAffiliateDefer
	// CreemAffiliateDrop forgets the code for good.
	CreemAffiliateDrop
)

type creemPartner struct {
	Email  string
	Status string
}

var creemPartners struct {
	sync.Mutex
	byCode  map[string]creemPartner
	fetched time.Time
}

// CreemAffiliateDecision applies the partner safeguards to one checkout of user.
// The reason is for the server log.
func CreemAffiliateDecision(user *model.User, code string) (CreemAffiliateVerdict, string) {
	if user.InviterId != 0 {
		return CreemAffiliateDrop, "account came in through a credit referral"
	}
	if slices.Contains(strings.Split(setting.CreemAffiliateBlockedCodes, ","), code) {
		return CreemAffiliateDefer, "partner code is blocked"
	}
	if days := setting.CreemAffiliateMinAccountDays; days > 0 && time.Now().Unix()-user.CreatedAt < int64(days)*86400 {
		return CreemAffiliateDefer, "account younger than the minimum age"
	}
	if !user.HasIdentity() {
		return CreemAffiliateDefer, "account has no vouched identity"
	}
	var reversed int64
	if err := model.DB.Model(&model.TopUp{}).
		Where("user_id = ? AND status IN ?", user.Id, []string{common.TopUpStatusRefunded, common.TopUpStatusDisputed}).
		Count(&reversed).Error; err != nil {
		return CreemAffiliateDefer, "reversal lookup failed"
	}
	if reversed > 0 {
		return CreemAffiliateDrop, "account has a refunded or disputed top-up"
	}

	partner, found, err := creemPartnerByCode(code)
	if err != nil {
		return CreemAffiliateDefer, "partner lookup failed: " + err.Error()
	}
	if !found || partner.Status != "active" {
		return CreemAffiliateDefer, "partner is not active"
	}
	if user.Email != "" && normalizeEmail(user.Email) == normalizeEmail(partner.Email) {
		return CreemAffiliateDrop, "buyer email matches the partner"
	}
	var partnerUser model.User
	if model.DB.Select("id", "register_ip_hash", "creem_customer").
		Where("LOWER(email) = ?", strings.ToLower(strings.TrimSpace(partner.Email))).
		Limit(1).Find(&partnerUser).RowsAffected > 0 {
		if partnerUser.Id == user.Id {
			return CreemAffiliateDrop, "buyer is the partner's own account"
		}
		if partnerUser.RegisterIpHash != "" && partnerUser.RegisterIpHash == user.RegisterIpHash {
			return CreemAffiliateDrop, "buyer registered from the partner's network"
		}
		if partnerUser.CreemCustomer != "" && partnerUser.CreemCustomer == user.CreemCustomer {
			return CreemAffiliateDrop, "buyer shares the partner's Creem customer"
		}
	}

	if limit := setting.CreemAffiliateMonthlyCapUSD; limit > 0 {
		now := time.Now()
		monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).Unix()
		var referred float64
		if err := model.DB.Model(&model.TopUp{}).
			Select("COALESCE(SUM(money), 0)").
			Where("status = ? AND complete_time >= ? AND user_id IN (?)", common.TopUpStatusSuccess, monthStart,
				model.DB.Model(&model.User{}).Select("id").Where("setting LIKE ?", `%"creem_affiliate_code":"`+code+`"%`)).
			Scan(&referred).Error; err != nil {
			return CreemAffiliateDefer, "monthly volume lookup failed"
		}
		if referred >= limit {
			return CreemAffiliateDefer, fmt.Sprintf("partner reached the monthly cap ($%.2f referred)", referred)
		}
	}
	return CreemAffiliateSend, ""
}

// creemPartnerByCode reads the store's partners from Creem, cached for ten
// minutes and refetched at most once a minute when a code is unknown, so a
// freshly approved partner starts earning without a long wait.
func creemPartnerByCode(code string) (creemPartner, bool, error) {
	creemPartners.Lock()
	defer creemPartners.Unlock()
	age := time.Since(creemPartners.fetched)
	partner, found := creemPartners.byCode[code]
	if creemPartners.byCode != nil && age < 10*time.Minute && (found || age < time.Minute) {
		return partner, found, nil
	}
	byCode, err := fetchCreemPartners()
	if err != nil {
		return creemPartner{}, false, err
	}
	creemPartners.byCode = byCode
	creemPartners.fetched = time.Now()
	partner, found = byCode[code]
	return partner, found, nil
}

func fetchCreemPartners() (map[string]creemPartner, error) {
	base := "https://api.creem.io"
	if setting.CreemTestMode {
		base = "https://test-api.creem.io"
	}
	// fetch-ok: fixed payment provider host
	client := &http.Client{Timeout: 15 * time.Second}
	byCode := map[string]creemPartner{}
	for pageNumber := 1; pageNumber <= 100; pageNumber++ {
		req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/v1/affiliates?page_number=%d&page_size=50", base, pageNumber), nil)
		if err != nil {
			return nil, err
		}
		apiKey := setting.CreemAffiliateApiKey
		if apiKey == "" {
			apiKey = setting.CreemApiKey
		}
		req.Header.Set("x-api-key", apiKey)
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		var page struct {
			Items []struct {
				Email        string `json:"email"`
				Status       string `json:"status"`
				ReferralCode string `json:"referral_code"`
			} `json:"items"`
			Pagination struct {
				NextPage *int `json:"next_page"`
			} `json:"pagination"`
		}
		decodeErr := common.DecodeJson(resp.Body, &page)
		resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			return nil, fmt.Errorf("creem affiliates http %d", resp.StatusCode)
		}
		if decodeErr != nil {
			return nil, decodeErr
		}
		for _, item := range page.Items {
			byCode[item.ReferralCode] = creemPartner{Email: item.Email, Status: item.Status}
		}
		if page.Pagination.NextPage == nil {
			break
		}
	}
	return byCode, nil
}

// normalizeEmail folds the aliases one mailbox can sign up under: case, a +tag,
// dots, underscores and dashes in the local part, and googlemail for gmail.
func normalizeEmail(email string) string {
	local, domain, ok := strings.Cut(strings.ToLower(strings.TrimSpace(email)), "@")
	if !ok {
		return local
	}
	local, _, _ = strings.Cut(local, "+")
	local = strings.NewReplacer(".", "", "_", "", "-", "").Replace(local)
	if domain == "googlemail.com" {
		domain = "gmail.com"
	}
	return local + "@" + domain
}
