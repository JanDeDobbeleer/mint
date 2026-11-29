package mint

import (
	"bytes"
	"strings"
	"testing"
)

func TestImageHelpAndInvalidOptionsDoNotUnlockVault(t *testing.T) {
	var out bytes.Buffer
	if err := runImage([]string{"--help"}, new(bytes.Buffer), &out, new(bytes.Buffer)); err != nil ||
		!strings.Contains(out.String(), "Staging does not approve") {
		t.Fatal("image help omitted its approval boundary")
	}
	for _, args := range [][]string{
		{"stage", "--descriptor", "relative.yaml"},
		{"prune"},
		{"prune", "--obsolete", "invalid"},
		{"approve", "--descriptor", "relative.yaml", "--asset", "invalid"},
		{"update", "--previous", "relative.yaml"},
	} {
		err := runImage(args, new(bytes.Buffer), new(bytes.Buffer), new(bytes.Buffer))
		if err == nil {
			t.Fatal("invalid image operation reached credential unlock")
		}
	}
}
