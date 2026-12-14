package service

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// The upstream's own spelling of the id, or free-auto itself, would hide which model answered.
func freeAutoResponseModel(c *gin.Context, body []byte) []byte {
	if c == nil {
		return body
	}
	served := common.GetContextKeyString(c, constant.ContextKeyFreeAutoServed)
	if served == "" {
		return body
	}
	current := gjson.GetBytes(body, "model")
	if current.Type != gjson.String || current.String() == served {
		return body
	}
	if rewritten, err := sjson.SetBytes(body, "model", served); err == nil {
		return rewritten
	}
	return body
}

func AppendFreeAutoLogInfo(c *gin.Context, other *model.LogOther) {
	if c == nil || other == nil {
		return
	}
	served := common.GetContextKeyString(c, constant.ContextKeyFreeAutoServed)
	if served == "" {
		return
	}
	other.SetPublic("free_auto", true)
	other.SetPublic("free_auto_served", served)
	if skipped, ok := common.GetContextKeyType[[]string](c, constant.ContextKeyFreeAutoSkipped); ok && len(skipped) > 0 {
		other.SetPublic("free_auto_skipped", skipped)
	}
}
