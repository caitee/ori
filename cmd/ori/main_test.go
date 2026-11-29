package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCommandErrorOutput(t *testing.T) {
	if args, ok := os.LookupEnv("ORI_TEST_COMMAND_ERROR"); ok {
		os.Args = append([]string{"ori"}, strings.Fields(args)...)
		main()
		return
	}
	for _, tc := range []struct {
		args, message string
		usage         bool
	}{
		{"", "parse config", false},
		{"unknown-command", "unknown command", false},
		{"agent -c invalid.mod -m test", "read config invalid.mod", false},
		{"gateway -c invalid.mod", "read config invalid.mod", false},
		{"agent --unknown-flag", "unknown flag", true},
	} {
		t.Run(tc.args, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCommandErrorOutput$")
			cmd.Dir = t.TempDir()
			if tc.args == "" {
				configDir := filepath.Join(cmd.Dir, ".ori")
				if err := os.Mkdir(configDir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			cmd.Env = append(os.Environ(), "ORI_TEST_COMMAND_ERROR="+tc.args)
			cmd.Env = append(cmd.Env, "HOME="+cmd.Dir, "USERPROFILE="+cmd.Dir)
			out, err := cmd.CombinedOutput()
			if err == nil || strings.Count(string(out), tc.message) != 1 || strings.Contains(string(out), "Usage:") != tc.usage {
				t.Fatalf("unexpected command result: %v\n%s", err, out)
			}
		})
	}
}
