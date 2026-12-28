package agent

import (
	"context"
	"fmt"
	"io"
	"slices"
	"sync"
)

type mountTracker struct {
	mu        sync.Mutex
	paths     []string
	recursive map[string]bool
}

func (m *mountTracker) track(path string, recursive ...bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.paths = append(m.paths, path)
	if len(recursive) != 0 && recursive[0] {
		if m.recursive == nil {
			m.recursive = make(map[string]bool)
		}
		m.recursive[path] = true
	}
}

func (m *mountTracker) cleanup(ctx context.Context, runner commandRunner, stderr io.Writer) error {
	m.mu.Lock()
	paths := slices.Clone(m.paths)
	recursive := make(map[string]bool, len(m.recursive))
	for path, enabled := range m.recursive {
		recursive[path] = enabled
	}
	m.mu.Unlock()

	var first error
	for i := len(paths) - 1; i >= 0; i-- {
		args := []string{"--verbose", paths[i]}
		if recursive[paths[i]] {
			args = []string{"--verbose", "-R", paths[i]}
		}
		if err := runner.Run(ctx, commandSpec{
			name: "umount", args: args, env: baseEnvironment(), stderr: stderr,
		}); err != nil {
			if first == nil {
				first = fmt.Errorf("unmount %s: %w", paths[i], err)
			}
			continue
		}
		m.untrack(paths[i])
	}
	return first
}

func (m *mountTracker) untrack(path string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, candidate := range m.paths {
		if candidate == path {
			m.paths = slices.Delete(m.paths, i, i+1)
			delete(m.recursive, path)
			return
		}
	}
}
