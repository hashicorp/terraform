// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

// Package stacksce runs Terraform Stacks from Terraform CLI without HCP
// Terraform ("Stacks CE").
//
// It talks to Terraform Core exclusively through the Terraform Core RPC API
// (package rpcapi), using an in-process connection, and it deliberately makes
// the same calls in the same order as tfc-agent does when it runs
// stack_prepare, stack_plan and stack_apply jobs. The aim is to exercise the
// RPC API as the single integration boundary between "Stacks UX" and
// "Terraform Core", so that whatever is learned here applies equally to the
// agent and to any other future client.
package stacksce

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/hashicorp/hcl/v2"

	"github.com/hashicorp/terraform/internal/rpcapi"
	"github.com/hashicorp/terraform/internal/rpcapi/terraform1"
	"github.com/hashicorp/terraform/internal/rpcapi/terraform1/dependencies"
	"github.com/hashicorp/terraform/internal/rpcapi/terraform1/packages"
	"github.com/hashicorp/terraform/internal/rpcapi/terraform1/setup"
	"github.com/hashicorp/terraform/internal/rpcapi/terraform1/stacks"
	"github.com/hashicorp/terraform/internal/tfdiags"
)

const (
	// These match the working directory layout used by "terraform stacks
	// init", so that a directory initialized by either tool can be used by
	// the other.
	SourceBundleDir  = ".terraform/modules"
	ProviderCacheDir = ".terraform/providers"
	LockFilePath     = ".terraform.lock.hcl"

	// RootSourceAddr is the source address of the root stack configuration.
	// It's a local source address, which the source bundle resolves relative
	// to the current working directory.
	RootSourceAddr = "./"
)

// Session is a connection to Terraform Core's RPC API, running in-process.
type Session struct {
	client *rpcapi.Client

	Setup        setup.SetupClient
	Dependencies dependencies.DependenciesClient
	Packages     packages.PackagesClient
	Stacks       stacks.StacksClient
}

// NewSession starts the RPC API in-process and performs the setup handshake.
func NewSession(ctx context.Context) (*Session, error) {
	client, err := rpcapi.NewInternalClient(ctx, &setup.ClientCapabilities{})
	if err != nil {
		return nil, err
	}
	return &Session{
		client:       client,
		Setup:        client.Setup(),
		Dependencies: client.Dependencies(),
		Packages:     client.Packages(),
		Stacks:       client.Stacks(),
	}, nil
}

// Stop asks Terraform Core to stop any plan or apply in progress, as tfc-agent
// does when a run is cancelled. Core cancels the operation and asks providers
// to stop, but still reports everything that finished before the operation ends.
func (s *Session) Stop(ctx context.Context) error {
	_, err := s.Setup.Stop(ctx, &setup.Stop_Request{})
	return err
}

// Close shuts down the in-process RPC API server.
func (s *Session) Close(ctx context.Context) error {
	return s.client.Close(ctx)
}

// HasStackConfig returns true if the given directory contains any stack
// configuration files.
func HasStackConfig(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasSuffix(name, ".tfcomponent.hcl") || strings.HasSuffix(name, ".tfcomponent.json") ||
			strings.HasSuffix(name, ".tfdeploy.hcl") || strings.HasSuffix(name, ".tfdeploy.json") {
			return true
		}
	}
	return false
}

func diagsFromProto(protoDiags []*terraform1.Diagnostic) tfdiags.Diagnostics {
	var diags tfdiags.Diagnostics
	for _, pd := range protoDiags {
		diags = diags.Append(diagFromProto(pd))
	}
	return diags
}

func diagFromProto(pd *terraform1.Diagnostic) tfdiags.Diagnostic {
	severity := hcl.DiagError
	if pd.Severity == terraform1.Diagnostic_WARNING {
		severity = hcl.DiagWarning
	}
	diag := &hcl.Diagnostic{
		Severity: severity,
		Summary:  pd.Summary,
		Detail:   pd.Detail,
		Subject:  rangeFromProto(pd.Subject),
		Context:  rangeFromProto(pd.Context),
	}
	var diags tfdiags.Diagnostics
	diags = diags.Append(diag)
	return diags[0]
}

func rangeFromProto(r *terraform1.SourceRange) *hcl.Range {
	if r == nil {
		return nil
	}
	ret := &hcl.Range{Filename: displaySourceAddr(r.SourceAddr)}
	if r.Start != nil {
		ret.Start = hcl.Pos{Line: int(r.Start.Line), Column: int(r.Start.Column), Byte: int(r.Start.Byte)}
	}
	if r.End != nil {
		ret.End = hcl.Pos{Line: int(r.End.Line), Column: int(r.End.Column), Byte: int(r.End.Byte)}
	}
	return ret
}

func displaySourceAddr(addr string) string {
	if strings.HasPrefix(addr, "./") {
		return strings.TrimPrefix(addr, "./")
	}
	return addr
}

func rangeToProto(rng hcl.Range) *terraform1.SourceRange {
	addr := rng.Filename
	if !strings.HasPrefix(addr, "./") && !strings.HasPrefix(addr, "../") && !strings.Contains(addr, "::") {
		addr = "./" + addr
	}
	return &terraform1.SourceRange{
		SourceAddr: addr,
		Start:      &terraform1.SourcePos{Line: int64(rng.Start.Line), Column: int64(rng.Start.Column), Byte: int64(rng.Start.Byte)},
		End:        &terraform1.SourcePos{Line: int64(rng.End.Line), Column: int64(rng.End.Column), Byte: int64(rng.End.Byte)},
	}
}

func rpcErrorDiag(summary string, err error) tfdiags.Diagnostic {
	return tfdiags.Sourceless(tfdiags.Error, summary, fmt.Sprintf("Error returned by the Terraform Core RPC API: %s.", err))
}
