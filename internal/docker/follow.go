package docker

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/pkg/stdcopy"
)

// maxFollowLine splits longer lines, so output without newlines stays bounded.
const maxFollowLine = 16 * 1024

// FollowOutput calls onLine for every non-empty line the container has written
// and will write, until it stops or ctx ends.
func (m *Manager) FollowOutput(ctx context.Context, containerID string, onLine func(string)) error {
	rc, err := m.cli.ContainerLogs(ctx, containerID, container.LogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Follow:     true,
		Tail:       "all",
	})
	if err != nil {
		return fmt.Errorf("following output of container %s: %w", containerID, err)
	}
	defer func() { _ = rc.Close() }()

	stdout, stderr := &lineWriter{emit: onLine}, &lineWriter{emit: onLine}
	_, err = stdcopy.StdCopy(stdout, stderr, rc)
	stdout.flush()
	stderr.flush()
	return err
}

// lineWriter passes complete lines to emit.
type lineWriter struct {
	buf  []byte
	emit func(string)
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		end, next := bytes.IndexByte(w.buf, '\n'), 0
		switch {
		case end >= 0:
			next = end + 1
		case len(w.buf) >= maxFollowLine:
			end, next = maxFollowLine, maxFollowLine
		default:
			return len(p), nil
		}
		w.line(w.buf[:end])
		w.buf = w.buf[next:]
	}
}

func (w *lineWriter) flush() {
	w.line(w.buf)
	w.buf = nil
}

func (w *lineWriter) line(b []byte) {
	if s := strings.TrimRight(string(b), "\r"); s != "" {
		w.emit(s)
	}
}
