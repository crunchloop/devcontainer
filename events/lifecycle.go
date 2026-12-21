package events

const (
	TypeLifecycleStart     = "lifecycle.start"
	TypeLifecycleOutput    = "lifecycle.output"
	TypeLifecycleSkipped   = "lifecycle.skipped"
	TypeLifecycleCompleted = "lifecycle.completed"
)

// LifecycleStartEvent fires when a phase begins executing in the container.
// Phase is one of: "initialize", "onCreate", "updateContent", "postCreate",
// "postStart", "postAttach". Command is the resolved shell or argv string
// for display (may be the joined parallel form).
type LifecycleStartEvent struct {
	Base
	Phase   string
	Command string
}

func (LifecycleStartEvent) EventType() string { return TypeLifecycleStart }

// LifecycleOutputEvent carries one line of a lifecycle command's stdout or
// stderr, emitted as the command runs, after the command's
// LifecycleStartEvent and before its LifecycleCompletedEvent.
//
// Name is the command's name in the object form of a lifecycle command
// ({"name": "command", ...}), whose commands run in parallel; it is
// empty for the string and array forms. Lines of one command and stream
// arrive in order; lines of parallel commands interleave.
//
// Line has no trailing newline. Output is split into lines as build
// output is (see BuildLogEvent): partial writes are joined, a line
// longer than 16 KiB arrives in pieces of at most that size, a
// carriage-return redraw ("50%\r100%") is reported once as the text
// written last, and empty lines are dropped. Progress marks a line that
// looks like a line of a progress meter drawn with plain newlines, as
// on BuildLogEvent.
//
// initializeCommand runs on the host through the caller's
// HostExecutor, which returns its output when it exits: its lines
// arrive when the command has finished, stdout before stderr.
type LifecycleOutputEvent struct {
	Base
	Phase    string
	Name     string
	Stream   string // "stdout" or "stderr"
	Line     string
	Progress bool
}

func (LifecycleOutputEvent) EventType() string { return TypeLifecycleOutput }

// LifecycleSkippedEvent fires when a phase is skipped because its
// idempotency marker is already present. Reason is a short tag like
// "marker_present".
type LifecycleSkippedEvent struct {
	Base
	Phase  string
	Reason string
}

func (LifecycleSkippedEvent) EventType() string { return TypeLifecycleSkipped }

// LifecycleCompletedEvent fires when a lifecycle command finishes, one
// for each LifecycleStartEvent. ExitCode is the process exit; 0 on
// success, -1 when the command could not be run.
//
// Dropped is how many of the command's LifecycleOutputEvents the
// caller's channel did not receive because it was full: output is
// dropped rather than block the command on a slow consumer. It is zero
// when the consumer kept up. If this event is dropped too, its count is
// reported by a WarnEvent with Code WarnCodeEventsDropped instead.
type LifecycleCompletedEvent struct {
	Base
	Phase      string
	ExitCode   int
	DurationMs int64
	Dropped    int
}

func (LifecycleCompletedEvent) EventType() string { return TypeLifecycleCompleted }
