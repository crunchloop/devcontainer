//go:build integration

package integration

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	devcontainer "github.com/crunchloop/devcontainer"
	"github.com/crunchloop/devcontainer/compose"
	"github.com/crunchloop/devcontainer/runtime"
	"github.com/crunchloop/devcontainer/runtime/docker"
)

// crashOnRestart runs the first time and, on every later start, writes
// 300 lines on stdout and one on stderr, then exits 3.
const crashOnRestart = `["sh", "-c", "if [ -f /tmp/started ]; then for i in $$(seq 1 300); do echo line $$i; done; sleep 0.05; echo 'fatal: bad config' >&2; exit 3; fi; touch /tmp/started; exec sleep 1000"]`

// A sidecar that fails to start surfaces as compose.PartialUpError,
// and ComposeServiceReport reads that service's exit code and its last
// output lines, bounded with the newest kept: one that crashes when an
// Up resumes the project, and one whose command cannot run at all.
func TestComposeServiceReport_FailedSidecar(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	for _, tc := range []struct {
		name     string
		command  string
		resume   bool
		exitCode int
		lastLine runtime.LogLine
	}{
		{
			name:     "exits when resumed",
			command:  crashOnRestart,
			resume:   true,
			exitCode: 3,
			lastLine: runtime.LogLine{Stream: "stderr", Text: "fatal: bad config"},
		},
		{
			name:     "never runs",
			command:  `["/no/such/binary"]`,
			exitCode: 127,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, rt := newEngineWith(t, devcontainer.EngineOptions{ComposeBackend: devcontainer.ComposeBackendNative})
			defer rt.Close()

			dir := t.TempDir()
			mustWrite(t, filepath.Join(dir, "docker-compose.yml"), fmt.Sprintf(`
services:
  app:
    image: %s
    command: ["sh", "-c", "while sleep 1000; do :; done"]
  db:
    image: %s
    command: %s
`, testImage, testImage, tc.command))
			mustWrite(t, filepath.Join(dir, ".devcontainer", "devcontainer.json"), `{
				"dockerComposeFile": "../docker-compose.yml",
				"service": "app",
				"runServices": ["db", "app"],
				"workspaceFolder": "/workspaces/proj"
			}`)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			opts := devcontainer.UpOptions{LocalWorkspaceFolder: dir, Recreate: true, SkipLifecycle: true}
			ws, err := eng.Up(ctx, opts)
			if tc.resume {
				if err != nil {
					t.Fatalf("first Up: %v", err)
				}
				defer func() {
					_ = eng.Down(context.Background(), ws, devcontainer.DownOptions{Remove: true, RemoveVolumes: true})
				}()
				stopService(ctx, t, rt, ws.Container.Labels[compose.LabelComposeProject], "db")
				opts.Recreate, opts.AdoptExisting = false, true
				_, err = eng.Up(ctx, opts)
			}
			var partial *compose.PartialUpError
			if !errors.As(err, &partial) {
				t.Fatalf("Up: want *compose.PartialUpError, got %T: %v", err, err)
			}
			defer removeProject(rt, partial.Project)
			if partial.Failed != "db" || partial.Project == "" {
				t.Fatalf("PartialUpError = %+v", partial)
			}

			report, err := eng.ComposeServiceReport(ctx, partial.Project, partial.Failed, runtime.LogTailOptions{Lines: 20, MaxBytes: 4096})
			if err != nil {
				t.Fatalf("ComposeServiceReport: %v", err)
			}
			if report.Service != "db" || report.ContainerID == "" || report.State == runtime.StateRunning {
				t.Errorf("report = %+v", report)
			}
			if report.ExitCode != tc.exitCode {
				t.Errorf("ExitCode = %d, want %d", report.ExitCode, tc.exitCode)
			}
			if report.RestartCount != 0 {
				t.Errorf("RestartCount = %d without a restart policy", report.RestartCount)
			}
			if tc.lastLine == (runtime.LogLine{}) {
				return
			}
			lines := report.Logs.Lines
			if len(lines) != 20 || !report.Logs.Truncated {
				t.Fatalf("logs = %d lines, truncated=%v; want 20, truncated", len(lines), report.Logs.Truncated)
			}
			if got := lines[len(lines)-1]; got != tc.lastLine {
				t.Errorf("last line = %+v, want %+v", got, tc.lastLine)
			}
			if got := lines[len(lines)-2]; got != (runtime.LogLine{Stream: "stdout", Text: "line 300"}) {
				t.Errorf("line before the last = %+v, want stdout line 300", got)
			}
		})
	}
}

// stopService stops a compose service's container.
func stopService(ctx context.Context, t *testing.T, rt *docker.Runtime, project, service string) {
	t.Helper()
	containers, err := rt.ListContainers(ctx, runtime.LabelFilter{Match: map[string]string{
		compose.LabelComposeProject: project,
		compose.LabelComposeService: service,
	}})
	if err != nil || len(containers) != 1 {
		t.Fatalf("%s/%s: %d containers, %v", project, service, len(containers), err)
	}
	if err := rt.StopContainer(ctx, containers[0].ID, runtime.StopOptions{Timeout: time.Second}); err != nil {
		t.Fatalf("StopContainer: %v", err)
	}
}

// removeProject removes a compose project's containers and network
// after an Up that never returned a Workspace.
func removeProject(rt *docker.Runtime, project string) {
	ctx := context.Background()
	containers, _ := rt.ListContainers(ctx, runtime.LabelFilter{Match: map[string]string{compose.LabelComposeProject: project}})
	for _, c := range containers {
		_ = rt.RemoveContainer(ctx, c.ID, runtime.RemoveOptions{Force: true})
	}
	_ = rt.RemoveNetwork(ctx, project+"_default")
}
