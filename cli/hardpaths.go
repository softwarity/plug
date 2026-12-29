package main

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/softwarity/plug/cli/internal/tun"
)

// The workload's paths that a FILE writes, where no variable and no argument
// names them: a certificate at /etc/tls/tls.crt in an application.yml, a CA in
// an nginx.conf. The variables and the arguments are repointed at the share
// (localizeFileEnv, repointArgs); a path written in a file is beyond both, and
// on this machine nothing is at the pod's path.
//
// No operating system lets a process be shown another file at a path without
// a privilege or a private root, so the answer is at the level of the
// configuration, in this order, each step taking what the one before left:
//
//  1. the file already names a variable, `${TLS_CERT:/etc/tls/tls.crt}` or a
//     line of a .env: plug sets that variable, the file is not touched;
//  2. the file is the configuration of a framework that lets a variable
//     override a key (Spring Boot, Quarkus, Micronaut, .NET): plug builds the
//     variable from the key and sets it;
//  3. the file is named by an argument or a variable of the command (nginx -c
//     conf/nginx.conf): the command is given a copy with the paths repointed,
//     in a temporary directory, removed with the session;
//  4. anything else (a path in source code, a configuration read at a fixed
//     place by a tool plug does not know) is SAID, file and line, with where
//     the path is served.
//
// Nothing in the project is ever written, and a variable that is already set
// is never replaced: the developer's own value, or the workload's, stands.
//
// The files looked at are the working directory's and the workload's own
// mounted files (a ConfigMap that carries the application's configuration is
// the common home of such a path). The walk is bounded, in files and in time:
// a session never waits on a large tree.

const (
	hardScanMaxFiles = 20000
	hardScanMaxSize  = 1 << 20
	hardScanBudget   = 2 * time.Second
	hardToldMax      = 8
)

// pathSpan is one served path written in a line: where, the pod's path, and
// where it is on this machine.
type pathSpan struct {
	start, end     int
	cluster, local string
	root           string
}

// findPathSpans finds, in one line, the absolute paths that are a served root
// or under one. A path starts at a boundary (never in the middle of a longer
// path, a URL or an expansion) and runs to the first character that ends one.
func findPathSpans(line string, roots []string, resolve func(string) (string, bool)) []pathSpan {
	var out []pathSpan
	for i := 0; i < len(line); i++ {
		if line[i] != '/' || !pathStartsAt(line, i) {
			continue
		}
		j := i
		for j < len(line) && isPathByte(line[j]) {
			j++
		}
		for j > i+1 && line[j-1] == '.' {
			j-- // the full stop of a sentence
		}
		token := line[i:j]
		if root := servedRootOf(token, roots); root != "" {
			if local, ok := resolve(token); ok {
				out = append(out, pathSpan{start: i, end: j, cluster: token, local: local, root: root})
			}
		}
		i = j - 1
	}
	return out
}

func servedRootOf(token string, roots []string) string {
	best := ""
	for _, r := range roots {
		r = strings.TrimRight(r, "/")
		if r == "" {
			continue
		}
		if (token == r || strings.HasPrefix(token, r+"/")) && len(r) > len(best) {
			best = r
		}
	}
	return best
}

// pathStartsAt says whether the `/` at i can start a path: not when what
// precedes it makes it the middle of something longer.
func pathStartsAt(line string, i int) bool {
	if i == 0 {
		return true
	}
	c := line[i-1]
	switch {
	case c == '-':
		// `${VAR:-/etc/tls}`: the dash of a shell default.
		return i >= 2 && line[i-2] == ':'
	case c == ':':
		// `C:/etc/tls`, a drive letter, is a local path; `${C:/etc/tls}` is a
		// placeholder named C.
		if i >= 2 && isASCIILetter(line[i-2]) && (i == 2 || !isWordByte(line[i-3]) && line[i-3] != '{') {
			return false
		}
		return true
	case isWordByte(c), c == '/', c == '.', c == '~', c == '}', c == '$', c == '\\', c == '%', c == '*':
		return false
	}
	return true
}

func isASCIILetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

func isWordByte(c byte) bool {
	return isASCIILetter(c) || c >= '0' && c <= '9' || c == '_' || c >= 0x80
}

func isPathByte(c byte) bool {
	if c <= ' ' || c == 0x7f {
		return false
	}
	return !strings.ContainsRune("\"'`,;:=(){}[]<>|&*?!$#\\", rune(c))
}

// repointSpans rewrites a text with each span's path replaced by where it is
// served. Forward slashes on every system: the text goes into a quoted value
// as often as not, where a backslash is an escape, and every runtime this
// reaches takes C:/x.
func repointSpans(text string, spans []pathSpan) string {
	var b strings.Builder
	at := 0
	for _, s := range spans {
		b.WriteString(text[at:s.start])
		b.WriteString(filepath.ToSlash(s.local))
		at = s.end
	}
	b.WriteString(text[at:])
	return b.String()
}

// shiftSpans gives the spans that lie inside text[from:to], relative to from.
func shiftSpans(spans []pathSpan, from, to int) []pathSpan {
	var out []pathSpan
	for _, s := range spans {
		if s.start >= from && s.end <= to {
			s.start, s.end = s.start-from, s.end-from
			out = append(out, s)
		}
	}
	return out
}

// placeholderRE is a default written beside a name: ${NAME:default}, the form
// of Spring, Quarkus and Micronaut, and ${NAME:-default}, the shell's.
var placeholderRE = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_.\-]*):(-?)([^${}]*)\}`)

// placeholderEnvName is the variable a placeholder's name is read from: the
// name itself when it is one, and for a property name (tls.ca-file) the
// variable every one of those frameworks maps onto it.
func placeholderEnvName(name string) string {
	if !strings.ContainsAny(name, ".-") {
		return name
	}
	return javaEnvName(name)
}

// javaEnvName is the variable that overrides a property in Spring Boot,
// Quarkus and Micronaut: every character that is not a letter or a digit
// becomes an underscore, in upper case. For a dashed key this is the one
// spelling the three share (key-store → KEY_STORE): Spring Boot also reads
// KEYSTORE, which the other two take for another property.
func javaEnvName(key string) string {
	var b strings.Builder
	for i := 0; i < len(key); i++ {
		c := key[i]
		switch {
		case c >= 'a' && c <= 'z':
			b.WriteByte(c - 'a' + 'A')
		case c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
			b.WriteByte(c)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// envOverride is one variable to set so that a file's path is read from the
// share: which file and line asked for it, and through what.
type envOverride struct {
	key, value string
	file       string
	line       int
	// through says how the file reaches the variable: "${TLS_CERT}", the
	// key of a framework, ".env".
	through string
	paths   []string
	// already is the value the variable has, when it is set: it is left.
	already string
	isSet   bool
}

// configClone is one declared configuration file to hand over as a copy.
type configClone struct {
	file  string
	data  []byte
	lines []int
	paths []string
	// args are the indexes of the arguments that name the file, env the
	// variables that do.
	args []int
	env  []string
	// to is where the copy was written.
	to string
}

// toldUse is a line plug can only point at, and why.
type toldUse struct {
	file  string
	line  int
	paths []string
	local []string
	why   string
	// roots is the served roots the line writes; config says the file is a
	// configuration plug reads (a framework's, a .env).
	roots  []string
	config bool
}

// hardPlan is what looking through the files decided.
type hardPlan struct {
	env    []envOverride
	clones []configClone
	told   []toldUse
	// written is the served roots some file writes: they are not said
	// unnamed a second time.
	written map[string]bool
	// partial is set when the walk stopped on its bound.
	partial bool
}

// hardScan is one look through the files, with everything it reads handed in
// so that the rule is proven on bytes.
type hardScan struct {
	cwd string
	// walk is the directories (or files) looked through: the working
	// directory and the workload's mounted files.
	walk    []string
	roots   []string
	resolve func(string) (string, bool)
	args    []string
	environ []string
	lookup  func(string) (string, bool)
	// drop is what --no-env left to the caller: never set.
	drop map[string]bool
	// deadline bounds the walk; zero is no bound.
	deadline time.Time
	maxFiles int
}

// declared is how the command names a file: by arguments, by variables.
type declared struct {
	args []int
	env  []string
}

// declaredFiles lists the regular files the command names, by an argument
// (the whole of it, or what follows the first `=` of a dashed option) or by
// the value of a variable.
func (h *hardScan) declaredFiles() map[string]*declared {
	out := map[string]*declared{}
	at := func(v string) string {
		if v == "" || strings.ContainsAny(v, "\x00\n") {
			return ""
		}
		p := v
		if !filepath.IsAbs(p) {
			p = filepath.Join(h.cwd, p)
		}
		if st, err := os.Stat(p); err != nil || !st.Mode().IsRegular() {
			return ""
		}
		return filepath.Clean(p)
	}
	for i, a := range h.args {
		if i == 0 {
			continue // the command itself
		}
		v := a
		if strings.HasPrefix(a, "-") {
			eq := strings.IndexByte(a, '=')
			if eq < 0 {
				continue
			}
			v = a[eq+1:]
		}
		if p := at(v); p != "" {
			d := out[p]
			if d == nil {
				d = &declared{}
				out[p] = d
			}
			d.args = append(d.args, i)
		}
	}
	for _, kv := range h.environ {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || !strings.ContainsAny(v, `/\`) {
			continue
		}
		if p := at(v); p != "" {
			d := out[p]
			if d == nil {
				d = &declared{}
				out[p] = d
			}
			d.env = append(d.env, k)
		}
	}
	return out
}

// cloneableExt is the files a copy can stand in for: configuration. Never
// source code, whose imports are relative to where it is.
var cloneableExt = map[string]bool{
	".conf": true, ".cfg": true, ".cnf": true, ".ini": true, ".yml": true, ".yaml": true,
	".json": true, ".toml": true, ".properties": true, ".xml": true, ".config": true,
	".hcl": true, ".env": true,
}

var skippedDirs = map[string]bool{
	".git": true, "node_modules": true, "target": true, "build": true, "dist": true, "out": true,
	"vendor": true, ".venv": true, "venv": true, "__pycache__": true, ".idea": true, ".vscode": true,
	".gradle": true, ".mvn": true, ".next": true, ".nuxt": true, ".angular": true, ".cache": true,
	"coverage": true, "bin": true, "obj": true, ".terraform": true, ".tox": true,
}

var skippedExt = map[string]bool{
	".md": true, ".txt": true, ".rst": true, ".adoc": true, ".log": true, ".lock": true,
	".map": true, ".svg": true, ".sum": true, ".html": true, ".htm": true,
}

// deployFile says whether a file describes a deployment rather than
// configures the process: its paths are the pod's on purpose.
func deployFile(name string) bool {
	l := strings.ToLower(name)
	switch {
	case strings.HasPrefix(l, "dockerfile"), strings.HasPrefix(l, "containerfile"), strings.HasSuffix(l, ".dockerfile"):
		return true
	case strings.HasPrefix(l, "docker-compose"), strings.HasPrefix(l, "compose."), strings.HasPrefix(l, "compose-"):
		return true
	case l == "package-lock.json", l == "pnpm-lock.yaml", l == "yarn.lock":
		return true
	}
	return false
}

// manifestRE is a Kubernetes manifest (a Helm template too): both lines, at
// the start of a line.
var (
	manifestAPI  = regexp.MustCompile(`(?m)^apiVersion:\s*\S`)
	manifestKind = regexp.MustCompile(`(?m)^kind:\s*\S`)
)

func looksLikeManifest(data []byte) bool {
	return manifestAPI.Match(data) && manifestKind.Match(data)
}

// files lists what is looked through: the declared files first, then the
// walk, each file once.
func (h *hardScan) files(decl map[string]*declared) (files []string, partial bool) {
	seen := map[string]bool{}
	for p := range decl {
		seen[p] = true
		files = append(files, p)
	}
	sort.Strings(files)
	max := h.maxFiles
	if max == 0 {
		max = hardScanMaxFiles
	}
	visited := 0
	for _, root := range h.walk {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if d != nil && d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			visited++
			if visited > max || (!h.deadline.IsZero() && visited%64 == 0 && time.Now().After(h.deadline)) {
				partial = true
				return fs.SkipAll
			}
			name := d.Name()
			if d.IsDir() {
				// `..data` and its dated sibling, in a ConfigMap mount, are the
				// same files once more.
				if p != root && (skippedDirs[name] || strings.HasPrefix(name, "..")) {
					return fs.SkipDir
				}
				return nil
			}
			if strings.HasPrefix(name, "..") || skippedExt[strings.ToLower(filepath.Ext(name))] || deployFile(name) {
				return nil
			}
			if strings.Contains(filepath.ToSlash(p), "/src/test/") {
				return nil
			}
			p = filepath.Clean(p)
			if !seen[p] {
				seen[p] = true
				files = append(files, p)
			}
			return nil
		})
		if err != nil || partial {
			break
		}
	}
	return files, partial
}

// plan looks through the files and decides, line by line.
func (h *hardScan) plan() hardPlan {
	plan := hardPlan{written: map[string]bool{}}
	if len(h.roots) == 0 {
		return plan
	}
	decl := h.declaredFiles()
	files, partial := h.files(decl)
	plan.partial = partial
	// A profile's file after the plain one: where both give a key, the
	// profile's value is the one the framework keeps.
	sort.SliceStable(files, func(i, j int) bool {
		_, pi := configKindOf(files[i])
		_, pj := configKindOf(files[j])
		return pi == "" && pj != ""
	})
	flavor := javaFlavorOf(h.cwd)
	byKey := map[string]int{}
	for _, f := range files {
		h.lookInto(f, decl[f], flavor, &plan, byKey)
	}
	return plan
}

// lookInto reads one file and decides each of its lines that writes a served
// path.
func (h *hardScan) lookInto(file string, decl *declared, flavor string, plan *hardPlan, byKey map[string]int) {
	st, err := os.Stat(file)
	if err != nil || !st.Mode().IsRegular() || st.Size() > hardScanMaxSize || st.Size() == 0 {
		return
	}
	data, err := os.ReadFile(file)
	if err != nil || bytes.IndexByte(data, 0) >= 0 {
		return
	}
	// The cheap test first: most files name no served path at all.
	any := false
	for _, r := range h.roots {
		if bytes.Contains(data, []byte(strings.TrimRight(r, "/"))) {
			any = true
			break
		}
	}
	if !any {
		return
	}
	ext := strings.ToLower(filepath.Ext(file))
	if decl == nil && (ext == ".yml" || ext == ".yaml" || ext == ".json" || ext == ".tpl") && looksLikeManifest(data) {
		return
	}
	kind, profile := configKindOf(file)
	lines := strings.Split(string(data), "\n")
	var jsonValues []jsonEntry
	jsonRead := false
	var clone *configClone
	set := func(o envOverride) {
		if h.drop[o.key] {
			return
		}
		if v, ok := h.lookup(o.key); ok {
			o.already, o.isSet = v, true
		}
		if i, ok := byKey[o.key]; ok {
			plan.env[i] = o
			return
		}
		byKey[o.key] = len(plan.env)
		plan.env = append(plan.env, o)
	}
	for n, raw := range lines {
		line := strings.TrimRight(raw, "\r")
		trimmed := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "//") {
			continue
		}
		spans := findPathSpans(line, h.roots, h.resolve)
		if len(spans) == 0 {
			continue
		}
		var paths, locals, lineRoots []string
		for _, s := range spans {
			plan.written[s.root] = true
			lineRoots = append(lineRoots, s.root)
			paths = append(paths, s.cluster)
			locals = append(locals, s.local)
		}
		tell := func(why string) {
			plan.told = append(plan.told, toldUse{file: file, line: n + 1, paths: paths, local: locals, why: why, roots: lineRoots, config: kind != ""})
		}
		// 1. a variable the file already names.
		if overrides, all := placeholderOverrides(line, spans); all {
			for _, o := range overrides {
				o.file, o.line = file, n+1
				set(o)
			}
			continue
		}
		if kind == "dotenv" {
			if k, v, at, ok := dotenvLine(line); ok {
				inside := shiftSpans(spans, at, at+len(v))
				if len(inside) == len(spans) {
					set(envOverride{key: k, value: repointSpans(v, inside), file: file, line: n + 1, through: "the variable it sets", paths: paths})
					continue
				}
			}
		}
		// 2. a key a framework lets a variable override.
		why := ""
		switch kind {
		case "java":
			key, value, at, ok, reason := "", "", 0, false, ""
			prof := profile
			if ext == ".properties" {
				key, value, at, ok = propertiesLine(lines, n)
				if !ok {
					reason = "the line is not a plain key and value"
				}
			} else {
				key, value, at, ok, reason = yamlKeyAt(lines, n)
				if ok && prof == "" {
					prof = yamlDocProfile(lines, n)
				}
			}
			inside := shiftSpans(spans, at, at+len(value))
			switch {
			case !ok:
				why = reason
			case len(inside) != len(spans):
				why = "the path is not in the value of a key"
			case prof != "" && !profileActive(flavor, prof, h):
				why = "the profile " + prof + " is not active"
			default:
				v := repointSpans(value, inside)
				through := key + " (" + flavorName(flavor) + ")"
				set(envOverride{key: javaEnvName(key), value: v, file: file, line: n + 1, through: through, paths: paths})
				continue
			}
		case "dotnet":
			if !jsonRead {
				jsonRead = true
				jsonValues, _ = jsonStringValues(data)
			}
			done := 0
			if profile == "" || profileActive("dotnet", profile, h) {
				for _, e := range jsonValues {
					if e.line != n+1 {
						continue
					}
					es := findPathSpans(e.value, h.roots, h.resolve)
					if len(es) == 0 {
						continue
					}
					done += len(es)
					set(envOverride{key: e.key, value: repointSpans(e.value, es), file: file, line: n + 1, through: strings.ReplaceAll(e.key, "__", ":") + " (.NET)", paths: paths})
				}
			} else {
				why = "the environment " + profile + " is not the active one"
			}
			if done >= len(spans) {
				continue
			}
			if why == "" {
				why = "the path is not in a string value"
			}
		}
		// 3. a configuration file the command names: a copy.
		if decl != nil && (cloneableExt[ext] || strings.HasPrefix(filepath.Base(file), ".env")) {
			if clone == nil {
				clone = &configClone{file: file, args: decl.args, env: decl.env}
			}
			lines[n] = repointSpans(line, spans)
			if strings.HasSuffix(raw, "\r") {
				lines[n] += "\r"
			}
			clone.lines = append(clone.lines, n+1)
			clone.paths = append(clone.paths, paths...)
			continue
		}
		// 4. said.
		tell(why)
	}
	if clone != nil {
		clone.data = []byte(strings.Join(lines, "\n"))
		plan.clones = append(plan.clones, *clone)
	}
}

// placeholderOverrides gives the variables that take the spans written as a
// placeholder's default, and whether every span of the line is one.
func placeholderOverrides(line string, spans []pathSpan) (out []envOverride, all bool) {
	taken := 0
	for _, m := range placeholderRE.FindAllStringSubmatchIndex(line, -1) {
		name := line[m[2]:m[3]]
		from, to := m[6], m[7]
		inside := shiftSpans(spans, from, to)
		if len(inside) == 0 {
			continue
		}
		taken += len(inside)
		var paths []string
		for _, s := range inside {
			paths = append(paths, s.cluster)
		}
		out = append(out, envOverride{
			key:     placeholderEnvName(name),
			value:   repointSpans(line[from:to], inside),
			through: "${" + name + "}",
			paths:   paths,
		})
	}
	return out, taken == len(spans) && taken > 0
}

// hardClones is the temporary directories this session's copies are in,
// removed with it.
var hardClones = struct {
	sync.Mutex
	dirs []string
}{}

// cloneOwner gives a path of a copy to the user the command runs as.
var cloneOwner = chownToUser

// removeConfigClones removes the copies of configuration files the session
// handed its command.
func removeConfigClones() {
	hardClones.Lock()
	defer hardClones.Unlock()
	for _, d := range hardClones.dirs {
		_ = os.RemoveAll(d)
	}
	hardClones.dirs = nil
}

// writeClones writes each copy under one temporary directory of the session,
// under its own name: a tool that picks its parser by the extension, or
// prints the file's name, sees the one it knows.
func writeClones(clones []configClone) error {
	if len(clones) == 0 {
		return nil
	}
	dir, err := os.MkdirTemp("", "plug-config-")
	if err != nil {
		return err
	}
	hardClones.Lock()
	hardClones.dirs = append(hardClones.dirs, dir)
	hardClones.Unlock()
	// The copy is the user's, like the command that reads it: the macOS
	// launcher keeps euid 0 and only the command is dropped to the user.
	cloneOwner(dir)
	for i := range clones {
		sub := filepath.Join(dir, strconv.Itoa(i))
		if err := os.Mkdir(sub, 0o700); err != nil {
			return err
		}
		cloneOwner(sub)
		to := filepath.Join(sub, filepath.Base(clones[i].file))
		// 0600: a configuration file is as likely as not to carry a password.
		if err := os.WriteFile(to, clones[i].data, 0o600); err != nil {
			return err
		}
		cloneOwner(to)
		clones[i].to = to
	}
	return nil
}

// showFile is a file as the session names it: relative to the working
// directory when it is under it.
func showFile(cwd, file string) string {
	if rel, err := filepath.Rel(cwd, file); err == nil && !strings.HasPrefix(rel, "..") {
		return filepath.ToSlash(rel)
	}
	return file
}

// sessionResolver is the served roots of the session's workloads and where a
// path under one is on this machine. What --no-mount left out is not served.
func sessionResolver(srcs []argSource, mp mountPolicy) (roots []string, resolve func(string) (string, bool)) {
	for _, s := range srcs {
		if s.dir != "" {
			for _, p := range s.paths {
				if !mp.leaves(p) {
					roots = append(roots, p)
				}
			}
		}
		for _, m := range s.mounts {
			if !mp.leaves(m.cluster) {
				roots = append(roots, m.cluster)
			}
		}
	}
	resolve = func(token string) (string, bool) {
		v := token
		slash := false
		if len(v) > 1 && strings.HasSuffix(v, "/") {
			v, slash = strings.TrimRight(v, "/"), true
		}
		if mp.leaves(v) {
			return "", false
		}
		for _, s := range srcs {
			if l, _ := s.localPath(v); l != "" {
				if slash {
					l += "/"
				}
				return l, true
			}
		}
		return "", false
	}
	return roots, resolve
}

// resolveHardPaths is the session's half: looks through the files, sets the
// variables, hands the copies over and says the rest. Returns the arguments,
// those naming a copied file repointed at the copy, and the served roots a
// file writes.
func resolveHardPaths(cfg config, args []string, srcs []argSource, unnamedRoots map[string]bool) ([]string, map[string]bool) {
	roots, resolve := sessionResolver(srcs, cfg.mountPolicy)
	if len(roots) == 0 {
		return args, nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return args, nil
	}
	h := &hardScan{
		cwd: cwd, walk: []string{cwd}, roots: roots, resolve: resolve,
		args: args, environ: os.Environ(), lookup: os.LookupEnv,
		drop: cfg.envPolicy.drop, deadline: time.Now().Add(hardScanBudget),
	}
	for _, s := range srcs {
		if s.dir == "" {
			continue
		}
		for _, p := range s.paths {
			if !cfg.mountPolicy.leaves(p) {
				h.walk = append(h.walk, filepath.Join(s.dir, filepath.FromSlash(p)))
			}
		}
	}
	plan := h.plan()
	plan.told = toldWorthSaying(plan.told, unnamedRoots)
	for r := range plan.written {
		plan.written[r] = false
	}
	for _, o := range plan.env {
		for _, p := range o.paths {
			plan.written[servedRootOf(p, roots)] = true
		}
	}
	for _, c := range plan.clones {
		for _, p := range c.paths {
			plan.written[servedRootOf(p, roots)] = true
		}
	}
	for _, t := range plan.told {
		for _, r := range t.roots {
			plan.written[r] = true
		}
	}
	return applyHardPlan(cfg, cwd, args, plan), plan.written
}

// applyHardPlan does what the plan decided and says it, one line per fact.
func applyHardPlan(cfg config, cwd string, args []string, plan hardPlan) []string {
	if plan.partial {
		info("the project is too large to look through entirely for the workload's paths written in its files: part of it was not read")
	}
	if cfg.noRepoint {
		if n := len(plan.env) + len(plan.clones) + len(plan.told); n > 0 {
			info("--no-repoint: %d place(s) where a file writes a workload's mounted path left as written", n)
		}
		return args
	}
	for _, o := range plan.env {
		at := showFile(cwd, o.file) + ":" + strconv.Itoa(o.line)
		if o.isSet {
			if o.already != o.value {
				info("%s names %s through %s: %s is already set, left as it is", at, strings.Join(o.paths, ", "), o.through, o.key)
			}
			continue
		}
		tun.SetCommandEnv(o.key, o.value)
		info("%s names %s through %s: %s is set to %s", at, strings.Join(o.paths, ", "), o.through, o.key, o.value)
	}
	out, copied := args, false
	if err := writeClones(plan.clones); err != nil {
		info("could not write the copy of a configuration file (%v): the command keeps the original, whose paths are the pod's", err)
	} else {
		for _, c := range plan.clones {
			if len(c.args) > 0 && !copied {
				out, copied = append([]string{}, args...), true
			}
			for _, i := range c.args {
				if eq := strings.IndexByte(out[i], '='); strings.HasPrefix(out[i], "-") && eq >= 0 {
					out[i] = out[i][:eq+1] + c.to
				} else {
					out[i] = c.to
				}
			}
			for _, k := range c.env {
				tun.SetCommandEnv(k, c.to)
			}
			info("%s names %s (line %s): your command is given a copy with %s repointed, %s",
				showFile(cwd, c.file), strings.Join(uniq(c.paths), ", "), joinInts(c.lines), plural(len(c.paths), "that path", "those paths"), c.to)
		}
	}
	sayTold(cwd, plan.told)
	return out
}

// toldWorthSaying keeps the lines worth a word: those of a configuration
// file plug reads, always, and those of any other file only for a path that
// nothing else names. A path a variable already carries is as a rule written
// in the code as that variable's default, or in a comment: saying each one,
// every session, would bury the line that matters.
func toldWorthSaying(told []toldUse, unnamedRoots map[string]bool) []toldUse {
	var out []toldUse
	for _, t := range told {
		keep := t.config
		for _, r := range t.roots {
			keep = keep || unnamedRoots[r]
		}
		if keep {
			out = append(out, t)
		}
	}
	return out
}

// sayTold says what is left as written, one line per file and reason.
func sayTold(cwd string, told []toldUse) {
	type group struct {
		file, why string
		lines     []int
		where     []string
	}
	var groups []*group
	for _, t := range told {
		var g *group
		if n := len(groups); n > 0 && groups[n-1].file == t.file && groups[n-1].why == t.why {
			g = groups[n-1]
		} else {
			g = &group{file: t.file, why: t.why}
			groups = append(groups, g)
		}
		g.lines = append(g.lines, t.line)
		for j := range t.paths {
			g.where = append(g.where, t.paths[j]+" (served here at "+t.local[j]+")")
		}
	}
	for i, g := range groups {
		if i == hardToldMax {
			info("and %d more file(s) that write a workload's mounted path", len(groups)-i)
			break
		}
		why := g.why
		if why == "" {
			why = "nothing there names a variable"
		}
		info("%s (line %s) names %s and is left as written: %s; read the path from a variable or an argument, or run under --dockerrun",
			showFile(cwd, g.file), joinInts(g.lines), strings.Join(uniq(g.where), ", "), why)
	}
}

func uniq(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func joinInts(ns []int) string {
	parts := make([]string, len(ns))
	for i, n := range ns {
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, ", ")
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
