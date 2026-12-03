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

	for _, entry := range Project() {
		if strings.HasPrefix(entry, "PICODE_EXT_") || strings.HasPrefix(entry, "UNRELATED_SECRET=") {
			t.Errorf("project environment contains %s", strings.SplitN(entry, "=", 2)[0])
		}
	}
	var hostToken bool
	for _, entry := range Flow() {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "PICODE_EXT_TOKEN":
			hostToken = true
		case "PICODE_EXT_PROXY_SECRET", "PICODE_EXT_OTHER", "UNRELATED_SECRET":
			t.Errorf("flow environment contains %s", name)
		}
	}
	if !hostToken {
		t.Error("flow subprocess needs the Host API token to read the trusted contract")
	}
}
