package mongodb

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func TestMongoBackupRestoreRenameIntegration(t *testing.T) {
	uri := os.Getenv("DBBRIDGE_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("set DBBRIDGE_TEST_MONGO_URI to run MongoDB integration tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil { t.Fatalf("connect MongoDB: %v", err) }
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		if err := client.Disconnect(cleanupCtx); err != nil { t.Errorf("disconnect MongoDB: %v", err) }
	}()

	adapter := &Adapter{client: client, db: client.Database("dbbridge_integration"), brand: "MongoDB"}
	adapter.operations.EndTransition(true)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	sourceName, restoredName := "backup_source_"+suffix, "backup_restored_"+suffix
	var backupName string
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		_ = adapter.db.Collection(sourceName).Drop(cleanupCtx)
		_ = adapter.db.Collection(restoredName).Drop(cleanupCtx)
		if backupName != "" { _ = adapter.db.Collection(backupName).Drop(cleanupCtx) }
	}()

	source := adapter.db.Collection(sourceName)
	if _, err := source.InsertMany(ctx, []any{
		bson.D{{Key:"tenant", Value:"a"}, {Key:"value", Value:int32(1)}},
		bson.D{{Key:"tenant", Value:"b"}, {Key:"value", Value:int32(2)}},
	}); err != nil { t.Fatalf("insert source documents: %v", err) }
	if _, err := source.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key:"tenant", Value:int32(1)}},
		Options: options.Index().SetName("tenant_unique").SetUnique(true),
	}); err != nil { t.Fatalf("create source index: %v", err) }

	backupName, err = adapter.BackupTable(ctx, sourceName)
	if err != nil { t.Fatalf("backup collection: %v", err) }
	if exists, err := adapter.TableExists(ctx, sourceName); err != nil || exists {
		t.Fatalf("source after backup exists=%t err=%v, want absent", exists, err)
	}
	if exists, err := adapter.TableExists(ctx, backupName); err != nil || !exists {
		t.Fatalf("backup exists=%t err=%v, want present", exists, err)
	}
	if count, err := adapter.db.Collection(backupName).CountDocuments(ctx, bson.D{}); err != nil || count != 2 {
		t.Fatalf("backup count=%d err=%v, want 2", count, err)
	}
	indexes, err := adapter.db.Collection(backupName).Indexes().List(ctx)
	if err != nil { t.Fatalf("list backup indexes: %v", err) }
	var found bool
	for indexes.Next(ctx) {
		var index bson.M
		if err := indexes.Decode(&index); err != nil { t.Fatalf("decode backup index: %v", err) }
		if index["name"] == "tenant_unique" && index["unique"] == true { found = true }
	}
	if err := indexes.Err(); err != nil { t.Fatalf("iterate backup indexes: %v", err) }
	if err := indexes.Close(ctx); err != nil { t.Fatalf("close backup index cursor: %v", err) }
	if !found { t.Fatal("backup is missing original unique tenant index") }

	if err := adapter.RestoreFromBackup(ctx, backupName, restoredName); err != nil {
		t.Fatalf("restore collection: %v", err)
	}
	if count, err := adapter.db.Collection(restoredName).CountDocuments(ctx, bson.D{}); err != nil || count != 2 {
		t.Fatalf("restored count=%d err=%v, want 2", count, err)
	}
	if count, err := adapter.db.Collection(backupName).CountDocuments(ctx, bson.D{}); err != nil || count != 2 {
		t.Fatalf("backup should remain after restore; count=%d err=%v", count, err)
	}
}
