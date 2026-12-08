// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package e2etest

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/terraform/internal/e2e"
)

func TestTestCleanupHelp(t *testing.T) {
	t.Parallel()

	// Use the non-experimental binary to catch accidental experimental gating
	// in the CLI command registry, which direct command tests would bypass.
	fixturePath := filepath.Join("testdata", "empty")
	tf := e2e.NewBinary(t, terraformBin, fixturePath)

	stdout, stderr, err := tf.Run("test", "cleanup", "-help")
	if err != nil {
		t.Fatalf("unexpected error: %s\nstderr:\n%s", err, stderr)
	}
	if stderr != "" {
		t.Errorf("unexpected stderr output:\n%s", stderr)
	}
	// Without the cleanup subcommand, the CLI can successfully show the parent
	// test command's help, so checking the exit status alone is not sufficient.
	if !strings.Contains(stdout, "Usage: terraform [global options] test cleanup [options]") {
		t.Fatalf("expected test cleanup help, got:\n%s", stdout)
	}
}
