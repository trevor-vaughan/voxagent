package main

import (
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/voxagent/voxagent/internal/lib/puppetconf"
	"github.com/voxagent/voxagent/internal/node"
)

// getuid is the real uid that picks root's or the user's defaults (spec
// §3.1); tests replace it.
var getuid = os.Getuid

// agentSettings and applySettings map each honoured Puppet setting a command
// takes from puppet.conf to its flag (spec §4).
var (
	agentSettings = map[string]string{
		"server": "server", "masterport": "serverport", "certname": "certname",
		"environment": "environment", "ssldir": "ssldir", "vardir": "vardir",
		"libdir": "libdir", "pluginfactdest": "pluginfactdest",
		"waitforcert": "waitforcert", "noop": "noop",
		// No flag (spec §0): resolved and returned, never set on the FlagSet.
		"server_list": "", "ca_server": "", "ca_port": "", "report_server": "", "report_port": "", "report": "",
	}
	applySettings = map[string]string{"vardir": "vardir", "libdir": "libdir", "noop": "noop"}
)

const (
	confdirHelp = "Puppet's confdir: holds puppet.conf, and $confdir in it (default /etc/puppetlabs/puppet as root, else ~/.puppetlabs/etc/puppet)"
	configHelp  = "puppet.conf to read (default <confdir>/puppet.conf); a missing file means defaults"
)

// applyPuppetConf reads puppet.conf for runMode and sets every flag in names that
// the command line did not set, via fs.Set. names maps Puppet setting -> flag
// name ("masterport" -> "serverport"); a setting mapped to "" has no flag, so
// it is resolved and debug-logged but never set. It returns every resolved
// value, prints warnings to stderr, and returns an error that refuses the run.
//
// The file is config, else confdir/puppet.conf, else the default confdir's.
// $confdir is confdir, else the default: Puppet keeps it independent of
// --config. Defaults are set too, since the flags' compiled-in ones are
// root's and ignore confdir. The flags given feed the values derived from
// them (--vardir moves libdir). debug receives one line naming the file and
// one per honoured setting with its origin.
func applyPuppetConf(fs *flag.FlagSet, runMode, confdir, config string, names map[string]string, debug func(string)) (map[string]puppetconf.Value, error) {
	env := puppetconf.Env{Root: getuid() == 0, Home: puppetconf.DefaultHome, Certname: node.Certname}
	if confdir == "" {
		d, err := puppetconf.DefaultConfdir(env)
		if err != nil {
			return nil, err
		}
		confdir = d
	}
	path := config
	if path == "" {
		path = filepath.Join(confdir, "puppet.conf")
	}
	f, err := puppetconf.Load(path)
	if err != nil {
		return nil, err
	}
	if f == nil {
		debug("puppet.conf: " + path + " (absent)")
	} else {
		debug("puppet.conf: " + path)
	}

	visited := map[string]bool{}
	fs.Visit(func(fl *flag.Flag) { visited[fl.Name] = true })
	settings := slices.Sorted(maps.Keys(names))
	flags := map[string]string{}
	for _, name := range settings {
		if names[name] != "" && visited[names[name]] {
			flags[name] = fs.Lookup(names[name]).Value.String()
		}
	}
	values, warnings, err := puppetconf.Resolve(f, runMode, confdir, flags, settings, env)
	if err != nil {
		return nil, err
	}
	for _, w := range warnings {
		fmt.Fprintln(os.Stderr, w)
	}
	for _, name := range settings {
		v := values[name]
		origin := v.Origin.Source
		if origin == "puppet.conf" {
			origin = fmt.Sprintf("puppet.conf [%s] line %d", v.Origin.Section, v.Origin.Line)
		}
		shown := name
		if name == "masterport" {
			shown = "serverport" // voxagent's flag is --serverport
		}
		debug(fmt.Sprintf("puppet.conf: %s = %s (%s)", shown, v.Value, origin))
		if names[name] == "" || visited[names[name]] || (name == "certname" && v.Value == "") {
			continue
		}
		if err := fs.Set(names[name], v.Value); err != nil {
			if v.Origin.Source == "puppet.conf" {
				return nil, &puppetconf.Error{Path: f.Path, Line: v.Origin.Line, Reason: err.Error()}
			}
			return nil, err
		}
	}
	return values, nil
}
