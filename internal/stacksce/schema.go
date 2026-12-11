// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package stacksce

import (
	"context"
	"fmt"

	"github.com/zclconf/go-cty/cty"

	"github.com/hashicorp/terraform/internal/addrs"
	"github.com/hashicorp/terraform/internal/configs/configschema"
	"github.com/hashicorp/terraform/internal/providers"
	"github.com/hashicorp/terraform/internal/rpcapi/terraform1/dependencies"
	"github.com/hashicorp/terraform/internal/terraform"
)

// ProviderSchemas fetches the schemas of every provider selected in the
// dependency lock file, plus the built-in providers, using the same RPC
// calls that tfc-agent uses to gather schemas during prepare.
func (p *Prepared) ProviderSchemas(ctx context.Context) (*terraform.Schemas, error) {
	if p.schemas != nil {
		return p.schemas, nil
	}
	ret := &terraform.Schemas{
		Providers: make(map[addrs.Provider]providers.ProviderSchema),
	}

	type wanted struct {
		addr, version string
	}
	var all []wanted
	for _, pkg := range p.SelectedProviders {
		all = append(all, wanted{pkg.SourceAddr, pkg.Version})
	}
	builtins, err := p.s.Dependencies.GetBuiltInProviders(ctx, &dependencies.GetBuiltInProviders_Request{})
	if err != nil {
		return nil, err
	}
	for _, pkg := range builtins.AvailableProviders {
		all = append(all, wanted{pkg.SourceAddr, ""})
	}

	for _, w := range all {
		addr, diags := addrs.ParseProviderSourceString(w.addr)
		if diags.HasErrors() {
			return nil, diags.Err()
		}
		resp, err := p.s.Dependencies.GetProviderSchema(ctx, &dependencies.GetProviderSchema_Request{
			ProviderAddr:        w.addr,
			ProviderVersion:     w.version,
			ProviderCacheHandle: p.ProviderCache,
		})
		if err != nil {
			return nil, fmt.Errorf("loading schema for %s: %w", w.addr, err)
		}
		ret.Providers[addr] = providerSchemaFromProto(resp.Schema)
	}
	p.schemas = ret
	return ret, nil
}

func providerSchemaFromProto(s *dependencies.ProviderSchema) providers.ProviderSchema {
	ret := providers.ProviderSchema{
		Provider:      providers.Schema{Body: schemaBlockFromProto(s.GetProviderConfig().GetBlock())},
		ResourceTypes: make(map[string]providers.Schema, len(s.ManagedResourceTypes)),
		DataSources:   make(map[string]providers.Schema, len(s.DataResourceTypes)),
		Actions:       make(map[string]providers.ActionSchema, len(s.ActionTypes)),
	}
	for name, at := range s.ActionTypes {
		ret.Actions[name] = providers.ActionSchema{ConfigSchema: schemaBlockFromProto(at.GetSchema().GetBlock())}
	}
	for name, rt := range s.ManagedResourceTypes {
		ret.ResourceTypes[name] = providers.Schema{Body: schemaBlockFromProto(rt.GetBlock())}
	}
	for name, dt := range s.DataResourceTypes {
		ret.DataSources[name] = providers.Schema{Body: schemaBlockFromProto(dt.GetBlock())}
	}
	return ret
}

func schemaBlockFromProto(b *dependencies.Schema_Block) *configschema.Block {
	ret := &configschema.Block{
		Attributes: make(map[string]*configschema.Attribute),
		BlockTypes: make(map[string]*configschema.NestedBlock),
	}
	if b == nil {
		return ret
	}
	ret.Deprecated = b.Deprecated
	for _, a := range b.Attributes {
		ret.Attributes[a.Name] = schemaAttributeFromProto(a)
	}
	for _, nb := range b.BlockTypes {
		ret.BlockTypes[nb.TypeName] = &configschema.NestedBlock{
			Block:   *schemaBlockFromProto(nb.Block),
			Nesting: blockNestingFromProto(nb.Nesting),
		}
	}
	return ret
}

func schemaAttributeFromProto(a *dependencies.Schema_Attribute) *configschema.Attribute {
	ret := &configschema.Attribute{
		Required:   a.Required,
		Optional:   a.Optional,
		Computed:   a.Computed,
		Sensitive:  a.Sensitive,
		Deprecated: a.Deprecated,
	}
	if a.NestedType != nil {
		obj := &configschema.Object{
			Attributes: make(map[string]*configschema.Attribute, len(a.NestedType.Attributes)),
			Nesting:    objectNestingFromProto(a.NestedType.Nesting),
		}
		for _, na := range a.NestedType.Attributes {
			obj.Attributes[na.Name] = schemaAttributeFromProto(na)
		}
		ret.NestedType = obj
	} else {
		ty, err := ctyTypeFromJSON(a.Type)
		if err != nil {
			ty = cty.DynamicPseudoType
		}
		ret.Type = ty
	}
	return ret
}

func ctyTypeFromJSON(src []byte) (cty.Type, error) {
	var ty cty.Type
	err := ty.UnmarshalJSON(src)
	return ty, err
}

func blockNestingFromProto(n dependencies.Schema_NestedBlock_NestingMode) configschema.NestingMode {
	switch n {
	case dependencies.Schema_NestedBlock_SINGLE:
		return configschema.NestingSingle
	case dependencies.Schema_NestedBlock_GROUP:
		return configschema.NestingGroup
	case dependencies.Schema_NestedBlock_LIST:
		return configschema.NestingList
	case dependencies.Schema_NestedBlock_SET:
		return configschema.NestingSet
	case dependencies.Schema_NestedBlock_MAP:
		return configschema.NestingMap
	default:
		return configschema.NestingSingle
	}
}

func objectNestingFromProto(n dependencies.Schema_Object_NestingMode) configschema.NestingMode {
	switch n {
	case dependencies.Schema_Object_LIST:
		return configschema.NestingList
	case dependencies.Schema_Object_SET:
		return configschema.NestingSet
	case dependencies.Schema_Object_MAP:
		return configschema.NestingMap
	default:
		return configschema.NestingSingle
	}
}
