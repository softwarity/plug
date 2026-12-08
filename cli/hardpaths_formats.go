package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// What hardpaths.go needs to know of each format: which file is a
// framework's configuration, and the key a line's value belongs to. Each
// reader answers "not this line" for anything it is not sure of (a list, a
// block of text, a quoted key): the line is then said, never guessed.

var (
	javaConfigRE   = regexp.MustCompile(`^application(?:-([A-Za-z0-9_.]+))?\.(?:yml|yaml|properties)$`)
	dotnetConfigRE = regexp.MustCompile(`^appsettings(?:\.([A-Za-z0-9_-]+))?\.json$`)
)

// configKindOf says whose configuration a file is by its name, and the
// profile (or environment) it belongs to when its name carries one:
// "java" for application[-profile].yml|yaml|properties, "dotnet" for
// appsettings[.Environment].json, "dotenv" for .env and .env.x.
func configKindOf(file string) (kind, profile string) {
	name := filepath.Base(file)
	if m := javaConfigRE.FindStringSubmatch(name); m != nil {
		return "java", m[1]
	}
	if m := dotnetConfigRE.FindStringSubmatch(name); m != nil {
		return "dotnet", m[1]
	}
	if name == ".env" || strings.HasPrefix(name, ".env.") {
		return "dotenv", ""
	}
	return "", ""
}

// javaFlavorOf tells Quarkus and Micronaut from Spring Boot by the build
// file of the working directory. Spring Boot is the answer when nothing says
// otherwise: the three read the same file names.
func javaFlavorOf(cwd string) string {
	for _, f := range []string{"pom.xml", "build.gradle", "build.gradle.kts"} {
		data, err := os.ReadFile(filepath.Join(cwd, f))
		if err != nil {
			continue
		}
		switch {
		case bytes.Contains(data, []byte("io.quarkus")):
			return "quarkus"
		case bytes.Contains(data, []byte("io.micronaut")):
			return "micronaut"
		}
	}
	return "spring"
}

func flavorName(flavor string) string {
	switch flavor {
	case "quarkus":
		return "Quarkus"
	case "micronaut":
		return "Micronaut"
	}
	return "Spring Boot"
}

// profileActive says whether the command runs with a profile: by the
// framework's variable, as the session has it once the workload's
// environment is projected, or by the command's own option.
func profileActive(flavor, profile string, h *hardScan) bool {
	var vars, opts []string
	fallback := ""
	switch flavor {
	case "quarkus":
		vars, opts = []string{"QUARKUS_PROFILE"}, []string{"quarkus.profile"}
	case "micronaut":
		vars, opts = []string{"MICRONAUT_ENVIRONMENTS"}, []string{"micronaut.environments"}
	case "dotnet":
		vars, opts = []string{"ASPNETCORE_ENVIRONMENT", "DOTNET_ENVIRONMENT"}, []string{"environment"}
		fallback = "Production"
	default:
		vars, opts = []string{"SPRING_PROFILES_ACTIVE"}, []string{"spring.profiles.active"}
	}
	var active []string
	for _, k := range vars {
		if v, ok := h.lookup(k); ok && v != "" {
			active = append(active, strings.Split(v, ",")...)
		}
	}
	for _, a := range h.args {
		for _, o := range opts {
			for _, lead := range []string{"--" + o + "=", "-D" + o + "="} {
				if strings.HasPrefix(a, lead) {
					active = append(active, strings.Split(strings.TrimPrefix(a, lead), ",")...)
				}
			}
		}
	}
	if len(active) == 0 && fallback != "" {
		active = []string{fallback}
	}
	for _, a := range active {
		if strings.EqualFold(strings.TrimSpace(a), profile) {
			return true
		}
	}
	return false
}

var dotenvRE = regexp.MustCompile(`^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=\s*`)

// dotenvLine reads KEY=value: the key, the value without its quotes or its
// trailing comment, and where the value starts in the line.
func dotenvLine(line string) (key, value string, at int, ok bool) {
	m := dotenvRE.FindStringSubmatchIndex(line)
	if m == nil {
		return "", "", 0, false
	}
	key = line[m[2]:m[3]]
	value, at, ok = scalarAt(line, m[1], false)
	return key, value, at, ok
}

// scalarAt reads the scalar that starts at from: quoted (the text between
// the quotes, refused when it carries an escape) or plain (to the end, less
// a trailing ` #comment`). at is where the returned text starts in the line.
func scalarAt(line string, from int, yaml bool) (value string, at int, ok bool) {
	rest := line[from:]
	if rest == "" {
		return "", from, false
	}
	if q := rest[0]; q == '"' || q == '\'' {
		end := strings.IndexByte(rest[1:], q)
		if end < 0 {
			return "", from, false
		}
		value = rest[1 : 1+end]
		if strings.ContainsRune(value, '\\') && q == '"' {
			return "", from, false
		}
		tail := strings.TrimSpace(rest[2+end:])
		if tail != "" && !strings.HasPrefix(tail, "#") {
			return "", from, false
		}
		return value, from + 1, true
	}
	value = rest
	if i := strings.Index(value, " #"); i >= 0 {
		value = value[:i]
	}
	value = strings.TrimRight(value, " \t")
	if value == "" {
		return "", from, false
	}
	if yaml && strings.ContainsRune("{[|>&*!%@`", rune(value[0])) {
		return "", from, false
	}
	return value, from, true
}

// propertiesLine reads `key=value` (or `key: value`) of a .properties file.
// A line that continues, or is continued, is not one.
func propertiesLine(lines []string, n int) (key, value string, at int, ok bool) {
	line := strings.TrimRight(lines[n], "\r")
	if strings.HasSuffix(line, `\`) || (n > 0 && strings.HasSuffix(strings.TrimRight(lines[n-1], "\r"), `\`)) {
		return "", "", 0, false
	}
	start := len(line) - len(strings.TrimLeft(line, " \t"))
	sep := strings.IndexAny(line[start:], "=:")
	if sep <= 0 {
		return "", "", 0, false
	}
	key = strings.TrimSpace(line[start : start+sep])
	if key == "" || strings.ContainsAny(key, " \t\\%[") {
		return "", "", 0, false
	}
	at = start + sep + 1
	for at < len(line) && (line[at] == ' ' || line[at] == '\t') {
		at++
	}
	value = strings.TrimRight(line[at:], " \t")
	if value == "" {
		return "", "", 0, false
	}
	return key, value, at, true
}

var yamlKeyRE = regexp.MustCompile(`^( *)(?:"([A-Za-z0-9_.\-]+)"|'([A-Za-z0-9_.\-]+)'|([A-Za-z0-9_][A-Za-z0-9_.\-]*)) *:(?: +|$)`)

// yamlLine reads one line of a block mapping: its indentation, its key and
// where its value starts. Not a mapping line (a list item, a tab, a line of
// text) is ok=false.
func yamlLine(line string) (indent int, key string, valueAt int, ok bool) {
	m := yamlKeyRE.FindStringSubmatchIndex(line)
	if m == nil {
		return 0, "", 0, false
	}
	for _, g := range []int{4, 6, 8} {
		if m[g] >= 0 {
			key = line[m[g]:m[g+1]]
		}
	}
	return m[3] - m[2], key, m[1], true
}

func yamlBlank(line string) bool {
	t := strings.TrimSpace(line)
	return t == "" || strings.HasPrefix(t, "#")
}

func yamlDocBreak(line string) bool {
	return strings.HasPrefix(line, "---") || strings.HasPrefix(line, "...")
}

// yamlKeyAt gives the full key of the scalar on line n of a YAML file in
// block style, its text and where it starts: `server.ssl.certificate` for a
// line three mappings deep. reason says why not: a list (a variable that
// overrides one element replaces the whole list in Spring Boot), a block of
// text, a form this reader does not follow.
func yamlKeyAt(lines []string, n int) (key, value string, at int, ok bool, reason string) {
	line := strings.TrimRight(lines[n], "\r")
	if strings.HasPrefix(strings.TrimLeft(line, " "), "- ") {
		return "", "", 0, false, "the path is in a list, which a variable cannot override one element of"
	}
	indent, k, valueAt, isMap := yamlLine(line)
	if !isMap {
		return "", "", 0, false, "the line is not a plain key and value"
	}
	value, at, ok = scalarAt(line, valueAt, true)
	if !ok {
		return "", "", 0, false, "the value is not a plain scalar"
	}
	keys := []string{k}
	cur := indent
	for j := n - 1; j >= 0 && cur > 0; j-- {
		l := strings.TrimRight(lines[j], "\r")
		if yamlBlank(l) {
			continue
		}
		if yamlDocBreak(l) {
			return "", "", 0, false, "the line is not under a key"
		}
		in := len(l) - len(strings.TrimLeft(l, " "))
		if in >= cur {
			continue
		}
		rest := l[in:]
		if strings.HasPrefix(rest, "- ") || rest == "-" {
			return "", "", 0, false, "the path is in a list, which a variable cannot override one element of"
		}
		pi, pk, pv, pok := yamlLine(l)
		if !pok {
			return "", "", 0, false, "the lines above are not plain keys"
		}
		above := strings.TrimSpace(l[pv:])
		if i := strings.Index(above, " #"); i >= 0 {
			above = strings.TrimSpace(above[:i])
		}
		if strings.HasPrefix(above, "#") {
			above = ""
		}
		if above != "" {
			if above[0] == '|' || above[0] == '>' {
				return "", "", 0, false, "the path is inside a block of text"
			}
			return "", "", 0, false, "the lines above are not plain keys"
		}
		keys = append([]string{pk}, keys...)
		cur = pi
	}
	if cur > 0 {
		return "", "", 0, false, "the line is not under a key"
	}
	return strings.Join(keys, "."), value, at, true, ""
}

// yamlDocProfile gives the profile the YAML document of line n is for, when
// it says one (spring.config.activate.on-profile, or the older
// spring.profiles): its paths count only when that profile runs. An
// expression (`prod & eu`, `!dev`) is returned whole and matches no profile.
func yamlDocProfile(lines []string, n int) string {
	from, to := 0, len(lines)
	for j := n; j >= 0; j-- {
		if yamlDocBreak(lines[j]) {
			from = j + 1
			break
		}
	}
	for j := n + 1; j < len(lines); j++ {
		if yamlDocBreak(lines[j]) {
			to = j
			break
		}
	}
	for j := from; j < to; j++ {
		if !strings.Contains(lines[j], "profile") {
			continue
		}
		if k, v, _, ok, _ := yamlKeyAt(lines, j); ok && (k == "spring.config.activate.on-profile" || k == "spring.profiles") {
			return v
		}
	}
	return ""
}

// jsonEntry is one string value of a JSON document: the variable .NET reads
// it from (Section__Key, an array's index between), and the line it ends on.
type jsonEntry struct {
	key, value string
	line       int
}

// jsonStringValues lists the string values of a JSON document with their
// key. A document the decoder refuses (comments, a trailing comma) gives what
// was read before the fault.
func jsonStringValues(data []byte) ([]jsonEntry, error) {
	type frame struct {
		array     bool
		idx       int
		key       string
		expectKey bool
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	var stack []frame
	var out []jsonEntry
	done := func() {
		if n := len(stack); n > 0 {
			if stack[n-1].array {
				stack[n-1].idx++
			} else {
				stack[n-1].expectKey = true
			}
		}
	}
	path := func() string {
		parts := make([]string, len(stack))
		for i, f := range stack {
			if f.array {
				parts[i] = strconv.Itoa(f.idx)
			} else {
				parts[i] = f.key
			}
		}
		return strings.Join(parts, "__")
	}
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		if n := len(stack); n > 0 && !stack[n-1].array && stack[n-1].expectKey {
			if s, ok := tok.(string); ok {
				stack[n-1].key, stack[n-1].expectKey = s, false
				continue
			}
		}
		switch v := tok.(type) {
		case json.Delim:
			if v == '{' || v == '[' {
				stack = append(stack, frame{array: v == '[', expectKey: v == '{'})
				continue
			}
			stack = stack[:len(stack)-1]
		case string:
			end := int(dec.InputOffset())
			out = append(out, jsonEntry{key: path(), value: v, line: 1 + bytes.Count(data[:end], []byte("\n"))})
		}
		done()
	}
}
