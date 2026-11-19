package mcp

import (
	"reflect"
	"testing"

	"github.com/mr-wheelkers/daleq/internal/client"
	"github.com/mr-wheelkers/daleq/internal/model"
)

func TestFailureLines(t *testing.T) {
	// The tail is the whole output here (LogSize 0), so nothing is asked of a daemon.
	v := model.View{Tail: "=== RUN TestX\n--- FAIL: TestX (0.00s)\n    x_test.go:12: got 1, want 2\nmain.go:3:1: warning: unused\nFAIL\nexit status 1\n"}
	got := FailureLines(client.Client{}, v, 5)
	if want := []string{"--- FAIL: TestX (0.00s)", "    x_test.go:12: got 1, want 2", "FAIL"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := FailureLines(client.Client{}, v, 1); !reflect.DeepEqual(got, []string{"--- FAIL: TestX (0.00s)"}) {
		t.Fatalf("first failure first: %q", got)
	}
	// Output without a line daleq knows as a failure: the end of it.
	v = model.View{Tail: "one\ntwo\n\nthree\n"}
	if got := FailureLines(client.Client{}, v, 2); !reflect.DeepEqual(got, []string{"two", "three"}) {
		t.Fatalf("got %q", got)
	}
}
