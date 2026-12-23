package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/jumpstarter-dev/jumpstarter-lab-config/internal/restore"
	"github.com/spf13/cobra"
)

func TestConfirmRestore(t *testing.T) {
	target := restore.Target{Context: "test lab", Server: "https://example.org", Namespace: "devices"}
	for input, accept := range map[string]bool{
		"test lab\n": true, "test lab\r\n": true,
		"wrong\n": false, "test lab \n": false, "\n": false, "": false, "test lab": false,
	} {
		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetIn(strings.NewReader(input))
		cmd.SetOut(&out)
		if err := confirmRestore(cmd, target); (err == nil) != accept {
			t.Errorf("confirmation %q: %v", input, err)
		}
		for _, field := range []string{target.Context, target.Server, target.Namespace} {
			if !strings.Contains(out.String(), field) {
				t.Errorf("prompt missing %q", field)
			}
		}
	}
}
