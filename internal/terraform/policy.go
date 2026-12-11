// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package terraform

import (
	"context"
	"fmt"
	"iter"
	"log"

	"github.com/zclconf/go-cty/cty"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/hashicorp/terraform/internal/addrs"
	"github.com/hashicorp/terraform/internal/configs"
	"github.com/hashicorp/terraform/internal/configs/configschema"
	"github.com/hashicorp/terraform/internal/plans"
	"github.com/hashicorp/terraform/internal/policy"
	"github.com/hashicorp/terraform/internal/policy/callback"
	"github.com/hashicorp/terraform/internal/policy/proto"
	"github.com/hashicorp/terraform/internal/providers"
	"github.com/hashicorp/terraform/internal/states"
)

// evaluatePolicies evaluates the policies of a resource instance. obj is the
// resource object, or nil for a discovered resource of a query, and
// relations are its relations, or nil if the walk relates no instances. With
// omitSubject, a later call of an incremental subject, the subject's values
// aren't sent again.
func evaluatePolicies(ctx EvalContext, target addrs.AbsResourceInstance, config *configs.Resource, attrs, priorAttrs cty.Value, meta *proto.PolicyEvaluateResourceRequest_ResourceMetadata, obj *callback.Object, callbacks callback.Functions, relations []*proto.Relation, phase proto.Phase, omitSubject bool) policy.EvaluationResponse {
	// We want a per-resource parent span so we can reason about the evaluation of individual
	// resources in the trace
	evalCtx := ctx.StopCtx()
	if pg := ctx.PolicyGraph(); pg != nil {
		if phaseSpan := pg.span; phaseSpan != nil {
			evalCtx = trace.ContextWithSpan(evalCtx, phaseSpan)
		}
	}

	result := ctx.PolicyClient().EvaluateResource(evalCtx, policy.EvaluationRequest[*proto.PolicyEvaluateResourceRequest_ResourceMetadata]{
		Target:        target.Resource.Resource.Type,
		Attrs:         policy.CtyToPolicyValue(attrs),
		PriorAttrs:    policy.CtyToPolicyValue(priorAttrs),
		Object:        obj,
		Meta:          meta,
		Callbacks:     callbacks,
		Relationships: relations,
		Phase:         phase,
		OmitSubject:   omitSubject,
	})

	// Do a nil check because orphaned resources do not have a config, so we can't provide source information
	// for such errors.
	if config != nil {
		result = result.WithLocalRange(config.DeclRange.Ptr())
	}

	return result
}

// getResourcesForPolicyCallback returns the getresources callback. Its
// matches are the objects of the candidates table (contract §3.4), whose
// values keep their marks.
func getResourcesForPolicyCallback(ctx EvalContext, walkOperation walkOperation, provider providers.Interface, schema providers.GetProviderSchemaResponse, config *configs.Config) func(callbackCtx context.Context, target string, attrs cty.Value) ([]callback.Resource, bool, error) {
	return func(c context.Context, target string, attrs cty.Value) ([]callback.Resource, bool, error) {
		_, span := tracer().Start(c, "policy.callback.getResources", trace.WithAttributes(
			attribute.String("policy.callback.getResources.type", target),
		))
		defer span.End()

		pg := ctx.PolicyGraph()
		if pg == nil {
			pg = newPolicySubgraph()
		}
		found := make([]callback.Resource, 0)
		var filterMap map[string]cty.Value
		if !attrs.IsNull() {
			filterMap = attrs.AsValueMap()
		}
		var isPartialResult bool
		config.DeepEach(func(c *configs.Config) {
			state := ctx.State()
			for _, resource := range c.Module.ManagedResources {
				if resource.Type != target {
					continue
				}
				addr := resource.Addr().InModule(c.Path)
				schema := schema.SchemaForResourceAddr(addr.Resource)

				// Before checking the data to see if there is a match, check if
				// there is a deferral for this address.
				//
				// If there is a deferral, we can't use the data to determine if
				// there is a match so we'll indicate the callback return is a
				// partial result. Since we don't have a module instance, check
				// deferrals from the root instance scope indicating we can
				// depend on anything.
				deferred := ctx.Deferrals().DependenciesDeferred(addrs.RootModuleInstance, []addrs.ConfigResource{addr})
				if deferred {
					isPartialResult = true
					continue
				}

				// Now we implement a generator function that yields resource instances
				// from either the state or the config, depending on the walk operation.
				var resourcesSeq iter.Seq[callback.Resource]
				if walkOperation == walkApply {
					// Read each config resource instance from the state, decoding it into a cty.Value
					resourcesSeq = states.ReadEachConfigResourceInstance(state, addr, func(instAddr addrs.AbsResourceInstance, inst *states.ResourceInstance) (callback.Resource, bool) {
						if inst.Current == nil {
							return callback.Resource{}, false
						}
						rsc, err := inst.Current.Decode(schema)
						if err != nil {
							log.Printf("[ERROR] getresources: failed to decode resource %q: %v", addr, err)
							return callback.Resource{}, false
						}
						rs := state.Resource(instAddr.ContainingResource())
						if rs == nil {
							return callback.Resource{}, false
						}
						spec := policyObjectSpec{addr: instAddr, provider: rs.ProviderConfig, op: proto.Operation_NO_OP}
						prior := cty.NilVal
						if change := pg.appliedChange(instAddr, states.NotDeposed); change != nil {
							if op, ok := policyChangeOperation(change.Action); ok {
								spec.op = op
								if op != proto.Operation_CREATE {
									prior = change.Before
								}
							}
						}
						return callback.Resource{Value: rsc.Value, Object: pg.callbackObject(spec, rsc.Value, prior, schema.Body)}, true
					})
				} else {
					// Read each config resource change from the plan, returning the corresponding cty.Value
					resourcesSeq = func(yield func(callback.Resource) bool) {
						for change := range plans.ReadInstancesForConfigResource(ctx.Changes(), addr) {
							op, ok := policyChangeOperation(change.Action)
							if !ok || change.DeposedKey != states.NotDeposed {
								// Deletes leave no object to match.
								continue
							}
							prior := change.Before
							if op == proto.Operation_CREATE {
								prior = cty.NilVal
							}
							spec := policyObjectSpec{addr: change.Addr, provider: change.ProviderAddr, op: op}
							if !yield(callback.Resource{Value: change.After, Object: pg.callbackObject(spec, change.After, prior, schema.Body)}) {
								return
							}
						}
					}
				}

				for resource := range resourcesSeq {
					matched, unknown := resourceMatchesFilter(addr, schema.Body, filterMap, resource.Value)
					if matched {
						found = append(found, resource)
						continue
					}

					// If the filtered attribute for matching is unknown for this resource instance,
					// we can't determine whether it matches, so we'll mark the whole callback result as incomplete.
					// We still continue to the next resource instance, so that we return all known objects as well.
					isPartialResult = isPartialResult || unknown
				}
			}
		})
		span.SetAttributes(attribute.String("policy.callback.getResources.result_count", fmt.Sprintf("%d", len(found))))
		return found, isPartialResult, nil
	}
}

func getDataSourceForPolicyCallback(ctx EvalContext, provider providers.Interface, schema providers.GetProviderSchemaResponse) func(callbackCtx context.Context, datasource string, attrs cty.Value) (cty.Value, bool, error) {
	return func(c context.Context, target string, attrs cty.Value) (cty.Value, bool, error) {
		_, span := tracer().Start(c, "policy.callback.getDataSource", trace.WithAttributes(
			attribute.String("policy.callback.getDataSource.type", target),
		))
		defer span.End()
		if datasource, ok := schema.DataSources[target]; ok {
			configVal, err := datasource.Body.CoerceValue(attrs)
			if err != nil {
				return cty.NilVal, false, fmt.Errorf("invalid attributes for %q: %w", target, err)
			}

			validateResp := provider.ValidateDataResourceConfig(providers.ValidateDataResourceConfigRequest{
				TypeName: target,
				Config:   configVal,
			})
			if err := validateResp.Diagnostics.Err(); err != nil {
				return cty.NilVal, false, fmt.Errorf("failed to validate data source configuration: %s", err)
			}

			meta := cty.NilVal
			if schema.ProviderMeta.Body != nil {
				meta = cty.NullVal(schema.ProviderMeta.Body.ImpliedType())
			}

			readResp := provider.ReadDataSource(providers.ReadDataSourceRequest{
				TypeName:           target,
				Config:             configVal,
				ClientCapabilities: ctx.ClientCapabilities(),
				ProviderMeta:       meta,
			})
			if err := readResp.Diagnostics.Err(); err != nil {
				return cty.NilVal, false, fmt.Errorf("failed to read data source: %s", err)
			}

			// If the data source indicates deferral (which would be unlikely here), we need to pass that info back to the caller
			deferred := false
			if readResp.Deferred != nil {
				// If we don't support deferrals, but the provider reports a deferral, we should emit an error.
				if !ctx.Deferrals().DeferralAllowed() {
					return cty.NilVal, false, fmt.Errorf("failed to read data source: "+
						"The provider signaled a deferred action for %s, but in this context deferrals are disabled. "+
						"This is a bug in the provider, please file an issue with the provider developers.", target)
				}

				deferred = true
			}

			return readResp.State, deferred, nil
		}
		return cty.NilVal, false, fmt.Errorf("no data source found for %s", target)
	}
}

// resourceMatchesFilter returns whether the given resource matches the given filter attributes and/or if the filter attributes are unknown for the resource.
func resourceMatchesFilter(addr addrs.ConfigResource, schema *configschema.Block, filterAttrs map[string]cty.Value, resource cty.Value) (matches, unknown bool) {
	if resource.IsNull() {
		// if the resource is null, then it doesn't match anything
		return false, false
	}
	if len(filterAttrs) == 0 {
		// if the filter is null, then match everything
		return true, false
	}

	sawUnknown := false

	attrTypes := resource.Type().AttributeTypes()
	for name, attr := range filterAttrs {
		if _, ok := attrTypes[name]; !ok {
			return false, false
		}

		equals := attr.Equals(resource.GetAttr(name))
		if !equals.IsKnown() {
			// If the filtered attribute for matching is unknown for this resource instance, we
			// can't determine whether it matches, so we track that we saw an unknown attribute and continue to check other attributes.
			// This lets false matches take precedence over the unknown result, since we can still determine that the resource does not match.
			sawUnknown = true
			continue
		}

		if equals.False() {
			log.Printf("[DEBUG] attribute %q does not match in resource %q", name, addr.String())
			// an attribute mismatch means we can't match this resource
			return false, false
		}
	}

	// We saw an unknown attribute, and no other attributes mismatched, so we can't determine whether the resource matches.
	if sawUnknown {
		return false, true
	}

	return true, false
}
