// Package testfixture locates the pt-stalk collection the end-to-end tests
// run against.
//
// The tests need a real collection: the bugs that matter -- a weak tail across
// dozens of clusters, a classifier that only applies on a busy server, a
// locale that writes 1,91 for 1.91 -- do not appear in hand-built fixtures.
// Without one the whole end-to-end suite skips, and a suite that skips reports
// "ok" exactly like one that passes, which is the more dangerous failure.
package testfixture

import (
	"os"
	"path/filepath"
)

// EnvVar names the collection directory to test against, relative to the
// repository root or absolute.
const EnvVar = "ASH_TEST_COLLECTION"

// Default is the fixture the value-pinned assertions were written against.
const Default = "notek"

// Dir returns the collection directory to use and whether it is the default
// one. root is the path to the repository root from the calling test.
func Dir(root string) (dir string, isDefault bool) {
	if v := os.Getenv(EnvVar); v != "" {
		if filepath.IsAbs(v) {
			return v, false
		}
		return filepath.Join(root, v), false
	}
	return filepath.Join(root, Default), true
}

// Skipper is the subset of testing.TB these helpers need.
type Skipper interface {
	Skipf(format string, args ...any)
	Helper()
}

// Require returns the collection directory, skipping the test when none is
// present. The message names the environment variable, so a skipped run says
// how to make it stop skipping.
func Require(t Skipper, root string) string {
	t.Helper()
	dir, isDefault := Dir(root)
	if _, err := os.Stat(dir); err != nil {
		if isDefault {
			t.Skipf("no collection at %s: set %s to a pt-stalk directory to run the "+
				"end-to-end tests", dir, EnvVar)
		} else {
			t.Skipf("%s=%s does not exist", EnvVar, dir)
		}
		return ""
	}
	return dir
}

// RequireDefault skips a test whose assertions are pinned to specific values
// in the default fixture, so pointing the suite at another collection makes
// those tests stand aside rather than fail.
func RequireDefault(t Skipper, root string) string {
	t.Helper()
	_, isDefault := Dir(root)
	if !isDefault {
		t.Skipf("this test's assertions are pinned to the %s fixture; %s is set", Default, EnvVar)
		return ""
	}
	return Require(t, root)
}
