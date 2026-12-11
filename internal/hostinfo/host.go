// Package hostinfo observes host capacity without invoking shell commands.
package hostinfo

import (
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"uniondeploy/internal/backup"
)

type Observation struct {
	OS                   string    `json:"os"`
	Architecture         string    `json:"architecture"`
	CPUs                 int       `json:"cpus"`
	MemoryTotalBytes     *int64    `json:"memoryTotalBytes,omitempty"`
	MemoryAvailableBytes *int64    `json:"memoryAvailableBytes,omitempty"`
	StateFreeBytes       *int64    `json:"stateFreeBytes,omitempty"`
	ObservedAt           time.Time `json:"observedAt"`
	Errors               []string  `json:"errors,omitempty"`
}

func Observe(stateDir string) *Observation {
	o := &Observation{OS: runtime.GOOS, Architecture: runtime.GOARCH, CPUs: runtime.NumCPU(), ObservedAt: time.Now().UTC()}
	if runtime.GOOS == "linux" {
		data, err := os.ReadFile("/proc/meminfo")
		if err == nil {
			o.MemoryTotalBytes, o.MemoryAvailableBytes = parseMemory(string(data))
		}
		if o.MemoryTotalBytes == nil || o.MemoryAvailableBytes == nil {
			o.Errors = append(o.Errors, "memory_unavailable")
		}
	}
	free, err := backup.Available(stateDir)
	if err != nil {
		o.Errors = append(o.Errors, "state_space_unavailable")
	} else {
		o.StateFreeBytes = &free
	}
	return o
}

func parseMemory(data string) (total, available *int64) {
	for _, line := range strings.Split(data, "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || f[2] != "kB" {
			continue
		}
		n, err := strconv.ParseInt(f[1], 10, 64)
		if err != nil || n < 0 || n > (1<<63-1)/1024 {
			continue
		}
		n *= 1024
		switch f[0] {
		case "MemTotal:":
			total = &n
		case "MemAvailable:":
			available = &n
		}
	}
	return
}
