// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package stacksce

import (
	"context"
	"fmt"
	"io"
	"os"
	"sort"

	"github.com/apparentlymart/go-versions/versions"
	"github.com/hashicorp/go-slug/sourceaddrs"
	"github.com/hashicorp/go-slug/sourcebundle"

	"github.com/hashicorp/terraform/internal/addrs"
	"github.com/hashicorp/terraform/internal/depsfile"
	"github.com/hashicorp/terraform/internal/getproviders"
	"github.com/hashicorp/terraform/internal/getproviders/providerreqs"
	"github.com/hashicorp/terraform/internal/providercache"
	"github.com/hashicorp/terraform/internal/rpcapi/terraform1"
	"github.com/hashicorp/terraform/internal/rpcapi/terraform1/dependencies"
	"github.com/hashicorp/terraform/internal/rpcapi/terraform1/packages"
	"github.com/hashicorp/terraform/internal/stacks/stackconfig"
	"github.com/hashicorp/terraform/internal/tfdiags"
)

// ProviderEvents receives progress notifications while installing providers.
type ProviderEvents struct {
	Using    func(provider addrs.Provider, version string)
	Fetching func(provider addrs.Provider, version string)
}

// ProviderInstallation describes where providers may be installed from. It
// corresponds to the provider_installation settings in the CLI
// configuration, translated into the RPC API's installation methods.
type ProviderInstallation struct {
	Methods []*dependencies.BuildProviderPluginCache_Request_InstallMethod

	// LocalMirrorDirs are the filesystem mirror directories among Methods.
	// They're also consulted when selecting versions for providers that
	// aren't in the lock file yet, because the RPC API's Packages service
	// only knows about registries.
	LocalMirrorDirs []string
}

// DirectProviderInstallation installs every provider from its origin
// registry, which is what tfc-agent does.
func DirectProviderInstallation() ProviderInstallation {
	return ProviderInstallation{
		Methods: []*dependencies.BuildProviderPluginCache_Request_InstallMethod{
			{Source: &dependencies.BuildProviderPluginCache_Request_InstallMethod_Direct{Direct: true}},
		},
	}
}

// InstallProviders makes sure that every provider required by the stack
// configuration is selected in the dependency lock file and installed in
// the provider plugin cache. If the lock file doesn't cover every requirement,
// it selects versions for the new providers and writes an updated lock file,
// because the RPC API has no operation for saving locks ("terraform stacks init" does this today).
//
// As the RPCs available today don't cover the entirety of the "terraform init" feature set,
// this method is likely doing more work than we'd like to do in the future.
func (s *Session) InstallProviders(ctx context.Context, upgrade bool, inst ProviderInstallation, events ProviderEvents) tfdiags.Diagnostics {
	var diags tfdiags.Diagnostics

	reqs, moreDiags := requiredProviders()
	diags = diags.Append(moreDiags)
	if moreDiags.HasErrors() {
		return diags
	}

	locks := depsfile.NewLocks()
	if _, err := os.Stat(LockFilePath); err == nil {
		var moreDiags tfdiags.Diagnostics
		locks, moreDiags = depsfile.LoadLocksFromFile(LockFilePath)
		diags = diags.Append(moreDiags)
		if moreDiags.HasErrors() {
			return diags
		}
	}

	type origin int
	const (
		fromLock origin = iota
		fromRegistry
		fromMirror
	)
	type selection struct {
		version     providerreqs.Version
		constraints providerreqs.VersionConstraints
		hashes      []providerreqs.Hash
		origin      origin
	}
	selections := make(map[addrs.Provider]*selection)
	needsNewLocks := false
	for provider, constraints := range reqs {
		if provider.IsBuiltIn() {
			continue
		}
		allowed := providerreqs.MeetingConstraints(constraints)
		if lock := locks.Provider(provider); lock != nil && !upgrade {
			if allowed.Has(lock.Version()) {
				selections[provider] = &selection{
					version:     lock.Version(),
					constraints: constraints,
					hashes:      lock.AllHashes(),
					origin:      fromLock,
				}
				continue
			}
			diags = diags.Append(tfdiags.Sourceless(
				tfdiags.Error,
				"Incompatible version constraint",
				fmt.Sprintf("The provider %q is locked at version %s, which does not satisfy the current version constraints. To proceed, either run with the -upgrade flag to select the latest compatible version based on the constraints, or update the version constraints to allow the currently locked version.", provider.ForDisplay(), lock.Version()),
			))
			continue
		}
		needsNewLocks = true

		if v := newestInMirrors(inst.LocalMirrorDirs, provider, allowed); v != versions.Unspecified {
			selections[provider] = &selection{version: v, constraints: constraints, origin: fromMirror}
			continue
		}

		resp, err := s.Packages.ProviderPackageVersions(ctx, &packages.ProviderPackageVersions_Request{
			SourceAddr: provider.String(),
		})
		if err != nil {
			diags = diags.Append(rpcErrorDiag("Failed to retrieve provider versions", err))
			continue
		}
		diags = diags.Append(diagsFromProto(resp.Diagnostics))
		var available versions.List
		for _, v := range resp.Versions {
			if parsed, err := versions.ParseVersion(v); err == nil {
				available = append(available, parsed)
			}
		}
		selected := available.NewestInSet(allowed)
		if selected == versions.Unspecified {
			if len(resp.Diagnostics) == 0 {
				diags = diags.Append(tfdiags.Sourceless(
					tfdiags.Error,
					"Incompatible version constraint",
					fmt.Sprintf("The provider %q has no available versions that match the requested constraint.", provider.ForDisplay()),
				))
			}
			continue
		}
		selections[provider] = &selection{version: selected, constraints: constraints, origin: fromRegistry}
	}
	if diags.HasErrors() {
		return diags
	}

	if err := os.MkdirAll(ProviderCacheDir, 0o755); err != nil {
		return diags.Append(tfdiags.Sourceless(tfdiags.Error, "Failed to create provider cache directory", err.Error()))
	}

	if !needsNewLocks {
		for provider, sel := range selections {
			if events.Using != nil {
				events.Using(provider, sel.version.String())
			}
		}
		locksHnd, closeLocks, moreDiags := s.openLockFile(ctx, 0)
		diags = diags.Append(moreDiags)
		if moreDiags.HasErrors() {
			return diags
		}
		defer closeLocks()
		return diags.Append(s.buildProviderCache(ctx, locksHnd, inst, events))
	}

	providers := make([]addrs.Provider, 0, len(selections))
	for provider := range selections {
		providers = append(providers, provider)
	}
	sort.Slice(providers, func(i, j int) bool { return providers[i].String() < providers[j].String() })

	newLocks := depsfile.NewLocks()
	var viaCache []*terraform1.ProviderPackage
	for _, provider := range providers {
		sel := selections[provider]
		if sel.origin != fromRegistry {
			pkg := &terraform1.ProviderPackage{SourceAddr: provider.String(), Version: sel.version.String()}
			for _, h := range sel.hashes {
				pkg.Hashes = append(pkg.Hashes, h.String())
			}
			viaCache = append(viaCache, pkg)
			continue
		}
		if events.Fetching != nil {
			events.Fetching(provider, sel.version.String())
		}
		resp, err := s.Packages.FetchProviderPackage(ctx, &packages.FetchProviderPackage_Request{
			CacheDir:   ProviderCacheDir,
			SourceAddr: provider.String(),
			Version:    sel.version.String(),
			Platforms:  []string{getproviders.CurrentPlatform.String()},
		})
		if err != nil {
			diags = diags.Append(rpcErrorDiag("Failed to download provider", err))
			continue
		}
		diags = diags.Append(diagsFromProto(resp.Diagnostics))
		var hashes []providerreqs.Hash
		for _, result := range resp.Results {
			diags = diags.Append(diagsFromProto(result.Diagnostics))
			if result.Provider != nil {
				for _, h := range result.Provider.Hashes {
					hashes = append(hashes, providerreqs.Hash(h))
				}
			}
		}
		newLocks.SetProvider(provider, sel.version, sel.constraints, providerreqs.PreferredHashes(hashes))
	}
	if diags.HasErrors() {
		return diags
	}

	if len(viaCache) > 0 {
		resp, err := s.Dependencies.CreateDependencyLocks(ctx, &dependencies.CreateDependencyLocks_Request{
			ProviderSelections: viaCache,
		})
		if err != nil {
			return diags.Append(rpcErrorDiag("Failed to create dependency locks", err))
		}
		moreDiags := s.buildProviderCache(ctx, resp.DependencyLocksHandle, inst, events)
		s.closeLocksFunc(ctx, resp.DependencyLocksHandle)()
		diags = diags.Append(moreDiags)
		if diags.HasErrors() {
			return diags
		}
	}

	cache := providercache.NewDir(ProviderCacheDir)
	for _, provider := range providers {
		sel := selections[provider]
		if sel.origin == fromRegistry {
			continue
		}
		hashes := sel.hashes
		if sel.origin == fromMirror {
			cached := cache.ProviderVersion(provider, sel.version)
			if cached == nil {
				return diags.Append(tfdiags.Sourceless(tfdiags.Error, "Provider not installed", fmt.Sprintf("Provider %s v%s was not installed from the local mirror.", provider.ForDisplay(), sel.version)))
			}
			h, err := cached.Hash()
			if err != nil {
				return diags.Append(tfdiags.Sourceless(tfdiags.Error, "Failed to hash provider", err.Error()))
			}
			hashes = append(hashes, h)
		}
		newLocks.SetProvider(provider, sel.version, sel.constraints, providerreqs.PreferredHashes(hashes))
	}
	return diags.Append(depsfile.SaveLocksToFile(newLocks, LockFilePath))
}

func newestInMirrors(dirs []string, provider addrs.Provider, allowed versions.Set) versions.Version {
	var available versions.List
	for _, dir := range dirs {
		vs, _, err := getproviders.NewFilesystemMirrorSource(dir).AvailableVersions(context.Background(), provider)
		if err != nil {
			continue
		}
		available = append(available, vs...)
	}
	return available.NewestInSet(allowed)
}

func (s *Session) buildProviderCache(ctx context.Context, locksHnd int64, inst ProviderInstallation, events ProviderEvents) tfdiags.Diagnostics {
	var diags tfdiags.Diagnostics
	methods := inst.Methods
	if len(methods) == 0 {
		methods = DirectProviderInstallation().Methods
	}
	stream, err := s.Dependencies.BuildProviderPluginCache(ctx, &dependencies.BuildProviderPluginCache_Request{
		CacheDir:              ProviderCacheDir,
		DependencyLocksHandle: locksHnd,
		InstallationMethods:   methods,
	})
	if err != nil {
		return diags.Append(rpcErrorDiag("Failed to build provider plugin cache", err))
	}
	for {
		msg, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return diags.Append(rpcErrorDiag("Failed to build provider plugin cache", err))
		}
		switch evt := msg.Event.(type) {
		case *dependencies.BuildProviderPluginCache_Event_Diagnostic:
			diags = diags.Append(diagFromProto(evt.Diagnostic))
		case *dependencies.BuildProviderPluginCache_Event_FetchBegin_:
			if events.Fetching != nil {
				if provider, err := addrs.ParseProviderSourceString(evt.FetchBegin.ProviderVersion.SourceAddr); err == nil {
					events.Fetching(provider, evt.FetchBegin.ProviderVersion.Version)
				}
			}
		}
	}
	return diags
}

func (s *Session) openLockFile(ctx context.Context, bundle int64) (int64, func(), tfdiags.Diagnostics) {
	var diags tfdiags.Diagnostics
	if _, err := os.Stat(LockFilePath); os.IsNotExist(err) {
		// A configuration that uses only built-in providers doesn't need a
		// lock file at all, so we'll create an empty set of locks.
		resp, err := s.Dependencies.CreateDependencyLocks(ctx, &dependencies.CreateDependencyLocks_Request{})
		if err != nil {
			return 0, nil, diags.Append(rpcErrorDiag("Failed to create dependency locks", err))
		}
		return resp.DependencyLocksHandle, s.closeLocksFunc(ctx, resp.DependencyLocksHandle), diags
	}

	if bundle == 0 {
		var closeBundle func()
		var moreDiags tfdiags.Diagnostics
		bundle, closeBundle, moreDiags = s.openSourceBundle(ctx)
		diags = diags.Append(moreDiags)
		if moreDiags.HasErrors() {
			return 0, nil, diags
		}
		// Lock handles don't depend on the source bundle they were loaded
		// from, so it's fine to close the bundle immediately.
		defer closeBundle()
	}

	resp, err := s.Dependencies.OpenDependencyLockFile(ctx, &dependencies.OpenDependencyLockFile_Request{
		SourceBundleHandle: bundle,
		SourceAddress:      &terraform1.SourceAddress{Source: "./" + LockFilePath},
	})
	if err != nil {
		return 0, nil, diags.Append(rpcErrorDiag("Failed to open dependency lock file", err))
	}
	diags = diags.Append(diagsFromProto(resp.Diagnostics))
	return resp.DependencyLocksHandle, s.closeLocksFunc(ctx, resp.DependencyLocksHandle), diags
}

func (s *Session) closeLocksFunc(ctx context.Context, hnd int64) func() {
	return func() {
		s.Dependencies.CloseDependencyLocks(ctx, &dependencies.CloseDependencyLocks_Request{DependencyLocksHandle: hnd})
	}
}

func (s *Session) openSourceBundle(ctx context.Context) (int64, func(), tfdiags.Diagnostics) {
	var diags tfdiags.Diagnostics
	resp, err := s.Dependencies.OpenSourceBundle(ctx, &dependencies.OpenSourceBundle_Request{
		LocalPath: SourceBundleDir,
	})
	if err != nil {
		return 0, nil, diags.Append(tfdiags.Sourceless(
			tfdiags.Error,
			"Stack configuration not initialized",
			fmt.Sprintf("Failed to open the source bundle in %s: %s.\n\nRun \"terraform init\" to install the stack's dependencies.", SourceBundleDir, err),
		))
	}
	return resp.SourceBundleHandle, func() {
		s.Dependencies.CloseSourceBundle(ctx, &dependencies.CloseSourceBundle_Request{SourceBundleHandle: resp.SourceBundleHandle})
	}, diags
}

// requiredProviders finds the provider requirements of the stack
// configuration and all of its embedded stacks.
//
// The RPC API has no operation that reports a stack configuration's
// provider requirements, so this loads the configuration directly. (The
// terraform-stacks-cli plugin works around the same gap by re-parsing
// required_providers blocks itself.)
func requiredProviders() (map[addrs.Provider]providerreqs.VersionConstraints, tfdiags.Diagnostics) {
	var diags tfdiags.Diagnostics
	bundle, err := sourcebundle.OpenDir(SourceBundleDir)
	if err != nil {
		return nil, diags.Append(tfdiags.Sourceless(tfdiags.Error, "Failed to open source bundle", err.Error()))
	}
	cfg, moreDiags := stackconfig.LoadConfigDir(sourceaddrs.MustParseSource(RootSourceAddr).(sourceaddrs.FinalSource), bundle)
	diags = diags.Append(moreDiags)
	if cfg == nil {
		return nil, diags
	}

	ret := make(map[addrs.Provider]providerreqs.VersionConstraints)
	var walk func(node *stackconfig.ConfigNode)
	walk = func(node *stackconfig.ConfigNode) {
		if node.Stack.RequiredProviders != nil {
			for _, req := range node.Stack.RequiredProviders.Requirements {
				ret[req.Provider] = append(ret[req.Provider], req.VersionConstraints...)
			}
		}
		for _, child := range node.Children {
			walk(child)
		}
	}
	walk(cfg.Root)
	return ret, diags
}
