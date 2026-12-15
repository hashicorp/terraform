// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package states

import (
	"slices"
	"testing"

	"github.com/hashicorp/terraform/internal/addrs"
)

func TestReadEachConfigResourceInstance(t *testing.T) {
	provider := addrs.AbsProviderConfig{
		Provider: addrs.NewDefaultProvider("test"),
		Module:   addrs.RootModule,
	}
	thing := addrs.Resource{Mode: addrs.ManagedResourceMode, Type: "test_thing", Name: "a"}
	other := addrs.Resource{Mode: addrs.ManagedResourceMode, Type: "test_thing", Name: "b"}
	modA := addrs.RootModuleInstance.Child("m", addrs.StringKey("x"))
	modB := addrs.RootModuleInstance.Child("m", addrs.StringKey("y"))
	obj := &ResourceInstanceObjectSrc{Status: ObjectReady, AttrsJSON: []byte(`{}`)}

	sync := NewState().SyncWrapper()
	sync.SetResourceInstanceCurrent(thing.Instance(addrs.IntKey(0)).Absolute(modA), obj, provider)
	sync.SetResourceInstanceCurrent(thing.Instance(addrs.IntKey(1)).Absolute(modA), obj, provider)
	sync.SetResourceInstanceCurrent(thing.Instance(addrs.NoKey).Absolute(modB), obj, provider)
	sync.SetResourceInstanceCurrent(other.Instance(addrs.NoKey).Absolute(modA), obj, provider)
	sync.SetResourceInstanceCurrent(thing.Instance(addrs.NoKey).Absolute(addrs.RootModuleInstance), obj, provider)
	sync.Close()

	read := func(addr addrs.ConfigResource) []string {
		var got []string
		for s := range ReadEachConfigResourceInstance(sync, addr, func(addr addrs.AbsResourceInstance, _ *ResourceInstance) (string, bool) {
			return addr.String(), true
		}) {
			got = append(got, s)
		}
		slices.Sort(got)
		return got
	}
	inM := thing.InModule(addrs.RootModule.Child("m"))

	want := []string{`module.m["x"].test_thing.a[0]`, `module.m["x"].test_thing.a[1]`, `module.m["y"].test_thing.a`}
	if got := read(inM); !slices.Equal(got, want) {
		t.Fatalf("wrong instances\ngot:  %q\nwant: %q", got, want)
	}
	if got, want := read(thing.InModule(addrs.RootModule)), []string{"test_thing.a"}; !slices.Equal(got, want) {
		t.Fatalf("wrong root instances\ngot:  %q\nwant: %q", got, want)
	}

	// A caller of Lock may change the state directly, so later reads see it.
	state := sync.Lock()
	state.Module(modA).RemoveResource(thing)
	state.EnsureModule(modA).SetResourceInstanceCurrent(thing.Instance(addrs.IntKey(2)), obj, provider)
	sync.Unlock()
	want = []string{`module.m["x"].test_thing.a[2]`, `module.m["y"].test_thing.a`}
	if got := read(inM); !slices.Equal(got, want) {
		t.Fatalf("wrong instances after Lock\ngot:  %q\nwant: %q", got, want)
	}

	// An instance removed directly after Close, without Lock, is skipped.
	sync.state.Module(modB).RemoveResource(thing)
	want = []string{`module.m["x"].test_thing.a[2]`}
	if got := read(inM); !slices.Equal(got, want) {
		t.Fatalf("wrong instances after removal\ngot:  %q\nwant: %q", got, want)
	}
}
