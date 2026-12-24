package mcp

import (
	"fmt"
	"os"
	"testing"
)

// TestMain keeps the tests away from the user's own ~/.modalbox. Creating and
// removing a box edits known_hosts there.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "modalbox-mcp-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Setenv("MODALBOX_DIR", dir)
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
