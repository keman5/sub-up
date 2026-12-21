//go:build integration

package repository

import (
	"fmt"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

func (s *UsageLogRepoSuite) TestFirstTokenAveragesAcrossStats() {
	now := time.Now().UTC()
	user := mustCreateUser(s.T(), s.client, &service.User{Email: "first-token@test.com"})
	key := mustCreateApiKey(s.T(), s.client, &service.APIKey{UserID: user.ID, Key: "sk-first-token", Name: "key"})
	account := mustCreateAccount(s.T(), s.client, &service.Account{Name: "first-token"})
	first, second := 100, 300
	for i, ttft := range []*int{&first, &second, nil} {
		_, err := s.repo.Create(s.ctx, &service.UsageLog{
			UserID: user.ID, APIKeyID: key.ID, AccountID: account.ID,
			RequestID: fmt.Sprintf("first-token-%d", i), Model: "first-token-model",
			ActualCost: 1, FirstTokenMs: ttft, CreatedAt: now,
		})
		s.Require().NoError(err)
	}
	start, end := now.Add(-time.Hour), now.Add(time.Hour)
	userStats, err := s.repo.GetUserStatsAggregated(s.ctx, user.ID, start, end)
	s.Require().NoError(err)
	s.Require().Equal(200.0, userStats.AverageFirstTokenMs)
	keyStats, err := s.repo.GetAPIKeyStatsAggregated(s.ctx, key.ID, start, end)
	s.Require().NoError(err)
	s.Require().Equal(200.0, keyStats.AverageFirstTokenMs)
	accountStats, err := s.repo.GetAccountStatsAggregated(s.ctx, account.ID, start, end)
	s.Require().NoError(err)
	s.Require().Equal(200.0, accountStats.AverageFirstTokenMs)
	accountSummary, err := s.repo.GetAccountUsageStats(s.ctx, account.ID, start, end)
	s.Require().NoError(err)
	s.Require().Equal(200.0, accountSummary.Summary.AvgFirstTokenMs)
	presentedSummary, err := s.repo.GetAccountUsageStatsForView(s.ctx, account.ID, start, end, true)
	s.Require().NoError(err)
	s.Require().Equal(200.0, presentedSummary.Summary.AvgFirstTokenMs)
	modelStats, err := s.repo.GetModelStatsAggregated(s.ctx, "first-token-model", start, end)
	s.Require().NoError(err)
	s.Require().Equal(200.0, modelStats.AverageFirstTokenMs)
	globalStats, err := s.repo.GetGlobalStats(s.ctx, start, end)
	s.Require().NoError(err)
	s.Require().Equal(200.0, globalStats.AverageFirstTokenMs)
	emptyStats, err := s.repo.GetUserStatsAggregated(s.ctx, user.ID, end, end.Add(time.Hour))
	s.Require().NoError(err)
	s.Require().Zero(emptyStats.AverageFirstTokenMs)
	userDashboard, err := s.repo.GetUserDashboardStats(s.ctx, user.ID)
	s.Require().NoError(err)
	s.Require().Equal(200.0, userDashboard.AverageFirstTokenMs)
	keyDashboard, err := s.repo.GetAPIKeyDashboardStats(s.ctx, key.ID)
	s.Require().NoError(err)
	s.Require().Equal(200.0, keyDashboard.AverageFirstTokenMs)
	dashboard, err := s.repo.GetDashboardStatsWithRange(s.ctx, start, end)
	s.Require().NoError(err)
	s.Require().Equal(200.0, dashboard.AverageFirstTokenMs)
	view := &DashboardStats{}
	s.Require().NoError(s.repo.fillDashboardUsageStatsFromUsageLogsForView(s.ctx, view, start, end, now.Truncate(24*time.Hour), now, true))
	s.Require().Equal(200.0, view.AverageFirstTokenMs)
	aggregation := newDashboardAggregationRepositoryWithSQL(s.tx)
	s.Require().NoError(aggregation.AggregateRange(s.ctx, start, end))
	aggregated := &DashboardStats{}
	s.Require().NoError(s.repo.fillDashboardUsageStatsAggregated(s.ctx, aggregated, now.Truncate(24*time.Hour), now))
	s.Require().Equal(200.0, aggregated.AverageFirstTokenMs)
}
