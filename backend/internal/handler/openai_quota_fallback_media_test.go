package handler

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/securityaudit"
	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type fallbackGroupAuditEngine struct{ blockedGroup int64 }

func (*fallbackGroupAuditEngine) EffectiveMode() securityaudit.Mode {
	return securityaudit.ModeBlocking
}
func (*fallbackGroupAuditEngine) Enqueue(context.Context, securityaudit.Request) error { return nil }
func (e *fallbackGroupAuditEngine) Evaluate(_ context.Context, req securityaudit.Request) (*securityaudit.PromptDecision, error) {
	if req.GroupID != nil && *req.GroupID == e.blockedGroup {
		return &securityaudit.PromptDecision{Kind: securityaudit.DecisionBlock, ErrorCode: securityaudit.ErrorCodeBlocked, AllowNextStage: false}, nil
	}
	return &securityaudit.PromptDecision{Kind: securityaudit.DecisionAllow, AllowNextStage: true}, nil
}

func TestMediaQuotaFallbackChecksDestinationAudit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct{ name, path, body string }{
		{"embeddings", "/v1/embeddings", `{"model":"text-embedding-3-small","input":"hello"}`},
		{"images", "/v1/images/generations", `{"model":"gpt-image-1","prompt":"hello"}`},
		{"responses", "/v1/responses", `{"model":"gpt-5.5","input":"hello"}`},
		{"chat", "/v1/chat/completions", `{"model":"gpt-5.5","messages":[{"role":"user","content":"hello"}]}`},
		{"messages", "/v1/messages", `{"model":"gpt-5.5","max_tokens":10,"messages":[{"role":"user","content":"hello"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sourceID, destID, userID := int64(5001), int64(5002), int64(77)
			groups := &fallbackGroupRepo{groups: map[int64]*service.Group{
				sourceID: {ID: sourceID, Status: service.StatusActive, Platform: service.PlatformOpenAI, Hydrated: true, SubscriptionType: service.SubscriptionTypeSubscription, DailyLimitUSD: ptrFloat64(10), QuotaFallbackGroupID: &destID, AllowImageGeneration: true, AllowMessagesDispatch: true},
				destID:   {ID: destID, Status: service.StatusActive, Platform: service.PlatformOpenAI, Hydrated: true, SubscriptionType: service.SubscriptionTypeSubscription, DailyLimitUSD: ptrFloat64(100), AllowImageGeneration: true, AllowMessagesDispatch: true},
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
			h.securityAuditCoordinator = securityaudit.NewCoordinator(nil, &fallbackGroupAuditEngine{blockedGroup: destID})
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 101, UserID: userID, User: &service.User{ID: userID, Status: service.StatusActive}, GroupID: &sourceID, Group: groups.groups[sourceID]})
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: userID})
			c.Set(string(middleware.ContextKeySubscription), sourceSub)
			switch tc.name {
			case "images":
				h.Images(c)
			case "responses":
				h.Responses(c)
			case "chat":
				h.ChatCompletions(c)
			case "messages":
				h.Messages(c)
			default:
				h.Embeddings(c)
			}
			require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), securityaudit.ErrorCodeBlocked)
		})
	}
}

func TestMediaQuotaFallbackUsesDestinationGroup(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name, path, body string
		expectedStatus   int
	}{
		{"embeddings", "/v1/embeddings", `{"model":"text-embedding-3-small","input":"hello"}`, 0},
		{"images", "/v1/images/generations", `{"model":"gpt-image-1","prompt":"hello"}`, http.StatusForbidden},
		{"messages", "/v1/messages", `{"model":"gpt-5.5","max_tokens":10,"messages":[{"role":"user","content":"hello"}]}`, http.StatusForbidden},
		{"chat", "/v1/chat/completions", `{"model":"gpt-5.5","messages":[{"role":"user","content":"hello"}]}`, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sourceID, destID, userID := int64(1001), int64(2001), int64(77)
			groups := &fallbackGroupRepo{groups: map[int64]*service.Group{
				sourceID: {ID: sourceID, Status: service.StatusActive, Platform: service.PlatformOpenAI, Hydrated: true, SubscriptionType: service.SubscriptionTypeSubscription, DailyLimitUSD: ptrFloat64(10), QuotaFallbackGroupID: &destID, AllowImageGeneration: true, AllowMessagesDispatch: true},
				destID:   {ID: destID, Status: service.StatusActive, Platform: service.PlatformOpenAI, Hydrated: true, SubscriptionType: service.SubscriptionTypeSubscription, DailyLimitUSD: ptrFloat64(100), AllowImageGeneration: false},
			}}
			if tc.name == "chat" {
				groups.groups[destID].ModelPolicyMode = service.GroupModelPolicyModeForce
				groups.groups[destID].ModelPolicyModel = "gpt-image-1"
			}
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
			c.Request = httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 101, UserID: userID, User: &service.User{ID: userID, Status: service.StatusActive}, GroupID: &sourceID, Group: groups.groups[sourceID]})
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: userID})
			c.Set(string(middleware.ContextKeySubscription), sourceSub)
			switch tc.name {
			case "images":
				h.Images(c)
			case "messages":
				h.Messages(c)
			case "chat":
				h.ChatCompletions(c)
			default:
				h.Embeddings(c)
			}
			if tc.expectedStatus != 0 {
				require.Equal(t, tc.expectedStatus, w.Code, w.Body.String())
			} else {
				require.NotEqual(t, http.StatusTooManyRequests, w.Code, w.Body.String())
			}
			active, ok := middleware.GetAPIKeyFromContext(c)
			require.True(t, ok)
			require.Equal(t, destID, *active.GroupID)
		})
	}
}

func TestMediaQuotaFallbackUsesDestinationChannelModel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name, path, body, model, mapped string
		multipart                       bool
	}{
		{"embeddings", "/v1/embeddings", `{"model":"text-embedding-3-small","input":"hello"}`, "text-embedding-3-small", "text-embedding-3-large", false},
		{"images", "/v1/images/generations", `{"model":"gpt-image-1","prompt":"hello"}`, "gpt-image-1", "gpt-image-1.5", false},
		{"images-multipart", "/v1/images/edits", "", "gpt-image-1", "gpt-image-1.5", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sourceID, destID, userID := int64(3001), int64(3002), int64(77)
			groups := &fallbackGroupRepo{groups: map[int64]*service.Group{
				sourceID: {ID: sourceID, Status: service.StatusActive, Platform: service.PlatformOpenAI, Hydrated: true, SubscriptionType: service.SubscriptionTypeSubscription, DailyLimitUSD: ptrFloat64(10), QuotaFallbackGroupID: &destID, AllowImageGeneration: true},
				destID:   {ID: destID, Status: service.StatusActive, Platform: service.PlatformOpenAI, Hydrated: true, SubscriptionType: service.SubscriptionTypeSubscription, DailyLimitUSD: ptrFloat64(100), AllowImageGeneration: true},
			}}
			sourceSub := &service.UserSubscription{ID: 11, UserID: userID, GroupID: sourceID, Status: service.SubscriptionStatusActive, ExpiresAt: time.Now().Add(time.Hour), DailyUsageUSD: 20}
			destSub := &service.UserSubscription{ID: 22, UserID: userID, GroupID: destID, Status: service.SubscriptionStatusActive, ExpiresAt: time.Now().Add(time.Hour), DailyUsageUSD: 1}
			subs := &fallbackSubRepo{subscriptions: map[string]*service.UserSubscription{fmt.Sprintf("%d:%d", userID, sourceID): sourceSub, fmt.Sprintf("%d:%d", userID, destID): destSub}}
			cfg := &config.Config{RunMode: config.RunModeStandard}
			cfg.Default.RateMultiplier = 1
			channel := service.NewChannelService(&openAIWSUsageHandlerChannelRepoStub{channels: []service.Channel{
				{ID: 1, Status: service.StatusActive, GroupIDs: []int64{sourceID}, ModelMapping: map[string]map[string]string{service.PlatformOpenAI: {tc.model: "old-model"}}},
				{ID: 2, Status: service.StatusActive, GroupIDs: []int64{destID}, ModelMapping: map[string]map[string]string{service.PlatformOpenAI: {tc.model: tc.mapped}}},
			}, groupPlatforms: map[int64]string{sourceID: service.PlatformOpenAI, destID: service.PlatformOpenAI}}, nil, nil, nil, nil)
			accounts := &openAIWSFailoverHandlerAccountRepoStub{accounts: []service.Account{{ID: 9911, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true, Credentials: map[string]any{"api_key": "test", "base_url": "https://api.example.test"}, Extra: map[string]any{"openai_passthrough": true}}}}
			upstream := newAstraProCapturedUpstream(astra200())
			billing := service.NewBillingCacheService(nil, nil, subs, nil, nil, nil, cfg, nil)
			t.Cleanup(billing.Stop)
			gateway := service.NewOpenAIGatewayService(accounts, nil, nil, nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, billing, upstream, &service.DeferredService{}, nil, nil, nil, channel, nil, nil, nil)
			h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing, service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
			h.subscriptionService = service.NewSubscriptionService(groups, subs, billing, nil, cfg)
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			requestBody, contentType := []byte(tc.body), "application/json"
			if tc.multipart {
				var buffer bytes.Buffer
				writer := multipart.NewWriter(&buffer)
				require.NoError(t, writer.WriteField("model", tc.model))
				require.NoError(t, writer.WriteField("prompt", "hello"))
				file, err := writer.CreateFormFile("image", "input.png")
				require.NoError(t, err)
				_, err = file.Write([]byte("image payload"))
				require.NoError(t, err)
				require.NoError(t, writer.Close())
				requestBody, contentType = buffer.Bytes(), writer.FormDataContentType()
			}
			c.Request = httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(requestBody))
			c.Request.Header.Set("Content-Type", contentType)
			c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 101, UserID: userID, User: &service.User{ID: userID, Status: service.StatusActive}, GroupID: &sourceID, Group: groups.groups[sourceID]})
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: userID})
			c.Set(string(middleware.ContextKeySubscription), sourceSub)
			if strings.HasPrefix(tc.name, "images") {
				h.Images(c)
			} else {
				h.Embeddings(c)
			}
			_, ids, bodies := upstream.snapshot()
			require.Equal(t, []int64{9911}, ids, w.Body.String())
			require.Len(t, bodies, 1)
			if tc.multipart {
				boundary := strings.TrimPrefix(strings.SplitN(string(bodies[0]), "\r\n", 2)[0], "--")
				form, err := multipart.NewReader(bytes.NewReader(bodies[0]), boundary).ReadForm(1 << 20)
				require.NoError(t, err)
				t.Cleanup(func() { _ = form.RemoveAll() })
				require.Equal(t, []string{tc.mapped}, form.Value["model"])
				require.Len(t, form.File["image"], 1)
				file, err := form.File["image"][0].Open()
				require.NoError(t, err)
				payload, err := io.ReadAll(file)
				require.NoError(t, err)
				require.NoError(t, file.Close())
				require.Equal(t, "image payload", string(payload))
			} else {
				require.Equal(t, tc.mapped, gjson.GetBytes(bodies[0], "model").String())
			}
		})
	}
}

func TestMediaQuotaFallbackResolvesDestinationCompositeRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct{ name, path, body, endpoint, upstreamModel, sourcePlatform, targetPlatform string }{
		{"embeddings-composite", "/v1/embeddings", `{"model":"text-embedding-3-small","input":"hello"}`, service.CompositeRouteEndpointEmbeddings, "text-embedding-3-large", service.PlatformComposite, service.PlatformOpenAI},
		{"images-composite", "/v1/images/generations", `{"model":"gpt-image-1","prompt":"hello"}`, service.CompositeRouteEndpointImages, "gpt-image-1.5", service.PlatformComposite, service.PlatformOpenAI},
		{"embeddings-plain", "/v1/embeddings", `{"model":"text-embedding-3-small","input":"hello"}`, service.CompositeRouteEndpointEmbeddings, "text-embedding-3-large", service.PlatformOpenAI, service.PlatformOpenAI},
		{"images-plain", "/v1/images/generations", `{"model":"gpt-image-1","prompt":"hello"}`, service.CompositeRouteEndpointImages, "gpt-image-1.5", service.PlatformOpenAI, service.PlatformOpenAI},
		{"embeddings-incompatible", "/v1/embeddings", `{"model":"text-embedding-3-small","input":"hello"}`, service.CompositeRouteEndpointEmbeddings, "grok-4.3", service.PlatformComposite, service.PlatformGrok},
		{"images-incompatible", "/v1/images/generations", `{"model":"gpt-image-1","prompt":"hello"}`, service.CompositeRouteEndpointImages, "grok-4.3", service.PlatformComposite, service.PlatformGrok},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sourceID, destID, userID := int64(4001), int64(4002), int64(77)
			groups := &fallbackGroupRepo{groups: map[int64]*service.Group{
				sourceID: {ID: sourceID, Status: service.StatusActive, Platform: tc.sourcePlatform, Hydrated: true, SubscriptionType: service.SubscriptionTypeSubscription, DailyLimitUSD: ptrFloat64(10), QuotaFallbackGroupID: &destID, AllowImageGeneration: true},
				destID:   {ID: destID, Status: service.StatusActive, Platform: service.PlatformComposite, Hydrated: true, SubscriptionType: service.SubscriptionTypeSubscription, DailyLimitUSD: ptrFloat64(100), AllowImageGeneration: true},
			}}
			sourceSub := &service.UserSubscription{ID: 11, UserID: userID, GroupID: sourceID, Status: service.SubscriptionStatusActive, ExpiresAt: time.Now().Add(time.Hour), DailyUsageUSD: 20}
			destSub := &service.UserSubscription{ID: 22, UserID: userID, GroupID: destID, Status: service.SubscriptionStatusActive, ExpiresAt: time.Now().Add(time.Hour), DailyUsageUSD: 1}
			subs := &fallbackSubRepo{subscriptions: map[string]*service.UserSubscription{fmt.Sprintf("%d:%d", userID, sourceID): sourceSub, fmt.Sprintf("%d:%d", userID, destID): destSub}}
			cfg := &config.Config{RunMode: config.RunModeStandard}
			cfg.Default.RateMultiplier = 1
			accounts := &openAIWSFailoverHandlerAccountRepoStub{accounts: []service.Account{{ID: 9911, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true, Credentials: map[string]any{"api_key": "test", "base_url": "https://api.example.test"}, Extra: map[string]any{"openai_passthrough": true}}}}
			upstream := newAstraProCapturedUpstream(astra200())
			billing := service.NewBillingCacheService(nil, nil, subs, nil, nil, nil, cfg, nil)
			t.Cleanup(billing.Stop)
			gateway := service.NewOpenAIGatewayService(accounts, nil, nil, nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, billing, upstream, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
			h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing, service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
			h.subscriptionService = service.NewSubscriptionService(groups, subs, billing, nil, cfg)
			publicModel := gjson.Get(tc.body, "model").String()
			if tc.sourcePlatform == service.PlatformComposite {
				publicModel = "public-alias"
			}
			h.compositeResolver = service.NewCompositeRouteResolver(&quotaFallbackCompositeRoutes{routes: map[int64][]service.CompositeModelRoute{destID: {{GroupID: destID, PublicModel: publicModel, MatchType: service.CompositeRouteMatchExact, TargetPlatform: tc.targetPlatform, Endpoint: tc.endpoint, UpstreamModel: tc.upstreamModel, Enabled: true}}}})
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			c.Request.Header.Set("Content-Type", "application/json")
			if tc.sourcePlatform == service.PlatformComposite {
				c.Request = c.Request.WithContext(service.WithCompositeRouteDecision(c.Request.Context(), service.CompositeRouteDecision{Matched: true, PublicModel: publicModel, TargetPlatform: service.PlatformOpenAI, UpstreamModel: gjson.Get(tc.body, "model").String()}))
			}
			c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 101, UserID: userID, User: &service.User{ID: userID, Status: service.StatusActive}, GroupID: &sourceID, Group: groups.groups[sourceID]})
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: userID})
			c.Set(string(middleware.ContextKeySubscription), sourceSub)
			if strings.HasPrefix(tc.name, "images") {
				h.Images(c)
			} else {
				h.Embeddings(c)
			}
			_, ids, bodies := upstream.snapshot()
			if tc.sourcePlatform != service.PlatformComposite {
				require.Equal(t, http.StatusTooManyRequests, w.Code, w.Body.String())
				require.Empty(t, ids)
				active, ok := middleware.GetAPIKeyFromContext(c)
				require.True(t, ok)
				require.Equal(t, sourceID, *active.GroupID)
				return
			}
			if tc.targetPlatform != service.PlatformOpenAI {
				require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
				require.Empty(t, ids)
				return
			}
			require.Equal(t, []int64{9911}, ids, w.Body.String())
			require.Len(t, bodies, 1)
			require.Equal(t, tc.upstreamModel, gjson.GetBytes(bodies[0], "model").String())
		})
	}
}
