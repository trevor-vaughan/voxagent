package puppetconf

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"os/user"
	"strings"
	"testing"
)

type resolveCase struct {
	Name        string            `json:"name"`
	ConfB64     string            `json:"conf_b64"`
	ConfPresent bool              `json:"conf_present"`
	RunMode     string            `json:"run_mode"`
	UID         string            `json:"uid"`
	Flags       map[string]string `json:"flags"`
	Query       []string          `json:"query"`
	Values      map[string]string `json:"values"`
	PuppetError *string           `json:"puppet_error"`
}

func probeEnv(root bool) Env {
	return Env{
		Root:     root,
		Home:     func() (string, error) { return "/home/probe", nil },
		Certname: func() (string, error) { return "node.example.test", nil },
	}
}

func mustParse(t *testing.T, text string) *File {
	t.Helper()
	f, err := Parse("/etc/puppet.conf", []byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestResolveCorpus(t *testing.T) {
	raw, err := os.ReadFile("testdata/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var corpus struct {
		Cases []resolveCase `json:"cases"`
	}
	if err := json.Unmarshal(raw, &corpus); err != nil {
		t.Fatal(err)
	}
	// Cases where voxagent refuses and Puppet does not, or where Puppet's
	// failure is not a parse error.
	refuses := map[string]bool{
		"m7_relative_vardir":          true, // spec §4: vardir must be absolute; Puppet expands it
		"m9_server_true":              true, // spec §4: boolean where a string is expected; Puppet prints "true"
		"m8_noop_yes":                 true, // spec §4 noop row (M8); Puppet errors too
		"p2_serverport_abc":           true, // spec §4 serverport row; Puppet errors too
		"m14_serverport_leading_zero": true, // spec §4 + ruling 3: Ruby Integer() rejects 08140 too
		"m3_cycle":                    true, // spec §3.3 cycle refuses; Puppet's message is "stack level too deep"
		"d111_report_no":              true, // spec §2 report row (like noop, M8); Puppet errors too
		// D-111: Puppet's config print accepts these server_list values; voxagent refuses them.
		"d111_server_list_two_colons": true,
		"d111_server_list_port_abc":   true,
	}
	// measure.sh passed confdir=@none (no --confdir) for these.
	defaultConfdir := map[string]bool{"p1_root_defaults": true, "p1_nonroot_defaults_no_confdir": true}
	for _, c := range corpus.Cases {
		t.Run(c.Name, func(t *testing.T) {
			var f *File
			if c.ConfPresent {
				data, err := base64.StdEncoding.DecodeString(c.ConfB64)
				if err != nil {
					t.Fatal(err)
				}
				f, err = Parse("/tmp/pc/"+c.Name+"/etc/puppet.conf", data)
				if err != nil {
					// Ruling 10: Parse's refusals are Task 2's (TestParseCorpus).
					if c.PuppetError == nil {
						t.Fatalf("Parse refused a case Puppet accepted: %v", err)
					}
					return
				}
			}
			env := probeEnv(c.UID == "root")
			if pc, ok := c.Values["certname"]; ok {
				env.Certname = func() (string, error) { return pc, nil }
			}
			confdir := "/tmp/pc/" + c.Name + "/etc"
			_, viaConfig := c.Flags["config"]
			if defaultConfdir[c.Name] || viaConfig {
				confdir, err = DefaultConfdir(env)
				if err != nil {
					t.Fatal(err)
				}
			}
			flags := map[string]string{}
			for k, v := range c.Flags {
				if k != "config" { // file location, not a setting
					flags[k] = v
				}
			}
			var want []string
			for _, q := range c.Query {
				switch q {
				case "confdir":
					// Resolve is given the confdir; compare it directly.
				case "masterport":
					// Ruling 2: the agent uses Puppet's printed serverport;
					// printed masterport differs in m2_* and is not compared.
				case "serverport":
					want = append(want, "masterport")
				default:
					want = append(want, q)
				}
			}
			got, _, err := Resolve(f, c.RunMode, confdir, flags, want, env)
			if refuses[c.Name] {
				if err == nil {
					t.Fatalf("want refusal, got %v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if c.Values == nil {
				t.Fatalf("Puppet printed no values (%v) but Resolve succeeded: %v", c.PuppetError, got)
			}
			for _, q := range c.Query {
				expect := c.Values[q]
				var v Value
				switch q {
				case "confdir":
					if confdir != expect {
						t.Errorf("confdir = %q, want %q", confdir, expect)
					}
					continue
				case "masterport":
					continue
				case "serverport":
					v = got["masterport"]
				default:
					v = got[q]
				}
				if v.Origin.Source == "default" {
					switch q {
					case "waitforcert":
						expect = "0" // spec §4: voxagent's default stays 0, not Puppet's 120
					case "certname":
						expect = "" // caller keeps its FQDN path
					}
				}
				if v.Value != expect {
					t.Errorf("%s = %q (origin %+v), want %q", q, v.Value, v.Origin, expect)
				}
			}
		})
	}
}

func TestResolveFlagFeedsDerivedDefault(t *testing.T) {
	// m13_vardir_flag: Puppet interpolates a CLI vardir into derived defaults.
	got, _, err := Resolve(nil, "agent", "/etc/puppetlabs/puppet", map[string]string{"vardir": "/x"},
		[]string{"vardir", "libdir", "pluginfactdest"}, probeEnv(true))
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]Value{
		"vardir":         {"/x", Origin{Source: "flag"}},
		"libdir":         {"/x/lib", Origin{Source: "default"}},
		"pluginfactdest": {"/x/facts.d", Origin{Source: "default"}},
	} {
		if got[name] != want {
			t.Errorf("%s = %+v, want %+v", name, got[name], want)
		}
	}
}

func TestResolvePrecedence(t *testing.T) {
	f := mustParse(t, "[agent]\nserver=a\n[main]\nserver=m\n[user]\nserver=u\n")
	// p1_sections_agent/p1_sections_user and p2_flag_over_conf.
	got, _, err := Resolve(f, "agent", "/c", map[string]string{"server": "c"}, []string{"server"}, probeEnv(true))
	if err != nil {
		t.Fatal(err)
	}
	if want := (Value{"c", Origin{Source: "flag"}}); got["server"] != want {
		t.Errorf("flag: %+v, want %+v", got["server"], want)
	}
	got, _, err = Resolve(f, "agent", "/c", nil, []string{"server"}, probeEnv(true))
	if err != nil {
		t.Fatal(err)
	}
	if want := (Value{"a", Origin{"puppet.conf", "agent", 2}}); got["server"] != want {
		t.Errorf("agent: %+v, want %+v", got["server"], want)
	}
	got, _, err = Resolve(f, "user", "/c", nil, []string{"server"}, probeEnv(true))
	if err != nil {
		t.Fatal(err)
	}
	if got["server"].Value != "u" {
		t.Errorf("user: %+v, want u", got["server"])
	}
	got, _, err = Resolve(mustParse(t, "[main]\nserver=m\n"), "agent", "/c", nil, []string{"server"}, probeEnv(true))
	if err != nil {
		t.Fatal(err)
	}
	if want := (Value{"m", Origin{"puppet.conf", "main", 2}}); got["server"] != want {
		t.Errorf("main: %+v, want %+v", got["server"], want)
	}
	got, _, err = Resolve(nil, "agent", "/c", nil, []string{"server"}, probeEnv(true))
	if err != nil {
		t.Fatal(err)
	}
	if want := (Value{"puppet", Origin{Source: "default"}}); got["server"] != want {
		t.Errorf("default: %+v, want %+v", got["server"], want)
	}
}

func TestResolveFirstOccurrenceWins(t *testing.T) {
	// m1_repeated_setting, m17_duplicate_agent_headers.
	for _, text := range []string{"[agent]\nserver=one\nserver=two\n", "[agent]\nserver=one\n[agent]\nserver=two\n"} {
		got, _, err := Resolve(mustParse(t, text), "agent", "/c", nil, []string{"server"}, probeEnv(true))
		if err != nil {
			t.Fatal(err)
		}
		if want := (Value{"one", Origin{"puppet.conf", "agent", 2}}); got["server"] != want {
			t.Errorf("%q: %+v, want %+v", text, got["server"], want)
		}
	}
}

func TestResolveServerportAlias(t *testing.T) {
	cases := []struct {
		text string
		want Value
	}{
		{"[agent]\nserverport = 9000\n", Value{"9000", Origin{"puppet.conf", "agent", 2}}},
		{"[agent]\nmasterport = 9000\n", Value{"9000", Origin{"puppet.conf", "agent", 2}}},
		// m2_masterport_then_serverport, m2_serverport_then_masterport: serverport wins.
		{"[agent]\nmasterport=1111\nserverport=2222\n", Value{"2222", Origin{"puppet.conf", "agent", 3}}},
		{"[agent]\nserverport=2222\nmasterport=1111\n", Value{"2222", Origin{"puppet.conf", "agent", 2}}},
		// Ruling 2: serverport in any read section beats masterport.
		{"[main]\nserverport=2222\n[agent]\nmasterport=1111\n", Value{"2222", Origin{"puppet.conf", "main", 2}}},
	}
	for _, c := range cases {
		got, _, err := Resolve(mustParse(t, c.text), "agent", "/c", nil, []string{"masterport"}, probeEnv(true))
		if err != nil {
			t.Fatal(err)
		}
		if got["masterport"] != c.want {
			t.Errorf("%q: %+v, want %+v", c.text, got["masterport"], c.want)
		}
	}
	got, _, err := Resolve(mustParse(t, "[agent]\nserverport=2222\n"), "agent", "/c",
		map[string]string{"masterport": "7000"}, []string{"masterport"}, probeEnv(true))
	if err != nil {
		t.Fatal(err)
	}
	if want := (Value{"7000", Origin{Source: "flag"}}); got["masterport"] != want {
		t.Errorf("flag: %+v, want %+v", got["masterport"], want)
	}
}

func wantReason(t *testing.T, err error, reason string, line int) {
	t.Helper()
	var pe *Error
	if !errors.As(err, &pe) {
		t.Fatalf("want *Error %q, got %v", reason, err)
	}
	if pe.Reason != reason || pe.Line != line || pe.Path != "/etc/puppet.conf" {
		t.Errorf("got %+v, want reason %q line %d", pe, reason, line)
	}
}

func TestResolveInterpolation(t *testing.T) {
	f := mustParse(t, "[main]\nvardir = /v\n[agent]\nlibdir = $vardir/x\npluginfactdest = /p/$run_mode\nssldir = $confdir/ssl\n")
	got, _, err := Resolve(f, "agent", "/c", nil, []string{"libdir", "pluginfactdest", "ssldir"}, probeEnv(true))
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"libdir": "/v/x", "pluginfactdest": "/p/agent", "ssldir": "/c/ssl"} {
		if got[name].Value != want {
			t.Errorf("%s = %q, want %q", name, got[name].Value, want)
		}
	}

	// $serverport and $masterport are the effective port, from the file or a flag.
	for _, flags := range []map[string]string{nil, {"masterport": "7000"}} {
		got, _, err = Resolve(mustParse(t, "[agent]\nserverport = 9000\nserver = h$serverport\nenvironment = e$masterport\n"),
			"agent", "/c", flags, []string{"server", "environment"}, probeEnv(true))
		if err != nil {
			t.Fatal(err)
		}
		port := "9000"
		if flags != nil {
			port = "7000"
		}
		if got["server"].Value != "h"+port || got["environment"].Value != "e"+port {
			t.Errorf("flags %v: port interpolation: %+v", flags, got)
		}
	}

	// $certname calls Env.Certname only when its origin is the default.
	got, _, err = Resolve(mustParse(t, "[agent]\nssldir = /s/$certname\n"), "agent", "/c", nil,
		[]string{"ssldir", "certname"}, probeEnv(true))
	if err != nil {
		t.Fatal(err)
	}
	if got["ssldir"].Value != "/s/node.example.test" || got["certname"].Value != "" {
		t.Errorf("certname interpolation: %+v", got)
	}

	// D-108.
	_, _, err = Resolve(mustParse(t, "[agent]\nvardir = $codedir/v\n"), "agent", "/c", nil, []string{"vardir"}, probeEnv(true))
	wantReason(t, err, "cannot interpolate $codedir: voxagent does not implement setting 'codedir'", 2)

	// m3_cycle.
	_, _, err = Resolve(mustParse(t, "[main]\nvardir=$libdir\nlibdir=$vardir/lib\n"), "agent", "/c", nil,
		[]string{"vardir", "libdir"}, probeEnv(true))
	wantReason(t, err, "cannot interpolate $vardir: it refers back to itself (vardir -> libdir -> vardir)", 3)

	// A cycle through a default is blamed on the file line that started it.
	_, _, err = Resolve(mustParse(t, "[main]\nvardir=$libdir\n"), "agent", "/c", nil, []string{"vardir"}, probeEnv(true))
	wantReason(t, err, "cannot interpolate $vardir: it refers back to itself (vardir -> libdir -> vardir)", 2)

	// m4_environment_in_vardir: left literal, not a D-108 refusal.
	got, _, err = Resolve(mustParse(t, "[main]\nvardir=/srv/$environment\n"), "agent", "/c", nil,
		[]string{"vardir", "libdir"}, probeEnv(true))
	if err != nil {
		t.Fatal(err)
	}
	if got["vardir"].Value != "/srv/$environment" || got["libdir"].Value != "/srv/$environment/lib" {
		t.Errorf("environment: %+v", got)
	}
}

func TestResolveTypes(t *testing.T) {
	ok := []struct{ text, name, want string }{
		{"[agent]\nserverport = 0x1f90\n", "masterport", "8080"}, // m14_serverport_hex
		{"[agent]\nserverport = 65535\n", "masterport", "65535"},
		{"[agent]\nnoop = true\n", "noop", "true"}, // p2_noop_true
		{"[agent]\nnoop = FALSE\n", "noop", "false"},
		{"[agent]\nreport = FALSE\n", "report", "false"},
		{"[agent]\nreport = true\n", "report", "true"}, // Bool-flagged value, as noop's
		{"[agent]\nca_port = 0x1f90\n", "ca_port", "8080"},
		{"[agent]\nreport_port = 9\n", "report_port", "9"},
		{"[agent]\nserver_list = a:8141\n", "server_list", "a:8141"},
		{"[agent]\nserver_list = a , b\n", "server_list", "a , b"},       // unchanged
		{"[agent]\nserver = s\nca_server = $server\n", "ca_server", "s"}, // d111_ca_server_interp
	}
	for _, c := range ok {
		got, _, err := Resolve(mustParse(t, c.text), "agent", "/c", nil, []string{c.name}, probeEnv(true))
		if err != nil {
			t.Errorf("%q: %v", c.text, err)
			continue
		}
		if got[c.name].Value != c.want {
			t.Errorf("%q: %s = %q, want %q", c.text, c.name, got[c.name].Value, c.want)
		}
	}
	bad := []struct {
		text, name, reason string
		line               int
	}{
		{"[agent]\nserverport = 08140\n", "masterport", `serverport "08140" is not an integer`, 2}, // m14_serverport_leading_zero
		{"[agent]\nserverport = abc\n", "masterport", `serverport "abc" is not an integer`, 2},     // p2_serverport_abc
		{"[agent]\nserverport = 0\n", "masterport", "serverport 0 is not between 1 and 65535", 2},
		{"[agent]\nmasterport = 65536\n", "masterport", "masterport 65536 is not between 1 and 65535", 2},
		{"[agent]\nnoop = yes\n", "noop", "noop must be true or false", 2},                  // m8_noop_yes
		{"[agent]\nserver = true\n", "server", "server must be a string, not a boolean", 2}, // m9_server_true
		{"[agent]\nvardir = rel/v\n", "vardir", "vardir must be an absolute path", 2},       // m7_relative_vardir
		{"[agent]\nserver =\n", "server", "server must not be empty", 2},
		{"[agent]\nreport = yes\n", "report", "report must be true or false", 2},
		{"[agent]\nca_port = 0\n", "ca_port", "ca_port 0 is not between 1 and 65535", 2},
		{"[agent]\nreport_port = abc\n", "report_port", `report_port "abc" is not an integer`, 2},
		{"[agent]\nca_server =\n", "ca_server", "ca_server must not be empty", 2},
		{"[agent]\nreport_server =\n", "report_server", "report_server must not be empty", 2},
		{"[agent]\nca_server = true\n", "ca_server", "ca_server must be a string, not a boolean", 2},
		{"[agent]\nserver_list = a,,b\n", "server_list", "server_list entry 2: empty", 2},
		// A referenced setting is checked where it is set.
		{"[agent]\nssldir = $vardir\nvardir = $server\n", "ssldir", "vardir must be an absolute path", 3},
	}
	for _, c := range bad {
		_, _, err := Resolve(mustParse(t, c.text), "agent", "/c", nil, []string{c.name}, probeEnv(true))
		wantReason(t, err, c.reason, c.line)
	}
}

func TestResolveServerSettingDefaults(t *testing.T) {
	flags := map[string]string{"server": "s", "masterport": "9"}
	want := map[string]string{"ca_server": "s", "report_server": "s", "ca_port": "9", "report_port": "9", "report": "true", "server_list": ""}
	names := make([]string, 0, len(want))
	for n := range want {
		names = append(names, n)
	}
	got, _, err := Resolve(nil, "agent", "/c", flags, names, probeEnv(true))
	if err != nil {
		t.Fatal(err)
	}
	for n, w := range want {
		if got[n].Value != w || got[n].Origin.Source != "default" {
			t.Errorf("%s = %+v, want %q from default", n, got[n], w)
		}
	}
}

// A flag's value is returned verbatim, untyped and uninterpolated: the
// caller validates its flags. It still feeds the defaults derived from it,
// and those are not typed either.
func TestResolveFlagVerbatim(t *testing.T) {
	flags := map[string]string{
		"vardir": "rel", "masterport": "0", "server": "", "noop": "yes",
		"ssldir": "$codedir/ssl", "pluginfactdest": "${vardir}/f", "environment": "$nosuch",
	}
	want := []string{"vardir", "masterport", "server", "noop", "ssldir", "pluginfactdest", "environment", "libdir"}
	got, _, err := Resolve(mustParse(t, "[agent]\nvardir = /file\n"), "agent", "/c", flags, want, probeEnv(true))
	if err != nil {
		t.Fatal(err)
	}
	for name, v := range flags {
		if w := (Value{v, Origin{Source: "flag"}}); got[name] != w {
			t.Errorf("%s = %+v, want %+v", name, got[name], w)
		}
	}
	if w := (Value{"rel/lib", Origin{Source: "default"}}); got["libdir"] != w {
		t.Errorf("libdir = %+v, want %+v", got["libdir"], w)
	}
}

func TestResolveNonRootDefaults(t *testing.T) {
	env := Env{Root: false, Home: func() (string, error) { return "/h", nil }}
	confdir, err := DefaultConfdir(env)
	if err != nil {
		t.Fatal(err)
	}
	if confdir != "/h/.puppetlabs/etc/puppet" {
		t.Errorf("confdir = %q", confdir)
	}
	got, _, err := Resolve(nil, "agent", confdir, nil, []string{"vardir", "ssldir", "libdir"}, env)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"vardir": "/h/.puppetlabs/opt/puppet/cache",
		"ssldir": "/h/.puppetlabs/etc/puppet/ssl",
		"libdir": "/h/.puppetlabs/opt/puppet/cache/lib",
	} {
		if got[name].Value != want {
			t.Errorf("%s = %q, want %q", name, got[name].Value, want)
		}
	}
	root, err := DefaultConfdir(Env{Root: true})
	if err != nil || root != "/etc/puppetlabs/puppet" {
		t.Errorf("root confdir = %q, %v", root, err)
	}
}

func TestResolveHomeFallback(t *testing.T) {
	// Env.Home is the seam: here it stands in for the passwd entry.
	env := Env{Home: func() (string, error) { return "/var/lib/svc", nil }}
	got, _, err := Resolve(nil, "user", "/c", nil, []string{"vardir"}, env)
	if err != nil {
		t.Fatal(err)
	}
	if got["vardir"].Value != "/var/lib/svc/.puppetlabs/opt/puppet/cache" {
		t.Errorf("vardir = %q", got["vardir"].Value)
	}
	failing := Env{Home: func() (string, error) { return "", errors.New("no passwd entry") }}
	if _, _, err := Resolve(nil, "user", "/c", nil, []string{"vardir"}, failing); err == nil || !strings.Contains(err.Error(), "no passwd entry") {
		t.Errorf("home error: %v", err)
	}
	if _, _, err := Resolve(nil, "user", "/c", map[string]string{"vardir": "/v"}, []string{"vardir"}, failing); err != nil {
		t.Errorf("home must not be looked up when vardir is set: %v", err)
	}
}

func TestDefaultHome(t *testing.T) {
	t.Setenv("HOME", "/from/env")
	if h, err := DefaultHome(); err != nil || h != "/from/env" {
		t.Errorf("HOME set: %q, %v", h, err)
	}
	t.Setenv("HOME", "")
	u, err := user.Current()
	if err != nil {
		t.Skip("no passwd entry:", err)
	}
	if h, err := DefaultHome(); err != nil || h != u.HomeDir {
		t.Errorf("HOME empty: %q, %v; want %q", h, err, u.HomeDir)
	}
}

func TestResolveRelativeHomeRefuses(t *testing.T) {
	env := Env{Home: func() (string, error) { return "rel", nil }}
	const want = `home directory "rel" is not absolute`
	if _, err := DefaultConfdir(env); err == nil || err.Error() != want {
		t.Errorf("DefaultConfdir: %v", err)
	}
	if _, _, err := Resolve(nil, "agent", "/c", nil, []string{"libdir"}, env); err == nil || err.Error() != want {
		t.Errorf("Resolve: %v", err)
	}
}

const warnConf = "[agent]\nhttp_proxy_password = s3cret\nserver = a\n[server]\nfoo = 1\n[user]\nbar = 1\nserver = u\n"

func TestWarnings(t *testing.T) {
	_, warns, err := Resolve(mustParse(t, warnConf), "agent", "/c", nil, []string{"server"}, probeEnv(true))
	if err != nil {
		t.Fatal(err)
	}
	if len(warns) != 1 {
		t.Fatalf("warnings = %v", warns)
	}
	const want = "voxagent: puppet.conf: ignoring setting 'http_proxy_password' ([agent], line 2); voxagent does not implement it"
	if warns[0].String() != want {
		t.Errorf("got %q", warns[0].String())
	}

	// Honoured names outside want do not warn; confdir does (m15_main_confdir,
	// ruling 4), and a non-ASCII name is just unknown (m5).
	f := mustParse(t, "[main]\nconfdir = /x\nnoop = true\n[user]\nsérver = x\nserver = y\n")
	got, warns, err := Resolve(f, "user", "/c", nil, []string{"ssldir"}, probeEnv(true))
	if err != nil {
		t.Fatal(err)
	}
	if got["ssldir"].Value != "/c/ssl" {
		t.Errorf("confdir in file must be ignored: ssldir = %q", got["ssldir"].Value)
	}
	wantW := []Warning{{"confdir", "main", 2}, {"sérver", "user", 5}}
	if len(warns) != len(wantW) || warns[0] != wantW[0] || warns[1] != wantW[1] {
		t.Errorf("warnings = %+v, want %+v", warns, wantW)
	}
}

func TestWarningOmitsValue(t *testing.T) {
	for _, mode := range []string{"agent", "user"} {
		_, warns, err := Resolve(mustParse(t, warnConf), mode, "/c", nil, nil, probeEnv(true))
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range warns {
			if strings.Contains(w.String(), "s3cret") {
				t.Errorf("warning leaks value: %q", w.String())
			}
		}
	}
}

// A value over 4096 bytes (PATH_MAX) after interpolation refuses at the value's
// own line, without building the amplified string and without echoing it.
func TestResolveInterpolatedValueLimit(t *testing.T) {
	resolveLibdir := func(conf string) (map[string]Value, error) {
		got, _, err := Resolve(mustParse(t, conf), "agent", "/c", nil, []string{"libdir"}, probeEnv(true))
		return got, err
	}
	vardir := "/" + strings.Repeat("v", 99)

	// Amplification: 100 refs to a 100-byte value.
	_, err := resolveLibdir("[main]\nvardir = " + vardir + "\nlibdir = " + strings.Repeat("$vardir", 100) + "\n")
	wantReason(t, err, "libdir expands to more than 4096 bytes", 3)
	if strings.Contains(err.Error(), "vvvv") {
		t.Errorf("refusal echoes the value: %v", err)
	}

	// Exactly 4096 is accepted; 4097 is refused.
	at := "/" + strings.Repeat("a", 4095)
	got, err := resolveLibdir("[main]\nlibdir = " + at + "\n")
	if err != nil || got["libdir"].Value != at {
		t.Fatalf("4096 bytes: got %v, err %v", got["libdir"].Value == at, err)
	}
	got, err = resolveLibdir("[main]\nvardir = " + at + "\nlibdir = $vardir\n")
	if err != nil || got["libdir"].Value != at {
		t.Fatalf("4096 bytes via reference: err %v", err)
	}
	_, err = resolveLibdir("[main]\nvardir = " + at + "\nlibdir = $vardir/\n")
	wantReason(t, err, "libdir expands to more than 4096 bytes", 3)
	_, err = resolveLibdir("[main]\nlibdir = " + at + "x\n")
	wantReason(t, err, "libdir expands to more than 4096 bytes", 2)
}
