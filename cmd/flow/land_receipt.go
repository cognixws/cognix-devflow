package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
)

const landReceiptPrefix = "picode-land-result: "

var landRevision = regexp.MustCompile(`^(?:[a-f0-9]{40}|[a-f0-9]{64})$`)

type landReceipt struct {
	Version  int      `json:"version"`
	Branch   string   `json:"branch"`
	Status   string   `json:"status"`
	Revision string   `json:"revision,omitempty"`
	Reason   string   `json:"reason,omitempty"`
	GateLog  string   `json:"gateLog,omitempty"`
	Tests    []string `json:"tests,omitempty"`
}

// Read the saved command transcript, including lines outside the short tail.
func readLandReceipt(path, branch string) *landReceipt {
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer file.Close()
	return decodeLandReceipt(file, branch)
}

func decodeLandReceipt(read io.Reader, branch string) *landReceipt {
	// Long lines in ordinary command output must not hide the receipt.
	reader := bufio.NewReaderSize(read, 64*1024)
	var result *landReceipt
	continued := false
	for {
		line, more, err := reader.ReadLine()
		if err != nil {
			return result
		}
		if !more && !continued {
			if data, ok := strings.CutPrefix(string(line), landReceiptPrefix); ok {
				var receipt landReceipt
				if json.Unmarshal([]byte(data), &receipt) == nil && receipt.valid(branch) {
					result = &receipt
				}
			}
		}
		continued = more
	}
}

func (r landReceipt) valid(branch string) bool {
	if r.Version != 1 || r.Branch != branch || (r.Revision != "" && !landRevision.MatchString(r.Revision)) {
		return false
	}
	switch r.Status {
	case "landed":
		return r.Revision != ""
	case "failed", "conflict", "timeout", "cancelled":
		return r.Reason != ""
	}
	return false
}

func (r landReceipt) summary(branch string) string {
	if r.Status == "landed" {
		return fmt.Sprintf("Landed %s at %s.", branch, r.Revision)
	}
	text := fmt.Sprintf("Land %s for %s: %s", r.Status, branch, r.Reason)
	if r.Revision != "" {
		text += "\nPromoted revision: " + r.Revision
	}
	if r.GateLog != "" {
		text += "\nGate log: " + r.GateLog
	}
	if len(r.Tests) != 0 {
		text += "\nFailing tests: " + strings.Join(r.Tests, ", ")
	}
	return text
}
