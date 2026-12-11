// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package stacksce

import (
	"context"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/apparentlymart/go-versions/versions"
	"github.com/hashicorp/go-slug/sourceaddrs"
	"github.com/hashicorp/go-slug/sourcebundle"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	hcljson "github.com/hashicorp/hcl/v2/json"
	tfaddr "github.com/hashicorp/terraform-registry-address"
	"github.com/hashicorp/terraform-svchost/disco"
	"github.com/zclconf/go-cty/cty"

	"github.com/hashicorp/terraform/internal/rpcapi/terraform1"
	"github.com/hashicorp/terraform/internal/rpcapi/terraform1/packages"
	"github.com/hashicorp/terraform/internal/tfdiags"
)

// BuildSourceBundle is a port of "terraform stacks init", which builds a
// source bundle containing every remote package that the stack configuration
// in the current working directory depends on, writing it to SourceBundleDir.
func (s *Session) BuildSourceBundle(ctx context.Context, services *disco.Disco, onFetch func(source string)) tfdiags.Diagnostics {
	var diags tfdiags.Diagnostics

	if err := os.RemoveAll(SourceBundleDir); err != nil {
		return diags.Append(tfdiags.Sourceless(tfdiags.Error, "Failed to clean source bundle directory", err.Error()))
	}
	if err := os.MkdirAll(SourceBundleDir, 0o755); err != nil {
		return diags.Append(tfdiags.Sourceless(tfdiags.Error, "Failed to create source bundle directory", err.Error()))
	}

	fetcher := &bundleFetcher{
		session:    s,
		components: newComponentRegistryClient(services),
		onFetch:    onFetch,
	}
	builder, err := sourcebundle.NewBuilder(SourceBundleDir, fetcher, fetcher)
	if err != nil {
		return diags.Append(tfdiags.Sourceless(tfdiags.Error, "Failed to initialize source bundle", err.Error()))
	}

	finder := &dependencyFinder{}
	visited := map[string]bool{".": true}
	fringe := []string{"."}
	for len(fringe) > 0 {
		current := fringe[0]
		fringe = fringe[1:]

		info, err := os.Stat(current)
		if err != nil || !info.IsDir() {
			diags = diags.Append(tfdiags.Sourceless(tfdiags.Error, "Failed to read configuration directory", fmt.Sprintf("Could not open configuration directory %s.", current)))
			continue
		}
		moreDiags := findDependencies(os.DirFS(current), ".", dependencyCallbacks{
			remote: func(src sourceaddrs.RemoteSource) {
				diags = diags.Append(bundleDiags(builder.AddRemoteSource(ctx, src, finder)))
			},
			registry: func(src sourceaddrs.RegistrySource, vs versions.Set) {
				diags = diags.Append(bundleDiags(builder.AddRegistrySource(ctx, src, vs, finder)))
			},
			component: func(src sourceaddrs.ComponentSource, vs versions.Set) {
				diags = diags.Append(bundleDiags(builder.AddComponentSource(ctx, src, vs, finder)))
			},
			local: func(src sourceaddrs.LocalSource) {
				resolved := filepath.Clean(filepath.Join(current, filepath.FromSlash(src.RelativePath())))
				if visited[resolved] {
					return
				}
				visited[resolved] = true
				fringe = append(fringe, resolved)
			},
		})
		diags = diags.Append(bundleDiags(moreDiags))
	}
	diags = diags.Append(fetcher.diags)
	if diags.HasErrors() {
		return diags
	}

	if _, err := builder.Close(); err != nil {
		diags = diags.Append(tfdiags.Sourceless(tfdiags.Error, "Failed to create source bundle", err.Error()))
	}
	return diags
}

type bundleFetcher struct {
	session    *Session
	components *componentRegistryClient
	onFetch    func(source string)
	diags      tfdiags.Diagnostics
}

var _ sourcebundle.PackageFetcher = (*bundleFetcher)(nil)
var _ sourcebundle.RegistryClient = (*bundleFetcher)(nil)

func (f *bundleFetcher) FetchSourcePackage(ctx context.Context, sourceType string, u *url.URL, targetDir string) (sourcebundle.FetchSourcePackageResponse, error) {
	if f.onFetch != nil {
		f.onFetch(u.String())
	}
	// The RPC API can only install into a directory that doesn't exist yet.
	os.RemoveAll(targetDir)
	defer os.MkdirAll(targetDir, 0o755)

	resp, err := f.session.Packages.FetchModulePackage(ctx, &packages.FetchModulePackage_Request{
		CacheDir: targetDir,
		Url:      fmt.Sprintf("%s::%s", sourceType, u.String()),
	})
	if err != nil {
		return sourcebundle.FetchSourcePackageResponse{}, err
	}
	f.diags = f.diags.Append(diagsFromProto(resp.Diagnostics))
	return sourcebundle.FetchSourcePackageResponse{PackageMeta: &sourcebundle.PackageMeta{}}, nil
}

func (f *bundleFetcher) ModulePackageVersions(ctx context.Context, pkg tfaddr.ModulePackage) (sourcebundle.ModulePackageVersionsResponse, error) {
	resp, err := f.session.Packages.ModulePackageVersions(ctx, &packages.ModulePackageVersions_Request{
		SourceAddr: pkg.String(),
	})
	if err != nil {
		return sourcebundle.ModulePackageVersionsResponse{}, err
	}
	f.diags = f.diags.Append(diagsFromProto(resp.Diagnostics))
	var ret sourcebundle.ModulePackageVersionsResponse
	for _, v := range resp.Versions {
		parsed, err := versions.ParseVersion(v)
		if err != nil {
			continue
		}
		ret.Versions = append(ret.Versions, sourcebundle.ModulePackageInfo{Version: parsed})
	}
	return ret, nil
}

func (f *bundleFetcher) ModulePackageSourceAddr(ctx context.Context, pkg tfaddr.ModulePackage, version versions.Version) (sourcebundle.ModulePackageSourceAddrResponse, error) {
	resp, err := f.session.Packages.ModulePackageSourceAddr(ctx, &packages.ModulePackageSourceAddr_Request{
		SourceAddr: pkg.String(),
		Version:    version.String(),
	})
	if err != nil {
		return sourcebundle.ModulePackageSourceAddrResponse{}, err
	}
	f.diags = f.diags.Append(diagsFromProto(resp.Diagnostics))
	for _, d := range resp.Diagnostics {
		if d.Severity == terraform1.Diagnostic_ERROR {
			return sourcebundle.ModulePackageSourceAddrResponse{}, fmt.Errorf("failed to resolve %s@%s", pkg, version)
		}
	}
	addr, err := sourceaddrs.ParseRemoteSource(resp.Url)
	return sourcebundle.ModulePackageSourceAddrResponse{SourceAddr: addr}, err
}

func (f *bundleFetcher) ComponentPackageVersions(ctx context.Context, pkg tfaddr.ComponentPackage) (sourcebundle.ComponentPackageVersionsResponse, error) {
	return f.components.ComponentPackageVersions(ctx, pkg)
}

func (f *bundleFetcher) ComponentPackageSourceAddr(ctx context.Context, pkg tfaddr.ComponentPackage, version versions.Version) (sourcebundle.ComponentPackageSourceAddrResponse, error) {
	return f.components.ComponentPackageSourceAddr(ctx, pkg, version)
}

type dependencyFinder struct{}

var _ sourcebundle.DependencyFinder = (*dependencyFinder)(nil)

func (d *dependencyFinder) FindDependencies(fsys fs.FS, subPath string, deps *sourcebundle.Dependencies) sourcebundle.Diagnostics {
	return findDependencies(fsys, subPath, dependencyCallbacks{
		remote: func(src sourceaddrs.RemoteSource) {
			deps.AddRemoteSource(src, d)
		},
		registry: func(src sourceaddrs.RegistrySource, vs versions.Set) {
			deps.AddRegistrySource(src, vs, d)
		},
		component: func(src sourceaddrs.ComponentSource, vs versions.Set) {
			deps.AddComponentSource(src, vs, d)
		},
		local: func(src sourceaddrs.LocalSource) {
			deps.AddLocalSource(src, d)
		},
	})
}

type dependencyCallbacks struct {
	remote    func(sourceaddrs.RemoteSource)
	registry  func(sourceaddrs.RegistrySource, versions.Set)
	component func(sourceaddrs.ComponentSource, versions.Set)
	local     func(sourceaddrs.LocalSource)
}

func findDependencies(fsys fs.FS, subPath string, cb dependencyCallbacks) sourcebundle.Diagnostics {
	var diags sourcebundle.Diagnostics
	subPath = path.Clean(subPath)
	entries, err := fs.ReadDir(fsys, subPath)
	if err != nil {
		return append(diags, bundleError("Failed to read configuration directory", fmt.Sprintf("Could not open configuration directory %s: %s.", subPath, err)))
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		switch {
		case strings.HasSuffix(name, ".tf") || strings.HasSuffix(name, ".tf.json"):
			findDependenciesInFile(fsys, path.Join(subPath, name), cb, map[string]bool{"module": false})
		case strings.HasSuffix(name, ".tfcomponent.hcl") || strings.HasSuffix(name, ".tfcomponent.json"):
			findDependenciesInFile(fsys, path.Join(subPath, name), cb, map[string]bool{"stack": true, "component": true})
		}
	}
	return diags
}

func findDependenciesInFile(fsys fs.FS, filename string, cb dependencyCallbacks, blockTypes map[string]bool) {
	src, err := fs.ReadFile(fsys, filename)
	if err != nil {
		return
	}
	var f *hcl.File
	if strings.HasSuffix(filename, ".json") {
		f, _ = hcljson.Parse(src, filename)
	} else {
		f, _ = hclsyntax.ParseConfig(src, filename, hcl.InitialPos)
	}
	if f == nil {
		return
	}

	schema := &hcl.BodySchema{}
	for blockType := range blockTypes {
		schema.Blocks = append(schema.Blocks, hcl.BlockHeaderSchema{Type: blockType, LabelNames: []string{"name"}})
	}
	content, _, _ := f.Body.PartialContent(schema)
	for _, block := range content.Blocks {
		attrs, _, _ := block.Body.PartialContent(&hcl.BodySchema{
			Attributes: []hcl.AttributeSchema{{Name: "source", Required: true}, {Name: "version"}},
		})
		sourceAttr, ok := attrs.Attributes["source"]
		if !ok {
			continue
		}
		sourceVal, diags := sourceAttr.Expr.Value(nil)
		if diags.HasErrors() || !sourceVal.Type().Equals(cty.String) || sourceVal.IsNull() || !sourceVal.IsKnown() {
			continue
		}
		source, err := sourceaddrs.ParseSource(sourceVal.AsString())
		if err != nil {
			continue
		}

		allowed := versions.All
		if versionAttr, ok := attrs.Attributes["version"]; ok {
			versionVal, diags := versionAttr.Expr.Value(nil)
			if !diags.HasErrors() && versionVal.Type().Equals(cty.String) && !versionVal.IsNull() && versionVal.IsKnown() {
				if vs, err := versions.MeetingConstraintsStringRuby(versionVal.AsString()); err == nil {
					allowed = vs
				}
			}
		}

		switch source := source.(type) {
		case sourceaddrs.LocalSource:
			cb.local(source)
		case sourceaddrs.RemoteSource:
			cb.remote(source)
		case sourceaddrs.RegistrySource:
			cb.registry(source, allowed)
		case sourceaddrs.ComponentSource:
			cb.component(source, allowed)
		}
	}
}

type bundleDiag struct {
	severity        sourcebundle.DiagSeverity
	summary, detail string
}

func (d bundleDiag) Severity() sourcebundle.DiagSeverity { return d.severity }
func (d bundleDiag) Description() sourcebundle.DiagDescription {
	return sourcebundle.DiagDescription{Summary: d.summary, Detail: d.detail}
}
func (d bundleDiag) Source() sourcebundle.DiagSource { return sourcebundle.DiagSource{} }
func (d bundleDiag) ExtraInfo() any                  { return nil }

func bundleError(summary, detail string) sourcebundle.Diagnostic {
	return bundleDiag{severity: sourcebundle.DiagError, summary: summary, detail: detail}
}

func bundleDiags(in sourcebundle.Diagnostics) tfdiags.Diagnostics {
	var diags tfdiags.Diagnostics
	for _, d := range in {
		severity := tfdiags.Error
		if d.Severity() == sourcebundle.DiagWarning {
			severity = tfdiags.Warning
		}
		desc := d.Description()
		diags = diags.Append(tfdiags.Sourceless(severity, desc.Summary, desc.Detail))
	}
	return diags
}
