// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package terraform

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/hashicorp/terraform/internal/addrs"
	"github.com/hashicorp/terraform/internal/dag"
	"github.com/hashicorp/terraform/internal/plans"
	"github.com/hashicorp/terraform/internal/providers"
	"github.com/hashicorp/terraform/internal/states"
	"github.com/hashicorp/terraform/internal/tfdiags"
)

func TestReferenceTransformer_simple(t *testing.T) {
	g := Graph{Path: addrs.RootModuleInstance}
	g.Add(&graphNodeRefParentTest{
		NameValue: "A",
		Names:     []string{"A"},
	})
	g.Add(&graphNodeRefChildTest{
		NameValue: "B",
		Refs:      []string{"A"},
	})

	tf := &ReferenceTransformer{}
	if err := tf.Transform(&g); err != nil {
		t.Fatalf("err: %s", err)
	}

	actual := strings.TrimSpace(g.String())
	expected := strings.TrimSpace(testTransformRefBasicStr)
	if actual != expected {
		t.Fatalf("wrong result\n\ngot:\n%s\n\nwant:\n%s", actual, expected)
	}
}

func TestReferenceTransformer_self(t *testing.T) {
	g := Graph{Path: addrs.RootModuleInstance}
	g.Add(&graphNodeRefParentTest{
		NameValue: "A",
		Names:     []string{"A"},
	})
	g.Add(&graphNodeRefChildTest{
		NameValue: "B",
		Refs:      []string{"A", "B"},
	})

	tf := &ReferenceTransformer{}
	if err := tf.Transform(&g); err != nil {
		t.Fatalf("err: %s", err)
	}

	actual := strings.TrimSpace(g.String())
	expected := strings.TrimSpace(testTransformRefBasicStr)
	if actual != expected {
		t.Fatalf("wrong result\n\ngot:\n%s\n\nwant:\n%s", actual, expected)
	}
}

func TestReferenceTransformer_path(t *testing.T) {
	g := Graph{Path: addrs.RootModuleInstance}
	g.Add(&graphNodeRefParentTest{
		NameValue: "A",
		Names:     []string{"A"},
	})
	g.Add(&graphNodeRefChildTest{
		NameValue: "B",
		Refs:      []string{"A"},
	})
	g.Add(&graphNodeRefParentTest{
		NameValue: "child.A",
		PathValue: addrs.ModuleInstance{addrs.ModuleInstanceStep{Name: "child"}},
		Names:     []string{"A"},
	})
	g.Add(&graphNodeRefChildTest{
		NameValue: "child.B",
		PathValue: addrs.ModuleInstance{addrs.ModuleInstanceStep{Name: "child"}},
		Refs:      []string{"A"},
	})

	tf := &ReferenceTransformer{}
	if err := tf.Transform(&g); err != nil {
		t.Fatalf("err: %s", err)
	}

	actual := strings.TrimSpace(g.String())
	expected := strings.TrimSpace(testTransformRefPathStr)
	if actual != expected {
		t.Fatalf("wrong result\n\ngot:\n%s\n\nwant:\n%s", actual, expected)
	}
}

func TestReferenceTransformer_resourceInstances(t *testing.T) {
	// Our reference analyses are all done based on unexpanded addresses
	// so that we can use this transformer both in the plan graph (where things
	// are not expanded yet) and the apply graph (where resource instances are
	// pre-expanded but nothing else is.)
	// However, that would make the result too conservative about instances
	// of the same resource in different instances of the same module, so we
	// make an exception for that situation in particular, keeping references
	// between resource instances segregated by their containing module
	// instance.
	g := Graph{Path: addrs.RootModuleInstance}
	moduleInsts := []addrs.ModuleInstance{
		{
			{
				Name: "foo", InstanceKey: addrs.IntKey(0),
			},
		},
		{
			{
				Name: "foo", InstanceKey: addrs.IntKey(1),
			},
		},
	}
	resourceAs := make([]addrs.AbsResourceInstance, len(moduleInsts))
	for i, moduleInst := range moduleInsts {
		resourceAs[i] = addrs.Resource{
			Mode: addrs.ManagedResourceMode,
			Type: "thing",
			Name: "a",
		}.Instance(addrs.NoKey).Absolute(moduleInst)
	}
	resourceBs := make([]addrs.AbsResourceInstance, len(moduleInsts))
	for i, moduleInst := range moduleInsts {
		resourceBs[i] = addrs.Resource{
			Mode: addrs.ManagedResourceMode,
			Type: "thing",
			Name: "b",
		}.Instance(addrs.NoKey).Absolute(moduleInst)
	}
	g.Add(&graphNodeFakeResourceInstance{
		Addr: resourceAs[0],
	})
	g.Add(&graphNodeFakeResourceInstance{
		Addr: resourceBs[0],
		Refs: []*addrs.Reference{
			{
				Subject: resourceAs[0].Resource,
			},
		},
	})
	g.Add(&graphNodeFakeResourceInstance{
		Addr: resourceAs[1],
	})
	g.Add(&graphNodeFakeResourceInstance{
		Addr: resourceBs[1],
		Refs: []*addrs.Reference{
			{
				Subject: resourceAs[1].Resource,
			},
		},
	})

	tf := &ReferenceTransformer{}
	if err := tf.Transform(&g); err != nil {
		t.Fatalf("unexpected error: %s", err)
	}

	// Resource B should be connected to resource A in each module instance,
	// but there should be no connections between the two module instances.
	actual := strings.TrimSpace(g.String())
	expected := strings.TrimSpace(`
module.foo[0].thing.a
module.foo[0].thing.b
  module.foo[0].thing.a
module.foo[1].thing.a
module.foo[1].thing.b
  module.foo[1].thing.a
`)
	if actual != expected {
		t.Fatalf("wrong result\n\ngot:\n%s\n\nwant:\n%s", actual, expected)
	}
}

func TestReferenceMapReferences(t *testing.T) {
	cases := map[string]struct {
		Nodes  []dag.Vertex
		Check  dag.Vertex
		Result []string
	}{
		"simple": {
			Nodes: []dag.Vertex{
				&graphNodeRefParentTest{
					NameValue: "A",
					Names:     []string{"A"},
				},
			},
			Check: &graphNodeRefChildTest{
				NameValue: "foo",
				Refs:      []string{"A"},
			},
			Result: []string{"A"},
		},
	}

	for tn, tc := range cases {
		t.Run(tn, func(t *testing.T) {
			var g Graph
			for _, node := range tc.Nodes {
				g.Add(node)
			}

			rm := NewReferenceMap(&g)
			result := rm.References(tc.Check)

			var resultStr []string
			for _, v := range result {
				resultStr = append(resultStr, v.Name())
			}

			sort.Strings(resultStr)
			sort.Strings(tc.Result)
			if !reflect.DeepEqual(resultStr, tc.Result) {
				t.Fatalf("bad: %#v", resultStr)
			}
		})
	}
}

type graphNodeRefParentTest struct {
	NameValue string
	PathValue addrs.ModuleInstance
	Names     []string
}

var _ GraphNodeReferenceable = (*graphNodeRefParentTest)(nil)

func (n *graphNodeRefParentTest) Name() string {
	return n.NameValue
}

func (n *graphNodeRefParentTest) ReferenceableAddrs() []addrs.Referenceable {
	ret := make([]addrs.Referenceable, len(n.Names))
	for i, name := range n.Names {
		ret[i] = addrs.LocalValue{Name: name}
	}
	return ret
}

func (n *graphNodeRefParentTest) Path() addrs.ModuleInstance {
	return n.PathValue
}

func (n *graphNodeRefParentTest) ModulePath() addrs.Module {
	return n.PathValue.Module()
}

type graphNodeRefChildTest struct {
	NameValue string
	PathValue addrs.ModuleInstance
	Refs      []string
}

var _ GraphNodeReferencer = (*graphNodeRefChildTest)(nil)

func (n *graphNodeRefChildTest) Name() string {
	return n.NameValue
}

func (n *graphNodeRefChildTest) References() []*addrs.Reference {
	ret := make([]*addrs.Reference, len(n.Refs))
	for i, name := range n.Refs {
		ret[i] = &addrs.Reference{
			Subject: addrs.LocalValue{Name: name},
		}
	}
	return ret
}

func (n *graphNodeRefChildTest) Path() addrs.ModuleInstance {
	return n.PathValue
}

func (n *graphNodeRefChildTest) ModulePath() addrs.Module {
	return n.PathValue.Module()
}

type graphNodeFakeResourceInstance struct {
	Addr addrs.AbsResourceInstance
	Refs []*addrs.Reference
}

var _ GraphNodeResourceInstance = (*graphNodeFakeResourceInstance)(nil)
var _ GraphNodeReferenceable = (*graphNodeFakeResourceInstance)(nil)
var _ GraphNodeReferencer = (*graphNodeFakeResourceInstance)(nil)

func (n *graphNodeFakeResourceInstance) Name() string {
	return n.String()
}

func (n *graphNodeFakeResourceInstance) ResourceInstanceAddr() addrs.AbsResourceInstance {
	return n.Addr
}

func (n *graphNodeFakeResourceInstance) ModulePath() addrs.Module {
	return n.Addr.Module.Module()
}

func (n *graphNodeFakeResourceInstance) ReferenceableAddrs() []addrs.Referenceable {
	return []addrs.Referenceable{n.Addr.Resource}
}

func (n *graphNodeFakeResourceInstance) References() []*addrs.Reference {
	return n.Refs
}

func (n *graphNodeFakeResourceInstance) StateDependencies() []addrs.ConfigResource {
	return nil
}

func (n *graphNodeFakeResourceInstance) String() string {
	return n.Addr.String()
}

const testTransformRefBasicStr = `
A
B
  A
`

const testTransformRefPathStr = `
A
B
  A
child.A
child.B
  child.A
`

// attachDataResourceDependsOnTransformer makes sure data resources with
// `depends_on` wait for all dependencies of `depends_on` arguments, and
// everything referenced by any parent module's depends_on arguments.
func TestAttachDataResourceDependsOnTransformer(t *testing.T) {
	cfg := testModuleInline(t, map[string]string{
		"main.tf": `
module "moda" {
  source = "./moda"
  depends_on = [module.modb]
}

module "modb" {
  source = "./modb"
  in = test_resource.root.id
}

resource "test_resource" "root" {
}
`,
		"./moda/main.tf": `
data "test_data_source" "in_moda" {
}`,

		"./modb/main.tf": `
variable "in" {
}

resource "test_resource" "in_modb" {
}

module "modc" {
  source = "../modc"
  in = var.in
}
`,
		"./modc/main.tf": `
variable "in" {
}

resource "test_resource" "in_modc" {
  value = var.in
}`,
	})

	p := testProvider("test")
	ctx := testContext2(t, &ContextOpts{
		Providers: map[addrs.Provider]providers.Factory{
			addrs.NewDefaultProvider("test"): testProviderFuncFixed(p),
		},
	})

	g, _, diags := ctx.planGraph(cfg, states.NewState(), &PlanOpts{Mode: plans.NormalMode})
	tfdiags.AssertNoErrors(t, diags)

	// find the data resource node
	for v := range g.VerticesSeq() {
		data, ok := v.(*nodeExpandPlannableResource)
		if !ok || data.Addr.Resource.Mode != addrs.DataResourceMode {
			continue
		}

		sort.Slice(data.dependsOn, func(i, j int) bool {
			return data.dependsOn[i].String() < data.dependsOn[j].String()
		})

		expected := `["module.modb.module.modc.test_resource.in_modc" "module.modb.test_resource.in_modb" "test_resource.root"]`
		got := fmt.Sprintf("%q", data.dependsOn)
		if got != expected {
			t.Fatalf("expected dependsOn: %s\ngot: %s", expected, got)
		}
	}

}

// This test verifies that edges are created for import references, both in root and child modules.
func TestAttachDependenciesTransformer(t *testing.T) {
	// Vertices named "test.*" are resource instances, and anything else is a
	// vertex which only passes on its dependencies.
	tests := map[string]struct {
		edges [][2]string
		want  map[string][]string
	}{
		"indirect dependencies are sorted": {
			edges: [][2]string{
				{"test.a", "local.x"},
				{"local.x", "test.e"},
				{"local.x", "test.b"},
				{"test.b", "test.d"},
				{"test.d", "test.c"},
			},
			want: map[string][]string{
				"test.a": {"test.b", "test.c", "test.d", "test.e"},
				"test.b": {"test.c", "test.d"},
				"test.c": {},
				"test.d": {"test.c"},
				"test.e": {},
			},
		},
		"instances share a resource": {
			edges: [][2]string{
				{"test.a", "test.b[0]"},
				{"test.a", "test.b[1]"},
				{"test.b[1]", "test.b[0]"},
				{"test.b[1]", "test.c"},
			},
			want: map[string][]string{
				"test.a":    {"test.b", "test.c"},
				"test.b[0]": {},
				"test.b[1]": {"test.c"},
				"test.c":    {},
			},
		},
		// A graph can still have a cycle at this point, because targeting may
		// remove it later.
		"cycle": {
			edges: [][2]string{
				{"test.a", "test.b"},
				{"test.b", "local.x"},
				{"local.x", "test.c"},
				{"test.c", "test.b"},
				{"test.b", "test.d"},
				{"test.c", "test.e"},
				{"test.f", "test.g"},
			},
			want: map[string][]string{
				"test.a": {"test.b", "test.c", "test.d", "test.e"},
				"test.b": {"test.c", "test.d", "test.e"},
				"test.c": {"test.b", "test.d", "test.e"},
				"test.d": {},
				"test.e": {},
				"test.f": {"test.g"},
				"test.g": {},
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			g := Graph{Path: addrs.RootModuleInstance}
			vertices := map[string]dag.Vertex{}
			vertex := func(name string) dag.Vertex {
				if v, ok := vertices[name]; ok {
					return v
				}
				var v dag.Vertex = &graphNodeRefParentTest{NameValue: name}
				if strings.HasPrefix(name, "test.") {
					v = &NodeApplyableResourceInstance{
						NodeAbstractResourceInstance: NewNodeAbstractResourceInstance(mustResourceInstanceAddr(name)),
					}
				}
				vertices[name] = g.Add(v)
				return v
			}
			for _, edge := range test.edges {
				g.Connect(vertex(edge[0]), vertex(edge[1]))
			}

			if err := (&AttachDependenciesTransformer{}).Transform(&g); err != nil {
				t.Fatal(err)
			}

			got := map[string][]string{}
			for name, v := range vertices {
				if n, ok := v.(*NodeApplyableResourceInstance); ok {
					got[name] = []string{}
					for _, dep := range n.Dependencies {
						got[name] = append(got[name], dep.String())
					}
				}
			}
			if diff := cmp.Diff(test.want, got); diff != "" {
				t.Errorf("wrong dependencies\n%s", diff)
			}
		})
	}
}

func TestReferenceTransformer_import_references(t *testing.T) {
	cfg := testModuleInline(t, map[string]string{
		"main.tf": `
module "child" { source = "./child" }
resource "test_object" "root_foo" {}

locals {
  root_foo_id = "foo-123"
  root_bar_id = "bar-123"
}
import {
  to  = test_object.root_foo
  id  = local.root_foo_id
}
import {
  to  = module.child.test_object.child_bar
  id  = local.root_bar_id
}
`,
		"child/main.tf": `
resource "test_object" "child_foo" {}
resource "test_object" "child_bar" {}

locals {
  child_foo_id = "foo-456"
}
import {
  to  = test_object.child_foo
  id  = local.child_foo_id
}
`,
	})

	p := testProvider("test_object")
	ctx := testContext2(t, &ContextOpts{
		Providers: map[addrs.Provider]providers.Factory{
			addrs.NewDefaultProvider("test"): testProviderFuncFixed(p),
		},
	})

	g, _, diags := ctx.planGraph(cfg, states.NewState(), &PlanOpts{Mode: plans.NormalMode})
	tfdiags.AssertNoErrors(t, diags)

	actual := strings.TrimSpace(g.String())
	expected := strings.TrimSpace(`
local.root_bar_id (expand)
local.root_foo_id (expand)
module.child (close)
  module.child.test_object.child_bar (expand)
  module.child.test_object.child_foo (expand)
module.child (expand)
module.child.local.child_foo_id (expand)
  module.child (expand)
module.child.test_object.child_bar (expand)
  local.root_bar_id (expand)
  module.child (expand)
  provider["registry.terraform.io/hashicorp/test"]
module.child.test_object.child_foo (expand)
  module.child.local.child_foo_id (expand)
  provider["registry.terraform.io/hashicorp/test"]
provider["registry.terraform.io/hashicorp/test"]
provider["registry.terraform.io/hashicorp/test"] (close)
  module.child.test_object.child_bar (expand)
  module.child.test_object.child_foo (expand)
  test_object.root_foo (expand)
root
  module.child (close)
  provider["registry.terraform.io/hashicorp/test"] (close)
test_object.root_foo (expand)
  local.root_foo_id (expand)
  provider["registry.terraform.io/hashicorp/test"]
`)

	if actual != expected {
		t.Fatalf("wrong result\n\ngot:\n%s\n\nwant:\n%s", actual, expected)
	}
}
