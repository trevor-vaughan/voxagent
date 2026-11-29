package agent

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// statusServer is a fakeCA whose non-CA requests are answered by h, which is
// all a server_list probe asks for.
func statusServer(t *testing.T, h http.HandlerFunc) *fakeCA {
	t.Helper()
	f := newFakeCA(t)
	f.other = h
	return f
}

func statusOK(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("running")) }

// deadPort is a port nothing listens on.
func deadPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

func ep(port int) Endpoint { return Endpoint{Host: "127.0.0.1", Port: port} }

// writeCA saves pem as ssldir/certs/ca.pem with the given mode.
func writeCA(t *testing.T, ssldir string, pem []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(ssldir, "certs"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(ssldir, "certs", "ca.pem")
	if err := os.WriteFile(p, pem, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
}

func TestSelectFirstDownUsesSecond(t *testing.T) {
	live := statusServer(t, statusOK)
	dead := deadPort(t)
	log := new(bytes.Buffer)
	got, err := SelectServer(context.Background(), []Endpoint{ep(dead), ep(live.port)}, 8140, t.TempDir(), 0, log)
	if err != nil {
		t.Fatal(err)
	}
	if got != ep(live.port) {
		t.Errorf("selected %v, want %v", got, ep(live.port))
	}
	prefix := "server_list: 127.0.0.1:" + strconv.Itoa(dead) + " is unavailable: "
	if s := log.String(); !strings.HasPrefix(s, prefix) || !strings.HasSuffix(s, "; trying the next server\n") || strings.Count(s, "\n") != 1 {
		t.Errorf("log = %q, want one line %q<err>; trying the next server", s, prefix)
	}
}

func TestSelectSkips500(t *testing.T) {
	bad := statusServer(t, func(w http.ResponseWriter, r *http.Request) { http.Error(w, "boom", 500) })
	live := statusServer(t, statusOK)
	log := new(bytes.Buffer)
	got, err := SelectServer(context.Background(), []Endpoint{ep(bad.port), ep(live.port)}, 8140, t.TempDir(), 0, log)
	if err != nil {
		t.Fatal(err)
	}
	if got != ep(live.port) {
		t.Errorf("selected %v, want %v", got, ep(live.port))
	}
	if s := log.String(); strings.Count(s, "\n") != 1 || !strings.Contains(s, "127.0.0.1:"+strconv.Itoa(bad.port)+" is unavailable: ") {
		t.Errorf("log = %q, want one warning naming the 500 server", s)
	}
}

func TestSelectMasterFallback(t *testing.T) {
	old := statusServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/status/v1/simple/master" {
			_, _ = w.Write([]byte("running"))
			return
		}
		http.NotFound(w, r)
	})
	log := new(bytes.Buffer)
	got, err := SelectServer(context.Background(), []Endpoint{ep(old.port)}, 8140, t.TempDir(), 0, log)
	if err != nil {
		t.Fatal(err)
	}
	if got != ep(old.port) || log.Len() != 0 {
		t.Errorf("selected %v, log %q; want %v and no log", got, log, ep(old.port))
	}
}

func TestSelectAllDown(t *testing.T) {
	d1, d2 := deadPort(t), deadPort(t)
	log := new(bytes.Buffer)
	_, err := SelectServer(context.Background(), []Endpoint{ep(d1), ep(d2)}, 8140, t.TempDir(), 0, log)
	if err == nil {
		t.Fatal("want an error when every server is down")
	}
	lines := strings.Split(strings.TrimSuffix(log.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("log = %q, want two lines", log)
	}
	if want := "server_list: 127.0.0.1:" + strconv.Itoa(d1) + " is unavailable: "; !strings.HasPrefix(lines[0], want) || !strings.HasSuffix(lines[0], "; trying the next server") {
		t.Errorf("first line = %q", lines[0])
	}
	if want := "server_list: 127.0.0.1:" + strconv.Itoa(d2) + " is unavailable: "; !strings.HasPrefix(lines[1], want) || strings.Contains(lines[1], "trying the next server") {
		t.Errorf("last line = %q, want no suffix", lines[1])
	}
}

func TestSelectPortDefault(t *testing.T) {
	live := statusServer(t, statusOK)
	got, err := SelectServer(context.Background(), []Endpoint{{Host: "127.0.0.1"}}, live.port, t.TempDir(), 0, new(bytes.Buffer))
	if err != nil {
		t.Fatal(err)
	}
	if got != ep(live.port) {
		t.Errorf("selected %v, want %v", got, ep(live.port))
	}
}

func TestSelectVerifiesWithSavedCA(t *testing.T) {
	x := newFakeCA(t)
	y := statusServer(t, statusOK)
	okPort := x.listen(http.HandlerFunc(statusOK)) // a second server under CA X
	ssldir := t.TempDir()
	writeCA(t, ssldir, x.caPEM, 0o644)

	// Served by CA Y while ca.pem holds CA X: skipped.
	log := new(bytes.Buffer)
	got, err := SelectServer(context.Background(), []Endpoint{ep(y.port), ep(okPort)}, 8140, ssldir, 0, log)
	if err != nil {
		t.Fatal(err)
	}
	if got != ep(okPort) {
		t.Errorf("selected %v, want the entry CA X vouches for (%v)", got, ep(okPort))
	}
	if !strings.Contains(log.String(), "127.0.0.1:"+strconv.Itoa(y.port)+" is unavailable") {
		t.Errorf("log = %q, want the CA Y entry reported unavailable", log)
	}

	// No ca.pem (first run): the CA Y entry is selected unverified.
	got, err = SelectServer(context.Background(), []Endpoint{ep(y.port), ep(okPort)}, 8140, t.TempDir(), 0, new(bytes.Buffer))
	if err != nil {
		t.Fatal(err)
	}
	if got != ep(y.port) {
		t.Errorf("first run selected %v, want %v", got, ep(y.port))
	}
}

func TestSelectRefusesUntrustedCA(t *testing.T) {
	live := statusServer(t, statusOK)
	ssldir := t.TempDir()
	writeCA(t, ssldir, live.caPEM, 0o664)
	if _, err := SelectServer(context.Background(), []Endpoint{ep(live.port)}, 8140, ssldir, 0, new(bytes.Buffer)); err == nil || !strings.Contains(err.Error(), "writable") {
		t.Errorf("err = %v, want a refusal of the group-writable ca.pem", err)
	}
	if got := live.seen(); len(got) != 0 {
		t.Errorf("probe sent despite untrusted ca.pem: %v", got)
	}
}

func TestSelectSkipsRightCAWrongHost(t *testing.T) {
	x := newFakeCA(t)
	port := x.listen(http.HandlerFunc(statusOK)) // its certificate names 127.0.0.1 only
	ssldir := t.TempDir()
	writeCA(t, ssldir, x.caPEM, 0o644)
	log := new(bytes.Buffer)
	_, err := SelectServer(context.Background(), []Endpoint{{Host: "localhost", Port: port}}, 8140, ssldir, 0, log)
	if !errors.Is(err, errNoServer) || !strings.Contains(log.String(), "x509") {
		t.Errorf("err = %v, log = %q; want errNoServer after an x509 name mismatch", err, log)
	}
}

func TestSelectStopsOnCancelledContext(t *testing.T) {
	live := statusServer(t, statusOK)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	log := new(bytes.Buffer)
	if _, err := SelectServer(ctx, []Endpoint{ep(live.port)}, 8140, t.TempDir(), 0, log); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if log.Len() != 0 {
		t.Errorf("log = %q, want none", log)
	}
}

func TestSelectEmptyList(t *testing.T) {
	if _, err := SelectServer(context.Background(), nil, 8140, t.TempDir(), 0, new(bytes.Buffer)); err == nil {
		t.Error("want an error for an empty list")
	}
}

func TestSelectTimesOutHungEntry(t *testing.T) {
	hung, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hung.Close() })
	go func() {
		for {
			c, err := hung.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = c.Close() }) // accepted, never answered
		}
	}()
	hungPort := hung.Addr().(*net.TCPAddr).Port
	live := statusServer(t, statusOK)
	log := new(bytes.Buffer)
	start := time.Now()
	got, err := SelectServer(context.Background(), []Endpoint{ep(hungPort), ep(live.port)}, 8140, t.TempDir(), 300*time.Millisecond, log)
	if err != nil {
		t.Fatal(err)
	}
	if got != ep(live.port) {
		t.Errorf("selected %v, want %v", got, ep(live.port))
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("selection took %v, want the 300ms timeout to bound the hung entry", d)
	}
	if s := log.String(); strings.Count(s, "\n") != 1 || !strings.Contains(s, "127.0.0.1:"+strconv.Itoa(hungPort)+" is unavailable: ") {
		t.Errorf("log = %q, want one warning naming the hung entry", s)
	}
}

func TestSelectStopsAtFirstSuccess(t *testing.T) {
	first := statusServer(t, statusOK)
	second := statusServer(t, statusOK)
	got, err := SelectServer(context.Background(), []Endpoint{ep(first.port), ep(second.port)}, 8140, t.TempDir(), 0, new(bytes.Buffer))
	if err != nil {
		t.Fatal(err)
	}
	if got != ep(first.port) {
		t.Errorf("selected %v, want %v", got, ep(first.port))
	}
	if r := second.seen(); len(r) != 0 {
		t.Errorf("second server saw %v, want no requests after the first succeeded", r)
	}
}
