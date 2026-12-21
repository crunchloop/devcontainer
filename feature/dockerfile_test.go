package feature

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crunchloop/devcontainer/config"
)

// fixtureFeature creates a small on-disk feature with the given id and
// returns its directory. Used to feed BuildPlan.Features.
func fixtureFeature(t *testing.T, id, version string) config.ResolvedFeature {
	t.Helper()
	dir := t.TempDir()
	body := `{"id":"` + id + `","version":"` + version + `","containerEnv":{"VARS_FROM_` + id + `":"hello"}}`
	if err := os.WriteFile(filepath.Join(dir, "devcontainer-feature.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "install.sh"), []byte("#!/bin/sh\nset -e\n# install "+id+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return config.ResolvedFeature{
		Ref:         "ghcr.io/test/" + id + ":" + version,
		ResolvedRef: "ghcr.io/test/" + id + "@sha256:deadbeef",
		Dir:         dir,
		SourceKind:  config.FeatureSourceOCI,
		Options:     map[string]any{"version": version},
		Metadata: config.FeatureMetadata{
			ID:      id,
			Version: version,
			ContainerEnv: map[string]string{
				"VARS_FROM_" + id: "hello",
			},
		},
	}
}

func TestGenerateBuildContext_WritesExpectedLayout(t *testing.T) {
	dst := t.TempDir()
	plan := BuildPlan{
		BaseImage:  "alpine:3.20",
		RemoteUser: "vscode",
		Features: []config.ResolvedFeature{
			fixtureFeature(t, "git", "1.0"),
			fixtureFeature(t, "node", "20"),
		},
	}
	if err := GenerateBuildContext(plan, dst); err != nil {
		t.Fatalf("GenerateBuildContext: %v", err)
	}

	// Dockerfile present.
	df, err := os.ReadFile(filepath.Join(dst, "Dockerfile"))
	if err != nil {
		t.Fatalf("Dockerfile: %v", err)
	}

	wantSubstrings := []string{
		"ARG _DEV_CONTAINERS_BASE_IMAGE=alpine:3.20",
		"FROM $_DEV_CONTAINERS_BASE_IMAGE",
		"COPY ./build-context/ /tmp/dc-features/",
		"# Feature 0: ghcr.io/test/git:1.0",
		`ENV VARS_FROM_git="hello"`,
		"RUN cd /tmp/dc-features/0",
		"# Feature 1: ghcr.io/test/node:20",
		"RUN cd /tmp/dc-features/1",
		"LABEL devcontainer.metadata=",
		"ARG _DEV_CONTAINERS_IMAGE_USER=vscode",
		"USER $_DEV_CONTAINERS_IMAGE_USER",
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(string(df), want) {
			t.Errorf("Dockerfile missing %q", want)
		}
	}
	// Frontend directive must not be reintroduced: buildkit treats it as
	// a hard frontend-pull requirement, which we don't supply credentials
	// for (no session) and which hangs behind broken registry mirrors.
	if strings.Contains(string(df), "# syntax=") {
		t.Errorf("Dockerfile must not declare a syntax= frontend; built-in is sufficient")
	}

	// Per-feature dirs populated with run.sh, feature.env, install.sh.
	for _, idx := range []string{"0", "1"} {
		for _, name := range []string{"run.sh", "feature.env", "install.sh", "devcontainer-feature.json"} {
			if _, err := os.Stat(filepath.Join(dst, "build-context", idx, name)); err != nil {
				t.Errorf("build-context/%s/%s missing: %v", idx, name, err)
			}
		}
	}

	// run.sh wraps the install with env-sourcing.
	runSh, _ := os.ReadFile(filepath.Join(dst, "build-context", "0", "run.sh"))
	if !strings.Contains(string(runSh), ". ../builtin.env") {
		t.Errorf("run.sh missing builtin.env source: %q", runSh)
	}
	if !strings.Contains(string(runSh), ". ./feature.env") {
		t.Errorf("run.sh missing feature.env source: %q", runSh)
	}

	// feature.env serialized options.
	envFile, _ := os.ReadFile(filepath.Join(dst, "build-context", "0", "feature.env"))
	if !strings.Contains(string(envFile), "VERSION='1.0'") {
		t.Errorf("feature.env missing VERSION: %q", envFile)
	}
}

func TestGenerateBuildContext_AlreadyInstalledSkipped(t *testing.T) {
	dst := t.TempDir()
	already := fixtureFeature(t, "git", "1.0")
	already.AlreadyInstalled = true
	already.Dir = "" // simulate not fetched

	plan := BuildPlan{
		BaseImage: "alpine:3.20",
		Features: []config.ResolvedFeature{
			already,
			fixtureFeature(t, "node", "20"),
		},
	}
	if err := GenerateBuildContext(plan, dst); err != nil {
		t.Fatalf("GenerateBuildContext: %v", err)
	}

	df, _ := os.ReadFile(filepath.Join(dst, "Dockerfile"))
	if !strings.Contains(string(df), "Feature 0: ghcr.io/test/git:1.0 (already installed in base image; skipped)") {
		t.Errorf("expected skip comment for already-installed feature, got\n%s", df)
	}
	if strings.Contains(string(df), "RUN cd /tmp/dc-features/0") {
		t.Errorf("already-installed feature should not have a RUN step:\n%s", df)
	}
	if !strings.Contains(string(df), "RUN cd /tmp/dc-features/1") {
		t.Errorf("normal feature missing RUN step:\n%s", df)
	}

	// 0/ dir not created.
	if _, err := os.Stat(filepath.Join(dst, "build-context", "0")); err == nil {
		t.Error("build-context/0 should not exist for already-installed feature")
	}
}

func TestGenerateBuildContext_RejectsUnfetchedFeature(t *testing.T) {
	dst := t.TempDir()
	plan := BuildPlan{
		BaseImage: "alpine:3.20",
		Features: []config.ResolvedFeature{
			{Ref: "ghcr.io/x/y:1", SourceKind: config.FeatureSourceOCI},
		},
	}
	if err := GenerateBuildContext(plan, dst); err == nil {
		t.Fatal("expected error for unfetched feature")
	}
}

func TestBuildPlan_HasWork(t *testing.T) {
	if (BuildPlan{}).HasWork() {
		t.Error("empty plan should not have work")
	}
	full := BuildPlan{Features: []config.ResolvedFeature{fixtureFeature(t, "x", "1")}}
	if !full.HasWork() {
		t.Error("plan with one feature should have work")
	}
	allInstalled := BuildPlan{Features: []config.ResolvedFeature{
		{AlreadyInstalled: true},
		{AlreadyInstalled: true},
	}}
	if allInstalled.HasWork() {
		t.Error("plan with all-already-installed should not have work")
	}
}

func TestBuildMetadataLabel_Shape(t *testing.T) {
	plan := BuildPlan{
		BaseImage:  "alpine:3.20",
		RemoteUser: "vscode",
		Features: []config.ResolvedFeature{
			fixtureFeature(t, "git", "1.0"),
		},
	}
	got, err := buildMetadataLabel(plan)
	if err != nil {
		t.Fatalf("buildMetadataLabel: %v", err)
	}
	// Feature entry + final config entry.
	str := string(got)
	if !strings.HasPrefix(str, "[") || !strings.HasSuffix(str, "]") {
		t.Errorf("expected JSON array, got %s", str)
	}
	if !strings.Contains(str, `"id":"git"`) {
		t.Errorf("expected git id in label: %s", str)
	}
	if !strings.Contains(str, `"resolvedRef":"ghcr.io/test/git@sha256:deadbeef"`) {
		t.Errorf("expected resolved digest in label: %s", str)
	}
	if !strings.Contains(str, `"remoteUser":"vscode"`) {
		t.Errorf("expected final config remoteUser entry in label: %s", str)
	}
}

func TestParseMetadataLabel_RoundTrip(t *testing.T) {
	plan := BuildPlan{
		BaseImage: "alpine:3.20",
		Features: []config.ResolvedFeature{
			fixtureFeature(t, "git", "1.0"),
			fixtureFeature(t, "node", "20"),
		},
	}
	raw, _ := buildMetadataLabel(plan)
	parsed, err := ParseMetadataLabel(string(raw))
	if err != nil {
		t.Fatalf("ParseMetadataLabel: %v", err)
	}
	// Expect the two feature entries plus the final no-ID resolved-config
	// entry — the latter carries user mergeable overrides and must not be
	// dropped on round-trip.
	if len(parsed) != 3 {
		t.Fatalf("expected 3 entries back (2 features + final config), got %d (raw=%s)", len(parsed), raw)
	}
	if parsed[0].ID != "git" || parsed[1].ID != "node" {
		t.Errorf("got %+v", parsed)
	}
	if parsed[2].ID != "" {
		t.Errorf("expected final entry to have no ID, got %q", parsed[2].ID)
	}
}

// TestParseMetadataLabel_ResolvedRefSurvivesRebuild: the artifact a
// label entry records is what the lockfile checks a baked feature
// against, so it must survive parsing and being carried into the label
// of an image built on top.
func TestParseMetadataLabel_ResolvedRefSurvivesRebuild(t *testing.T) {
	const ref = "ghcr.io/x/git@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	base, err := ParseMetadataLabel(`[{"id":"git","version":"1.0","resolvedRef":"` + ref + `"}]`)
	if err != nil {
		t.Fatal(err)
	}
	if base[0].ResolvedRef != ref {
		t.Fatalf("parsed ResolvedRef = %q, want %q", base[0].ResolvedRef, ref)
	}
	raw, err := buildMetadataLabel(BuildPlan{BaseImage: "base", BaseImageMetadata: base,
		Features: []config.ResolvedFeature{fixtureFeature(t, "node", "20")}})
	if err != nil {
		t.Fatal(err)
	}
	rebuilt, err := ParseMetadataLabel(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	if rebuilt[0].ID != "git" || rebuilt[0].ResolvedRef != ref {
		t.Errorf("carried entry = %+v, want git at %s", rebuilt[0], ref)
	}
}

// TestMetadataLabel_RecordsDependsOn: a newly installed feature's entry
// records its dependsOn, as {} when it has none, so a build on top
// knows the image carries those dependencies; an older label without
// it parses as unrecorded (nil), and both survive a rebuild as written.
func TestMetadataLabel_RecordsDependsOn(t *testing.T) {
	git := fixtureFeature(t, "git", "1.0")
	node := fixtureFeature(t, "node", "20")
	node.Metadata.DependsOn = map[string]map[string]any{"ghcr.io/test/git:1": {}}
	raw, err := buildMetadataLabel(BuildPlan{BaseImage: "base", Features: []config.ResolvedFeature{git, node}})
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseMetadataLabel(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	if parsed[0].DependsOn == nil || len(parsed[0].DependsOn) != 0 {
		t.Errorf("git dependsOn = %#v, want recorded and empty", parsed[0].DependsOn)
	}
	if _, ok := parsed[1].DependsOn["ghcr.io/test/git:1"]; !ok {
		t.Errorf("node dependsOn = %#v, want ghcr.io/test/git:1", parsed[1].DependsOn)
	}

	old, err := ParseMetadataLabel(`[{"id":"git","version":"1.0"}]`)
	if err != nil {
		t.Fatal(err)
	}
	if old[0].DependsOn != nil {
		t.Errorf("older label dependsOn = %#v, want nil (unrecorded)", old[0].DependsOn)
	}
	raw, err = buildMetadataLabel(BuildPlan{BaseImage: "base", BaseImageMetadata: append(old, parsed[0])})
	if err != nil {
		t.Fatal(err)
	}
	rebuilt, err := ParseMetadataLabel(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	if rebuilt[0].DependsOn != nil || rebuilt[1].DependsOn == nil {
		t.Errorf("rebuilt dependsOn = %#v, %#v; want nil, recorded", rebuilt[0].DependsOn, rebuilt[1].DependsOn)
	}
}

func TestParseMetadataLabel_PreservesFinalEntryFields(t *testing.T) {
	// Reference behavior: the final no-ID resolved-config entry carries
	// remoteUser/containerUser. ParseMetadataLabel must round-trip them
	// — this is the primary symptom of issue #20.
	label := `[{"id":"common-utils","version":"2"},{"remoteUser":"vscode","containerUser":"vscode"}]`
	parsed, err := ParseMetadataLabel(label)
	if err != nil {
		t.Fatalf("ParseMetadataLabel: %v", err)
	}
	if len(parsed) != 2 {
		t.Fatalf("want 2 entries, got %d", len(parsed))
	}
	if parsed[1].RemoteUser != "vscode" || parsed[1].ContainerUser != "vscode" {
		t.Errorf("final entry: got remoteUser=%q containerUser=%q", parsed[1].RemoteUser, parsed[1].ContainerUser)
	}
}

func TestParseMetadataLabel_AllFieldsRoundTrip(t *testing.T) {
	label := `[{
		"id":"x",
		"remoteUser":"u",
		"containerUser":"u",
		"userEnvProbe":"none",
		"waitFor":"postStart",
		"shutdownAction":"stopContainer",
		"updateRemoteUserUID":true,
		"init":true,
		"privileged":false,
		"overrideCommand":false,
		"containerEnv":{"K":"v"},
		"remoteEnv":{"R":"e"},
		"capAdd":["SYS_PTRACE"],
		"securityOpt":["seccomp=unconfined"],
		"entrypoint":"/bin/x",
		"mounts":[{"type":"bind","source":"/h","target":"/c"}],
		"hostRequirements":{"cpus":2,"memory":"4gb"},
		"postCreateCommand":"echo hi"
	}]`
	parsed, err := ParseMetadataLabel(label)
	if err != nil {
		t.Fatalf("ParseMetadataLabel: %v", err)
	}
	if len(parsed) != 1 {
		t.Fatalf("want 1 entry, got %d", len(parsed))
	}
	e := parsed[0]
	if e.RemoteUser != "u" || e.ContainerUser != "u" || e.UserEnvProbe != "none" {
		t.Errorf("scalar fields: %+v", e)
	}
	if e.UpdateRemoteUserUID == nil || !*e.UpdateRemoteUserUID {
		t.Errorf("UpdateRemoteUserUID = %v", e.UpdateRemoteUserUID)
	}
	if e.Init == nil || !*e.Init {
		t.Errorf("Init = %v", e.Init)
	}
	if len(e.Mounts) != 1 || e.Mounts[0].Target != "/c" {
		t.Errorf("Mounts = %+v", e.Mounts)
	}
	if e.HostRequirements == nil || e.HostRequirements.CPUs != 2 {
		t.Errorf("HostRequirements = %+v", e.HostRequirements)
	}
	if e.PostCreateCommand.Single == nil || e.PostCreateCommand.Single.Shell != "echo hi" {
		t.Errorf("PostCreateCommand = %+v", e.PostCreateCommand)
	}
}

func TestParseMetadataLabel_Empty(t *testing.T) {
	got, err := ParseMetadataLabel("")
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Errorf("got %v, want nil", got)
	}
}

// The metadata LABEL must carry ${...} literally: the Dockerfile parser
// expands variables inside double quotes, so an unescaped
// "dind-var-lib-docker-${devcontainerId}" mount source was stored as
// "dind-var-lib-docker-" and every later read of the label lost the
// per-workspace volume name.
func TestGenerateBuildContext_LabelKeepsDollarLiteral(t *testing.T) {
	f := fixtureFeature(t, "dind", "2.0")
	f.Metadata.Mounts = []config.Mount{{
		Type:   config.MountVolume,
		Source: "dind-var-lib-docker-${devcontainerId}",
		Target: "/var/lib/docker",
	}}
	dst := t.TempDir()
	if err := GenerateBuildContext(BuildPlan{BaseImage: "alpine:3.20", Features: []config.ResolvedFeature{f}}, dst); err != nil {
		t.Fatalf("GenerateBuildContext: %v", err)
	}
	df, err := os.ReadFile(filepath.Join(dst, "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	var label string
	for _, line := range strings.Split(string(df), "\n") {
		if strings.HasPrefix(line, "LABEL "+MetadataLabel+"=") {
			label = line
		}
	}
	if label == "" {
		t.Fatalf("no metadata LABEL line in:\n%s", df)
	}
	if strings.Count(label, "$") != strings.Count(label, `\$`) {
		t.Errorf("LABEL has an unescaped $: %s", label)
	}
	if !strings.Contains(label, `dind-var-lib-docker-\${devcontainerId}`) {
		t.Errorf("LABEL lost the mount source variable: %s", label)
	}
}

func TestDockerfileLiteral(t *testing.T) {
	for in, want := range map[string]string{
		`plain`:            `"plain"`,
		`a${b}c`:           `"a\${b}c"`,
		`$HOME and "q" \x`: `"\$HOME and \"q\" \\x"`,
	} {
		if got := dockerfileLiteral(in); got != want {
			t.Errorf("dockerfileLiteral(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestGenerateBuildContext_BuiltinEnvNamesUsers(t *testing.T) {
	cases := []struct {
		name                     string
		remoteUser, containerUsr string
		want                     string
	}{
		{"both", "vscode", "app", "_CONTAINER_USER='app'\n_REMOTE_USER='vscode'\n"},
		{"remote defaults to container", "", "app", "_CONTAINER_USER='app'\n_REMOTE_USER='app'\n"},
		{"neither is root", "", "", "_CONTAINER_USER='root'\n_REMOTE_USER='root'\n"},
		{"remote only", "vscode", "", "_CONTAINER_USER='root'\n_REMOTE_USER='vscode'\n"},
		{"quoted", "it's", "", `_CONTAINER_USER='root'` + "\n" + `_REMOTE_USER='it'\''s'` + "\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dst := t.TempDir()
			plan := BuildPlan{
				BaseImage:     "alpine:3.20",
				RemoteUser:    tc.remoteUser,
				ContainerUser: tc.containerUsr,
				Features:      []config.ResolvedFeature{fixtureFeature(t, "git", "1.0")},
			}
			if err := GenerateBuildContext(plan, dst); err != nil {
				t.Fatalf("GenerateBuildContext: %v", err)
			}
			got, err := os.ReadFile(filepath.Join(dst, "build-context", "builtin.env"))
			if err != nil {
				t.Fatalf("builtin.env: %v", err)
			}
			if string(got) != tc.want {
				t.Errorf("builtin.env = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestFeatureUsers_Resolution pins the reference CLI's order
// (findContainerUsers): devcontainer.json, then the base image's
// metadata entries (last wins), then the compose service's user, then
// the image's USER, then root; remoteUser defaults to containerUser.
func TestFeatureUsers_Resolution(t *testing.T) {
	meta := func(container, remote string) config.FeatureMetadata {
		return config.FeatureMetadata{ContainerUser: container, RemoteUser: remote}
	}
	cases := []struct {
		name                      string
		plan                      BuildPlan
		wantContainer, wantRemote string
	}{
		{"nothing is root", BuildPlan{}, "root", "root"},
		{"image user", BuildPlan{ImageUser: "node"}, "node", "node"},
		{"image user:group", BuildPlan{ImageUser: "node:staff"}, "node", "node"},
		{"image numeric uid:gid", BuildPlan{ImageUser: "1000:1000"}, "1000", "1000"},
		{"compose user beats image", BuildPlan{ComposeServiceUser: "app", ImageUser: "node"}, "app", "app"},
		{"base metadata remoteUser", BuildPlan{BaseImageMetadata: []config.FeatureMetadata{meta("", "vscode")}}, "root", "vscode"},
		{"base metadata remoteUser over image user", BuildPlan{ImageUser: "node", BaseImageMetadata: []config.FeatureMetadata{meta("", "vscode")}}, "node", "vscode"},
		{"base metadata containerUser beats compose and image", BuildPlan{ComposeServiceUser: "app", ImageUser: "node", BaseImageMetadata: []config.FeatureMetadata{meta("dev", "")}}, "dev", "dev"},
		{"base metadata last wins", BuildPlan{BaseImageMetadata: []config.FeatureMetadata{meta("a", "ra"), meta("b", ""), meta("", "rc")}}, "b", "rc"},
		{"config beats base metadata", BuildPlan{ContainerUser: "cfg", RemoteUser: "rcfg", BaseImageMetadata: []config.FeatureMetadata{meta("dev", "vscode")}}, "cfg", "rcfg"},
		{"config containerUser, base remoteUser", BuildPlan{ContainerUser: "cfg", BaseImageMetadata: []config.FeatureMetadata{meta("", "vscode")}}, "cfg", "vscode"},
		{"config remoteUser, base containerUser", BuildPlan{RemoteUser: "rcfg", ImageUser: "node", BaseImageMetadata: []config.FeatureMetadata{meta("dev", "")}}, "dev", "rcfg"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, r := featureUsers(tc.plan)
			if c != tc.wantContainer || r != tc.wantRemote {
				t.Errorf("featureUsers = (%q, %q), want (%q, %q)", c, r, tc.wantContainer, tc.wantRemote)
			}
		})
	}
}

// TestGenerateBuildContext_BuiltinEnvFromBaseMetadata is the case the
// review found: an image such as mcr.microsoft.com/devcontainers/base
// records remoteUser in its label and devcontainer.json names no user.
func TestGenerateBuildContext_BuiltinEnvFromBaseMetadata(t *testing.T) {
	dst := t.TempDir()
	plan := BuildPlan{
		BaseImage:         "mcr.microsoft.com/vscode/devcontainers/base:debian",
		BaseImageMetadata: []config.FeatureMetadata{{ID: "ghcr.io/devcontainers/features/common-utils:2"}, {RemoteUser: "vscode"}},
		Features:          []config.ResolvedFeature{fixtureFeature(t, "git", "1.0")},
	}
	if err := GenerateBuildContext(plan, dst); err != nil {
		t.Fatalf("GenerateBuildContext: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dst, "build-context", "builtin.env"))
	if err != nil {
		t.Fatalf("builtin.env: %v", err)
	}
	if want := "_CONTAINER_USER='root'\n_REMOTE_USER='vscode'\n"; string(got) != want {
		t.Errorf("builtin.env = %q, want %q", got, want)
	}
}

func TestGenerateBuildContext_HomesAreTheUsers(t *testing.T) {
	dst := t.TempDir()
	plan := BuildPlan{
		BaseImage:  "alpine:3.20",
		RemoteUser: "vscode",
		Features:   []config.ResolvedFeature{fixtureFeature(t, "git", "1.0")},
	}
	if err := GenerateBuildContext(plan, dst); err != nil {
		t.Fatalf("GenerateBuildContext: %v", err)
	}
	df, err := os.ReadFile(filepath.Join(dst, "Dockerfile"))
	if err != nil {
		t.Fatalf("Dockerfile: %v", err)
	}
	for _, want := range []string{
		"RUN . /tmp/dc-features/builtin.env && \\\n",
		`_CONTAINER_USER_HOME=$( (getent passwd "$_CONTAINER_USER"`,
		`_REMOTE_USER_HOME=$( (getent passwd "$_REMOTE_USER"`,
	} {
		if !strings.Contains(string(df), want) {
			t.Errorf("Dockerfile missing %q:\n%s", want, df)
		}
	}
	// The homes are not the build's own user (root): that was the bug.
	if strings.Contains(string(df), "whoami") || strings.Contains(string(df), "getent passwd root") {
		t.Errorf("Dockerfile still looks up the build user's home:\n%s", df)
	}
}

// TestPasswdHome_RunsInSh runs the home lookup the Dockerfile emits in a
// real POSIX shell against a passwd file: "$((" once parsed as arithmetic.
func TestPasswdHome_RunsInSh(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	passwd := filepath.Join(dir, "passwd")
	if err := os.WriteFile(passwd, []byte("root:x:0:0:root:/root:/bin/sh\nvscode:x:1000:1000::/home/vscode:/bin/bash\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// getent reads the host's database, so the fallback is exercised by
	// shadowing getent with a command that fails.
	cmd := strings.ReplaceAll(passwdHome("$U"), "/etc/passwd", passwd)
	script := "getent() { return 2; }; echo \"H=$(" + cmd + ")\""
	for user, want := range map[string]string{"vscode": "H=/home/vscode", "root": "H=/root", "1000": "H=/home/vscode", "0": "H=/root", "nobody-here": "H="} {
		c := exec.Command("sh", "-c", script)
		c.Env = append(os.Environ(), "U="+user)
		got, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: sh: %v: %s", user, err, got)
		}
		if strings.TrimSpace(string(got)) != want {
			t.Errorf("%s: got %q, want %q", user, strings.TrimSpace(string(got)), want)
		}
	}
}
