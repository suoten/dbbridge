package lifecycle

import (
	"errors"
	"testing"
	"time"
)

func TestGateWaitsForActiveOperationsBeforeTransition(t *testing.T) {
	var gate Gate
	gate.EndTransition(true)

	release, err := gate.Acquire()
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}

	transitionDone := make(chan struct{})
	go func() {
		gate.BeginTransition()
		gate.EndTransition(false)
		close(transitionDone)
	}()

	deadline := time.After(time.Second)
	for {
		probeRelease, acquireErr := gate.Acquire()
		if errors.Is(acquireErr, ErrUnavailable) {
			break
		}
		if acquireErr != nil {
			t.Fatalf("Acquire() while waiting for transition error = %v", acquireErr)
		}
		probeRelease()

		select {
		case <-deadline:
			t.Fatal("transition did not begin")
		default:
			time.Sleep(time.Millisecond)
		}
	}

	select {
	case <-transitionDone:
		t.Fatal("transition completed while an operation was active")
	default:
	}

	release()
	select {
	case <-transitionDone:
	case <-time.After(time.Second):
		t.Fatal("transition did not complete after operation release")
	}

	if _, err := gate.Acquire(); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Acquire() after unavailable transition error = %v, want %v", err, ErrUnavailable)
	}
}

func TestGateRejectsNewOperationsDuringTransition(t *testing.T) {
	var gate Gate
	gate.EndTransition(true)
	gate.BeginTransition()

	if _, err := gate.Acquire(); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Acquire() during transition error = %v, want %v", err, ErrUnavailable)
	}

	gate.EndTransition(true)
	release, err := gate.Acquire()
	if err != nil {
		t.Fatalf("Acquire() after transition error = %v", err)
	}
	release()
}

func TestGateReleaseIsIdempotent(t *testing.T) {
	var gate Gate
	gate.EndTransition(true)

	release, err := gate.Acquire()
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	release()
	release()

	gate.BeginTransition()
	gate.EndTransition(false)
}
