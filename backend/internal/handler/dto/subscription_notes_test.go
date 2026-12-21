package dto

import (
	"encoding/json"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestSubscriptionUserNotesAreAdminOnly(t *testing.T) {
	sub := &service.UserSubscription{ID: 1, User: &service.User{ID: 2, Email: "user@example.com", Notes: "private admin note"}}
	adminJSON, err := json.Marshal(UserSubscriptionFromServiceAdmin(sub))
	require.NoError(t, err)
	var admin struct {
		User struct {
			Notes string `json:"notes"`
		} `json:"user"`
	}
	require.NoError(t, json.Unmarshal(adminJSON, &admin))
	require.Equal(t, "private admin note", admin.User.Notes)
	userJSON, err := json.Marshal(UserSubscriptionFromService(sub))
	require.NoError(t, err)
	require.NotContains(t, string(userJSON), "private admin note")
}
