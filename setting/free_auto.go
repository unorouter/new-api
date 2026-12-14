package setting

import (
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/notify"
)

const FreeAutoModelName = "free-auto"

// Empty leaves free-auto unknown, so it 404s like any model not offered.
var freeAutoModels atomic.Pointer[[]string]

func FreeAutoModels() []string {
	if list := freeAutoModels.Load(); list != nil {
		return *list
	}
	return nil
}

func FreeAutoEnabled() bool {
	return len(FreeAutoModels()) > 0
}

func FreeAutoModels2JSONString() string {
	list := FreeAutoModels()
	if list == nil {
		list = []string{}
	}
	data, err := common.Marshal(list)
	if err != nil {
		return "[]"
	}
	return string(data)
}

// Only :free ids, so the option can never route free-auto to a paid model.
func parseFreeAutoModels(jsonStr string) ([]string, error) {
	parsed := []string{}
	if strings.TrimSpace(jsonStr) != "" {
		if err := common.UnmarshalJsonStr(jsonStr, &parsed); err != nil {
			return nil, err
		}
	}
	seen := make(map[string]bool, len(parsed))
	list := make([]string, 0, len(parsed))
	for _, name := range parsed {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			continue
		}
		if !notify.IsFreeModel(name) {
			return nil, fmt.Errorf("FreeAutoModels accepts only :free models, got %s", name)
		}
		seen[name] = true
		list = append(list, name)
	}
	return list, nil
}

func CheckFreeAutoModels(jsonStr string) error {
	_, err := parseFreeAutoModels(jsonStr)
	return err
}

func UpdateFreeAutoModelsByJSONString(jsonStr string) error {
	list, err := parseFreeAutoModels(jsonStr)
	if err != nil {
		return err
	}
	freeAutoModels.Store(&list)
	return nil
}
