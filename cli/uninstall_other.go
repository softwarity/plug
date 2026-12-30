//go:build !darwin && !windows

package main

import "os"

// Nothing holds the datapath between two launches here (each launch is its
// own), the binary running this command can be unlinked like any other, and
// the installer wrote nothing outside the home and the bin directory.

func uninstallNeeds() string { return "" }

func stopDatapathForUninstall() bool { return true }

func removeOwnBinary(path string) error { return os.Remove(path) }

func installTraces() func() bool { return func() bool { return true } }
