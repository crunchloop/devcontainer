package feature

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/crunchloop/devcontainer/config"
)

// BuildPlan describes what to layer on top of a base image to produce
// a feature-extended devcontainer image.
type BuildPlan struct {
	// BaseImage is the reference of the image to build from. It will
	// be supplied as the build-arg _DEV_CONTAINERS_BASE_IMAGE.
	BaseImage string

	// Features are the resolved features in install order. Each must
	// have Dir + Metadata populated (i.e. fetched) unless
	// AlreadyInstalled is true, in which case it is skipped entirely.
	Features []config.ResolvedFeature

	// RemoteUser and ContainerUser feed into the final metadata label
	// entry. RemoteUser also drives the _DEV_CONTAINERS_IMAGE_USER
	// arg so the final image's USER matches the spec's intent.
	RemoteUser    string
	ContainerUser string

	// BaseImageMetadata carries the parsed contents of the base image's
	// existing devcontainer.metadata label. The generated final image's
	// label includes these entries as a prefix so metadata accumulates
	// across rebuilds — a feature installed two builds ago stays
	// recorded even if today's build only layers a new one.
	BaseImageMetadata []config.FeatureMetadata
}

// HasWork reports whether plan has any features that still need
// installation. Useful for the engine to decide whether to skip the
// generated build entirely.
func (p BuildPlan) HasWork() bool {
	for _, f := range p.Features {
		if !f.AlreadyInstalled {
			return true
		}
	}
	return false
}

// GenerateBuildContext writes a Dockerfile and build-context directory
// to dst that, when built, produces a feature-extended image atop
// plan.BaseImage. dst must be empty or non-existent.
//
// Layout written:
//
//	dst/
//	  Dockerfile
//	  build-context/
//	    0/
//	      run.sh
//	      feature.env
//	      install.sh        (copied from feature.Dir)
//	      ...               (everything else from feature.Dir)
//	    1/
//	      ...
//
// AlreadyInstalled features are not copied or invoked but still
// consume an index slot so log lines / Dockerfile comments stay aligned
// with plan.Features.
func GenerateBuildContext(plan BuildPlan, dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", dst, err)
	}
	bc := filepath.Join(dst, "build-context")
	if err := os.MkdirAll(bc, 0o755); err != nil {
		return err
	}

	for i, f := range plan.Features {
		if f.AlreadyInstalled {
			continue
		}
		if f.Dir == "" || f.Metadata.ID == "" {
			return fmt.Errorf("feature %s: must be fetched before generating build context (Dir/Metadata empty)", f.Ref)
		}
		idxDir := filepath.Join(bc, strconv.Itoa(i))
		if err := copyDir(f.Dir, idxDir); err != nil {
			return fmt.Errorf("copy feature %s: %w", f.Ref, err)
		}
		if err := os.WriteFile(filepath.Join(idxDir, "run.sh"), []byte(generateRunScript(f.Ref)), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(idxDir, "feature.env"), SerializeEnvFile(f.Options), 0o644); err != nil {
			return err
		}
	}

	if err := os.WriteFile(filepath.Join(bc, "builtin.env"), builtinUserEnv(plan), 0o644); err != nil {
		return err
	}

	df, err := generateDockerfile(plan)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dst, "Dockerfile"), []byte(df), 0o644)
}

// generateDockerfile returns the contents of the Dockerfile that layers
// the configured features on top of plan.BaseImage. Structure:
//
//	ARG _DEV_CONTAINERS_BASE_IMAGE=...
//	FROM $_DEV_CONTAINERS_BASE_IMAGE AS devcontainer_target
//	USER root
//	COPY ./build-context/ /tmp/dc-features/
//	RUN chmod -R 0755 /tmp/dc-features
//	RUN . /tmp/dc-features/builtin.env && echo "_CONTAINER_USER_HOME=..." >> ...
//	# per-feature: optional ENV + RUN cd /tmp/dc-features/<i> && ./run.sh
//	LABEL devcontainer.metadata='[...]'
//	ARG _DEV_CONTAINERS_IMAGE_USER=root
//	USER $_DEV_CONTAINERS_IMAGE_USER
//
// Intentionally no `# syntax=docker/dockerfile:X` directive: nothing
// in the emitted file needs a non-builtin frontend, and declaring one
// forces buildkit to pull `docker/dockerfile:*` from a registry —
// which requires a session to forward credentials (we don't open
// one) and hangs indefinitely behind broken registry mirrors.
func generateDockerfile(plan BuildPlan) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "ARG _DEV_CONTAINERS_BASE_IMAGE=%s\n", plan.BaseImage)
	b.WriteString("FROM $_DEV_CONTAINERS_BASE_IMAGE AS devcontainer_target\n\n")

	b.WriteString("USER root\n\n")
	b.WriteString("COPY ./build-context/ /tmp/dc-features/\n")
	b.WriteString("RUN chmod -R 0755 /tmp/dc-features\n\n")

	// builtin.env arrives with _CONTAINER_USER and _REMOTE_USER (see
	// builtinUserEnv); the homes are the image's own, looked up for those
	// users. getent is missing on some minimal images, so /etc/passwd is
	// read directly as a fallback. A user that does not exist yet (a
	// feature such as common-utils creates it) gets an empty home.
	b.WriteString("RUN . /tmp/dc-features/builtin.env && \\\n")
	b.WriteString("    echo \"_CONTAINER_USER_HOME=$(" + passwdHome("$_CONTAINER_USER") + ")\" >> /tmp/dc-features/builtin.env && \\\n")
	b.WriteString("    echo \"_REMOTE_USER_HOME=$(" + passwdHome("$_REMOTE_USER") + ")\" >> /tmp/dc-features/builtin.env\n\n")

	for i, f := range plan.Features {
		if f.AlreadyInstalled {
			fmt.Fprintf(&b, "# Feature %d: %s (already installed in base image; skipped)\n\n", i, f.Ref)
			continue
		}
		fmt.Fprintf(&b, "# Feature %d: %s\n", i, f.Ref)
		if len(f.Metadata.ContainerEnv) > 0 {
			b.WriteString("ENV ")
			keys := sortedStrings(f.Metadata.ContainerEnv)
			for j, k := range keys {
				if j > 0 {
					b.WriteString(" ")
				}
				fmt.Fprintf(&b, "%s=%s", k, strconv.Quote(f.Metadata.ContainerEnv[k]))
			}
			b.WriteString("\n")
		}
		b.WriteString("RUN " + installCommand(i) + "\n\n")
	}

	label, err := buildMetadataLabel(plan)
	if err != nil {
		return "", fmt.Errorf("build metadata label: %w", err)
	}
	fmt.Fprintf(&b, "LABEL %s=%s\n\n", MetadataLabel, dockerfileLiteral(string(label)))

	user := "root"
	if plan.RemoteUser != "" {
		user = plan.RemoteUser
	}
	fmt.Fprintf(&b, "ARG _DEV_CONTAINERS_IMAGE_USER=%s\n", user)
	b.WriteString("USER $_DEV_CONTAINERS_IMAGE_USER\n")

	return b.String(), nil
}

// installCommand is the RUN command that installs the feature at
// index i of BuildPlan.Features. StepFeature recognizes steps by it.
func installCommand(i int) string {
	return "cd /tmp/dc-features/" + strconv.Itoa(i) + " && chmod +x ./run.sh && ./run.sh"
}

// StepFeature returns the feature installed by the BuildKit step named
// stepName, in a build of the Dockerfile GenerateBuildContext wrote for
// p. The feature is given by its Ref: its ID as written in
// devcontainer.json (or in the dependsOn that pulled it in), e.g.
// "ghcr.io/devcontainers/features/go:1". It returns "" for any other
// step.
//
// BuildKit names a Dockerfile step after its instruction, prefixed with
// the stage and step number: "[devcontainer_target 5/9] RUN cd
// /tmp/dc-features/0 && chmod +x ./run.sh && ./run.sh". The prefix is
// optional here; the instruction must be the install command exactly,
// so no other step matches.
func (p BuildPlan) StepFeature(stepName string) string {
	if strings.HasPrefix(stepName, "[") {
		end := strings.Index(stepName, "] ")
		if end < 0 {
			return ""
		}
		stepName = stepName[end+2:]
	}
	rest, ok := strings.CutPrefix(stepName, "RUN cd /tmp/dc-features/")
	if !ok {
		return ""
	}
	idx, _, ok := strings.Cut(rest, " ")
	if !ok {
		return ""
	}
	i, err := strconv.Atoi(idx)
	if err != nil || i < 0 || i >= len(p.Features) || p.Features[i].AlreadyInstalled {
		return ""
	}
	if stepName != "RUN "+installCommand(i) {
		return ""
	}
	return p.Features[i].Ref
}

// featureUsers returns the users a feature's install script is told
// about, as the dev container spec defines them: containerUser, or root
// when the configuration names none (the generated build runs as root),
// and remoteUser, which defaults to containerUser.
func featureUsers(plan BuildPlan) (containerUser, remoteUser string) {
	containerUser = plan.ContainerUser
	if containerUser == "" {
		containerUser = "root"
	}
	remoteUser = plan.RemoteUser
	if remoteUser == "" {
		remoteUser = containerUser
	}
	return containerUser, remoteUser
}

// builtinUserEnv is the start of the features' builtin.env:
// _CONTAINER_USER and _REMOTE_USER, which install scripts such as
// azure-cli's and common-utils' require. The values come from the
// configuration, so they are shell-quoted: run.sh sources the file.
func builtinUserEnv(plan BuildPlan) []byte {
	containerUser, remoteUser := featureUsers(plan)
	return []byte("_CONTAINER_USER=" + shellSingleQuote(containerUser) + "\n" +
		"_REMOTE_USER=" + shellSingleQuote(remoteUser) + "\n")
}

// passwdHome is a shell command printing the home directory of the
// user named by the shell variable userVar (e.g. "$_REMOTE_USER"). It
// starts with a space: inside "$(...)", "$((" would be read as
// arithmetic expansion.
func passwdHome(userVar string) string {
	return ` (getent passwd "` + userVar + `" 2>/dev/null || awk -F: -v u="` + userVar + `" '$1==u' /etc/passwd) | head -n1 | cut -d: -f6`
}

func sortedStrings(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// copyDir recursively copies src to dst, preserving file mode bits.
// Symlinks are resolved (we copy the target). Caller must ensure dst's
// parent exists; copyDir creates dst itself.
func copyDir(src, dst string) error {
	return filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm())
		}
		if info.Mode()&os.ModeSymlink != 0 {
			// Resolve and copy the linked file.
			linkDst, err := os.Readlink(p)
			if err != nil {
				return err
			}
			if !filepath.IsAbs(linkDst) {
				linkDst = filepath.Join(filepath.Dir(p), linkDst)
			}
			data, err := os.ReadFile(linkDst)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			return os.WriteFile(target, data, info.Mode().Perm())
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return copyFileContents(p, target, info.Mode().Perm())
	})
}

func copyFileContents(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// dockerfileLiteral quotes s as a double-quoted Dockerfile word that
// evaluates to s exactly. strconv.Quote handles quotes and
// backslashes, but the Dockerfile parser still expands $VAR and
// ${VAR} inside double quotes, so every $ is escaped as well. Without
// it a metadata label carrying a feature's
// "dind-var-lib-docker-${devcontainerId}" mount was stored as
// "dind-var-lib-docker-" (the build has no such variable), and any
// later read of the label — a reattach, or this image as the base of
// another build — lost the per-workspace volume name.
func dockerfileLiteral(s string) string {
	return strings.ReplaceAll(strconv.Quote(s), "$", `\$`)
}
