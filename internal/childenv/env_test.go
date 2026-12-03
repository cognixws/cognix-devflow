package childenv

import (
	"strings"
	"testing"
)

func TestChildEnvironment(t *testing.T) {
	t.Setenv("PICODE_EXT_PROXY_SECRET", "proxy fixture")
	t.Setenv("PICODE_EXT_TOKEN", "host fixture")
	t.Setenv("PICODE_EXT_OTHER", "extension fixture")
	t.Setenv("UNRELATED_SECRET", "unrelated fixture")

	for _, env := range [][]string{Project(), Flow()} {
		for _, entry := range env {
			if strings.HasPrefix(entry, "PICODE_EXT_") || strings.HasPrefix(entry, "UNRELATED_SECRET=") {
				t.Errorf("child environment contains %s", strings.SplitN(entry, "=", 2)[0])
			}
		}
	}
}
