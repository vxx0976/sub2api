//go:build unit

package service

import "testing"

func TestGroupPricingFamilyPattern(t *testing.T) {
	for _, tc := range []struct {
		pattern, model string
		want           bool
	}{
		{"gpt-*-luna*", "gpt-5.6-luna", true},
		{"gpt-*-luna*", "gpt-6-luna", true},
		{"gpt-*-luna*", "gpt-7.2-luna-max", true},
		{"gpt-*-luna*", "gpt-7.2-sol", false},
		{"gpt-*-luna*", "claude-luna", false},
		{"gpt-*", "gpt-6-sol", true},
		{"gpt-*-luna", "gpt-6-luna-max", false},
		{"abc*abc", "abc", false},
		{"*", "anything", true},
		{"a**b", "ab", true},
		{"a?*", "abc", false},
		{"a[1]*", "a1", false},
	} {
		t.Run(tc.pattern+"/"+tc.model, func(t *testing.T) {
			if got := matchGroupPricingPattern(tc.pattern, tc.model); got != tc.want {
				t.Fatalf("%s / %s: got %v, want %v", tc.pattern, tc.model, got, tc.want)
			}
		})
	}
}

func TestLunaFamilyPricingPassesAdminConflictValidation(t *testing.T) {
	pricing := []ChannelModelPricing{{
		Models: []string{"gpt-5.6-luna", "gpt-6-luna", "gpt-*-luna*"}, Platform: PlatformOpenAI, BillingMode: BillingModeToken,
	}}
	if err := validateNoConflictingModels(pricing); err != nil {
		t.Fatalf("production luna family configuration cannot be saved: %v", err)
	}
}
func TestMatchGroupModelPricingFamilyPriority(t *testing.T) {
	group := &Group{ModelPricing: []ChannelModelPricing{
		{Models: []string{"gpt-*-luna*", "gpt-*"}, BillingMode: BillingModeToken},
		{Models: []string{"gpt-6-luna"}, BillingMode: BillingModeImage},
	}}
	for _, tc := range []struct {
		model string
		want  BillingMode
	}{
		{"gpt-6-luna", BillingModeImage},
		{"gpt-7-luna", BillingModeToken},
		{"gpt-7-sol", BillingModeToken},
	} {
		got := MatchGroupModelPricing(group, tc.model)
		if got == nil || got.BillingMode != tc.want {
			t.Fatalf("%s: got %+v, want %s", tc.model, got, tc.want)
		}
	}
	if got := MatchGroupModelPricing(group, "claude-opus"); got != nil {
		t.Fatalf("unrelated model matched: %+v", got)
	}
}
