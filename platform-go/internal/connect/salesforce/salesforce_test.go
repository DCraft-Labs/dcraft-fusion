package salesforce

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/appkit/apptest"
)

type M = apptest.M

// ident makes an ID of 18 characters.
func ident(prefix, name string) string { return (prefix + name + strings.Repeat("0", 18))[:18] }

var (
	ann, bob, boss = ident("005", "ann"), ident("005", "bob"), ident("005", "boss")
	a1, a2         = ident("001", "a1"), ident("001", "a2")
	c1, c2         = ident("003", "c1"), ident("003", "c2")
	team           = ident("00G", "team")
	low, high      = ident("00E", "low"), ident("00E", "high")
	profile        = ident("0PS", "p")
)

// org answers like a Salesforce organisation, with a very small part of SOQL.
type org struct {
	sync.Mutex
	rows    map[string][]M
	models  map[string]string
	deleted map[string][]string
	first   string // earliestDateAvailable
	jobs    map[string]string
	rules   []M
	asked   []string                 // every query, also those of bulk jobs
	calls   int                      // requests that count for the daily limit
	slow    int                      // counting more rows than this takes too long. 0: no limit
	page    int                      // rows in each part of a bulk result, otherwise one
	hold    func(path string) func() // may return something to wait for before the answer
}

var (
	soqlForm = regexp.MustCompile(`^SELECT (.+?) FROM (\w+)(?: WHERE (.+))?$`)
	inForm   = regexp.MustCompile(`^(\w+) IN \((.*)\)$`)
	fromForm = regexp.MustCompile(`^(\w+) (>=|<) '?([^']+)'?$`)
)

// run answers a query. Conditions with another form than in the two expressions are not looked at.
func (o *org) run(soql string, deleted bool) ([]string, []M) {
	o.asked = append(o.asked, soql)
	m := soqlForm.FindStringSubmatch(soql)
	fields := strings.Split(strings.ReplaceAll(m[1], " ", ""), ",")
	out := []M{}
	for _, row := range o.rows[m[2]] {
		fits := deleted || row["IsDeleted"] != true
		for _, one := range strings.Split(m[3], " AND ") {
			if w := inForm.FindStringSubmatch(one); w != nil && !holds(w[2], fmt.Sprint(row[w[1]])) {
				fits = false
			}
			if w := fromForm.FindStringSubmatch(one); w != nil && (fmt.Sprint(row[w[1]]) < w[3]) == (w[2] == ">=") {
				fits = false
			}
		}
		if !fits {
			continue
		}
		one := M{}
		for _, f := range fields {
			one[f] = row[f]
		}
		out = append(out, one)
	}
	if fields[0] == "COUNT(Id)" {
		newest := ""
		for _, row := range o.rows[m[2]] {
			newest = max(newest, fmt.Sprint(row["SystemModstamp"]))
		}
		return fields, []M{{"expr0": len(out), "expr1": newest}}
	}
	return fields, out
}

// holds says whether a list has an ID, also in its short form of 15 characters.
func holds(list, id string) bool {
	return strings.Contains(list, "'"+id+"'") || len(id) == 18 && strings.Contains(list, "'"+id[:15]+"'")
}

func (o *org) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, version)
	o.Lock()
	if o.hold != nil {
		if wait := o.hold(path); wait != nil {
			o.Unlock()
			wait()
			o.Lock()
		}
	}
	defer o.Unlock()
	if r.Header.Get("Part") == "" {
		o.calls++
	}
	w.Header().Set("Sforce-Limit-Info", "api-usage=18/500000000")
	part := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case path == "/services/oauth2/token":
		apptest.JSON(w, M{"access_token": "t", "id": "https://login.salesforce.com/id/00D000000000001AAA/" + ann, "instance_url": "https://elsewhere"})
	case path == "/sobjects":
		list := []M{}
		for name := range o.rows {
			list = append(list, M{"name": name, "queryable": true, "replicateable": name == "Account" || name == "Contact"})
		}
		apptest.JSON(w, M{"sobjects": list})
	case part[len(part)-1] == "describe":
		fields := []M{{"name": "Id", "type": "id"}, {"name": "Name", "type": "string"}, {"name": "SystemModstamp", "type": "datetime"}, {"name": "IsDeleted", "type": "boolean"}}
		if part[1] == "Contact" {
			fields = append(fields, M{"name": "AccountId", "type": "reference", "referenceTo": []string{"Account"}})
		}
		apptest.JSON(w, M{"fields": fields})
	case path == "/composite":
		var in struct {
			CompositeRequest []struct{ Method, URL, ReferenceID string }
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		out, queries := []M{}, 0
		o.Unlock()
		for _, one := range in.CompositeRequest {
			if strings.HasPrefix(one.URL, version+"/query") {
				queries++
			}
			ask := httptest.NewRequest(one.Method, one.URL, nil)
			ask.Header.Set("Part", "yes")
			got := httptest.NewRecorder()
			o.ServeHTTP(got, ask)
			body := json.RawMessage(got.Body.Bytes())
			if got.Code != 200 {
				body = json.RawMessage(`[{"errorCode":"X"}]`)
			}
			out = append(out, M{"body": body, "httpStatusCode": got.Code, "referenceId": one.ReferenceID})
		}
		o.Lock()
		if len(in.CompositeRequest) > 25 || queries > 5 {
			w.WriteHeader(400)
			return
		}
		apptest.JSON(w, M{"compositeResponse": out})
	case path == "/query" || path == "/queryAll" || path == "/tooling/query":
		q := r.URL.Query().Get("q")
		_, rows := []string(nil), []M{}
		switch {
		case strings.Contains(q, "FROM RestrictionRule WHERE"):
			rows = []M{{"IsActive": true}}
		case strings.Contains(q, "FROM RestrictionRule"):
			rows = append(rows, o.rules...)
		case strings.Contains(q, "FROM EntityDefinition"):
			for name, model := range o.models {
				rows = append(rows, M{"QualifiedApiName": name, "InternalSharingModel": model})
			}
		default:
			fields, found := o.run(q, path == "/queryAll")
			if fields[0] == "COUNT()" && o.slow > 0 && len(found) > o.slow {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`[{"errorCode":"QUERY_TIMEOUT","message":"x"}]`))
				return
			}
			if fields[0] == "COUNT()" {
				apptest.JSON(w, M{"done": true, "totalSize": len(found), "records": []M{}})
				return
			}
			rows = found
		}
		apptest.JSON(w, M{"done": true, "records": rows})
	case path == "/jobs/query":
		var in struct{ Query string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		id := ident("750", strconv.Itoa(len(o.jobs)+1))
		o.jobs[id] = in.Query
		apptest.JSON(w, M{"id": id})
	case part[0] == "jobs" && part[len(part)-1] == "results": // one row in each part
		fields, rows := o.run(o.jobs[part[2]], false)
		at, _ := strconv.Atoi(r.URL.Query().Get("locator"))
		size := max(1, o.page)
		next, page := "null", rows[min(at, len(rows)):min(at+size, len(rows))]
		if at+size < len(rows) {
			next = strconv.Itoa(at + size)
		}
		w.Header().Set("Sforce-Locator", next)
		w.Header().Set("Sforce-NumberOfRecords", strconv.Itoa(len(page)))
		c := csv.NewWriter(w)
		_ = c.Write(fields)
		for _, row := range page {
			line := make([]string, len(fields))
			for i, f := range fields {
				if row[f] != nil {
					line[i] = fmt.Sprint(row[f])
				}
			}
			_ = c.Write(line)
		}
		c.Flush()
	case part[0] == "jobs":
		apptest.JSON(w, M{"state": "JobComplete"})
	case part[0] == "composite":
		var in struct{ IDs []string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		out := make([]any, len(in.IDs))
		for i, id := range in.IDs {
			if at := slices.IndexFunc(o.rows[part[2]], func(m M) bool { return m["Id"] == id }); at >= 0 {
				out[i] = o.rows[part[2]][at]
			}
		}
		apptest.JSON(w, out)
	case part[len(part)-1] == "deleted":
		list := []M{}
		for _, id := range o.deleted[part[1]] {
			list = append(list, M{"id": id})
		}
		apptest.JSON(w, M{"deletedRecords": list, "earliestDateAvailable": o.first, "latestDateCovered": r.URL.Query().Get("end")})
	default:
		w.WriteHeader(404)
	}
}

func company() *org {
	old := "2020-01-01T00:00:00.000+0000"
	share := func(account, who, level string) M {
		return M{"Id": ident("00r", account[3:5]+who[3:7]), "AccountId": account, "UserOrGroupId": who, "AccountAccessLevel": level, "LastModifiedDate": old}
	}
	return &org{jobs: map[string]string{}, deleted: map[string][]string{}, first: old, models: map[string]string{"Account": "Private", "Contact": "ControlledByParent"},
		rows: map[string][]M{
			"Account":      {{"Id": a1, "Name": "One", "SystemModstamp": old}, {"Id": a2, "Name": "Two", "SystemModstamp": old}},
			"Contact":      {{"Id": c1, "Name": "C1", "AccountId": a1, "SystemModstamp": old}, {"Id": c2, "Name": "C2", "SystemModstamp": old}},
			"AccountShare": {share(a1, ann, "All"), share(a2, team, "Read"), share(a1, team, "None")},
			"User": {{"Id": ann, "Name": "Ann", "Email": "Ann@x.com", "UserRoleId": low, "UserType": "Standard", "IsActive": true},
				{"Id": bob, "Name": "Bob", "Email": "bob@x.com", "UserType": "Standard", "IsActive": true},
				{"Id": boss, "Name": "Boss", "Email": "boss@x.com", "UserRoleId": high, "UserType": "Standard", "IsActive": true}},
			"UserRole":                {{"Id": low, "ParentRoleId": high}, {"Id": high}},
			"Group":                   {{"Id": team, "Name": "Team", "Type": "Regular", "DoesIncludeBosses": false}},
			"GroupMember":             {{"GroupId": team, "UserOrGroupId": bob}},
			"PermissionSet":           {{"Id": profile, "PermissionsViewAllData": false, "HasActivationRequired": false}},
			"PermissionSetAssignment": {{"Id": "x", "AssigneeId": ann, "PermissionSetId": profile}, {"AssigneeId": bob, "PermissionSetId": profile}, {"AssigneeId": boss, "PermissionSetId": profile}},
			"ObjectPermissions": {{"ParentId": profile, "SobjectType": "Account", "PermissionsRead": true, "PermissionsViewAllRecords": false},
				{"ParentId": profile, "SobjectType": "Contact", "PermissionsRead": true, "PermissionsViewAllRecords": false}},
		}}
}

func init() { perSecond, saveEvery = 5000, 0 }

func (o *org) reader(t *testing.T, f appkit.Feed) func(context.Context) error {
	server := httptest.NewServer(o)
	t.Cleanup(server.Close)
	return func(ctx context.Context) error {
		s, err := newSource(connect.Settings{"url": server.URL, "client_id": "c", "client_secret": "s", "objects": "Account, contact"})
		if err != nil {
			t.Fatal(err)
		}
		s.poll, s.people = 20*time.Millisecond, 50*time.Millisecond
		return s.read(ctx, f)
	}
}

func TestSharingChangesAndDeletes(t *testing.T) {
	apptest.Local(t)
	o := company()
	f := apptest.New(t, schema, "Account", "Contact", "access", "principals")
	read := o.reader(t, f)
	f.Run(read, func() bool { return f.Tables()[0].Loaded && f.Len("Account") == 2 && f.Len("Contact") == 2 })
	see := func(want bool, mail, table, id string) {
		t.Helper()
		if f.Sees(mail, table, id) != want {
			t.Errorf("%s sees %s %s: %v\n%v", mail, table, id, !want, f.Row("access", table, id))
		}
	}
	see(true, "ann@x.com", "Account", a1)  // the owner
	see(true, "boss@x.com", "Account", a1) // above the owner
	see(false, "bob@x.com", "Account", a1) // his share gives nothing
	see(true, "bob@x.com", "Account", a2)  // through the group
	see(false, "ann@x.com", "Account", a2)
	see(true, "ann@x.com", "Contact", c1) // with its account
	see(false, "bob@x.com", "Contact", c1)
	see(false, "ann@x.com", "Contact", c2) // without an account it is private

	now := func() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000+0000") }
	o.Lock()
	o.rows["Account"][0]["Name"], o.rows["Account"][0]["SystemModstamp"] = "Uno", now()
	o.rows["AccountShare"] = append(o.rows["AccountShare"], M{"Id": ident("00r", "new"), "AccountId": a1, "UserOrGroupId": bob, "AccountAccessLevel": "Read", "LastModifiedDate": now()})
	o.rows["Account"] = o.rows["Account"][:1]
	o.rows["AccountShare"] = slices.DeleteFunc(o.rows["AccountShare"], func(m M) bool { return m["AccountId"] == a2 })
	o.deleted["Account"] = []string{a2, a1} // a1 came back from the bin
	o.Unlock()
	later := func(raw string) string { // Salesforce lists deletes by the minute, so some time must have passed
		return regexp.MustCompile(`"deleted":"[^"]*"`).ReplaceAllString(raw, `"deleted":"`+time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)+`"`)
	}
	f.Edit(later)
	f.Run(read, func() bool {
		return f.Row("Account", a1)["Name"] == "Uno" && f.Row("Account", a2) == nil && f.Row("access", "Account", a2) == nil && f.Sees("bob@x.com", "Contact", c1)
	})
	see(true, "bob@x.com", "Account", a1)

	// Without the right to read the object, a share does not help.
	o.Lock()
	o.rows["ObjectPermissions"] = o.rows["ObjectPermissions"][:1]
	o.Unlock()
	f.Run(read, func() bool { return !f.Sees("ann@x.com", "Contact", c1) })

	// The list of deletes was cleared: everything is sent again, so that nothing stays behind.
	o.Lock()
	o.rows["Contact"], o.first = o.rows["Contact"][:1], now()
	o.Unlock()
	f.Edit(later)
	f.Run(read, func() bool {
		return slices.Contains(f.Ops(), "Contact TRUNCATE") && f.Row("Contact", c2) == nil && f.Row("Contact", c1) != nil && f.Sees("ann@x.com", "Account", a1)
	})
}

func TestRestrictionRuleHidesAll(t *testing.T) {
	apptest.Local(t)
	o := company()
	o.rules = []M{{"Id": ident("0rr", "1"), "TargetEntity": "Account", "EnforcementType": "Restrict"}}
	f := apptest.New(t, schema, "Account", "access", "principals")
	f.Run(o.reader(t, f), func() bool { return f.Tables()[0].Loaded })
	if row := f.Row("access", "Account", a1); row["state"] != appkit.Unknown || f.Sees("ann@x.com", "Account", a1) {
		t.Error(row)
	}
}

func TestPlans(t *testing.T) {
	zero := 0
	custom, err := layout("Bill__c", []field{{Name: "Id", Type: "id"}, {Name: "SystemModstamp", Type: "datetime"},
		{Name: "Order__c", Type: "reference", CascadeDelete: true, RelationshipOrder: &zero, ReferenceTo: []string{"Order__c"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		own, above string
		want       plan
	}{
		{"ReadWrite", "", plan{public: true}},
		{"ControlledByParent", "Private", plan{share: "Order__Share", of: "ParentId", level: "AccessLevel", by: "Order__c", object: "Order__c"}},
		{"ControlledByParent", "Read", plan{public: true, by: "Order__c", object: "Order__c"}},
	} {
		if got := planOf(custom, map[string]string{"Bill__c": c.own, "Order__c": c.above}); got != c.want {
			t.Errorf("%s below %s: %+v", c.own, c.above, got)
		}
	}
	for _, m := range []map[string]string{{}, {"Bill__c": "Private"}, {"Bill__c": "ControlledByCampaign"}, {"Bill__c": "ControlledByParent", "Order__c": "ControlledByParent"}} {
		if planOf(custom, m).why == "" {
			t.Errorf("%v is not treated as unknown", m)
		}
	}
}

func TestValues(t *testing.T) {
	for _, c := range []struct {
		kind, in string
		want     any
	}{{"currency", "1.0E7", "10000000.00"}, {"currency", "12345678901234.56", "12345678901234.56"}, {"int", "7", int64(7)}, {"boolean", "true", true},
		{"datetime", "2026-01-01T10:00:00.000+0000", "2026-01-01T10:00:00.000Z"}, {"string", "", nil}} {
		if got := value(field{Type: c.kind, Scale: 2}, c.in); got != c.want {
			t.Errorf("%s %q: %v", c.kind, c.in, got)
		}
	}
	if got := in([]string{a1, "x' OR Id != '"}); got != " IN ('"+a1+"')" {
		t.Error(got)
	}
}
