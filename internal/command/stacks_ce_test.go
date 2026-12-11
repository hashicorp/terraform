// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package command

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/terraform/internal/command/views"
	"github.com/hashicorp/terraform/internal/stacksce"
	"github.com/hashicorp/terraform/internal/terminal"
)

func stacksCEMeta(t *testing.T) (Meta, func(*testing.T) *terminal.TestOutput) {
	t.Helper()
	streams, done := terminal.StreamsForTesting(t)
	return Meta{
		View:    views.NewView(streams),
		Streams: streams,
	}, done
}

func stacksCEFixture(t *testing.T, name string) {
	t.Helper()
	td := t.TempDir()
	testCopyDir(t, testFixturePath(filepath.Join("stacks-ce", name)), td)
	t.Chdir(td)
}

func stacksCEInit(t *testing.T) {
	t.Helper()
	meta, done := stacksCEMeta(t)
	c := &InitCommand{Meta: meta}
	if code := c.Run([]string{"-no-color"}); code != 0 {
		t.Fatalf("init failed with code %d\n%s", code, done(t).All())
	}
	done(t)
}

func TestStacksCE_lifecycle(t *testing.T) {
	stacksCEFixture(t, "basic")
	stacksCEInit(t)

	// Plan shows changes for both deployments.
	meta, done := stacksCEMeta(t)
	code := (&PlanCommand{Meta: meta}).Run([]string{"-no-color", "-detailed-exitcode"})
	output := done(t).All()
	if code != 2 {
		t.Fatalf("expected plan exit code 2, got %d\n%s", code, output)
	}
	for _, want := range []string{
		"Deployment: dev (deployment group \"dev\")",
		"dev.component.app: Planning...\ndev.component.app: Plan complete (Add 1)",
		"Changes to Inputs:\n  + name     = \"dev\"\n  + replicas = 2",
		"component.app  Add 1\n\n    # terraform_data.app will be created",
		"component.worker  Add 1",
		"+ replicas = 1",
		"Changes to Outputs:\n  + app_id = (known after apply)",
		"matches auto-approve rule(s): no_destroy",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("plan output is missing %q\n%s", want, output)
		}
	}

	// Apply converges both deployments and writes their state.
	meta, done = stacksCEMeta(t)
	code = (&ApplyCommand{Meta: meta}).Run([]string{"-no-color", "-auto-approve"})
	output = done(t).All()
	if code != 0 {
		t.Fatalf("apply failed with code %d\n%s", code, output)
	}
	if want := "Applying deployment \"dev\"...\ndev.component.app: Applying...\ndev.component.app.terraform_data.app: Creating..."; !strings.Contains(output, want) {
		t.Errorf("apply output is missing %q\n%s", want, output)
	}
	if got := strings.Count(output, "Applying deployment \"dev\"..."); got != 1 {
		t.Errorf("expected only the first apply of \"dev\" to be announced, got %d\n%s", got, output)
	}
	for _, deployment := range []string{"dev", "prod"} {
		if !strings.Contains(output, `Deployment "`+deployment+`" has converged.`) {
			t.Errorf("deployment %s did not converge\n%s", deployment, output)
		}
		state, err := stacksce.LoadState(deployment)
		if err != nil {
			t.Fatal(err)
		}
		if got := stacksce.StateResourceCount(state); got != 2 {
			t.Errorf("deployment %s has %d resources in state, want 2", deployment, got)
		}
	}

	// Nothing left to do.
	meta, done = stacksCEMeta(t)
	code = (&PlanCommand{Meta: meta}).Run([]string{"-no-color", "-detailed-exitcode"})
	output = done(t).All()
	if code != 0 {
		t.Fatalf("expected an empty plan, got exit code %d\n%s", code, output)
	}
	if want := "component.app  No changes.\n\ncomponent.worker  No changes.\n\nNo changes. Your infrastructure matches the configuration."; !strings.Contains(output, want) {
		t.Errorf("empty plan output is missing %q\n%s", want, output)
	}

	// Destroy removes everything.
	meta, done = stacksCEMeta(t)
	code = (&ApplyCommand{Meta: meta, Destroy: true}).Run([]string{"-no-color", "-auto-approve"})
	output = done(t).All()
	if code != 0 {
		t.Fatalf("destroy failed with code %d\n%s", code, output)
	}
	if want := "component.app (destroy all)  Remove 1"; !strings.Contains(output, want) {
		t.Errorf("destroy output is missing %q\n%s", want, output)
	}
	for _, deployment := range []string{"dev", "prod"} {
		state, err := stacksce.LoadState(deployment)
		if err != nil {
			t.Fatal(err)
		}
		if got := stacksce.StateResourceCount(state); got != 0 {
			t.Errorf("deployment %s has %d resources in state after destroy", deployment, got)
		}
	}
}

func TestStacksCE_approvalRequired(t *testing.T) {
	stacksCEFixture(t, "basic")
	stacksCEInit(t)

	// Without -auto-approve, "dev" is approved by its group's rule, but
	// "prod" has no rules and can't prompt with input disabled.
	meta, done := stacksCEMeta(t)
	code := (&ApplyCommand{Meta: meta}).Run([]string{"-no-color", "-input=false"})
	output := done(t).All()
	if code != 1 {
		t.Fatalf("expected exit code 1, got %d\n%s", code, output)
	}
	if !strings.Contains(output, `No approval for deployment plan`) {
		t.Errorf("missing approval error\n%s", output)
	}

	dev, err := stacksce.LoadState("dev")
	if err != nil {
		t.Fatal(err)
	}
	if got := stacksce.StateResourceCount(dev); got != 2 {
		t.Errorf("dev should have been applied, but has %d resources", got)
	}
	prod, err := stacksce.LoadState("prod")
	if err != nil {
		t.Fatal(err)
	}
	if got := stacksce.StateResourceCount(prod); got != 0 {
		t.Errorf("prod should not have been applied, but has %d resources", got)
	}
}

func TestStacksCE_savedPlan(t *testing.T) {
	stacksCEFixture(t, "basic")
	stacksCEInit(t)

	meta, done := stacksCEMeta(t)
	if code := (&PlanCommand{Meta: meta}).Run([]string{"-no-color", "-out=stack.plan", "-var", "replicas=3"}); code != 0 {
		t.Fatalf("plan failed with code %d\n%s", code, done(t).All())
	}
	done(t)

	meta, done = stacksCEMeta(t)
	code := (&ApplyCommand{Meta: meta}).Run([]string{"-no-color", "-var", "replicas=3", "stack.plan"})
	output := done(t).All()
	if code != 0 {
		t.Fatalf("apply failed with code %d\n%s", code, output)
	}

	// The plan was created against empty states, so it can't be reused.
	meta, done = stacksCEMeta(t)
	code = (&ApplyCommand{Meta: meta}).Run([]string{"-no-color", "stack.plan"})
	output = done(t).All()
	if code != 1 || !strings.Contains(output, "Saved plan is stale") {
		t.Fatalf("expected a stale plan error, got code %d\n%s", code, output)
	}
}

func TestStacksCE_mixedConfig(t *testing.T) {
	stacksCEFixture(t, "mixed")
	stacksCEInit(t)

	meta, done := stacksCEMeta(t)
	code := (&ApplyCommand{Meta: meta}).Run([]string{"-no-color", "-auto-approve"})
	output := done(t).All()
	if code != 0 {
		t.Fatalf("apply failed with code %d\n%s", code, output)
	}
	state, err := stacksce.LoadState("a")
	if err != nil {
		t.Fatal(err)
	}
	if got := stacksce.StateResourceCount(state); got != 1 {
		t.Errorf("deployment has %d resources in state, want 1", got)
	}
	if _, err := os.Stat("terraform.tfstate"); err == nil {
		t.Error("stack apply also wrote a workspace state file")
	}
}

func TestStacksCE_providerInstallation(t *testing.T) {
	t.Run("implicit", func(t *testing.T) {
		t.Chdir(t.TempDir())
		cfg := filepath.Join(t.TempDir(), "empty.tfrc")
		if err := os.WriteFile(cfg, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TF_CLI_CONFIG_FILE", cfg)
		if err := os.MkdirAll(filepath.Join("terraform.d", "plugins"), 0o755); err != nil {
			t.Fatal(err)
		}

		got, diags := stacksCEProviderInstallation()
		if diags.HasErrors() {
			t.Fatal(diags.Err())
		}
		if len(got.LocalMirrorDirs) == 0 || got.LocalMirrorDirs[0] != "terraform.d/plugins" {
			t.Errorf("expected the vendor directory as the first mirror, got %v", got.LocalMirrorDirs)
		}
		if last := got.Methods[len(got.Methods)-1]; last.GetDirect() != true {
			t.Errorf("expected the registry to be the last method, got %v", last)
		}
	})

	t.Run("explicit", func(t *testing.T) {
		cfg := filepath.Join(t.TempDir(), "explicit.tfrc")
		src := `provider_installation {
  filesystem_mirror {
    path = "/mirror"
  }
  network_mirror {
    url = "https://mirror.example.com/"
  }
  direct {}
}
`
		if err := os.WriteFile(cfg, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TF_CLI_CONFIG_FILE", cfg)

		got, diags := stacksCEProviderInstallation()
		if diags.HasErrors() {
			t.Fatal(diags.Err())
		}
		if len(got.Methods) != 3 {
			t.Fatalf("expected 3 methods, got %d", len(got.Methods))
		}
		if got.Methods[0].GetLocalMirrorDir() != "/mirror" ||
			got.Methods[1].GetNetworkMirrorUrl() != "https://mirror.example.com/" ||
			!got.Methods[2].GetDirect() {
			t.Errorf("wrong methods: %v", got.Methods)
		}
		if len(got.LocalMirrorDirs) != 1 || got.LocalMirrorDirs[0] != "/mirror" {
			t.Errorf("wrong local mirror dirs: %v", got.LocalMirrorDirs)
		}
	})
}
