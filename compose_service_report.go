package devcontainer

import (
	"context"
	"errors"
	"fmt"

	"github.com/crunchloop/devcontainer/compose"
	"github.com/crunchloop/devcontainer/runtime"
)

// ServiceReport is the state of a compose service's container and the
// end of its output: what a caller shows when the service failed to
// start.
type ServiceReport struct {
	Project     string
	Service     string
	ContainerID string
	State       runtime.State
	// ExitCode is the container's last exit code (see
	// runtime.ContainerDetails.ExitCode).
	ExitCode int
	// RestartCount is how many times the daemon restarted it under its
	// restart policy.
	RestartCount int
	// Logs is the end of its output, empty when the backend does not
	// implement runtime.LogTailer.
	Logs runtime.LogTail
}

// ErrServiceContainerNotFound is returned by ComposeServiceReport when
// the project has no container for the service.
var ErrServiceContainerNotFound = errors.New("compose service has no container")

// ComposeServiceReport reads the state and the last output lines (within
// opts' bounds) of a compose project's service container. Pair it with
// compose.PartialUpError, which names the project and the service that
// failed:
//
//	var partial *compose.PartialUpError
//	if errors.As(err, &partial) {
//		report, _ := eng.ComposeServiceReport(ctx, partial.Project, partial.Failed, runtime.LogTailOptions{})
//	}
//
// The most recently created container of the service is read. Its state
// is read even when its logs cannot be.
func (e *Engine) ComposeServiceReport(ctx context.Context, project, service string, opts runtime.LogTailOptions) (*ServiceReport, error) {
	containers, err := e.runtime.ListContainers(ctx, runtime.LabelFilter{
		Match: map[string]string{
			compose.LabelComposeProject: project,
			compose.LabelComposeService: service,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("compose service %q: %w", service, err)
	}
	if len(containers) == 0 {
		return nil, fmt.Errorf("compose service %q of project %q: %w", service, project, ErrServiceContainerNotFound)
	}
	id := containers[0].ID
	details, err := e.runtime.InspectContainer(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("compose service %q: %w", service, err)
	}
	report := &ServiceReport{
		Project:      project,
		Service:      service,
		ContainerID:  details.ID,
		State:        details.State,
		ExitCode:     details.ExitCode,
		RestartCount: details.RestartCount,
	}
	if tailer, ok := e.runtime.(runtime.LogTailer); ok {
		logs, err := tailer.ContainerLogTail(ctx, id, opts)
		if err != nil {
			return report, fmt.Errorf("compose service %q logs: %w", service, err)
		}
		report.Logs = logs
	}
	return report, nil
}
