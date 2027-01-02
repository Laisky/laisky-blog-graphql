package dao

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

func TestMonitorMongoFilterLiteralEquality(t *testing.T) {
	a, b := primitive.NewObjectID(), primitive.NewObjectID()
	punctuation := "literal name.$[value]"
	for _, tc := range []struct {
		name     string
		selector monitorSelector
		want     bson.D
	}{
		{"unfiltered list", monitorSelector{}, bson.D{}},
		{"name literal", monitorName(punctuation), bson.D{{Key: fieldName, Value: bson.D{{Key: "$eq", Value: punctuation}}}}},
		{"empty name", monitorName(""), bson.D{{Key: fieldName, Value: bson.D{{Key: "$eq", Value: ""}}}}},
		{"zero uid", monitorUID(0), bson.D{{Key: fieldUid, Value: bson.D{{Key: "$eq", Value: int64(0)}}}}},
		{"zero id", monitorObjectID(primitive.NilObjectID), bson.D{{Key: fieldDocumentID, Value: bson.D{{Key: "$eq", Value: primitive.NilObjectID}}}}},
		{"user", monitorUser(a), bson.D{{Key: fieldUserId, Value: bson.D{{Key: "$eq", Value: a}}}}},
		{"alert", monitorAlert(b), bson.D{{Key: fieldAlertId, Value: bson.D{{Key: "$eq", Value: b}}}}},
		{"pair", monitorPair(a, b), bson.D{{Key: fieldUserId, Value: bson.D{{Key: "$eq", Value: a}}}, {Key: fieldAlertId, Value: bson.D{{Key: "$eq", Value: b}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filter, err := tc.selector.mongo()
			require.NoError(t, err)
			actual, err := bson.Marshal(filter)
			require.NoError(t, err)
			want, err := bson.Marshal(tc.want)
			require.NoError(t, err)
			require.Equal(t, want, actual)
		})
	}
	_, err := (monitorSelector{kind: "unknown"}).mongo()
	require.Error(t, err)
	d := &Monitor{}
	require.Error(t, d.monitorFirst(t.Context(), usersColName, monitorSelector{kind: "unknown"}).Decode(nil))
	_, err = d.monitorFind(t.Context(), usersColName, monitorSelector{kind: "unknown"})
	require.Error(t, err)
	_, err = d.upsertMonitor(t.Context(), usersColName, monitorSelector{}, nil)
	require.Error(t, err)
	require.Error(t, d.deleteMonitorRelations(t.Context(), monitorSelector{}))
}
