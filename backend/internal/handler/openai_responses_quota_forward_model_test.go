package handler

import (
	"fmt"
	"github.com/Wei-Shaw/sub2api/internal/config"
	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestResponsesQuotaFallbackUsesFinalForwardModelForChannelRestriction(t *testing.T) {
	for _, path := range []string{"/v1/responses", "/v1/responses/compact"} {
		t.Run(path, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			sourceID, destID, userID := int64(1001), int64(2001), int64(77)
			groups := &fallbackGroupRepo{groups: map[int64]*service.Group{
				sourceID: {ID: sourceID, Status: service.StatusActive, Platform: service.PlatformOpenAI, Hydrated: true, SubscriptionType: service.SubscriptionTypeSubscription, DailyLimitUSD: ptrFloat64(10), QuotaFallbackGroupID: &destID},
				destID:   {ID: destID, Status: service.StatusActive, Platform: service.PlatformOpenAI, Hydrated: true, SubscriptionType: service.SubscriptionTypeSubscription, DailyLimitUSD: ptrFloat64(100), ModelPolicyMode: service.GroupModelPolicyModeForce, ModelPolicyModel: "gpt-5.3-codex-spark"},
			}}
			sourceSub := &service.UserSubscription{ID: 11, UserID: userID, GroupID: sourceID, Status: service.SubscriptionStatusActive, ExpiresAt: time.Now().Add(time.Hour), DailyUsageUSD: 20}
			destSub := &service.UserSubscription{ID: 22, UserID: userID, GroupID: destID, Status: service.SubscriptionStatusActive, ExpiresAt: time.Now().Add(time.Hour), DailyUsageUSD: 1}
			subs := &fallbackSubRepo{subscriptions: map[string]*service.UserSubscription{fmt.Sprintf("%d:%d", userID, sourceID): sourceSub, fmt.Sprintf("%d:%d", userID, destID): destSub}}
			cfg := &config.Config{RunMode: config.RunModeStandard}
			cfg.Default.RateMultiplier = 1
			wireModel := "gpt-5.4"
			if strings.HasSuffix(path, "/compact") {
				wireModel = "gpt-5.4-compact"
			}
			channel := service.NewChannelService(&openAIWSUsageHandlerChannelRepoStub{
				channels: []service.Channel{
					{ID: 1, Status: service.StatusActive, GroupIDs: []int64{sourceID}, ModelMapping: map[string]map[string]string{service.PlatformOpenAI: {"gpt-5.5": "old-upstream"}}},
					{ID: 2, Status: service.StatusActive, GroupIDs: []int64{destID}, RestrictModels: true, BillingModelSource: service.BillingModelSourceUpstream, ModelMapping: map[string]map[string]string{service.PlatformOpenAI: {"gpt-5.3-codex-spark": "gpt-5.4"}}, ModelPricing: []service.ChannelModelPricing{{Platform: service.PlatformOpenAI, Models: []string{wireModel}, InputPrice: ptrFloat64(1), OutputPrice: ptrFloat64(1)}}},
				}, groupPlatforms: map[int64]string{sourceID: service.PlatformOpenAI, destID: service.PlatformOpenAI},
			}, nil, nil, nil, nil)
			accountRepo := &openAIWSFailoverHandlerAccountRepoStub{accounts: []service.Account{{ID: 9911, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true, Credentials: map[string]any{"api_key": "test", "base_url": "https://api.example.test"}, Extra: map[string]any{"openai_passthrough": true}}}}
			accountRepo.accounts[0].Credentials["compact_model_mapping"] = map[string]any{"gpt-5.4": "gpt-5.4-compact"}
			upstream := newAstraProCapturedUpstream(astra200())
			billing := service.NewBillingCacheService(nil, nil, subs, nil, nil, nil, cfg, nil)
			t.Cleanup(billing.Stop)
			gateway := service.NewOpenAIGatewayService(accountRepo, nil, nil, nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, billing, upstream, &service.DeferredService{}, nil, nil, nil, channel, nil, nil, nil)
			h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing, service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
			h.subscriptionService = service.NewSubscriptionService(groups, subs, billing, nil, cfg)
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"gpt-5.5","input":"hello","stream":false}`))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 101, UserID: userID, User: &service.User{ID: userID, Status: service.StatusActive}, GroupID: &sourceID, Group: groups.groups[sourceID]})
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: userID})
			c.Set(string(middleware.ContextKeySubscription), sourceSub)
			h.Responses(c)
			_, ids, bodies := upstream.snapshot()
			require.Equal(t, []int64{9911}, ids, w.Body.String())
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			require.Len(t, bodies, 1)
			require.Equal(t, wireModel, gjson.GetBytes(bodies[0], "model").String(), "wire model and upstream restriction must agree after fallback")
		})
	}
}

func TestResponsesQuotaFallbackResolvesDestinationCompositeRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sourceID, destID, userID := int64(4201), int64(4202), int64(77)
	groups := &fallbackGroupRepo{groups: map[int64]*service.Group{
		sourceID: {ID: sourceID, Status: service.StatusActive, Platform: service.PlatformComposite, Hydrated: true, SubscriptionType: service.SubscriptionTypeSubscription, DailyLimitUSD: ptrFloat64(10), QuotaFallbackGroupID: &destID},
		destID:   {ID: destID, Status: service.StatusActive, Platform: service.PlatformComposite, Hydrated: true, SubscriptionType: service.SubscriptionTypeSubscription, DailyLimitUSD: ptrFloat64(100)},
	}}
	sourceSub := &service.UserSubscription{ID: 11, UserID: userID, GroupID: sourceID, Status: service.SubscriptionStatusActive, ExpiresAt: time.Now().Add(time.Hour), DailyUsageUSD: 20}
	destSub := &service.UserSubscription{ID: 22, UserID: userID, GroupID: destID, Status: service.SubscriptionStatusActive, ExpiresAt: time.Now().Add(time.Hour), DailyUsageUSD: 1}
	subs := &fallbackSubRepo{subscriptions: map[string]*service.UserSubscription{fmt.Sprintf("%d:%d", userID, sourceID): sourceSub, fmt.Sprintf("%d:%d", userID, destID): destSub}}
	cfg := &config.Config{RunMode: config.RunModeStandard}
	cfg.Default.RateMultiplier = 1
	accountRepo := &openAIWSFailoverHandlerAccountRepoStub{accounts: []service.Account{{ID: 9911, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true, Credentials: map[string]any{"api_key": "test", "base_url": "https://api.example.test", "model_mapping": map[string]any{"new-model": "new-model"}}, Extra: map[string]any{"openai_passthrough": true}}}}
	upstream := newAstraProCapturedUpstream(astra200())
	billing := service.NewBillingCacheService(nil, nil, subs, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	gateway := service.NewOpenAIGatewayService(accountRepo, nil, nil, nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, billing, upstream, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
	h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing, service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
	h.subscriptionService = service.NewSubscriptionService(groups, subs, billing, nil, cfg)
	routes := &quotaFallbackCompositeRoutes{routes: map[int64][]service.CompositeModelRoute{
		destID: {{GroupID: destID, PublicModel: "public-alias", MatchType: service.CompositeRouteMatchExact, TargetPlatform: service.PlatformOpenAI, Endpoint: service.CompositeRouteEndpointResponses, UpstreamModel: "new-model", Enabled: true}},
	}}
	h.compositeResolver = service.NewCompositeRouteResolver(routes)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"old-model","input":"hello","stream":false}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request = c.Request.WithContext(service.WithCompositeRouteDecision(c.Request.Context(), service.CompositeRouteDecision{Matched: true, PublicModel: "public-alias", TargetPlatform: service.PlatformOpenAI, UpstreamModel: "old-model"}))
	c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 101, UserID: userID, User: &service.User{ID: userID, Status: service.StatusActive}, GroupID: &sourceID, Group: groups.groups[sourceID]})
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: userID})
	c.Set(string(middleware.ContextKeySubscription), sourceSub)
	h.Responses(c)
	_, ids, bodies := upstream.snapshot()
	require.Equal(t, []int64{9911}, ids, w.Body.String())
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, "new-model", gjson.GetBytes(bodies[0], "model").String())
}

func TestResponsesQuotaFallbackHonorsDestinationImagePermission(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sourceID, destID, userID := int64(1001), int64(2001), int64(77)
	groups := &fallbackGroupRepo{groups: map[int64]*service.Group{
		sourceID: {ID: sourceID, Status: service.StatusActive, Platform: service.PlatformOpenAI, Hydrated: true, SubscriptionType: service.SubscriptionTypeSubscription, DailyLimitUSD: ptrFloat64(10), QuotaFallbackGroupID: &destID, AllowImageGeneration: true},
		destID:   {ID: destID, Status: service.StatusActive, Platform: service.PlatformOpenAI, Hydrated: true, SubscriptionType: service.SubscriptionTypeSubscription, DailyLimitUSD: ptrFloat64(100), AllowImageGeneration: false},
	}}
	sourceSub := &service.UserSubscription{ID: 11, UserID: userID, GroupID: sourceID, Status: service.SubscriptionStatusActive, ExpiresAt: time.Now().Add(time.Hour), DailyUsageUSD: 20}
	destSub := &service.UserSubscription{ID: 22, UserID: userID, GroupID: destID, Status: service.SubscriptionStatusActive, ExpiresAt: time.Now().Add(time.Hour), DailyUsageUSD: 1}
	subs := &fallbackSubRepo{subscriptions: map[string]*service.UserSubscription{fmt.Sprintf("%d:%d", userID, sourceID): sourceSub, fmt.Sprintf("%d:%d", userID, destID): destSub}}
	cfg := &config.Config{RunMode: config.RunModeStandard}
	billing := service.NewBillingCacheService(nil, nil, subs, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	gateway := service.NewOpenAIGatewayService(nil, nil, nil, nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, billing, nil, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
	h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing, service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
	h.subscriptionService = service.NewSubscriptionService(groups, subs, billing, nil, cfg)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5.5","input":"hello","tools":[{"type":"image_generation"}]}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 101, UserID: userID, User: &service.User{ID: userID, Status: service.StatusActive}, GroupID: &sourceID, Group: groups.groups[sourceID]})
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: userID})
	c.Set(string(middleware.ContextKeySubscription), sourceSub)
	h.Responses(c)
	require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())

	groups.groups[destID].AllowImageGeneration = true
	groups.groups[destID].ModelPolicyMode = service.GroupModelPolicyModeForce
	groups.groups[destID].ModelPolicyModel = "gpt-image-1"
	cfg.Gateway.ImageConcurrency = config.ImageConcurrencyConfig{Enabled: true, MaxConcurrentRequests: 1, OverflowMode: config.ImageConcurrencyOverflowModeReject}
	release, acquired := h.imageLimiter.Acquire(c.Request.Context(), true, 1, false, 0, 0)
	require.True(t, acquired)
	defer release()
	w = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5.5","input":"hello"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 102, UserID: userID, User: &service.User{ID: userID, Status: service.StatusActive}, GroupID: &sourceID, Group: groups.groups[sourceID]})
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: userID})
	c.Set(string(middleware.ContextKeySubscription), sourceSub)
	h.Responses(c)
	require.Equal(t, http.StatusTooManyRequests, w.Code, w.Body.String())
}

func TestCompositeQuotaFallbackRouteRejectsIncompatibleTarget(t *testing.T) {
	for _, endpoint := range []string{service.CompositeRouteEndpointResponses, service.CompositeRouteEndpointChatCompletions, service.CompositeRouteEndpointMessages} {
		t.Run(endpoint, func(t *testing.T) {
			groupID := int64(4202)
			routes := &quotaFallbackCompositeRoutes{routes: map[int64][]service.CompositeModelRoute{
				groupID: {{GroupID: groupID, PublicModel: "public-alias", MatchType: service.CompositeRouteMatchExact, TargetPlatform: service.PlatformAnthropic, Endpoint: endpoint, UpstreamModel: "claude-model", Enabled: true}},
			}}
			h := &OpenAIGatewayHandler{compositeResolver: service.NewCompositeRouteResolver(routes)}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
			c.Request = c.Request.WithContext(service.WithCompositeRouteDecision(c.Request.Context(), service.CompositeRouteDecision{Matched: true, PublicModel: "public-alias", TargetPlatform: service.PlatformOpenAI, UpstreamModel: "old-model"}))
			c.Set(quotaFallbackChangedGroupKey, true)
			key := &service.APIKey{GroupID: &groupID, Group: &service.Group{ID: groupID, Platform: service.PlatformComposite}}
			status := 0
			_, _, ok := h.resolveCompositeQuotaFallback(c, key, "old-model", []byte(`{"model":"old-model"}`), endpoint, false,
				func(_ *gin.Context, code int, _, _ string, _ bool) { status = code })
			require.False(t, ok)
			require.Equal(t, http.StatusBadRequest, status)
		})
	}
}

func TestCompositeQuotaFallbackRouteRebindsEachOpenAIEndpoint(t *testing.T) {
	for _, endpoint := range []string{service.CompositeRouteEndpointResponses, service.CompositeRouteEndpointChatCompletions, service.CompositeRouteEndpointMessages} {
		t.Run(endpoint, func(t *testing.T) {
			groupID := int64(4202)
			routes := &quotaFallbackCompositeRoutes{routes: map[int64][]service.CompositeModelRoute{
				groupID: {{GroupID: groupID, PublicModel: "public-alias", MatchType: service.CompositeRouteMatchExact, TargetPlatform: service.PlatformGrok, Endpoint: endpoint, UpstreamModel: "grok-4.3", Enabled: true}},
			}}
			h := &OpenAIGatewayHandler{compositeResolver: service.NewCompositeRouteResolver(routes)}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
			c.Request = c.Request.WithContext(service.WithCompositeRouteDecision(c.Request.Context(), service.CompositeRouteDecision{Matched: true, PublicModel: "public-alias", TargetPlatform: service.PlatformOpenAI, UpstreamModel: "old-model"}))
			c.Set(quotaFallbackChangedGroupKey, true)
			key := &service.APIKey{GroupID: &groupID, Group: &service.Group{ID: groupID, Platform: service.PlatformComposite}}
			model, body, ok := h.resolveCompositeQuotaFallback(c, key, "old-model", []byte(`{"model":"old-model"}`), endpoint, false,
				func(_ *gin.Context, _ int, _, message string, _ bool) {
					t.Errorf("unexpected route error: %s", message)
				})
			require.True(t, ok)
			require.Equal(t, "grok-4.3", model)
			require.Equal(t, model, gjson.GetBytes(body, "model").String())
			platform, resolved := service.ResolvedTargetPlatformFromContext(c.Request.Context())
			require.True(t, resolved)
			require.Equal(t, service.PlatformGrok, platform)
		})
	}
}
