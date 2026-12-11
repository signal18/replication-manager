package s18log

import (
	"io"
	"sync/atomic"

	"github.com/sirupsen/logrus"
	"gopkg.in/natefinch/lumberjack.v2"
)

type RotateFileConfig struct {
	Filename   string
	MaxSize    int
	MaxBackups int
	MaxAge     int
	Level      logrus.Level
	Formatter  logrus.Formatter
}

type RotateFileHook struct {
	Config    RotateFileConfig
	logWriter io.Writer
	// closed: Close was called; a line logged after it is dropped, never written (lumberjack
	// reopens its file, and creates its directory, on any write)
	closed atomic.Bool
}

// Close closes the file and drops every later line: the file's directory (a deleted
// cluster's) is never created again by a late log line.
func (hook *RotateFileHook) Close() error {
	hook.closed.Store(true)
	if c, ok := hook.logWriter.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

func NewRotateFileHook(config RotateFileConfig) (logrus.Hook, error) {

	hook := RotateFileHook{
		Config: config,
	}
	hook.logWriter = &lumberjack.Logger{
		Filename:   config.Filename,
		MaxSize:    config.MaxSize,
		MaxBackups: config.MaxBackups,
		MaxAge:     config.MaxAge,
		Compress:   true, // repman logs are always gzip-compressed on rotation
	}

	return &hook, nil
}

func (hook *RotateFileHook) Levels() []logrus.Level {
	return logrus.AllLevels[:hook.Config.Level+1]
}

func (hook *RotateFileHook) Fire(entry *logrus.Entry) (err error) {
	if hook.closed.Load() {
		return nil
	}
	b, err := hook.Config.Formatter.Format(entry)
	if err != nil {
		return err
	}
	hook.logWriter.Write(b)
	return nil
}

// NewRotateWriter returns an io.WriteCloser backed by the same lumberjack
// rotation engine as NewRotateFileHook, for callers that write directly to a
// file/appender path instead of going through a logrus hook (e.g. fetched DB
// working-dir logs).
func NewRotateWriter(config RotateFileConfig) (io.WriteCloser, error) {
	return &lumberjack.Logger{
		Filename:   config.Filename,
		MaxSize:    config.MaxSize,
		MaxBackups: config.MaxBackups,
		MaxAge:     config.MaxAge,
		Compress:   true, // repman logs are always gzip-compressed on rotation
	}, nil
}
