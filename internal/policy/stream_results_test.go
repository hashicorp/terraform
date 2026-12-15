// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package policy

import (
	"testing"

	"github.com/hashicorp/terraform/internal/policy/proto"
)

func TestStreamResultsIndependentFindingAndSnapshot(t *testing.T) {
	const deny = proto.EvaluateResult_DENY_EVALUATE_RESULT
	const allow = proto.EvaluateResult_ALLOW_EVALUATE_RESULT
	d := func(file string, final bool, blocks ...*proto.EnforceBlockResult) *proto.PolicyEvaluationDetail {
		return &proto.PolicyEvaluationDetail{File: file, Address: "same", Result: deny, Final: final, EnforceResults: blocks}
	}
	block := func(i int32, final bool, message string) *proto.EnforceBlockResult {
		return &proto.EnforceBlockResult{BlockIndex: i, Result: deny, Message: message, Final: final,
			Diagnostics: []*proto.Diagnostic{{Severity: proto.Severity_WARNING, Summary: message}}}
	}
	var stream StreamResults
	send := func(details ...*proto.PolicyEvaluationDetail) EvaluationResponse {
		return stream.Apply(EvaluationResponse{Updates: &proto.PolicyEvaluateResourceResponse{
			DetailDelta: true, Result: deny, PolicyDetails: details}}, true)
	}
	early := send(d("a", true, block(0, true, "immutable")), d("b", false, block(0, true, "fixed"), block(1, false, "pending")), d("temporary", false))
	if len(early.Policies) != 1 || early.Policies[0].Directory != "a" || len(early.Enforcements) != 2 || len(early.Diagnostics) != 2 {
		t.Fatalf("premature policy summary or missing independent diagnostic: %#v", early)
	}
	update := send(d("b", false, block(0, true, "fixed"), block(1, false, "revised")),
		&proto.PolicyEvaluationDetail{File: "temporary", Address: "same", Removed: true})
	if len(update.Diagnostics)+len(update.Policies)+len(update.Enforcements) != 0 {
		t.Fatal("duplicate early finding")
	}
	full := stream.Snapshot()
	if len(full.Policies) != 2 || len(full.Diagnostics) != 3 || len(full.Enforcements) != 3 {
		t.Fatalf("legacy snapshot lost or duplicated a result: %#v", full)
	}
	post := EvaluationFromProtoResponse(allow, []*proto.PolicyEvaluationDetail{{File: "b", Address: "same", Result: allow,
		EnforceResults: []*proto.EnforceBlockResult{{BlockIndex: 2, Result: allow}}}})
	rest := stream.Remaining(MergeEvaluations(full, post))
	if len(rest.Policies) != 1 || rest.Policies[0].Directory != "b" || rest.Policies[0].Result != DenyResult ||
		len(rest.Enforcements) != 2 || len(rest.Diagnostics) != 1 || rest.Diagnostics[0].Description().Summary != "revised" {
		t.Fatalf("wrong final display after getresources: %#v", rest)
	}
}

func TestStreamResultsMissingPatchFailsClosed(t *testing.T) {
	var s StreamResults
	s.Apply(EvaluationResponse{Updates: &proto.PolicyEvaluateResourceResponse{DetailDelta: true,
		PolicyDetails: []*proto.PolicyEvaluationDetail{{Address: "known", Final: true, Result: proto.EvaluateResult_DENY_EVALUATE_RESULT},
			{Address: "pending", Result: proto.EvaluateResult_UNKNOWN_EVALUATE_RESULT}}}}, true)
	s.Apply(EvaluationResponse{Overall: PolicyErrorResult, Diagnostics: Diagnostics{NewErrorDiagnostic("RPC failed", "", PolicyErrorResult)}}, true)
	s.Apply(EvaluationResponse{Updates: &proto.PolicyEvaluateResourceResponse{DetailDelta: true, Result: proto.EvaluateResult_ALLOW_EVALUATE_RESULT}}, true)
	if full := s.Snapshot(); full.Overall != PolicyErrorResult || len(full.Diagnostics) != 1 ||
		len(full.Policies) != 1 || full.Policies[0].Address != "known" || full.Policies[0].Result != DenyResult {
		t.Fatal("a lost patch must retain confirmed findings and the RPC error, but not pending results")
	}
}
