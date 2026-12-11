// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package stacksce

import (
	"context"

	"github.com/hashicorp/terraform/internal/rpcapi/terraform1"
	"github.com/hashicorp/terraform/internal/rpcapi/terraform1/dependencies"
	"github.com/hashicorp/terraform/internal/rpcapi/terraform1/stacks"
	"github.com/hashicorp/terraform/internal/stacks/stackdeploycfg"
	"github.com/hashicorp/terraform/internal/terraform"
	"github.com/hashicorp/terraform/internal/tfdiags"
)

// Prepared is a stack configuration that has been opened and validated by
// Terraform Core, along with the dependency handles needed to plan and
// apply it.
type Prepared struct {
	s *Session

	SourceBundle    int64
	Config          int64
	DependencyLocks int64
	ProviderCache   int64

	// Components is the static structure of the configuration, as reported
	// by FindStackConfigurationComponents.
	Components *stacks.FindStackConfigurationComponents_StackConfig

	// SelectedProviders are the provider versions recorded in the
	// dependency lock file.
	SelectedProviders []*terraform1.ProviderPackage

	schemas *terraform.Schemas
	closers []func()
}

// Prepare opens the stack configuration in the current working directory
// using the same sequence of RPC calls as tfc-agent:
//
//   - OpenSourceBundle
//   - OpenDependencyLockFile (or CreateDependencyLocks)
//   - GetLockedProviderDependencies
//   - OpenProviderPluginCache
//   - OpenStackConfiguration
//   - ValidateStackConfiguration
//   - FindStackConfigurationComponents
func (s *Session) Prepare(ctx context.Context) (*Prepared, tfdiags.Diagnostics) {
	var diags tfdiags.Diagnostics
	p := &Prepared{s: s}

	bundle, closeBundle, moreDiags := s.openSourceBundle(ctx)
	diags = diags.Append(moreDiags)
	if moreDiags.HasErrors() {
		return nil, diags
	}
	p.SourceBundle = bundle

	locks, closeLocks, moreDiags := s.openLockFile(ctx, bundle)
	diags = diags.Append(moreDiags)
	if moreDiags.HasErrors() {
		closeBundle()
		return nil, diags
	}
	p.DependencyLocks = locks

	// Handles must be closed in the reverse of the order they were opened,
	// because the RPC API won't close a handle that others depend on.
	p.closers = append(p.closers, closeBundle, closeLocks)

	lockedResp, err := s.Dependencies.GetLockedProviderDependencies(ctx, &dependencies.GetLockedProviderDependencies_Request{
		DependencyLocksHandle: locks,
	})
	if err != nil {
		p.Close(ctx)
		return nil, diags.Append(rpcErrorDiag("Failed to read dependency locks", err))
	}
	p.SelectedProviders = lockedResp.SelectedProviders

	cacheResp, err := s.Dependencies.OpenProviderPluginCache(ctx, &dependencies.OpenProviderPluginCache_Request{
		CacheDir: ProviderCacheDir,
	})
	if err != nil {
		p.Close(ctx)
		return nil, diags.Append(tfdiags.Sourceless(
			tfdiags.Error,
			"Stack configuration not initialized",
			"Failed to open the provider plugin cache. Run \"terraform init\" to install the stack's providers.",
		))
	}
	p.ProviderCache = cacheResp.ProviderCacheHandle
	p.closers = append(p.closers, func() {
		s.Dependencies.CloseProviderPluginCache(ctx, &dependencies.CloseProviderPluginCache_Request{ProviderCacheHandle: cacheResp.ProviderCacheHandle})
	})

	configResp, err := s.Stacks.OpenStackConfiguration(ctx, &stacks.OpenStackConfiguration_Request{
		SourceBundleHandle: bundle,
		SourceAddress:      &terraform1.SourceAddress{Source: RootSourceAddr},
	})
	if err != nil {
		p.Close(ctx)
		return nil, diags.Append(rpcErrorDiag("Failed to open stack configuration", err))
	}
	diags = diags.Append(diagsFromProto(configResp.Diagnostics))
	if configResp.StackConfigHandle == 0 {
		p.Close(ctx)
		return nil, diags
	}
	p.Config = configResp.StackConfigHandle
	p.closers = append(p.closers, func() {
		s.Stacks.CloseStackConfiguration(ctx, &stacks.CloseStackConfiguration_Request{StackConfigHandle: configResp.StackConfigHandle})
	})

	validateResp, err := s.Stacks.ValidateStackConfiguration(ctx, &stacks.ValidateStackConfiguration_Request{
		StackConfigHandle:     p.Config,
		DependencyLocksHandle: p.DependencyLocks,
		ProviderCacheHandle:   p.ProviderCache,
	})
	if err != nil {
		p.Close(ctx)
		return nil, diags.Append(rpcErrorDiag("Failed to validate stack configuration", err))
	}
	diags = diags.Append(diagsFromProto(validateResp.Diagnostics))
	if diags.HasErrors() {
		p.Close(ctx)
		return nil, diags
	}

	componentsResp, err := s.Stacks.FindStackConfigurationComponents(ctx, &stacks.FindStackConfigurationComponents_Request{
		StackConfigHandle: p.Config,
	})
	if err != nil {
		p.Close(ctx)
		return nil, diags.Append(rpcErrorDiag("Failed to analyze stack configuration", err))
	}
	p.Components = componentsResp.Config

	return p, diags
}

func (p *Prepared) Close(ctx context.Context) {
	for i := len(p.closers) - 1; i >= 0; i-- {
		p.closers[i]()
	}
	p.closers = nil
}

func (p *Prepared) InputVariables() map[string]stackdeploycfg.InputVariable {
	ret := make(map[string]stackdeploycfg.InputVariable)
	if p.Components == nil {
		return ret
	}
	for name, v := range p.Components.InputVariables {
		ret[name] = stackdeploycfg.InputVariable{
			Optional:  v.Optional,
			Sensitive: v.Sensitive,
			Ephemeral: v.Ephemeral,
		}
	}
	return ret
}
