package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestLandManifestDescriptions(t *testing.T) {
	var manifest struct {
		Agent struct {
			Capabilities []struct {
				Tools []struct {
					ID, Description string
					InputSchema     struct {
						Properties map[string]struct{ Description string }
					}
				}
			}
		}
	}
	data, err := os.ReadFile("../../picode-extension.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	for _, capability := range manifest.Agent.Capabilities {
		for _, tool := range capability.Tools {
			if tool.ID != "land" {
				continue
			}
			for field, desc := range map[string]string{
				"tool": tool.Description, "branch": tool.InputSchema.Properties["branch"].Description,
			} {
				// Core caps capability tool descriptions at 1,000 bytes.
				if len(desc) > 1000 || !strings.Contains(desc, "created every active agent on it") {
					t.Errorf("%s description: %q", field, desc)
				}
			}
			return
		}
	}
	t.Fatal("land tool missing")
}
