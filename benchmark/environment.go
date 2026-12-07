package main

import (
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/abishekprabakar/tidepool/internal/api"
)

// Environment describes the machine a measurement was taken on and, where
// one was involved, the coordinator's settings.
type Environment struct {
	MeasuredAt string `json:"measured_at"`
	CPU        string `json:"cpu"`
	Cores      int    `json:"cores"`
	// CoreKinds says how the cores divide into fast and slow ones, where
	// the machine tells: "4 super and 6 efficiency".
	CoreKinds string `json:"core_kinds,omitempty"`
	MemoryGB  string `json:"memory_gb"`
	// Power is "mains" or "battery" where that can be told, because a
	// laptop may run slower on battery. Empty if it is not known.
	Power     string `json:"power,omitempty"`
	OS        string `json:"os"`
	Docker    string `json:"docker"`
	GoVersion string `json:"go_version"`
	// Commit names the code that was measured: the git commit of the
	// checkout, followed by " with uncommitted changes" if the checkout
	// differed from it. Empty if it could not be read, and in results
	// recorded before this field existed.
	Commit string `json:"commit,omitempty"`

	Coordinator api.CoordinatorInfo `json:"coordinator"`
}

// commandOutput runs a command and returns its trimmed output, or an empty
// string if it cannot be run. The description of the machine is best effort.
func commandOutput(name string, args ...string) string {
	output, err := exec.Command(name, args...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(output))
}

func describeEnvironment(info api.CoordinatorInfo) Environment {
	environment := Environment{
		MeasuredAt:  time.Now().UTC().Format("2006-01-02"),
		Cores:       runtime.NumCPU(),
		GoVersion:   runtime.Version(),
		Commit:      measuredCommit(),
		Coordinator: info,
	}
	switch runtime.GOOS {
	case "darwin":
		environment.CPU = commandOutput("sysctl", "-n", "machdep.cpu.brand_string")
		environment.MemoryGB = bytesToGB(commandOutput("sysctl", "-n", "hw.memsize"))
		environment.OS = "macOS " + commandOutput("sw_vers", "-productVersion")
		environment.CoreKinds = macCoreKinds()
		battery := commandOutput("pmset", "-g", "batt")
		if strings.Contains(battery, "AC Power") {
			environment.Power = "mains"
		} else if strings.Contains(battery, "Battery Power") {
			environment.Power = "battery"
		}
	default:
		environment.CPU = commandOutput("sh", "-c", "grep -m1 'model name' /proc/cpuinfo | cut -d: -f2")
		environment.MemoryGB = kilobytesToGB(commandOutput("sh", "-c", "grep MemTotal /proc/meminfo | tr -dc 0-9"))
		environment.OS = runtime.GOOS + " " + commandOutput("uname", "-r")
	}
	// Docker runs in a virtual machine on macOS, with its own share of the
	// processors and memory.
	version := commandOutput("docker", "info", "--format", "{{.ServerVersion}}")
	processors := commandOutput("docker", "info", "--format", "{{.NCPU}}")
	memory := bytesToGB(commandOutput("docker", "info", "--format", "{{.MemTotal}}"))
	if version != "" {
		environment.Docker = fmt.Sprintf("Docker %s with %s CPUs and %s GB of memory", version, processors, memory)
	}
	return environment
}

// measuredCommit names the code a measurement is taken on. Two kinds of
// files are left out of the check for uncommitted changes: the benchmark's
// own output, because every measurement rewrites it, and documentation,
// because it cannot change what is measured.
func measuredCommit() string {
	commit := commandOutput("git", "rev-parse", "--short=12", "HEAD")
	if commit == "" {
		return ""
	}
	changes := commandOutput("git", "status", "--porcelain", "--",
		":(top)", ":(top,exclude)benchmark/results", ":(top,exclude)docs", ":(top,exclude,glob)**/*.md")
	if changes != "" {
		return commit + " with uncommitted changes"
	}
	return commit
}

// macCoreKinds reads how many cores of each kind an Apple machine has, in
// the names the machine itself uses for them: "4 super and 6 efficiency". It
// returns an empty string if the machine has one kind or does not say.
func macCoreKinds() string {
	fastCount := commandOutput("sysctl", "-n", "hw.perflevel0.physicalcpu")
	fastName := commandOutput("sysctl", "-n", "hw.perflevel0.name")
	slowCount := commandOutput("sysctl", "-n", "hw.perflevel1.physicalcpu")
	slowName := commandOutput("sysctl", "-n", "hw.perflevel1.name")
	if fastCount == "" || fastName == "" || slowCount == "" || slowName == "" {
		return ""
	}
	return fmt.Sprintf("%s %s and %s %s", fastCount, strings.ToLower(fastName), slowCount, strings.ToLower(slowName))
}

// describe returns the machine as one sentence for the report.
func (e Environment) describe() string {
	cores := fmt.Sprintf("%d cores", e.Cores)
	if e.CoreKinds != "" {
		cores += " (" + e.CoreKinds + ")"
	}
	machine := fmt.Sprintf("%s, %s, %s GB of memory, %s", e.CPU, cores, e.MemoryGB, e.OS)
	if e.Power != "" {
		machine += ", on " + e.Power + " power"
	} else {
		machine += ", power source not recorded"
	}
	text := fmt.Sprintf("%s. %s. %s.", machine, e.Docker, e.GoVersion)
	if e.Commit != "" {
		text += fmt.Sprintf(" tidepool at commit %s.", e.Commit)
	} else {
		text += " The commit that was measured was not recorded."
	}
	return text
}

// bytesToGB formats a byte count as gigabytes, with one decimal unless it is
// a whole number.
func bytesToGB(text string) string {
	var bytes float64
	if _, err := fmt.Sscanf(text, "%f", &bytes); err != nil {
		return ""
	}
	gigabytes := bytes / (1 << 30)
	if gigabytes == float64(int64(gigabytes)) {
		return fmt.Sprintf("%.0f", gigabytes)
	}
	return fmt.Sprintf("%.1f", gigabytes)
}

func kilobytesToGB(text string) string {
	var kilobytes float64
	if _, err := fmt.Sscanf(text, "%f", &kilobytes); err != nil {
		return ""
	}
	return fmt.Sprintf("%.0f", kilobytes/(1<<20))
}
