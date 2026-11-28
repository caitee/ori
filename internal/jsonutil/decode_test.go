package jsonutil

import (
	"encoding/json"
	"testing"
)

func TestUnmarshalPreservesNestedNumbersAndRejectsTrailingInput(t *testing.T) {
	var value struct{ Args []any }
	if err := Unmarshal([]byte("{\"args\":[9007199254740993]}\r\n"), &value); err != nil {
		t.Fatal(err)
	}
	if len(value.Args) != 1 || value.Args[0] != json.Number("9007199254740993") {
		t.Fatalf("args = %#v", value.Args)
	}
	for _, input := range []string{"{", "{}{}", "{} trailing", "{}\f"} {
		if err := Unmarshal([]byte(input), &value); err == nil {
			t.Errorf("accepted invalid JSON %q", input)
		}
	}
}
