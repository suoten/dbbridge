package types

import (
	"errors"
	"strings"
	"testing"
)

func TestPartialWriteErrorReportsOutcomeAndUnwrapsCause(t *testing.T) {
	cause := errors.New("connection lost")
	err := &PartialWriteError{
		CommittedRows:    12,
		UncertainRows:    3,
		NotAttemptedRows: 5,
		TotalRows:        20,
		Err:              cause,
	}
	if !errors.Is(err, cause) {
		t.Fatal("PartialWriteError should unwrap its cause")
	}
	for _, want := range []string{"12/20", "3 uncertain", "5 not attempted"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Error() = %q, want it to contain %q", err, want)
		}
	}
}
