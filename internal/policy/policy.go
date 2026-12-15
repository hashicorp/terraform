// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package policy

import (
	"context"
	"path/filepath"
	"slices"

	"github.com/zclconf/go-cty/cty"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/terraform/internal/lang/marks"
	"github.com/hashicorp/terraform/internal/policy/callback"
	"github.com/hashicorp/terraform/internal/policy/proto"
)

// Client is an interface for interacting with a policy engine.
type Client interface {
	Setup(context.Context, SetupRequest) SetupResponse
	EvaluateResource(context.Context, EvaluationRequest[*proto.PolicyEvaluateResourceRequest_ResourceMetadata]) EvaluationResponse
	EvaluateProvider(context.Context, EvaluationRequest[*proto.PolicyEvaluateProviderRequest_ProviderMetadata]) EvaluationResponse
	EvaluateModule(context.Context, EvaluationRequest[*proto.PolicyEvaluateModuleRequest_ModuleMetadata]) EvaluationResponse

	// Relationships returns the relationship trees of the policies, as
	// received from Setup.
	Relationships() Relationships

	// NextGeneration starts a policy phase, and returns its generation for
	// the objects of the phase.
	NextGeneration() uint64

	// RegisterObject returns the identifier of a resource object, and
	// encodes its values once per session. It fails if the encoding fails.
	RegisterObject(obj *callback.Object) (string, error)

	Stop()
}

// Relationships are the relationship trees of the policies: per resource
// type, the relationships its policies follow, with their definitions
// inlined in every node (contract §3.2).
type Relationships struct {
	Trees []*proto.RelationshipTree

	// Incremental is set if the plugin accepts EvaluateResource calls in
	// phases, with relations sent as deltas during the walk.
	Incremental   bool
	DetailUpdates bool
	// GetResourcesTypes are the resource type patterns ("*" wildcard) whose
	// policies call getresources, which run after the walk.
	GetResourcesTypes []string
}

// CallbackService is an interface for registering a callback service with a policy engine.
type CallbackService interface {
	RegisterCallbackService(context.Context) (*callback.Server, Diagnostics)
}

type (
	SetupResponse struct {
		// serverCapabilities contains the map of a policy path to the capabilities of the server.
		serverCapabilities *proto.PolicySetupResponse_ServerCapabilities

		Relationships Relationships

		Diagnostics Diagnostics
	}

	ServerConfiguration struct {
		// File is the path to the policy file.
		File string

		// RequiredVersion is the required version of the policy file.
		RequiredVersion string
	}
)

func (s *SetupResponse) ServerConfigurations() []ServerConfiguration {
	if s.serverCapabilities == nil {
		return nil
	}
	ret := make([]ServerConfiguration, 0, len(s.serverCapabilities.Configurations))
	for file, capabilities := range s.serverCapabilities.Configurations {
		ret = append(ret, ServerConfiguration{
			File:            file,
			RequiredVersion: capabilities.RequiredVersion,
		})
	}
	return ret
}

type (
	SetupRequest struct {
		// SourceLocations is the list of source locations to load policies from.
		SourceLocations []string

		// CallbackService is the callback service to use for policy evaluation.
		CallbackService uint32

		// Entitlement, when non-nil, carries the host/token/org the plugin uses
		// to verify the calling org is entitled to policy enforcement. Nil means
		// the plugin skips the check.
		Entitlement *Entitlement
	}

	// Entitlement is the credential triple the plugin needs to call the
	// TFC/TFE entitlement-set endpoint during Setup.
	Entitlement struct {
		Host            string
		Token           string
		Org             string
		EvaluationStage EvaluationStage
	}

	// EntitlementProvider is implemented by backends that can supply a policy
	// entitlement from their configured credentials.
	EntitlementProvider interface {
		PolicyEntitlement() *Entitlement
	}

	PolicyValue struct {
		// Raw contains the Terraform value being sent to the policy engine.
		Raw cty.Value

		// RedactedPaths contains attribute paths that should be redacted when
		// displaying values from Raw.
		RedactedPaths []cty.Path
	}

	EvaluationRequest[T any] struct {
		// Target is the object being evaluated.
		Target string

		// Attrs contains the attributes of the object being evaluated.
		Attrs PolicyValue

		// PriorAttrs contains the state of the object prior to the current operation.
		PriorAttrs PolicyValue

		// Object is the resource object being evaluated, or nil for anything
		// else. Its encoded values are sent for Attrs and PriorAttrs where it
		// has them.
		Object *callback.Object

		// Meta is additional metadata required for evaluation.
		Meta T

		Callbacks callback.Functions

		// Relationships are the relations of the resource, one per
		// relationship at the top of its type's tree. Only used for resource
		// evaluations.
		Relationships []*proto.Relation

		// Phase says which enforce blocks run. In INCREMENTAL and
		// GETRESOURCES, Relationships are a delta to the subject's earlier
		// calls.
		Phase proto.Phase

		// OmitSubject is set for a later call of a subject in INCREMENTAL or
		// GETRESOURCES: the plugin has the subject from its first call, so
		// its attrs, prior attrs and metadata aren't sent again.
		OmitSubject bool
	}

	EnforcementResult struct {
		Result  EvaluateResult
		Message string
		Range   *hcl.Range
		Snippet *proto.Snippet
		Policy  *Policy

		// BlockIndex is the index of the enforce block within the policy originating policy.
		BlockIndex int32

		// LocalRange is the range of the terraform object being evaluated
		LocalRange *hcl.Range
	}

	// Policy contains information about a policy block
	Policy struct {
		Result  EvaluateResult
		Address string

		// Directory is the full path to the policy file.
		Directory string

		Filename string

		Range            *hcl.Range
		PolicySetName    string
		EnforcementLevel string
	}

	// EvaluationResponse contains response from a single Evaluate RPC request.
	EvaluationResponse struct {
		// Updates is present only for a negotiated incremental detail patch.
		Updates     *proto.PolicyEvaluateResourceResponse
		updateRange *hcl.Range
		// Overall is a result of all enforcements evaluated in a single Evaluate RPC request.
		Overall EvaluateResult

		// Enforcements is a slice of each enforce result in all the policies evaluated.
		Enforcements []EnforcementResult

		// Policies are the policies which were evaluated for the targeted resource.
		Policies []*Policy

		// A combination of Policy- and Enforcement-level diagnostics.
		Diagnostics Diagnostics

		// Identity is a structured map of the identity attributes for the resource that
		// was evaluated. It is only populated for query (list block) resources and is used
		// by downstream consumers to correlate results to rows in the UI.
		Identity map[string]string

		// ListBlockAddr is the string address of the list block that originated this
		// evaluation. It is only populated for query (list block) resources and is used
		// to group results by their originating list block.
		ListBlockAddr string
	}
)

func EvaluationFromProtoResponse(overall proto.EvaluateResult, policyDetails []*proto.PolicyEvaluationDetail) EvaluationResponse {
	ret := EvaluationResponse{
		Overall:      ResultFromProto(overall),
		Enforcements: make([]EnforcementResult, 0, len(policyDetails)),
		Diagnostics:  Diagnostics{},
		Policies:     make([]*Policy, 0),
	}
	for _, protoPolicy := range policyDetails {
		rng := protoPolicy.DefRange.ToHclRange()
		var filename string
		if rng.Filename != "" {
			filename = filepath.Base(rng.Filename)
		}

		policy := &Policy{
			Result:           ResultFromProto(protoPolicy.Result),
			Address:          protoPolicy.Address,
			Directory:        protoPolicy.File,
			PolicySetName:    protoPolicy.PolicySetName,
			Filename:         filename,
			EnforcementLevel: protoPolicy.PolicySetEnforcement,
			Range:            rng.Ptr(),
		}

		// We go through each diagnostic and attach the originating policy to it as an extra
		policyDiags := DiagsFromProto(protoPolicy.Diagnostics, policy)
		ret.Diagnostics = append(ret.Diagnostics, policyDiags...)
		ret.Policies = append(ret.Policies, policy)

		for _, enforcement := range protoPolicy.EnforceResults {
			result := EnforcementResult{
				Result:     ResultFromProto(enforcement.Result),
				Message:    enforcement.Message,
				Range:      enforcement.Range.ToHclRange().Ptr(),
				Snippet:    enforcement.Snippet,
				Policy:     policy,
				BlockIndex: enforcement.BlockIndex,
			}
			ret.Enforcements = append(ret.Enforcements, result)

			// Attach the enforce index to any diagnostics from the enforce block
			policyDiags := DiagsFromProto(enforcement.Diagnostics, policy)
			for idx := range policyDiags {
				policyDiags[idx].extra.EnforceIndex = &enforcement.BlockIndex
			}
			ret.Diagnostics = append(ret.Diagnostics, policyDiags...)
		}
	}

	return ret
}

// Empty returns true if the response indicates that the policy engine has no matched policy for the object.
func (r EvaluationResponse) Empty() bool {
	// The policy engine sends an allow result when the object has no matched policy, consequently
	// impliciting allowing it. However, such object really had no policy, and may not need to be rendered.
	if r.Overall == AllowResult && len(r.Diagnostics) == 0 && len(r.Enforcements) == 0 {
		return true
	}

	return false
}

// WithLocalRange returns a copy of the response with the local range set to the given value.
// This value typically comes from the range of the terraform object being evaluated.
func (r EvaluationResponse) WithLocalRange(localRange *hcl.Range) EvaluationResponse {
	if r.Updates != nil {
		r.updateRange = localRange
	}
	r.Diagnostics = r.Diagnostics.WithLocalRange(localRange)
	for idx := range r.Enforcements {
		r.Enforcements[idx].LocalRange = localRange
	}
	return r
}

// WithQueryMetadata returns a copy of the response annotated with the identity map and list
// block address. These fields are used by downstream consumers (UI, cloud backend) to correlate
// policy results to the specific query row that produced them.
func (r EvaluationResponse) WithQueryMetadata(identity map[string]string, listBlockAddr string) EvaluationResponse {
	r.Identity = identity
	r.ListBlockAddr = listBlockAddr
	return r
}

func ErrorEvalFromDiags(diags []*proto.Diagnostic) EvaluationResponse {
	return EvaluationResponse{
		Overall:     PolicyErrorResult,
		Diagnostics: DiagsFromProto(diags, nil),
	}
}

// CtyToPolicyValue converts a cty.Value to a PolicyValue, unmarking the value and
// extracting sensitive paths.
func CtyToPolicyValue(raw cty.Value) PolicyValue {
	raw, pvms := raw.UnmarkDeepWithPaths()
	redactedPaths, _ := marks.PathsWithMark(pvms, marks.Sensitive)
	return PolicyValue{
		Raw:           raw,
		RedactedPaths: redactedPaths,
	}
}

// resultRank orders results from the least to the most decisive, for
// merging the results of phases.
func resultRank(r EvaluateResult) int {
	switch r {
	case AllowResult:
		return 1
	case UnknownResult:
		return 2
	case PolicyErrorResult:
		return 3
	case DenyResult:
		return 4
	case SetupErrorResult:
		return 5
	default:
		return 0
	}
}

func worstResult(a, b EvaluateResult) EvaluateResult {
	if resultRank(b) > resultRank(a) {
		return b
	}
	return a
}

// MergeEvaluations merges the responses of the phases of one subject, each
// of which ran a disjoint set of enforce blocks: the worst result wins.
func MergeEvaluations(a, b EvaluationResponse) EvaluationResponse {
	ret := a
	ret.Overall = worstResult(a.Overall, b.Overall)
	ret.Enforcements = append(slices.Clone(a.Enforcements), b.Enforcements...)
	ret.Diagnostics = append(slices.Clone(a.Diagnostics), b.Diagnostics...)
	ret.Policies = slices.Clone(a.Policies)
	byAddr := make(map[policyDetailKey]*Policy, len(a.Policies))
	for _, p := range a.Policies {
		byAddr[policyDetailKey{p.Directory, p.Address}] = p
	}
	for _, p := range b.Policies {
		if q, ok := byAddr[policyDetailKey{p.Directory, p.Address}]; ok {
			q.Result = worstResult(q.Result, p.Result)
			p.Result = q.Result
			continue
		}
		ret.Policies = append(ret.Policies, p)
	}
	return ret
}
