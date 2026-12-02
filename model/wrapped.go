package model

import (
	"slices"
	"sort"
	"sync"
	"time"
)

type WrappedModel struct {
	Name     string `json:"name"`
	Requests int64  `json:"requests"`
	Tokens   int64  `json:"tokens"`
}

// Wrapped is one user's yearly usage recap. Dates are YYYY-MM-DD in the caller's offset.
type Wrapped struct {
	Year               int            `json:"year"`
	Requests           int64          `json:"requests"`
	FreeRequests       int64          `json:"free_requests"`
	Months             []int64        `json:"months"`
	Tokens             int64          `json:"tokens"`
	Quota              int64          `json:"quota"`
	Models             int            `json:"models"`
	TopModels          []WrappedModel `json:"top_models"`
	FirstDay           string         `json:"first_day"`
	BusiestDay         string         `json:"busiest_day"`
	BusiestDayRequests int64          `json:"busiest_day_requests"`
	FavoriteHour       int            `json:"favorite_hour"`
	ActiveDays         int            `json:"active_days"`
	LongestStreak      int            `json:"longest_streak"`
	TopPercent         float64        `json:"top_percent"`
	Users              int            `json:"users"`
}

const wrappedTopModels = 5

func BuildUserWrapped(userId int, year int, offsetMinutes int) (*Wrapped, error) {
	loc := time.FixedZone("", offsetMinutes*60)
	start := time.Date(year, 1, 1, 0, 0, 0, 0, loc).Unix()
	end := time.Date(year+1, 1, 1, 0, 0, 0, 0, loc).Unix() - 1
	rows, err := GetQuotaDataByUserId(userId, start, end)
	if err != nil {
		return nil, err
	}

	w := &Wrapped{Year: year, TopModels: []WrappedModel{}, Months: make([]int64, 12), FavoriteHour: -1}
	byModel := map[string]*WrappedModel{}
	byDay := map[string]int64{}
	var byHour [24]int64
	for _, r := range rows {
		if r.Count <= 0 {
			continue
		}
		count := int64(r.Count)
		w.Requests += count
		w.Tokens += int64(r.TokenUsed)
		w.Quota += int64(r.Quota)
		if r.Quota == 0 {
			w.FreeRequests += count
		}
		m := byModel[r.ModelName]
		if m == nil {
			m = &WrappedModel{Name: r.ModelName}
			byModel[r.ModelName] = m
		}
		m.Requests += count
		m.Tokens += int64(r.TokenUsed)
		at := time.Unix(r.CreatedAt, 0).In(loc)
		byDay[at.Format(time.DateOnly)] += count
		byHour[at.Hour()] += count
		w.Months[at.Month()-1] += count
	}
	if w.Requests == 0 {
		return w, nil
	}

	w.Models = len(byModel)
	for _, m := range byModel {
		w.TopModels = append(w.TopModels, *m)
	}
	sort.Slice(w.TopModels, func(i, j int) bool {
		if w.TopModels[i].Requests != w.TopModels[j].Requests {
			return w.TopModels[i].Requests > w.TopModels[j].Requests
		}
		return w.TopModels[i].Name < w.TopModels[j].Name
	})
	w.TopModels = w.TopModels[:min(len(w.TopModels), wrappedTopModels)]

	days := make([]string, 0, len(byDay))
	for d, n := range byDay {
		days = append(days, d)
		if n > w.BusiestDayRequests || (n == w.BusiestDayRequests && d < w.BusiestDay) {
			w.BusiestDay, w.BusiestDayRequests = d, n
		}
	}
	slices.Sort(days)
	w.FirstDay = days[0]
	w.ActiveDays = len(days)
	streak := 0
	var prev time.Time
	for _, d := range days {
		t, _ := time.Parse(time.DateOnly, d)
		if streak > 0 && t.Sub(prev) == 24*time.Hour {
			streak++
		} else {
			streak = 1
		}
		prev = t
		w.LongestStreak = max(w.LongestStreak, streak)
	}

	for h, n := range byHour {
		if w.FavoriteHour < 0 || n > byHour[w.FavoriteHour] {
			w.FavoriteHour = h
		}
	}

	totals, err := wrappedYearTotals(year)
	if err != nil {
		return nil, err
	}
	w.Users = len(totals)
	if w.Users > 0 {
		// totals is sorted descending; ahead counts users with strictly more requests.
		ahead := sort.Search(len(totals), func(i int) bool { return totals[i] <= w.Requests })
		w.TopPercent = max(float64(ahead+1)*100/float64(w.Users), 0.1)
	}
	return w, nil
}

var wrappedRank struct {
	sync.Mutex
	year   int
	at     time.Time
	totals []int64
}

// The ranking scans every user's year, so it is shared across requests for a few hours.
func wrappedYearTotals(year int) ([]int64, error) {
	wrappedRank.Lock()
	defer wrappedRank.Unlock()
	if wrappedRank.year == year && time.Since(wrappedRank.at) < 6*time.Hour {
		return wrappedRank.totals, nil
	}
	start := time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	end := time.Date(year+1, 1, 1, 0, 0, 0, 0, time.UTC).Unix() - 1
	var totals []int64
	err := DB.Table("quota_data").
		Select("sum(count) as total").
		Where("created_at >= ? and created_at <= ?", start, end).
		Group("user_id").
		Having("sum(count) > 0").
		Pluck("total", &totals).Error
	if err != nil {
		return nil, err
	}
	slices.SortFunc(totals, func(a, b int64) int { return int(min(max(b-a, -1), 1)) })
	wrappedRank.year, wrappedRank.at, wrappedRank.totals = year, time.Now(), totals
	return totals, nil
}
