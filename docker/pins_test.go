// Package docker holds the container build files. Its only Go code is this
// test, which keeps the Dockerfile and the image lock file in step.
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
	DockerfileArg string `yaml:"dockerfile_arg"`
	Reference     string `yaml:"reference"`
	Digest        string `yaml:"digest"`
	DigestKind    string `yaml:"digest_kind"`
	Recorded      string `yaml:"recorded"`
	Contents      string `yaml:"contents"`
}

// Every image in the lock file must appear in the Dockerfile as
// "ARG <name>=<reference>@<digest>", and every FROM line must use one of
// those arguments, so no image can be pulled by a movable tag.
func TestDockerfilePinsMatchLockFile(t *testing.T) {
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

	dockerfileData, err := os.ReadFile("worker.Dockerfile")
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	dockerfile := string(dockerfileData)

	pinnedArgs := make(map[string]bool)
	for _, image := range lock.Images {
		if !strings.HasPrefix(image.Digest, "sha256:") || len(image.Digest) != len("sha256:")+64 {
			t.Errorf("image %s: %q is not a sha256 digest", image.Name, image.Digest)
		}
		wantLine := "ARG " + image.DockerfileArg + "=" + image.Reference + "@" + image.Digest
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
