package codex

import (
	"io"
	"sync/atomic"
)

type outputCollector struct {
	stdout        io.Writer
	stderr        io.Writer
	onActivity    func()
	stdoutBytes   atomic.Int64
	stderrBytes   atomic.Int64
	captureFailed atomic.Bool
	provider      *providerObserver
}

func newOutputCollector(stdout io.Writer, stderr io.Writer) *outputCollector {
	return &outputCollector{stdout: stdout, stderr: stderr}
}

func (c *outputCollector) OnStdout(data []byte) {
	if len(data) == 0 {
		return
	}
	c.recordActivity()
	c.stdoutBytes.Add(int64(len(data)))
	if c.provider != nil {
		c.provider.write(data)
	}
	if _, err := c.stdout.Write(data); err != nil {
		c.captureFailed.Store(true)
	}
}

func (c *outputCollector) OnStderr(data []byte) {
	if len(data) == 0 {
		return
	}
	c.recordActivity()
	c.stderrBytes.Add(int64(len(data)))
	if _, err := c.stderr.Write(data); err != nil {
		c.captureFailed.Store(true)
	}
}

func (c *outputCollector) recordActivity() {
	if c.onActivity != nil {
		c.onActivity()
	}
}

// stdoutWriter adapts OnStdout to an io.Writer.
func (c *outputCollector) stdoutWriter() io.Writer {
	return writerAdapter(func(p []byte) { c.OnStdout(p) })
}

// stderrWriter adapts OnStderr to an io.Writer.
func (c *outputCollector) stderrWriter() io.Writer {
	return writerAdapter(func(p []byte) { c.OnStderr(p) })
}

type writerAdapter func([]byte)

func (w writerAdapter) Write(p []byte) (int, error) {
	if w == nil {
		return len(p), nil
	}
	w(p)
	return len(p), nil
}
