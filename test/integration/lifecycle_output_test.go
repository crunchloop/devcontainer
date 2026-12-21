//go:build integration

package integration

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	devcontainer "github.com/crunchloop/devcontainer"
	"github.com/crunchloop/devcontainer/config"
	"github.com/crunchloop/devcontainer/events"
)

// lifecycleLine is the part of a LifecycleOutputEvent the test compares.
type lifecycleLine struct {
	Name, Stream, Line string
}

func lifecycleLines(evs []events.Event, phase string) map[string][]lifecycleLine {
	got := map[string][]lifecycleLine{}
	for _, ev := range evs {
		if o, ok := ev.(events.LifecycleOutputEvent); ok && o.Phase == phase {
			key := o.Name + "/" + o.Stream
			got[key] = append(got[key], lifecycleLine{o.Name, o.Stream, o.Line})
		}
	}
	return got
}

func drainEvents(ch chan events.Event) []events.Event {
	var evs []events.Event
	for {
		select {
		case ev := <-ch:
			evs = append(evs, ev)
		default:
			return evs
		}
	}
}

// TestLifecycleOutput_Streamed: lifecycle commands' output reaches the
// caller as LifecycleOutputEvents, per stream and per named command,
// from Up and from RunLifecycleWithOptions, and a failing command's
// output is also on its LifecycleError.
func TestLifecycleOutput_Streamed(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	eng, rt := newEngine(t)
	defer rt.Close()

	ws := writeWorkspace(t, `{
		"image": "`+testImage+`",
		"postCreateCommand": "printf 'one\\ntwo\\n'; printf 'oops\\n' >&2; printf '10%%\\r50%%\\r100%%\\n'",
		"postStartCommand": {
			"alpha": "echo from-alpha",
			"beta": "echo from-beta >&2"
		},
		"postAttachCommand": "echo attached; exit 4"
	}`)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	ch := make(chan events.Event, 1024)
	wsObj, err := eng.Up(ctx, devcontainer.UpOptions{
		LocalWorkspaceFolder: ws,
		Recreate:             true,
		Events:               ch,
	})
	if wsObj != nil {
		defer func() { _ = eng.Down(context.Background(), wsObj, devcontainer.DownOptions{Remove: true}) }()
	}
	var le *devcontainer.LifecycleError
	if !errors.As(err, &le) || le.Phase != config.LifecyclePostAttach || le.ExitCode != 4 || le.Stdout != "attached\n" {
		t.Fatalf("Up: got %v, want the postAttach *LifecycleError (exit 4, stdout \"attached\\n\")", err)
	}
	evs := drainEvents(ch)

	if got, want := lifecycleLines(evs, "postCreate"), map[string][]lifecycleLine{
		"/stdout": {{"", "stdout", "one"}, {"", "stdout", "two"}, {"", "stdout", "100%"}},
		"/stderr": {{"", "stderr", "oops"}},
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("postCreate lines:\n got %q\nwant %q", got, want)
	}
	if got, want := lifecycleLines(evs, "postStart"), map[string][]lifecycleLine{
		"alpha/stdout": {{"alpha", "stdout", "from-alpha"}},
		"beta/stderr":  {{"beta", "stderr", "from-beta"}},
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("postStart lines:\n got %q\nwant %q", got, want)
	}

	// postAttach runs every time: run it again on its own.
	err = eng.RunLifecycleWithOptions(ctx, wsObj, config.LifecyclePostAttach, devcontainer.RunLifecycleOptions{Events: ch})
	if !errors.As(err, &le) || le.ExitCode != 4 {
		t.Fatalf("RunLifecycleWithOptions: got %v, want *LifecycleError exit 4", err)
	}
	evs = drainEvents(ch)
	var types []string
	for _, ev := range evs {
		types = append(types, ev.EventType())
	}
	if want := []string{events.TypeLifecycleStart, events.TypeLifecycleOutput, events.TypeLifecycleCompleted}; !reflect.DeepEqual(types, want) {
		t.Fatalf("RunLifecycleWithOptions events %v, want %v", types, want)
	}
	if o := evs[1].(events.LifecycleOutputEvent); o.Line != "attached" || o.Stream != "stdout" {
		t.Errorf("output %+v, want stdout line \"attached\"", o)
	}
	if done := evs[2].(events.LifecycleCompletedEvent); done.ExitCode != 4 {
		t.Errorf("completed exit %d, want 4", done.ExitCode)
	}
}
