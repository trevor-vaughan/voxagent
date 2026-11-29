#!/bin/bash
# Records what openvox 8.34.0 `puppet config print` does with puppet.conf
# variants. Runs inside localhost/fleet-node-el as root; stdout is cases.json.
#   podman run --rm --hostname node.example.test \
#     -v $PWD/measure.sh:/m.sh:ro,Z localhost/fleet-node-el:latest bash /m.sh > cases.json
# --hostname is required: the default certname is the FQDN, so a fixed hostname
# keeps cases.json byte-identical across runs. Each case uses the fixed
# directory /tmp/pc/<case-name>, recreated per case, so no temp names leak.
# It also runs `puppet agent -t` D-111 cases; their results go to stderr as
# `agent-case ...` lines (they are not in cases.json).
# Output schema: see the plan, Task 1. Progress and diagnostics go to stderr.
set -u
PUPPET=/opt/puppetlabs/bin/puppet
RUBY=/opt/puppetlabs/puppet/bin/ruby
ver=$($PUPPET --version) || { echo "measure.sh: cannot run $PUPPET" >&2; exit 1; }
[ "$ver" = 8.34.0 ] || { echo "measure.sh: expected openvox 8.34.0, got $ver" >&2; exit 1; }
WORK=$(mktemp -d)
CASES=/tmp/pc
rm -rf "$CASES"; mkdir "$CASES"; chmod 755 "$CASES"
RECORDS=$WORK/records.jsonl
: > "$RECORDS"
chmod 755 "$WORK"
id probe >/dev/null 2>&1 || useradd -m probe
PROBE_HOME=/home/probe

# Ruby helper: appends one case record to $RECORDS.
cat > "$WORK/rec.rb" <<'RUBY'
require 'json'; require 'base64'
name, run_mode, uid, conf_file, flags_json, query_json, outf, errf, status, records = ARGV
strip = ->(s) { s.gsub(/\e\[[0-9;]*m/, '') }
out = File.read(outf); err = strip.(File.read(errf))
query = JSON.parse(query_json)
conf = conf_file == '-' ? '' : File.binread(conf_file)
# puppet_error: the first Error: line plus its continuation lines (Puppet
# prints "(file: ..., line: N)" on the next line), joined by single spaces.
lines = err.lines.map(&:chomp)
i = lines.index { |l| l.start_with?('Error:') }
first_err = nil
if i
  parts = [lines[i].strip]
  lines[(i + 1)..].each do |l|
    break if l.strip.empty? || l.start_with?('Error:', 'Warning:', 'Notice:', 'Info:')
    parts << l.strip
  end
  first_err = parts.join(' ')
end
values = nil
unless out.strip.empty?
  if query.length == 1 && !out.lines.first.start_with?("#{query[0]} = ")
    values = { query[0] => out.lines.first.chomp }
  else
    values = {}
    out.each_line { |l| values[$1] = $2 if l.chomp =~ /\A(\S+) = (.*)\z/ }
  end
end
# `config print` may print Puppet's error text as the value (exit 0).
printed_error = values && values.values.find { |v| v =~ /\A(Error:|Cannot convert|Invalid value)/ }
if printed_error
  first_err ||= printed_error
  values = nil
end
rec = { name: name, conf_b64: Base64.strict_encode64(conf), conf_present: conf_file != '-',
        run_mode: run_mode, uid: uid, flags: JSON.parse(flags_json), query: query,
        values: values, puppet_error: first_err, puppet_continues: !values.nil?,
        exit_status: status.to_i, stderr: err }
File.open(records, 'a') { |f| f.puts JSON.generate(rec) }
RUBY

# mkcase NAME RUN_MODE UID CONF [flag=value ...] -- SETTING ...
# CONF is the literal file content, or the single word @missing for no file.
# A flag value of @CONF is replaced by the path of the written conf file.
# The flag "confdir=@none" means: do not pass --confdir (default location).
mkcase() {
  local name=$1 run_mode=$2 uid=$3 conf=$4; shift 4
  local -a flags=() query=()
  while [ $# -gt 0 ] && [ "$1" != "--" ]; do flags+=("$1"); shift; done
  shift
  query=("$@")
  local d=$CASES/$name
  rm -rf "$d"; mkdir "$d"
  chmod 755 "$d"
  local confdir=$d/etc conffile
  mkdir "$confdir"; chmod 755 "$confdir"
  conffile=$confdir/puppet.conf
  local cfile=-
  if [ "$conf" != "@missing" ]; then
    printf '%s' "$conf" > "$conffile"; chmod 644 "$conffile"; cfile=$conffile
  fi
  local -a args=(config print "${query[@]}" --section "$run_mode")
  local use_confdir=1 fjson='{}' kv k v
  for kv in "${flags[@]}"; do
    k=${kv%%=*}; v=${kv#*=}
    if [ "$k" = confdir ] && [ "$v" = @none ]; then use_confdir=0; continue; fi
    [ "$v" = @CONF ] && v=$conffile
    args+=("--$k" "$v")
    fjson=$(printf '%s' "$fjson" | $RUBY -rjson -e 'h=JSON.parse(STDIN.read); h[ARGV[0]]=ARGV[1]; print JSON.generate(h)' "$k" "$v")
  done
  # --config cases name the file explicitly; --confdir would be redundant.
  local has_config=0
  for kv in "${flags[@]}"; do [ "${kv%%=*}" = config ] && has_config=1; done
  if [ $use_confdir = 1 ] && [ $has_config = 0 ]; then args+=(--confdir "$confdir"); fi
  local outf=$d/out errf=$d/err status
  if [ "$uid" = probe ]; then
    chown -R probe "$d"
    local cmd; cmd=$(printf '%q ' "$PUPPET" "${args[@]}")
    su probe -s /bin/sh -c "HOME=$PROBE_HOME $cmd" >"$outf" 2>"$errf"; status=$?
  else
    HOME=/root "$PUPPET" "${args[@]}" >"$outf" 2>"$errf"; status=$?
  fi
  local qjson; qjson=$(printf '%s\n' "${query[@]}" | $RUBY -rjson -e 'print JSON.generate(STDIN.read.split("\n"))')
  $RUBY "$WORK/rec.rb" "$name" "$run_mode" "$uid" "$cfile" "$fjson" "$qjson" "$outf" "$errf" "$status" "$RECORDS"
  echo "measured $name (exit $status)" >&2
}

ROOT_Q=(confdir vardir ssldir libdir pluginfactdest server serverport environment noop waitforcert certname)

# --- P1: defaults and sections -------------------------------------------
mkcase p1_root_defaults agent root @missing confdir=@none -- "${ROOT_Q[@]}"
mkcase p1_nonroot_defaults_no_confdir agent probe @missing confdir=@none -- confdir vardir ssldir libdir pluginfactdest
mkcase p1_nonroot_defaults_with_confdir agent probe '' -- confdir vardir ssldir libdir pluginfactdest
SECTIONS=$'[main]\nvardir=/srv/v\nserver=mainsrv\n[agent]\nserver=agentsrv\n[user]\nserver=usersrv\n[server]\nserver=serversrv\n'
mkcase p1_sections_agent agent root "$SECTIONS" -- server vardir libdir pluginfactdest
mkcase p1_sections_user user root "$SECTIONS" -- server vardir libdir pluginfactdest
mkcase p1_main_only agent root $'[main]\nserver=mainsrv\n' -- server
mkcase p1_interp_order_reversed agent root $'[main]\nssldir = $vardir/myssl\nvardir=/srv/w\n' -- ssldir vardir
mkcase p1_interp_order_forward agent root $'[main]\nvardir=/srv/w\nssldir = $vardir/myssl\n' -- ssldir vardir

# --- P2: edge cases -------------------------------------------------------
mkcase p2_garbage_line agent root $'garbage line\n' -- server
mkcase p2_illegal_section agent root $'[production]\nserver=x\n' -- server
mkcase p2_metadata_owner agent root $'[main]\nvardir = /srv/m {owner = service}\n' -- vardir
mkcase p2_inline_quoted_comment agent root $'[agent]\nserver = "q srv" # trailing\n' -- server
mkcase p2_inline_hash_comment agent root $'[agent]\nserver = plain # trailing\n' -- server
mkcase p2_serverport_spaces agent root $'[agent]\nserverport=  9000\n' -- serverport
mkcase p2_missing_file agent root @missing -- server serverport
mkcase p2_config_flag agent root $'[agent]\nserver=viaconfig\n' config=@CONF -- server
mkcase p2_serverport_abc agent root $'[agent]\nserverport=abc\n' -- serverport
mkcase p2_noop_true agent root $'[agent]\nnoop=true\n' -- noop
mkcase p2_flag_over_conf agent root $'[agent]\nserver=conf\n' server=cli -- server
mkcase p2_unknown_setting agent root $'[agent]\nbogus_setting=1\nserver=x\n' -- server
mkcase p2_parse_error_with_flag agent root $'garbage line\n' server=cli -- server

# --- M1-M12 ---------------------------------------------------------------
mkcase m1_repeated_setting agent root $'[agent]\nserver=first\nserver=second\n' -- server
mkcase m2_masterport_then_serverport agent root $'[agent]\nmasterport=1111\nserverport=2222\n' -- serverport masterport
mkcase m2_serverport_then_masterport agent root $'[agent]\nserverport=2222\nmasterport=1111\n' -- serverport masterport
mkcase m2_masterport_only agent root $'[agent]\nmasterport=1111\n' -- serverport masterport
mkcase m2_serverport_only agent root $'[agent]\nserverport=2222\n' -- serverport masterport
mkcase m3_cycle agent root $'[main]\nvardir=$libdir\nlibdir=$vardir/lib\n' -- vardir libdir
mkcase m4_environment_in_vardir agent root $'[main]\nvardir=/srv/$environment\n' -- vardir libdir
mkcase m5_non_ascii_setting_name agent root $'[agent]\ns\xc3\xa9rver = x\nserver = y\n' -- server
mkcase m6_certname_upper agent root $'[agent]\ncertname=Vox.Example\n' -- certname
mkcase m6_certname_slash agent root $'[agent]\ncertname=a/b\n' -- certname
mkcase m7_relative_vardir agent root $'[main]\nvardir=rel/v\n' -- vardir libdir
mkcase m8_noop_yes agent root $'[agent]\nnoop=yes\n' -- noop
mkcase m9_server_true agent root $'[agent]\nserver=true\n' -- server
mkcase m10_crlf agent root $'[agent]\r\nserver=crlf\r\nserverport=9001\r\n' -- server serverport
mkcase m11_header_trailing_text agent root $'[agent] x\nserver=y\n' -- server
mkcase m12_braced_interpolation agent root $'[main]\nvardir=/srv/v\nssldir=${vardir}/s\n' -- ssldir
mkcase m12_unbraced_interpolation agent root $'[main]\nvardir=/srv/v\nssldir=$vardir/s\n' -- ssldir

# --- M13-M17 --------------------------------------------------------------
mkcase m13_vardir_flag agent root '' vardir=/x -- libdir pluginfactdest
mkcase m14_serverport_hex agent root $'[agent]\nserverport = 0x1f90\n' -- serverport
mkcase m14_serverport_leading_zero agent root $'[agent]\nserverport = 08140\n' -- serverport
mkcase m15_main_confdir agent root $'[main]\nconfdir = /x\n' -- confdir ssldir
mkcase m16_agent_certname_case agent root $'[agent]\ncertname = Vox.Example\n' -- certname
mkcase m16_user_only_certname agent root $'[user]\ncertname = userhost\n' -- certname
mkcase m17_duplicate_agent_headers agent root $'[agent]\nserver=one\n[agent]\nserver=two\n' -- server

# --- D-111: server_list, ca and report settings (config print) -------------
# The last two are deliberate divergences: Puppet accepts them, voxagent
# refuses (TestResolveCorpus "refuses").
D111_Q=(server_list ca_server ca_port report_server report_port report)
mkcase d111_defaults agent root '' -- "${D111_Q[@]}"
mkcase d111_server_list_ports agent root $'[agent]\nserver_list = a , b:8141\n' -- server_list
mkcase d111_ca_server_interp agent root $'[agent]\nserver = s\nca_server = $server\n' -- server ca_server
mkcase d111_report_no agent root $'[agent]\nreport = no\n' -- report
mkcase d111_server_list_two_colons agent root $'[agent]\nserver_list = a:b:c\n' -- server_list
mkcase d111_server_list_port_abc agent root $'[agent]\nserver_list = nohost.invalid:abc\n' -- server_list

# --- D-111: `puppet agent -t --noop` against unreachable servers -----------
# Not recorded in cases.json (rec.rb holds config print only). Each result is
# one stderr line: "agent-case <name> exit=<n> <first Error line>". Pipe stderr
# to the notes file. Timeout bounds hangs on connect attempts.
agentcase() {
  local name=$1 value=$2 d
  d=$CASES/$name
  rm -rf "$d"; mkdir -p "$d/etc" "$d/var" "$d/ssl"; chmod -R 755 "$d"
  printf '[agent]\nserver_list = %s\n' "$value" > "$d/etc/puppet.conf"
  local out status first
  out=$(HOME=/root timeout 120 "$PUPPET" agent -t --noop --confdir "$d/etc" --vardir "$d/var" --ssldir "$d/ssl" 2>&1); status=$?
  first=$(printf '%s\n' "$out" | sed 's/\x1b\[[0-9;]*m//g' | grep -m1 'Error:')
  echo "agent-case $name server_list=[$value] exit=$status first_error=[${first:-none}]" >&2
}
agentcase d111_agent_leading_comma ',nohost.invalid'
agentcase d111_agent_trailing_comma 'nohost.invalid,'
agentcase d111_agent_empty_port 'nohost.invalid:'
agentcase d111_agent_two_colons 'a:b:c'
agentcase d111_agent_port_abc 'nohost.invalid:abc'
agentcase d111_agent_port_zero 'nohost.invalid:0'

$RUBY -rjson -e '
recs = File.readlines(ARGV[0]).map { |l| JSON.parse(l) }
puts JSON.pretty_generate({ "openvox" => `/opt/puppetlabs/bin/puppet --version`.strip, "cases" => recs })
' "$RECORDS"
