package main

import (
	"strings"
	"testing"
)

func TestUIStepShapes(t *testing.T) {
	raw := `[
		{"type":"mask","column":"order_number","strategy":"last4","output_column":"order_number"},
		{"type":"string_op","op":"upper","column":"status","params":{},"output_column":"status"},
		{"type":"string_op","op":"lower","column":"currency","params":{},"output_column":"currency"},
		{"type":"expression","language":"duckdb_sql","column":"totals","expression":"json_extract(totals, '$.subtotal')::DOUBLE + json_extract(totals, '$.tax')::DOUBLE","output_column":"total_calc"},
		{"type":"string_op","op":"reverse","column":"code","params":{},"output_column":"code_rev"},
		{"type":"math","column":"amount","expression":"amount * 2","output_column":"amount_x2"},
		{"type":"flatten_inline","column":"meta","json_schema":{"tier":"string"},"output_columns":{"tier":"meta_tier"}},
		{"type":"flatten_child_table","column":"items","child_table":"order_items","parent_pk":"_id"}
	]`

	steps, err := ParseSteps(raw)
	if err != nil {
		t.Fatalf("ParseSteps failed: %v", err)
	}
	if len(steps) != 8 {
		t.Fatalf("expected 8 steps, got %d", len(steps))
	}

	// 0: mask last4
	ops, _, err := StepOps(steps[0])
	if err != nil || len(ops) != 1 || ops[0].Col != "order_number" || !ops[0].InPlace || !strings.Contains(ops[0].Expr, "right(\"order_number\", 4)") {
		t.Fatalf("mask last4 mismatch: ops=%+v err=%v", ops, err)
	}

	// 1: string_op upper
	ops, _, err = StepOps(steps[1])
	if err != nil || len(ops) != 1 || ops[0].Expr != `upper("status")` {
		t.Fatalf("string_op upper mismatch: ops=%+v err=%v", ops, err)
	}

	// 2: string_op lower
	ops, _, err = StepOps(steps[2])
	if err != nil || len(ops) != 1 || ops[0].Expr != `lower("currency")` {
		t.Fatalf("string_op lower mismatch: ops=%+v err=%v", ops, err)
	}

	// 3: expression without output_type preserves natural DuckDB type (NewType == "")
	ops, _, err = StepOps(steps[3])
	if err != nil || len(ops) != 1 || ops[0].Col != "total_calc" || ops[0].NewType != "" {
		t.Fatalf("expression mismatch: ops=%+v err=%v", ops, err)
	}

	// 4: string_op reverse
	ops, _, err = StepOps(steps[4])
	if err != nil || len(ops) != 1 || ops[0].Col != "code_rev" || ops[0].Expr != `reverse("code")` {
		t.Fatalf("string_op reverse mismatch: ops=%+v err=%v", ops, err)
	}

	// 5: math alias
	ops, _, err = StepOps(steps[5])
	if err != nil || len(ops) != 1 || ops[0].Col != "amount_x2" || ops[0].NewType != "DOUBLE" {
		t.Fatalf("math alias mismatch: ops=%+v err=%v", ops, err)
	}

	// 6: flatten_inline alias
	ops, _, err = StepOps(steps[6])
	if err != nil || len(ops) != 1 || ops[0].Col != "meta_tier" {
		t.Fatalf("flatten_inline alias mismatch: ops=%+v err=%v", ops, err)
	}

	// 7: flatten_child_table alias
	_, child, err := StepOps(steps[7])
	if err != nil || child == nil || child.Table != "order_items" || child.PKCol != "parent__id" {
		t.Fatalf("flatten_child_table alias mismatch: child=%+v err=%v", child, err)
	}
}
