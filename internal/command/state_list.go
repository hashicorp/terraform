// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package command

import (
	"errors"
	"fmt"
	"strings"

	"github.com/hashicorp/cli"

	"github.com/hashicorp/terraform/internal/addrs"
	"github.com/hashicorp/terraform/internal/command/arguments"
	"github.com/hashicorp/terraform/internal/command/views"
	"github.com/hashicorp/terraform/internal/states"
	"github.com/hashicorp/terraform/internal/tfdiags"
)

// StateListCommand is a Command implementation that lists the resources
// within a state file.
type StateListCommand struct {
	Meta
	StateMeta
}

func (c *StateListCommand) Run(rawArgs []string) int {
	var diags tfdiags.Diagnostics

	// Parse and apply global view arguments
	common, rawArgs := arguments.ParseView(rawArgs)
	c.View.Configure(common)

	// Process command-specific arguments.
	parsedArgs, parseDiags := arguments.ParseStateList(rawArgs)
	diags = diags.Append(parseDiags)

	// Prepare the view
	view := views.NewStateList(parsedArgs.ViewType, c.View)

	// Now the view is ready, process any error diagnostics from parsing arguments.
	if diags.HasErrors() {
		view.Diagnostics(diags)
		if parsedArgs.ViewType.IsHuman() {
			if parsedArgs.ViewType.IsHuman() {
				return cli.RunResultHelp
			}
			return 1
		}
		return 1
	}

	if parsedArgs.StatePath != "" {
		c.Meta.overrideStatePath = parsedArgs.StatePath
	}

	// Load the backend
	b, diags := c.backend(".", parsedArgs.ViewType)
	if diags.HasErrors() {
		view.Diagnostics(diags)
		return 1
	}

	// This is a read-only command
	c.ignoreRemoteVersionConflict(b)

	// Get the state
	env, err := c.Workspace()
	if err != nil {
		diags = diags.Append(tfdiags.Sourceless(
			tfdiags.Error,
			"Failed to select workspace",
			fmt.Sprintf("Error selecting workspace: %s", err),
		))
		view.Diagnostics(diags)
		return 1
	}
	stateMgr, sDiags := b.StateMgr(env)
	if sDiags.HasErrors() {
		diags = diags.Append(fmt.Errorf(errStateLoadingState, sDiags.Err()))
		view.Diagnostics(diags)
		return 1
	}
	if err := stateMgr.RefreshState(); err != nil {
		diags = diags.Append(tfdiags.Sourceless(
			tfdiags.Error,
			"Failed to refresh the state",
			fmt.Sprintf("Error refreshing the state: %s", err),
		))
		view.Diagnostics(diags)
		return 1
	}

	state := stateMgr.State()
	if state == nil {
		diags = diags.Append(errStateNotFound)
		view.Diagnostics(diags)
		return 1
	}

	var addrs []addrs.AbsResourceInstance
	if len(parsedArgs.Addrs) == 0 {
		addrs, diags = c.lookupAllResourceInstanceAddrs(state)
	} else {
		addrs, diags = c.lookupResourceInstanceAddrs(state, parsedArgs.Addrs...)
	}
	if diags.HasErrors() {
		view.Diagnostics(diags)
		return 1
	}

	addresses := []string{}
	for _, addr := range addrs {
		if is := state.ResourceInstance(addr); is != nil {
			if parsedArgs.ID == "" || parsedArgs.ID == states.LegacyInstanceObjectID(is.Current) {
				addresses = append(addresses, addr.String())
			}
		}
	}
	view.List(addresses, diags)
	return 0
}

func (c *StateListCommand) Help() string {
	helpText := `
Usage: terraform [global options] state list [options] [address...]

  List resources in the Terraform state.

  This command lists resource instances in the Terraform state. The address
  argument can be used to filter the instances by resource or module. If
  no pattern is given, all resource instances are listed.

  The addresses must either be module addresses or absolute resource
  addresses, such as:
      aws_instance.example
      module.example
      module.example.module.child
      module.example.aws_instance.example

  An error will be returned if any of the resources or modules given as
  filter addresses do not exist in the state.

Options:

  -id=ID              Filters the results to include only instances whose
                      resource types have an attribute named "id" whose value
                      equals the given id string.

  -compact-warnings   If Terraform produces any warnings that are not
                      accompanied by errors, show them in a more compact
                      form that includes only the summary messages

  -no-color           Disable text coloring in the output.

  -state=statefile    Path to a Terraform state file to use to look
                      up Terraform-managed resources. By default, Terraform
                      will consult the state of the currently-selected
                      workspace.
`
	return strings.TrimSpace(helpText)
}

func (c *StateListCommand) Synopsis() string {
	return "List resources in the state"
}

const errStateLoadingState = `Error loading the state: %[1]s

Please ensure that your Terraform state exists and that you've
configured it properly. You can use the "-state" flag to point
Terraform at another state file.`

var errStateNotFound = errors.New(`No state file was found!

State management commands require a state file. Run this command
in a directory where Terraform has been run or use the -state flag
to point the command to a specific state location.`)
