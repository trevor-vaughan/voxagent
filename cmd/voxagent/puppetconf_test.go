package main

import (
	"errors"
	"flag"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/voxagent/voxagent/internal/lib/puppetconf"
)

// writeConf writes a puppet.conf holding body at path with mode 0644, the
// mode Load trusts, whatever the umask.
func writeConf(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// withUID makes the commands see uid as the real uid for the test.
func withUID(t *testing.T, uid int) {
	t.Helper()
	saved := getuid
	getuid = func() int { return uid }
	t.Cleanup(func() { getuid = saved })
}

// inProcess runs fn with os.Stdout and os.Stderr captured.
func inProcess(t *testing.T, fn func() int) (stdout, stderr string, code int) {
	t.Helper()
	capture := func(target **os.File) (restore func() string) {
		rd, wr, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		read := make(chan string, 1)
		go func() {
			b, _ := io.ReadAll(rd)
			read <- string(b)
		}()
		saved := *target
		*target = wr
		return func() string {
			*target = saved
			if err := wr.Close(); err != nil {
				t.Fatal(err)
			}
			return <-read
		}
	}
	restoreOut := capture(&os.Stdout)
	restoreErr := capture(&os.Stderr)
	code = fn()
	return restoreOut(), restoreErr(), code
}

// dropFlags removes each "--name value" pair from args.
func dropFlags(args []string, names ...string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		if slices.Contains(names, args[i]) {
			i++
			continue
		}
		out = append(out, args[i])
	}
	return out
}

// agentFlagSet holds the agent's honoured flags with their compiled-in
// defaults, for calling applyPuppetConf directly.
func agentFlagSet(t *testing.T, args ...string) *flag.FlagSet {
	t.Helper()
	fs := flag.NewFlagSet("agent", flag.ContinueOnError)
	fs.String("server", "puppet", "")
	fs.Int("serverport", 8140, "")
	fs.String("certname", "", "")
	fs.String("environment", "production", "")
	fs.String("ssldir", "/etc/puppetlabs/puppet/ssl", "")
	var w puppetDurationFlag
	fs.Var(&w, "waitforcert", "")
	fs.String("pluginfactdest", "/opt/puppetlabs/puppet/cache/facts.d", "")
	fs.Bool("noop", false, "")
	fs.String("libdir", "/opt/puppetlabs/puppet/cache/lib", "")
	fs.String("vardir", "/opt/puppetlabs/puppet/cache", "")
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}
	return fs
}

func flagValue(fs *flag.FlagSet, name string) string { return fs.Lookup(name).Value.String() }

// --confdir names the file when --config is absent, and is the $confdir
// in force either way; --config alone leaves $confdir at the default.
func TestPuppetConfConfdirAndConfig(t *testing.T) {
	withUID(t, 1000)
	home := t.TempDir()
	t.Setenv("HOME", home)
	d := t.TempDir()
	writeConf(t, filepath.Join(d, "puppet.conf"), "[agent]\nserver = fromconfdir\n")
	c := writeConf(t, filepath.Join(t.TempDir(), "other.conf"), "[agent]\nserver = fromconfig\n")

	for _, tc := range []struct {
		name, confdir, config, server, ssldir string
	}{
		{"confdir", d, "", "fromconfdir", filepath.Join(d, "ssl")},
		{"config and confdir", d, c, "fromconfig", filepath.Join(d, "ssl")},
		{"config alone", "", c, "fromconfig", filepath.Join(home, ".puppetlabs/etc/puppet/ssl")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := agentFlagSet(t)
			if _, err := applyPuppetConf(fs, "agent", tc.confdir, tc.config, agentSettings, func(string) {}); err != nil {
				t.Fatal(err)
			}
			if got := flagValue(fs, "server"); got != tc.server {
				t.Errorf("server = %q, want %q", got, tc.server)
			}
			if got := flagValue(fs, "ssldir"); got != tc.ssldir {
				t.Errorf("ssldir = %q, want %q", got, tc.ssldir)
			}
		})
	}
}

// A flag beats the file and feeds the defaults derived from it.
func TestPuppetConfFlagFeedsDerivedDefaults(t *testing.T) {
	withUID(t, 1000)
	t.Setenv("HOME", t.TempDir())
	c := writeConf(t, filepath.Join(t.TempDir(), "puppet.conf"), "[main]\nvardir = /from/file\n")
	fs := agentFlagSet(t, "--vardir", "/x")
	if _, err := applyPuppetConf(fs, "agent", "", c, agentSettings, func(string) {}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"vardir": "/x", "libdir": "/x/lib", "pluginfactdest": "/x/facts.d"} {
		if got := flagValue(fs, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

// certname is set only when the file gives one: the default "" keeps the
// FQDN path.
func TestPuppetConfCertname(t *testing.T) {
	withUID(t, 1000)
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	for _, tc := range []struct{ body, want string }{
		{"", ""},
		{"[agent]\ncertname = node9.example.test\n", "node9.example.test"},
	} {
		c := writeConf(t, filepath.Join(dir, "puppet.conf"), tc.body)
		fs := agentFlagSet(t)
		if _, err := applyPuppetConf(fs, "agent", "", c, agentSettings, func(string) {}); err != nil {
			t.Fatal(err)
		}
		if got := flagValue(fs, "certname"); got != tc.want {
			t.Errorf("body %q: certname = %q, want %q", tc.body, got, tc.want)
		}
	}
}

// A file value the flag refuses is blamed on its line.
func TestPuppetConfSetErrorIsLocated(t *testing.T) {
	withUID(t, 1000)
	t.Setenv("HOME", t.TempDir())
	c := writeConf(t, filepath.Join(t.TempDir(), "puppet.conf"), "[main]\n\n[agent]\nwaitforcert = abc\n")
	_, err := applyPuppetConf(agentFlagSet(t), "agent", "", c, agentSettings, func(string) {})
	var pe *puppetconf.Error
	if !errors.As(err, &pe) || pe.Path != c || pe.Line != 4 || !strings.Contains(pe.Reason, `Invalid duration format "abc"`) {
		t.Fatalf("err = %#v, want a *puppetconf.Error at %s:4", err, c)
	}
}

// A home directory that is not absolute refuses the run as a plain error.
func TestPuppetConfBadHomeRefuses(t *testing.T) {
	withUID(t, 1000)
	t.Setenv("HOME", "relative/home")
	_, err := applyPuppetConf(agentFlagSet(t), "agent", "", "", agentSettings, func(string) {})
	if err == nil || !strings.Contains(err.Error(), "not absolute") {
		t.Fatalf("err = %v, want a refusal naming the home directory", err)
	}
}

func TestApplyReadsNoopFromUserSection(t *testing.T) {
	bin := buildBinary(t)
	dir := t.TempDir()
	target := filepath.Join(dir, "a.txt")
	reports := filepath.Join(dir, "reports")
	cat := writeCatalog(t, dir, []map[string]any{fileResource(target, map[string]any{"ensure": "file", "content": "x\n"})})
	c := writeConf(t, filepath.Join(dir, "puppet.conf"), "[user]\nnoop = true\n")

	_, stderr, code := run(t, bin, "apply", "--config", c, "--catalog", cat, "--report-dir", reports)
	if code != 0 {
		t.Fatalf("exit = %d\n%s", code, stderr)
	}
	if _, err := os.Lstat(target); err == nil {
		t.Error("noop from [user] did not stop the file being created")
	}
	if rep := readReport(t, reports); rep["noop"] != true {
		t.Errorf("report noop = %v, want true", rep["noop"])
	}
}

// [agent] is not apply's section.
func TestApplyIgnoresAgentSection(t *testing.T) {
	bin := buildBinary(t)
	dir := t.TempDir()
	target := filepath.Join(dir, "a.txt")
	cat := writeCatalog(t, dir, []map[string]any{fileResource(target, map[string]any{"ensure": "file", "content": "x\n"})})
	c := writeConf(t, filepath.Join(dir, "puppet.conf"), "[agent]\nnoop = true\n")

	_, stderr, code := run(t, bin, "apply", "--config", c, "--catalog", cat)
	if code != 0 {
		t.Fatalf("exit = %d\n%s", code, stderr)
	}
	if _, err := os.Lstat(target); err != nil {
		t.Errorf("[agent] noop applied to apply: %v", err)
	}
}

func clientbucketContents(vardir string) string {
	const sum = "01d09d19c2139a46aebfb577780d123d7396e97201bc7ead210a2ebff8239dee"
	return filepath.Join(vardir, "clientbucket", "0", "1", "d", "0", "9", "d", "1", "9", sum, "contents")
}

// backedUpCatalog is a catalog that backs up dir/f ("old\n") to the
// clientbucket.
func backedUpCatalog(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "f")
	if err := os.WriteFile(path, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return writeCatalog(t, dir, []map[string]any{
		fileResource(path, map[string]any{"content": "new\n", "backup": "puppet"}),
	})
}

func TestApplyMainSectionVardir(t *testing.T) {
	bin := buildBinary(t)
	dir, vardir := t.TempDir(), t.TempDir()
	cat := backedUpCatalog(t, dir)
	c := writeConf(t, filepath.Join(dir, "puppet.conf"), "[main]\nvardir = "+vardir+"\n")

	_, stderr, code := run(t, bin, "apply", "--config", c, "--catalog", cat)
	if code != 0 {
		t.Fatalf("exit = %d\n%s", code, stderr)
	}
	if b, err := os.ReadFile(clientbucketContents(vardir)); err != nil || string(b) != "old\n" {
		t.Errorf("clientbucket = %q, %v; want the old content under [main]'s vardir", b, err)
	}
}

// A non-root run's default vardir is under $HOME (spec §3.1). The uid is
// injected so the non-root branch runs as root too.
func TestNonRootDefaultsUseHome(t *testing.T) {
	withUID(t, 1000)
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := t.TempDir()
	cat := backedUpCatalog(t, dir)

	_, stderr, code := inProcess(t, func() int { return applyCommand([]string{"--catalog", cat}) })
	if code != 0 {
		t.Fatalf("exit = %d\n%s", code, stderr)
	}
	want := clientbucketContents(filepath.Join(home, ".puppetlabs/opt/puppet/cache"))
	if b, err := os.ReadFile(want); err != nil || string(b) != "old\n" {
		t.Errorf("clientbucket %s = %q, %v; want the old content", want, b, err)
	}
}

// As root the defaults are root's, whatever $HOME says.
func TestRootDefaults(t *testing.T) {
	withUID(t, 0)
	t.Setenv("HOME", t.TempDir())
	c := filepath.Join(t.TempDir(), "absent.conf")
	fs := agentFlagSet(t)
	var lines []string
	if _, err := applyPuppetConf(fs, "agent", "", c, agentSettings, func(l string) { lines = append(lines, l) }); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"vardir": "/opt/puppetlabs/puppet/cache", "libdir": "/opt/puppetlabs/puppet/cache/lib",
		"ssldir": "/etc/puppetlabs/puppet/ssl",
	} {
		if got := flagValue(fs, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	want := []string{"puppet.conf: " + c + " (absent)", "puppet.conf: vardir = /opt/puppetlabs/puppet/cache (default)"}
	for _, w := range want {
		if !slices.Contains(lines, w) {
			t.Errorf("debug lines lack %q: %q", w, lines)
		}
	}
}

// Flags keep the validation they had before puppet.conf was read: the
// command's own message, no puppet.conf label.
func TestAgentServerportFlagValidation(t *testing.T) {
	bin := buildBinary(t)
	base := agentScratch(t)
	f := newFakeServer(t, filepath.Join(base, "managed.txt"))

	_, stderr, code := run(t, bin, append(agentArgs(t, base, f), "--serverport", "0", "--detailed-exitcodes")...)
	assertRefused(t, stderr, code, "voxagent: --serverport 0 is not a TCP port\n")
	if strings.Contains(stderr, "puppet.conf:") {
		t.Errorf("a flag error is labelled puppet.conf:\n%s", stderr)
	}
	if got := f.seen(); len(got) != 0 {
		t.Errorf("requests = %v, want none", got)
	}
}

// A relative --vardir is taken as before (pinned against 0583279): the
// clientbucket lands under the working directory.
func TestApplyRelativeVardirFlag(t *testing.T) {
	bin := buildBinary(t)
	dir := t.TempDir()
	cat := backedUpCatalog(t, dir)
	c := writeConf(t, filepath.Join(dir, "puppet.conf"), "")

	cmd := exec.Command(bin, "apply", "--config", c, "--catalog", cat, "--vardir", "rel/v")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	if strings.Contains(string(out), "puppet.conf:") {
		t.Errorf("a flag value was judged as puppet.conf's:\n%s", out)
	}
	if b, err := os.ReadFile(clientbucketContents(filepath.Join(dir, "rel/v"))); err != nil || string(b) != "old\n" {
		t.Errorf("clientbucket = %q, %v; want the old content under <cwd>/rel/v\n%s", b, err, out)
	}
}

func TestAgentFlagBeatsPuppetConf(t *testing.T) {
	bin := buildBinary(t)
	base := agentScratch(t)
	f := newFakeServer(t, filepath.Join(base, "managed.txt"))
	c := writeConf(t, filepath.Join(base, "puppet.conf"), "[agent]\nserver = 192.0.2.1\n")

	_, stderr, code := run(t, bin, append(agentArgs(t, base, f), "--config", c, "--detailed-exitcodes")...)
	if code != 2 {
		t.Fatalf("exit = %d, want 2 (changes)\n%s", code, stderr)
	}
}

func TestAgentServerFromPuppetConf(t *testing.T) {
	bin := buildBinary(t)
	base := agentScratch(t)
	f := newFakeServer(t, filepath.Join(base, "managed.txt"))
	c := writeConf(t, filepath.Join(base, "puppet.conf"),
		"[agent]\nserver = 127.0.0.1\nserverport = "+strconv.Itoa(f.port)+"\ncertname = "+agentCertname+"\n")
	args := dropFlags(agentArgs(t, base, f), "--server", "--serverport", "--certname")

	_, stderr, code := run(t, bin, append(args, "--config", c, "--detailed-exitcodes")...)
	if code != 2 {
		t.Fatalf("exit = %d, want 2 (changes)\n%s", code, stderr)
	}
	if !slices.Contains(f.seen(), "PUT /puppet-ca/v1/certificate_request/"+agentCertname) {
		t.Errorf("no CSR for the file's certname: %v", f.seen())
	}
}

// A broken file refuses the run before anything is fetched or applied.
func TestBrokenPuppetConfRefusesAndAppliesNothing(t *testing.T) {
	t.Run("apply", func(t *testing.T) {
		bin := buildBinary(t)
		dir := t.TempDir()
		target := filepath.Join(dir, "a.txt")
		cat := writeCatalog(t, dir, []map[string]any{fileResource(target, map[string]any{"ensure": "file", "content": "x\n"})})
		c := writeConf(t, filepath.Join(dir, "puppet.conf"), "garbage\n")

		_, stderr, code := run(t, bin, "apply", "--config", c, "--catalog", cat, "--detailed-exitcodes")
		assertRefused(t, stderr, code, "voxagent: puppet.conf: "+c+":1: Could not match line garbage\n")
		if _, err := os.Lstat(target); err == nil {
			t.Error("a broken puppet.conf still applied the catalog")
		}
	})
	t.Run("agent", func(t *testing.T) {
		bin := buildBinary(t)
		base := agentScratch(t)
		target := filepath.Join(base, "managed.txt")
		f := newFakeServer(t, target)
		c := writeConf(t, filepath.Join(base, "puppet.conf"), "garbage\n")

		_, stderr, code := run(t, bin, append(agentArgs(t, base, f), "--config", c, "--detailed-exitcodes")...)
		assertRefused(t, stderr, code, "voxagent: puppet.conf: "+c+":1: Could not match line garbage\n")
		if _, err := os.Lstat(target); err == nil {
			t.Error("a broken puppet.conf still applied the catalog")
		}
		if got := f.seen(); len(got) != 0 {
			t.Errorf("requests = %v, want none", got)
		}
	})
}

// assertRefused checks a could-not-run refusal under --detailed-exitcodes.
func assertRefused(t *testing.T, stderr string, code int, want string) {
	t.Helper()
	if code != 1 {
		t.Errorf("exit = %d, want 1 (could not run, detailed)\n%s", code, stderr)
	}
	if !strings.Contains(stderr, want) {
		t.Errorf("stderr lacks %q:\n%s", want, stderr)
	}
	if got := lastLine(stderr); got != "voxagent: outcome=could-not-run" {
		t.Errorf("last stderr line = %q", got)
	}
}

func TestUntrustedPuppetConfRefuses(t *testing.T) {
	bin := buildBinary(t)
	dir := t.TempDir()
	target := filepath.Join(dir, "a.txt")
	cat := writeCatalog(t, dir, []map[string]any{fileResource(target, map[string]any{"ensure": "file", "content": "x\n"})})
	c := writeConf(t, filepath.Join(dir, "puppet.conf"), "[user]\n")
	if err := os.Chmod(c, 0o666); err != nil {
		t.Fatal(err)
	}

	_, stderr, code := run(t, bin, "apply", "--config", c, "--catalog", cat, "--detailed-exitcodes")
	assertRefused(t, stderr, code, "voxagent: puppet.conf: "+c+": group- or world-writable (mode 0666)\n")
	if _, err := os.Lstat(target); err == nil {
		t.Error("an untrusted puppet.conf still applied the catalog")
	}
}

// A setting voxagent does not implement is named, never its value, and the
// run goes on.
func TestUnknownSettingWarnsAndRuns(t *testing.T) {
	bin := buildBinary(t)
	dir := t.TempDir()
	target := filepath.Join(dir, "a.txt")
	cat := writeCatalog(t, dir, []map[string]any{fileResource(target, map[string]any{"ensure": "file", "content": "x\n"})})
	c := writeConf(t, filepath.Join(dir, "puppet.conf"), "[user]\nhttp_proxy_password = hunter2\n")

	_, stderr, code := run(t, bin, "apply", "--config", c, "--catalog", cat)
	if code != 0 {
		t.Fatalf("exit = %d\n%s", code, stderr)
	}
	want := "voxagent: puppet.conf: ignoring setting 'http_proxy_password' ([user], line 2); voxagent does not implement it\n"
	if !strings.Contains(stderr, want) {
		t.Errorf("stderr lacks %q:\n%s", want, stderr)
	}
	if strings.Contains(stderr, "hunter2") {
		t.Errorf("the warning printed the value:\n%s", stderr)
	}
	if _, err := os.Lstat(target); err != nil {
		t.Errorf("the run did not apply: %v", err)
	}
}

func TestConfdirFlag(t *testing.T) {
	bin := buildBinary(t)
	dir := t.TempDir()
	d := filepath.Join(dir, "confdir")
	writeConf(t, filepath.Join(d, "puppet.conf"), "[user]\nnoop = true\n")
	other := writeConf(t, filepath.Join(dir, "other.conf"), "[user]\nnoop = false\n")

	for _, tc := range []struct {
		name    string
		args    []string
		created bool
	}{
		{"confdir", []string{"--confdir", d}, false},
		{"config beats confdir", []string{"--confdir", d, "--config", other}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sub := t.TempDir()
			target := filepath.Join(sub, "a.txt")
			cat := writeCatalog(t, sub, []map[string]any{fileResource(target, map[string]any{"ensure": "file", "content": "x\n"})})
			_, stderr, code := run(t, bin, append([]string{"apply", "--catalog", cat}, tc.args...)...)
			if code != 0 {
				t.Fatalf("exit = %d\n%s", code, stderr)
			}
			if _, err := os.Lstat(target); (err == nil) != tc.created {
				t.Errorf("created = %v, want %v\n%s", err == nil, tc.created, stderr)
			}
		})
	}
}

// The run helper keeps the developer's ~/.puppetlabs puppet.conf (and root's
// /etc/puppetlabs one) away from every test that does not name its own.
func TestRunHelperIgnoresHostPuppetConf(t *testing.T) {
	bin := buildBinary(t)
	h := t.TempDir()
	writeConf(t, filepath.Join(h, ".puppetlabs/etc/puppet/puppet.conf"), "[user]\nnoop = true\n")
	t.Setenv("HOME", h)
	dir := t.TempDir()
	target := filepath.Join(dir, "a.txt")
	cat := writeCatalog(t, dir, []map[string]any{fileResource(target, map[string]any{"ensure": "file", "content": "x\n"})})

	if os.Geteuid() != 0 {
		// Control: unisolated, this HOME's file does take effect.
		_, stderr, code := inProcess(t, func() int { return applyCommand([]string{"--catalog", cat}) })
		if code != 0 {
			t.Fatalf("control exit = %d\n%s", code, stderr)
		}
		if _, err := os.Lstat(target); err == nil {
			t.Fatal("control: the HOME puppet.conf's noop was not read, so this test proves nothing")
		}
	}
	_, stderr, code := run(t, bin, "apply", "--catalog", cat)
	if code != 0 {
		t.Fatalf("exit = %d\n%s", code, stderr)
	}
	if _, err := os.Lstat(target); err != nil {
		t.Errorf("the host puppet.conf reached the run: %v\n%s", err, stderr)
	}
}

// --debug names the file and, for honoured settings only, each value's
// origin.
func TestDebugShowsOrigins(t *testing.T) {
	bin := buildBinary(t)
	base := agentScratch(t)
	f := newFakeServer(t, filepath.Join(base, "managed.txt"))
	c := writeConf(t, filepath.Join(base, "puppet.conf"),
		"[main]\nhttp_proxy_password = hunter2\n[agent]\nserver = 127.0.0.1\n")
	args := dropFlags(agentArgs(t, base, f), "--server")

	stdout, stderr, code := run(t, bin, append(args, "--config", c, "--debug")...)
	if code != 0 {
		t.Fatalf("exit = %d\n%s", code, stderr)
	}
	for _, want := range []string{
		"Debug: voxagent: puppet.conf: " + c + "\n",
		"Debug: voxagent: puppet.conf: server = 127.0.0.1 (puppet.conf [agent] line 4)\n",
		"Debug: voxagent: puppet.conf: serverport = " + strconv.Itoa(f.port) + " (flag)\n",
		"Debug: voxagent: puppet.conf: environment = production (default)\n",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout+stderr, "hunter2") {
		t.Errorf("a non-honoured value was printed:\n%s\n%s", stdout, stderr)
	}

	// An absent file is named as such.
	stdout, stderr, code = run(t, bin, append(agentArgs(t, agentScratch(t), f), "--debug")...)
	if code != 0 {
		t.Fatalf("exit = %d\n%s", code, stderr)
	}
	if !strings.Contains(stdout, " (absent)\n") {
		t.Errorf("stdout does not say the file was absent:\n%s", stdout)
	}
}
