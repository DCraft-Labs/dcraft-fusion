package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/access"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/policy"
	"dcraft/platform/internal/residency"
)

func regions(options string, policies ...contract.Policy) (*policy.Engine, http.Handler) {
	e := policy.NewEngine(time.Hour)
	access.Register(e)
	residency.Register(e)
	clean := map[string][]string{"total": {"none"}, "mail": {"personal"}}
	e.Load(contract.Bundle{
		Policies: policies,
		Options:  map[string]json.RawMessage{"residency": json.RawMessage(options)},
		Tables:   map[string]contract.TableInfo{"eu.people": {Tags: clean}, "in.people": {Tags: clean}, "sums.india": {Tags: clean}},
		TableRegions: map[string][]string{"eu.people": {"eu-central-1"}, "in.people": {"ap-south-1"}, "sums.india": {"ap-south-1"},
			"twice.x": {"eu-central-1", "ap-south-1"}, "ie.people": {"eu-west-1"}},
		Users: []contract.User{{ID: "u1", Username: "ann"}},
	})
	return e, routes(e, "secret")
}

const twoEngines = `"engines":[{"engine":"trino","region":"eu-central-1"},{"engine":"trino-in","region":"AP-SOUTH-1"},{"engine":"trino-us","region":"us-east-1"}],"shared_tables":["sums.*"]`

func TestAQueryGoesToTheRegionOfItsTables(t *testing.T) {
	_, h := regions(`{"region_routing":"enforce",` + twoEngines + `}`)
	for _, c := range []struct{ tables, engine, reason string }{
		{`["eu.people"]`, "trino", ""},
		{`["In.People"]`, "trino-in", ""},
		{`["eu.people","sums.india"]`, "trino", ""},
		{`["sums.india"]`, "", ""}, // may be read from anywhere: the usual engine
		{`["eu.people","in.people"]`, "", "eu.people is stored in eu-central-1"},
		{`["twice.x"]`, "", "stored in ap-south-1"},
		{`["ie.people"]`, "", "no engine in eu-west-1"},
		{`["x.y"]`, "", "not known"},
		{`[]`, "", ""},
	} {
		var out struct{ Engine, Reason string }
		if call(t, h, "/v1/queryflux/route", `{"engines":["trino","trino-in","trino-us"],"tables":`+c.tables+`}`, &out); out.Engine != c.engine || !strings.Contains(out.Reason, c.reason) || (c.reason == "") != (out.Reason == "") {
			t.Errorf("%s: %+v", c.tables, out)
		}
	}
}

func ask(t *testing.T, h http.Handler, group, schema, table, columns string) accessDecision {
	t.Helper()
	var out struct {
		Result struct{ Resources []accessDecision }
	}
	call(t, h, "/v1/data/queryflux/access", `{"input":{"identity":{`+annSays+`},"action":{"operation":"table.select","resources":[{"schema":"`+schema+
		`","table":"`+table+`","columns":`+columns+`}]},"context":{"engine":"trino","clusterGroup":"`+group+`"}}}`, &out)
	return out.Result.Resources[0]
}

func TestAnEngineReadsOnlyItsRegion(t *testing.T) {
	_, h := regions(`{"region_routing":"enforce",` + twoEngines + `}`)
	for _, c := range []struct {
		group, schema, table, columns string
		allow                         bool
	}{
		{"trino", "eu", "people", `null`, true},
		{"trino-in", "in", "people", `["mail"]`, true},
		{"trino", "in", "people", `["total"]`, false},
		{"trino-us", "eu", "people", `["total"]`, false},
		{"trino-xx", "eu", "people", `["total"]`, false}, // nobody said where it runs
		{"trino", "sums", "india", `["total"]`, true},
		{"trino", "sums", "india", `["mail"]`, false},
		{"trino", "sums", "india", `["new"]`, false},
		{"trino", "sums", "india", `null`, false},
		{"trino", "twice", "x", `["total"]`, false},
		{"trino", "un", "known", `["total"]`, false},
	} {
		if d := ask(t, h, c.group, c.schema, c.table, c.columns); d.Allow != c.allow || (d.Reason == "") != c.allow {
			t.Errorf("%+v: %+v", c, d)
		}
	}
	for _, options := range []string{`{"region_routing":"watch",` + twoEngines + `}`, `{` + twoEngines + `}`} {
		if _, h = regions(options); !ask(t, h, "trino", "in", "people", `["total"]`).Allow {
			t.Errorf("%s must stop nothing", options)
		}
	}
	_, h = regions(`{"region_routing":"enforce","engines":"broken"}`)
	if ask(t, h, "trino", "eu", "people", `["total"]`).Allow {
		t.Error("settings that cannot be read must refuse")
	}
}

// A rule must look at the engine that really runs the query, not at the first one of its type.
func TestARuleKnowsTheEngineOfTheRegion(t *testing.T) {
	rule := contract.Policy{ID: "r", Module: "residency", Mode: "enforce", Rule: contract.Rule{Effect: "deny", AllowedRegions: []string{"eu-*"}},
		Scope: contract.Scope{Subjects: []string{"*"}, Tables: []string{"*"}, Engines: []string{"trino"}}}
	_, h := regions(`{`+twoEngines+`}`, rule)
	if !ask(t, h, "trino", "eu", "people", `["mail"]`).Allow || ask(t, h, "trino-in", "eu", "people", `["mail"]`).Allow || ask(t, h, "trino-zz", "eu", "people", `["mail"]`).Allow {
		t.Error("the region of the engine was mixed up")
	}
	if !ask(t, h, "analytics", "eu", "people", `["mail"]`).Allow {
		t.Error("a group with a name of its own counts as its type, as before")
	}
}

func TestAnAgentHearsAboutTwoRegions(t *testing.T) {
	e, _ := regions(`{"region_routing":"enforce",` + twoEngines + `}`)
	if why := otherRegion(e.State(), "select 1 from eu.people a join iceberg.in.people b on true"); !strings.Contains(why, "each region on its own") {
		t.Error(why)
	}
	if why := otherRegion(e.State(), "select count(*) from in.people"); why != "" {
		t.Error(why)
	}
}

func TestWatchedRegionsAreLogged(t *testing.T) {
	e, _ := regions(`{"region_routing":"watch",` + twoEngines + `}`)
	c, ok := queryCall(e, []byte(`{"input":{"identity":{`+annSays+`},"action":{"operation":"table.select","resources":[{"schema":"in","table":"people","columns":["total"]}]},"context":{"engine":"trino","clusterGroup":"trino"}}}`),
		[]byte(`{"result":{"resources":[{"table":"in.people","allow":true}]}}`))
	if !ok || c.Decision != "allow" || !strings.Contains(c.Reason, "only watched") || !strings.Contains(c.Reason, "ap-south-1") {
		t.Errorf("%+v", c)
	}
}
