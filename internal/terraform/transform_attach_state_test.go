// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package terraform

import (
	"testing"

	"github.com/hashicorp/terraform/internal/addrs"
	"github.com/hashicorp/terraform/internal/states"
)

func TestAttachStateTransformer(t *testing.T) {
	resourceAddr := addrs.Resource{
		Mode: addrs.ManagedResourceMode,
		Type: "test_thing",
		Name: "a",
	}.Absolute(addrs.RootModuleInstance)
	provider := addrs.AbsProviderConfig{
		Provider: addrs.NewDefaultProvider("test"),
		Module:   addrs.RootModule,
	}
	state := states.BuildState(func(ss *states.SyncState) {
		for _, key := range []addrs.InstanceKey{addrs.IntKey(0), addrs.IntKey(1)} {
			ss.SetResourceInstanceCurrent(resourceAddr.Instance(key), &states.ResourceInstanceObjectSrc{
				Status:    states.ObjectReady,
				AttrsJSON: []byte(`{"id":"before"}`),
			}, provider)
		}
	})

	node := NewNodeAbstractResourceInstance(resourceAddr.Instance(addrs.IntKey(1)))
	g := &Graph{}
	g.Add(node)
	if err := (&AttachStateTransformer{State: state}).Transform(g); err != nil {
		t.Fatal(err)
	}

	if node.instanceState == nil {
		t.Fatal("no state attached")
	}
	if got, want := node.storedProviderConfig.String(), provider.String(); got != want {
		t.Errorf("wrong provider config %s; want %s", got, want)
	}

	// The node must have a copy, so that it cannot change the original state.
	node.instanceState.Current.AttrsJSON = []byte(`{"id":"after"}`)
	original := state.ResourceInstance(resourceAddr.Instance(addrs.IntKey(1)))
	if got, want := string(original.Current.AttrsJSON), `{"id":"before"}`; got != want {
		t.Errorf("original state was modified: %s", got)
	}
}
