# `puppet.conf`

For operators. Back to the [usage index](README.md).

`voxagent agent` and `voxagent apply` read the settings in the table below from
`puppet.conf`, as openvox 8.34.0 does. A flag given on the command line always
wins. Every other setting in the file is warned about and ignored.

## Where the file is

1. `--config <file>`, if given.
2. Otherwise `--confdir <dir>`/`puppet.conf`.
3. Otherwise the default confdir's `puppet.conf`.

The default confdir is `/etc/puppetlabs/puppet` when the real uid is 0, and
`$HOME/.puppetlabs/etc/puppet` otherwise. `$HOME` falls back to the passwd
entry when unset. A relative or unusable home refuses the run, but only when
the home is needed: a non-root run with no `--confdir`, or whose `vardir` is
set by neither flag nor file. A `confdir` inside the file is ignored, so only
the flag avoids the home for it. Root runs are unaffected. `--config` alone
leaves `$confdir` at the default confdir, as in Puppet.

A missing file means defaults. Any other failure to open or read it refuses the
run, as does a file over 1 MiB or one that is not a regular file (a directory,
a device). A symlinked file is followed.

**Non-root runs.** Puppet's defaults move for a user other than root: `vardir`
becomes `~/.puppetlabs/opt/puppet/cache`, `libdir` and `pluginfactdest` follow
it, and `ssldir` follows the confdir (`$confdir/ssl`). voxagent does the same,
so a non-root run no longer defaults to root's directories. `--help` still
prints the root paths as the flags' defaults.

## Precedence

For each setting: the flag, then the run-mode section (`[agent]` for `agent`,
`[user]` for `apply`), then `[main]`, then the default. Within a section the
first occurrence of a setting wins, also across repeated headers. When both
`serverport` and `masterport` are set, `serverport` wins. `[server]` and
`[master]` are parsed, so errors in them still refuse the run, but are
otherwise ignored.

A flag's value is taken as given: it is not interpolated and not checked by the
rules below. The flag's own validation still applies to it. A flag moves the
settings derived from it: `--vardir` moves `libdir` and `pluginfactdest`.

## Settings honoured

| Setting | Flag | Used by | Default (root) | Checked as |
|---|---|---|---|---|
| `server` | `--server` | `agent` | `puppet` | non-empty string |
| `serverport`, `masterport` | `--serverport` | `agent` | `8140` | integer 1-65535, Ruby `Integer()` syntax (`0x1f90` is accepted) |
| `certname` | `--certname` | `agent` | the FQDN, lower case | string; then the flag's checks |
| `environment` | `--environment` | `agent` | `production` | string |
| `ssldir` | `--ssldir` | `agent` | `$confdir/ssl` | absolute path |
| `vardir` | `--vardir` | both | `/opt/puppetlabs/puppet/cache` | absolute path |
| `libdir` | `--libdir` | both | `$vardir/lib` | absolute path |
| `pluginfactdest` | `--pluginfactdest` | `agent` | `$vardir/facts.d` | absolute path |
| `waitforcert` | `--waitforcert` | `agent` | `0` | Puppet duration, as the flag |
| `noop` | `--noop` | both | `false` | `true` or `false` only |
| `server_list` | none; see [Servers](#servers) | `agent` | empty (unset) | comma-separated `host` or `host:port` entries |
| `ca_server` | none | `agent` | `$server` | non-empty string |
| `ca_port` | none | `agent` | `$serverport` | integer 1-65535, as `serverport` |
| `report_server` | none | `agent` | `$server` | non-empty string |
| `report_port` | none | `agent` | `$serverport` | integer 1-65535, as `serverport` |
| `report` | none | `agent` | `true` | `true` or `false` only |

`waitforcert` keeps voxagent's default of `0`, not Puppet's `2m`. A value that
is a boolean where a string is expected (`server = true`) refuses. Only values
from the file get these checks.

Flag-only, never read from the file: `--ruby`, `--facter`, `--http-timeout`,
`--ca-fingerprint`, `--report-dir`, `--no-ruby`, `--extension-timeout`,
`--extension-evaluate-timeout`, `--detailed-exitcodes`, `--verbose`, `--debug`.
The extension host's Ruby cannot be set from `puppet.conf`.

## Servers

Six settings choose which servers the agent talks to. They are read from
`puppet.conf` only; there are no flags for them.

- **`server_list`**: servers to try, in order, e.g.
  `server_list = a.example.com, b.example.com:8141`. An entry without a port
  uses `serverport`. Before any other request, voxagent asks each entry in
  turn whether it is up (`GET /status/v1/simple/server`, then
  `/status/v1/simple/master` if that returns 404). The first entry that answers
  serves the whole run: node, catalog, plugin and file requests all go to it.
  Each entry that fails is named on stderr, and the run moves on:

  ```
  voxagent: server_list: a.example.com:8140 is unavailable: <error>; trying the next server
  ```

  If every entry fails, the last failure is printed without the suffix, then
  the run refuses before any CA, catalog or report request, applies nothing,
  and exits 2 (1 with `--detailed-exitcodes`):

  ```
  voxagent: could not select a functional puppet server from server_list: 'a.example.com, b.example.com:8141'
  ```

  With `--debug` the choice is logged as ``Selected puppet server from the
  `server_list` setting: <host>:<port>``, and the report's `server_used` is
  `<host>:<port>`. Without `server_list`, `server_used` is absent. `server` does not choose the server while a
  list is in use (it still interpolates into `$server` defaults such as
  `ca_server`); `serverport` only supplies the port for entries without one.

  The probe sends no client certificate and is bounded by `--http-timeout`.
  When the ssldir already holds a CA bundle, the probe verifies the server
  against it. On a first run there is no bundle yet, so the probe does not
  verify; it only picks a host, and every request after it is verified as in a
  single-server run (pin the CA with `--ca-fingerprint`). So on a first run
  an earlier entry that answers with another CA's certificate is selected, and
  the run then fails at the certificate bootstrap instead of moving to the next
  entry; once `ca.pem` exists, such an entry is skipped.

  A `--server` or `--serverport` flag turns `server_list` off for the run
  (D-110), with one line on stderr; Puppet itself ignores the flag instead:

  ```
  voxagent: puppet.conf: ignoring server_list ([agent], line 2); --server or --serverport was given
  ```

  A malformed `server_list` still refuses the run even with `--server` or
  `--serverport`: the file is validated before the flag turns the list off.

- **`ca_server`, `ca_port`**: where the CA requests go (CA bundle, CRL,
  certificate signing request, certificate). Set `ca_server` in `puppet.conf`
  to send them to `ca_server:ca_port`, even when it names the same host as
  `server`. Without `ca_server`: with a `server_list` they go to the selected
  server and `ca_port` is ignored; without one, to `server:ca_port`.
- **`report_server`, `report_port`**: the same rule for the report upload.
  A failed upload is logged and does not change the run's outcome, as before.
- **`report`**: `report = false` sends no report. `--report-dir` is still
  written.

A `server_list` entry that Puppet tolerates but voxagent refuses is D-111:
an empty entry (`a,,b`, `,a`, `a,`), an empty port (`a:`), port 0, and, where
Puppet fails only once it runs, two colons (`a:b:c`) or a non-numeric port
(`a:x`). They refuse the run at `puppet.conf` resolution, before any request.
A `puppet://<host>/` file source must still name the selected server.

## Interpolation

`$name` is replaced by the setting's resolved value. `$confdir` and
`$run_mode` (`agent` or `user`) are always available. `$environment` stays
literal in the honoured settings, as in Puppet. `${name}` in the file is
refused: Puppet reads `{...}` as owner/group/mode metadata and fails on it too.
A `confdir` set inside the file is ignored, with a warning; use `--confdir`.

## Settings not implemented

Any other setting in `[main]` or the run-mode section gets one line on stderr
per occurrence, and the run goes on:

```
voxagent: puppet.conf: ignoring setting 'http_proxy_host' ([agent], line 4); voxagent does not implement it
```

The line names the setting, never its value. Settings in `[server]`,
`[master]` and the other run mode's section are not warned about. The ones
most likely to matter are `use_srv_records` and the proxy settings
(`http_proxy_host`, `http_proxy_port`, `http_proxy_user`,
`http_proxy_password`, `no_proxy`): voxagent ignores them, so a node that
relies on them contacts a different server than Puppet would.

## Refusals

Each prints `voxagent: puppet.conf: <path>:<line>: <reason>`, applies nothing,
and exits 2 (1 with `--detailed-exitcodes`), like other pre-flight refusals.
A failure of the file as a whole (unreadable, over 1 MiB, not a regular file,
owner or mode, invalid UTF-8) has no line: `<path>: <reason>`. A failure that
comes from a default, such as an unusable `$HOME` or a cycle through defaults,
names no path.

- A line that is not a header, a setting, a comment or blank. `#` starts a
  comment only at the start of a line.
- A section other than `main`, `server`, `master`, `agent` and `user`.
- Malformed `{...}` metadata, or a file that is not valid UTF-8.
- A file not owned by root or the running user, or writable by group or others.
- A honoured setting's value failing the table above.
- Interpolating a setting voxagent does not implement, or a cycle
  (`vardir = $libdir`, `libdir = $vardir/lib`).
- A value that interpolates to more than 4096 bytes (a path's `PATH_MAX`).

A flag does not excuse a broken file.

## Divergences from Puppet

Registered in [`docs/maintainers/apply-spine.md`](../maintainers/apply-spine.md).

| ID | Puppet | voxagent |
|---|---|---|
| D-106 | Logs a parse error and continues with defaults | Refuses the run |
| D-107 | Does not check the file's owner or mode | Refuses a file not owned by root or the running user, or group/world-writable |
| D-108 | Interpolates any of its settings | Refuses `$x` for a setting outside the table, `confdir` and `run_mode` |
| D-109 | Ignores settings it does not use silently | Warns, as above |
| D-110 | Ignores `--server` and `--serverport` when `server_list` is set | The flag turns `server_list` off for the run, with one line on stderr |
| D-111 | Tolerates an empty `server_list` entry, an empty port, port 0, two colons or a non-numeric port, and fails at connect or not at all | Refuses the run at `puppet.conf` resolution |

## Debugging

`--debug` prints the file read (or that it is absent) and, for each honoured
setting, its value and where it came from: the flag, the file's section and
line, or the default.
