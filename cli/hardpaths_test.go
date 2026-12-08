package main

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/softwarity/plug/cli/internal/tunnel"
)

// hardFixture is a project directory, a workload "api" whose share serves
// /etc/tls (tls.crt, tls.key, ca.crt) and whose volume is /data, and the
// environment the scan reads.
type hardFixture struct {
	t     *testing.T
	cwd   string
	share string
	vol   string
	env   map[string]string
	src   argSource
	drop  map[string]bool
	mp    mountPolicy
}

func newHardFixture(t *testing.T) *hardFixture {
	t.Helper()
	f := &hardFixture{t: t, cwd: t.TempDir(), share: t.TempDir(), vol: t.TempDir(), env: map[string]string{}}
	for _, n := range []string{"tls.crt", "tls.key", "ca.crt"} {
		f.put(filepath.Join(f.share, "etc", "tls", n), "pem")
	}
	f.src = argSource{name: "api", dir: f.share, paths: []string{"/etc/tls"},
		mounts: []volumeMount{{cluster: "/data", local: f.vol}}}
	return f
}

func (f *hardFixture) put(path, content string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// write puts a file in the project and returns its path.
func (f *hardFixture) write(rel, content string) string {
	p := filepath.Join(f.cwd, filepath.FromSlash(rel))
	f.put(p, content)
	return p
}

// local is where a pod path is served, as the feature writes it.
func (f *hardFixture) local(cluster string) string {
	if cluster == "/data" || strings.HasPrefix(cluster, "/data/") {
		return filepath.ToSlash(filepath.Join(f.vol, filepath.FromSlash(strings.TrimPrefix(cluster, "/data"))))
	}
	return filepath.ToSlash(filepath.Join(f.share, filepath.FromSlash(cluster)))
}

func (f *hardFixture) scan(args ...string) *hardScan {
	roots, resolve := sessionResolver([]argSource{f.src}, f.mp)
	var environ []string
	for k, v := range f.env {
		environ = append(environ, k+"="+v)
	}
	return &hardScan{
		cwd: f.cwd, walk: []string{f.cwd}, roots: roots, resolve: resolve,
		args: append([]string{"cmd"}, args...), environ: environ, drop: f.drop,
		lookup: func(k string) (string, bool) { v, ok := f.env[k]; return v, ok },
	}
}

func (f *hardFixture) plan(args ...string) hardPlan { return f.scan(args...).plan() }

// envOf is the variables a plan sets, those already set left out.
func envOf(p hardPlan) map[string]string {
	out := map[string]string{}
	for _, o := range p.env {
		if !o.isSet {
			out[o.key] = o.value
		}
	}
	return out
}

func wantEnv(t *testing.T, p hardPlan, want map[string]string) {
	t.Helper()
	if got := envOf(p); !reflect.DeepEqual(got, want) {
		t.Fatalf("variables:\n got %v\nwant %v\ntold %+v", got, want, p.told)
	}
}

func wantNothingElse(t *testing.T, p hardPlan) {
	t.Helper()
	if len(p.told) != 0 || len(p.clones) != 0 {
		t.Fatalf("expected only variables: told %+v clones %+v", p.told, p.clones)
	}
}

func wantTold(t *testing.T, p hardPlan, file string, line int, whyHas string) {
	t.Helper()
	for _, u := range p.told {
		if filepath.Base(u.file) == file && u.line == line && strings.Contains(u.why, whyHas) {
			return
		}
	}
	t.Fatalf("no line said for %s:%d (%q) in %+v; variables %v", file, line, whyHas, p.told, envOf(p))
}

// A served path is found where a path starts, and nowhere else.
func TestFindPathSpans(t *testing.T) {
	f := newHardFixture(t)
	roots, resolve := sessionResolver([]argSource{f.src}, mountPolicy{})
	for _, c := range []struct {
		line string
		want []string
	}{
		{"/etc/tls/tls.crt", []string{"/etc/tls/tls.crt"}},
		{`cert: "/etc/tls/tls.crt"`, []string{"/etc/tls/tls.crt"}},
		{`cert='/etc/tls/tls.crt'`, []string{"/etc/tls/tls.crt"}},
		{"cert=/etc/tls/tls.crt", []string{"/etc/tls/tls.crt"}},
		{"ssl_certificate /etc/tls/tls.crt;", []string{"/etc/tls/tls.crt"}},
		{"key-store: file:/etc/tls/tls.key", []string{"/etc/tls/tls.key"}},
		{"${TLS:/etc/tls/tls.crt}", []string{"/etc/tls/tls.crt"}},
		{"${TLS:-/etc/tls/tls.crt}", []string{"/etc/tls/tls.crt"}},
		{"cert /etc/tls/tls.crt key /etc/tls/tls.key", []string{"/etc/tls/tls.crt", "/etc/tls/tls.key"}},
		{"jdbc:postgresql://db/app?sslrootcert=/etc/tls/ca.crt&ssl=true", []string{"/etc/tls/ca.crt"}},
		{"the directory /etc/tls.", []string{"/etc/tls"}},
		{"dir: /etc/tls/", []string{"/etc/tls/"}},
		{"include /etc/tls/*.crt", []string{"/etc/tls/"}},
		{"store: /data", []string{"/data"}},
		{"store: /data/uploads/a.bin", []string{"/data/uploads/a.bin"}},
		// Not a path of the workload.
		{"https://host/etc/tls/tls.crt", nil},
		{"http://etc/tls/tls.crt", nil},
		{"/etc/tlsx/tls.crt", nil},
		{"/etc/tls-old", nil},
		{"/database/x", nil},
		{"./etc/tls/tls.crt", nil},
		{"../etc/tls/tls.crt", nil},
		{"${HOME}/etc/tls/tls.crt", nil},
		{"$ROOT/etc/tls/tls.crt", nil},
		{"C:/etc/tls/tls.crt", nil},
		{"/opt/etc/tls/tls.crt", nil},
		{"~/etc/tls/tls.crt", nil},
		{"--flag-/etc/tls/tls.crt", nil},
		// Under a served root, and not in the share: left alone.
		{"/etc/tls/absent.pem", nil},
	} {
		var got []string
		for _, s := range findPathSpans(c.line, roots, resolve) {
			got = append(got, s.cluster)
			if c.line[s.start:s.end] != s.cluster {
				t.Errorf("%q: span %d:%d is %q, not %q", c.line, s.start, s.end, c.line[s.start:s.end], s.cluster)
			}
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q: got %v, want %v", c.line, got, c.want)
		}
	}
}

// What a span is replaced with: the share for a file, the mount for a volume,
// a trailing slash kept.
func TestRepointSpans(t *testing.T) {
	f := newHardFixture(t)
	roots, resolve := sessionResolver([]argSource{f.src}, mountPolicy{})
	for line, want := range map[string]string{
		"a /etc/tls/tls.crt b /data/x c": "a " + f.local("/etc/tls/tls.crt") + " b " + f.local("/data/x") + " c",
		"file:/etc/tls/tls.key":          "file:" + f.local("/etc/tls/tls.key"),
		"/etc/tls/*.crt":                 f.local("/etc/tls") + "/*.crt",
		"nothing here":                   "nothing here",
	} {
		if got := repointSpans(line, findPathSpans(line, roots, resolve)); got != want {
			t.Errorf("%q:\n got %q\nwant %q", line, got, want)
		}
	}
}

// --no-mount=/etc/tls/tls.key: what was left out is not a served path.
func TestHardPathsLeaveWhatNoMountLeftOut(t *testing.T) {
	f := newHardFixture(t)
	f.mp = parseNoMount("/etc/tls/tls.key")
	f.write(".env", "CERT=/etc/tls/tls.crt\nKEY=/etc/tls/tls.key\n")
	p := f.plan()
	wantEnv(t, p, map[string]string{"CERT": f.local("/etc/tls/tls.crt")})
	wantNothingElse(t, p)

	f.mp = parseNoMount("")
	if p := f.plan(); len(p.env)+len(p.told) != 0 {
		t.Fatalf("a bare --no-mount serves nothing: %+v", p)
	}
}

// Step 1: the file names a variable beside its default, in any file.
func TestPlaceholderSetsTheVariableTheFileNames(t *testing.T) {
	for name, c := range map[string]struct {
		file, content string
		want          map[string]string
	}{
		"spring form in yaml": {"src/main/resources/application.yml", "server:\n  ssl:\n    certificate: ${TLS_CERT:/etc/tls/tls.crt}\n",
			map[string]string{"TLS_CERT": "/etc/tls/tls.crt"}},
		"shell form in a template": {"conf/nginx.conf.template", "ssl_certificate ${TLS_CERT:-/etc/tls/tls.crt};\n",
			map[string]string{"TLS_CERT": "/etc/tls/tls.crt"}},
		"in source code": {"src/config.ts", "export const cert = '${TLS_CERT:-/etc/tls/tls.crt}'\n",
			map[string]string{"TLS_CERT": "/etc/tls/tls.crt"}},
		"a property name": {"config/app.properties", "cert=${tls.ca-file:/etc/tls/ca.crt}\n",
			map[string]string{"TLS_CA_FILE": "/etc/tls/ca.crt"}},
		"two on a line": {"app.conf", "pair ${C:/etc/tls/tls.crt} ${K:/etc/tls/tls.key}\n",
			map[string]string{"C": "/etc/tls/tls.crt", "K": "/etc/tls/tls.key"}},
		"file: prefix": {"app.conf", "store ${KS:file:/etc/tls/tls.key}\n",
			map[string]string{"KS": "file:/etc/tls/tls.key"}},
		"a volume": {"app.conf", "data ${DATA_DIR:/data/uploads}\n",
			map[string]string{"DATA_DIR": "/data/uploads"}},
		"a longer default": {"app.conf", "url ${DB:jdbc:postgresql://db/app?sslrootcert=/etc/tls/ca.crt}\n",
			map[string]string{"DB": "jdbc:postgresql://db/app?sslrootcert=/etc/tls/ca.crt"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newHardFixture(t)
			f.write(c.file, c.content)
			want := map[string]string{}
			for k, v := range c.want {
				roots, resolve := sessionResolver([]argSource{f.src}, mountPolicy{})
				want[k] = repointSpans(v, findPathSpans(v, roots, resolve))
				if want[k] == v {
					t.Fatalf("the expectation %q names no served path", v)
				}
			}
			p := f.plan()
			wantEnv(t, p, want)
			wantNothingElse(t, p)
		})
	}
}

// A variable that is already set is never replaced: the workload's, or the
// developer's own.
func TestAVariableAlreadySetIsLeft(t *testing.T) {
	f := newHardFixture(t)
	f.env["TLS_CERT"] = "/home/me/dev.crt"
	f.write("app.conf", "cert ${TLS_CERT:/etc/tls/tls.crt}\n")
	p := f.plan()
	wantEnv(t, p, map[string]string{})
	if len(p.env) != 1 || !p.env[0].isSet || p.env[0].already != "/home/me/dev.crt" {
		t.Fatalf("the override should be recorded as already set: %+v", p.env)
	}
	done := captureStderr(t)
	applyHardPlan(config{}, f.cwd, []string{"cmd"}, p)
	if said := done(); !strings.Contains(said, "app.conf:1") || !strings.Contains(said, "TLS_CERT is already set, left as it is") {
		t.Fatalf("not said: %s", said)
	}
	if v, ok := os.LookupEnv("TLS_CERT"); ok {
		t.Fatalf("TLS_CERT was set on the process: %q", v)
	}

	// Already at the share (the workload's variable, repointed): nothing to say.
	f.env["TLS_CERT"] = f.local("/etc/tls/tls.crt")
	done = captureStderr(t)
	applyHardPlan(config{}, f.cwd, []string{"cmd"}, f.plan())
	if said := done(); said != "" {
		t.Fatalf("said something for a variable that already names the share: %s", said)
	}
}

// --no-env KEY keeps the caller's value for KEY: it is not set here either.
func TestHardPathsRespectNoEnv(t *testing.T) {
	f := newHardFixture(t)
	f.drop = map[string]bool{"TLS_CERT": true}
	f.write("app.conf", "cert ${TLS_CERT:/etc/tls/tls.crt}\nkey ${TLS_KEY:/etc/tls/tls.key}\n")
	wantEnv(t, f.plan(), map[string]string{"TLS_KEY": f.local("/etc/tls/tls.key")})
}

// Step 1 too: a .env line. The variable is set before the command starts,
// and a dotenv loader does not replace a variable that is set.
func TestDotenvLineSetsItsVariable(t *testing.T) {
	f := newHardFixture(t)
	f.write(".env", strings.Join([]string{
		"PORT=3000",
		"TLS_CERT=/etc/tls/tls.crt",
		`TLS_KEY="/etc/tls/tls.key"`,
		"export TLS_CA='/etc/tls/ca.crt'",
		"UPLOADS = /data/uploads   # where files land",
		"DB_URL=postgres://db/app?sslrootcert=/etc/tls/ca.crt",
		"# OLD=/etc/tls/tls.crt",
		"",
	}, "\n"))
	f.write(".env.production", "PROD_CERT=/etc/tls/tls.crt\n")
	p := f.plan()
	wantEnv(t, p, map[string]string{
		"TLS_CERT":  f.local("/etc/tls/tls.crt"),
		"TLS_KEY":   f.local("/etc/tls/tls.key"),
		"TLS_CA":    f.local("/etc/tls/ca.crt"),
		"UPLOADS":   f.local("/data/uploads"),
		"DB_URL":    "postgres://db/app?sslrootcert=" + f.local("/etc/tls/ca.crt"),
		"PROD_CERT": f.local("/etc/tls/tls.crt"),
	})
	wantNothingElse(t, p)
}

// Step 2, Spring Boot: the variable is built from the key.
func TestSpringYamlKeyBecomesAVariable(t *testing.T) {
	f := newHardFixture(t)
	f.write("src/main/resources/application.yml", strings.Join([]string{
		"# the service",                     // 1
		"server:",                           // 2
		"  port: 8443",                      // 3
		"  ssl:",                            // 4
		"    certificate: /etc/tls/tls.crt", // 5
		`    certificate-private-key: "/etc/tls/tls.key"  # the key`, // 6
		"    trust-certificate: 'file:/etc/tls/ca.crt'",              // 7
		"",
		"app.storage:",       // 9
		"  dir: /data/files", // 10
		"spring.datasource.url: jdbc:postgresql://db/app?sslrootcert=/etc/tls/ca.crt", // 11
		`"quoted.key": /etc/tls/tls.crt`,                                              // 12
		"",
	}, "\n"))
	p := f.plan()
	wantEnv(t, p, map[string]string{
		"SERVER_SSL_CERTIFICATE":             f.local("/etc/tls/tls.crt"),
		"SERVER_SSL_CERTIFICATE_PRIVATE_KEY": f.local("/etc/tls/tls.key"),
		"SERVER_SSL_TRUST_CERTIFICATE":       "file:" + f.local("/etc/tls/ca.crt"),
		"APP_STORAGE_DIR":                    f.local("/data/files"),
		"SPRING_DATASOURCE_URL":              "jdbc:postgresql://db/app?sslrootcert=" + f.local("/etc/tls/ca.crt"),
		"QUOTED_KEY":                         f.local("/etc/tls/tls.crt"),
	})
	wantNothingElse(t, p)
	for _, o := range p.env {
		if o.key == "SERVER_SSL_CERTIFICATE" && (o.line != 5 || o.through != "server.ssl.certificate (Spring Boot)") {
			t.Fatalf("where it came from: %+v", o)
		}
	}
}

// What the YAML reader is not sure of is said, never guessed.
func TestSpringYamlFormsThatAreOnlySaid(t *testing.T) {
	f := newHardFixture(t)
	f.write("application.yml", strings.Join([]string{
		"app:",                                 // 1
		"  certs:",                             // 2
		"    - /etc/tls/tls.crt",               // 3
		"  servers:",                           // 4
		"    - name: a",                        // 5
		"      cert: /etc/tls/tls.crt",         // 6
		"  script: |",                          // 7
		"    cert: /etc/tls/tls.crt",           // 8
		"  flow: {cert: /etc/tls/tls.crt}",     // 9
		"  inline: [/etc/tls/tls.crt]",         // 10
		"  escaped: \"a\\n /etc/tls/tls.crt\"", // 11
		"  ok: /etc/tls/ca.crt",                // 13
		"\ttabbed: /etc/tls/tls.crt",           // 12
		"",
	}, "\n"))
	p := f.plan()
	wantEnv(t, p, map[string]string{"APP_OK": f.local("/etc/tls/ca.crt")})
	wantTold(t, p, "application.yml", 3, "list")
	wantTold(t, p, "application.yml", 6, "list")
	wantTold(t, p, "application.yml", 8, "block of text")
	wantTold(t, p, "application.yml", 9, "plain scalar")
	wantTold(t, p, "application.yml", 10, "plain scalar")
	wantTold(t, p, "application.yml", 11, "plain scalar")
	wantTold(t, p, "application.yml", 13, "plain key")
	if len(p.told) != 7 {
		t.Fatalf("7 lines to say, got %d: %+v", len(p.told), p.told)
	}
}

// A profile's paths count only when the profile runs: by its file's name, or
// by the document's own on-profile.
func TestSpringProfiles(t *testing.T) {
	f := newHardFixture(t)
	f.write("application.yml", strings.Join([]string{
		"app:",                     // 1
		"  cert: /etc/tls/tls.crt", // 2
		"---",                      // 3
		"spring:",                  // 4
		"  config:",                // 5
		"    activate:",            // 6
		"      on-profile: prod",   // 7
		"app:",                     // 8
		"  key: /etc/tls/tls.key",  // 9
		"---",                      // 10
		"spring.profiles: dev",     // 11
		"app:",                     // 12
		"  cert: /data/dev.crt",    // 13
		"",
	}, "\n"))
	f.write("application-prod.properties", "app.ca=/etc/tls/ca.crt\n")
	f.write("application-staging.yaml", "app:\n  ca: /data/staging-ca.crt\n")

	p := f.plan()
	wantEnv(t, p, map[string]string{"APP_CERT": f.local("/etc/tls/tls.crt")})
	wantTold(t, p, "application.yml", 9, "profile prod is not active")
	wantTold(t, p, "application.yml", 13, "profile dev is not active")
	wantTold(t, p, "application-prod.properties", 1, "profile prod is not active")
	wantTold(t, p, "application-staging.yaml", 2, "profile staging is not active")

	// By the variable, as the workload's environment gives it.
	f.env["SPRING_PROFILES_ACTIVE"] = "eu, prod"
	p = f.plan()
	wantEnv(t, p, map[string]string{
		"APP_CERT": f.local("/etc/tls/tls.crt"),
		"APP_KEY":  f.local("/etc/tls/tls.key"),
		"APP_CA":   f.local("/etc/tls/ca.crt"),
	})

	// By the command's own option, either spelling; and the profile's value
	// for a key wins over the plain file's.
	delete(f.env, "SPRING_PROFILES_ACTIVE")
	for _, opt := range []string{"--spring.profiles.active=dev", "-Dspring.profiles.active=dev"} {
		wantEnv(t, f.plan("java", opt), map[string]string{"APP_CERT": f.local("/data/dev.crt")})
	}
	wantEnv(t, f.plan("--spring.profiles.active=staging"), map[string]string{
		"APP_CERT": f.local("/etc/tls/tls.crt"),
		"APP_CA":   f.local("/data/staging-ca.crt"),
	})
}

// .properties: the same keys, the three ways to write a line.
func TestSpringProperties(t *testing.T) {
	f := newHardFixture(t)
	f.write("src/main/resources/application.properties", strings.Join([]string{
		"# comment /etc/tls/tls.crt",                   // 1
		"server.ssl.certificate=/etc/tls/tls.crt",      // 2
		"server.ssl.key-store = file:/etc/tls/tls.key", // 3
		"app.ca: /etc/tls/ca.crt",                      // 4
		"app.long=first \\",                            // 5
		"  /etc/tls/tls.crt",                           // 6
		"app.list[0]=/etc/tls/tls.crt",                 // 7
		"! other comment /etc/tls/tls.crt",             // 8
		"",
	}, "\n"))
	p := f.plan()
	wantEnv(t, p, map[string]string{
		"SERVER_SSL_CERTIFICATE": f.local("/etc/tls/tls.crt"),
		"SERVER_SSL_KEY_STORE":   "file:" + f.local("/etc/tls/tls.key"),
		"APP_CA":                 f.local("/etc/tls/ca.crt"),
	})
	wantTold(t, p, "application.properties", 6, "plain key")
	wantTold(t, p, "application.properties", 7, "plain key")
}

// Quarkus and Micronaut, told by the build file: one variable per key, the
// dash an underscore.
func TestQuarkusAndMicronautNames(t *testing.T) {
	for flavor, build := range map[string][2]string{
		"Quarkus":   {"pom.xml", "<groupId>io.quarkus.platform</groupId>"},
		"Micronaut": {"build.gradle.kts", `id("io.micronaut.application") version "4.0.0"`},
	} {
		t.Run(flavor, func(t *testing.T) {
			f := newHardFixture(t)
			f.write(build[0], build[1])
			f.write("src/main/resources/application.properties", "app.tls.key-store=/etc/tls/tls.key\n")
			f.write("src/main/resources/application.yml", "app:\n  tls:\n    trust-store: /etc/tls/ca.crt\n")
			p := f.plan()
			wantEnv(t, p, map[string]string{
				"APP_TLS_KEY_STORE":   f.local("/etc/tls/tls.key"),
				"APP_TLS_TRUST_STORE": f.local("/etc/tls/ca.crt"),
			})
			wantNothingElse(t, p)
			if !strings.Contains(p.env[0].through, flavor) {
				t.Fatalf("the framework is not named: %+v", p.env[0])
			}
		})
	}
}

func TestQuarkusAndMicronautProfiles(t *testing.T) {
	for _, c := range []struct{ build, variable, option string }{
		{"io.quarkus", "QUARKUS_PROFILE", "-Dquarkus.profile=prod"},
		{"io.micronaut", "MICRONAUT_ENVIRONMENTS", "-Dmicronaut.environments=prod"},
	} {
		f := newHardFixture(t)
		f.write("pom.xml", c.build)
		f.write("application-prod.properties", "app.ca=/etc/tls/ca.crt\n")
		wantTold(t, f.plan(), "application-prod.properties", 1, "not active")
		wantEnv(t, f.plan(c.option), map[string]string{"APP_CA": f.local("/etc/tls/ca.crt")})
		f.env[c.variable] = "prod"
		wantEnv(t, f.plan(), map[string]string{"APP_CA": f.local("/etc/tls/ca.crt")})
	}
}

// Step 2, .NET: Section__Key, an array's index between, and the environment
// of an appsettings.<Environment>.json.
func TestDotnetAppsettings(t *testing.T) {
	f := newHardFixture(t)
	f.write("appsettings.json", strings.Join([]string{
		"{",                     // 1
		`  "Kestrel": {`,        // 2
		`    "Certificates": {`, // 3
		`      "Default": { "Path": "/etc/tls/tls.crt", "KeyPath": "/etc/tls/tls.key" }`, // 4
		"    }",                     // 5
		"  },",                      // 6
		`  "Stores": [`,             // 7
		`    { "Dir": "/data/a" },`, // 8
		`    { "Dir": "/data/b" }`,  // 9
		"  ],",                      // 10
		`  "ConnectionStrings": { "Db": "Host=db;Root Certificate=/etc/tls/ca.crt" },`, // 11
		`  "Port": 8443`, // 12
		"}",
	}, "\n"))
	f.write("appsettings.Development.json", `{ "Tls": { "Ca": "/etc/tls/ca.crt" } }`)
	p := f.plan()
	want := map[string]string{
		"Kestrel__Certificates__Default__Path":    f.local("/etc/tls/tls.crt"),
		"Kestrel__Certificates__Default__KeyPath": f.local("/etc/tls/tls.key"),
		"Stores__0__Dir":                          f.local("/data/a"),
		"Stores__1__Dir":                          f.local("/data/b"),
		"ConnectionStrings__Db":                   "Host=db;Root Certificate=" + f.local("/etc/tls/ca.crt"),
	}
	wantEnv(t, p, want)
	wantTold(t, p, "appsettings.Development.json", 1, "environment Development is not the active one")

	for _, k := range []string{"ASPNETCORE_ENVIRONMENT", "DOTNET_ENVIRONMENT"} {
		f.env = map[string]string{k: "development"}
		want["Tls__Ca"] = f.local("/etc/tls/ca.crt")
		p = f.plan()
		wantEnv(t, p, want)
		wantNothingElse(t, p)
	}
	f.env = map[string]string{}
	wantEnv(t, f.plan("dotnet", "run", "--environment=Development"), want)
}

// The default environment is Production; a file the decoder refuses is said.
func TestDotnetProductionAndUnreadable(t *testing.T) {
	f := newHardFixture(t)
	f.write("appsettings.Production.json", `{ "Tls": { "Ca": "/etc/tls/ca.crt" } }`)
	wantEnv(t, f.plan(), map[string]string{"Tls__Ca": f.local("/etc/tls/ca.crt")})

	g := newHardFixture(t)
	g.write("appsettings.json", "{\n  // the certificate\n  \"Cert\": \"/etc/tls/tls.crt\"\n}\n")
	p := g.plan()
	wantEnv(t, p, map[string]string{})
	wantTold(t, p, "appsettings.json", 3, "string value")
}

// Step 3: a configuration file the command names gets a copy, in a temporary
// directory, and the original is not touched.
func TestDeclaredConfigIsCloned(t *testing.T) {
	conf := "server {\r\n  ssl_certificate /etc/tls/tls.crt;\n  ssl_certificate_key /etc/tls/tls.key;\n  root /srv/www;\n  # ssl_trusted /etc/tls/ca.crt;\n}\n"
	for name, args := range map[string]func(abs string) []string{
		"separate value": func(string) []string { return []string{"-c", "conf/nginx.conf"} },
		"option=value":   func(string) []string { return []string{"--config=conf/nginx.conf", "-v"} },
		"absolute":       func(abs string) []string { return []string{"-c", abs} },
		"-Dkey=value":    func(abs string) []string { return []string{"-Dconf=" + abs} },
		"named twice":    func(abs string) []string { return []string{"conf/nginx.conf", "--check=" + abs} },
	} {
		t.Run(name, func(t *testing.T) {
			t.Cleanup(removeConfigClones)
			f := newHardFixture(t)
			abs := f.write("conf/nginx.conf", conf)
			in := append([]string{"cmd"}, args(abs)...)
			p := f.plan(in[1:]...)
			if len(p.clones) != 1 || len(p.env) != 0 || len(p.told) != 0 {
				t.Fatalf("one copy and nothing else: %+v", p)
			}
			if !reflect.DeepEqual(p.clones[0].lines, []int{2, 3}) {
				t.Fatalf("lines: %v", p.clones[0].lines)
			}
			done := captureStderr(t)
			out := applyHardPlan(config{}, f.cwd, in, p)
			said := done()
			to := ""
			for i, a := range out {
				was := in[i]
				switch {
				case a == was:
				case strings.HasPrefix(was, "-"):
					lead := was[:strings.IndexByte(was, '=')+1]
					if !strings.HasPrefix(a, lead) {
						t.Fatalf("option lost: %q → %q", was, a)
					}
					to = strings.TrimPrefix(a, lead)
				default:
					to = a
				}
			}
			if to == "" || strings.HasPrefix(to, f.cwd) || filepath.Base(to) != "nginx.conf" {
				t.Fatalf("no copy outside the project in %v", out)
			}
			for i, a := range in {
				if strings.Contains(a, "nginx.conf") && out[i] == a {
					t.Fatalf("argument %d still names the original: %v", i, out)
				}
			}
			got, err := os.ReadFile(to)
			if err != nil {
				t.Fatal(err)
			}
			want := "server {\r\n  ssl_certificate " + f.local("/etc/tls/tls.crt") + ";\n  ssl_certificate_key " + f.local("/etc/tls/tls.key") +
				";\n  root /srv/www;\n  # ssl_trusted /etc/tls/ca.crt;\n}\n"
			if string(got) != want {
				t.Fatalf("copy:\n got %q\nwant %q", got, want)
			}
			if orig, _ := os.ReadFile(abs); string(orig) != conf {
				t.Fatalf("the original was written: %q", orig)
			}
			if runtime.GOOS != "windows" {
				if st, _ := os.Stat(to); st.Mode().Perm() != 0o600 {
					t.Fatalf("mode %v", st.Mode())
				}
			}
			if !strings.Contains(said, "conf/nginx.conf names /etc/tls/tls.crt, /etc/tls/tls.key (line 2, 3)") || !strings.Contains(said, to) {
				t.Fatalf("not said: %s", said)
			}
			if &in[0] == &out[0] {
				t.Fatal("the caller's arguments were written in place")
			}
			removeConfigClones()
			if fileExists(to) || fileExists(filepath.Dir(filepath.Dir(to))) {
				t.Fatalf("the copy outlives the session: %s", to)
			}
		})
	}
}

// Named by a variable: the variable is repointed at the copy.
func TestConfigDeclaredByAVariableIsCloned(t *testing.T) {
	t.Cleanup(removeConfigClones)
	f := newHardFixture(t)
	abs := f.write("etc/app.toml", "cert = \"/etc/tls/tls.crt\"\n")
	f.env["APP_CONFIG"] = abs
	t.Setenv("APP_CONFIG", abs)
	p := f.plan()
	if len(p.clones) != 1 || !reflect.DeepEqual(p.clones[0].env, []string{"APP_CONFIG"}) {
		t.Fatalf("clones: %+v", p.clones)
	}
	captureStderr(t)
	applyHardPlan(config{}, f.cwd, []string{"cmd"}, p)
	to := os.Getenv("APP_CONFIG")
	got, err := os.ReadFile(to)
	if err != nil || to == abs {
		t.Fatalf("APP_CONFIG=%q: %v", to, err)
	}
	if want := "cert = \"" + f.local("/etc/tls/tls.crt") + "\"\n"; string(got) != want {
		t.Fatalf("copy %q, want %q", got, want)
	}
}

// Two declared files of the same name do not share a copy.
func TestTwoDeclaredFilesOfTheSameName(t *testing.T) {
	t.Cleanup(removeConfigClones)
	f := newHardFixture(t)
	f.write("a/app.conf", "cert /etc/tls/tls.crt\n")
	f.write("b/app.conf", "key /etc/tls/tls.key\n")
	in := []string{"cmd", "a/app.conf", "b/app.conf"}
	captureStderr(t)
	out := applyHardPlan(config{}, f.cwd, in, f.plan(in[1:]...))
	if out[1] == out[2] || out[1] == in[1] || out[2] == in[2] {
		t.Fatalf("copies: %v", out)
	}
	a, _ := os.ReadFile(out[1])
	b, _ := os.ReadFile(out[2])
	if !strings.HasPrefix(string(a), "cert ") || !strings.HasPrefix(string(b), "key ") {
		t.Fatalf("mixed up: %q %q", a, b)
	}
}

// The order of the steps holds inside a declared file: a variable it names
// is set, a framework's key is overridden, and only what is left makes a copy.
func TestDeclaredFileStillPrefersVariables(t *testing.T) {
	t.Cleanup(removeConfigClones)
	f := newHardFixture(t)
	f.write("app.conf", "cert ${TLS_CERT:/etc/tls/tls.crt}\n")
	f.write("config/application.yml", "app:\n  key: /etc/tls/tls.key\n")
	p := f.plan("-c", "app.conf", "--spring.config.location=config/application.yml")
	wantEnv(t, p, map[string]string{"TLS_CERT": f.local("/etc/tls/tls.crt"), "APP_KEY": f.local("/etc/tls/tls.key")})
	wantNothingElse(t, p)

	f.write("app.conf", "cert ${TLS_CERT:/etc/tls/tls.crt}\nkey /etc/tls/tls.key\n")
	p = f.plan("-c", "app.conf")
	wantEnv(t, p, map[string]string{"TLS_CERT": f.local("/etc/tls/tls.crt"), "APP_KEY": f.local("/etc/tls/tls.key")})
	if len(p.clones) != 1 || !reflect.DeepEqual(p.clones[0].lines, []int{2}) {
		t.Fatalf("only line 2 goes to the copy: %+v", p.clones)
	}
	if !strings.Contains(string(p.clones[0].data), "cert ${TLS_CERT:/etc/tls/tls.crt}\nkey "+f.local("/etc/tls/tls.key")) {
		t.Fatalf("copy: %q", p.clones[0].data)
	}
}

// Source code is never copied, even named on the command line: its imports
// are relative to where it is. It is said.
func TestSourceCodeIsOnlySaid(t *testing.T) {
	f := newHardFixture(t)
	f.write("server.js", "const fs = require('fs')\nconst cert = fs.readFileSync('/etc/tls/tls.crt')\n// see /etc/tls/tls.key\n")
	f.write("config.js", "module.exports = { ca: '/etc/tls/ca.crt' }\n")
	f.write("settings.json", `{"cert": "/etc/tls/tls.crt"}`)
	p := f.plan("server.js")
	if len(p.env)+len(p.clones) != 0 {
		t.Fatalf("nothing to do: %+v", p)
	}
	wantTold(t, p, "server.js", 2, "")
	wantTold(t, p, "config.js", 1, "")
	wantTold(t, p, "settings.json", 1, "")
	if len(p.told) != 3 {
		t.Fatalf("told: %+v", p.told)
	}
	done := captureStderr(t)
	sayTold(f.cwd, p.told)
	said := done()
	want := "server.js (line 2) names /etc/tls/tls.crt (served here at " + f.local("/etc/tls/tls.crt") + ") and is left as written: nothing there names a variable"
	if !strings.Contains(filepath.ToSlash(said), want) {
		t.Fatalf("missing %q in:\n%s", want, said)
	}
}

// What is not the process's configuration is not read at all.
func TestFilesTheScanSkips(t *testing.T) {
	f := newHardFixture(t)
	line := "cert: /etc/tls/tls.crt\n"
	for _, rel := range []string{
		"node_modules/lib/config.yml", ".git/config", "target/classes/application.yml", "build/app.conf",
		"dist/app.conf", "vendor/x/app.conf", "bin/Debug/appsettings.json", "obj/app.conf", ".venv/x.cfg",
		"src/test/resources/application.yml",
		"Dockerfile", "Dockerfile.dev", "api.dockerfile", "Containerfile", "docker-compose.yml",
		"docker-compose.override.yaml", "compose.yaml", "README.md", "notes.txt", "docs/guide.adoc",
		"app.log", "package-lock.json", "yarn.lock",
	} {
		f.write(rel, line)
	}
	f.write("deploy/deployment.yaml", "apiVersion: apps/v1\nkind: Deployment\nspec:\n  mountPath: /etc/tls\n")
	f.write("chart/templates/secret.yaml", "{{- if .Values.tls }}\napiVersion: v1\nkind: Secret\n# /etc/tls/tls.crt\npath: /etc/tls/tls.crt\n{{- end }}\n")
	f.write("binary.conf", "cert /etc/tls/tls.crt\x00\x01")
	f.write("huge.conf", line+strings.Repeat("x", hardScanMaxSize))
	f.write("empty.conf", "")
	if p := f.plan(); len(p.env)+len(p.clones)+len(p.told) != 0 || len(p.written) != 0 {
		t.Fatalf("nothing should be read: %+v", p)
	}
	// And the one beside them is.
	f.write("src/main/resources/application.yml", line)
	wantEnv(t, f.plan(), map[string]string{"CERT": f.local("/etc/tls/tls.crt")})
}

// A manifest the command NAMES is its configuration.
func TestADeclaredManifestIsRead(t *testing.T) {
	t.Cleanup(removeConfigClones)
	f := newHardFixture(t)
	f.write("k.yaml", "apiVersion: v1\nkind: Config\ncert: /etc/tls/tls.crt\n")
	if p := f.plan("--kubeconfig=k.yaml"); len(p.clones) != 1 {
		t.Fatalf("clones: %+v", p)
	}
}

// The walk is bounded: it stops and says so.
func TestTheWalkIsBounded(t *testing.T) {
	f := newHardFixture(t)
	for _, n := range []string{"a", "b", "c", "d", "e", "f"} {
		f.write("conf/"+n+".conf", "x\n")
	}
	h := f.scan()
	h.maxFiles = 3
	p := h.plan()
	if !p.partial {
		t.Fatal("the bound was not reported")
	}
	done := captureStderr(t)
	applyHardPlan(config{}, f.cwd, []string{"cmd"}, p)
	if said := done(); !strings.Contains(said, "too large to look through entirely") {
		t.Fatalf("not said: %s", said)
	}
	if p := f.plan(); p.partial {
		t.Fatal("a small project is read whole")
	}
}

// The workload's own mounted files are looked through too: a ConfigMap that
// carries the application's configuration, with a Kubernetes mount's `..data`
// twin left alone.
func TestTheSharesOwnFilesAreRead(t *testing.T) {
	f := newHardFixture(t)
	conf := filepath.Join(f.share, "config")
	f.put(filepath.Join(conf, "application.yml"), "app:\n  cert: /etc/tls/tls.crt\n")
	f.put(filepath.Join(conf, "..data", "application.yml"), "app:\n  twin: /etc/tls/tls.crt\n")
	f.put(filepath.Join(conf, "..2026_01_01", "application.yml"), "app:\n  twin2: /etc/tls/tls.crt\n")
	f.src.paths = append(f.src.paths, "/config")
	h := f.scan()
	h.walk = append(h.walk, conf, filepath.Join(f.share, "etc", "tls"))
	p := h.plan()
	wantEnv(t, p, map[string]string{"APP_CERT": f.local("/etc/tls/tls.crt")})
	wantNothingElse(t, p)
}

// --no-repoint leaves everything as written, and counts it.
func TestNoRepointLeavesTheFiles(t *testing.T) {
	f := newHardFixture(t)
	f.write(".env", "CERT=/etc/tls/tls.crt\n")
	f.write("app.conf", "key /etc/tls/tls.key\n")
	in := []string{"cmd", "-c", "app.conf"}
	done := captureStderr(t)
	out := applyHardPlan(config{noRepoint: true}, f.cwd, in, f.plan(in[1:]...))
	said := done()
	if !reflect.DeepEqual(out, in) || !strings.Contains(said, "--no-repoint: 2 place(s)") {
		t.Fatalf("out %v said %s", out, said)
	}
	if _, ok := os.LookupEnv("CERT"); ok {
		t.Fatal("CERT was set under --no-repoint")
	}
}

// A long list of files is cut short.
func TestSayToldIsCutShort(t *testing.T) {
	f := newHardFixture(t)
	for i := 0; i < hardToldMax+3; i++ {
		f.write("src/f"+string(rune('a'+i))+".js", "x('/etc/tls/tls.crt')\ny('/etc/tls/tls.key')\n")
	}
	p := f.plan()
	done := captureStderr(t)
	sayTold(f.cwd, p.told)
	said := done()
	if n := strings.Count(said, "is left as written"); n != hardToldMax {
		t.Fatalf("%d lines, want %d:\n%s", n, hardToldMax, said)
	}
	if !strings.Contains(said, "(line 1, 2)") || !strings.Contains(said, "and 3 more file(s)") {
		t.Fatalf("not grouped or not cut:\n%s", said)
	}
}

// A line in source code is said only for a path nothing else names: a path
// a variable carries is, in the code, that variable's default.
func TestToldWorthSaying(t *testing.T) {
	told := []toldUse{
		{file: "a.js", roots: []string{"/etc/tls"}},
		{file: "b.js", roots: []string{"/data"}},
		{file: "application.yml", roots: []string{"/etc/tls"}, config: true, why: "list"},
	}
	got := toldWorthSaying(told, map[string]bool{"/data": true})
	if len(got) != 2 || got[0].file != "b.js" || got[1].file != "application.yml" {
		t.Fatalf("kept %+v", got)
	}
}

// hardSession records the fixture's workload as a session has it, and runs
// in the project directory.
func hardSession(t *testing.T, f *hardFixture, envVars ...string) config {
	t.Helper()
	t.Chdir(f.cwd)
	recordLiveFiles("api", f.share, f.src.paths)
	recordEnvPaths("api", envVars)
	saved := autoMounts["api"]
	a := saved
	a.mounts = f.src.mounts
	autoMounts["api"] = a
	t.Cleanup(func() {
		forgetProjectedFiles()
		removeConfigClones()
		recordEnvPaths("api", nil)
		autoMounts["api"] = saved
	})
	return config{exposes: []tunnel.ExposeSpec{{Name: "api", ClusterPort: "443", LocalPort: "3000"}}}
}

// unsetAfter leaves the process environment as it was for the next test.
func unsetAfter(t *testing.T, keys ...string) {
	t.Helper()
	for _, k := range keys {
		if _, ok := os.LookupEnv(k); ok {
			t.Fatalf("%s is set in the test's environment", k)
		}
	}
	t.Cleanup(func() {
		for _, k := range keys {
			os.Unsetenv(k)
		}
	})
}

// The whole of it, in a session: the variables are on the process the
// command inherits from, the argument names the copy, and each fact is said
// once, with the path that nothing writes still said unnamed.
func TestSessionResolvesHardPaths(t *testing.T) {
	f := newHardFixture(t)
	f.put(filepath.Join(f.share, "certs", "extra.pem"), "pem")
	f.src.paths = append(f.src.paths, "/certs")
	unsetAfter(t, "TLS_CA", "SERVER_SSL_CERTIFICATE", "UPLOADS")
	cfg := hardSession(t, f)
	f.write("src/main/resources/application.yml", "server:\n  ssl:\n    certificate: /etc/tls/tls.crt\n    ca: ${TLS_CA:/etc/tls/ca.crt}\n")
	f.write(".env", "UPLOADS=/data/uploads\n")
	f.write("conf/proxy.conf", "key /etc/tls/tls.key;\n")
	f.write("src/Main.java", "String p = \"/etc/tls/tls.crt\";\n")

	done := captureStderr(t)
	out := repointSessionArgs(cfg, []string{"java", "-jar", "app.jar", "--proxy=conf/proxy.conf"})
	said := filepath.ToSlash(done())

	for k, want := range map[string]string{
		"SERVER_SSL_CERTIFICATE": f.local("/etc/tls/tls.crt"),
		"TLS_CA":                 f.local("/etc/tls/ca.crt"),
		"UPLOADS":                f.local("/data/uploads"),
	} {
		if got := os.Getenv(k); got != want {
			t.Errorf("%s=%q, want %q", k, got, want)
		}
	}
	clone := strings.TrimPrefix(out[3], "--proxy=")
	if got, err := os.ReadFile(clone); err != nil || string(got) != "key "+f.local("/etc/tls/tls.key")+";\n" {
		t.Fatalf("the copy %q: %q %v", clone, got, err)
	}
	for _, want := range []string{
		"src/main/resources/application.yml:3 names /etc/tls/tls.crt through server.ssl.certificate (Spring Boot): SERVER_SSL_CERTIFICATE is set to " + f.local("/etc/tls/tls.crt"),
		"src/main/resources/application.yml:4 names /etc/tls/ca.crt through ${TLS_CA}: TLS_CA is set to " + f.local("/etc/tls/ca.crt"),
		".env:1 names /data/uploads through the variable it sets: UPLOADS is set to " + f.local("/data/uploads"),
		"conf/proxy.conf names /etc/tls/tls.key (line 1): your command is given a copy with that path repointed",
		"src/Main.java (line 1) names /etc/tls/tls.crt",
		"api: nothing names /certs → ",
	} {
		if !strings.Contains(said, want) {
			t.Errorf("missing %q in:\n%s", want, said)
		}
	}
	if strings.Contains(said, "nothing names /etc/tls") || strings.Contains(said, "nothing names /data") {
		t.Errorf("a path a file writes is said unnamed too:\n%s", said)
	}

	// The session's end takes the copy with it.
	removeConfigClones()
	if fileExists(clone) {
		t.Fatalf("the copy is still there: %s", clone)
	}
}

// A path a variable of the workload names is not reported from source code:
// the code's own mention is that variable's default.
func TestSessionDoesNotReportCodeForANamedPath(t *testing.T) {
	f := newHardFixture(t)
	cfg := hardSession(t, f, "TLS_CERT=/etc/tls/tls.crt", "STORE=/data")
	f.write("server.js", "const cert = process.env.TLS_CERT || '/etc/tls/tls.crt'\n")
	done := captureStderr(t)
	repointSessionArgs(cfg, []string{"node", "server.js"})
	if said := done(); said != "" {
		t.Fatalf("said:\n%s", said)
	}
}

// A configuration file the WORKLOAD mounts, named by its pod path: the
// argument is repointed at the share first, then the file there, which
// writes another mount's path, is handed over as a copy.
func TestSessionClonesAConfigTheWorkloadMounts(t *testing.T) {
	f := newHardFixture(t)
	f.put(filepath.Join(f.share, "config", "proxy.conf"), "cert /etc/tls/tls.crt;\n")
	f.src.paths = append(f.src.paths, "/config")
	cfg := hardSession(t, f)
	captureStderr(t)
	out := repointSessionArgs(cfg, []string{"proxy", "-c", "/config/proxy.conf"})
	if strings.HasPrefix(out[2], f.share) || out[2] == "/config/proxy.conf" {
		t.Fatalf("the argument does not name a copy: %v", out)
	}
	if got, _ := os.ReadFile(out[2]); string(got) != "cert "+f.local("/etc/tls/tls.crt")+";\n" {
		t.Fatalf("copy: %q", got)
	}
	if orig, _ := os.ReadFile(filepath.Join(f.share, "config", "proxy.conf")); string(orig) != "cert /etc/tls/tls.crt;\n" {
		t.Fatalf("the share's file was written: %q", orig)
	}
}

// Under --dockerrun the container has the pod's paths: nothing is looked at.
func TestSessionLeavesADockerRunAlone(t *testing.T) {
	f := newHardFixture(t)
	cfg := hardSession(t, f)
	cfg.sidecar = true
	f.write(".env", "CERT=/etc/tls/tls.crt\n")
	done := captureStderr(t)
	repointSessionArgs(cfg, []string{"cmd"})
	if said := done(); said != "" {
		t.Fatalf("said: %s", said)
	}
	if _, ok := os.LookupEnv("CERT"); ok {
		t.Fatal("CERT was set")
	}
}

// A session whose workload mounts nothing reads no file at all.
func TestSessionWithNothingServedReadsNothing(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("CERT=/etc/tls/tls.crt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	done := captureStderr(t)
	in := []string{"cmd", ".env"}
	out := repointSessionArgs(config{exposes: []tunnel.ExposeSpec{{Name: "bare", ClusterPort: "80", LocalPort: "3000"}}}, in)
	if said := done(); said != "" || !reflect.DeepEqual(out, in) {
		t.Fatalf("out %v said %s", out, said)
	}
}

// The copy and the two directories above it are given to the user the
// command runs as: on macOS plug keeps euid 0 and only the command is dropped.
func TestTheCopyIsGivenToTheCommandsUser(t *testing.T) {
	t.Cleanup(removeConfigClones)
	var given []string
	was := cloneOwner
	cloneOwner = func(p string) { given = append(given, p) }
	t.Cleanup(func() { cloneOwner = was })
	f := newHardFixture(t)
	f.write("proxy.conf", "ca /etc/tls/ca.crt;\n")
	in := []string{"cmd", "--config=proxy.conf"}
	done := captureStderr(t)
	out := applyHardPlan(config{}, f.cwd, in, f.plan(in[1:]...))
	done()
	to := strings.TrimPrefix(out[1], "--config=")
	want := []string{filepath.Dir(filepath.Dir(to)), filepath.Dir(to), to}
	if !reflect.DeepEqual(given, want) {
		t.Fatalf("given to the user: %v, want %v", given, want)
	}
}
