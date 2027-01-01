package mongodb

import (
	"context"
	"testing"
	"time"

	"dbbridge/internal/adapter/lifecycle"

	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func newLifecycleTestClient(t *testing.T) *mongo.Client {
	t.Helper()
	client, err := mongo.Connect(context.Background(), options.Client().ApplyURI("mongodb://127.0.0.1:27017"))
	if err != nil {
		t.Fatalf("create MongoDB client: %v", err)
	}
	return client
}

func TestClientReplacementDisconnectsPreviousClient(t *testing.T) {
	adapter := &Adapter{}
	oldClient := newLifecycleTestClient(t)
	newClient := newLifecycleTestClient(t)

	if err := adapter.installClient(oldClient, oldClient.Database("old_db")); err != nil {
		t.Fatalf("install old client: %v", err)
	}
	if err := adapter.installClient(newClient, newClient.Database("new_db")); err != nil {
		t.Fatalf("replace client: %v", err)
	}

	if got := adapter.clientHandle(); got != newClient {
		t.Fatal("replacement client was not installed")
	}
	if got := adapter.databaseHandle().Name(); got != "new_db" {
		t.Fatalf("database handle = %q, want new_db", got)
	}
	if err := oldClient.Ping(context.Background(), nil); err == nil {
		t.Fatal("old client remained usable after replacement")
	}

	if err := adapter.Close(); err != nil {
		t.Fatalf("close adapter: %v", err)
	}
	if adapter.clientHandle() != nil || adapter.databaseHandle() != nil {
		t.Fatal("adapter retained handles after close")
	}
	if err := adapter.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
}

func TestCloseClearsHandlesBeforeDisconnect(t *testing.T) {
	adapter := &Adapter{}
	client := newLifecycleTestClient(t)
	if err := adapter.installClient(client, client.Database("test_db")); err != nil {
		t.Fatalf("install client: %v", err)
	}

	if err := adapter.Close(); err != nil {
		t.Fatalf("close adapter: %v", err)
	}
	if adapter.clientHandle() != nil {
		t.Fatal("client handle was not cleared")
	}
	if adapter.databaseHandle() != nil {
		t.Fatal("database handle was not cleared")
	}
	if err := adapter.Close(); err != nil {
		t.Fatalf("close should be idempotent: %v", err)
	}
}

func TestCloseWaitsForActiveOperationLease(t *testing.T) {
	adapter := &Adapter{}
	adapter.operations.EndTransition(true)
	release, err := adapter.operations.Acquire()
	if err != nil {
		t.Fatalf("acquire operation lease: %v", err)
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- adapter.Close()
	}()

	deadline := time.After(time.Second)
	for {
		probeRelease, acquireErr := adapter.operations.Acquire()
		if acquireErr == lifecycle.ErrUnavailable {
			break
		}
		if acquireErr == nil {
			probeRelease()
		}
		select {
		case err := <-closeDone:
			t.Fatalf("Close returned before the active operation released: %v", err)
		case <-deadline:
			t.Fatal("Close did not enter its lifecycle transition")
		default:
			time.Sleep(time.Millisecond)
		}
	}

	select {
	case err := <-closeDone:
		t.Fatalf("Close returned while an operation lease was active: %v", err)
	default:
	}

	release()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close after lease release: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not finish after the active operation released")
	}
}
