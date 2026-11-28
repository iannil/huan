package plugin

import (
	"context"
	"testing"
)

// stubIncrementalHook verifies the IncrementalPostBuildHook contract is
// satisfiable and is discovered as a PostBuildHook too.
type stubIncrementalHook struct{ base }

func (stubIncrementalHook) OnOutputWritten(context.Context, string) error { return nil }

func (stubIncrementalHook) ProcessOutput(_ context.Context, _ string, delta OutputDelta) (OutputReport, error) {
	if delta.Full {
		return OutputReport{}, nil
	}
	return OutputReport{Unsettled: delta.Changed}, nil
}

var _ IncrementalPostBuildHook = stubIncrementalHook{}

func TestIncrementalPostBuildHookIsPostBuildHook(t *testing.T) {
	r := NewRegistry()
	if err := r.Register(stubIncrementalHook{base{"inc"}}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if got := Find[PostBuildHook](r); len(got) != 1 {
		t.Fatalf("Find[PostBuildHook] = %d plugins, want 1", len(got))
	}
	hooks := Find[IncrementalPostBuildHook](r)
	if len(hooks) != 1 {
		t.Fatalf("Find[IncrementalPostBuildHook] = %d plugins, want 1", len(hooks))
	}

	report, err := hooks[0].ProcessOutput(context.Background(), t.TempDir(), OutputDelta{Full: true})
	if err != nil || len(report.Unsettled) != 0 {
		t.Fatalf("full ProcessOutput = %+v, %v; want empty report", report, err)
	}
	delta := OutputDelta{Changed: []string{"a/index.html"}, Removed: []string{"b/index.html"}}
	report, err = hooks[0].ProcessOutput(context.Background(), t.TempDir(), delta)
	if err != nil {
		t.Fatalf("ProcessOutput: %v", err)
	}
	if len(report.Unsettled) != 1 || report.Unsettled[0] != "a/index.html" {
		t.Fatalf("Unsettled = %v, want [a/index.html]", report.Unsettled)
	}
}

// A plain PostBuildHook is not an IncrementalPostBuildHook.
type stubPlainPostBuildHook struct{ base }

func (stubPlainPostBuildHook) OnOutputWritten(context.Context, string) error { return nil }

func TestPlainPostBuildHookIsNotIncremental(t *testing.T) {
	var p Plugin = stubPlainPostBuildHook{base{"plain"}}
	if _, ok := p.(IncrementalPostBuildHook); ok {
		t.Fatal("a plugin without ProcessOutput must not satisfy IncrementalPostBuildHook")
	}
	if _, ok := p.(PostBuildHook); !ok {
		t.Fatal("stub must satisfy PostBuildHook")
	}
}
