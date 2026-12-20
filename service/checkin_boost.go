package service

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/types"
)

const checkinBoostTTL = 24 * time.Hour

func checkinBoostKey(userId int) string {
	return fmt.Sprintf("checkinBoost:%d", userId)
}

// GrantCheckinBoost shortens this user's free model window for 24 hours. It lives
// beside the stored discount instead of in it, because the server tag and the
// subscription already share that field and expiry there would strip them.
func GrantCheckinBoost(userId int, pct int) error {
	pct = types.ClampFreeRateLimitWindowPct(pct)
	if pct == 0 || !common.RedisEnabled {
		return fmt.Errorf("check-in boost unavailable")
	}
	return common.RDB.Set(context.Background(), checkinBoostKey(userId), pct, checkinBoostTTL).Err()
}

// CheckinBoostPct returns the active check-in discount, 0 when none.
func CheckinBoostPct(userId int) int {
	if userId <= 0 || !common.RedisEnabled {
		return 0
	}
	v, err := common.RDB.Get(context.Background(), checkinBoostKey(userId)).Result()
	if err != nil {
		return 0
	}
	pct, _ := strconv.Atoi(v)
	return types.ClampFreeRateLimitWindowPct(pct)
}

// CheckinBoostExpiresAt returns the unix time the boost ends, 0 when none.
func CheckinBoostExpiresAt(userId int) int64 {
	if userId <= 0 || !common.RedisEnabled {
		return 0
	}
	ttl, err := common.RDB.TTL(context.Background(), checkinBoostKey(userId)).Result()
	if err != nil || ttl <= 0 {
		return 0
	}
	return time.Now().Add(ttl).Unix()
}
