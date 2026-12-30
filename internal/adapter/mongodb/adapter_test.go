package mongodb

import (
	"reflect"
	"testing"

	"go.mongodb.org/mongo-driver/bson"
)

func TestMongoIndexDocumentValuePreservesCompoundKeyOrder(t *testing.T) {
	wantKeys := bson.D{
		{Key: "tenant_id", Value: int32(1)},
		{Key: "created_at", Value: int32(-1)},
	}
	raw, err := bson.Marshal(bson.D{
		{Key: "name", Value: "tenant_created"},
		{Key: "key", Value: wantKeys},
		{Key: "unique", Value: true},
	})
	if err != nil {
		t.Fatalf("marshal index definition: %v", err)
	}

	var index bson.D
	if err := bson.Unmarshal(raw, &index); err != nil {
		t.Fatalf("unmarshal index definition: %v", err)
	}
	value, ok := mongoIndexDocumentValue(index, "key")
	if !ok {
		t.Fatal("index key definition was not found")
	}
	gotKeys, ok := value.(bson.D)
	if !ok {
		t.Fatalf("index keys have type %T, want bson.D", value)
	}
	if !reflect.DeepEqual(gotKeys, wantKeys) {
		t.Fatalf("compound key order changed: got %#v, want %#v", gotKeys, wantKeys)
	}

	unique, ok := mongoIndexDocumentValue(index, "unique")
	if !ok || unique != true {
		t.Fatalf("unique option = %v, found=%v; want true", unique, ok)
	}
}

func TestMongoIndexDocumentValueMissingField(t *testing.T) {
	if value, ok := mongoIndexDocumentValue(bson.D{{Key: "name", Value: "idx"}}, "key"); ok {
		t.Fatalf("unexpected key value %v", value)
	}
}

func TestAppendMongoSchemaFieldPreservesFirstSeenOrder(t *testing.T) {
	fieldTypes := make(map[string]string)
	fieldOrder := make([]string, 0)

	appendMongoSchemaField(fieldTypes, &fieldOrder, "created_at", "2026-12-30")
	appendMongoSchemaField(fieldTypes, &fieldOrder, "_id", "ignored")
	appendMongoSchemaField(fieldTypes, &fieldOrder, "tenant_id", int32(7))
	appendMongoSchemaField(fieldTypes, &fieldOrder, "created_at", "later value")

	wantOrder := []string{"created_at", "_id", "tenant_id"}
	if !reflect.DeepEqual(fieldOrder, wantOrder) {
		t.Fatalf("field order = %#v, want %#v", fieldOrder, wantOrder)
	}
	if got := fieldTypes["_id"]; got != "OBJECTID" {
		t.Fatalf("_id type = %q, want OBJECTID", got)
	}
	if got := fieldTypes["created_at"]; got != bsonTypeToSQL("2026-12-30") {
		t.Fatalf("created_at type changed on duplicate: got %q", got)
	}
}
