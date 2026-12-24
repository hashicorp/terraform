// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package jsonformat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/hashicorp/terraform/internal/command/jsonplan"
	"github.com/hashicorp/terraform/internal/plans"
)

func TestResourceChangeComment_undecodableIndex(t *testing.T) {
	change := jsonplan.ResourceChange{
		Address: "test_instance.foo",
		// Valid JSON that cannot be decoded into a float64.
		Index:        json.RawMessage(`1e999`),
		ActionReason: jsonplan.ResourceInstanceDeleteBecauseWrongRepetition,
	}

	got := resourceChangeComment(change, plans.Delete, proposedChange)
	if !strings.Contains(got, "because resource uses count or for_each") {
		t.Fatalf("unexpected comment:\n%s", got)
	}
}
