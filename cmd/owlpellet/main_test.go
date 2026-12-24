package main

import (
	"os"
	"regexp"
	"slices"
	"testing"
)

// "go install" goes by the lines in main.go, the tests by those in go.mod.
func TestTheProgramHasTheSettingsOfTheTests(t *testing.T) {
	settings := func(file, pattern string) []string {
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var found []string
		for _, match := range regexp.MustCompile(pattern).FindAllSubmatch(text, -1) {
			found = append(found, string(match[1]))
		}
		return found
	}
	program, tests := settings("main.go", `(?m)^//go:debug (\S+)$`), settings("../../go.mod", `(?m)^\t(\w+=\w+)$`)
	if len(program) == 0 || !slices.Equal(program, tests) {
		t.Errorf("main.go has %q, go.mod has %q", program, tests)
	}
}
