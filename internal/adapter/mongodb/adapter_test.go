package mongodb

import (
	"reflect"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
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

func TestBSONDateTimeSchemaType(t *testing.T) {
	if got := bsonTypeToSQL(primitive.DateTime(0)); got != "DATETIME" {
		t.Fatalf("BSON Date schema type = %q, want DATETIME", got)
	}
}

func TestNormalizeBSONDateTimePreservesMilliseconds(t *testing.T) {
	wantTime := time.Date(2026, 12, 30, 14, 15, 16, 123000000, time.UTC)
	got := normalizeBSONValue(primitive.NewDateTimeFromTime(wantTime))
	want := "2026-12-30 14:15:16.123"
	if got != want {
		t.Fatalf("normalized BSON Date = %#v, want %q", got, want)
	}
}

func TestNormalizeTimePreservesSubsecondPrecision(t *testing.T) {
	value := time.Date(2026, 12, 30, 14, 15, 16, 123456789, time.UTC)
	got := normalizeBSONValue(value)
	want := "2026-12-30 14:15:16.123456789"
	if got != want {
		t.Fatalf("normalized time.Time = %#v, want %q", got, want)
	}
}

func TestBSONDecimal128SchemaType(t *testing.T) {
	if got := bsonTypeToSQL(primitive.Decimal128{}); got != "DECIMAL" {
		t.Fatalf("BSON Decimal128 schema type = %q, want DECIMAL", got)
	}
}

func TestNormalizeBSONDecimal128PreservesPrecision(t *testing.T) {
	value, err := primitive.ParseDecimal128("12345678901234567890.1234567890123456")
	if err != nil {
		t.Fatalf("parse Decimal128: %v", err)
	}
	got := normalizeBSONValue(value)
	want := "12345678901234567890.1234567890123456"
	if got != want {
		t.Fatalf("normalized Decimal128 = %#v, want %q", got, want)
	}
}
