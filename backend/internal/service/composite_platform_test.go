package service

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/stretchr/testify/require"
)

type compositeOwnershipAccountRepo struct {
	AccountRepository
	accounts []Account
}

func (r *compositeOwnershipAccountRepo) ListModelAvailabilityCandidates(_ context.Context, groupID *int64, platforms []string, _ bool) ([]Account, error) {
	if groupID == nil {
		return nil, nil
	}
	if len(platforms) == 0 {
		return nil, nil
	}
	return r.accounts, nil
}

// Scenario: 唯一平台的精确别名可路由
func TestResolveCompositeModelOwnershipKeepsProviderAccountsIsolated(t *testing.T) {
	groupID := int64(7)
	repo := &compositeOwnershipAccountRepo{
		accounts: []Account{
			{
				ID:       1,
				Platform: PlatformOpenAI,
				Credentials: map[string]any{
					"model_mapping": map[string]any{"gpt-public": "gpt-5"},
				},
			},
			{
				ID:       2,
				Platform: PlatformDeepseek,
				Credentials: map[string]any{
					"model_mapping": map[string]any{"reasoning-alias": "deepseek-v4-pro"},
				},
			},
		},
	}
	svc := &GatewayService{accountRepo: repo}

	deepSeekOwnership, err := svc.resolveCompositeModelOwnership(context.Background(), groupID, "reasoning-alias")
	require.NoError(t, err)
	require.Equal(t, CompositeModelOwnership{TargetPlatform: PlatformDeepseek, Matched: true, RequiredClaimStrength: CompositeClaimExplicit}, deepSeekOwnership)

	openAIOwnership, err := svc.resolveCompositeModelOwnership(context.Background(), groupID, "gpt-public")
	require.NoError(t, err)
	require.Equal(t, CompositeModelOwnership{TargetPlatform: PlatformOpenAI, Matched: true, RequiredClaimStrength: CompositeClaimExplicit}, openAIOwnership)
}

// Scenario: 通配映射按既有通配语义声明；映射目标为空的别名不构成声明；
// 精确声明平台不被其他平台的通配 catch-all 冒领（声明强度分层）。
func TestResolveCompositeModelOwnershipHonorsWildcardMappings(t *testing.T) {
	groupID := int64(7)
	openAIAccount := Account{
		ID:       1,
		Platform: PlatformOpenAI,
		Credentials: map[string]any{
			"model_mapping": map[string]any{"*": "gpt-5", "gpt-*": "gpt-5", "empty-alias": ""},
		},
	}
	grokAccount := Account{
		ID:       2,
		Platform: PlatformGrok,
		Credentials: map[string]any{
			"model_mapping": map[string]any{"grok-public": "grok-4"},
		},
	}
	repo := &compositeOwnershipAccountRepo{accounts: []Account{openAIAccount, grokAccount}}
	svc := &GatewayService{accountRepo: repo}

	// 完全无强声明时才回退通配命中平台：gpt-5 / unknown-alias 仅 openai 通配命中。
	for _, model := range []string{"gpt-5", "unknown-alias"} {
		ownership, err := svc.resolveCompositeModelOwnership(context.Background(), groupID, model)
		require.NoError(t, err)
		require.Equal(t, CompositeModelOwnership{TargetPlatform: PlatformOpenAI, Matched: true, RequiredClaimStrength: CompositeClaimWildcard}, ownership, "model=%s", model)
	}

	// 映射目标为空的条目不构成声明，也无其他平台可声明。
	ownership, err := svc.resolveCompositeModelOwnership(context.Background(), groupID, "empty-alias")
	require.NoError(t, err)
	require.Equal(t, CompositeModelOwnership{}, ownership)

	// grok 精确声明为强声明：openai 的 "*" 通配（弱声明）不与之混池，
	// 否则 grok 请求会被改写成 gpt-5（回归）。
	ownership, err = svc.resolveCompositeModelOwnership(context.Background(), groupID, "grok-public")
	require.NoError(t, err)
	require.Equal(t, CompositeModelOwnership{TargetPlatform: PlatformGrok, Matched: true, RequiredClaimStrength: CompositeClaimExplicit}, ownership)
}

func TestResolveCompositeModelOwnershipAllowsSamePlatformAndRejectsCrossPlatformAliases(t *testing.T) {
	groupID := int64(7)
	repo := &compositeOwnershipAccountRepo{
		accounts: []Account{
			{ID: 1, Platform: PlatformOpenAI, Credentials: map[string]any{"model_mapping": map[string]any{"shared-openai": "gpt-5", "ambiguous": "gpt-5"}}},
			{ID: 2, Platform: PlatformOpenAI, Credentials: map[string]any{"model_mapping": map[string]any{"shared-openai": "gpt-5.1"}}},
			{ID: 3, Platform: PlatformDeepseek, Credentials: map[string]any{"model_mapping": map[string]any{"ambiguous": "deepseek-v4-pro"}}},
		},
	}
	svc := &GatewayService{accountRepo: repo}

	samePlatform, err := svc.resolveCompositeModelOwnership(context.Background(), groupID, "shared-openai")
	require.NoError(t, err)
	require.Equal(t, CompositeModelOwnership{TargetPlatform: PlatformOpenAI, Matched: true, RequiredClaimStrength: CompositeClaimExplicit}, samePlatform)

	// 跨平台同名别名：返回稳定候选池（去重升序），不再是裸 Ambiguous。
	ambiguous, err := svc.resolveCompositeModelOwnership(context.Background(), groupID, "ambiguous")
	require.NoError(t, err)
	require.True(t, ambiguous.Matched)
	require.False(t, ambiguous.Ambiguous)
	require.Empty(t, ambiguous.TargetPlatform)
	require.Equal(t, []string{PlatformDeepseek, PlatformOpenAI}, ambiguous.CandidatePlatforms)
}

// Scenario: 只有 OpenAI 网关族的 OAuth 声明方会被标记（API Key 上游可能兼容多协议，
// Anthropic / Antigravity 的 OAuth 在默认 Anthropic handler 中可正常转发）
func TestResolveCompositeModelOwnershipFlagsOpenAIGatewayOAuthClaimants(t *testing.T) {
	groupID := int64(7)
	repo := &compositeOwnershipAccountRepo{
		accounts: []Account{
			{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"model_mapping": map[string]any{"gpt-6-astra": "gpt-6-astra"}}},
			{ID: 2, Platform: PlatformDeepseek, Type: AccountTypeAPIKey, Credentials: map[string]any{"model_mapping": map[string]any{"gpt-6-astra": "deepseek-v4-pro", "apikey-only": "deepseek-v4-pro"}}},
			{ID: 3, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"model_mapping": map[string]any{"apikey-only": "gpt-5"}}},
			// Antigravity 账号创建时会把默认映射（含 claude-*）写入 model_mapping。
			{ID: 4, Platform: PlatformAntigravity, Type: AccountTypeOAuth, Credentials: map[string]any{"model_mapping": map[string]any{"claude-opus-4-8": "claude-opus-4-8"}}},
			{ID: 5, Platform: PlatformAnthropic, Type: AccountTypeSetupToken, Credentials: map[string]any{"model_mapping": map[string]any{"claude-opus-4-8": "claude-opus-4-8"}}},
		},
	}
	svc := &GatewayService{accountRepo: repo}

	// composite 归属模型下跨平台声明返回稳定候选池（去重升序）而非裸 Ambiguous；
	// 只有 OpenAI 网关族的 OAuth 声明方会被标记 OpenAIGatewayOAuthClaimed。
	withOAuth, err := svc.resolveCompositeModelOwnership(context.Background(), groupID, "gpt-6-astra")
	require.NoError(t, err)
	require.Equal(t, CompositeModelOwnership{
		Matched:                   true,
		CandidatePlatforms:        []string{PlatformDeepseek, PlatformOpenAI},
		RequiredClaimStrength:     CompositeClaimExplicit,
		OpenAIGatewayOAuthClaimed: true,
	}, withOAuth)

	apiKeyOnly, err := svc.resolveCompositeModelOwnership(context.Background(), groupID, "apikey-only")
	require.NoError(t, err)
	require.Equal(t, CompositeModelOwnership{
		Matched:               true,
		CandidatePlatforms:    []string{PlatformDeepseek, PlatformOpenAI},
		RequiredClaimStrength: CompositeClaimExplicit,
	}, apiKeyOnly)

	anthropicFamily, err := svc.resolveCompositeModelOwnership(context.Background(), groupID, "claude-opus-4-8")
	require.NoError(t, err)
	require.Equal(t, CompositeModelOwnership{
		Matched:               true,
		CandidatePlatforms:    []string{PlatformAnthropic, PlatformAntigravity},
		RequiredClaimStrength: CompositeClaimExplicit,
	}, anthropicFamily)
}

func TestNewGatewayServiceWiresCompositeModelOwnershipResolver(t *testing.T) {
	groupID := int64(7)
	repo := &compositeOwnershipAccountRepo{
		accounts: []Account{{
			ID:          1,
			Platform:    PlatformDeepseek,
			Credentials: map[string]any{"model_mapping": map[string]any{"reasoning-alias": "deepseek-v4-pro"}},
		}},
	}
	resolver := NewCompositeRouteResolver(nil)
	svc := NewGatewayService(
		repo,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		resolver,
		nil,
		nil,
	)
	require.Same(t, resolver, svc.compositeResolver)

	decision, err := resolver.Resolve(context.Background(), groupID, "reasoning-alias", CompositeRouteEndpointResponses)
	require.NoError(t, err)
	require.True(t, decision.Matched)
	require.Equal(t, CompositeRouteSourceAccount, decision.Source)
	require.Equal(t, PlatformDeepseek, decision.TargetPlatform)
}

func TestDetectModelPlatform(t *testing.T) {
	tests := []struct {
		name     string
		model    string
		platform string
		ok       bool
	}{
		{name: "claude", model: "claude-sonnet-4-5", platform: PlatformAnthropic, ok: true},
		{name: "anthropic prefix", model: "anthropic/claude-opus-4-5", platform: PlatformAnthropic, ok: true},
		{name: "gpt", model: "gpt-5.1", platform: PlatformOpenAI, ok: true},
		{name: "o series", model: "o3-mini", platform: PlatformOpenAI, ok: true},
		{name: "embedding", model: "text-embedding-3-large", platform: PlatformOpenAI, ok: true},
		{name: "gemini", model: "gemini-3-pro", platform: PlatformGemini, ok: true},
		{name: "gemini models prefix", model: "models/gemini-2.5-flash", platform: PlatformGemini, ok: true},
		{name: "learnlm", model: "learnlm-2.0-flash-experimental", platform: PlatformGemini, ok: true},
		{name: "grok", model: "grok-4", platform: PlatformGrok, ok: true},
		{name: "xai prefix", model: "xai/grok-4", platform: PlatformGrok, ok: true},
		{name: "kimi", model: "kimi-k2-thinking", platform: PlatformKimi, ok: true},
		{name: "kimi code bare k3", model: "K3", platform: PlatformKimi, ok: true},
		{name: "kimi code bare k3 256k", model: "k3-256k", platform: PlatformKimi, ok: true},
		{name: "kimi code provider prefix", model: "kimi-code/k3", platform: PlatformKimi, ok: true},
		{name: "moonshot prefix", model: "moonshot/moonshot-v1-32k", platform: PlatformKimi, ok: true},
		{name: "zhipu", model: "glm-5.2", platform: PlatformZhipu, ok: true},
		{name: "deepseek", model: "deepseek-v4-pro", platform: PlatformDeepseek, ok: true},
		{name: "minimax", model: "MiniMax-M3", platform: PlatformMiniMax, ok: true},
		{name: "minimax prefix", model: "minimax/MiniMax-M2.5", platform: PlatformMiniMax, ok: true},
		{name: "abab legacy", model: "abab6.5-chat", platform: PlatformMiniMax, ok: true},
		{name: "abab7 legacy", model: "abab7-chat-preview", platform: PlatformMiniMax, ok: true},
		{name: "jev", model: "jev-latest", platform: PlatformTypeSafe, ok: true},
		{name: "typesafe prefix", model: "typesafe/jev-latest", platform: PlatformTypeSafe, ok: true},
		{name: "abab unrelated namespace", model: "abab-other", ok: false},
		{name: "kimi k31 pro", model: "k3.1-pro", platform: PlatformKimi, ok: true},
		{name: "kimi k31 highspeed qualified", model: "kimi-code/K3.1-PRO-HIGHSPEED", platform: PlatformKimi, ok: true},
		{name: "unknown k31 alias", model: "k3.1", ok: false},
		{name: "unknown k31 suffix", model: "k3.1-pro-preview", ok: false},
		{name: "unknown k3 alias", model: "k3-preview", ok: false},
		{name: "unknown", model: "llama-4-maverick", ok: false},
		// --- 行为钉（设计决策，不是漏配）---
		// DetectModelPlatform 刻意不加 ollama 分支（无 host 入参，ollama 转售
		// gpt-oss/kimi-k2/glm/deepseek 家族与上方前缀规则直接冲突，按字面加
		// 分支 = 静默错投）。以下用例钉住 ollama_cloud 默认目录
		// （DefaultOllamaCloudModelIDs）中的典型模型名的当前返回：将来有人
		// 「顺手加 ollama 分支」时这些用例会红灯，提示先回到该决策。
		{
			name:     "ollama-cloud resale gpt-oss pins to openai (intentional: no ollama branch)",
			model:    "gpt-oss:120b",
			platform: PlatformOpenAI,
			ok:       true,
		},
		{
			name:     "ollama-cloud resale glm pins to zhipu (intentional: no ollama branch)",
			model:    "glm-5.3",
			platform: PlatformZhipu,
			ok:       true,
		},
		{
			name:     "ollama-cloud resale kimi pins to kimi (intentional: no ollama branch)",
			model:    "kimi-k2.6",
			platform: PlatformKimi,
			ok:       true,
		},
		{
			name:     "ollama-cloud resale deepseek pins to deepseek (intentional: no ollama branch)",
			model:    "deepseek-v4.1-flash",
			platform: PlatformDeepseek,
			ok:       true,
		},
		{
			name:  "ollama-cloud qwen stays unmatched (intentional: fail closed)",
			model: "qwen3.5:397b",
			ok:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			platform, ok := DetectModelPlatform(tt.model)
			require.Equal(t, tt.ok, ok)
			require.Equal(t, tt.platform, platform)
		})
	}
}

func TestQuotaPlatformCompositeUsesResolvedOrForceOnly(t *testing.T) {
	apiKey := &APIKey{Group: &Group{Platform: PlatformComposite}}

	require.Equal(t, "", QuotaPlatform(context.Background(), apiKey))
	require.Equal(t, PlatformGemini, QuotaPlatform(WithResolvedTargetPlatform(context.Background(), PlatformGemini), apiKey))
	require.Equal(t, PlatformAntigravity, QuotaPlatform(context.WithValue(context.Background(), ctxkey.ForcePlatform, PlatformAntigravity), apiKey))

	ctx := WithResolvedTargetPlatform(context.Background(), PlatformAnthropic)
	ctx = context.WithValue(ctx, ctxkey.ForcePlatform, PlatformAntigravity)
	require.Equal(t, PlatformAntigravity, QuotaPlatform(ctx, apiKey))
}

// 调度快照桶必须覆盖 AllowedQuotaPlatforms（平台清单全集）。
//
// 这是所有分组通用的桶集合（schedulerBucketsForGroup 对任意 groupID 都调用），
// 每个平台各自的单平台分组都需要桶。⚠️ 它与 compositeRequestPlatforms 现在虽然
// 同为平台清单全集，但仍是两条**独立不变量**：调度桶对任意分组通用，与「复合分组能承载
// 什么」无关。别用其中一个去证明另一个——两者恰好相等是巧合，不是契约。
func TestSchedulerCanonicalBucketsCoverAllQuotaPlatforms(t *testing.T) {
	seen := make(map[string]struct{})
	for _, bucket := range schedulerCanonicalBuckets(99) {
		seen[bucket.Platform] = struct{}{}
	}
	platforms := make([]string, 0, len(seen))
	for platform := range seen {
		platforms = append(platforms, platform)
	}
	require.ElementsMatch(t, AllowedQuotaPlatforms, platforms)
}

// 复合分组的平台集与 AllowedQuotaPlatforms 现已同为平台清单全集，但**次序**仍是行为契约。
// 这批用例钉住两件事：全列表的字面次序，以及后加入的平台只能追加在队尾。
func TestCompositeRequestPlatformsOrderIsPricingContract(t *testing.T) {
	// 用有序断言而非 ElementsMatch：次序决定复合分组下同名模型取哪个平台的定价/映射
	// （lookupPricingAcrossPlatforms / lookupMappingAcrossPlatforms 取首个命中），属行为契约。
	require.Equal(t,
		[]string{
			PlatformAnthropic, PlatformGemini, PlatformOpenAI, PlatformAntigravity, PlatformGrok,
			PlatformKimi, PlatformZhipu, PlatformDeepseek, PlatformMiniMax, PlatformOpenCodeGo,
			PlatformTypeSafe, PlatformCommandCode, PlatformCline, PlatformOllamaCloud,
		},
		compositeRequestPlatforms())

	// 尾追加不变量：原有 5 个平台的相对次序必须一字不动。后追加的平台插到前 5 个中间会
	// 改变既有复合分组的定价/映射命中结果（把某个平台的精确/通配行抢到前面）。
	require.Equal(t,
		[]string{PlatformAnthropic, PlatformGemini, PlatformOpenAI, PlatformAntigravity, PlatformGrok},
		compositeRequestPlatforms()[:5],
		"国产四家、OpenCode、TypeSafe、Command Code 与 Cline 只能排在队尾；插进前 5 个中间 = 改变存量复合分组的定价/映射命中")

	// 与配额平台全集互为同一集合（仅次序不同）：新增平台时两处必须同步，
	// 否则复合分组会出现「有配额、进不了复合路由」或反之的裂缝。
	require.ElementsMatch(t, AllowedQuotaPlatforms, compositeRequestPlatforms())
	for _, platform := range compositeRequestPlatforms() {
		require.Contains(t, AllowedQuotaPlatforms, platform)
	}
}

// DetectModelPlatform 的产出必须落在复合分组能承载的平台集内——它解析出来的平台
// 会被直接当作请求目标，一旦产出集合外的平台就是误路由。
func TestDetectModelPlatformNeverEscapesCompositePlatformSet(t *testing.T) {
	allowed := make(map[string]struct{}, len(compositeRequestPlatforms()))
	for _, p := range compositeRequestPlatforms() {
		allowed[p] = struct{}{}
	}
	// 断言具体平台而不只是「落在集合内」，以捕捉 kimi / zhipu 之类的串台。
	for model, want := range map[string]string{
		"claude-sonnet-4.5":       PlatformAnthropic,
		"anthropic/claude-opus":   PlatformAnthropic,
		"gpt-5.6":                 PlatformOpenAI,
		"o3-mini":                 PlatformOpenAI,
		"codex-mini":              PlatformOpenAI,
		"text-embedding-3-large":  PlatformOpenAI,
		"openai/gpt-4o":           PlatformOpenAI,
		"gemini-2.5-pro":          PlatformGemini,
		"models/gemini-2.0-flash": PlatformGemini,
		"grok-4":                  PlatformGrok,
		"xai/grok-3":              PlatformGrok,
		// 国产三家已被上游补齐端到端支持，必须探测得到（见 compositeRequestPlatforms 注释）。
		"kimi-k2.6":            PlatformKimi,
		"kimi-k2.7":            PlatformKimi,
		"moonshot-v1-8k":       PlatformKimi,
		"moonshotai/kimi-k2.6": PlatformKimi,
		"glm-4.6":              PlatformZhipu,
		"z-ai/glm-5.1":         PlatformZhipu,
		"deepseek-chat":        PlatformDeepseek,
		"deepseek-v4-pro":      PlatformDeepseek,
	} {
		platform, ok := DetectModelPlatform(model)
		require.True(t, ok, "%s 应能被识别", model)
		require.Equal(t, want, platform, "%s 解析出的平台不对", model)
		require.Contains(t, allowed, platform, "%s 解析出集合外的平台 %s", model, platform)
	}

	// qwen / seedance 平台已下线，llama 从未支持：必须探测不到，
	// 防止被误当成复合路由目标（fail-closed 优于猜）。
	for _, model := range []string{"qwen-max", "seedance-1.0", "llama-4-maverick"} {
		_, ok := DetectModelPlatform(model)
		require.False(t, ok, "%s 不应被自动探测为复合路由目标", model)
	}
}

// matchingPlatforms 与 isConcreteRequestPlatform 曾各抄一份平台集，会各自漂移。
// 现在共用 compositeRequestPlatforms，这里钉住两者不再分家。
func TestMatchingPlatformsCompositeSharesSingleSource(t *testing.T) {
	require.Equal(t, compositeRequestPlatforms(), matchingPlatforms(PlatformComposite),
		"含次序：matchingPlatforms 的遍历顺序决定定价/映射的首个命中")
	for _, platform := range matchingPlatforms(PlatformComposite) {
		require.True(t, isConcreteRequestPlatform(platform))
	}
	require.Equal(t, []string{PlatformDeepseek}, matchingPlatforms(PlatformDeepseek),
		"具体平台分组只匹配自身")
}

func TestCompositeConcretePlatformsIncludeCNProviders(t *testing.T) {
	for _, platform := range []string{PlatformKimi, PlatformZhipu, PlatformDeepseek, PlatformMiniMax, PlatformOpenCodeGo, PlatformTypeSafe, PlatformCommandCode, PlatformCline} {
		require.True(t, isConcreteRequestPlatform(platform))
		require.True(t, canCopyAccountsFromGroupPlatform(PlatformComposite, platform))
	}
}

// 组合路由准入：ollama_cloud 必须被视为具体请求平台，组合路由才能指向它
// （迁移 239 已放宽 DB CHECK；代码侧缺这一条会出现「数据库允许、代码不放行」）。
func TestCompositeConcretePlatformsIncludeOllamaCloud(t *testing.T) {
	require.True(t, isConcreteRequestPlatform(PlatformOllamaCloud))
	require.True(t, canCopyAccountsFromGroupPlatform(PlatformComposite, PlatformOllamaCloud))

	route, err := compositeRouteFromInput(101, CompositeRouteInput{
		PublicModel:    "qwen3-coder",
		TargetPlatform: PlatformOllamaCloud,
	})
	require.NoError(t, err)
	require.Equal(t, PlatformOllamaCloud, route.TargetPlatform)
}
