// Package docker holds the container build files. Its only Go code is this
// test, which keeps the Dockerfile, compose.yaml and the image lock file in
// step.
package docker

import (
	"os"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

type lockFile struct {
	Images []lockedImage `yaml:"images"`
}

type lockedImage struct {
	Name          string `yaml:"name"`
	UsedIn        string `yaml:"used_in"` // "Dockerfile" or "compose.yaml"
	DockerfileArg string `yaml:"dockerfile_arg"`
	Reference     string `yaml:"reference"`
	Digest        string `yaml:"digest"`
	DigestKind    string `yaml:"digest_kind"`
	Recorded      string `yaml:"recorded"`
	Contents      string `yaml:"contents"`
}

func (image lockedImage) pinned() string {
	return image.Reference + "@" + image.Digest
}

func loadLockFile(t *testing.T) lockFile {
	t.Helper()
	lockData, err := os.ReadFile("images.lock.yaml")
	if err != nil {
		t.Fatalf("read lock file: %v", err)
	}
	var lock lockFile
	if err := yaml.Unmarshal(lockData, &lock); err != nil {
		t.Fatalf("parse lock file: %v", err)
	}
	if len(lock.Images) == 0 {
		t.Fatal("lock file lists no images")
	}
	for _, image := range lock.Images {
		if !strings.HasPrefix(image.Digest, "sha256:") || len(image.Digest) != len("sha256:")+64 {
			t.Errorf("image %s: %q is not a sha256 digest", image.Name, image.Digest)
		}
	}
	return lock
}

// Every Dockerfile image in the lock file must appear in the Dockerfile as
// "ARG <name>=<reference>@<digest>", and every FROM line must use one of
// those arguments or an earlier stage, so no image can be pulled by a
// movable tag.
func TestDockerfilePinsMatchLockFile(t *testing.T) {
	lock := loadLockFile(t)
	dockerfileData, err := os.ReadFile("Dockerfile")
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	dockerfile := string(dockerfileData)

	pinnedArgs := make(map[string]bool)
	for _, image := range lock.Images {
		if image.UsedIn != "Dockerfile" {
			continue
		}
		wantLine := "ARG " + image.DockerfileArg + "=" + image.pinned()
		if !strings.Contains(dockerfile, wantLine+"\n") {
			t.Errorf("Dockerfile does not contain the pin for %s:\n  %s", image.Name, wantLine)
		}
		pinnedArgs[image.DockerfileArg] = true
	}

	for _, line := range strings.Split(dockerfile, "\n") {
		if !strings.HasPrefix(line, "FROM ") {
			continue
		}
		fields := strings.Fields(line)
		source := fields[1]
		if !strings.HasPrefix(source, "${") || !strings.HasSuffix(source, "}") {
			t.Errorf("FROM line does not use a pinned build argument: %s", line)
			continue
		}
		argName := source[2 : len(source)-1]
		if !pinnedArgs[argName] {
			t.Errorf("FROM line uses %s, which is not in the lock file: %s", argName, line)
		}
	}
}

// composeFile is the part of compose.yaml this test reads.
type composeFile struct {
	Services map[string]struct {
		Image string `yaml:"image"`
		Build any    `yaml:"build"`
	} `yaml:"services"`
}

// Every image compose.yaml pulls (as opposed to builds from the Dockerfile)
// must be pinned exactly as the lock file says.
func TestComposePinsMatchLockFile(t *testing.T) {
	lock := loadLockFile(t)
	allowed := make(map[string]bool)
	for _, image := range lock.Images {
		if image.UsedIn == "compose.yaml" {
			allowed[image.pinned()] = true
		}
	}

	composeData, err := os.ReadFile("../compose.yaml")
	if err != nil {
		t.Fatalf("read compose.yaml: %v", err)
	}
	var compose composeFile
	if err := yaml.Unmarshal(composeData, &compose); err != nil {
		t.Fatalf("parse compose.yaml: %v", err)
	}
	if len(compose.Services) == 0 {
		t.Fatal("compose.yaml defines no services")
	}

	used := make(map[string]bool)
	for name, service := range compose.Services {
		// Images named tidepool-* are built locally from the Dockerfile,
		// whose own base images the other test covers.
		if strings.HasPrefix(service.Image, "tidepool-") {
			continue
		}
		if !allowed[service.Image] {
			t.Errorf("service %s uses image %q, which is not a pinned image from the lock file", name, service.Image)
		}
		used[service.Image] = true
	}
	for pinned := range allowed {
		if !used[pinned] {
			t.Errorf("lock file lists %s for compose.yaml, but no service uses it", pinned)
		}
	}
}
