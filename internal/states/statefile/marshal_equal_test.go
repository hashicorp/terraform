// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package statefile

import (
	"testing"

	"github.com/hashicorp/terraform/internal/addrs"
	"github.com/hashicorp/terraform/internal/states"
)

func TestStatesMarshalEqual(t *testing.T) {
	addr := addrs.Resource{
		Mode: addrs.ManagedResourceMode,
		Type: "test_thing",
		Name: "a",
	}.Instance(addrs.NoKey).Absolute(addrs.RootModuleInstance)
	provider := addrs.AbsProviderConfig{
		Provider: addrs.NewDefaultProvider("test"),
		Module:   addrs.RootModule,
	}
	object := func(id string) *states.ResourceInstanceObjectSrc {
		return &states.ResourceInstanceObjectSrc{
			Status:    states.ObjectReady,
			AttrsJSON: []byte(`{"id":"` + id + `"}`),
		}
	}
	current := func(id string) *states.State {
		return states.BuildState(func(ss *states.SyncState) {
			ss.SetResourceInstanceCurrent(addr, object(id), provider)
		})
	}
	withDeposed := current("a")
	withDeposed.SyncWrapper().SetResourceInstanceDeposed(addr, states.DeposedKey("00000001"), object("old"), provider)

	tests := map[string]struct {
		a, b *states.State
		want bool
	}{
		"both empty":       {states.NewState(), states.NewState(), true},
		"same object":      {current("a"), current("a"), true},
		"changed object":   {current("a"), current("b"), false},
		"added object":     {states.NewState(), current("a"), false},
		"deposed object":   {current("a"), withDeposed, false},
		"nil second state": {current("a"), nil, false},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			if got := StatesMarshalEqual(test.a, test.b); got != test.want {
				t.Errorf("wrong result %t; want %t", got, test.want)
			}
		})
	}
}
