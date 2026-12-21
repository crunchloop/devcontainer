package docker

import (
	"context"
	"fmt"

	"github.com/moby/moby/client"

	"github.com/crunchloop/devcontainer/runtime"
)

func (r *Runtime) PullImage(ctx context.Context, ref string, events chan<- runtime.BuildEvent) (runtime.ImageRef, error) {
	return r.pullImage(ctx, ref, newBuildEventSender(events))
}

// pullImage is PullImage sending through out, so a pull that is part of
// a build counts its drops with the build's other events.
func (r *Runtime) pullImage(ctx context.Context, ref string, out *buildEventSender) (runtime.ImageRef, error) {
	resp, err := r.api.ImagePull(ctx, ref, client.ImagePullOptions{})
	if err != nil {
		if isImageNotFound(err) {
			return runtime.ImageRef{}, &runtime.ImageNotFoundError{Ref: ref, Err: err}
		}
		return runtime.ImageRef{}, fmt.Errorf("ImagePull: %w", err)
	}
	defer resp.Close()

	// Stream JSON messages, mapping each to a BuildEvent. The iter is
	// driven by reading the underlying stream; finishing the iteration
	// is what proves the pull completed.
	for msg, mErr := range resp.JSONMessages(ctx) {
		if mErr != nil {
			return runtime.ImageRef{}, fmt.Errorf("pull stream: %w", mErr)
		}
		if msg.Error != nil {
			return runtime.ImageRef{}, fmt.Errorf("pull failed: %s", msg.Error.Message)
		}
		out.send(runtime.BuildEvent{
			Kind:    runtime.BuildEventPullProgress,
			Message: msg.Status,
			LayerID: msg.ID,
		})
	}

	// After the stream completes the image is present locally; resolve to
	// its digest+tags via inspect.
	inspectRes, err := r.api.ImageInspect(ctx, ref)
	if err != nil {
		return runtime.ImageRef{}, fmt.Errorf("ImageInspect %s: %w", ref, err)
	}
	out.send(runtime.BuildEvent{
		Kind:   runtime.BuildEventCompleted,
		Digest: inspectRes.ID,
	})
	return runtime.ImageRef{
		ID:   inspectRes.ID,
		Tags: inspectRes.RepoTags,
	}, nil
}

// buildEventSender sends one runtime call's BuildEvents to the caller's
// channel without ever blocking. An event that finds the channel full
// is dropped and counted, and the count goes out in the Dropped field
// of the next event that fits. Not safe for concurrent use; a nil
// sender, or one with a nil channel, discards everything.
type buildEventSender struct {
	ch      chan<- runtime.BuildEvent
	dropped int
}

func newBuildEventSender(ch chan<- runtime.BuildEvent) *buildEventSender {
	return &buildEventSender{ch: ch}
}

func (s *buildEventSender) send(ev runtime.BuildEvent) {
	if s == nil || s.ch == nil {
		return
	}
	ev.Dropped = s.dropped
	select {
	case s.ch <- ev:
		s.dropped = 0
	default:
		s.dropped++
	}
}
