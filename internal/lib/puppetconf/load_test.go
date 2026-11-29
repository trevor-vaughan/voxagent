package puppetconf

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// writeConf writes content to puppet.conf in a fresh temp dir with an
// explicit mode (immune to umask) and returns its path.
func writeConf(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "puppet.conf")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

// wantLoadError asserts err is a *Error for path with Line 0 whose reason
// contains substr.
func wantLoadError(t *testing.T, err error, path, substr string) {
	t.Helper()
	var pe *Error
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v (%T), want *Error", err, err)
	}
	if pe.Path != path || pe.Line != 0 || !strings.Contains(pe.Reason, substr) {
		t.Fatalf("got %+v, want path %q line 0 reason containing %q", pe, path, substr)
	}
}

func TestLoadMissingIsNil(t *testing.T) {
	f, err := Load(filepath.Join(t.TempDir(), "absent.conf"))
	if f != nil || err != nil {
		t.Fatalf("Load(missing) = %v, %v; want nil, nil", f, err)
	}
}

func TestLoadParsesValidFile(t *testing.T) {
	p := writeConf(t, "[main]\nserver = puppet.example\n", 0o644)
	f, err := Load(p)
	if err != nil || f == nil {
		t.Fatalf("Load = %v, %v", f, err)
	}
	if f.Path != p {
		t.Fatalf("Path = %q, want %q", f.Path, p)
	}
}

func TestLoadPropagatesParseError(t *testing.T) {
	p := writeConf(t, "this is not valid\n", 0o644)
	_, err := Load(p)
	var pe *Error
	if !errors.As(err, &pe) || pe.Line == 0 {
		t.Fatalf("err = %v, want *Error with a line from Parse", err)
	}
}

func TestLoadRefusesGroupWritable(t *testing.T) {
	p := writeConf(t, "[main]\n", 0o664)
	_, err := Load(p)
	wantLoadError(t, err, p, "group- or world-writable (mode 0664)")
}

func TestLoadRefusesWorldWritable(t *testing.T) {
	p := writeConf(t, "[main]\n", 0o646)
	_, err := Load(p)
	wantLoadError(t, err, p, "group- or world-writable (mode 0646)")
}

func TestLoadRefusesForeignOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("chown to a foreign uid needs root")
	}
	p := writeConf(t, "[main]\n", 0o644)
	if err := os.Chown(p, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	_, err := Load(p)
	wantLoadError(t, err, p, "owned by uid 65534, not root or the running user")
}

func TestLoadRefusesOversize(t *testing.T) {
	p := writeConf(t, strings.Repeat("#", 1<<20+1), 0o644)
	_, err := Load(p)
	wantLoadError(t, err, p, "1 MiB")
}

func TestLoadAcceptsExactlyMaxSize(t *testing.T) {
	p := writeConf(t, strings.Repeat("#", 1<<20), 0o644)
	if f, err := Load(p); err != nil || f == nil {
		t.Fatalf("Load = %v, %v; want success at the limit", f, err)
	}
}

func TestLoadRefusesDirectory(t *testing.T) {
	d := t.TempDir()
	_, err := Load(d)
	wantLoadError(t, err, d, "not a regular file")
}

func TestLoadFollowsSymlinkAndJudgesTarget(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "real.conf")
	link := filepath.Join(dir, "puppet.conf")
	if err := os.WriteFile(target, []byte("[main]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o644); err != nil {
		t.Fatal(err)
	}
	if f, err := Load(link); err != nil || f == nil {
		t.Fatalf("Load(link to 0644) = %v, %v; want success", f, err)
	}
	if err := os.Chmod(target, 0o666); err != nil {
		t.Fatal(err)
	}
	_, err := Load(link)
	wantLoadError(t, err, link, "group- or world-writable (mode 0666)")
}

func TestLoadUnreadable(t *testing.T) {
	p := writeConf(t, "[main]\n", 0o000)
	f, err := Load(p)
	if os.Geteuid() == 0 {
		if err != nil || f == nil {
			t.Fatalf("root Load = %v, %v; want success", f, err)
		}
		return
	}
	wantLoadError(t, err, p, "permission denied")
}

// A FIFO must be refused, not waited on: opening one for reading blocks until
// a writer appears unless the open is O_NONBLOCK.
func TestLoadRefusesFIFO(t *testing.T) {
	p := filepath.Join(t.TempDir(), "puppet.conf")
	if err := syscall.Mkfifo(p, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := Load(p); done <- err }()
	select {
	case err := <-done:
		wantLoadError(t, err, p, "not a regular file")
	case <-time.After(5 * time.Second):
		t.Fatal("Load blocked on a FIFO")
	}
}
