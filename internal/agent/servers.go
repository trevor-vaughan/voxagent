package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"time"

	"github.com/voxagent/voxagent/internal/puppetapi"
)

// errNoServer is what SelectServer returns when every probe failed, as
// opposed to a failure before or around the probes.
var errNoServer = errors.New("no server_list entry is available")

// Endpoint is a server's host and port. The zero value means "the selected
// server" wherever an Endpoint is optional; in a server_list, Port 0 means
// the resolved serverport.
type Endpoint struct {
	Host string
	Port int
}

// SelectServer returns the first entry of list that answers the status probe
// (puppetapi.Probe), as Puppet's server_list resolution does
// (http/resolver/server_list.rb): an entry without a port gets defaultPort.
// The probe verifies the server against sslDir/certs/ca.pem when there is one
// and does not on a first run; a ca.pem that fails readTrusted's checks is an
// error, with no probe sent. Each failed entry is logged to log, the last one
// without the "trying the next server" suffix. Every probe is bounded by
// timeout. A done ctx ends the search with ctx's error. When every probe
// failed the error is errNoServer.
func SelectServer(ctx context.Context, list []Endpoint, defaultPort int, sslDir string, timeout time.Duration, log io.Writer) (Endpoint, error) {
	if len(list) == 0 {
		return Endpoint{}, errors.New("server_list is empty")
	}
	caPEM, _, err := readTrusted(filepath.Join(sslDir, "certs", "ca.pem"), false)
	if errors.Is(err, fs.ErrNotExist) {
		caPEM = nil
	} else if err != nil {
		return Endpoint{}, err
	}
	for i, e := range list {
		if e.Port == 0 {
			e.Port = defaultPort
		}
		err := puppetapi.Probe(ctx, e.Host, e.Port, caPEM, puppetapi.Timeout(timeout))
		if err == nil {
			return e, nil
		}
		if ctx.Err() != nil {
			return Endpoint{}, ctx.Err()
		}
		suffix := ""
		if i < len(list)-1 {
			suffix = "; trying the next server"
		}
		_, _ = fmt.Fprintf(log, "server_list: %s:%d is unavailable: %v%s\n", e.Host, e.Port, err, suffix)
	}
	return Endpoint{}, errNoServer
}
