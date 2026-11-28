package puppetconf

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

type corpusCase struct {
	Name        string  `json:"name"`
	ConfB64     string  `json:"conf_b64"`
	ConfPresent bool    `json:"conf_present"`
	PuppetError *string `json:"puppet_error"`
}

var corpusLineRE = regexp.MustCompile(`\(file: [^,]*, line: (\d+)\)`)

func TestParseCorpus(t *testing.T) {
	raw, err := os.ReadFile("testdata/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var corpus struct {
		Cases []corpusCase `json:"cases"`
	}
	if err := json.Unmarshal(raw, &corpus); err != nil {
		t.Fatal(err)
	}
	for _, c := range corpus.Cases {
		if !c.ConfPresent {
			continue
		}
		t.Run(c.Name, func(t *testing.T) {
			data, err := base64.StdEncoding.DecodeString(c.ConfB64)
			if err != nil {
				t.Fatal(err)
			}
			_, perr := Parse("/etc/puppet.conf", data)
			msg := ""
			if c.PuppetError != nil {
				msg = strings.TrimPrefix(*c.PuppetError, "Error: ")
			}
			if !strings.HasPrefix(msg, "Could not parse ") {
				if perr != nil {
					t.Fatalf("Parse must succeed (puppet error %q is not a parse error): %v", msg, perr)
				}
				return
			}
			var pe *Error
			if !errors.As(perr, &pe) {
				t.Fatalf("want *Error for %q, got %v", msg, perr)
			}
			if m := corpusLineRE.FindStringSubmatch(msg); m != nil {
				want, _ := strconv.Atoi(m[1])
				if pe.Line != want {
					t.Fatalf("line = %d, want %d (%v)", pe.Line, want, pe)
				}
			} else if pe.Line == 0 {
				t.Fatalf("corpus prints no line; Parse should still report one: %v", pe)
			}
		})
	}
}

func TestParseGrammar(t *testing.T) {
	ok := []struct {
		name, in, section string
		want              Setting
	}{
		{"inline trailing comment stays in value", "server = \"q srv\" # trailing\n", "main", Setting{Name: "server", Value: `q srv" # trailing`, Line: 1}},
		{"single quotes stripped", "x = 'a'\n", "main", Setting{Name: "x", Value: "a", Line: 1}},
		{"bool is case-insensitive", "x = TRUE\n", "main", Setting{Name: "x", Value: "true", Bool: true, Line: 1}},
		{"false bool", "[agent]\nx = False\n", "agent", Setting{Name: "x", Value: "false", Bool: true, Line: 2}},
		{"quoted true is not bool", "x = \"true\"\n", "main", Setting{Name: "x", Value: "true", Line: 1}},
		{"metadata discarded", "vardir = /srv/m {owner = service}\n", "main", Setting{Name: "vardir", Value: "/srv/m", Line: 1}},
		{"metadata multiple items", "x = /a {owner = root, group = wheel, mode = 755}\n", "main", Setting{Name: "x", Value: "/a", Line: 1}},
		{"trailing comma in metadata tolerated", "x = /a {owner = root,}\n", "main", Setting{Name: "x", Value: "/a", Line: 1}},
		{"setting before header lands in main", "a = 1\n[agent]\nb = 2\n", "main", Setting{Name: "a", Value: "1", Line: 1}},
		{"CRLF", "[agent]\r\nx = 1\r\n", "agent", Setting{Name: "x", Value: "1", Line: 2}},
		{"no final newline", "x = 1", "main", Setting{Name: "x", Value: "1", Line: 1}},
		{"comments and blanks ignored", "  # c\n\n \t\nx = 1\n", "main", Setting{Name: "x", Value: "1", Line: 4}},
		{"non-ASCII name is ordinary", "naïve = 1\n", "main", Setting{Name: "naïve", Value: "1", Line: 1}},
		{"empty value", "x =\n", "main", Setting{Name: "x", Value: "", Line: 1}},
	}
	for _, c := range ok {
		t.Run(c.name, func(t *testing.T) {
			f, err := Parse("/p", []byte(c.in))
			if err != nil {
				t.Fatal(err)
			}
			got := f.Sections[c.section]
			if len(got) == 0 || got[0] != c.want {
				t.Fatalf("Sections[%q] = %+v, want first %+v", c.section, got, c.want)
			}
		})
	}

	bad := []struct {
		name, in, reason string
		line             int
	}{
		{"unknown file option", "x = /a {colour = red}\n", "Invalid file option 'colour'", 1},
		{"non-numeric mode", "\nx = /a {mode = rw}\n", "File modes must be numbers", 2},
		{"unparseable metadata", "x = /a {owner}\n", "Could not parse '/a {owner}'", 1},
		{"braced interpolation", "\n\nx = ${vardir}/s\n", "Could not parse '${vardir}/s'", 3},
		{"invalid UTF-8", "x = \xff\n", "not valid UTF-8", 0},
		{"illegal section", "[production]\n", "Illegal section 'production'", 1},
		{"garbage", "garbage\n", "Could not match line garbage", 1},
		{"header trailing text", "[agent] x\n", "Could not match line [agent] x", 1},
		{"CR in garbage chomped", "garbage\r\n", "Could not match line garbage", 1},
	}
	for _, c := range bad {
		t.Run(c.name, func(t *testing.T) {
			_, err := Parse("/p", []byte(c.in))
			var pe *Error
			if !errors.As(err, &pe) {
				t.Fatalf("want *Error, got %v", err)
			}
			if pe.Line != c.line || !strings.Contains(pe.Reason, c.reason) {
				t.Fatalf("got line %d reason %q, want line %d reason containing %q", pe.Line, pe.Reason, c.line, c.reason)
			}
		})
	}
}

func TestParseHeaderPadding(t *testing.T) {
	f, err := Parse("/p", []byte("  [ agent ]\n"))
	if err == nil {
		t.Fatalf("spaces inside brackets are not a header; got %+v", f)
	}
	f, err = Parse("/p", []byte(" \t[agent]  \nx = 1\n"))
	if err != nil || len(f.Sections["agent"]) != 1 {
		t.Fatalf("padded header: %+v %v", f, err)
	}
}

func TestParseRepeatedKeepsOrder(t *testing.T) {
	f, err := Parse("/p", []byte("[agent]\nx = 1\n[main]\ny = 2\n[agent]\nx = 3\nx = 4\n"))
	if err != nil {
		t.Fatal(err)
	}
	var vals []string
	for _, s := range f.Sections["agent"] {
		vals = append(vals, s.Value+"@"+strconv.Itoa(s.Line))
	}
	if got := strings.Join(vals, ","); got != "1@2,3@6,4@7" {
		t.Fatalf("agent = %s", got)
	}
}

// Puppet validates every header before any line (CF:83-98), then walks
// sections in first-appearance order (CF:30-41).
func TestParseErrorPrecedence(t *testing.T) {
	_, err := Parse("/p", []byte("garbage\n[production]\n"))
	var pe *Error
	if !errors.As(err, &pe) || pe.Line != 2 || !strings.Contains(pe.Reason, "Illegal section") {
		t.Fatalf("illegal section must win over earlier garbage: %v", err)
	}
	_, err = Parse("/p", []byte("[agent]\ngarbage\n[main]\nx = /a {mode = rw}\n"))
	if !errors.As(err, &pe) || pe.Line != 4 {
		t.Fatalf("main (implicit, first) is processed before agent: %v", err)
	}
}

func TestErrorFormat(t *testing.T) {
	if got := (&Error{Path: "/p", Line: 3, Reason: "r"}).Error(); got != "/p:3: r" {
		t.Fatal(got)
	}
	if got := (&Error{Path: "/p", Reason: "r"}).Error(); got != "/p: r" {
		t.Fatal(got)
	}
}
