// Package puppetconf ports Puppet's puppet.conf grammar and settings
// resolution for voxagent, so the agent reads the same configuration file
// Puppet does.
//
// This file is the grammar: a port of puppet 8's settings/ini_file.rb,
// config_file.rb and value_translator.rb, cited as "IF:<line>", "CF:<line>"
// and "VT:<line>". Line numbers are from the openvox/puppet 8 files under
// /opt/puppetlabs/puppet/lib/ruby/vendor_ruby/puppet/settings/.
package puppetconf

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Setting is one `name = value` line after Puppet's value translation.
type Setting struct {
	Name  string
	Value string // after ValueTranslator; "true"/"false" when Bool
	Bool  bool   // ValueTranslator made it a boolean (/^true$/i or /^false$/i)
	Line  int    // 1-based
}

// File is a parsed puppet.conf.
type File struct {
	Path string
	// Sections maps main, server, master, agent and user to their settings.
	// The lines of a repeated header are concatenated in file order, and a
	// repeated setting keeps every occurrence (IF:72-84). "main" is always
	// present: settings before the first header belong to it (IF:5, IF:15).
	Sections map[string][]Setting
}

// Error is a refusal to parse; Line is 0 when the whole file is at fault.
type Error struct {
	Path   string
	Line   int
	Reason string
}

func (e *Error) Error() string {
	if e.Line == 0 {
		return fmt.Sprintf("%s: %s", e.Path, e.Reason)
	}
	return fmt.Sprintf("%s:%d: %s", e.Path, e.Line, e.Reason)
}

// Ruby's \s is [ \t\r\n\f\v]; Go's lacks \v. Ruby's [[:word:]] is Unicode
// (letters, marks, decimal digits, connector punctuation); Ruby's \w and \d
// are ASCII, as in Go.
const (
	space = `[ \t\r\n\f\v]`
	word  = `[\p{L}\p{M}\p{Nd}\p{Pc}]`
)

var (
	sectionRE = regexp.MustCompile(`^(` + space + `*)\[(` + word + `+)\](` + space + `*)$`)                                 // IF:18
	settingRE = regexp.MustCompile(`^(` + space + `*)(` + word + `+)(` + space + `*=` + space + `*)(.*?)(` + space + `*)$`) // IF:20
	ignoredRE = regexp.MustCompile(`^` + space + `*#|^` + space + `*$`)                                                     // CF:37
	metaRE    = regexp.MustCompile(`\{` + space + `*([^}]+)` + space + `*\}`)                                               // CF:125
	metaSplit = regexp.MustCompile(space + `*,` + space + `*`)                                                              // CF:127
	metaItem  = regexp.MustCompile(`^` + space + `*(\w+)` + space + `*=` + space + `*(\w+)` + space + `*$`)                 // CF:128
	allDigits = regexp.MustCompile(`^\d+$`)                                                                                 // CF:136
	trueRE    = regexp.MustCompile(`(?i)^true$`)                                                                            // VT:9
	falseRE   = regexp.MustCompile(`(?i)^false$`)                                                                           // VT:8
	quoteEnds = regexp.MustCompile(`^["']|["']$`)                                                                           // VT:13
)

const rubyWhitespace = " \t\r\n\f\v"

var allowedSections = map[string]bool{"main": true, "server": true, "master": true, "agent": true, "user": true}

// iniLine is one input line: a section header, a setting, or anything else.
type iniLine struct {
	number  int
	section string // section in force when the line was read (IF:72-84)
	header  bool
	name    string // set for settings
	value   string // raw setting value, before translation
	text    string // chomped text of other lines
}

// Parse reads puppet.conf text. Errors are *Error. Like Puppet it validates
// the whole file (every header, then every line) no matter which settings
// the caller wants (CF:23-44).
func Parse(path string, data []byte) (*File, error) {
	if !utf8.Valid(data) {
		return nil, &Error{Path: path, Reason: "file is not valid UTF-8"} // CF:29, Ruby's encode raises
	}
	lines := scan(string(data))

	for _, l := range lines {
		if l.header && !allowedSections[l.name] { // CF:85
			return nil, &Error{Path: path, Line: l.number, Reason: fmt.Sprintf("Illegal section '%s'", l.name)}
		}
	}

	// Sections are processed in order of first appearance, main first
	// (IF:15 puts the default section at the head), each with the lines of
	// all its headers concatenated (CF:30-34).
	order := []string{"main"}
	seen := map[string]bool{"main": true}
	for _, l := range lines {
		if l.header && !seen[l.name] {
			seen[l.name] = true
			order = append(order, l.name)
		}
	}
	file := &File{Path: path, Sections: make(map[string][]Setting, len(order))}
	for _, name := range order {
		file.Sections[name] = nil
		for _, l := range lines {
			if l.header || l.section != name {
				continue
			}
			if l.name == "" {
				if !ignoredRE.MatchString(l.text) {
					return nil, &Error{Path: path, Line: l.number, Reason: "Could not match line " + l.text} // CF:38
				}
				continue
			}
			s, err := parseSetting(l)
			if err != nil {
				return nil, &Error{Path: path, Line: l.number, Reason: err.Error()}
			}
			file.Sections[name] = append(file.Sections[name], s)
		}
	}
	return file, nil
}

// scan splits text into classified lines (IF:14-28).
func scan(text string) []iniLine {
	var lines []iniLine
	section := "main"
	number := 0
	for len(text) > 0 {
		var raw string
		if i := strings.IndexByte(text, '\n'); i >= 0 {
			raw, text = text[:i+1], text[i+1:]
		} else {
			raw, text = text, ""
		}
		number++
		line := chomp(raw)
		switch {
		case sectionRE.MatchString(line):
			section = sectionRE.FindStringSubmatch(line)[2]
			lines = append(lines, iniLine{number: number, header: true, name: section})
		case settingRE.MatchString(line):
			m := settingRE.FindStringSubmatch(line)
			lines = append(lines, iniLine{number: number, section: section, name: m[2], value: m[4]})
		default:
			lines = append(lines, iniLine{number: number, section: section, text: line})
		}
	}
	return lines
}

// chomp removes one trailing "\r\n", "\n" or "\r", like Ruby's String#chomp.
func chomp(s string) string {
	switch {
	case strings.HasSuffix(s, "\r\n"):
		return s[:len(s)-2]
	case strings.HasSuffix(s, "\n"), strings.HasSuffix(s, "\r"):
		return s[:len(s)-1]
	}
	return s
}

// parseSetting applies the value translator (CF:101-102) and then strips
// and validates any `{owner = x, mode = 755}` metadata (CF:106, CF:123-147).
func parseSetting(l iniLine) (Setting, error) {
	s := Setting{Name: l.name, Line: l.number}
	switch {
	case trueRE.MatchString(l.value): // VT:9
		s.Value, s.Bool = "true", true
		return s, nil
	case falseRE.MatchString(l.value): // VT:8
		s.Value, s.Bool = "false", true
		return s, nil
	}
	// Kept from Ruby (VT:13): each end loses one quote independently, so
	// `"q srv" # trailing` becomes `q srv" # trailing`.
	v := quoteEnds.ReplaceAllString(l.value, "")
	v = strings.TrimRight(v, rubyWhitespace)

	// Kept from Ruby (CF:125): only the first {…} is metadata (String#sub).
	var err error
	if loc := metaRE.FindStringSubmatchIndex(v); loc != nil {
		if err = checkMetadata(v[loc[2]:loc[3]], v); err != nil {
			return Setting{}, err
		}
		v = v[:loc[0]] + v[loc[1]:]
	}
	// voxagent discards the metadata: it manages none of the files settings name.
	s.Value = strings.TrimRight(v, rubyWhitespace) // CF:145
	return s, nil
}

// checkMetadata validates the text between the braces (CF:126-142). whole
// is the value being parsed, quoted in the unparseable-item message.
func checkMetadata(params, whole string) error {
	items := metaSplit.Split(params, -1)
	// Kept from Ruby (CF:127): String#split drops trailing empty items, so
	// `{owner = root,}` is legal.
	for len(items) > 0 && items[len(items)-1] == "" {
		items = items[:len(items)-1]
	}
	for _, item := range items {
		m := metaItem.FindStringSubmatch(item)
		if m == nil {
			//nolint:staticcheck // Kept from Ruby (CF:140): the message is capitalised.
			return fmt.Errorf("Could not parse '%s'", whole)
		}
		switch m[1] {
		case "owner", "group":
		case "mode":
			if !allDigits.MatchString(m[2]) {
				return fmt.Errorf("File modes must be numbers") // CF:136-138
			}
		default:
			//nolint:staticcheck // Kept from Ruby (CF:132-134): the message is capitalised.
			return fmt.Errorf("Invalid file option '%s'", m[1])
		}
	}
	return nil
}
