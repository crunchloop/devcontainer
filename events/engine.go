package events

const TypeWarn = "engine.warn"

// WarnCodeEventsDropped is the WarnEvent Code that reports events the
// caller's channel did not receive because it was full. The engine
// never blocks on send, so a consumer that falls behind loses events;
// this warning says how many (in Dropped) where no BuildCompletedEvent
// or LifecycleCompletedEvent reported them already. The warning is sent
// ahead of the next event that fits, or when the operation ends, so a
// later drop does not hide it.
const WarnCodeEventsDropped = "events_dropped"

// WarnEvent is the catch-all surface for engine-level diagnostics that
// don't fit a more specific event. Code is a short stable tag (e.g.
// "compose_ports_ignored"); Message is human-readable detail.
type WarnEvent struct {
	Base
	Code    string
	Message string

	// Dropped is, for Code WarnCodeEventsDropped, how many events were
	// dropped since the previous such report. Zero for other codes.
	Dropped int
}

func (WarnEvent) EventType() string { return TypeWarn }
