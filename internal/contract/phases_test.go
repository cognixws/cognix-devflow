package contract

import (
	"slices"
	"strings"
	"testing"
)

func TestPhases(t *testing.T) {
	const review = `,"review":{"provider":"review","on":"close","require":"PASS"}`
	const checks = `"checks":{"docs":{"run":"x"},"go":{"run":"x","after":"review"},"js":{"run":"x","after":"review"},"nightly":{"run":"x","only":"full"},"vet":{"run":"x"}}`
	for _, tc := range []struct {
		name, section string
		selected      string
		first, rest   string
	}{
		{"split", `{"flow":1,"full":"x",` + checks + review + `}`, "docs go vet", "docs vet", "go"},
		{"nothing waits here", `{"flow":1,"full":"x",` + checks + review + `}`, "docs vet", "docs vet", ""},
		{"all of them wait", `{"flow":1,"full":"x",` + checks + review + `}`, "go js", "", "go js"},
		{"the full command", `{"flow":1,"full":"x",` + checks + review + `}`, "full", "docs vet", "full"},
		{"every check as the full gate", `{"flow":1,` + checks + review + `}`, "docs go js nightly vet", "docs nightly vet", "go js"},
		{"no review", `{"flow":1,"full":"x",` + checks + `}`, "docs go", "docs go", ""},
		{"no mark", `{"flow":1,"full":"x","checks":{"go":{"run":"x"}}` + review + `}`, "full", "full", ""},
	} {
		c, err := Parse([]byte(tc.section))
		if err != nil {
			t.Fatal(tc.name, err)
		}
		first, rest := c.Phases(strings.Fields(tc.selected))
		if !slices.Equal(first, strings.Fields(tc.first)) || !slices.Equal(rest, strings.Fields(tc.rest)) {
			t.Errorf("%s: first %v, rest %v", tc.name, first, rest)
		}
	}
	// It would never run: the name is the full gate's command.
	if _, err := Parse([]byte(`{"flow":1,"full":"x","checks":{"full":{"run":"y"}}}`)); err == nil || !strings.Contains(err.Error(), "checks.full: give this check another name") {
		t.Error(err)
	}
	if _, err := Parse([]byte(`{"flow":1,"checks":{"full":{"run":"y"}}}`)); err != nil {
		t.Error(err)
	}
	for _, after := range []string{"tests", "close", "Review"} {
		if _, err := Parse([]byte(`{"flow":1,"checks":{"go":{"run":"x","after":"` + after + `"}}}`)); err == nil || !strings.Contains(err.Error(), `checks.go.after must be "review" or absent`) {
			t.Errorf("%s: %v", after, err)
		}
	}
}
