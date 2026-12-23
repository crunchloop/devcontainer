package devcontainer

import (
	"context"
	"errors"
	"testing"

	"github.com/crunchloop/devcontainer/compose"
	"github.com/crunchloop/devcontainer/runtime"
)

// reportRuntime is a fakeRuntime that lists compose containers by label
// and, when tails is set, tails their logs.
type reportRuntime struct {
	*fakeRuntime
	listed []runtime.Container
	filter runtime.LabelFilter
}

func (r *reportRuntime) ListContainers(ctx context.Context, filter runtime.LabelFilter) ([]runtime.Container, error) {
	r.filter = filter
	return r.listed, nil
}

type tailingRuntime struct {
	*reportRuntime
	tail runtime.LogTail
	opts runtime.LogTailOptions
}

func (r *tailingRuntime) ContainerLogTail(ctx context.Context, id string, opts runtime.LogTailOptions) (runtime.LogTail, error) {
	r.opts = opts
	return r.tail, nil
}

func TestComposeServiceReport_ReadsStateAndLogs(t *testing.T) {
	base := newFakeRuntime()
	base.containersByID["c1"] = &runtime.ContainerDetails{
		Container:    runtime.Container{ID: "c1", State: runtime.StateRestarting},
		ExitCode:     1,
		RestartCount: 4,
	}
	rt := &tailingRuntime{
		reportRuntime: &reportRuntime{fakeRuntime: base, listed: []runtime.Container{{ID: "c1"}}},
		tail:          runtime.LogTail{Lines: []runtime.LogLine{{Stream: "stderr", Text: "fatal: bad config"}}},
	}
	eng, err := New(EngineOptions{Runtime: rt})
	if err != nil {
		t.Fatal(err)
	}
	report, err := eng.ComposeServiceReport(context.Background(), "proj", "db", runtime.LogTailOptions{Lines: 5})
	if err != nil {
		t.Fatal(err)
	}
	if rt.filter.Match[compose.LabelComposeProject] != "proj" || rt.filter.Match[compose.LabelComposeService] != "db" {
		t.Errorf("filter=%v", rt.filter.Match)
	}
	if report.ContainerID != "c1" || report.State != runtime.StateRestarting || report.ExitCode != 1 || report.RestartCount != 4 {
		t.Errorf("report=%+v", report)
	}
	if rt.opts.Lines != 5 || len(report.Logs.Lines) != 1 || report.Logs.Lines[0].Text != "fatal: bad config" {
		t.Errorf("opts=%+v logs=%+v", rt.opts, report.Logs)
	}
}

func TestComposeServiceReport_WithoutALogTailerHasStateOnly(t *testing.T) {
	base := newFakeRuntime()
	base.containersByID["c1"] = &runtime.ContainerDetails{Container: runtime.Container{ID: "c1", State: runtime.StateExited}, ExitCode: 137}
	eng, _ := New(EngineOptions{Runtime: &reportRuntime{fakeRuntime: base, listed: []runtime.Container{{ID: "c1"}}}})
	report, err := eng.ComposeServiceReport(context.Background(), "proj", "db", runtime.LogTailOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if report.ExitCode != 137 || len(report.Logs.Lines) != 0 {
		t.Errorf("report=%+v", report)
	}
}

func TestComposeServiceReport_NoContainer(t *testing.T) {
	eng, _ := New(EngineOptions{Runtime: &reportRuntime{fakeRuntime: newFakeRuntime()}})
	_, err := eng.ComposeServiceReport(context.Background(), "proj", "db", runtime.LogTailOptions{})
	if !errors.Is(err, ErrServiceContainerNotFound) {
		t.Fatalf("err=%v, want ErrServiceContainerNotFound", err)
	}
}
