package s18log

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sirupsen/logrus"
)

// A closed hook drops every later line: the file's directory is never created again.
func TestRotateFileHookCloseDropsLaterLines(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "deleted-cluster")
	h, err := NewRotateFileHook(RotateFileConfig{Filename: filepath.Join(dir, "sql_error.log"), Level: logrus.DebugLevel, Formatter: &logrus.TextFormatter{}})
	if err != nil {
		t.Fatal(err)
	}
	l := logrus.New()
	l.AddHook(h)
	l.Error("before")
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("no file before close: %v", err)
	}
	if err := h.(*RotateFileHook).Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	l.Error("after")
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("a line after close created the directory again: %v", err)
	}
}
