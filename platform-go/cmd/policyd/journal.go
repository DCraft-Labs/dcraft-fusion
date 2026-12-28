package main

import (
	"dcraft/platform/internal/access"
	"dcraft/platform/internal/access/journal"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/policy"
)

// calls is the log of single calls. serveAgentGateway starts it; before that it drops everything.
var calls = &journal.Journal{}

// logDecide notes a question of a service that asks for one of its own callers.
func logDecide(e *policy.Engine, q contract.Question, a contract.Answer) {
	c := journal.Answer(e.State(), []access.Caller{{Who: q.Who, OnBehalfOf: q.OnBehalfOf}}, a)
	c.Action, c.Engine, c.Target = q.Action, q.Engine, q.Tool
	for _, t := range q.Tables {
		c.Tables = append(c.Tables, t.Ref)
	}
	calls.Add(c)
}
