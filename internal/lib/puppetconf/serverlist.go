package puppetconf

import (
	"fmt"
	"strings"
)

// ServerEntry is one server_list entry; Port is 0 when omitted (SLS:22).
type ServerEntry struct {
	Host string
	Port int
}

// ParseServerList parses a server_list value: comma-separated host[:port]
// entries, ASCII spaces and tabs around an entry trimmed (AS:11 splits on
// `\s*,\s*`). "" is no list. voxagent refuses what Puppet's config print
// accepts (D-111): an empty entry, an empty host or port, a second ':', a
// port outside 1-65535. Errors name the 1-based entry, not the value.
func ParseServerList(s string) ([]ServerEntry, error) {
	if s == "" {
		return nil, nil
	}
	var out []ServerEntry
	for i, entry := range strings.Split(s, ",") {
		entry = strings.Trim(entry, " \t")
		if entry == "" {
			return nil, fmt.Errorf("entry %d: empty", i+1)
		}
		host, port, hasPort := strings.Cut(entry, ":")
		if host == "" {
			return nil, fmt.Errorf("entry %d: empty host", i+1)
		}
		e := ServerEntry{Host: host}
		if hasPort {
			if strings.Contains(port, ":") {
				return nil, fmt.Errorf("entry %d: more than one ':'", i+1)
			}
			if port == "" {
				return nil, fmt.Errorf("entry %d: empty port", i+1)
			}
			n, err := parsePort("port", port)
			if err != nil {
				return nil, fmt.Errorf("entry %d: %w", i+1, err)
			}
			e.Port = n
		}
		out = append(out, e)
	}
	return out, nil
}
