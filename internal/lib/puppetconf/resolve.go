package puppetconf

// This file resolves the settings voxagent honours (spec §3.2-§4): flag,
// then the run-mode section, then [main], then the default, each value
// interpolated (a port of ST:1507-1540, cited as "ST:<line>") and typed.

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Env is what Resolve needs from the process.
type Env struct {
	Root     bool                   // os.Getuid() == 0
	Home     func() (string, error) // $HOME, else passwd entry; see DefaultHome
	Certname func() (string, error) // node.Certname; called only when $certname is interpolated
}

// Origin says where a value came from. Source is "flag", "puppet.conf" or
// "default"; Section and Line are set only for "puppet.conf".
type Origin struct {
	Source  string
	Section string
	Line    int
}

// Value is a resolved setting.
type Value struct {
	Value  string
	Origin Origin
}

// Warning is a setting voxagent read but does not implement (D-109). It
// carries no value: a warning must never print one (spec §7).
type Warning struct {
	Name, Section string
	Line          int
}

func (w Warning) String() string {
	return fmt.Sprintf("voxagent: puppet.conf: ignoring setting '%s' ([%s], line %d); voxagent does not implement it",
		w.Name, w.Section, w.Line)
}

// defaults holds the honoured settings (spec §4) and their defaults, before
// interpolation. vardir's default depends on the uid (defaultVardir).
// certname's is "": the caller keeps its FQDN path, and $certname asks
// Env.Certname.
var defaults = map[string]string{
	"server":         "puppet",
	"masterport":     "8140",
	"certname":       "",
	"environment":    "production",
	"ssldir":         "$confdir/ssl",
	"vardir":         "",
	"libdir":         "$vardir/lib",
	"pluginfactdest": "$vardir/facts.d",
	"waitforcert":    "0", // voxagent's documented default, not Puppet's 2m
	"noop":           "false",
	"server_list":    "",
	"ca_server":      "$server",
	"ca_port":        "$serverport",
	"report_server":  "$server",
	"report_port":    "$serverport",
	"report":         "true",
}

// maxValueLen caps every interpolated value: PATH_MAX, since every honoured
// value is a path or a short name. It stops $ref amplification.
const maxValueLen = 4096

var interpRE = regexp.MustCompile(`\$(\w+)|\$\{(\w+)\}`) // ST:1511

// DefaultHome returns $HOME, or the passwd entry's home when $HOME is unset
// or empty, as Ruby's File.expand_path("~") does.
func DefaultHome() (string, error) {
	if h := os.Getenv("HOME"); h != "" {
		return h, nil
	}
	u, err := user.Current()
	if err != nil {
		return "", err
	}
	return u.HomeDir, nil
}

// DefaultConfdir is Puppet's confdir when none is given (spec §3.1, RM:57-62).
func DefaultConfdir(env Env) (string, error) {
	if env.Root {
		return "/etc/puppetlabs/puppet", nil
	}
	h, err := absHome(env)
	if err != nil {
		return "", err
	}
	return filepath.Join(h, ".puppetlabs/etc/puppet"), nil
}

func defaultVardir(env Env) (string, error) {
	if env.Root {
		return "/opt/puppetlabs/puppet/cache", nil
	}
	h, err := absHome(env)
	if err != nil {
		return "", err
	}
	return filepath.Join(h, ".puppetlabs/opt/puppet/cache"), nil
}

func absHome(env Env) (string, error) {
	h, err := env.Home()
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(h) {
		return "", fmt.Errorf("home directory %q is not absolute", h)
	}
	return h, nil
}

// Resolve returns a value for every name in want. flags holds settings given on the
// command line by Puppet setting name (masterport for --serverport). A missing
// value for certname is returned as "" so the caller keeps its FQDN path.
//
// f may be nil (missing file); runMode is "agent" or "user". confdir is the
// one in force: a confdir set inside the file is ignored, as by Puppet
// (M15). A flag's value is returned verbatim (Origin "flag"): it is not
// interpolated or typed, since the caller validates its flags as it always
// has; it is only an input to the settings that interpolate it. A default
// is interpolated but not typed, for the same reason: a default derived
// from a flag (libdir from --vardir) is judged by the caller. Only a value
// from the file is typed (spec §4). An error about a value from the file is
// an *Error naming its line; one about a default (an unusable home, D-108,
// a cycle) is a plain error. Warnings cover every
// setting in [main] and the run-mode section that is not honoured, in file
// order, whatever want holds.
func Resolve(f *File, runMode string, confdir string, flags map[string]string, want []string, env Env) (map[string]Value, []Warning, error) {
	r := &resolver{f: f, runMode: runMode, confdir: confdir, flags: flags, env: env, done: map[string]Value{}}
	out := make(map[string]Value, len(want))
	for _, name := range want {
		if _, ok := defaults[name]; !ok {
			return nil, nil, fmt.Errorf("puppetconf: %q is not a setting voxagent honours", name)
		}
		v, err := r.resolve(name)
		if err != nil {
			var pe *Error
			if errors.As(err, &pe) && pe.Path == "" {
				return nil, nil, errors.New(pe.Reason)
			}
			return nil, nil, err
		}
		out[name] = v
	}
	return out, r.warnings(), nil
}

type resolver struct {
	f       *File
	runMode string
	confdir string
	flags   map[string]string
	env     Env
	done    map[string]Value
	stack   []string // settings being resolved, for cycle detection
}

// lookup finds a setting's raw value: flag, then the run-mode section, then
// [main]; within a section the first occurrence wins, across repeated
// headers too (M1, M17). For the port, serverport in either section beats
// masterport (M2). ok is false when the default applies.
func (r *resolver) lookup(name string) (raw Setting, origin Origin, ok bool) {
	if v, set := r.flags[name]; set {
		return Setting{Name: name, Value: v}, Origin{Source: "flag"}, true
	}
	if r.f == nil {
		return Setting{}, Origin{}, false
	}
	names := []string{name}
	if name == "masterport" {
		names = []string{"serverport", "masterport"} // DF:1401-1404 alias
	}
	for _, n := range names {
		for _, sec := range []string{r.runMode, "main"} {
			for _, s := range r.f.Sections[sec] {
				if s.Name == n {
					return s, Origin{Source: "puppet.conf", Section: sec, Line: s.Line}, true
				}
			}
		}
	}
	return Setting{}, Origin{}, false
}

// resolve returns the value of an honoured setting: a flag's verbatim, a
// file value interpolated and typed, a default interpolated.
func (r *resolver) resolve(name string) (Value, error) {
	if v, ok := r.done[name]; ok {
		return v, nil
	}
	r.stack = append(r.stack, name)
	defer func() { r.stack = r.stack[:len(r.stack)-1] }()

	raw, origin, ok := r.lookup(name)
	var v string
	var err error
	switch {
	case ok && origin.Source == "flag":
		v = raw.Value
	case ok:
		v, err = r.typed(name, raw)
	case name == "vardir":
		origin = Origin{Source: "default"}
		v, err = defaultVardir(r.env)
	default:
		origin = Origin{Source: "default"}
		v, err = r.interpolate(name, defaults[name])
	}
	if err != nil {
		// An unlocated error from a default (a cycle, an unusable home) is
		// blamed on the nearest enclosing value from the file, if any.
		var pe *Error
		if errors.As(err, &pe) && pe.Path == "" && origin.Source == "puppet.conf" {
			pe.Path, pe.Line = r.f.Path, origin.Line
		}
		return Value{}, err
	}
	val := Value{Value: v, Origin: origin}
	r.done[name] = val
	return val, nil
}

// unlocated is an *Error whose Path and Line resolve fills in.
func unlocated(format string, args ...any) error {
	return &Error{Reason: fmt.Sprintf(format, args...)}
}

// typed interpolates raw and applies spec §4's type for name. raw.Name is
// the name as written (serverport or masterport), used in messages.
func (r *resolver) typed(name string, raw Setting) (string, error) {
	if name == "noop" || name == "report" {
		switch {
		case raw.Bool, trueRE.MatchString(raw.Value), falseRE.MatchString(raw.Value):
			return strings.ToLower(raw.Value), nil
		}
		return "", unlocated("%s must be true or false", name) // M8
	}
	if raw.Bool {
		return "", unlocated("%s must be a string, not a boolean", raw.Name) // M9
	}
	v, err := r.interpolate(name, raw.Value)
	if err != nil {
		return "", err
	}
	switch name {
	case "server", "ca_server", "report_server":
		if v == "" {
			return "", unlocated("%s must not be empty", name)
		}
	case "masterport", "ca_port", "report_port":
		n, err := parsePort(raw.Name, v)
		if err != nil {
			return "", unlocated("%s", err)
		}
		v = strconv.Itoa(n)
	case "server_list":
		if _, err := ParseServerList(v); err != nil {
			return "", unlocated("server_list %s", err)
		}
	case "ssldir", "vardir", "libdir", "pluginfactdest":
		if !filepath.IsAbs(v) {
			return "", unlocated("%s must be an absolute path", name) // M7
		}
	}
	return v, nil
}

// parsePort parses a TCP port as Ruby's Integer() does (M14), so 0x1f90 is
// 8080 and 08140 is refused, and requires 1-65535. name labels the message.
func parsePort(name, v string) (int, error) {
	n, err := strconv.ParseInt(v, 0, 64)
	if err != nil {
		return 0, fmt.Errorf("%s %q is not an integer", name, v)
	}
	if n < 1 || n > 65535 {
		return 0, fmt.Errorf("%s %d is not between 1 and 65535", name, n)
	}
	return int(n), nil
}

// interpolate replaces $name and ${name} (ST:1511-1530). confdir and
// run_mode come from the caller; $environment stays literal in the
// honoured settings, as Puppet leaves it (M4); $serverport is the port
// (masterport's alias); any other name outside the honoured settings
// refuses (D-108).
func (r *resolver) interpolate(name, s string) (string, error) {
	var out strings.Builder
	last := 0
	// add appends piece unless the result would pass maxValueLen, so an
	// amplified value is never built.
	add := func(piece string) error {
		if out.Len()+len(piece) > maxValueLen {
			return unlocated("%s expands to more than %d bytes", name, maxValueLen)
		}
		out.WriteString(piece)
		return nil
	}
	for _, loc := range interpRE.FindAllStringSubmatchIndex(s, -1) {
		if err := add(s[last:loc[0]]); err != nil {
			return "", err
		}
		last = loc[1]
		m := s[loc[0]:loc[1]]
		ref := ""
		if loc[2] >= 0 { // $name or ${name}: exactly one group matched
			ref = s[loc[2]:loc[3]]
		} else {
			ref = s[loc[4]:loc[5]]
		}
		var sub string
		switch ref {
		case "confdir":
			sub = r.confdir
		case "run_mode":
			sub = r.runMode
		case "environment":
			sub = m
		default:
			if ref == "serverport" {
				ref = "masterport" // DF:1401-1404 alias
			}
			if _, ok := defaults[ref]; !ok {
				return "", unlocated("cannot interpolate $%s: voxagent does not implement setting '%s'", ref, ref)
			}
			if i := slices.Index(r.stack, ref); i >= 0 {
				chain := strings.Join(append(slices.Clone(r.stack[i:]), ref), " -> ")
				return "", unlocated("cannot interpolate $%s: it refers back to itself (%s)", ref, chain)
			}
			v, err := r.resolve(ref)
			if err != nil {
				return "", err
			}
			sub = v.Value
			if ref == "certname" && v.Origin.Source == "default" {
				if sub, err = r.env.Certname(); err != nil {
					return "", err
				}
			}
		}
		if err := add(sub); err != nil {
			return "", err
		}
	}
	if err := add(s[last:]); err != nil {
		return "", err
	}
	return out.String(), nil
}

// warnings lists every setting in [main] and the run-mode section that
// voxagent does not honour, in file order (D-109). [server], [master] and
// the other run mode's section are not read, so are not warned about.
func (r *resolver) warnings() []Warning {
	if r.f == nil {
		return nil
	}
	var ws []Warning
	for _, sec := range []string{"main", r.runMode} {
		for _, s := range r.f.Sections[sec] {
			if _, ok := defaults[s.Name]; ok || s.Name == "serverport" {
				continue
			}
			ws = append(ws, Warning{Name: s.Name, Section: sec, Line: s.Line})
		}
	}
	slices.SortFunc(ws, func(a, b Warning) int { return a.Line - b.Line })
	return ws
}
