package puppetconf

import (
	"fmt"
	"io"
	"os"
	"syscall"
)

// maxConfSize bounds how much of puppet.conf is read; it mirrors maxSSLFile
// in internal/agent/ssl.go.
const maxConfSize = 1 << 20

// Load reads and parses the puppet.conf at path. It returns (nil, nil) when
// the file does not exist. The file is opened first (following symlinks) and
// every check runs on the opened descriptor's fstat, so the trust decision
// applies to the bytes actually read (no stat-then-open race, D-107).
//
// The owner and mode rule mirrors checkOwner and the perm&0o022 check in
// internal/agent/ssl.go (internal/lib must not import internal/agent), with
// the same wording minus the path, which *Error already carries. Every
// failure is an *Error with Line 0.
func Load(path string) (*File, error) {
	fail := func(format string, args ...any) error {
		return &Error{Path: path, Reason: fmt.Sprintf(format, args...)}
	}
	// O_NONBLOCK keeps the open from waiting for a writer when path is a FIFO,
	// which the regular-file check below then refuses; it mirrors readTrusted
	// in internal/agent/ssl.go (minus O_NOFOLLOW: symlinks are followed).
	fh, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fail("%s", reasonOf(err))
	}
	defer func() { _ = fh.Close() }() // read-only: a close error loses nothing

	info, err := fh.Stat()
	if err != nil {
		return nil, fail("%s", reasonOf(err))
	}
	if !info.Mode().IsRegular() {
		return nil, fail("not a regular file")
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, fail("cannot read its owner")
	}
	if st.Uid != 0 && int(st.Uid) != os.Geteuid() {
		return nil, fail("owned by uid %d, not root or the running user", st.Uid)
	}
	if perm := info.Mode().Perm(); perm&0o022 != 0 {
		return nil, fail("group- or world-writable (mode %04o)", perm)
	}

	data, err := io.ReadAll(io.LimitReader(fh, maxConfSize+1))
	if err != nil {
		return nil, fail("%s", reasonOf(err))
	}
	if len(data) > maxConfSize {
		return nil, fail("exceeds the 1 MiB size limit")
	}
	return Parse(path, data)
}

// reasonOf returns the OS error's text without the "open <path>:" prefix
// that *os.PathError adds, since *Error prints the path itself.
func reasonOf(err error) string {
	if pe, ok := err.(*os.PathError); ok {
		return pe.Err.Error()
	}
	return err.Error()
}
