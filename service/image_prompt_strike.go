package service

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"

	"github.com/gin-gonic/gin"
)

// The image horde answers a prompt its filter rejects by putting our address into
// timeout, longer each time and for every user on that server, so one repeated
// prompt takes the models away from everyone.
const (
	imagePromptStrikeTTL = 24 * time.Hour
	maxAddressTimeout    = 6 * time.Hour
)

var (
	imagePromptRejections = []string{
		"this prompt appears to violate our terms of service",
		"to prevent generation of unethical images",
	}
	addressTimeoutSeconds = regexp.MustCompile(`put into timeout for (\d+) more seconds`)

	errImageModelInRoleplay = errors.New("This is an image model, it cannot chat. Pick a text model in your proxy settings, the full list is on https://unorouter.com/models")
	errImagePromptStrike    = errors.New("The provider of this image model rejected one of your recent prompts, so these image models are paused for you for up to 24 hours. Other image models still work.")
)

// Keyed with the network because website guests share one account.
func imagePromptStrikeKey(c *gin.Context, userId int) string {
	network := ClientNetwork(c)
	if !common.RedisEnabled || userId <= 0 || network == "" {
		return ""
	}
	return fmt.Sprintf("image_prompt_strike:%d:%s", userId, network)
}

// ImagePromptRefusal names why this caller must not reach the image horde, nil when it may.
func ImagePromptRefusal(c *gin.Context, userId int) error {
	if origin, err := common.NormalizeOrigin(c.GetHeader("Origin")); err == nil {
		_, host, _ := strings.Cut(origin, "://")
		if host == "janitorai.com" || strings.HasSuffix(host, ".janitorai.com") {
			return errImageModelInRoleplay
		}
	}
	key := imagePromptStrikeKey(c, userId)
	if key == "" {
		return nil
	}
	if value, err := common.RedisGet(key); err == nil && value != "" {
		return errImagePromptStrike
	}
	return nil
}

// RecordImagePromptRejection pauses the caller when message is the horde's filter answer.
func RecordImagePromptRejection(c *gin.Context, userId int, message string) {
	lower := strings.ToLower(message)
	for _, marker := range imagePromptRejections {
		if !strings.Contains(lower, marker) {
			continue
		}
		if key := imagePromptStrikeKey(c, userId); key != "" {
			if err := common.RedisSet(key, "1", imagePromptStrikeTTL); err != nil {
				common.SysError(common.LogText("image prompt strike not stored: %s", err.Error()))
			}
		}
		return
	}
}

// UpstreamWindow is how long the lane sits out: the time the upstream names for our
// address when it names one, else the class default.
func UpstreamWindow(class UpstreamClass, message string) time.Duration {
	match := addressTimeoutSeconds.FindStringSubmatch(message)
	if match == nil {
		return class.Window
	}
	seconds, err := strconv.Atoi(match[1])
	if err != nil {
		return class.Window
	}
	return min(max(time.Duration(seconds)*time.Second, time.Second), maxAddressTimeout)
}
