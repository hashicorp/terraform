//go:build fips

// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package lang

import (
	"errors"
	"testing"

	"github.com/zclconf/go-cty/cty"
)

func TestFunctionFipsRestricted(t *testing.T) {
	scope := &Scope{
		ConsoleMode: true,
	}
	for name, fn := range scope.Functions() {
		var args []cty.Value
		for _, param := range fn.Params() {
			args = append(args, cty.UnknownVal(param.Type))
		}
		_, err := fn.Call(args)
		if errors.Is(err, FipsRestrictedFuncErr) && !IsFipsRestrictedFunc(name) {
			t.Errorf("function marked as restricted but untracked: %q", name)
		}
		if IsFipsRestrictedFunc(name) && err == nil {
			t.Errorf("function %q tracked as restricted but calling returns no error", name)
		} else if IsFipsRestrictedFunc(name) && !errors.Is(err, FipsRestrictedFuncErr) {
			t.Errorf("function %q tracked as restricted but returns unexpected error:\n%v", name, err)
		}
	}
}
