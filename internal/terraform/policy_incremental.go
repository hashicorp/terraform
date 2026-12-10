// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package terraform

import (
	"maps"
	"path"
	"slices"
	"sync"

	"github.com/hashicorp/terraform/internal/addrs"
	"github.com/hashicorp/terraform/internal/dag"
	"github.com/hashicorp/terraform/internal/plans"
	"github.com/hashicorp/terraform/internal/policy"
	"github.com/hashicorp/terraform/internal/policy/proto"
	"github.com/hashicorp/terraform/internal/tfdiags"
)

// policyIncremental evaluates the subjects of a plan walk as the walk plans
// them. It's an event source for the policy plugin: each planned instance is
// an EvaluateResource call in the INCREMENTAL phase, and each relation member
// it finds, or relation it closes, is a delta in a later call for every
// subject whose relations reach it. The GETRESOURCES phase runs after the
// walk.
type policyIncremental struct {
	run      *policyRunOpts
	keyPaths map[policyTypeKey][][]string

	mu sync.Mutex
	// r are the relations of the objects planned so far. Relations to a
	// type are OPEN until the type closes.
	r      *policyRelations
	closed map[string]bool
	// subjects are by identifier.
	subjects map[string]*policySubject
	// watch are the subjects whose relations reach a type, by type name.
	watch map[string][]*policySubject
	// treeTypes are the type names that the tree of a subject type reaches.
	treeTypes map[policyTypeKey][]string
}

// policySubject is a subject of an incremental walk. Its calls are
// serialized, so a relation's close always follows the relation's members.
type policySubject struct {
	ctx EvalContext
	in  *policyEvalInput

	mu sync.Mutex
	// sent are the relations the plugin knows of.
	sent    []*proto.Relation
	started bool
	latest  policy.EvaluationResponse
}

func newPolicyIncremental(run *policyRunOpts) *policyIncremental {
	inc := &policyIncremental{
		run:       run,
		keyPaths:  policyKeyPathsByType(run.Relationships),
		r:         newPolicyRelations(run.Relationships.Trees, true),
		closed:    make(map[string]bool),
		subjects:  make(map[string]*policySubject),
		watch:     make(map[string][]*policySubject),
		treeTypes: make(map[policyTypeKey][]string),
	}
	inc.r.keyPaths = inc.keyPaths
	inc.r.open = func(key policyTypeKey) bool { return !inc.closed[key.typ] }
	for key, tree := range inc.r.trees {
		types := make(map[string]bool)
		var walk func([]*proto.Relationship)
		walk = func(defs []*proto.Relationship) {
			for _, def := range defs {
				types[def.KeyType], types[def.ValueType] = true, true
				walk(def.Relationships)
			}
		}
		walk(tree.Relationships)
		inc.treeTypes[key] = slices.Sorted(maps.Keys(types))
	}
	return inc
}

// subject returns the subject with the given identifier, or nil.
func (inc *policyIncremental) subject(id string) *policySubject {
	if inc == nil {
		return nil
	}
	inc.mu.Lock()
	defer inc.mu.Unlock()
	return inc.subjects[id]
}

// planned adds the objects of a planned change, makes subjects of them
// unless subjects is false, and sends every subject they concern the delta.
func (inc *policyIncremental) planned(ctx EvalContext, ps *policySubgraph, change *plans.ResourceInstanceChange, subjects bool) {
	if change.Addr.Resource.Resource.Mode != addrs.ManagedResourceMode {
		return
	}
	var news []*policySubject
	if subjects {
		for _, n := range policyNodesFromChange(change) {
			if in, _ := n.prepare(ctx, walkPlan, ps); in != nil {
				news = append(news, &policySubject{ctx: ctx, in: in})
			}
		}
	}
	c := &policyCollector{
		ctx:      ctx,
		ps:       ps,
		keyPaths: inc.keyPaths,
		r:        inc.r,
		origins: &policyOriginResolver{
			cfg:        ctx.Config(),
			schemas:    inc.run.Schemas,
			overridden: policyOverriddenModules(ctx.Overrides()),
		},
	}

	inc.mu.Lock()
	c.addChange(change, nil)
	refresh := slices.Clone(inc.watch[change.Addr.Resource.Resource.Type])
	for _, s := range news {
		inc.subjects[s.in.obj.Identifier()] = s
		for _, typ := range inc.treeTypes[s.in.from.typ] {
			inc.watch[typ] = append(inc.watch[typ], s)
		}
		if !slices.Contains(refresh, s) {
			refresh = append(refresh, s)
		}
	}
	inc.mu.Unlock()

	// ponytail: each event recomputes the relations of the subjects it
	// concerns and diffs them against what was sent, rather than indexing
	// objects by key value.
	for _, s := range refresh {
		inc.refresh(s)
	}
}

// close closes a type once the walk can add no objects of it, after the
// configuration resources of the type. With refresh, it sends the subjects
// whose relations reach it the delta.
func (inc *policyIncremental) close(ctx EvalContext, ps *policySubgraph, typ string, refresh bool) {
	inc.mu.Lock()
	if inc.closed[typ] {
		inc.mu.Unlock()
		return
	}
	c := &policyCollector{ctx: ctx, ps: ps, keyPaths: inc.keyPaths, r: inc.r}
	changed := policyChangedSet(ctx.Changes().ResourceInstanceChanges(), typ)
	deferred, deferredResources := c.deferrals(typ)
	c.checkExpandedInstances(changed, deferred, deferredResources, typ)
	inc.closed[typ] = true
	subs := slices.Clone(inc.watch[typ])
	inc.mu.Unlock()

	if refresh {
		for _, s := range subs {
			inc.refresh(s)
		}
	}
}

// closeAll closes the types still open at the end of the walk, e.g. those
// without a close node with -target. The subjects get the delta when they
// finish.
func (inc *policyIncremental) closeAll(ctx EvalContext, ps *policySubgraph) {
	// ponytail: the objects of instances that are only in state, which the
	// batch walk adds with addState, aren't added; a normal plan has a
	// change for each instance.
	for key := range inc.keyPaths {
		inc.close(ctx, ps, key.typ, false)
	}
}

// refresh sends a subject the delta between its relations and those sent,
// and the subject itself on its first call.
func (inc *policyIncremental) refresh(s *policySubject) {
	s.mu.Lock()
	defer s.mu.Unlock()
	inc.mu.Lock()
	cur := inc.r.subject(s.in.from)
	inc.mu.Unlock()

	delta := policyRelationsDelta(s.sent, cur)
	if s.started && len(delta) == 0 {
		return
	}
	s.latest = s.in.evaluate(s.ctx, delta, proto.Phase_INCREMENTAL_PHASE)
	s.started, s.sent = true, cur
}

// finish sends a subject its last delta after the walk, runs the
// GETRESOURCES phase if its type has policies that call getresources, and
// returns the merged result.
func (inc *policyIncremental) finish(ctx EvalContext, s *policySubject, in *policyEvalInput) policy.EvaluationResponse {
	inc.refresh(s)
	s.mu.Lock()
	defer s.mu.Unlock()
	result := s.latest
	if policyTypeMatches(inc.run.Relationships.GetResourcesTypes, in.addr.Resource.Resource.Type) {
		result = policy.MergeEvaluations(result, in.evaluate(ctx, nil, proto.Phase_GETRESOURCES_PHASE))
	}
	return result
}

func policyTypeMatches(patterns []string, typ string) bool {
	for _, pattern := range patterns {
		if ok, _ := path.Match(pattern, typ); ok {
			return true
		}
	}
	return false
}

// policyRelationsDelta returns what cur adds to sent: the relations whose
// completeness changed, new members with their whole subtrees, and the
// deltas of existing members. Relations are in tree order in both, and a
// relation's completeness is OPEN in a delta if it didn't change.
func policyRelationsDelta(sent, cur []*proto.Relation) []*proto.Relation {
	var ret []*proto.Relation
	for i, c := range cur {
		var s *proto.Relation
		if i < len(sent) {
			s = sent[i]
		}
		d := &proto.Relation{Relationship: c.Relationship, Resources: make(map[string]*proto.RelatedResource)}
		changed := s == nil || s.Completeness != c.Completeness || !slices.Equal(s.Deferred, c.Deferred)
		if changed {
			d.Completeness, d.Deferred = c.Completeness, c.Deferred
		}
		for id, m := range c.Resources {
			var prev *proto.RelatedResource
			if s != nil {
				prev = s.Resources[id]
			}
			if prev == nil {
				d.Resources[id] = m
				continue
			}
			if sub := policyRelationsDelta(prev.Relationships, m.Relationships); len(sub) > 0 {
				d.Resources[id] = &proto.RelatedResource{Operation: m.Operation, Relationships: sub}
			}
		}
		if changed || len(d.Resources) > 0 {
			ret = append(ret, d)
		}
	}
	return ret
}

// nodePolicyCloseType closes a type of the relationships in an incremental
// plan walk, after every configuration resource of the type.
type nodePolicyCloseType struct {
	typ string
}

var _ GraphNodeExecutable = (*nodePolicyCloseType)(nil)
var _ dag.AlwaysRunVertex = (*nodePolicyCloseType)(nil)

func (n *nodePolicyCloseType) Name() string {
	return "(close policy relations to " + n.typ + ")"
}

func (n *nodePolicyCloseType) Execute(ctx EvalContext, op walkOperation) tfdiags.Diagnostics {
	if ps := ctx.PolicyGraph(); ps != nil && ps.incr != nil {
		ps.incr.close(ctx, ps, n.typ, true)
	}
	return nil
}

// AlwaysRun implements [dag.AlwaysRunVertex]: a type closes even if
// planning one of its instances failed, which makes it ERROR.
func (n *nodePolicyCloseType) AlwaysRun() {}

// policyCloseTransformer adds a nodePolicyCloseType for each type of the
// relationships if the plugin accepts incremental evaluations. Without it,
// types close at the end of the walk.
type policyCloseTransformer struct {
	PolicyClient policy.Client
	Skip         bool
}

var _ GraphTransformer = (*policyCloseTransformer)(nil)

func (t *policyCloseTransformer) Transform(g *Graph) error {
	if t.PolicyClient == nil || t.Skip {
		return nil
	}
	rels := t.PolicyClient.Relationships()
	if !rels.Incremental {
		return nil
	}
	closers := make(map[string]*nodePolicyCloseType)
	for key := range policyKeyPathsByType(rels) {
		if closers[key.typ] == nil {
			closers[key.typ] = &nodePolicyCloseType{typ: key.typ}
			g.Add(closers[key.typ])
		}
	}
	for v := range g.VerticesSeq() {
		res, ok := v.(GraphNodeConfigResource)
		if !ok || res.ResourceAddr().Resource.Mode != addrs.ManagedResourceMode {
			continue
		}
		if n := closers[res.ResourceAddr().Resource.Type]; n != nil {
			g.Connect(n, v)
		}
	}
	return nil
}
