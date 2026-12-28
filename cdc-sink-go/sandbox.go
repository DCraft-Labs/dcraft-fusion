package main

// What a customer writes in a step is one expression on one row. It is checked on the tree of DuckDB's own parser against
// the list in expression_functions.json, which the control plane and transform-worker/sandbox.py share.

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
)

//go:embed expression_functions.json
var functionList []byte

var stepList = func() (l struct{ Functions, Operators, Windows []string }) {
	if err := json.Unmarshal(functionList, &l); err != nil {
		panic(err)
	}
	return l
}()

var (
	stepFunctions = setOf(stepList.Functions, stepList.Operators)
	stepWindows   = setOf(stepList.Windows, []string{"count_star"})
	stepParts     = setOf([]string{"BETWEEN", "CASE", "CAST", "COLLATE", "COLUMN_REF", "COMPARISON", "CONJUNCTION", "CONSTANT", "FUNCTION", "LAMBDA", "OPERATOR", "WINDOW"})
)

func setOf(lists ...[]string) map[string]bool {
	out := map[string]bool{}
	for _, l := range lists {
		for _, s := range l {
			out[s] = true
		}
	}
	return out
}

// lock closes files, network and settings. It comes before the first step of a customer.
func (t *Transformer) lock(ctx context.Context) error {
	for _, q := range []string{"SET ieee_floating_point_ops=false", "SET enable_external_access=false", "SET lock_configuration=true"} {
		if err := t.run(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

// goodExpressions remembers what passed: the check is short, but would run for every batch.
var goodExpressions = struct {
	sync.Mutex
	m map[string]bool
}{m: map[string]bool{}}

const mostRemembered = 1000

// checkSteps refuses an expression that is more than one expression on one row, before anything of it runs.
func (t *Transformer) checkSteps(ctx context.Context, steps []Step) error {
	for i, s := range steps {
		if s.Type != "expression" && s.Type != "math_op" && s.Type != "math" {
			continue
		}
		text := s.str("expression", "")
		if text == "" {
			continue
		}
		goodExpressions.Lock()
		good := goodExpressions.m[text]
		goodExpressions.Unlock()
		if good {
			continue
		}
		if err := t.checkExpression(ctx, text); err != nil {
			return fmt.Errorf("transform step %d (%s): %w", i+1, s.Type, err)
		}
		goodExpressions.Lock()
		if len(goodExpressions.m) >= mostRemembered {
			clear(goodExpressions.m)
		}
		goodExpressions.m[text] = true
		goodExpressions.Unlock()
	}
	return nil
}

// bracketed is the text that is checked and run. The new line ends a comment, which would hide the closing bracket.
func bracketed(expression string) string { return "(" + expression + "\n)" }

func (t *Transformer) checkExpression(ctx context.Context, text string) error {
	tree, err := t.tree(ctx, "SELECT "+bracketed(text))
	if err != nil {
		return err
	}
	plain, err := t.tree(ctx, "SELECT "+bracketed("1"))
	if err != nil {
		return err
	}
	statements, _ := tree["statements"].([]any)
	if len(statements) != 1 {
		return errors.New("the expression holds several statements")
	}
	node, wanted := nodeOf(statements[0]), nodeOf(plain["statements"].([]any)[0])
	list, _ := node["select_list"].([]any)
	same := len(list) == 1
	for k, v := range wanted {
		same = same && (k == "select_list" || reflect.DeepEqual(node[k], v))
	}
	if !same {
		return errors.New("a step is one expression on the columns of one row, without a query around it")
	}
	return judge(list[0])
}

func nodeOf(statement any) map[string]any {
	s, _ := statement.(map[string]any)
	n, _ := s["node"].(map[string]any)
	return n
}

func (t *Transformer) tree(ctx context.Context, sql string) (map[string]any, error) {
	unreadable := errors.New("the expression cannot be read")
	_, recs, err := t.query(ctx, "SELECT CAST(json_serialize_sql("+ql(sql)+") AS VARCHAR)")
	if err != nil {
		return nil, unreadable
	}
	defer releaseAll(recs)
	if len(recs) == 0 || recs[0].NumRows() != 1 {
		return nil, unreadable
	}
	var out map[string]any
	if json.Unmarshal([]byte(recs[0].Column(0).ValueStr(0)), &out) != nil {
		return nil, unreadable
	}
	if out["error"] == true {
		if out["error_type"] == "parser" {
			return nil, fmt.Errorf("%w: %s", unreadable, truncate(fmt.Sprint(out["error_message"]), 200))
		}
		return nil, errors.New("a step is one expression, not a statement")
	}
	return out, nil
}

func judge(part any) error {
	switch p := part.(type) {
	case []any:
		for _, x := range p {
			if err := judge(x); err != nil {
				return err
			}
		}
	case map[string]any:
		kind, isPart := p["class"].(string)
		name, _ := p["function_name"].(string)
		name = strings.ToLower(name)
		switch {
		case kind == "CONSTANT":
			return nil
		case kind == "SUBQUERY" || !isPart && (p["from_table"] != nil || p["statements"] != nil):
			return errors.New("the expression holds a query. A step works on the columns of one row")
		case isPart && !stepParts[kind]:
			return fmt.Errorf("the expression uses %s, which is not allowed in a step", strings.ToLower(kind))
		case kind == "FUNCTION" && !stepFunctions[name] && stepWindows[name]:
			return fmt.Errorf("the function %s works on several rows. A step works on one row", name)
		case kind == "FUNCTION" && !stepFunctions[name], kind == "WINDOW" && !stepWindows[name]:
			return fmt.Errorf("the function %s is not allowed in a step", truncate(name, 60))
		}
		for _, x := range p {
			if err := judge(x); err != nil {
				return err
			}
		}
	}
	return nil
}
