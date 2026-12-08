// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package addrs

// CtxAttr is the address of an attribute of the "ctx" object in
// the interpolation scope, like "ctx.source".
type CtxAttr struct {
	referenceable
	Name string
}

func (sa CtxAttr) String() string {
	return "ctx." + sa.Name
}

func (sa CtxAttr) UniqueKey() UniqueKey {
	return sa // A CtxAttr is its own UniqueKey
}

func (sa CtxAttr) uniqueKeySigil() {}
