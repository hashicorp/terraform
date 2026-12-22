//go:build fips

// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package lang

import (
	"errors"
	"slices"

	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
)

var restrictedFunctions = []string{
	"bcrypt",
	"md5",
	"filemd5",
	"sha1",
	"filesha1",
	"uuidv5",
	"rsadecrypt",
	"core::bcrypt",
	"core::md5",
	"core::filemd5",
	"core::sha1",
	"core::filesha1",
	"core::uuidv5",
	"core::rsadecrypt",
}

func IsFipsRestrictedFunc(name string) bool {
	return slices.Contains(restrictedFunctions, name)
}

func MakeFipsRestrictedFunc(f function.Function) function.Function {
	return function.New(&function.Spec{
		Description: f.Description(),
		Params:      f.Params(),
		VarParam:    f.VarParam(),
		Type: func(args []cty.Value) (cty.Type, error) {
			return cty.DynamicPseudoType, FipsRestrictedFuncErr
		},
		Impl: func(args []cty.Value, retType cty.Type) (cty.Value, error) {
			return cty.DynamicVal, FipsRestrictedFuncErr
		},
	})
}

var FipsRestrictedFuncErr = errors.New("function not available under FIPS 140 mode")
