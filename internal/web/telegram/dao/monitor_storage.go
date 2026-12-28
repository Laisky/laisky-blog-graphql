package dao

import (
	"context"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	mongoLib "go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const monitorPairSelector = "pair"
const monitorJoinKeyField = "join_key"

// Exact finite selectors of the monitor domain. A zero-valued ID is a valid ID,
// not a wildcard; kind identifies which field is selected.
type monitorSelector struct {
	kind                string
	name                string
	uid                 int64
	id, userID, alertID primitive.ObjectID
}

func monitorName(name string) monitorSelector { return monitorSelector{kind: fieldName, name: name} }
func monitorUID[T ~int | ~int64](uid T) monitorSelector {
	return monitorSelector{kind: fieldUid, uid: int64(uid)}
}
func monitorObjectID(id primitive.ObjectID) monitorSelector {
	return monitorSelector{kind: fieldDocumentID, id: id}
}
func monitorUser(id primitive.ObjectID) monitorSelector {
	return monitorSelector{kind: fieldUserId, userID: id}
}
func monitorAlert(id primitive.ObjectID) monitorSelector {
	return monitorSelector{kind: fieldAlertId, alertID: id}
}
func monitorPair(user, alert primitive.ObjectID) monitorSelector {
	return monitorSelector{kind: monitorPairSelector, userID: user, alertID: alert}
}

func (f monitorSelector) mongo() bson.M {
	switch f.kind {
	case fieldName:
		return bson.M{fieldName: f.name}
	case fieldUid:
		return bson.M{fieldUid: f.uid}
	case fieldDocumentID:
		return bson.M{fieldDocumentID: f.id}
	case fieldUserId:
		return bson.M{fieldUserId: f.userID}
	case fieldAlertId:
		return bson.M{fieldAlertId: f.alertID}
	case monitorPairSelector:
		return bson.M{fieldUserId: f.userID, fieldAlertId: f.alertID}
	default:
		return bson.M{}
	}
}

type monitorRead struct {
	limit, skip                int64
	byID, credentialProjection bool
}
type monitorResult interface{ Decode(any) error }
type monitorCursor interface {
	Next(context.Context) bool
	Decode(any) error
	All(context.Context, any) error
	Err() error
	Close(context.Context) error
}

func (d *Monitor) monitorFirst(ctx context.Context, col string, f monitorSelector) monitorResult {
	if d.pg != nil {
		return d.pg.first(ctx, col, f)
	}
	return d.db.GetCol(col).FindOne(ctx, f.mongo())
}
func (d *Monitor) monitorFind(ctx context.Context, col string, f monitorSelector, reads ...monitorRead) (monitorCursor, error) {
	var r monitorRead
	if len(reads) > 0 {
		r = reads[0]
	}
	if d.pg != nil {
		return d.pg.find(ctx, col, f, r)
	}
	opt := options.Find()
	if r.skip != 0 {
		opt.SetSkip(r.skip)
	}
	if r.limit != 0 {
		opt.SetLimit(r.limit)
	}
	if r.byID {
		opt.SetSort(bson.D{{Key: fieldDocumentID, Value: 1}})
	}
	if r.credentialProjection {
		opt.SetProjection(bson.M{fieldDocumentID: 0, fieldName: 1, fieldPushToken: 1})
	}
	return d.db.GetCol(col).Find(ctx, f.mongo(), opt)
}
func (d *Monitor) upsertMonitor(ctx context.Context, col string, f monitorSelector, doc bson.M) (*mongoLib.UpdateResult, error) {
	if d.pg != nil {
		return d.pg.upsert(ctx, col, f, doc)
	}
	return d.db.GetCol(col).UpdateOne(ctx, f.mongo(), bson.M{mongoSetOnInsert: doc}, options.Update().SetUpsert(true))
}
func (d *Monitor) rotateMonitorAlert(ctx context.Context, id primitive.ObjectID, token, key string, modified time.Time) error {
	if d.pg != nil {
		return d.pg.rotate(ctx, id, token, key, modified)
	}
	_, err := d.GetAlertTypesCol().UpdateOne(ctx, bson.D{{Key: fieldDocumentID, Value: id}}, bson.M{mongoSet: bson.M{fieldPushToken: token, monitorJoinKeyField: key, fieldModifiedAt: modified}})
	return err
}
func (d *Monitor) deleteMonitorRelations(ctx context.Context, f monitorSelector) error {
	if d.pg != nil {
		return d.pg.deleteRelations(ctx, f)
	}
	_, err := d.GetUserAlertRelationsCol().DeleteMany(ctx, f.mongo())
	return err
}
