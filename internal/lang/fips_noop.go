//go:build !fips

// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package lang

import (
	"github.com/zclconf/go-cty/cty/function"
)

func IsFipsRestrictedFunc(name string) bool {
	return false
}

func MakeFipsRestrictedFunc(f function.Function) function.Function {
	return f
}
