package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestCommandErrorOutput(t *testing.T) {
	if args := os.Getenv("ORI_TEST_COMMAND_ERROR"); args != "" {
		os.Args = append([]string{"ori"}, strings.Fields(args)...)
		main()
		return
	}
	for _, tc := range []struct {
		args, message string
		usage         bool
	}{
		{"agent -c invalid.mod -m test", "read config invalid.mod", false},
		{"gateway -c invalid.mod", "read config invalid.mod", false},
		{"agent --unknown-flag", "unknown flag", true},
	} {
		t.Run(tc.args, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCommandErrorOutput$")
			cmd.Dir = t.TempDir()
			cmd.Env = append(os.Environ(), "ORI_TEST_COMMAND_ERROR="+tc.args)
			out, err := cmd.CombinedOutput()
			if err == nil || strings.Count(string(out), tc.message) != 1 || strings.Contains(string(out), "Usage:") != tc.usage {
				t.Fatalf("unexpected command result: %v\n%s", err, out)
			}
		})
	}
}
