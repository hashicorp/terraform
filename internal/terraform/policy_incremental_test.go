// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package terraform

import (
	"math/rand"
	"testing"

	"github.com/zclconf/go-cty/cty"
	protobuf "google.golang.org/protobuf/proto"

	"github.com/hashicorp/terraform/internal/policy/proto"
)

// TestPolicyIncrementalEqualsBatch adds the same objects to an incremental
// walk in many orders, opening subjects and closing types at random points,
// and checks that each subject ends with the relations the batch builds, that
// no delta adds a member to a relation it already closed, and that a subject
// is final only once it has all of them.
func TestPolicyIncrementalEqualsBatch(t *testing.T) {
	defs := []*proto.Relationship{
		relDefinition("vm_net", "test_vm", "test_net", "net_id=id", "net_name=name&zone=zone"),
		relDefinition("net_sg", "test_net", "test_sg", "sg_ids=id"),
	}
	rels := relRelationships(defs,
		relUsage("test_vm", relHop("vm_net", relHop("net_sg"), relHop("vm_net"))),
		relUsage("test_net", relHop("vm_net", relHop("vm_net")), relHop("net_sg")),
		// vm_net doesn't relate test_sg: ERROR.
		relUsage("test_sg", relHop("net_sg", relHop("vm_net")), relHop("vm_net")),
	)

	str := cty.StringVal
	unknownStr := cty.UnknownVal(cty.String)
	vm := func(netID, netName, zone cty.Value) cty.Value {
		return cty.ObjectVal(map[string]cty.Value{"net_id": netID, "net_name": netName, "zone": zone})
	}
	net := func(id, name cty.Value, sgIDs cty.Value) cty.Value {
		return cty.ObjectVal(map[string]cty.Value{"id": id, "name": name, "zone": str("z"), "sg_ids": sgIDs})
	}
	sg := func(id cty.Value) cty.Value { return cty.ObjectVal(map[string]cty.Value{"id": id}) }
	type spec struct {
		id, typ, provider string
		op                proto.Operation
		value             cty.Value
	}
	specs := []spec{
		{"vm1", "test_vm", "p", proto.Operation_CREATE, vm(str("n1"), cty.NullVal(cty.String), str("z"))},
		{"vm2", "test_vm", "p", proto.Operation_CREATE, vm(unknownStr, cty.NullVal(cty.String), str("z"))},
		{"vm3", "test_vm", "p", proto.Operation_UPDATE, vm(str("n2"), cty.NullVal(cty.String), str("z"))},
		{"vm4", "test_vm", "p", proto.Operation_NO_OP, vm(str(""), str("named"), str("z"))},
		{"vm5", "test_vm", "q", proto.Operation_CREATE, vm(str("n1"), cty.NullVal(cty.String), str("z"))},
		{"vm6", "test_vm", "p", proto.Operation_DELETE, vm(str("n9"), cty.NullVal(cty.String), str("z"))},
		{"net1", "test_net", "p", proto.Operation_CREATE, net(str("n1"), str("x"), cty.ListVal([]cty.Value{str("s1"), str("s2")}))},
		{"net2", "test_net", "p", proto.Operation_NO_OP, net(str("n2"), str("named"), cty.UnknownVal(cty.List(cty.String)))},
		{"net3", "test_net", "p", proto.Operation_CREATE, net(unknownStr, str("named"), cty.ListValEmpty(cty.String))},
		{"net4", "test_net", "q", proto.Operation_CREATE, net(str("n1"), str("x"), cty.ListVal([]cty.Value{str("s1")}))},
		{"sg1", "test_sg", "p", proto.Operation_CREATE, sg(str("s1"))},
		{"sg2", "test_sg", "p", proto.Operation_UPDATE, sg(str("s2"))},
		{"sg3", "test_sg", "p", proto.Operation_CREATE, sg(unknownStr)},
	}
	object := func(s spec) *policyObject {
		return &policyObject{
			id:       s.id,
			addr:     "test." + s.id,
			typ:      policyTypeKey{source: relTestSource, typ: s.typ},
			op:       s.op,
			provider: s.provider,
			value:    s.value,
		}
	}

	batch := newPolicyRelations(rels.Trees, true)
	batch.keyPaths = policyKeyPathsByType(rels)
	for _, s := range specs {
		batch.add(object(s))
	}
	want := make(map[string][]*proto.Relation)
	for _, s := range specs {
		want[s.id] = batch.subject(object(s))
	}

	for seed := int64(0); seed < 200; seed++ {
		rnd := rand.New(rand.NewSource(seed))
		inc := newPolicyIncremental(&policyRunOpts{Relationships: rels})
		order := rnd.Perm(len(specs))
		remaining := map[string]int{}
		for _, s := range specs {
			remaining[s.typ]++
		}
		var added, opened []spec
		got := make(map[*policySubject][]*proto.Relation)
		subjects := make(map[string]*policySubject)

		drain := func() {
			for _, s := range inc.takeTouched() {
				got[s] = policyCheckedMerge(t, seed, got[s], s.pending)
				s.pending = nil
			}
			for _, o := range opened {
				s := subjects[o.id]
				if inc.final(s) && !protobuf.Equal(&proto.RelatedResource{Relationships: got[s]}, &proto.RelatedResource{Relationships: want[o.id]}) {
					t.Fatalf("seed %d: %s final with\n%v\nwant %v", seed, o.id, got[s], want[o.id])
				}
			}
		}
		openSome := func(all bool) {
			for i := 0; i < len(added); i++ {
				if all || rnd.Intn(3) == 0 {
					s := &policySubject{in: &policyEvalInput{from: object(added[i])}}
					subjects[added[i].id] = s
					inc.open(s)
					opened = append(opened, added[i])
					added = append(added[:i], added[i+1:]...)
					i--
				}
			}
		}
		closeSome := func(all bool) {
			for _, typ := range []string{"test_vm", "test_net", "test_sg"} {
				if remaining[typ] == 0 && !inc.closed[typ] && (all || rnd.Intn(2) == 0) {
					inc.closeType(typ)
				}
			}
		}
		for _, i := range order {
			inc.r.add(object(specs[i]))
			added = append(added, specs[i])
			remaining[specs[i].typ]--
			openSome(false)
			if rnd.Intn(2) == 0 {
				drain()
			}
			closeSome(false)
			if rnd.Intn(2) == 0 {
				drain()
			}
		}
		openSome(true)
		closeSome(true)
		drain()

		for _, s := range specs {
			if !inc.final(subjects[s.id]) {
				t.Fatalf("seed %d: %s not final after the walk", seed, s.id)
			}
			got := got[subjects[s.id]]
			if !protobuf.Equal(&proto.RelatedResource{Relationships: got}, &proto.RelatedResource{Relationships: want[s.id]}) {
				t.Fatalf("seed %d: %s:\ngot  %v\nwant %v", seed, s.id, got, want[s.id])
			}
		}
	}
}

// policyCheckedMerge merges a delta like the plugin, and fails if the delta
// adds a member to a relation that was closed, or changes the completeness
// of a closed relation.
func policyCheckedMerge(t *testing.T, seed int64, base, delta []*proto.Relation) []*proto.Relation {
	t.Helper()
	var check func(base, delta []*proto.Relation)
	check = func(base, delta []*proto.Relation) {
		for _, d := range delta {
			for _, r := range base {
				if r.Relationship != d.Relationship {
					continue
				}
				closed := r.Completeness != proto.Completeness_OPEN_COMPLETENESS
				if closed && d.Completeness != proto.Completeness_OPEN_COMPLETENESS {
					t.Fatalf("seed %d: relation %s closed twice", seed, r.Relationship)
				}
				for id, m := range d.Resources {
					cur := r.Resources[id]
					if cur == nil && closed {
						t.Fatalf("seed %d: member %s added to closed relation %s", seed, id, r.Relationship)
					}
					if cur != nil {
						check(cur.Relationships, m.Relationships)
					}
				}
			}
		}
	}
	check(base, delta)
	return policyMergeRelations(base, delta)
}

func TestPolicyIndex(t *testing.T) {
	read := func(v cty.Value) policyRead {
		var r policyRead
		r.scalar = v.Type().IsPrimitiveType()
		r.read(v, nil)
		return r
	}
	var x policyIndex[string]
	x.insert("a", read(cty.StringVal("a")))
	x.insert("one", read(cty.NumberIntVal(1)))
	x.insert("half", read(cty.NumberFloatVal(0.5)))
	x.insert("list", read(cty.ListVal([]cty.Value{cty.StringVal("b"), cty.StringVal("c")})))
	x.insert("unknown", read(cty.UnknownVal(cty.String)))
	x.insert("empty", read(cty.StringVal("")))

	lookup := func(r policyRead) map[string]bool {
		ret := map[string]bool{}
		x.lookup(r, func(v string) { ret[v] = true })
		return ret
	}
	for name, tc := range map[string]struct {
		read policyRead
		want []string
	}{
		"string":  {read(cty.StringVal("c")), []string{"list", "unknown"}},
		"number":  {read(cty.NumberIntVal(1)), []string{"one", "unknown"}},
		"float":   {read(cty.NumberFloatVal(0.25)), []string{"half", "unknown"}},
		"bool":    {read(cty.True), []string{"unknown"}},
		"unknown": {read(cty.UnknownVal(cty.String)), []string{"a", "one", "half", "list", "unknown"}},
		"empty":   {read(cty.NullVal(cty.String)), nil},
	} {
		got := lookup(tc.read)
		if len(got) != len(tc.want) {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
		for _, w := range tc.want {
			if !got[w] {
				t.Errorf("%s: got %v, want %v", name, got, tc.want)
			}
		}
	}
}
