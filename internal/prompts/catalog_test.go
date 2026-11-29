package prompts

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestCatalogRejectsInvalidEntries(t *testing.T) {
	for _, tc := range []struct {
		name, section, key string
		value              any
		want               string
	}{
		{"missing text", "agent", "posix", nil, "agent.posix"},
		{"empty text", "agent", "windows", "  ", "agent.windows"},
		{"template syntax", "skills", "invocation", "{{", "skills.invocation"},
		{"unknown variable", "subagent", "report", "{{.Missing}}", "subagent.report"},
		{"unknown key", "context", "unexpected", true, "unexpected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var doc map[string]any
			if err := yaml.Unmarshal([]byte(source), &doc); err != nil {
				t.Fatal(err)
			}
			section := doc[tc.section].(map[string]any)
			if tc.value == nil {
				delete(section, tc.key)
			} else {
				section[tc.key] = tc.value
			}
			raw, err := yaml.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = load(string(raw)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("load returned %v, want error mentioning %q", err, tc.want)
			}
		})
	}
}

func TestSubagentReportPreservesLiteralInput(t *testing.T) {
	for _, tc := range []struct {
		failed bool
		status string
	}{{false, "completed successfully"}, {true, "failed"}} {
		data := Report{Label: "job", Task: "{{.Result}}", Result: "literal {{.Task}}", Failed: tc.failed}
		got := Subagent().Report.Render(data)
		for _, want := range []string{tc.status, data.Task, data.Result} {
			if !strings.Contains(got, want) {
				t.Errorf("report missing %q: %q", want, got)
			}
		}
	}
}
