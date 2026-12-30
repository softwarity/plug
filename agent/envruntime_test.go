package agent

import "testing"

// What a runtime reads when it starts belongs to the container: it names files
// of the image and loads code before the application's first line. Handed to a
// process on a workstation, NODE_OPTIONS=--require /app/tracer.js stops node
// at a file that is not there, or loads one somebody chose. They are left out
// of what the agent answers, as JAVA_TOOL_OPTIONS already was; the client
// leaves them out again on its side (cli/workloadenv.go, the same list).
func TestWhatARuntimeReadsAtStartStaysInTheCluster(t *testing.T) {
	for _, k := range []string{"NODE_OPTIONS", "BASH_ENV", "PERL5OPT", "RUBYOPT", "JAVA_TOOL_OPTIONS"} {
		if !envExcluded(k) {
			t.Errorf("%s is handed to the developer's process", k)
		}
	}
	// The application's own configuration, even when it looks alike.
	for _, k := range []string{"NODE_ENV", "RUBY_ENV", "ENV", "APP_NODE_OPTIONS", "JAVA_OPTS"} {
		if envExcluded(k) {
			t.Errorf("%s is the application's and was left out", k)
		}
	}
}
