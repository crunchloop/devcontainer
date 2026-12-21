package events

const (
	TypeBuildStart     = "build.start"
	TypeBuildLog       = "build.log"
	TypeBuildLayer     = "build.layer"
	TypeBuildCompleted = "build.completed"
)

// BuildSource identifies where the build originated.
type BuildSource string

const (
	BuildSourceImage        BuildSource = "image"
	BuildSourceDockerfile   BuildSource = "dockerfile"
	BuildSourceCompose      BuildSource = "compose"
	BuildSourceFeatures     BuildSource = "features"
	BuildSourceUIDReconcile BuildSource = "uid_reconcile"
)

// BuildStartEvent fires once at the top of a build/pull operation.
type BuildStartEvent struct {
	Base
	Source BuildSource
	Ref    string // image ref being pulled, or build target tag
}

func (BuildStartEvent) EventType() string { return TypeBuildStart }

// BuildLogEvent carries a raw line of build/pull output. Stream is
// "stdout" or "stderr"; the docker build stream does not always
// distinguish, in which case Stream is "stdout".
//
// Under BuildKit, Line is a whole line of one step's output, and Vertex
// and VertexName name that step (the BuildKit vertex digest and its
// name). They match the Vertex and VertexName of the step's
// BuildLayerEvents, so lines can be joined to steps even when steps run
// in parallel. Both are empty for output not attributed to a BuildKit
// vertex (classic builder output, image pulls).
//
// Feature is set when the step installs a Dev Container feature (in a
// BuildKit build with Source BuildSourceFeatures): the feature's ID as
// written in devcontainer.json, e.g. "ghcr.io/devcontainers/features/go:1",
// or in the dependsOn that pulled it in. It is empty for every other step,
// and for output without a BuildKit vertex (classic builder).
//
// Line is the line's final state: output that redraws a line with a
// bare carriage return ("50%\r100%") is reported once, as the text
// written last ("100%"); a "\r\n" line ending is an ordinary line end,
// and a redraw that only wipes the line does not replace the one before.
//
// Progress marks a line that looks like a line of a progress meter
// drawn with plain newlines, such as wget's dot meter
// ("  1024K .......... .......... 50% 2.10M 1s"). Such lines are still
// delivered, so the raw output stays available; a consumer may fold a
// run of them per Vertex and Stream (keeping the last) or hide them.
// Detection is conservative: a line not recognized as a meter has
// Progress false.
type BuildLogEvent struct {
	Base
	Source     BuildSource
	Stream     string
	Line       string
	Vertex     string
	VertexName string
	Feature    string
	Progress   bool
}

func (BuildLogEvent) EventType() string { return TypeBuildLog }

// BuildLayerEvent carries per-layer pull/build progress. Status values:
// "pulling", "extracting", "cached", "done".
//
// For BuildKit step transitions, Vertex and VertexName are the step's
// vertex digest and name, as on BuildLogEvent. Both are empty for image
// pulls and classic builder output. Feature names the Dev Container
// feature the step installs, as on BuildLogEvent.
type BuildLayerEvent struct {
	Base
	Source     BuildSource
	LayerID    string
	Status     string
	Vertex     string
	VertexName string
	Feature    string
}

func (BuildLayerEvent) EventType() string { return TypeBuildLayer }

// BuildCompletedEvent fires when the build/pull completes successfully.
//
// Dropped is how many of the build's events the caller's channel did
// not receive because a channel on the way was full: build output is
// dropped rather than block the build on a slow consumer. It counts
// the events since the build started or since the build's previous
// BuildCompletedEvent (a build that pulls its base images first gets
// one per pull), and is zero when the consumer kept up. Drops this
// event cannot report (a build that fails before completing, or a
// BuildCompletedEvent that is dropped itself) are reported by a
// WarnEvent with Code WarnCodeEventsDropped instead. One case goes
// uncounted: events the runtime drops at the very end of a build,
// while the engine's internal buffer is still full, have no later
// event to carry their count (see runtime.BuildEvent.Dropped).
type BuildCompletedEvent struct {
	Base
	Source     BuildSource
	ImageID    string
	DurationMs int64
	Dropped    int
}

func (BuildCompletedEvent) EventType() string { return TypeBuildCompleted }
