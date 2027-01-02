package dao

import (
	"context"
	"time"

	"github.com/Laisky/errors/v2"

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

// Explicit equality predicates with concrete BSON scalar types keep values
// separate from query structure. Pointer fields preserve selected zero values
// while the zero filter remains an intentional unfiltered list.
type monitorEquality[T string | int64 | primitive.ObjectID] struct {
	Value T `bson:"$eq"`
}

func monitorEqual[T string | int64 | primitive.ObjectID](value T) *monitorEquality[T] {
	return &monitorEquality[T]{Value: value}
}

type monitorMongoFilter struct {
	Name    *monitorEquality[string]             `bson:"name,omitempty"`
	UID     *monitorEquality[int64]              `bson:"uid,omitempty"`
	ID      *monitorEquality[primitive.ObjectID] `bson:"_id,omitempty"`
	UserID  *monitorEquality[primitive.ObjectID] `bson:"user_id,omitempty"`
	AlertID *monitorEquality[primitive.ObjectID] `bson:"alert_id,omitempty"`
}

func (f monitorSelector) mongo() (monitorMongoFilter, error) {
	switch f.kind {
	case "":
		return monitorMongoFilter{}, nil
	case fieldName:
		return monitorMongoFilter{Name: monitorEqual(f.name)}, nil
	case fieldUid:
		return monitorMongoFilter{UID: monitorEqual(f.uid)}, nil
	case fieldDocumentID:
		return monitorMongoFilter{ID: monitorEqual(f.id)}, nil
	case fieldUserId:
		return monitorMongoFilter{UserID: monitorEqual(f.userID)}, nil
	case fieldAlertId:
		return monitorMongoFilter{AlertID: monitorEqual(f.alertID)}, nil
	case monitorPairSelector:
		return monitorMongoFilter{UserID: monitorEqual(f.userID), AlertID: monitorEqual(f.alertID)}, nil
	default:
		return monitorMongoFilter{}, errors.New("invalid monitor selector")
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
	filter, err := f.mongo()
	if err != nil {
		return monitorRawResult{err: err}
	}
	return d.db.GetCol(col).FindOne(ctx, filter)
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
	filter, err := f.mongo()
	if err != nil {
		return nil, err
	}
	return d.db.GetCol(col).Find(ctx, filter, opt)
}
func (d *Monitor) upsertMonitor(ctx context.Context, col string, f monitorSelector, doc bson.M) (*mongoLib.UpdateResult, error) {
	if f.kind == "" {
		return nil, errors.New("monitor upsert requires an explicit selector")
	}
	if d.pg != nil {
		return d.pg.upsert(ctx, col, f, doc)
	}
	filter, err := f.mongo()
	if err != nil {
		return nil, err
	}
	return d.db.GetCol(col).UpdateOne(ctx, filter, bson.M{mongoSetOnInsert: doc}, options.Update().SetUpsert(true))
}
func (d *Monitor) rotateMonitorAlert(ctx context.Context, id primitive.ObjectID, token, key string, modified time.Time) error {
	if d.pg != nil {
		return d.pg.rotate(ctx, id, token, key, modified)
	}
	_, err := d.GetAlertTypesCol().UpdateOne(ctx, bson.D{{Key: fieldDocumentID, Value: id}}, bson.M{mongoSet: bson.M{fieldPushToken: token, monitorJoinKeyField: key, fieldModifiedAt: modified}})
	return err
}
func (d *Monitor) deleteMonitorRelations(ctx context.Context, f monitorSelector) error {
	if f.kind == "" {
		return errors.New("monitor deletion requires an explicit selector")
	}
	if d.pg != nil {
		return d.pg.deleteRelations(ctx, f)
	}
	filter, err := f.mongo()
	if err != nil {
		return err
	}
	_, err = d.GetUserAlertRelationsCol().DeleteMany(ctx, filter)
	return err
}
