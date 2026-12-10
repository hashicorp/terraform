// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package terraform

import (
	"testing"

	"github.com/hashicorp/terraform/internal/policy/proto"
	protobuf "google.golang.org/protobuf/proto"
)

func TestPolicyRelationsDelta(t *testing.T) {
	rel := func(c proto.Completeness, res map[string]*proto.RelatedResource) *proto.Relation {
		return &proto.Relation{Relationship: "r", Completeness: c, Resources: res}
	}
	leaf := func() *proto.RelatedResource { return &proto.RelatedResource{} }
	nested := func(c proto.Completeness, ids ...string) *proto.RelatedResource {
		res := map[string]*proto.RelatedResource{}
		for _, id := range ids {
			res[id] = leaf()
		}
		return &proto.RelatedResource{Relationships: []*proto.Relation{rel(c, res)}}
	}

	sent := []*proto.Relation{rel(proto.Completeness_OPEN_COMPLETENESS, map[string]*proto.RelatedResource{"a": nested(proto.Completeness_OPEN_COMPLETENESS, "x")})}

	// Nothing changed: no delta.
	if d := policyRelationsDelta(sent, sent); len(d) != 0 {
		t.Fatalf("unexpected delta %v", d)
	}

	// A new top-level member, and a nested member below an already sent one.
	cur := []*proto.Relation{rel(proto.Completeness_OPEN_COMPLETENESS, map[string]*proto.RelatedResource{
		"a": nested(proto.Completeness_OPEN_COMPLETENESS, "x", "y"),
		"b": leaf(),
	})}
	want := []*proto.Relation{{Relationship: "r", Resources: map[string]*proto.RelatedResource{
		"a": nested(proto.Completeness_OPEN_COMPLETENESS, "y"),
		"b": leaf(),
	}}}
	if d := policyRelationsDelta(sent, cur); !protobuf.Equal(&proto.RelatedResource{Relationships: d}, &proto.RelatedResource{Relationships: want}) {
		t.Fatalf("got %v, want %v", d, want)
	}

	// Closing sends only the completeness.
	closed := []*proto.Relation{rel(proto.Completeness_COMPLETE_COMPLETENESS, sent[0].Resources)}
	want = []*proto.Relation{{Relationship: "r", Completeness: proto.Completeness_COMPLETE_COMPLETENESS, Resources: map[string]*proto.RelatedResource{}}}
	if d := policyRelationsDelta(sent, closed); !protobuf.Equal(&proto.RelatedResource{Relationships: d}, &proto.RelatedResource{Relationships: want}) {
		t.Fatalf("got %v, want %v", d, want)
	}
}
