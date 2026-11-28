package puppetconf

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseServerList(t *testing.T) {
	ok := []struct {
		in   string
		want []ServerEntry
	}{
		{"a", []ServerEntry{{"a", 0}}},
		{"a:8141,b", []ServerEntry{{"a", 8141}, {"b", 0}}},
		{"a , b:8141", []ServerEntry{{"a", 0}, {"b", 8141}}}, // d111_server_list_ports
		{"a\t,\tb", []ServerEntry{{"a", 0}, {"b", 0}}},
		{"", nil},
	}
	for _, c := range ok {
		got, err := ParseServerList(c.in)
		if err != nil {
			t.Errorf("%q: %v", c.in, err)
			continue
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q: got %v, want %v", c.in, got, c.want)
		}
	}
	bad := []struct{ in, wantMsg string }{
		{",", "entry 1: empty"},
		{"a,,b", "entry 2: empty"},
		{"a,", "entry 2: empty"},
		{",a", "entry 1: empty"},
		{":8140", "entry 1: empty host"},
		{"a:", "entry 1: empty port"},
		{"a:b:c", "entry 1: more than one ':'"},
		{"a:0", "entry 1: port 0 is not between 1 and 65535"},
		{"a:65536", "entry 1: port 65536 is not between 1 and 65535"},
		{"a:x", `entry 1: port "x" is not an integer`},
		{"ok,a:x", `entry 2: port "x" is not an integer`},
	}
	for _, c := range bad {
		got, err := ParseServerList(c.in)
		if err == nil {
			t.Errorf("%q: want error, got %v", c.in, got)
			continue
		}
		if !strings.Contains(err.Error(), c.wantMsg) {
			t.Errorf("%q: error %q does not contain %q", c.in, err, c.wantMsg)
		}
	}
}
