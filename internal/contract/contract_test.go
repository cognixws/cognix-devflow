package contract

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

const good = `{"setup":["npm ci"],"extensions":{"picode-devflow":{
 "flow":1,
 "checks":{"test":{"run":"npm test","when":["src/**"],"junit":"var/junit.xml"},
           "e2e":{"run":"npm run e2e","only":"full"}},
 "full":"make ci",
 "everything":["package-lock.json"],
 "rules":[{"when":["db/**"],"need":["docs/db.md"],"why":"Schema changes are documented"},
          {"refuse":["**/*.xlsx"],"unless":["fixtures/**"],"why":"No client data"}],
 "modules":["handoff","changelog"]}}}`

func TestParseGood(t *testing.T) {
	c, err := FromProjectFile([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	if c.Main != "main" || c.Docs.Notes != "docs/handoff" || c.NoteMaxLines != 25 {
		t.Fatalf("defaults not applied: %+v", c)
	}
	if got := strings.Join(c.CheckNames(), ","); got != "e2e,test" {
		t.Fatalf("names %s", got)
	}
	if !c.Checks["e2e"].FullOnly() || len(c.Digest()) != 64 {
		t.Fatal("full-only or digest")
	}
}

func TestParseRefusals(t *testing.T) {
	cases := map[string]string{
		"unknown field":           `{"flow":1,"chekcs":{}}`,
		"wrong version":           `{"flow":2}`,
		"bad name":                `{"flow":1,"checks":{"Bad Name":{"run":"x"}}}`,
		"multiline run":           `{"flow":1,"checks":{"a":{"run":"x\ny"}}}`,
		"bad only":                `{"flow":1,"checks":{"a":{"run":"x","only":"sometimes"}}}`,
		"bad glob":                `{"flow":1,"checks":{"a":{"run":"x","when":["/abs"]}}}`,
		"rule without why":        `{"flow":1,"rules":[{"when":["a"],"need":["b"]}]}`,
		"rule both":               `{"flow":1,"rules":[{"when":["a"],"need":["b"],"refuse":["c"],"why":"x"}]}`,
		"need no when":            `{"flow":1,"rules":[{"need":["b"],"why":"x"}]}`,
		"unknown module":          `{"flow":1,"modules":["magic"]}`,
		"unknown in check":        `{"flow":1,"checks":{"a":{"run":"x","whn":["a"]}}}`,
		"failure without handoff": `{"flow":1,"failure":{"layers":[{"name":"api","paths":["api/**"],"tests":["api/**/*_test.go"],"boundary":"b"}]}}`,
		"failure no layers":       `{"flow":1,"modules":["handoff"],"failure":{"layers":[]}}`,
		"layer bad name":          `{"flow":1,"modules":["handoff"],"failure":{"layers":[{"name":"API","paths":["a"],"tests":["b"],"boundary":"x"}]}}`,
		"layer twice":             `{"flow":1,"modules":["handoff"],"failure":{"layers":[{"name":"api","paths":["api/**"],"tests":["api/**/*_test.go"],"boundary":"b"},{"name":"api","paths":["api/**"],"tests":["api/**/*_test.go"],"boundary":"b"}]}}`,
		"layer no tests":          `{"flow":1,"modules":["handoff"],"failure":{"layers":[{"name":"a","paths":["a"],"boundary":"x"}]}}`,
		"layer no boundary":       `{"flow":1,"modules":["handoff"],"failure":{"layers":[{"name":"a","paths":["a"],"tests":["b"]}]}}`,
		"layer bad glob":          `{"flow":1,"modules":["handoff"],"failure":{"layers":[{"name":"a","paths":["/a"],"tests":["b"],"boundary":"x"}]}}`,
		"layer check clash":       `{"flow":1,"modules":["handoff"],"checks":{"failure-a":{"run":"x"}},"failure":{"layers":[{"name":"a","paths":["a"],"tests":["b"],"boundary":"x","check":"y"}]}}`,
		"layer unknown field":     `{"flow":1,"modules":["handoff"],"failure":{"layers":[{"name":"a","paths":["a"],"tests":["b"],"boundary":"x","chek":"y"}]}}`,
		"audit font floor":        `{"flow":1,"audit":{"minFontPx":0}}`,
		"audit unknown rule":      `{"flow":1,"audit":{"rules":["slop"]}}`,
		"audit unknown field":     `{"flow":1,"audit":{"minFont":10}}`,
		"audit two-line selector": `{"flow":1,"audit":{"ignore":[".a\n.b"]}}`,
	}
	for name, sec := range cases {
		if _, err := Parse([]byte(sec)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The page audit's defaults (read by COGNIX[WS]'s browser tool) parse, and
// change the digest like any other field.
func TestParseAudit(t *testing.T) {
	c, err := Parse([]byte(`{"flow":1,"audit":{"minFontPx":11,"ignore":[".ad-banner","#chat-widget"],"rules":["contrast","placeholder-contrast"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Audit == nil || *c.Audit.MinFontPx != 11 || len(c.Audit.Ignore) != 2 || len(c.Audit.Rules) != 2 {
		t.Fatalf("audit = %+v", c.Audit)
	}
}

func TestNoContract(t *testing.T) {
	for _, f := range []string{`{"setup":[]}`, `{"extensions":{"other":{}}}`} {
		if _, err := FromProjectFile([]byte(f)); !errors.Is(err, ErrNoContract) {
			t.Errorf("%s: %v", f, err)
		}
	}
}

func TestDigestIgnoresWhitespace(t *testing.T) {
	a, _ := Parse([]byte(`{"flow":1,"full":"make ci"}`))
	b, _ := Parse([]byte("{ \"flow\": 1,\n  \"full\": \"make ci\" }"))
	if a.Digest() != b.Digest() {
		t.Fatal("digest depends on whitespace")
	}
}

func TestFailureLayerCheckBecomesACheck(t *testing.T) {
	c, err := Parse([]byte(`{"flow":1,"modules":["handoff"],"failure":{"layers":[
 {"name":"api","paths":["api/**"],"tests":["api/**/*_test.go"],"boundary":"b","check":"node ratchet.mjs"},
 {"name":"ui","paths":["ui/**"],"tests":["ui/**/*.test.js"],"boundary":"b"}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	ch, ok := c.Checks["failure-api"]
	if !ok || ch.Run != "node ratchet.mjs" || strings.Join(ch.When, ",") != "api/**" {
		t.Fatalf("%+v", c.Checks)
	}
	if _, ok := c.Checks["failure-ui"]; ok {
		t.Fatal("a layer without check became a check")
	}
}

func TestFromProjectFileReadsTheFormerKey(t *testing.T) {
	min := `{"flow":1,"checks":{"t":{"run":"true"}}}`
	for _, c := range []struct {
		name, file string
		want       error
	}{
		{"new key", `{"extensions":{"devflow":` + min + `}}`, nil},
		{"former key", `{"extensions":{"picode-devflow":` + min + `}}`, nil},
		{"neither", `{"extensions":{"other":{}}}`, ErrNoContract},
	} {
		if _, err := FromProjectFile([]byte(c.file)); err != c.want {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.want)
		}
	}
}

func TestWaitLine(t *testing.T) {
	for _, tc := range []struct{ name, section, want, refused string }{
		{"absent", `{"flow":1}`, "", ""},
		{"words", `{"flow":1,"waitLine":": waiting"}`, ": waiting", ""},
		{"only spaces", `{"flow":1,"waitLine":"  "}`, "", "waitLine must be words of one line"},
		{"two lines", `{"flow":1,"waitLine":"a\nb"}`, "", "waitLine must be words of one line"},
		{"a tab, which a last line never has", `{"flow":1,"waitLine":"a\tb"}`, "", "waitLine must be words of one line"},
		{"a space at the end, as a last line never has", `{"flow":1,"waitLine":"waiting "}`, "", "no space around them"},
		{"100 letters of two bytes", `{"flow":1,"waitLine":"` + strings.Repeat("ж", 100) + `"}`, strings.Repeat("ж", 100), ""},
		{"too long", `{"flow":1,"waitLine":"` + strings.Repeat("x", 101) + `"}`, "", "at most 100 characters"},
	} {
		c, err := Parse([]byte(tc.section))
		if tc.refused != "" {
			if err == nil || !strings.Contains(err.Error(), tc.refused) {
				t.Errorf("%s: %v", tc.name, err)
			}
			continue
		}
		if err != nil || c.WaitLine != tc.want {
			t.Errorf("%s: %v %+v", tc.name, err, c)
		}
	}
}

func TestWorkLine(t *testing.T) {
	if c, err := Parse([]byte(`{"flow":1,"workLine":"node line.mjs --json"}`)); err != nil || c.WorkLine != "node line.mjs --json" {
		t.Errorf("%v %+v", err, c)
	}
	for _, section := range []string{`{"flow":1,"workLine":"a\nb"}`, `{"flow":1,"workLine":" "}`} {
		if _, err := Parse([]byte(section)); err == nil || !strings.Contains(err.Error(), "workLine must be one line") {
			t.Errorf("%s: %v", section, err)
		}
	}
}

func TestFullTimeLimit(t *testing.T) {
	for _, tc := range []struct {
		name, section string
		minutes       int
		refused       string
	}{
		{"absent", `{"flow":1,"full":"x"}`, 45, ""},
		{"zero, as for a check", `{"flow":1,"full":"x","fullTimeoutMin":0}`, 45, ""},
		{"the least", `{"flow":1,"full":"x","fullTimeoutMin":1}`, 1, ""},
		{"the most", `{"flow":1,"full":"x","fullTimeoutMin":240}`, 240, ""},
		{"too long", `{"flow":1,"full":"x","fullTimeoutMin":241}`, 0, "fullTimeoutMin must be between 1 and 240"},
		{"negative", `{"flow":1,"full":"x","fullTimeoutMin":-1}`, 0, "fullTimeoutMin must be between 1 and 240"},
		{"with nothing to limit", `{"flow":1,"checks":{"go":{"run":"x"}},"fullTimeoutMin":60}`, 0, "this contract has no full command"},
	} {
		c, err := Parse([]byte(tc.section))
		if tc.refused != "" {
			if err == nil || !strings.Contains(err.Error(), tc.refused) {
				t.Errorf("%s: %v", tc.name, err)
			}
			continue
		}
		if err != nil || (Check{TimeoutMin: c.FullTimeoutMin}).Limit() != tc.minutes {
			t.Errorf("%s: %v %+v", tc.name, err, c)
		}
	}
}

// The app's answer writes & < > as \u0026 and so on.
func TestDigestIgnoresEscaping(t *testing.T) {
	plain := []byte(`{"flow":1,"checks":{"a":{"run":"x && y > z"}}}`)
	var app bytes.Buffer
	json.HTMLEscape(&app, plain)
	a, err := Parse(plain)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Parse(app.Bytes())
	if err != nil || bytes.Equal(plain, app.Bytes()) || a.Digest() != b.Digest() {
		t.Fatalf("%v: %s and %s", err, a.Digest(), b.Digest())
	}
}
