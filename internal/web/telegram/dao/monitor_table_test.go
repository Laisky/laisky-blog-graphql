package dao

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMonitorTableAllowlist(t *testing.T) {
	for col, want := range map[string]string{
		alertTypeColName:         "monitor.alert_types",
		usersColName:             "monitor.users",
		userAlertRelationColName: "monitor.user_alert_relations",
	} {
		got, err := monitorTable(col)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	for _, col := range []string{"", "monitor.users", "unknown", "USERS"} {
		got, err := monitorTable(col)
		require.Error(t, err)
		require.Empty(t, got)
	}
}
