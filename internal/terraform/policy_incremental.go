// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package terraform

import (
	"context"
	"errors"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/zclconf/go-cty/cty"
	protobuf "google.golang.org/protobuf/proto"

	"github.com/hashicorp/terraform/internal/addrs"
	"github.com/hashicorp/terraform/internal/dag"
	"github.com/hashicorp/terraform/internal/plans"
	"github.com/hashicorp/terraform/internal/policy"
	"github.com/hashicorp/terraform/internal/policy/proto"
	"github.com/hashicorp/terraform/internal/states"
	"github.com/hashicorp/terraform/internal/tfdiags"
)

// policyIncremental evaluates the subjects of a plan walk as the walk plans
// them. It's an event source for the policy plugin: each planned instance is
// an EvaluateResource call in the INCREMENTAL phase, and each relation member
// it finds, or relation it closes, is a delta in a later call for every
// subject whose relations reach it. The GETRESOURCES phase runs after the
// walk.
//
// The relations of the walk are a DAG of states, one per relationship node
// and object the node is walked from, shared by every subject whose
// relations reach them. Each object the walk adds is matched against the
// states that can relate it, found through a value index, and each state
// created is matched against the objects added so far, found the same way.
// A new member or a closed relation is a delta that goes up the DAG to the
// subjects. policyMatches decides each relation, so the relations a subject
// ends with are those the batch relations build.
type policyIncremental struct {
	run         *policyRunOpts
	keyPaths    map[policyTypeKey][][]string
	providerSem Semaphore

	// Only the stream consumes events. Producers never wait for an RPC or
	// a worker slot while holding a resource slot.
	eventMu    sync.Mutex
	events     []policyPlanEvent
	wake       chan struct{}
	inputsDone chan struct{}

	mu sync.Mutex
	// r are the objects added so far.
	r *policyRelations
	// closed are the type names the walk can add no more objects of.
	closed map[string]bool
	// subjects are by identifier.
	subjects map[string]*policySubject

	states map[policyStateKey]*policyRelState
	// byOther are the states by the type name of their relation's other
	// side.
	byOther map[string][]*policyRelState
	// groupsByNode and groupsByOther index the states of each relationship
	// node by the values of the first key of each match, by node and by
	// the type key of the node's other side.
	groupsByNode  map[*proto.Relationship][]*policyStateGroup
	groupsByOther map[policyTypeKey][]*policyStateGroup
	// objects index the objects added by the values of each key path of
	// their type.
	objects map[policyPathKey]*policyIndex[*policyObject]

	// touched are the subjects with a pending delta since the last
	// takeTouched.
	touched    []*policySubject
	touchedSet map[*policySubject]bool
}

// policySubject is a subject of an incremental walk. Its calls are
// serialized, so a relation's close always follows the relation's members.
type policySubject struct {
	in *policyEvalInput

	// pending is the delta not sent yet, merged in order. It's guarded by
	// the policyIncremental's mu.
	pending []*proto.Relation

	// tops are the relations at the top of its tree. They're guarded by
	// the policyIncremental's mu.
	tops []*policyRelState

	// working is guarded by inc.mu. While set, the worker takes further
	// deltas for this subject before releasing it.
	working bool
	started bool
	latest  policy.EvaluationResponse
	stream  *policy.StreamResults
	// reported is set once the walk reported the subject's result, which
	// is final, and hookErr is what the hook returned.
	reported bool
	hookErr  error
}

type policyStateKey struct {
	node *proto.Relationship
	from string
}

type policyPathKey struct {
	typ  policyTypeKey
	path string
}

// policyRelState is the relation of a relationship node walked from an
// object.
type policyRelState struct {
	node      *proto.Relationship
	from      *policyObject
	other     policyTypeKey
	fromIsKey bool
	// errored is set if the from object's type is on neither side of the
	// node.
	errored bool

	members      map[string]*policyMember
	undecided    bool
	completeness proto.Completeness
	deferred     []string
	// settled is set once the state and every state below it are closed,
	// which they then stay.
	settled bool

	// parents are the members whose relations this is.
	parents []policyRelParent
	// subject is set for a relation at the top of a subject's tree.
	subject *policySubject
}

type policyMember struct {
	obj *policyObject
	// children are the relations of the member, in node order.
	children []*policyRelState
}

type policyRelParent struct {
	st     *policyRelState
	member string
}

// policyStateGroup indexes the states of a node walked from one side by
// what the first key of a match reads from the from object.
type policyStateGroup struct {
	fromIsKey           bool
	fromPath, otherPath []string
	idx                 policyIndex[*policyRelState]
}

func newPolicyIncremental(run *policyRunOpts) *policyIncremental {
	inc := &policyIncremental{
		run:           run,
		wake:          make(chan struct{}, 1),
		inputsDone:    make(chan struct{}),
		keyPaths:      policyKeyPathsByType(run.Relationships),
		r:             newPolicyRelations(run.Relationships.Trees, true),
		closed:        make(map[string]bool),
		subjects:      make(map[string]*policySubject),
		states:        make(map[policyStateKey]*policyRelState),
		byOther:       make(map[string][]*policyRelState),
		groupsByNode:  make(map[*proto.Relationship][]*policyStateGroup),
		groupsByOther: make(map[policyTypeKey][]*policyStateGroup),
		objects:       make(map[policyPathKey]*policyIndex[*policyObject]),
		touchedSet:    make(map[*policySubject]bool),
	}
	inc.r.keyPaths = inc.keyPaths
	inc.r.onAdd = inc.added
	var walk func([]*proto.Relationship)
	walk = func(nodes []*proto.Relationship) {
		for _, node := range nodes {
			for _, fromIsKey := range []bool{true, false} {
				// A from object of a node relating a type to itself is
				// always the key.
				if !fromIsKey && node.KeyType == node.ValueType {
					continue
				}
				other := policyTypeKey{source: node.ProviderSource, typ: node.ValueType}
				if !fromIsKey {
					other.typ = node.KeyType
				}
				for _, match := range node.Matches {
					if len(match.Keys) == 0 {
						continue
					}
					fromPath, otherPath := policyKeyPathNames(match.Keys[0].KeyPath), policyKeyPathNames(match.Keys[0].ValuePath)
					if !fromIsKey {
						fromPath, otherPath = otherPath, fromPath
					}
					g := &policyStateGroup{fromIsKey: fromIsKey, fromPath: fromPath, otherPath: otherPath}
					inc.groupsByNode[node] = append(inc.groupsByNode[node], g)
					inc.groupsByOther[other] = append(inc.groupsByOther[other], g)
				}
			}
			walk(node.Relationships)
		}
	}
	for _, tree := range run.Relationships.Trees {
		walk(tree.Relationships)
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

// planned adds the objects of a planned change and records affected subjects.
func (inc *policyIncremental) planned(ctx EvalContext, ps *policySubgraph, change *plans.ResourceInstanceChange) {
	var news []*policySubject
	if change.DeposedKey == states.NotDeposed {
		for _, n := range policyNodesFromChange(change) {
			if in, _ := n.prepare(ctx, walkPlan, ps); in != nil {
				// Unlike a graph vertex, the policy worker does not already
				// own a resource slot when its plugin asks to read a data source.
				read := in.callbacks.GetDataSource
				in.callbacks.GetDataSource = func(c context.Context, target string, attrs cty.Value) (cty.Value, bool, error) {
					select {
					case inc.providerSem <- struct{}{}:
						defer inc.providerSem.Release()
					case <-c.Done():
						return cty.NilVal, false, c.Err()
					case <-ctx.StopCtx().Done():
						return cty.NilVal, false, ctx.StopCtx().Err()
					}
					return read(c, target, attrs)
				}
				news = append(news, &policySubject{in: in})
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
		buffer: true,
	}
	// Building the objects is the costly part, and touches nothing shared.
	c.addChange(change, nil)

	inc.mu.Lock()
	c.flush()
	for _, s := range news {
		inc.open(s)
	}
	inc.mu.Unlock()
}

// close closes a type once the walk can add no objects of it, after the
// configuration resources of the type: it adds the objects of the type that
// are only in state, e.g. those of instances that -target leaves out, and
// settles the relations to the type.
func (inc *policyIncremental) close(ctx EvalContext, ps *policySubgraph, typ string) {
	inc.mu.Lock()
	if inc.closed[typ] {
		inc.mu.Unlock()
		return
	}
	c := &policyCollector{ctx: ctx, ps: ps, keyPaths: inc.keyPaths, r: inc.r}
	changed := policyChangedSet(ctx.Changes().ResourceInstanceChanges(), typ)
	deferred, deferredResources := c.deferrals(typ)
	state := ctx.State().Lock()
	c.addState(state, changed, deferred, typ)
	ctx.State().Unlock()
	c.checkExpandedInstances(changed, deferred, deferredResources, typ)
	inc.closeType(typ)
	inc.mu.Unlock()
}

// closeAll closes types still open once the last producer has finished.
func (inc *policyIncremental) closeAll(ctx EvalContext, ps *policySubgraph) {
	for key := range inc.keyPaths {
		inc.close(ctx, ps, key.typ)
	}
}

// refresh sends a subject its pending delta, and the subject itself on its
// first call. If that was the subject's last delta, it reports the result
// through the PolicyResult hook. Only one worker owns a subject at a time.
func (inc *policyIncremental) refresh(ctx EvalContext, s *policySubject) {
	inc.mu.Lock()
	delta := s.pending
	s.pending = nil
	final := !s.reported && inc.final(s)
	inc.mu.Unlock()

	if s.started && len(delta) == 0 {
		return
	}
	result := s.in.evaluate(ctx, delta, proto.Phase_INCREMENTAL_PHASE, s.started)
	s.started = true
	if inc.run.Relationships.DetailUpdates {
		if s.stream == nil {
			s.stream = &policy.StreamResults{}
		}
		early := s.stream.Apply(result, !final)
		if !final {
			s.hookErr = errors.Join(s.hookErr, s.notify(ctx, early, nil))
			return
		}
		full := s.stream.Snapshot()
		s.hookErr = errors.Join(s.hookErr, s.notify(ctx, s.stream.Remaining(full), &full))
		s.reported, s.stream = true, nil
		return
	}
	if !final {
		s.latest = result
		return
	}
	// finish only needs the hook error for a reported subject. Don't retain
	// the emitted policies, enforcements and diagnostic source ranges.
	s.latest = policy.EvaluationResponse{}
	s.reported = true
	if !result.Empty() {
		s.hookErr = ctx.Hook(func(h Hook) (HookAction, error) {
			return h.PolicyResult(s.in.addr.String(), result)
		})
	}
}

// Partial display is opt-in. Accounting, enforcement and other hooks must
// never mistake an assertion-level finding for a complete subject result.
type incrementalPolicyDisplay interface{ IncrementalPolicyDisplay() }

func (s *policySubject) notify(ctx EvalContext, display policy.EvaluationResponse, full *policy.EvaluationResponse) error {
	hasDisplay := len(display.Policies)+len(display.Diagnostics)+len(display.Enforcements) > 0
	if !hasDisplay && (full == nil || full.Empty()) {
		return nil
	}
	return ctx.Hook(func(h Hook) (HookAction, error) {
		if _, ok := h.(incrementalPolicyDisplay); ok {
			if hasDisplay && (full == nil || !full.Empty()) {
				return h.PolicyResult(s.in.addr.String(), display)
			}
		} else if full != nil && !full.Empty() {
			return h.PolicyResult(s.in.addr.String(), *full)
		}
		return HookActionContinue, nil
	})
}

// final returns whether a subject's result is final: every relation of its
// tree is closed, and its type has no policies that call getresources.
// inc.mu must be held.
func (inc *policyIncremental) final(s *policySubject) bool {
	if policyTypeMatches(inc.run.Relationships.GetResourcesTypes, s.in.from.typ.typ) {
		return false
	}
	for _, st := range s.tops {
		if !st.settle() {
			return false
		}
	}
	return true
}

// settle returns whether the state and every state below it are closed.
// inc.mu must be held.
func (st *policyRelState) settle() bool {
	if st.settled {
		return true
	}
	if !st.errored && st.completeness == proto.Completeness_OPEN_COMPLETENESS {
		return false
	}
	for _, m := range st.members {
		for _, cs := range m.children {
			if !cs.settle() {
				return false
			}
		}
	}
	st.settled = true
	return true
}

// finish returns a subject's result after the walk, and whether the walk
// already reported it, with what the hook returned then. All incremental
// workers have joined before this phase reads their results.
func (inc *policyIncremental) finish(ctx EvalContext, s *policySubject, in *policyEvalInput) (policy.EvaluationResponse, bool, error) {
	if s.reported {
		return policy.EvaluationResponse{}, true, s.hookErr
	}
	result := s.latest
	if s.stream != nil {
		result = s.stream.Snapshot()
	}
	if policyTypeMatches(inc.run.Relationships.GetResourcesTypes, in.addr.Resource.Resource.Type) {
		result = policy.MergeEvaluations(result, in.evaluate(ctx, nil, proto.Phase_GETRESOURCES_PHASE, true))
	}
	if s.stream != nil {
		return policy.EvaluationResponse{}, true, errors.Join(s.hookErr, s.notify(ctx, s.stream.Remaining(result), &result))
	}
	return result, false, nil
}

func policyTypeMatches(patterns []string, typ string) bool {
	for _, pattern := range patterns {
		if ok, _ := path.Match(pattern, typ); ok {
			return true
		}
	}
	return false
}

// open makes a subject of an object: its pending delta is its whole
// relations. inc.mu must be held, and the subject's objects added.
func (inc *policyIncremental) open(s *policySubject) {
	id := s.in.from.id
	inc.subjects[id] = s
	inc.touch(s)
	tree := inc.r.trees[s.in.from.typ]
	if tree == nil {
		return
	}
	from := s.in.from
	if obj, ok := inc.r.byID[id]; ok {
		from = obj
	}
	for _, node := range tree.Relationships {
		st := inc.state(node, from)
		st.subject = s
		s.tops = append(s.tops, st)
		s.pending = append(s.pending, st.snapshot())
	}
}

// closeType marks a type closed and settles the relations to it. inc.mu
// must be held.
func (inc *policyIncremental) closeType(typ string) {
	inc.closed[typ] = true
	for _, st := range inc.byOther[typ] {
		inc.settle(st)
	}
}

// added indexes an object the walk adds and relates it to the states that
// can relate it. inc.mu must be held.
func (inc *policyIncremental) added(obj *policyObject) {
	for _, p := range inc.keyPaths[obj.typ] {
		key := policyPathKey{typ: obj.typ, path: strings.Join(p, ".")}
		idx := inc.objects[key]
		if idx == nil {
			idx = &policyIndex[*policyObject]{}
			inc.objects[key] = idx
		}
		idx.insert(obj, obj.read(p))
	}

	// Collect the candidates first: relating one can create states.
	var candidates []*policyRelState
	seen := make(map[*policyRelState]bool)
	for _, g := range inc.groupsByOther[obj.typ] {
		g.idx.lookup(obj.read(g.otherPath), func(st *policyRelState) {
			if !seen[st] {
				seen[st] = true
				candidates = append(candidates, st)
			}
		})
	}
	for _, st := range candidates {
		inc.relate(st, obj, true)
	}
}

// state returns the state of a node walked from an object, creating it,
// with the members among the objects added so far, if there's none.
func (inc *policyIncremental) state(node *proto.Relationship, from *policyObject) *policyRelState {
	key := policyStateKey{node: node, from: from.id}
	if st := inc.states[key]; st != nil {
		return st
	}
	st := &policyRelState{node: node, from: from, members: make(map[string]*policyMember)}
	inc.states[key] = st
	switch from.typ.typ {
	case node.KeyType:
		st.fromIsKey, st.other = true, policyTypeKey{source: node.ProviderSource, typ: node.ValueType}
	case node.ValueType:
		st.other = policyTypeKey{source: node.ProviderSource, typ: node.KeyType}
	default:
		st.errored, st.completeness = true, proto.Completeness_ERROR_COMPLETENESS
		return st
	}
	inc.byOther[st.other.typ] = append(inc.byOther[st.other.typ], st)

	var candidates []*policyObject
	seen := make(map[*policyObject]bool)
	for _, g := range inc.groupsByNode[node] {
		if g.fromIsKey != st.fromIsKey {
			continue
		}
		read := from.read(g.fromPath)
		g.idx.insert(st, read)
		if idx := inc.objects[policyPathKey{typ: st.other, path: strings.Join(g.otherPath, ".")}]; idx != nil {
			idx.lookup(read, func(obj *policyObject) {
				if !seen[obj] {
					seen[obj] = true
					candidates = append(candidates, obj)
				}
			})
		}
	}
	for _, obj := range candidates {
		inc.relate(st, obj, false)
	}
	if inc.closed[st.other.typ] {
		st.completeness, st.deferred = inc.r.completeness(st.other, st.from, st.undecided)
	}
	return st
}

// relate makes an object a member of a state if they are related, and
// records an undecided candidate. With send, a new member is a delta.
func (inc *policyIncremental) relate(st *policyRelState, obj *policyObject, send bool) {
	if obj.addr == st.from.addr || obj.provider != st.from.provider || st.members[obj.id] != nil {
		return
	}
	switch policyMatches(st.node, st.fromIsKey, st.from, obj) {
	case policyRelated:
		m := &policyMember{obj: obj}
		st.members[obj.id] = m
		for _, child := range st.node.Relationships {
			cs := inc.state(child, obj)
			cs.parents = append(cs.parents, policyRelParent{st: st, member: obj.id})
			m.children = append(m.children, cs)
		}
		if send {
			inc.propagate(st, &proto.Relation{
				Relationship: st.node.Name,
				Resources:    map[string]*proto.RelatedResource{obj.id: m.snapshot()},
			})
		}
	case policyUndecided:
		if !st.undecided {
			st.undecided = true
			if send {
				inc.settle(st)
			}
		}
	}
}

// settle sets the completeness of a state whose other type is closed, and
// sends it if it changed.
func (inc *policyIncremental) settle(st *policyRelState) {
	if st.errored || !inc.closed[st.other.typ] {
		return
	}
	c, deferred := inc.r.completeness(st.other, st.from, st.undecided)
	if c == st.completeness && slices.Equal(deferred, st.deferred) {
		return
	}
	st.completeness, st.deferred = c, deferred
	inc.propagate(st, &proto.Relation{
		Relationship: st.node.Name,
		Completeness: c,
		Deferred:     slices.Clone(deferred),
		Resources:    make(map[string]*proto.RelatedResource),
	})
}

// propagate adds a delta of a state to the pending deltas of the subjects
// whose relations reach the state.
func (inc *policyIncremental) propagate(st *policyRelState, delta *proto.Relation) {
	if s := st.subject; s != nil {
		s.pending = policyMergeRelations(s.pending, []*proto.Relation{delta})
		inc.touch(s)
	}
	for _, p := range st.parents {
		inc.propagate(p.st, &proto.Relation{
			Relationship: p.st.node.Name,
			Resources: map[string]*proto.RelatedResource{p.member: {
				Operation:     p.st.members[p.member].obj.op,
				Relationships: []*proto.Relation{delta},
			}},
		})
	}
}

func (inc *policyIncremental) touch(s *policySubject) {
	if !s.working && !inc.touchedSet[s] {
		inc.touchedSet[s] = true
		inc.touched = append(inc.touched, s)
	}
}

// takeTouched returns the subjects touched since the last call. inc.mu must
// be held.
func (inc *policyIncremental) takeTouched() []*policySubject {
	ret := inc.touched
	inc.touched = nil
	clear(inc.touchedSet)
	return ret
}

func (st *policyRelState) snapshot() *proto.Relation {
	rel := &proto.Relation{
		Relationship: st.node.Name,
		Completeness: st.completeness,
		Deferred:     slices.Clone(st.deferred),
		Resources:    make(map[string]*proto.RelatedResource, len(st.members)),
	}
	for id, m := range st.members {
		rel.Resources[id] = m.snapshot()
	}
	return rel
}

func (m *policyMember) snapshot() *proto.RelatedResource {
	rr := &proto.RelatedResource{Operation: m.obj.op, Relationships: make([]*proto.Relation, 0, len(m.children))}
	for _, cs := range m.children {
		rr.Relationships = append(rr.Relationships, cs.snapshot())
	}
	return rr
}

// policyMergeRelations merges a delta into relations, the way the plugin
// does: relations by name, members by identifier, and a completeness other
// than OPEN replaces the relation's. It updates base in place and copies
// what it takes from delta.
func policyMergeRelations(base, delta []*proto.Relation) []*proto.Relation {
	for _, d := range delta {
		i := slices.IndexFunc(base, func(r *proto.Relation) bool { return r.Relationship == d.Relationship })
		if i < 0 {
			base = append(base, protobuf.Clone(d).(*proto.Relation))
			continue
		}
		r := base[i]
		if d.Completeness != proto.Completeness_OPEN_COMPLETENESS {
			r.Completeness, r.Deferred = d.Completeness, slices.Clone(d.Deferred)
		}
		for id, dm := range d.Resources {
			if r.Resources == nil {
				r.Resources = make(map[string]*proto.RelatedResource)
			}
			if cur := r.Resources[id]; cur != nil {
				cur.Relationships = policyMergeRelations(cur.Relationships, dm.Relationships)
				continue
			}
			r.Resources[id] = protobuf.Clone(dm).(*proto.RelatedResource)
		}
	}
	return base
}

// policyIndex finds the entries that a key read can relate to: those that
// share a known value with it, and those whose read isn't wholly known. A
// key holds or is undecided only between such reads (contract §3.5), so the
// index finds a superset of the entries related or undecided.
type policyIndex[T any] struct {
	buckets map[string][]T
	// wild are the entries whose read isn't wholly known.
	wild []T
	// all are the entries with a read that isn't empty.
	all []T
}

func (x *policyIndex[T]) insert(v T, read policyRead) {
	if read.empty() {
		return
	}
	x.all = append(x.all, v)
	if !read.known() {
		x.wild = append(x.wild, v)
		return
	}
	if x.buckets == nil {
		x.buckets = make(map[string][]T)
	}
	seen := make(map[string]bool, len(read.vals))
	for _, val := range read.vals {
		if k := policyIndexKey(val); !seen[k] {
			seen[k] = true
			x.buckets[k] = append(x.buckets[k], v)
		}
	}
}

// lookup calls fn for each entry a read can relate to, possibly more than
// once.
func (x *policyIndex[T]) lookup(read policyRead, fn func(T)) {
	switch {
	case read.empty():
		return
	case !read.known():
		for _, v := range x.all {
			fn(v)
		}
		return
	}
	for _, val := range read.vals {
		for _, v := range x.buckets[policyIndexKey(val)] {
			fn(v)
		}
	}
	for _, v := range x.wild {
		fn(v)
	}
}

// policyIndexKey returns a bucket of a known primitive value: equal values
// have the same bucket. Numbers that aren't integers share one.
func policyIndexKey(v cty.Value) string {
	switch v.Type() {
	case cty.String:
		return "s:" + v.AsString()
	case cty.Bool:
		if v.True() {
			return "b:true"
		}
		return "b:false"
	case cty.Number:
		if f := v.AsBigFloat(); f.IsInt() {
			i, _ := f.Int(nil)
			return "n:" + i.String()
		}
		return "n~"
	default:
		return "?"
	}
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
		ps.incr.publish(policyPlanEvent{ctx: ctx, closeType: n.typ})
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
	PolicyClient  policy.Client
	Relationships *policy.Relationships
	Skip          bool
}

var _ GraphTransformer = (*policyCloseTransformer)(nil)

func (t *policyCloseTransformer) Transform(g *Graph) error {
	if t.PolicyClient == nil || t.Skip {
		return nil
	}
	rels := t.Relationships
	if rels == nil {
		clientRels := t.PolicyClient.Relationships()
		rels = &clientRels
	}
	if !rels.Incremental || (len(rels.Trees) == 0 && !rels.DetailUpdates) {
		return nil
	}
	closers := make(map[string]*nodePolicyCloseType)
	for key := range policyKeyPathsByType(*rels) {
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
	// Include orphans and type closes, not just configured instances. Both
	// nodes precede nodePolicyEval, but neither delays a dependent resource.
	end := &nodePolicyInputsDone{}
	g.Add(end)
	for v := range g.VerticesSeq() {
		if _, closer := v.(GraphNodeCloseProvider); !closer && v != end {
			g.Connect(end, v)
		}
	}
	g.Add(&nodePolicyStream{})
	return nil
}
