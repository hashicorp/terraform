// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package policy

import (
	"cmp"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/terraform/internal/policy/proto"
)

type policyDetailKey struct{ file, address string }
type findingKey struct {
	policyDetailKey
	block int32 // -1 is the whole policy
}

// StreamResults belongs to one subject and has one writer. Only opted-in
// display hooks see partial results; other hooks still see a single snapshot.
type StreamResults struct {
	details    map[policyDetailKey]*proto.PolicyEvaluationDetail
	shown      map[findingKey]bool
	overall    proto.EvaluateResult
	localRange *hcl.Range
	failure    *EvaluationResponse
}

func decided(r proto.EvaluateResult) bool {
	return r == proto.EvaluateResult_ALLOW_EVALUATE_RESULT || r == proto.EvaluateResult_DENY_EVALUATE_RESULT
}

// Apply replaces complete details, including diagnostic-only changes. No
// message means unchanged. A lost patch cannot safely be recovered by applying
// a later patch, so keep the RPC error through finalization instead.
func (s *StreamResults) Apply(update EvaluationResponse, publish bool) (early EvaluationResponse) {
	if s.failure != nil {
		return
	}
	if update.Updates == nil {
		s.failure = &update
		return
	}
	s.overall, s.localRange = update.Updates.Result, update.updateRange
	if s.details == nil {
		s.details = make(map[policyDetailKey]*proto.PolicyEvaluationDetail)
		s.shown = make(map[findingKey]bool)
	}
	for _, d := range update.Updates.PolicyDetails {
		key := policyDetailKey{d.File, d.Address}
		if d.Removed {
			delete(s.details, key)
			continue
		}
		s.details[key] = d
		whole := findingKey{key, -1}
		if !publish || s.shown[whole] {
			continue
		}
		final := d.Final && decided(d.Result)
		var blocks map[int32]bool
		for _, b := range d.EnforceResults {
			if (final || (b.Final && decided(b.Result))) && !s.shown[findingKey{key, b.BlockIndex}] {
				if blocks == nil {
					blocks = make(map[int32]bool)
				}
				blocks[b.BlockIndex] = true
			}
		}
		if !final && len(blocks) == 0 {
			continue
		}
		r := EvaluationFromProtoResponse(d.Result, []*proto.PolicyEvaluationDetail{d}).WithLocalRange(s.localRange)
		if r.Empty() {
			continue
		}
		r = selectFindings(r, func(_ policyDetailKey, index int32) bool {
			if index < 0 {
				return final
			}
			return blocks[index]
		})
		early.Policies = append(early.Policies, r.Policies...)
		early.Enforcements = append(early.Enforcements, r.Enforcements...)
		early.Diagnostics = append(early.Diagnostics, r.Diagnostics...)
		if final {
			s.shown[whole] = true
		} else {
			for i := range blocks {
				s.shown[findingKey{key, i}] = true
			}
		}
	}
	return
}

func (s *StreamResults) Snapshot() EvaluationResponse {
	details := make([]*proto.PolicyEvaluationDetail, 0, len(s.details))
	for _, d := range s.details {
		details = append(details, d)
	}
	slices.SortFunc(details, func(a, b *proto.PolicyEvaluationDetail) int {
		return cmp.Or(strings.Compare(a.File, b.File), strings.Compare(a.Address, b.Address))
	})
	if s.failure == nil {
		return EvaluationFromProtoResponse(s.overall, details).WithLocalRange(s.localRange)
	}
	// A missing update invalidates pending conclusions, but cannot undo a
	// previously certified final finding. Preserve it for aggregate hooks.
	out := *s.failure
	for _, d := range details {
		full := EvaluationFromProtoResponse(d.Result, []*proto.PolicyEvaluationDetail{d}).WithLocalRange(s.localRange)
		if !d.Final {
			blocks := make(map[int32]bool)
			for _, b := range d.EnforceResults {
				blocks[b.BlockIndex] = b.Final && decided(b.Result)
			}
			full = selectFindings(full, func(_ policyDetailKey, i int32) bool { return i >= 0 && blocks[i] })
			full.Overall = InvalidResult
		}
		out = MergeEvaluations(out, full)
	}
	out.Overall = s.failure.Overall
	return out
}

// Remaining is for display only. Do not remove independent final findings
// from the aggregate used for enforcement or from legacy hook snapshots.
func (s *StreamResults) Remaining(full EvaluationResponse) EvaluationResponse {
	if len(s.shown) == 0 {
		return full
	}
	return selectFindings(full, func(k policyDetailKey, index int32) bool {
		return !s.shown[findingKey{k, -1}] && !s.shown[findingKey{k, index}]
	})
}

func selectFindings(r EvaluationResponse, keep func(policyDetailKey, int32) bool) EvaluationResponse {
	out := EvaluationResponse{Overall: r.Overall}
	for _, p := range r.Policies {
		if keep(policyDetailKey{p.Directory, p.Address}, -1) {
			out.Policies = append(out.Policies, p)
		}
	}
	for _, e := range r.Enforcements {
		if e.Policy == nil || keep(policyDetailKey{e.Policy.Directory, e.Policy.Address}, e.BlockIndex) {
			out.Enforcements = append(out.Enforcements, e)
		}
	}
	for _, d := range r.Diagnostics {
		index := int32(-1)
		if d.extra != nil && d.extra.EnforceIndex != nil {
			index = *d.extra.EnforceIndex
		}
		if d.extra == nil || keep(policyDetailKey{d.extra.Directory, d.extra.Address}, index) {
			out.Diagnostics = append(out.Diagnostics, d)
		}
	}
	return out
}
