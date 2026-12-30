package agent

// Templates from a Dockerfile (decision 0065). A template's machine can say
// how its disk is made as a Dockerfile, with a few files beside it, in place
// of an image, packages and a build script:
//
//   - bake builds it with podman (bakeDockerfile) into a local image named
//     by the Dockerfile and its files, kept, so a template made again from
//     the same ones (another size, a new guest agent) builds nothing;
//   - the image's ENV goes into its disk (writeImageEnv), where the guest
//     agent gives it to every run, as a container of the image would have it;
//   - a template's build session (LabSpec.TemplateOnly) makes the template, as
//     a sandbox's first start here would, says ready with the end of the
//     build's output (LabReport.Log) and starts nothing (buildOnly).
//
// The build's RUN lines, and Podman's pulls of its images, have the internet
// through the sandboxes' filter, on a network of their own (buildnet.go,
// decision 0068): public websites by name on ports 80 and 443, never the
// machine's own network.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// labBuildTimeout is the longest a Dockerfile's build may take (a variable
// for tests).
var labBuildTimeout = 30 * time.Minute

// dockerfileImage is the local image a Dockerfile's build is kept as: named
// by this machine's CPU, the Dockerfile and its files.
func dockerfileImage(machine proto.LabMachineSpec) string {
	files, _ := json.Marshal(machine.Files) // a map's keys come out sorted
	sum := sha256.Sum256([]byte(runtime.GOARCH + "\n" + machine.Dockerfile + "\n" + string(files)))
	return "localhost/cc-labs-dockerfile:" + hex.EncodeToString(sum[:12])
}

// writeBuildContext puts the Dockerfile and its files in dir, the build's
// context. The control plane checked the paths; they are checked again.
func writeBuildContext(dir string, machine proto.LabMachineSpec) error {
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(machine.Dockerfile), 0o644); err != nil {
		return err
	}
	for name, content := range machine.Files {
		clean := path.Clean(name) // paths with /, as the control plane checked them
		if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") || clean == "." || clean == ".." ||
			strings.HasPrefix(clean, "../") || clean == "Dockerfile" {
			return fmt.Errorf("the template's file %q is not a path inside its build", name)
		}
		p := filepath.Join(dir, filepath.FromSlash(clean))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// bakeDockerfile fills mnt with the files of machine's Dockerfile's image,
// built here once (dockerfileImage).
func (m *labManager) bakeDockerfile(machine proto.LabMachineSpec, mnt, name string) error {
	// Its RUN lines and the pulls of its images have the internet through
	// the filter, on a network of their own (buildnet.go, decision 0068).
	p := &bakePodman{m: m, name: name}
	defer p.close()
	podman := p.run
	podman("rm", "-f", name)
	defer podman("rm", "-f", name)
	image := dockerfileImage(machine)
	if _, err := podman("image", "exists", image); err == nil {
		m.keepBuildLog(image, "This Dockerfile and its files were built on this machine before: its image was used as it was.\n")
	} else {
		parent := filepath.Join(m.dir, "build")
		if err := os.MkdirAll(parent, 0o700); err != nil {
			return err
		}
		dir, err := os.MkdirTemp(parent, "context-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		if err := writeBuildContext(dir, machine); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), labBuildTimeout)
		defer cancel()
		start := time.Now()
		out, err := p.runCtx(ctx, "build", "--platform", "linux/"+runtime.GOARCH,
			"-t", image, "-f", filepath.Join(dir, "Dockerfile"), dir)
		if names := p.net.turnedAway(); len(names) > 0 {
			out += "\n\nThe build's filter turned away: " + strings.Join(names, ", ") + " (a build reaches only public websites, by name, on ports 80 and 443).\n"
		}
		m.keepBuildLog(image, out)
		switch {
		case ctx.Err() != nil:
			return fmt.Errorf("the Dockerfile's build took longer than %d minutes", int(labBuildTimeout/time.Minute))
		case err != nil:
			return fmt.Errorf("the Dockerfile's build failed: %s", lastLines(out, 3))
		}
		log.Printf("labs: built a template's Dockerfile as %s (%s)", image, time.Since(start).Round(time.Second))
	}
	if out, err := podman("create", "--name", name, image, "/bin/true"); err != nil { // never run: only exported
		return fmt.Errorf("%s", lastLines(out, 3))
	}
	if err := m.export(name, mnt); err != nil {
		return err
	}
	return writeImageEnv(podman, image, mnt)
}

// keepBuildLog keeps the end of a build's output, for the build session that
// asked for it (buildLog).
func (m *labManager) keepBuildLog(image, out string) {
	if len(out) > proto.LabBuildLogMax {
		out = out[len(out)-proto.LabBuildLogMax:]
		if i := strings.IndexByte(out, '\n'); i >= 0 && i < 512 {
			out = out[i+1:] // from a whole line
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.buildLogs == nil {
		m.buildLogs = map[string]string{}
	}
	m.buildLogs[image] = out
}

// buildLog is the end of the last build of machine's Dockerfile here.
func (m *labManager) buildLog(machine proto.LabMachineSpec) string {
	if machine.Dockerfile == "" {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.buildLogs[dockerfileImage(machine)]
}

// imageEnvFile is where a template's disk keeps its image's ENV
// (labguest's imageEnv reads it).
const imageEnvFile = "etc/meshly/image.env"

// writeImageEnv writes the variables image sets (its ENV) into its disk at
// mnt, one KEY=value a line, for the guest agent to give every run.
func writeImageEnv(podman func(...string) (string, error), image, mnt string) error {
	out, err := podman("image", "inspect", "--format", "{{json .Config.Env}}", image)
	if err != nil {
		log.Printf("labs: can't read the variables of %s: %s", image, lastLines(out, 2)) // runs get the defaults
		return nil
	}
	return writeEnvLines(mnt, out[strings.LastIndex(out, "\n")+1:])
}

// writeEnvLines writes a JSON list of KEY=value into mnt's image.env; none,
// or one that can't be read, writes nothing.
func writeEnvLines(mnt, list string) error {
	var env []string
	if json.Unmarshal([]byte(list), &env) != nil {
		return nil
	}
	var b strings.Builder
	for _, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "" || strings.ContainsAny(kv, "\n\r\x00") {
			continue
		}
		b.WriteString(kv + "\n")
	}
	if b.Len() == 0 {
		return nil
	}
	p := filepath.Join(mnt, filepath.FromSlash(imageEnvFile))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(b.String()), 0o644)
}

// buildOnly makes a template build session's template (LabSpec.TemplateOnly):
// what a sandbox's first start here would make, and nothing more. The end of
// its Dockerfile's build output goes with its report, ready or failed.
func (m *labManager) buildOnly(ctx context.Context, s *labSession) error {
	if len(s.spec.Machines) != 1 {
		return errors.New("a template's build has one machine")
	}
	machine := m.prepared(s.spec.Machines[0])
	m.progress(s, "image", 5, "building the template")
	_, err := m.template(ctx, "snap", machine, func(step string, percent int, detail string) { m.progress(s, step, percent, detail) })
	s.buildLog = m.buildLog(machine)
	if err == nil && machine.Dockerfile == "" {
		s.buildLog = "made from " + machine.Image + "\n"
	}
	return err
}
