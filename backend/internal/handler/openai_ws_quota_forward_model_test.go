package handler

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/securityaudit"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type quotaFallbackCompositeRoutes struct {
	service.CompositeModelRouteRepository
	routes map[int64][]service.CompositeModelRoute
}

func (r *quotaFallbackCompositeRoutes) ListByGroup(_ context.Context, groupID int64, _ bool) ([]service.CompositeModelRoute, error) {
	return r.routes[groupID], nil
}

func TestWebSocketQuotaFallbackUsesFinalGroupForwardModel(t *testing.T) {
	sourceID, destinationID := int64(4201), int64(4202)
	source := &service.Group{
		ID: sourceID, Status: service.StatusActive, Platform: service.PlatformOpenAI,
		Hydrated: true, SubscriptionType: service.SubscriptionTypeSubscription,
		DailyLimitUSD: ptrFloat64(10), QuotaFallbackGroupID: &destinationID,
	}
	destination := &service.Group{
		ID: destinationID, Status: service.StatusActive, Platform: service.PlatformOpenAI,
		Hydrated: true, SubscriptionType: service.SubscriptionTypeSubscription,
		DailyLimitUSD: ptrFloat64(100), ModelPolicyMode: service.GroupModelPolicyModeForce,
		ModelPolicyModel: "gpt-5.3-codex-spark",
	}
	got := runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
		firstPayload: `{"type":"response.create","model":"gpt-5.5","input":"hello"}`,
		group:        source, fallbackGroup: destination,
		channelMapping:      map[string]string{"gpt-5.3-codex-spark": "gpt-5.4"},
		accountModelMapping: map[string]any{"gpt-5.4": "gpt-5.4"},
	})
	require.Len(t, got.upstreamPayloads, 1)
	require.Equal(t, "gpt-5.4", gjson.GetBytes(got.upstreamPayloads[0], "model").String())
}

func TestWebSocketQuotaFallbackResolvesDestinationCompositeRoute(t *testing.T) {
	sourceID, destinationID := int64(4201), int64(4202)
	source := &service.Group{
		ID: sourceID, Status: service.StatusActive, Platform: service.PlatformComposite,
		Hydrated: true, SubscriptionType: service.SubscriptionTypeSubscription,
		DailyLimitUSD: ptrFloat64(10), QuotaFallbackGroupID: &destinationID,
	}
	destination := &service.Group{
		ID: destinationID, Status: service.StatusActive, Platform: service.PlatformComposite,
		Hydrated: true, SubscriptionType: service.SubscriptionTypeSubscription,
		DailyLimitUSD: ptrFloat64(100),
	}
	for _, tc := range []struct{ platform, model string }{
		{service.PlatformOpenAI, "new-model"},
		{service.PlatformGrok, "grok-4.3"},
	} {
		t.Run(tc.platform, func(t *testing.T) {
			routes := &quotaFallbackCompositeRoutes{routes: map[int64][]service.CompositeModelRoute{
				sourceID:      {{GroupID: sourceID, PublicModel: "public-alias", MatchType: service.CompositeRouteMatchExact, TargetPlatform: service.PlatformOpenAI, Endpoint: service.CompositeRouteEndpointResponses, UpstreamModel: "old-model", Enabled: true}},
				destinationID: {{GroupID: destinationID, PublicModel: "public-alias", MatchType: service.CompositeRouteMatchExact, TargetPlatform: tc.platform, Endpoint: service.CompositeRouteEndpointResponses, UpstreamModel: tc.model, Enabled: true}},
			}}
			got := runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
				firstPayload: `{"type":"response.create","model":"public-alias","input":"hello"}`,
				group:        source, fallbackGroup: destination, accountPlatform: tc.platform,
				compositeResolver:   service.NewCompositeRouteResolver(routes),
				accountModelMapping: map[string]any{tc.model: tc.model},
			})
			require.Len(t, got.upstreamPayloads, 1)
			require.Equal(t, tc.model, gjson.GetBytes(got.upstreamPayloads[0], "model").String())
		})
	}
}

func TestWebSocketQuotaFallbackHonorsDestinationImagePermission(t *testing.T) {
	sourceID, destinationID := int64(4201), int64(4202)
	source := &service.Group{
		ID: sourceID, Status: service.StatusActive, Platform: service.PlatformOpenAI,
		Hydrated: true, SubscriptionType: service.SubscriptionTypeSubscription,
		DailyLimitUSD: ptrFloat64(10), QuotaFallbackGroupID: &destinationID, AllowImageGeneration: true,
	}
	destination := &service.Group{
		ID: destinationID, Status: service.StatusActive, Platform: service.PlatformOpenAI,
		Hydrated: true, SubscriptionType: service.SubscriptionTypeSubscription,
		DailyLimitUSD: ptrFloat64(100), AllowImageGeneration: false,
	}
	runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
		firstPayload: `{"type":"response.create","model":"gpt-5.5","input":"hello","tools":[{"type":"image_generation"}]}`,
		group:        source, fallbackGroup: destination,
		firstFrameCloseExpected: true, closeReason: service.ImageGenerationPermissionMessage(),
	})
}

func TestWebSocketQuotaFallbackChecksDestinationAudit(t *testing.T) {
	sourceID, destinationID := int64(4201), int64(4202)
	source := &service.Group{ID: sourceID, Status: service.StatusActive, Platform: service.PlatformOpenAI, Hydrated: true, SubscriptionType: service.SubscriptionTypeSubscription, DailyLimitUSD: ptrFloat64(10), QuotaFallbackGroupID: &destinationID}
	destination := &service.Group{ID: destinationID, Status: service.StatusActive, Platform: service.PlatformOpenAI, Hydrated: true, SubscriptionType: service.SubscriptionTypeSubscription, DailyLimitUSD: ptrFloat64(100)}
	runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
		firstPayload: `{"type":"response.create","model":"gpt-5.5","input":"hello"}`,
		group:        source, fallbackGroup: destination,
		securityAudit:           securityaudit.NewCoordinator(nil, &fallbackGroupAuditEngine{blockedGroup: destinationID}),
		firstFrameCloseExpected: true, expectAuditErrorFrame: true, closeStatus: 4403, closeReason: securityaudit.ErrorCodeBlocked,
	})
}
