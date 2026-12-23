// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package command

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/apparentlymart/go-userdirs/userdirs"

	"github.com/hashicorp/terraform/internal/addrs"
	"github.com/hashicorp/terraform/internal/command/arguments"
	"github.com/hashicorp/terraform/internal/command/cliconfig"
	"github.com/hashicorp/terraform/internal/rpcapi/terraform1/dependencies"
	"github.com/hashicorp/terraform/internal/stacks/stackdeploycfg"
	"github.com/hashicorp/terraform/internal/stacksce"
	"github.com/hashicorp/terraform/internal/tfdiags"
)

// "terraform init" for a stack configuration
func (m *Meta) stacksCEInit(args *arguments.Init) int {
	view := newStacksCEView(m, args.ViewType == arguments.ViewJSON, args.InputEnabled)

	ctx, done := m.InterruptibleContext(m.CommandContext())
	defer done()
	cleanupCtx := context.WithoutCancel(ctx)

	// failed reports diags and returns true if initialization can't
	// continue, either because of an error or because Terraform was
	// interrupted.
	failed := func(diags tfdiags.Diagnostics) bool {
		if ctx.Err() != nil {
			view.Diagnostics(tfdiags.Diagnostics{}.Append(tfdiags.Sourceless(
				tfdiags.Error,
				"Initialization interrupted",
				"Terraform was interrupted before it finished initializing this stack configuration. Run \"terraform init\" again to finish.",
			)))
			return true
		}
		view.Diagnostics(diags)
		return diags.HasErrors()
	}

	session, err := stacksce.NewSession(ctx)
	if err != nil {
		failed(tfdiags.Diagnostics{}.Append(err))
		return 1
	}
	defer session.Close(cleanupCtx)

	view.Message("[reset][bold]Initializing stack configuration...")
	diags := session.BuildSourceBundle(ctx, m.Services, func(source string) {
		view.Message(fmt.Sprintf("- Fetching %s", source))
	})
	if failed(diags) {
		return 1
	}

	view.Message("[reset][bold]Initializing provider plugins...")
	installation, diags := stacksCEProviderInstallation()
	if failed(diags) {
		return 1
	}
	diags = session.InstallProviders(ctx, args.Upgrade, installation, stacksce.ProviderEvents{
		Using: func(p addrs.Provider, version string) {
			view.Message(fmt.Sprintf("- Using previously-installed %s v%s", p.ForDisplay(), version))
		},
		Fetching: func(p addrs.Provider, version string) {
			view.Message(fmt.Sprintf("- Installing %s v%s...", p.ForDisplay(), version))
		},
	})
	if failed(diags) {
		return 1
	}

	prepared, diags := session.Prepare(ctx)
	if failed(diags) {
		return 1
	}
	prepared.Close(cleanupCtx)

	_, hclDiags := stackdeploycfg.LoadDir(".")
	if failed(tfdiags.Diagnostics{}.Append(hclDiags)) {
		return 1
	}

	view.Message("\n[reset][bold][green]Terraform has been successfully initialized!")
	view.Message("[reset][green]\nThis directory contains a stack configuration, which Terraform will run\nlocally. Run \"terraform plan\" to see the changes required for each\ndeployment.")
	return 0
}

// stacksCEProviderInstallation translates the CLI configuration's
// provider_installation settings into installation methods for the RPC API,
// following some of the rules "terraform init" uses. The RPC API intentionally
// doesn't read CLI configuration itself.
func stacksCEProviderInstallation() (stacksce.ProviderInstallation, tfdiags.Diagnostics) {
	var diags tfdiags.Diagnostics
	var ret stacksce.ProviderInstallation

	config, moreDiags := cliconfig.LoadConfig()
	diags = diags.Append(moreDiags)
	if moreDiags.HasErrors() {
		return ret, diags
	}

	addMirror := func(dir string) {
		ret.Methods = append(ret.Methods, &dependencies.BuildProviderPluginCache_Request_InstallMethod{
			Source: &dependencies.BuildProviderPluginCache_Request_InstallMethod_LocalMirrorDir{LocalMirrorDir: dir},
		})
		ret.LocalMirrorDirs = append(ret.LocalMirrorDirs, dir)
	}
	direct := &dependencies.BuildProviderPluginCache_Request_InstallMethod{
		Source: &dependencies.BuildProviderPluginCache_Request_InstallMethod_Direct{Direct: true},
	}

	if len(config.ProviderInstallation) == 0 {
		var dirs []string
		dirs = append(dirs, "terraform.d/plugins")
		if cliConfigDir, err := cliconfig.ConfigDir(); err == nil {
			dirs = append(dirs, filepath.Join(cliConfigDir, "plugins"))
		}
		dirs = append(dirs, userdirs.ForApp("Terraform", "HashiCorp", "io.terraform").DataSearchPaths("plugins")...)
		for _, dir := range dirs {
			if info, err := os.Stat(dir); err == nil && info.IsDir() {
				addMirror(dir)
			}
		}
		ret.Methods = append(ret.Methods, direct)
		return ret, diags
	}

	explicit := config.ProviderInstallation[0]
	if len(explicit.DevOverrides) > 0 {
		diags = diags.Append(tfdiags.Sourceless(
			tfdiags.Warning,
			"Provider development overrides are ignored for stacks",
			"The CLI configuration includes dev_overrides, but the Terraform Core RPC API that runs stacks has no way to use them. These providers will be installed normally.",
		))
	}
	for _, method := range explicit.Methods {
		if len(method.Include) > 0 || len(method.Exclude) > 0 {
			diags = diags.Append(tfdiags.Sourceless(
				tfdiags.Warning,
				"Provider installation include/exclude rules are ignored for stacks",
				"The Terraform Core RPC API doesn't support include and exclude rules for provider installation methods yet, so every method is consulted for every provider.",
			))
		}
		switch loc := method.Location.(type) {
		case cliconfig.ProviderInstallationFilesystemMirror:
			addMirror(string(loc))
		case cliconfig.ProviderInstallationNetworkMirror:
			ret.Methods = append(ret.Methods, &dependencies.BuildProviderPluginCache_Request_InstallMethod{
				Source: &dependencies.BuildProviderPluginCache_Request_InstallMethod_NetworkMirrorUrl{NetworkMirrorUrl: string(loc)},
			})
		default:
			if loc == cliconfig.ProviderInstallationDirect {
				ret.Methods = append(ret.Methods, direct)
			}
		}
	}
	return ret, diags
}
