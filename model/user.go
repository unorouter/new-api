package model

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/types"

	"github.com/bytedance/gopkg/util/gopool"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const UserNameMaxLength = 20

var userSortColumns = map[string]string{
	"id":            "id",
	"username":      "username",
	"quota":         "quota",
	"group":         "group",
	"created_at":    "created_at",
	"last_login_at": "last_login_at",
}

type UserSortOptions struct {
	SortBy    string
	SortOrder string
}

func NewUserSortOptions(sortBy string, sortOrder string) UserSortOptions {
	normalizedSortBy := strings.ToLower(strings.TrimSpace(sortBy))
	normalizedSortOrder := strings.ToLower(strings.TrimSpace(sortOrder))
	if _, ok := userSortColumns[normalizedSortBy]; !ok {
		normalizedSortBy = "id"
		normalizedSortOrder = "desc"
	} else if normalizedSortOrder != "asc" {
		normalizedSortOrder = "desc"
	}

	return UserSortOptions{
		SortBy:    normalizedSortBy,
		SortOrder: normalizedSortOrder,
	}
}

func (options UserSortOptions) Apply(query *gorm.DB) *gorm.DB {
	columnName, ok := userSortColumns[options.SortBy]
	if !ok {
		columnName = "id"
	}
	q := query.Order(clause.OrderByColumn{
		Column: clause.Column{Name: columnName},
		Desc:   options.SortOrder != "asc",
	})
	if columnName != "id" {
		q = q.Order(clause.OrderByColumn{
			Column: clause.Column{Name: "id"},
			Desc:   true,
		})
	}
	return q
}

func resolveUserSortOptions(sortOptions []UserSortOptions) UserSortOptions {
	if len(sortOptions) == 0 {
		return NewUserSortOptions("", "")
	}
	return sortOptions[0]
}

// User if you add sensitive fields, don't forget to clean them in setupLogin function.
// Otherwise, the sensitive information will be saved on local storage in plain text!
type User struct {
	Id                        int            `json:"id"`
	Username                  string         `json:"username" gorm:"unique;index" validate:"max=20"`
	Password                  string         `json:"password" gorm:"not null;" validate:"omitempty,min=8,max=128"`
	HasPassword               bool           `json:"-" gorm:"-:all"`
	OriginalPassword          string         `json:"original_password" gorm:"-:all"` // this field is only for Password change verification, don't save it to database!
	DisplayName               string         `json:"display_name" gorm:"index" validate:"max=20"`
	Role                      int            `json:"role" gorm:"type:int;default:1"`   // admin, common
	Status                    int            `json:"status" gorm:"type:int;default:1"` // enabled, disabled
	Email                     string         `json:"email" gorm:"index" validate:"max=50"`
	GitHubId                  string         `json:"github_id" gorm:"column:github_id;index"`
	DiscordId                 string         `json:"discord_id" gorm:"column:discord_id;index"`
	GoogleId                  string         `json:"google_id" gorm:"column:google_id;index"`
	OidcId                    string         `json:"oidc_id" gorm:"column:oidc_id;index"`
	WeChatId                  string         `json:"wechat_id" gorm:"column:wechat_id;index"`
	TelegramId                string         `json:"telegram_id" gorm:"column:telegram_id;index"`
	VerificationCode          string         `json:"verification_code" gorm:"-:all"`                         // this field is only for Email verification, don't save it to database!
	AccessToken               *string        `json:"-" gorm:"type:char(32);column:access_token;uniqueIndex"` // this token is for system management
	AccessTokenCreatedAt      *int64         `json:"-" gorm:"type:bigint;column:access_token_created_at"`
	Quota                     int            `json:"quota" gorm:"type:int;default:0"`
	UsedQuota                 int            `json:"used_quota" gorm:"type:int;default:0;column:used_quota"` // used quota
	RequestCount              int            `json:"request_count" gorm:"type:int;default:0;"`               // request number
	Group                     string         `json:"group" gorm:"type:varchar(64);default:'default'"`
	AffCode                   string         `json:"aff_code" gorm:"type:varchar(32);column:aff_code;uniqueIndex"`
	AffCount                  int            `json:"aff_count" gorm:"type:int;default:0;column:aff_count"`
	AffQuota                  int            `json:"aff_quota" gorm:"type:int;default:0;column:aff_quota"`           // 邀请剩余额度
	AffHistoryQuota           int            `json:"aff_history_quota" gorm:"type:int;default:0;column:aff_history"` // 邀请历史额度
	InviterId                 int            `json:"inviter_id" gorm:"type:int;column:inviter_id;index"`
	ReferralCommissionPercent *float64       `json:"referral_commission_percent" gorm:"type:decimal(5,2);column:referral_commission_percent"` // nil = use global default
	TopUpBonusPercent         *float64       `json:"topup_bonus_percent" gorm:"type:decimal(5,2);column:topup_bonus_percent"`                 // nil = no bonus; top-up only, never redemption
	DeletedAt                 gorm.DeletedAt `gorm:"index"`
	LinuxDOId                 string         `json:"linux_do_id" gorm:"column:linux_do_id;index"`
	Setting                   string         `json:"setting" gorm:"type:text;column:setting"`
	Remark                    string         `json:"remark,omitempty" gorm:"type:varchar(255)" validate:"max=255"`
	StripeCustomer            string         `json:"stripe_customer" gorm:"type:varchar(64);column:stripe_customer;index"`
	CreemCustomer             string         `json:"creem_customer" gorm:"type:varchar(64);column:creem_customer;index"`
	// Indexed: every registration-window scan (RegistrationProvenanceSince on each
	// pod every 10 minutes, the abuse metrics every 30 seconds) filtered on this
	// column and got a sequential scan, because it was the only filtered column on
	// this table without an index.
	CreatedAt   int64  `json:"created_at" gorm:"autoCreateTime;column:created_at;index"`
	LastLoginAt int64  `json:"last_login_at" gorm:"default:0;column:last_login_at"`
	RegisterIp  string `json:"register_ip,omitempty" gorm:"type:varchar(64);column:register_ip;index"`
	// The keyed marker the abuse caps actually compare on, so RegisterIp above can be
	// cleared after 30 days without losing the history they need. json:"-" on purpose:
	// RegisterIp is serialized to moderators by GetAllUsers/SearchUsers/GetUser, and the
	// marker has no reason to travel that path.
	RegisterIpHash string `json:"-" gorm:"type:varchar(64);column:register_ip_hash;index"`
	AuthVersion    int64  `json:"-" gorm:"type:bigint;not null;default:1;column:auth_version"`
	// The user's own declaration, kept as evidence: a consumer makes us the controller
	// of the prompt data, a business customer makes us its processor. Empty means the
	// account predates the question or has not answered it yet.
	CustomerType     string                     `json:"customer_type" gorm:"type:varchar(16);default:'';column:customer_type"`
	CustomerTypeAt   int64                      `json:"customer_type_at" gorm:"type:bigint;default:0;column:customer_type_at"`
	SignupSource     string                     `json:"-" gorm:"type:varchar(96);default:'';column:signup_source"`
	SignupLanding    string                     `json:"-" gorm:"type:varchar(128);default:'';column:signup_landing"`
	AdminPermissions map[string]map[string]bool `json:"admin_permissions,omitempty" gorm:"-:all"`
}

const (
	CustomerTypeConsumer = "consumer"
	CustomerTypeBusiness = "business"
)

func IsValidCustomerType(customerType string) bool {
	return customerType == CustomerTypeConsumer || customerType == CustomerTypeBusiness
}

// SetCustomerType records the declaration with the moment it was made. Callers
// validate the value first.
func (user *User) SetCustomerType(customerType string) {
	user.CustomerType = customerType
	user.CustomerTypeAt = common.GetTimestamp()
}

// UpdateUserCustomerType stores a new declaration and returns the previous one.
// Repeating the current answer keeps the original timestamp.
func UpdateUserCustomerType(userId int, customerType string) (string, error) {
	var previous string
	err := DB.Transaction(func(tx *gorm.DB) error {
		if err := lockForUpdate(tx.Model(&User{})).Where("id = ?", userId).Select("customer_type").Scan(&previous).Error; err != nil {
			return err
		}
		if previous == customerType {
			return nil
		}
		return tx.Model(&User{}).Where("id = ?", userId).Updates(map[string]any{
			"customer_type":    customerType,
			"customer_type_at": common.GetTimestamp(),
		}).Error
	})
	return previous, err
}

func (user *User) ToBaseUser() *UserBase {
	cache := &UserBase{
		Id:                user.Id,
		Group:             user.Group,
		Quota:             user.Quota,
		Status:            user.Status,
		Role:              user.Role,
		Username:          user.Username,
		Setting:           user.Setting,
		Email:             user.Email,
		CreatedAt:         user.CreatedAt,
		UsedQuota:         user.UsedQuota,
		HasIdentity:       user.HasIdentity(),
		HasStrongIdentity: user.HasStrongIdentity(),
		AuthVersion:       user.AuthVersion,
		CacheSchema:       userCacheSchemaVersion,
	}
	return cache
}

// HasIdentity reports whether an external provider vouched for this account.
// Same rule as RegistrationProvenance.HasIdentity.
func (user *User) HasIdentity() bool {
	return identityVouched(user.GitHubId, user.DiscordId, user.OidcId, user.TelegramId, user.LinuxDOId,
		user.WeChatId, user.GoogleId, user.Email, user.GetSetting().UnvouchedGitHub)
}

func (user *User) HasStrongIdentity() bool {
	return strongIdentityVouched(user.GitHubId, user.DiscordId, user.OidcId, user.TelegramId, user.LinuxDOId,
		user.WeChatId, user.GetSetting().UnvouchedGitHub)
}

// Deprecated: 旧版面板访问令牌，仅在升级后的过渡期内使用；删除 users.access_token 列时一并移除。
func (user *User) GetAccessToken() string {
	if user.AccessToken == nil {
		return ""
	}
	return *user.AccessToken
}

// Deprecated: 旧版面板访问令牌，仅在升级后的过渡期内使用；删除 users.access_token 列时一并移除。
func (user *User) SetAccessToken(token string) {
	user.AccessToken = &token
}

// UpdateUserLegacyAccessToken rotates the pre-scope users.access_token PAT the
// BFF still mints, without writing a stale user snapshot back over concurrently updated fields.
func UpdateUserLegacyAccessToken(id int, token string) error {
	if id == 0 {
		return errors.New("id is empty")
	}
	result := DB.Model(&User{}).Where("id = ?", id).Updates(map[string]any{
		"access_token": token, "access_token_created_at": common.GetTimestamp(),
	})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// RevokeUserAccessToken returns the generation actually revoked under the row lock.
//
// Deprecated: 旧版面板访问令牌，仅在升级后的过渡期内使用；删除 users.access_token 列时一并移除。
func RevokeUserAccessToken(id int) (string, error) {
	var tokenRef string
	err := DB.Transaction(func(tx *gorm.DB) error {
		var user User
		if err := lockForUpdate(tx).Select("id", "access_token").First(&user, id).Error; err != nil {
			return err
		}
		tokenRef = AccessTokenFingerprint(user.GetAccessToken())
		if tokenRef == "" {
			return nil
		}
		return tx.Model(&User{}).Where("id = ?", id).Updates(map[string]any{"access_token": nil, "access_token_created_at": nil}).Error
	})
	return tokenRef, err
}

func (user *User) GetSetting() types.UserSetting {
	setting := types.UserSetting{}
	if user.Setting != "" {
		err := common.Unmarshal([]byte(user.Setting), &setting)
		if err != nil {
			common.SysLog(common.LogText("failed to unmarshal setting: %s", err.Error()))
		}
	}
	return setting
}

// AccountHolderSetting is the setting JSON shown to the account holder. The
// free-model block is a shadow ban, so it must read like ordinary throttling.
func (user *User) AccountHolderSetting() string {
	setting := user.GetSetting()
	if !setting.BlockFreeWhenNoQuota {
		return user.Setting
	}
	setting.BlockFreeWhenNoQuota = false
	settingBytes, err := common.Marshal(setting)
	if err != nil {
		return ""
	}
	return string(settingBytes)
}

func (user *User) SetSetting(setting types.UserSetting) {
	settingBytes, err := common.Marshal(setting)
	if err != nil {
		common.SysLog(common.LogText("failed to marshal setting: %s", err.Error()))
		return
	}
	user.Setting = string(settingBytes)
}

func UpdateUserSetting(userId int, setting types.UserSetting) error {
	if userId == 0 {
		return errors.New("id is empty")
	}
	settingBytes, err := common.Marshal(setting)
	if err != nil {
		return err
	}
	settingValue := string(settingBytes)
	if err = DB.Model(&User{}).Where("id = ?", userId).Update("setting", settingValue).Error; err != nil {
		return err
	}
	return PublishUserAuthCache(userId)
}

// userBindColumns 允许通过 UpdateUserBindColumn 更新的第三方账号绑定列白名单。
// 列名只可能来自代码内部的 provider 实现，白名单是防御纵深，不依赖调用方自律。
var userBindColumns = map[string]bool{
	"github_id":   true,
	"discord_id":  true,
	"google_id":   true,
	"oidc_id":     true,
	"linux_do_id": true,
	"wechat_id":   true,
}

// UpdateUserBindColumn 第三方账号绑定字段的专用更新。
// 绑定操作必须只写绑定列：若改为“读取完整用户 → 改一个字段 → 整体更新”，
// 读快照期间并发发生的封禁、降权或分组变更会被旧快照覆盖恢复。
// 角色、状态、分组只允许通过各自带锁/CAS 的专用方法修改。
func UpdateUserBindColumn(userId int, column string, value string) error {
	if userId <= 0 {
		return errors.New("id is empty")
	}
	if !userBindColumns[column] {
		return fmt.Errorf("invalid user bind column: %s", column)
	}
	return DB.Model(&User{}).Where("id = ?", userId).Update(column, value).Error
}

// 根据用户角色生成默认的边栏配置
func generateDefaultSidebarConfigForRole(userRole int) string {
	defaultConfig := map[string]any{}

	// 聊天区域 - 所有用户都可以访问
	defaultConfig["chat"] = map[string]any{
		"enabled":    true,
		"playground": true,
		"chat":       true,
	}

	// 控制台区域 - 所有用户都可以访问
	defaultConfig["console"] = map[string]any{
		"enabled":    true,
		"detail":     true,
		"token":      true,
		"log":        true,
		"midjourney": true,
		"task":       true,
	}

	// 个人中心区域 - 所有用户都可以访问
	defaultConfig["personal"] = map[string]any{
		"enabled":  true,
		"topup":    true,
		"personal": true,
	}

	// 管理员区域 - 根据角色决定
	if userRole == common.RoleModUser {
		// 版主只读：仅用户与渠道诊断，其余管理项关闭
		defaultConfig["admin"] = map[string]interface{}{
			"enabled":    true,
			"channel":    true,
			"models":     false,
			"redemption": false,
			"user":       true,
			"setting":    false,
		}
	} else if userRole == common.RoleAdminUser {
		// 管理员可以访问管理员区域，但不能访问系统设置
		defaultConfig["admin"] = map[string]any{
			"enabled":    true,
			"channel":    true,
			"models":     true,
			"redemption": true,
			"user":       true,
			"setting":    false, // 管理员不能访问系统设置
		}
	} else if userRole == common.RoleRootUser {
		// 超级管理员可以访问所有功能
		defaultConfig["admin"] = map[string]any{
			"enabled":    true,
			"channel":    true,
			"models":     true,
			"redemption": true,
			"user":       true,
			"setting":    true,
		}
	}
	// 普通用户不包含admin区域

	// 转换为JSON字符串
	configBytes, err := common.Marshal(defaultConfig)
	if err != nil {
		common.SysLog("failed to generate default sidebar config: " + err.Error())
		return ""
	}

	return string(configBytes)
}

// CheckUserExistOrDeleted check if user exist or deleted, if not exist, return false, nil, if deleted or exist, return true, nil
func CheckUserExistOrDeleted(username string, email string) (bool, error) {
	var user User

	// err := DB.Unscoped().First(&user, "username = ? or email = ?", username, email).Error
	// check email if empty
	var err error
	email = NormalizeEmail(email)
	if email == "" {
		err = DB.Unscoped().First(&user, "username = ?", username).Error
	} else {
		err = DB.Unscoped().First(&user, "username = ? or LOWER(email) = ?", username, email).Error
	}
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// not exist, return false, nil
			return false, nil
		}
		// other error, return false, err
		return false, err
	}
	// exist, return true, nil
	return true, nil
}

func NormalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// CountUsersByRegisterIp includes soft-deleted users so register/delete/re-register cycles still count.
// Matches on the keyed marker, not the address: the address is cleared after 30 days while the
// marker stays, so the cap still sees the whole history. An empty ip never matches (see
// common.RegisterIpHash), which is why callers must treat "unknown address" as "no cap".
func CountUsersByRegisterIp(ip string) (int64, error) {
	hash := common.RegisterIpHash(ip)
	if hash == "" {
		return 0, nil
	}
	var count int64
	err := DB.Unscoped().Model(&User{}).Where("register_ip_hash = ?", hash).Count(&count).Error
	return count, err
}

// HasEarlierUserWithRegisterIpHash reports whether an older account (incl. soft-deleted) shares this
// register IP marker. The first account per IP stays reward-eligible; later siblings are not.
// Takes the stored marker rather than the address: retention blanks register_ip after 30 days, so
// deriving the marker from the address would silently stop matching on every older account.
func HasEarlierUserWithRegisterIpHash(hash string, userId int) (bool, error) {
	if hash == "" {
		return false, nil
	}
	var count int64
	err := DB.Unscoped().Model(&User{}).Where("register_ip_hash = ? AND id < ?", hash, userId).Count(&count).Error
	return count > 0, err
}

// EarlierUsersWithRegisterIpHash lists the older accounts (incl. soft-deleted) sharing this marker.
func EarlierUsersWithRegisterIpHash(hash string, userId int) ([]int, error) {
	if hash == "" {
		return nil, nil
	}
	var ids []int
	err := DB.Unscoped().Model(&User{}).Where("register_ip_hash = ? AND id < ?", hash, userId).Order("id").Limit(50).Pluck("id", &ids).Error
	return ids, err
}

// HasDiscordBotGrant reports whether the Discord bot ever credited this user.
func HasDiscordBotGrant(userId int) (bool, error) {
	var count int64
	err := LOG_DB.Model(&Log{}).
		Where("user_id = ? AND type = ? AND content LIKE ?", userId, LogTypeManage, "%granted quota%to a Discord-linked user%").
		Limit(1).Count(&count).Error
	return count > 0, err
}

func emailQuery(tx *gorm.DB, email string) *gorm.DB {
	if tx == nil {
		tx = DB
	}
	return tx.Unscoped().Model(&User{}).Where("LOWER(email) = ?", NormalizeEmail(email))
}

func CountUsersByEmail(email string) (int64, error) {
	email = NormalizeEmail(email)
	if email == "" {
		return 0, nil
	}
	var count int64
	err := emailQuery(DB, email).Count(&count).Error
	return count, err
}

func IsEmailAvailable(email string, excludeUserID int) (bool, error) {
	email = NormalizeEmail(email)
	if email == "" {
		return true, nil
	}
	query := emailQuery(DB, email)
	if excludeUserID > 0 {
		query = query.Where("id <> ?", excludeUserID)
	}
	var count int64
	if err := query.Count(&count).Error; err != nil {
		return false, err
	}
	return count == 0, nil
}

func EnsureEmailAvailable(email string, excludeUserID int) error {
	available, err := IsEmailAvailable(email, excludeUserID)
	if err != nil {
		return err
	}
	if !available {
		return ErrEmailAlreadyTaken
	}
	return nil
}

// withNormalizedEmailLock serializes concurrent writers that target the same
// normalized email inside tx, so a "check then write" sequence cannot be raced
// by two transactions. It must be called inside an active transaction; the lock
// is scoped to that transaction and released on commit/rollback.
//
//   - PostgreSQL: transaction-level advisory lock keyed by the normalized email.
//   - MySQL (default REPEATABLE READ): a locking read that takes a next-key/gap
//     lock on the email index, blocking concurrent inserts of the same value.
//   - SQLite: no explicit lock; the single-writer model already serializes the
//     write, so a racing second write fails instead of duplicating.
//
// An empty email is allowed to repeat and needs no serialization.
func withNormalizedEmailLock(tx *gorm.DB, email string, fn func(tx *gorm.DB) error) error {
	if err := lockNormalizedEmail(tx, email); err != nil {
		return err
	}
	return fn(tx)
}

func lockNormalizedEmail(tx *gorm.DB, email string) error {
	email = NormalizeEmail(email)
	if email == "" {
		return nil
	}
	switch {
	case common.UsingMainDatabase(common.DatabaseTypePostgreSQL):
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtext(?))", email).Error; err != nil {
			return err
		}
	case common.UsingMainDatabase(common.DatabaseTypeMySQL):
		var ids []int
		if err := tx.Raw("SELECT id FROM users WHERE email = ? FOR UPDATE", email).Scan(&ids).Error; err != nil {
			return err
		}
	}
	return nil
}

func GetMaxUserId() int {
	var user User
	DB.Unscoped().Last(&user)
	return user.Id
}

func GetAllUsers(pageInfo *common.PageInfo, sortOptions ...UserSortOptions) (users []*User, total int64, err error) {
	// Start transaction
	tx := DB.Begin()
	if tx.Error != nil {
		return nil, 0, tx.Error
	}
	defer func() {
		if r := recover(); r != nil {
			tx.Rollback()
		}
	}()

	// Get total count within transaction
	err = tx.Unscoped().Model(&User{}).Count(&total).Error
	if err != nil {
		tx.Rollback()
		return nil, 0, err
	}

	// Get paginated users within same transaction
	order := resolveUserSortOptions(sortOptions)
	err = order.Apply(tx.Unscoped()).Limit(pageInfo.GetPageSize()).Offset(pageInfo.GetStartIdx()).Omit("password", "access_token").Find(&users).Error
	if err != nil {
		tx.Rollback()
		return nil, 0, err
	}

	// Commit transaction
	if err = tx.Commit().Error; err != nil {
		return nil, 0, err
	}

	return users, total, nil
}

func SearchUsers(keyword string, group string, role *int, status *int, negativeQuota bool, consentEnforced bool, startIdx int, num int, sortOptions ...UserSortOptions) ([]*User, int64, error) {
	var users []*User
	var total int64
	var err error

	// 开始事务
	tx := DB.Begin()
	if tx.Error != nil {
		return nil, 0, tx.Error
	}
	defer func() {
		if r := recover(); r != nil {
			tx.Rollback()
		}
	}()

	// 构建基础查询
	query := tx.Unscoped().Model(&User{})

	// 构建搜索条件
	likeCondition := "username LIKE ? OR email LIKE ? OR display_name LIKE ? OR github_id LIKE ? OR discord_id LIKE ? OR google_id LIKE ? OR oidc_id LIKE ? OR wechat_id LIKE ? OR telegram_id LIKE ? OR linux_do_id LIKE ?"
	likeArgs := []interface{}{"%" + keyword + "%", "%" + keyword + "%", "%" + keyword + "%", "%" + keyword + "%", "%" + keyword + "%", "%" + keyword + "%", "%" + keyword + "%", "%" + keyword + "%", "%" + keyword + "%", "%" + keyword + "%"}

	// 尝试将关键字转换为整数ID
	keywordInt, err := strconv.Atoi(keyword)
	if err == nil {
		// 如果是数字，同时搜索ID和其他字段
		likeCondition = "id = ? OR " + likeCondition
		likeArgs = append([]any{keywordInt}, likeArgs...)
	}

	query = query.Where("("+likeCondition+")", likeArgs...)
	if group != "" {
		query = query.Where(commonGroupCol+" = ?", group)
	}
	if role != nil {
		query = query.Where("role = ?", *role)
	}
	if status != nil {
		if *status == -1 {
			query = query.Where("deleted_at IS NOT NULL")
		} else {
			query = query.Where("deleted_at IS NULL").Where("status = ?", *status)
		}
	}
	if negativeQuota {
		query = query.Where("quota < 0")
	}
	if consentEnforced {
		query = query.Where("setting LIKE ?", `%"consent_enforced":true%`)
	}

	// 获取总数
	err = query.Count(&total).Error
	if err != nil {
		tx.Rollback()
		return nil, 0, err
	}

	// 获取分页数据
	order := resolveUserSortOptions(sortOptions)
	err = order.Apply(query.Omit("password", "access_token")).Limit(num).Offset(startIdx).Find(&users).Error
	if err != nil {
		tx.Rollback()
		return nil, 0, err
	}

	// 提交事务
	if err = tx.Commit().Error; err != nil {
		return nil, 0, err
	}

	return users, total, nil
}

func GetUserById(id int, selectAll bool) (*User, error) {
	if id == 0 {
		return nil, errors.New("id is empty")
	}
	user := User{Id: id}
	var err error = nil
	if selectAll {
		err = DB.First(&user, "id = ?", id).Error
	} else {
		err = DB.Omit("password", "access_token").First(&user, "id = ?", id).Error
	}
	return &user, err
}

// UserHasPassword reports whether the user has a local password set, without
// pulling the hash into memory.
func UserHasPassword(id int) (bool, error) {
	if id == 0 {
		return false, errors.New("id is empty")
	}
	var password string
	err := DB.Model(&User{}).Select("password").Where("id = ?", id).Scan(&password).Error
	if err != nil {
		return false, err
	}
	return password != "", nil
}

// GetSelfUserById reads dashboard profile data and password existence in one
// query. The password hash and management access token are never selected.
func GetSelfUserById(id int) (*User, error) {
	if id == 0 {
		return nil, errors.New("id is empty")
	}
	var profile struct {
		User
		HasPassword bool `gorm:"column:has_password"`
	}
	err := DB.Model(&User{}).Select([]string{
		"id", "username", "display_name", "role", "status", "email",
		"github_id", "discord_id", "google_id", "oidc_id", "wechat_id", "telegram_id",
		"group", "quota", "used_quota", "request_count", "aff_code", "aff_count",
		"aff_quota", "aff_history", "inviter_id", "linux_do_id", "setting",
		"stripe_customer", "creem_customer", "referral_commission_percent", "topup_bonus_percent",
		"created_at", "last_login_at", "register_ip", "auth_version",
		"CASE WHEN password <> '' THEN 1 ELSE 0 END AS has_password",
	}).First(&profile, "id = ?", id).Error
	profile.User.HasPassword = profile.HasPassword
	return &profile.User, err
}

func GetUserIdByAffCode(affCode string) (int, error) {
	if affCode == "" {
		return 0, errors.New("affCode is empty")
	}
	var user User
	err := DB.Select("id").First(&user, "aff_code = ?", affCode).Error
	return user.Id, err
}

// DeleteUserById soft-deletes a user and returns how many scoped access tokens
// were deleted with it.
func DeleteUserById(id int) (int64, error) {
	if id == 0 {
		return 0, errors.New("id is empty")
	}
	user := User{Id: id}
	return user.Delete()
}

// HardDeleteUserById permanently deletes a user and returns how many scoped
// access tokens were deleted with it.
func HardDeleteUserById(id int) (int64, error) {
	if id == 0 {
		return 0, errors.New("id is empty")
	}
	user := User{Id: id}
	return user.HardDelete()
}

func GetUserByIdUnscoped(id int) (*User, error) {
	if id == 0 {
		return nil, errors.New("id is empty")
	}
	user := User{Id: id}
	err := DB.Unscoped().First(&user, "id = ?", id).Error
	return &user, err
}

func inviteUser(inviterId int) error {
	result := DB.Model(&User{}).Where("id = ?", inviterId).Updates(map[string]any{
		"aff_count":   gorm.Expr("aff_count + ?", 1),
		"aff_quota":   gorm.Expr("aff_quota + ?", common.QuotaForInviter),
		"aff_history": gorm.Expr("aff_history + ?", common.QuotaForInviter),
	})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// CreditReferralCommission credits the inviter with a commission when the referred user recharges
// This implements payment-based referral rewards instead of instant registration bonuses
func CreditReferralCommission(userId int, rechargeAmount float64, paymentMethod string, topUpId int) error {
	if !common.ReferralCommissionEnabled || rechargeAmount <= 0 {
		return nil
	}

	user, err := GetUserById(userId, true)
	if err != nil || user.InviterId == 0 {
		return err
	}

	// Per-inviter rate override: use inviter's custom rate if set, otherwise fall back to global
	inviter, err := GetUserById(user.InviterId, true)
	if err != nil {
		return err
	}

	rate := common.ReferralCommissionPercent
	if inviter.ReferralCommissionPercent != nil {
		rate = *inviter.ReferralCommissionPercent
	}
	if rate <= 0 || rate > 100 {
		return nil
	}

	commission := int(rechargeAmount * (rate / 100) * common.QuotaPerUnit)
	if commission <= 0 {
		return nil
	}

	// Wrap count check, commission insert, and quota update in a single transaction
	// to prevent race conditions from concurrent recharges
	credited := false
	err = DB.Transaction(func(tx *gorm.DB) error {
		// Check max commission count within the transaction
		if common.ReferralCommissionMaxRecharges > 0 {
			var count int64
			if err := tx.Model(&ReferralCommission{}).Where("invitee_id = ?", userId).Count(&count).Error; err != nil {
				return err
			}
			if int(count) >= common.ReferralCommissionMaxRecharges {
				return nil
			}
		}

		// Idempotency: skip if this topup already credited a commission for this invitee
		var existing int64
		if err := tx.Model(&ReferralCommission{}).Where("invitee_id = ? AND top_up_id = ? AND payment_method = ?", userId, topUpId, paymentMethod).Count(&existing).Error; err != nil {
			return err
		}
		if existing > 0 {
			return nil
		}

		// First commission ever from this invitee => a newly-counted invited user.
		// aff_count is otherwise only bumped by the legacy instant-bonus path, so
		// payment-based referrals never incremented it (invitee count stuck at 0).
		var priorFromInvitee int64
		if err := tx.Model(&ReferralCommission{}).Where("invitee_id = ?", userId).Count(&priorFromInvitee).Error; err != nil {
			return err
		}

		// Record commission event for full audit trail
		if err := tx.Create(&ReferralCommission{
			InviterId:       user.InviterId,
			InviteeId:       userId,
			TopUpId:         topUpId,
			RechargeAmount:  rechargeAmount,
			CommissionQuota: commission,
			CommissionRate:  rate,
			PaymentMethod:   paymentMethod,
		}).Error; err != nil {
			return err
		}

		// Atomically update inviter's aff_quota (+ aff_count on first credit)
		inviterUpdates := map[string]interface{}{
			"aff_quota":   gorm.Expr("aff_quota + ?", commission),
			"aff_history": gorm.Expr("aff_history + ?", commission),
		}
		if priorFromInvitee == 0 {
			inviterUpdates["aff_count"] = gorm.Expr("aff_count + ?", 1)
		}
		if err := tx.Model(&User{}).Where("id = ?", user.InviterId).Updates(inviterUpdates).Error; err != nil {
			return err
		}

		credited = true
		return nil
	})

	if err != nil {
		return err
	}

	if credited {
		RecordLog(user.InviterId, LogTypeSystem, common.NewMessage("Referral commission for invited user top-up: ${{commission}} ({{rate}}% of ${{amount}})", map[string]any{"commission": fmt.Sprintf("%.2f", float64(commission)/common.QuotaPerUnit), "rate": fmt.Sprintf("%.1f", rate), "amount": fmt.Sprintf("%.2f", rechargeAmount)}))
	}
	return nil
}

func (user *User) TransferAffQuotaToQuota(quota int) error {
	// 检查quota是否小于最小额度
	if float64(quota) < common.QuotaPerUnit {
		return fmt.Errorf("minimum transfer quota is %s", logger.LogQuota(common.QuotaFromFloat(common.QuotaPerUnit)))
	}

	// 开始数据库事务
	tx := DB.Begin()
	if tx.Error != nil {
		return tx.Error
	}
	defer tx.Rollback() // 确保在函数退出时事务能回滚

	// 加锁查询用户以确保数据一致性
	err := lockForUpdate(tx).First(user, user.Id).Error
	if err != nil {
		return err
	}

	// 再次检查用户的AffQuota是否足够
	if user.AffQuota < quota {
		return errors.New("insufficient invitation quota")
	}

	// 更新用户额度
	user.AffQuota -= quota
	user.Quota += quota

	// 保存用户状态
	if err := tx.Save(user).Error; err != nil {
		return err
	}

	// 提交事务
	if err := tx.Commit().Error; err != nil {
		return err
	}
	rearmWalletQuotaReminderIfRecovered(user.Id)
	return nil
}

// ErrInsufficientQuota signals the sender's balance is below the transfer amount.
var ErrInsufficientQuota = errors.New("insufficient quota")

// TransferQuotaBetweenUsers moves quota from one user to another in a single
// locked transaction. Both rows are locked FOR UPDATE (ascending id to avoid
// deadlocks) and the sender's balance is re-checked under the lock, so
// concurrent transfers cannot overspend. Returns the sender's balance after the
// transfer. ErrInsufficientQuota is returned (no mutation) when the sender lacks
// the funds.
func TransferQuotaBetweenUsers(fromId, toId, quota int) (fromBalanceAfter int, err error) {
	if quota <= 0 {
		return 0, errors.New("transfer quota must be positive")
	}
	if fromId == toId {
		return 0, errors.New("cannot transfer to self")
	}

	tx := DB.Begin()
	if tx.Error != nil {
		return 0, tx.Error
	}
	defer tx.Rollback()

	// Lock in ascending id order so two opposing transfers never deadlock.
	firstId, secondId := fromId, toId
	if firstId > secondId {
		firstId, secondId = secondId, firstId
	}
	var a, b User
	if err = lockForUpdate(tx).First(&a, firstId).Error; err != nil {
		return 0, err
	}
	if err = lockForUpdate(tx).First(&b, secondId).Error; err != nil {
		return 0, err
	}

	fromUser, toUser := &a, &b
	if fromUser.Id != fromId {
		fromUser, toUser = &b, &a
	}

	if fromUser.Quota < quota {
		return 0, ErrInsufficientQuota
	}

	fromUser.Quota -= quota
	toUser.Quota += quota
	if err = tx.Save(fromUser).Error; err != nil {
		return 0, err
	}
	if err = tx.Save(toUser).Error; err != nil {
		return 0, err
	}
	if err = tx.Commit().Error; err != nil {
		return 0, err
	}

	gopool.Go(func() {
		if e := cacheDecrUserQuota(fromId, int64(quota)); e != nil {
			common.SysLog("failed to decrease sender quota cache: " + e.Error())
		}
	})
	gopool.Go(func() {
		if e := cacheIncrUserQuota(toId, int64(quota)); e != nil {
			common.SysLog("failed to increase receiver quota cache: " + e.Error())
		}
	})
	clearFreeBlockOnGrant(toId)

	return fromUser.Quota, nil
}

func (user *User) prepareForInsert(tx *gorm.DB) error {
	user.Email = NormalizeEmail(user.Email)
	if err := ensureEmailAvailableWithTx(tx, user.Email, 0); err != nil {
		return err
	}
	if user.Password == "" {
		return nil
	}
	var err error
	user.Password, err = common.HashAccountPassword(user.Password)
	return err
}

// BindEmailToUser atomically checks email availability and assigns it to the
// user, serializing concurrent binds of the same email so two accounts cannot
// end up sharing one address. The email is normalized before check and store.
func BindEmailToUser(user *User, email string) error {
	email = NormalizeEmail(email)
	if err := DB.Transaction(func(tx *gorm.DB) error {
		return withNormalizedEmailLock(tx, email, func(tx *gorm.DB) error {
			if err := ensureEmailAvailableWithTx(tx, email, user.Id); err != nil {
				return err
			}
			user.Email = email
			return user.UpdateWithTx(tx, false)
		})
	}); err != nil {
		return err
	}
	return updateUserCache(*user)
}

func ensureEmailAvailableWithTx(tx *gorm.DB, email string, excludeUserID int) error {
	email = NormalizeEmail(email)
	if email == "" {
		return nil
	}
	query := emailQuery(tx, email)
	if excludeUserID > 0 {
		query = query.Where("id <> ?", excludeUserID)
	}
	var count int64
	if err := query.Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return ErrEmailAlreadyTaken
	}
	return nil
}

func (user *User) Insert(inviterId int) error {
	if err := DB.Transaction(func(tx *gorm.DB) error {
		return withNormalizedEmailLock(tx, user.Email, func(tx *gorm.DB) error {
			if err := user.prepareForInsert(tx); err != nil {
				return err
			}
			user.Quota = common.QuotaForNewUser
			user.AffCode = common.GetRandomString(4)

			// 初始化用户设置，包括默认的边栏配置
			if user.Setting == "" {
				defaultSetting := types.UserSetting{}
				// 这里暂时不设置SidebarModules，因为需要在用户创建后根据角色设置
				user.SetSetting(defaultSetting)
			}

			return tx.Create(user).Error
		})
	}); err != nil {
		return err
	}

	user.finishInsert(inviterId)
	return nil
}

func (user *User) finishInsert(inviterId int) {
	// 用户创建成功后，根据角色初始化边栏配置
	// 需要重新获取用户以确保有正确的ID和Role
	var createdUser User
	if err := DB.Where("username = ?", user.Username).First(&createdUser).Error; err == nil {
		// 生成基于角色的默认边栏配置
		defaultSidebarConfig := generateDefaultSidebarConfigForRole(createdUser.Role)
		if defaultSidebarConfig != "" {
			currentSetting := createdUser.GetSetting()
			currentSetting.SidebarModules = defaultSidebarConfig
			createdUser.SetSetting(currentSetting)
			createdUser.Update(false)
			common.SysLog(fmt.Sprintf("initialized sidebar config for new user %s (role: %d)", createdUser.Username, createdUser.Role))
		}
	}

	if common.QuotaForNewUser > 0 {
		RecordLog(user.Id, LogTypeSystem, common.NewMessage("New user sign-up bonus {{quota}}", map[string]any{"quota": logger.FormatQuota(common.QuotaForNewUser)}))
	}
	if inviterId != 0 && operation_setting.IsPaymentComplianceConfirmed() {
		if common.QuotaForInvitee > 0 {
			_ = IncreaseUserQuota(user.Id, common.QuotaForInvitee, true)
			RecordLog(user.Id, LogTypeSystem, common.NewMessage("Invitation code bonus {{quota}}", map[string]any{"quota": logger.FormatQuota(common.QuotaForInvitee)}))
		}
		if common.QuotaForInviter > 0 {
			//_ = IncreaseUserQuota(inviterId, common.QuotaForInviter)
			RecordLog(inviterId, LogTypeSystem, common.NewMessage("Bonus for inviting a user {{quota}}", map[string]any{"quota": logger.FormatQuota(common.QuotaForInviter)}))
			_ = inviteUser(inviterId)
		}
	}
}

func (user *User) FinishInsert(inviterId int) {
	user.finishInsert(inviterId)
}

// InsertWithTx inserts a new user within an existing transaction.
// This is used for OAuth registration where user creation and binding need to be atomic.
// Post-creation tasks (sidebar config, logs, inviter rewards) are handled after the transaction commits.
func (user *User) InsertWithTx(tx *gorm.DB, inviterId int) error {
	return withNormalizedEmailLock(tx, user.Email, func(tx *gorm.DB) error {
		if err := user.prepareForInsert(tx); err != nil {
			return err
		}
		user.Quota = common.QuotaForNewUser
		user.AffCode = common.GetRandomString(4)
		user.InviterId = inviterId

		// 初始化用户设置
		if user.Setting == "" {
			defaultSetting := types.UserSetting{}
			user.SetSetting(defaultSetting)
		}

		return tx.Create(user).Error
	})
}

// FinalizeOAuthUserCreation performs post-transaction tasks for OAuth user creation.
// This should be called after the transaction commits successfully.
func (user *User) FinalizeOAuthUserCreation(inviterId int) {
	// 用户创建成功后，根据角色初始化边栏配置
	var createdUser User
	if err := DB.Where("id = ?", user.Id).First(&createdUser).Error; err == nil {
		defaultSidebarConfig := generateDefaultSidebarConfigForRole(createdUser.Role)
		if defaultSidebarConfig != "" {
			currentSetting := createdUser.GetSetting()
			currentSetting.SidebarModules = defaultSidebarConfig
			createdUser.SetSetting(currentSetting)
			createdUser.Update(false)
			common.SysLog(fmt.Sprintf("initialized sidebar config for new user %s (role: %d)", createdUser.Username, createdUser.Role))
		}
	}

	if common.QuotaForNewUser > 0 {
		RecordLog(user.Id, LogTypeSystem, common.NewMessage("New user sign-up bonus {{quota}}", map[string]any{"quota": logger.FormatQuota(common.QuotaForNewUser)}))
	}
	if inviterId != 0 && operation_setting.IsPaymentComplianceConfirmed() {
		if common.QuotaForInvitee > 0 {
			_ = IncreaseUserQuota(user.Id, common.QuotaForInvitee, true)
			RecordLog(user.Id, LogTypeSystem, common.NewMessage("Invitation code bonus {{quota}}", map[string]any{"quota": logger.FormatQuota(common.QuotaForInvitee)}))
		}
		if common.QuotaForInviter > 0 {
			RecordLog(inviterId, LogTypeSystem, common.NewMessage("Bonus for inviting a user {{quota}}", map[string]any{"quota": logger.FormatQuota(common.QuotaForInviter)}))
			_ = inviteUser(inviterId)
		}
	}
}

func (user *User) Update(updatePassword bool) error {
	var previousAuthVersion int64
	if err := DB.Model(&User{}).Where("id = ?", user.Id).Select("auth_version").Find(&previousAuthVersion).Error; err != nil {
		return err
	}
	if err := DB.Transaction(func(tx *gorm.DB) error {
		return user.UpdateWithTx(tx, updatePassword)
	}); err != nil {
		return err
	}
	// Revoke even when the cache write fails, or a password change made while Redis is
	// down leaves the old sessions alive.
	cacheErr := updateUserCache(*user)
	if user.AuthVersion > previousAuthVersion {
		if _, err := RevokeAllUserSessions(user.Id, "user_security_changed"); err != nil {
			return err
		}
	}
	return cacheErr
}

func (user *User) UpdateWithTx(tx *gorm.DB, updatePassword bool) error {
	var err error
	if updatePassword {
		user.Password, err = common.HashAccountPassword(user.Password)
		if err != nil {
			return err
		}
	}
	newUser := *user
	current := User{}
	if err = tx.First(&current, user.Id).Error; err != nil {
		return err
	}
	// Updates(struct) ignores zero values. Match that behavior when deciding
	// whether this request actually changes authentication-sensitive state;
	// partial self-profile updates intentionally leave role/status/group empty.
	authChanged := (updatePassword && current.Password != newUser.Password) ||
		(newUser.Role != 0 && current.Role != newUser.Role) ||
		(newUser.Status != 0 && current.Status != newUser.Status) ||
		(newUser.Group != "" && current.Group != newUser.Group)
	if authChanged {
		newUser.AuthVersion, err = IncrementUserAuthVersionWithTx(tx, user.Id)
		if err != nil {
			return err
		}
	}
	if err = tx.Model(&current).Omit(
		"access_token",
		// GetUser hands moderators the whole model.User including register_ip, so a
		// plain admin save round-trips it back. Without these two an edit can rewrite
		// the address with a stale value, or blank the marker the abuse caps run on.
		"register_ip",
		"register_ip_hash",
		// Only the user's own declaration writes these, never a round-tripped admin save.
		"customer_type",
		"customer_type_at",
		"signup_source",
		"signup_landing",
		"quota",
		"used_quota",
		"request_count",
		"aff_count",
		"aff_quota",
		"aff_history",
		"auth_version",
	).Updates(newUser).Error; err != nil {
		return err
	}
	return tx.First(user, user.Id).Error
}

func (user *User) Edit(updatePassword bool) error {
	var previousAuthVersion int64
	if err := DB.Model(&User{}).Where("id = ?", user.Id).Select("auth_version").Find(&previousAuthVersion).Error; err != nil {
		return err
	}
	if err := DB.Transaction(func(tx *gorm.DB) error {
		return user.EditWithTx(tx, updatePassword)
	}); err != nil {
		return err
	}
	// Revoke even when the cache write fails, or a password change made while Redis is
	// down leaves the old sessions alive.
	cacheErr := updateUserCache(*user)
	if user.AuthVersion > previousAuthVersion {
		if _, err := RevokeAllUserSessions(user.Id, "user_security_changed"); err != nil {
			return err
		}
	}
	return cacheErr
}

func (user *User) EditWithTx(tx *gorm.DB, updatePassword bool) error {
	var err error
	if updatePassword {
		user.Password, err = common.HashAccountPassword(user.Password)
		if err != nil {
			return err
		}
	}

	newUser := *user
	updates := map[string]any{
		"username":     newUser.Username,
		"display_name": newUser.DisplayName,
		"group":        newUser.Group,
		"remark":       newUser.Remark,
		// nil clears the column so the inviter falls back to the global rate.
		// A map is used instead of struct Updates precisely so that nil writes
		// NULL rather than being skipped.
		"referral_commission_percent": newUser.ReferralCommissionPercent,
		"topup_bonus_percent":         newUser.TopUpBonusPercent,
	}
	if updatePassword {
		updates["password"] = newUser.Password
	}

	current := User{}
	if err = tx.First(&current, user.Id).Error; err != nil {
		return err
	}
	authChanged := (updatePassword && current.Password != newUser.Password) || current.Group != newUser.Group
	if authChanged {
		newUser.AuthVersion, err = IncrementUserAuthVersionWithTx(tx, user.Id)
		if err != nil {
			return err
		}
	}
	if err = tx.Model(&current).Updates(updates).Error; err != nil {
		return err
	}
	return tx.First(user, user.Id).Error
}

func (user *User) ClearBinding(bindingType string) error {
	if user.Id == 0 {
		return errors.New("user id is empty")
	}

	bindingColumnMap := map[string]string{
		"email":    "email",
		"github":   "github_id",
		"discord":  "discord_id",
		"google":   "google_id",
		"oidc":     "oidc_id",
		"wechat":   "wechat_id",
		"telegram": "telegram_id",
		"linuxdo":  "linux_do_id",
	}

	column, ok := bindingColumnMap[bindingType]
	if !ok {
		return errors.New("invalid binding type")
	}

	if err := DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&User{}).Where("id = ?", user.Id).Update(column, "").Error; err != nil {
			return err
		}
		// The Discord bot grants the free-model discount by user id and can only
		// reach the account currently bound. Unbinding here would strand the
		// discount on this row forever, and rebinding to a fresh account would
		// mint another one.
		if bindingType == "discord" {
			s := user.GetSetting()
			if s.FreeRateLimitWindowPct > 0 {
				s.FreeRateLimitWindowPct = 0
				settingBytes, err := common.Marshal(s)
				if err != nil {
					return err
				}
				if err := tx.Model(&User{}).Where("id = ?", user.Id).
					Update("setting", string(settingBytes)).Error; err != nil {
					return err
				}
			}
		}
		if bindingType == ExternalIdentityProviderTelegram {
			return ReleaseExternalIdentityWithTx(tx, ExternalIdentityProviderTelegram, user.Id)
		}
		return nil
	}); err != nil {
		return err
	}

	if err := DB.Where("id = ?", user.Id).First(user).Error; err != nil {
		return err
	}

	return updateUserCache(*user)
}

func (user *User) Delete() (int64, error) {
	return user.delete(nil)
}

func DeleteUserForSession(identity AuthSessionIdentity) (int64, error) {
	user := User{Id: identity.UserID}
	return user.delete(&identity)
}

func (user *User) delete(identity *AuthSessionIdentity) (int64, error) {
	if user.Id == 0 {
		return 0, errors.New("id is empty")
	}
	var nextAuthVersion int64
	var revokedAccessTokens int64
	if err := DB.Transaction(func(tx *gorm.DB) error {
		if identity != nil {
			if err := ValidateAuthSessionWithTx(tx, *identity); err != nil {
				return err
			}
			var role int
			if err := tx.Model(&User{}).Where("id = ?", user.Id).Select("role").Scan(&role).Error; err != nil {
				return err
			}
			if role == common.RoleRootUser {
				return ErrCannotDeleteRootUser
			}
		}
		var err error
		nextAuthVersion, err = IncrementUserAuthVersionWithTx(tx, user.Id)
		if err != nil {
			return err
		}
		revokedAccessTokens, err = DeleteUserAccessTokensWithTx(tx, user.Id)
		if err != nil {
			return err
		}
		return tx.Delete(user).Error
	}); err != nil {
		return 0, err
	}
	if err := publishCommittedUserAuthVersion(user.Id, nextAuthVersion); err != nil {
		common.SysError(common.LogText("failed to publish auth tombstone after deleting user %d: %v", user.Id, err))
	}
	if _, err := RevokeAllUserSessions(user.Id, "user_deleted"); err != nil {
		return revokedAccessTokens, err
	}
	if err := invalidateUserCache(user.Id); err != nil {
		common.SysError(common.LogText("failed to invalidate user cache after deleting user %d: %v", user.Id, err))
	}
	return revokedAccessTokens, nil
}

func (user *User) HardDelete() (int64, error) {
	if user.Id == 0 {
		return 0, errors.New("id is empty")
	}
	var tokens []Token
	var deletedAuthVersion int64
	var revokedAccessTokens int64
	err := DB.Transaction(func(tx *gorm.DB) error {
		var err error
		deletedAuthVersion, err = IncrementUserAuthVersionWithTx(tx, user.Id)
		if err != nil {
			return err
		}
		revokedAccessTokens, err = DeleteUserAccessTokensWithTx(tx, user.Id)
		if err != nil {
			return err
		}
		if common.RedisEnabled {
			if err := tx.Unscoped().Select("id", "key_hash", "key_enc").Where("user_id = ?", user.Id).Find(&tokens).Error; err != nil {
				return err
			}
		}
		if err := deleteUserAuthenticationData(tx, user.Id); err != nil {
			return err
		}
		return tx.Unscoped().Delete(user).Error
	})
	if err != nil {
		return 0, err
	}
	if err := publishCommittedUserAuthVersion(user.Id, deletedAuthVersion); err != nil {
		common.SysError(common.LogText("failed to publish auth tombstone after hard deleting user %d: %v", user.Id, err))
	}
	if err := invalidateTokensCache(tokens); err != nil {
		common.SysError(common.LogText("failed to invalidate token cache after hard deleting user %d: %v", user.Id, err))
	}
	if err := invalidateUserCache(user.Id); err != nil {
		common.SysError(common.LogText("failed to invalidate user cache after hard deleting user %d: %v", user.Id, err))
	}
	return revokedAccessTokens, nil
}

func deleteUserAuthenticationData(tx *gorm.DB, userId int) error {
	if err := releaseAllExternalIdentitiesWithTx(tx, userId); err != nil {
		return err
	}
	for _, authenticationData := range []any{
		&TwoFABackupCode{},
		&TwoFA{},
		&UserSession{},
		&AuthFlow{},
		&PasskeyCredential{},
		&Token{},
	} {
		if err := tx.Unscoped().Where("user_id = ?", userId).Delete(authenticationData).Error; err != nil {
			return err
		}
	}
	return deleteUserOAuthBindingsByUserId(tx, userId)
}

// ValidateAndFill check password & user status
func (user *User) ValidateAndFill() (err error) {
	// When querying with struct, GORM will only query with non-zero fields,
	// that means if your field's value is 0, '', false or other zero values,
	// it won't be used to build query conditions
	password := user.Password
	username := strings.TrimSpace(user.Username)
	if username == "" || password == "" {
		return ErrUserEmptyCredentials
	}
	// Preserve username lookup semantics; email must identify one exact account.
	err = DB.Where("username = ?", username).First(user).Error
	if errors.Is(err, gorm.ErrRecordNotFound) && strings.Contains(username, "@") {
		user.Email = username
		err = user.FillUserByEmail()
	}
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) || errors.Is(err, ErrEmailNotFound) || errors.Is(err, ErrEmailAmbiguous) {
			return ErrInvalidCredentials
		}
		return fmt.Errorf("%w: %v", ErrDatabase, err)
	}
	if user.Password == "" {
		return ErrInvalidCredentials
	}
	if !common.ValidatePasswordAndHash(password, user.Password) {
		return ErrInvalidCredentials
	}
	// Only a caller who proved the password learns the account is suspended: a
	// wrong password on a suspended account is still just a wrong password.
	if user.Status != common.UserStatusEnabled {
		return ErrUserDisabled
	}
	return nil
}

func (user *User) FillUserById() error {
	if user.Id == 0 {
		return errors.New("id is empty")
	}
	DB.Where(User{Id: user.Id}).First(user)
	return nil
}

func (user *User) FillUserByEmail() error {
	if user.Email == "" {
		return errors.New("email is empty")
	}
	matched, err := GetUniqueUserByEmail(user.Email)
	if err != nil {
		return err
	}
	*user = *matched
	return nil
}

func (user *User) FillUserByGitHubId() error {
	if user.GitHubId == "" {
		return errors.New("GitHub id is empty")
	}
	DB.Where(User{GitHubId: user.GitHubId}).First(user)
	return nil
}

func (user *User) UpdateEmail(newEmail string) error {
	if user.Id == 0 {
		return errors.New("user id is empty")
	}
	return DB.Model(user).Update("email", newEmail).Error
}

func (user *User) FillUserByDiscordId() error {
	if user.DiscordId == "" {
		return errors.New("discord id is empty")
	}
	DB.Where(User{DiscordId: user.DiscordId}).First(user)
	return nil
}

func (user *User) FillUserByGoogleId() error {
	if user.GoogleId == "" {
		return errors.New("google id is empty")
	}
	DB.Where(User{GoogleId: user.GoogleId}).First(user)
	return nil
}

func (user *User) FillUserByOidcId() error {
	if user.OidcId == "" {
		return errors.New("oidc id is empty")
	}
	DB.Where(User{OidcId: user.OidcId}).First(user)
	return nil
}

func (user *User) FillUserByWeChatId() error {
	if user.WeChatId == "" {
		return errors.New("WeChat id is empty")
	}
	DB.Where(User{WeChatId: user.WeChatId}).First(user)
	return nil
}

func (user *User) FillUserByTelegramId() error {
	if user.TelegramId == "" {
		return errors.New("Telegram id is empty")
	}
	err := DB.Where(User{TelegramId: user.TelegramId}).First(user).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return errors.New("this Telegram account is not bound")
	}
	return nil
}

func IsEmailAlreadyTaken(email string) bool {
	count, err := CountUsersByEmail(email)
	return err == nil && count > 0
}

func GetUniqueUserByEmail(email string) (*User, error) {
	email = NormalizeEmail(email)
	if email == "" {
		return nil, ErrEmailNotFound
	}
	var candidates []User
	if err := DB.Where("LOWER(email) = ?", email).Find(&candidates).Error; err != nil {
		return nil, err
	}
	// Compare normalized emails in Go so accent-insensitive database collations
	// (such as MySQL's utf8mb4_0900_ai_ci) cannot match look-alike addresses.
	var matched *User
	for i := range candidates {
		if NormalizeEmail(candidates[i].Email) != email {
			continue
		}
		if matched != nil {
			return nil, ErrEmailAmbiguous
		}
		matched = &candidates[i]
	}
	if matched == nil {
		return nil, ErrEmailNotFound
	}
	return matched, nil
}

// GetUniqueUserForPasswordReset resolves the recipient of a reset mail. It
// prefers the email column, then falls back to an account whose USERNAME is this
// address and that has no email of its own. Registration does not populate the
// email column unless verification is on, so most accounts hold their address
// only as a username and would otherwise have no way back into the account.
//
// The fallback is deliberately confined to reset delivery and never writes: a
// username is unverified, so adopting it as the account's email would let anyone
// register someone else's address and claim it. Accounts that DO have an email
// are excluded, so a username can never divert mail away from a real address.
func GetUniqueUserForPasswordReset(email string) (*User, error) {
	user, err := GetUniqueUserByEmail(email)
	if err == nil || !errors.Is(err, ErrEmailNotFound) {
		return user, err
	}
	normalized := NormalizeEmail(email)
	if normalized == "" {
		return nil, ErrEmailNotFound
	}
	var users []User
	if err := DB.Where("LOWER(username) = ? AND (email IS NULL OR email = ?)", normalized, "").
		Limit(2).Find(&users).Error; err != nil {
		return nil, err
	}
	switch len(users) {
	case 0:
		return nil, ErrEmailNotFound
	case 1:
		return &users[0], nil
	default:
		return nil, ErrEmailAmbiguous
	}
}

func IsWeChatIdAlreadyTaken(wechatId string) bool {
	return DB.Unscoped().Where("wechat_id = ?", wechatId).Find(&User{}).RowsAffected == 1
}

func IsGitHubIdAlreadyTaken(githubId string) bool {
	return DB.Unscoped().Where("github_id = ?", githubId).Find(&User{}).RowsAffected == 1
}

func IsDiscordIdAlreadyTaken(discordId string) bool {
	return DB.Unscoped().Where("discord_id = ?", discordId).Find(&User{}).RowsAffected == 1
}

func IsGoogleIdAlreadyTaken(googleId string) bool {
	return DB.Unscoped().Where("google_id = ?", googleId).Find(&User{}).RowsAffected == 1
}

func IsOidcIdAlreadyTaken(oidcId string) bool {
	return DB.Where("oidc_id = ?", oidcId).Find(&User{}).RowsAffected == 1
}

func IsTelegramIdAlreadyTaken(telegramId string) bool {
	return DB.Unscoped().Where("telegram_id = ?", telegramId).Find(&User{}).RowsAffected == 1
}

func ResetUserPasswordByEmail(email string, password string) error {
	if email == "" || password == "" {
		return errors.New("email address or password is empty")
	}
	// Must resolve the recipient the same way the reset mail did, or an account
	// that holds its address only as a username gets a link that always fails.
	user, err := GetUniqueUserForPasswordReset(email)
	if err != nil {
		return err
	}
	hashedPassword, err := common.HashAccountPassword(password)
	if err != nil {
		return err
	}
	if err = DB.Transaction(func(tx *gorm.DB) error {
		if _, err := IncrementUserAuthVersionWithTx(tx, user.Id); err != nil {
			return err
		}
		return tx.Model(&User{}).Where("id = ?", user.Id).Update("password", hashedPassword).Error
	}); err != nil {
		return err
	}
	if err := PublishUserAuthCache(user.Id); err != nil {
		return err
	}
	_, err = RevokeAllUserSessions(user.Id, "password_reset")
	return err
}

func IsAdmin(userId int) bool {
	if userId == 0 {
		return false
	}
	var user User
	err := DB.Where("id = ?", userId).Select("role").Find(&user).Error
	if err != nil {
		common.SysLog(common.LogText("no such user %s", err.Error()))
		return false
	}
	return user.Role >= common.RoleAdminUser
}

// ValidateAccessToken resolves a legacy plaintext access token. After the
// transition deadline it rejects every value without querying the database.
//
// Deprecated: 旧版面板访问令牌，仅在升级后的过渡期内使用；删除 users.access_token 列时一并移除。
func ValidateAccessToken(token string) (*User, error) {
	if token == "" {
		return nil, nil
	}
	if LegacyAccessTokensRetired(common.GetTimestamp()) {
		return nil, ErrLegacyAccessTokenRetired
	}
	token = strings.Replace(token, "Bearer ", "", 1)
	user := &User{}
	err := DB.Where("access_token = ?", token).First(user).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("%w: %v", ErrDatabase, err)
	}
	return user, nil
}

// GetUserQuota gets quota from Redis first, falls back to DB if needed
func GetUserQuota(id int, fromDB bool) (quota int, err error) {
	if !fromDB && common.RedisEnabled {
		return getUserQuotaCache(id)
	}
	err = DB.Model(&User{}).Where("id = ?", id).Select("quota").Find(&quota).Error
	if err != nil {
		return 0, err
	}

	return quota, nil
}

func GetUserUsedQuota(id int) (quota int, err error) {
	err = DB.Model(&User{}).Where("id = ?", id).Select("used_quota").Find(&quota).Error
	return quota, err
}

func GetUserEmail(id int) (email string, err error) {
	err = DB.Model(&User{}).Where("id = ?", id).Select("email").Find(&email).Error
	return email, err
}

// GetUserGroup gets group from Redis first, falls back to DB if needed
func GetUserGroup(id int, fromDB bool) (group string, err error) {
	defer func() {
		// Update Redis cache asynchronously on successful DB read
		if shouldUpdateRedis(fromDB, err) {
			gopool.Go(func() {
				if err := RefreshUserGroupCache(id); err != nil {
					common.SysLog(common.LogText("failed to update user group cache: %s", err.Error()))
				}
			})
		}
	}()
	if !fromDB && common.RedisEnabled {
		group, err := getUserGroupCache(id)
		if err == nil {
			return group, nil
		}
		// Don't return error - fall through to DB
	}
	fromDB = true
	err = DB.Model(&User{}).Where("id = ?", id).Select(commonGroupCol).Find(&group).Error
	if err != nil {
		return "", err
	}

	return group, nil
}

// GetUserSetting gets setting from Redis first, falls back to DB if needed
func GetUserSetting(id int, fromDB bool) (settingMap types.UserSetting, err error) {
	var setting string
	defer func() {
		// Update Redis cache asynchronously on successful DB read
		if shouldUpdateRedis(fromDB, err) {
			gopool.Go(func() {
				if err := PublishUserAuthCache(id); err != nil {
					common.SysLog(common.LogText("failed to update user setting cache: %s", err.Error()))
				}
			})
		}
	}()
	if !fromDB && common.RedisEnabled {
		setting, err := getUserSettingCache(id)
		if err == nil {
			return setting, nil
		}
		// Don't return error - fall through to DB
	}
	fromDB = true
	// can be nil setting
	var safeSetting sql.NullString
	err = DB.Model(&User{}).Where("id = ?", id).Select("setting").Find(&safeSetting).Error
	if err != nil {
		return settingMap, err
	}
	if safeSetting.Valid {
		setting = safeSetting.String
	} else {
		setting = ""
	}
	userBase := &UserBase{
		Setting: setting,
	}
	return userBase.GetSetting(), nil
}

func IncreaseUserQuota(id int, quota int, db bool) (err error) {
	if quota < 0 {
		return errors.New("quota cannot be negative")
	}
	if err := common.ValidateWalletQuota(quota); err != nil {
		return err
	}
	if !db && common.BatchUpdateEnabled {
		addNewRecord(BatchUpdateTypeUserQuota, id, quota)
		if cacheErr := cacheIncrUserQuota(id, int64(quota)); cacheErr != nil {
			common.SysLog(common.LogText("failed to increase user quota: %s", cacheErr.Error()))
		}
		reArmLowBalanceWarnings(id)
		return nil
	}
	if err := increaseUserQuota(id, quota); err != nil {
		return err
	}
	if cacheErr := cacheIncrUserQuota(id, int64(quota)); cacheErr != nil {
		common.SysLog(common.LogText("failed to increase user quota: %s", cacheErr.Error()))
	}
	reArmLowBalanceWarnings(id)
	return nil
}

// reArmLowBalanceWarnings re-arms the low-balance warning latch and lifts the
// free-model abuse block, but ONLY when the increase actually pulls the user
// back above their warning threshold. IncreaseUserQuota is on the settlement
// path: every streamed request refunds its unused pre-consumed quota through
// here, and an unconditional clear let each tiny refund re-arm the latch, so a
// user hovering below threshold with steady traffic got a "quota running low"
// mail on nearly every request. Gating on the threshold means real top-ups
// re-arm while refunds do not. Key format mirrors quotaWarnLatchKey in
// service/quota.go (kept literal to avoid a model->service import cycle).
func reArmLowBalanceWarnings(id int) {
	gopool.Go(func() {
		if !common.RedisEnabled {
			// No latch to gate against; only the (idempotent, cheap-short-circuit)
			// free-block clear is meaningful without Redis.
			clearFreeBlockOnGrant(id)
			return
		}
		warnKey := fmt.Sprintf("quota_warned:%d", id)
		latched := false
		if _, err := common.RedisGet(warnKey); err == nil {
			latched = true
		}
		s, err := GetUserSetting(id, false)
		blocked := err == nil && s.BlockFreeWhenNoQuota
		if !latched && !blocked {
			return
		}

		threshold := common.QuotaRemindThreshold
		if err == nil && s.QuotaWarningThreshold > 0 {
			threshold = int(s.QuotaWarningThreshold)
		}
		quota, qErr := GetUserQuota(id, false)
		if qErr != nil || quota < threshold {
			return
		}

		if latched {
			_ = common.RedisDel(warnKey)
		}
		if blocked {
			clearFreeBlockOnGrant(id)
		}
	})
}

// clearFreeBlockOnGrant lifts an active "block free models when balance is zero"
// flag once the user receives quota, whether via top-up or a subscription
// purchase/renewal/reset. Cheap cache read short-circuits the common case where
// no flag is set, so normal grants stay write-free.
func clearFreeBlockOnGrant(id int) {
	gopool.Go(func() {
		s, err := GetUserSetting(id, false)
		if err != nil || !s.BlockFreeWhenNoQuota {
			return
		}
		u, err := GetUserById(id, true)
		if err != nil {
			return
		}
		ns := u.GetSetting()
		if !ns.BlockFreeWhenNoQuota {
			return
		}
		ns.BlockFreeWhenNoQuota = false
		u.SetSetting(ns)
		if err := u.Update(false); err != nil {
			common.SysLog("failed to clear free-block flag on topup: " + err.Error())
		}
	})
}

func increaseUserQuota(id int, quota int) (err error) {
	result := DB.Model(&User{}).
		Where("id = ? AND quota <= ?", id, common.MaxWalletQuota-quota).
		Update("quota", gorm.Expr("quota + ?", quota))
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 1 {
		return nil
	}
	var count int64
	if err := DB.Model(&User{}).Where("id = ?", id).Count(&count).Error; err != nil {
		return err
	}
	if count == 0 {
		return gorm.ErrRecordNotFound
	}
	return ErrWalletQuotaLimitExceeded
}

func DecreaseUserQuota(id int, quota int, db bool) (err error) {
	if quota < 0 {
		return errors.New("quota cannot be negative")
	}
	if !db && common.BatchUpdateEnabled {
		addNewRecord(BatchUpdateTypeUserQuota, id, -quota)
		if cacheErr := cacheDecrUserQuota(id, int64(quota)); cacheErr != nil {
			common.SysLog(common.LogText("failed to decrease user quota: %s", cacheErr.Error()))
		}
		return nil
	}
	if err := decreaseUserQuota(id, quota); err != nil {
		return err
	}
	if cacheErr := cacheDecrUserQuota(id, int64(quota)); cacheErr != nil {
		common.SysLog(common.LogText("failed to decrease user quota: %s", cacheErr.Error()))
	}
	return nil
}

func decreaseUserQuota(id int, quota int) (err error) {
	err = DB.Model(&User{}).Where("id = ?", id).Update("quota", gorm.Expr("quota - ?", quota)).Error
	if err != nil {
		return err
	}
	return err
}

// DisableUserForFraud locks an account whose payment was charged back: the
// user and every enabled token are disabled, and both caches are dropped so
// the next request already sees it. Root is never touched.
func DisableUserForFraud(userId int) error {
	err := DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&User{}).Where("id = ? AND role <> ?", userId, common.RoleRootUser).Update("status", common.UserStatusDisabled).Error; err != nil {
			return err
		}
		return tx.Model(&Token{}).Where("user_id = ? AND status = ?", userId, common.TokenStatusEnabled).Update("status", common.TokenStatusDisabled).Error
	})
	if err != nil {
		return err
	}
	if cerr := invalidateUserCache(userId); cerr != nil {
		common.SysLog("fraud disable: failed to drop user cache: " + cerr.Error())
	}
	if cerr := InvalidateUserTokensCache(userId); cerr != nil {
		common.SysLog("fraud disable: failed to drop token cache: " + cerr.Error())
	}
	return nil
}

func DeltaUpdateUserQuota(id int, delta int) (err error) {
	if delta == 0 {
		return nil
	}
	if delta > 0 {
		return IncreaseUserQuota(id, delta, false)
	} else {
		return DecreaseUserQuota(id, -delta, false)
	}
}

//func GetRootUserEmail() (email string) {
//	DB.Model(&User{}).Where("role = ?", common.RoleRootUser).Select("email").Find(&email)
//	return email
//}

func UpdateUserLastLoginAt(id int) {
	if err := DB.Model(&User{}).Where("id = ?", id).Update("last_login_at", common.GetTimestamp()).Error; err != nil {
		common.SysLog(common.LogText("failed to update user last_login_at: %s", err.Error()))
	}
}

func UpdateUserUsedQuotaAndRequestCount(id int, quota int) {
	if common.BatchUpdateEnabled {
		addNewRecord(BatchUpdateTypeUsedQuota, id, quota)
		addNewRecord(BatchUpdateTypeRequestCount, id, 1)
		return
	}
	updateUserUsedQuotaAndRequestCount(id, quota, 1)
}

// UpdateUserUsedQuota adjusts accumulated usage without changing request count.
func UpdateUserUsedQuota(id int, quota int) {
	if common.BatchUpdateEnabled {
		addNewRecord(BatchUpdateTypeUsedQuota, id, quota)
		return
	}
	if err := DB.Model(&User{}).Where("id = ?", id).Update("used_quota", gorm.Expr("used_quota + ?", quota)).Error; err != nil {
		common.SysLog(common.LogText("failed to update user used quota: %s", err.Error()))
	}
}

func updateUserUsedQuotaAndRequestCount(id int, quota int, count int) {
	err := DB.Model(&User{}).Where("id = ?", id).Updates(
		map[string]any{
			"used_quota":    gorm.Expr("used_quota + ?", quota),
			"request_count": gorm.Expr("request_count + ?", count),
		},
	).Error
	if err != nil {
		common.SysLog(common.LogText("failed to update user used quota and request count: %s", err.Error()))
		return
	}

	//// 更新缓存
	//if err := invalidateUserCache(id); err != nil {
	//	common.SysError("failed to invalidate user cache: " + err.Error())
	//}
}

func updateUserQuotaUsedQuotaAndRequestCount(id int, quota int, usedQuota int, requestCount int) {
	if quota == 0 && usedQuota == 0 && requestCount == 0 {
		return
	}

	err := DB.Model(&User{}).Where("id = ?", id).Updates(
		map[string]any{
			"quota":         gorm.Expr("quota + ?", quota),
			"used_quota":    gorm.Expr("used_quota + ?", usedQuota),
			"request_count": gorm.Expr("request_count + ?", requestCount),
		},
	).Error
	if err != nil {
		common.SysLog(common.LogText("failed to batch update user quota, used quota and request count: %s", err.Error()))
	}
}

// GetUsernameById gets username from Redis first, falls back to DB if needed
func GetUsernameById(id int, fromDB bool) (username string, err error) {
	defer func() {
		// Update Redis cache asynchronously on successful DB read
		if shouldUpdateRedis(fromDB, err) {
			gopool.Go(func() {
				if err := PublishUserAuthCache(id); err != nil {
					common.SysLog(common.LogText("failed to update user name cache: %s", err.Error()))
				}
			})
		}
	}()
	if !fromDB && common.RedisEnabled {
		username, err := getUserNameCache(id)
		if err == nil {
			return username, nil
		}
		// Don't return error - fall through to DB
	}
	fromDB = true
	err = DB.Model(&User{}).Where("id = ?", id).Select("username").Find(&username).Error
	if err != nil {
		return "", err
	}

	return username, nil
}

func IsLinuxDOIdAlreadyTaken(linuxDOId string) bool {
	var user User
	err := DB.Unscoped().Where("linux_do_id = ?", linuxDOId).First(&user).Error
	return !errors.Is(err, gorm.ErrRecordNotFound)
}

func (user *User) FillUserByLinuxDOId() error {
	if user.LinuxDOId == "" {
		return errors.New("linux do id is empty")
	}
	err := DB.Where("linux_do_id = ?", user.LinuxDOId).First(user).Error
	return err
}

func RootUserExists() bool {
	var user User
	err := DB.Where("role = ?", common.RoleRootUser).First(&user).Error
	if err != nil {
		return false
	}
	return true
}
