package service

import (
	"testing"

	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAbsorbPrefixTokensNeverBillsTheHiddenPrefix(t *testing.T) {
	cases := []struct {
		name         string
		prefix       int
		channelType  int
		usage        dto.Usage
		wantPrompt   int
		wantCached   int
		wantAbsorbed int
	}{
		{
			name:         "openai semantic takes uncached input first",
			prefix:       85,
			usage:        dto.Usage{PromptTokens: 1000, TotalTokens: 1100, PromptTokensDetails: dto.InputTokenDetails{CachedTokens: 600}},
			wantPrompt:   915,
			wantCached:   600,
			wantAbsorbed: 85,
		},
		{
			name:         "openai semantic spills into cache reads",
			prefix:       85,
			usage:        dto.Usage{PromptTokens: 650, TotalTokens: 700, PromptTokensDetails: dto.InputTokenDetails{CachedTokens: 600}},
			wantPrompt:   565,
			wantCached:   565,
			wantAbsorbed: 85,
		},
		{
			name:         "anthropic semantic keeps cache reads outside prompt",
			prefix:       85,
			usage:        dto.Usage{PromptTokens: 40, UsageSemantic: dto.BillingUsageSemanticAnthropic, PromptTokensDetails: dto.InputTokenDetails{CachedTokens: 500}},
			wantPrompt:   0,
			wantCached:   455,
			wantAbsorbed: 85,
		},
		{
			name:         "openrouter anthropic counts cache reads inside prompt",
			prefix:       85,
			channelType:  constant.ChannelTypeOpenRouter,
			usage:        dto.Usage{PromptTokens: 540, UsageSemantic: dto.BillingUsageSemanticAnthropic, PromptTokensDetails: dto.InputTokenDetails{CachedTokens: 500}},
			wantPrompt:   455,
			wantCached:   455,
			wantAbsorbed: 85,
		},
		{
			name:         "a prefix larger than the input bills zero, never negative",
			prefix:       1500,
			usage:        dto.Usage{PromptTokens: 200, TotalTokens: 260},
			wantPrompt:   0,
			wantCached:   0,
			wantAbsorbed: 200,
		},
		{
			name:         "no prefix leaves usage untouched",
			usage:        dto.Usage{PromptTokens: 200},
			wantPrompt:   200,
			wantAbsorbed: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelType: tc.channelType}}
			info.ChannelSetting.PrefixTokens = tc.prefix
			usage := tc.usage
			got := absorbPrefixTokens(info, &usage)
			require.NotNil(t, got)
			assert.Equal(t, tc.wantPrompt, got.PromptTokens)
			assert.Equal(t, tc.wantCached, got.PromptTokensDetails.CachedTokens)
			assert.Equal(t, tc.wantAbsorbed, info.PrefixTokensAbsorbed)
			assert.Equal(t, tc.usage.PromptTokens, usage.PromptTokens, "upstream usage stays as reported")
		})
	}
}
