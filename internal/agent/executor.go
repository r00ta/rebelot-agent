package agent

import (
	"context"
	"io"
	"net/http"
	"time"
)

type stepExecutor struct {
	workDir        string
	outputLimit    int
	defaultTimeout time.Duration
	commands       commandRunner
	mountSource    func(context.Context, string, string) (string, bool, error)
	http           *http.Client
	mountInfoPath  string
	sysBlockPath   string
	partUUIDPath   string
	procPath       string
	// downloadTimeout bounds how long an image server may stay silent.
	downloadTimeout time.Duration
	progress        *stepProgress
	mounts          *mountTracker
}

func newStepExecutor(workDir string, outputLimit int, defaultTimeout time.Duration) *stepExecutor {
	return &stepExecutor{
		workDir:        workDir,
		outputLimit:    outputLimit,
		defaultTimeout: defaultTimeout,
		commands:       osCommandRunner{},
		http:           &http.Client{},
		mountInfoPath:  "/proc/self/mountinfo",
		sysBlockPath:   "/sys/class/block",
		partUUIDPath:   "/dev/disk/by-partuuid",
		procPath:       "/proc",
		mounts:         &mountTracker{},
	}
}

// setDownloadTimeout limits the wait for response headers, so that a server
// that accepts connections but never answers does not use up the whole step
// before the next source is tried, and later pauses in the image stream.
func (e *stepExecutor) setDownloadTimeout(timeout time.Duration) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = timeout
	e.http = &http.Client{Transport: transport}
	e.downloadTimeout = timeout
}

func (e *stepExecutor) run(ctx context.Context, command commandSpec) error {
	return e.commands.Run(ctx, command)
}

func baseEnvironment() []string {
	return []string{
		"PATH=/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/root",
		"LANG=C.UTF-8",
	}
}

// cleanupMounts is idempotent and attempts every mount even if one fails.
func (e *stepExecutor) cleanupMounts(ctx context.Context, stderr io.Writer) error {
	return e.mounts.cleanup(ctx, e.commands, stderr)
}
