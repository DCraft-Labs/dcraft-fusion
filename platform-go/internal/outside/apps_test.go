package outside

// The vendors here are stand-ins written from their public documentation. Nothing talks to a real one.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit/apptest"
	"dcraft/platform/internal/erase"
)

const ann = "Ann@Example.com"

// vendor serves a stand-in and points base at it.
func vendor(t *testing.T, base *string, h http.HandlerFunc) *httptest.Server {
	apptest.Local(t)
	s := httptest.NewServer(h)
	old := *base
	*base = s.URL
	t.Cleanup(func() { *base = old; s.Close() })
	return s
}

// plane is what the control plane does between two jobs: it hands on what was kept, and after the approval the records.
type plane struct {
	t *testing.T
	p place
}

func newPlane(t *testing.T, way string, settings connect.Settings, items ...item) *plane {
	if settings["password"] == nil {
		settings["password"] = "rk_its-own-key"
	}
	return &plane{t: t, p: place{Way: way, Settings: settings, Items: items, Now: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}}
}

func (c *plane) job(run func(system) (*report, error)) *report {
	c.t.Helper()
	p := c.p
	s, err := open(context.Background(), &p)
	if err != nil {
		c.t.Fatal(err)
	}
	defer s.Close()
	r, err := run(s)
	if err != nil {
		c.t.Fatal(err)
	}
	raw, err := json.Marshal(r)
	if err != nil {
		c.t.Fatal(err)
	}
	out := &report{}
	if err := json.Unmarshal(raw, out); err != nil {
		c.t.Fatal(err)
	}
	if out.Keep != nil {
		c.p.Kept = *out.Keep
	}
	return out
}

func (c *plane) look(who erase.Person) *report {
	c.t.Helper()
	return c.job(func(s system) (*report, error) { return s.Look(context.Background(), who) })
}

func (c *plane) erase(who erase.Person) *report {
	c.t.Helper()
	return c.job(func(s system) (*report, error) { return s.Erase(context.Background(), who) })
}

func (c *plane) approve() {
	if c.p.ApprovedIDs == nil {
		c.p.ApprovedIDs = map[string][]string{}
	}
	for name, ids := range c.p.Kept.Seen {
		c.p.ApprovedIDs[name] = append(c.p.ApprovedIDs[name], ids...)
	}
}

func stuck(r *report) string {
	var out []string
	for _, p := range r.Parts {
		if p.Stuck != "" {
			out = append(out, p.Stuck)
		}
	}
	return strings.Join(out, " ")
}

func decode(r *http.Request) map[string]any {
	var in map[string]any
	_ = json.NewDecoder(r.Body).Decode(&in)
	return in
}

type fakeHubSpot struct {
	contacts map[string][2]string // id: address, further addresses
	refuse   bool
	deleted  []string
}

func (f *fakeHubSpot) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer rk_its-own-key" {
		w.WriteHeader(401)
		return
	}
	list := func(match func(c [2]string) bool) {
		out := []any{}
		for id, c := range f.contacts {
			if match(c) {
				out = append(out, map[string]any{"id": id, "properties": map[string]string{"email": c[0], "hs_additional_emails": c[1]}})
			}
		}
		apptest.JSON(w, apptest.M{"status": "COMPLETE", "results": out})
	}
	switch r.URL.Path {
	case "/crm/v3/objects/contacts":
		apptest.JSON(w, apptest.M{"results": []any{}})
	case "/crm/v3/objects/contacts/batch/read":
		want := decode(r)["inputs"].([]any)[0].(map[string]any)["id"].(string)
		list(func(c [2]string) bool { return strings.EqualFold(c[0], want) })
	case "/crm/v3/objects/contacts/search": // by words, so it finds more than the address
		list(func(c [2]string) bool { return c[1] != "" })
	case "/crm/v3/objects/contacts/gdpr-delete":
		in := decode(r)
		if f.refuse {
			w.WriteHeader(403)
			apptest.JSON(w, apptest.M{"category": "MISSING_SCOPES", "message": "no " + strings.ToLower(ann)})
			return
		}
		if in["idProperty"] != nil {
			panic("deleting by address can put an address on the block list")
		}
		delete(f.contacts, in["objectId"].(string))
		f.deleted = append(f.deleted, in["objectId"].(string))
		w.WriteHeader(204)
	default:
		w.WriteHeader(404)
	}
}

func TestHubSpotErasesOnlyApprovedContactsOfThePerson(t *testing.T) {
	f := &fakeHubSpot{contacts: map[string][2]string{
		"1": {"ann@example.com", ""}, "2": {"a.smith@example.com", "old@x.org;ann@example.com"}, "3": {"bob@example.com", "joann@example.com"}}}
	vendor(t, &hubspotBase, f.serve)
	c, who := newPlane(t, "hubspot", connect.Settings{}), somebody(t, ann)
	r := c.look(who)
	if r.Left != 2 || r.Blocked != "" || !slices.Equal(c.p.Kept.Seen["contacts"], []string{"1", "2"}) {
		t.Fatalf("%+v %v", r, c.p.Kept.Seen)
	}
	c.approve()
	f.contacts["4"] = [2]string{"ann@example.com", ""} // made by a form after the approval
	if r = c.erase(who); r.Blocked == "" || len(f.deleted) != 0 {
		t.Fatalf("a contact nobody approved: %+v, deleted %v", r, f.deleted)
	}
	c.approve()
	f.refuse = true
	if r = c.erase(who); !strings.Contains(stuck(r), "403") || strings.Contains(strings.ToLower(stuck(r)), "ann@example") {
		t.Fatalf("a refusal must be said without the person: %q", stuck(r))
	}
	f.refuse = false
	if r = c.erase(who); stuck(r) != "" || r.Left != 3 || len(f.contacts) != 1 {
		t.Fatalf("%+v %v", r, f.contacts)
	}
	if r = c.look(who); r.Left != 0 || !strings.Contains(strings.Join(r.Notes, " "), "30 days") {
		t.Fatalf("%+v", r)
	}
}

func TestAValueThatIsNoAddressIsNotReportedAsNothingThere(t *testing.T) {
	vendor(t, &hubspotBase, func(w http.ResponseWriter, _ *http.Request) { t.Error("nothing is to be asked") })
	r := newPlane(t, "hubspot", connect.Settings{}).look(somebody(t, "customer-4711"))
	if !strings.Contains(r.Blocked, "e-mail address") || len(r.Parts) != 0 {
		t.Fatalf("%+v", r)
	}
}

type fakeStripe struct {
	customers map[string]string // id: address
	status    string            // of the redaction job
	refused   bool              // validation finds something in the way
	jobs      int
	redact    []string
}

func (f *fakeStripe) serve(w http.ResponseWriter, r *http.Request) {
	job := func() {
		apptest.JSON(w, apptest.M{"id": "prj_1", "status": f.status, "created": time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).Unix()})
	}
	list := func(match func(address string) bool) {
		out := []any{}
		for id, mail := range f.customers {
			if match(mail) {
				out = append(out, apptest.M{"id": id, "email": mail})
			}
		}
		apptest.JSON(w, apptest.M{"data": out, "has_more": false})
	}
	switch path := r.URL.Path; {
	case path == "/v1/customers" && r.URL.Query().Get("email") != "": // the list compares letter by letter
		list(func(m string) bool { return m == r.URL.Query().Get("email") })
	case path == "/v1/customers":
		list(func(string) bool { return false })
	case path == "/v1/customers/search":
		word := strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(r.URL.Query().Get("query"), `email:"`), `"`))
		list(func(m string) bool { return strings.Contains(strings.ToLower(m), word) })
	case strings.HasPrefix(path, "/v1/customers/") && r.Method == http.MethodDelete:
		delete(f.customers, strings.TrimPrefix(path, "/v1/customers/"))
		apptest.JSON(w, apptest.M{"deleted": true})
	case path == "/v1/privacy/redaction_jobs" && r.Method == http.MethodGet:
		apptest.JSON(w, apptest.M{"data": []any{}})
	case path == "/v1/privacy/redaction_jobs":
		_ = r.ParseForm()
		if r.Header.Get("Idempotency-Key") == "" {
			w.WriteHeader(400)
			return
		}
		f.jobs, f.redact, f.status = f.jobs+1, r.PostForm["objects[customers][]"], "validating"
		job()
	case path == "/v1/privacy/redaction_jobs/prj_1/validate":
		f.status = "validating"
		job()
	case path == "/v1/privacy/redaction_jobs/prj_1/run":
		if f.status != "ready" {
			w.WriteHeader(400)
			return
		}
		f.status = "redacting"
		job()
	case path == "/v1/privacy/redaction_jobs/prj_1/validation_errors":
		apptest.JSON(w, apptest.M{"data": []any{apptest.M{"code": "transaction_too_recent", "message": "ann@example.com paid yesterday"}}})
	case path == "/v1/privacy/redaction_jobs/prj_1":
		if f.status == "validating" {
			if f.status = "ready"; f.refused {
				f.status = "failed"
			}
		}
		job()
	default:
		w.WriteHeader(404)
	}
}

func TestStripeDeletesTheCustomerAndSeesTheRedactionThrough(t *testing.T) {
	stripeWait = time.Millisecond
	f := &fakeStripe{customers: map[string]string{"cus_A": "Ann@Example.com", "cus_B": "joann@example.com"}, refused: true}
	vendor(t, &stripeBase, f.serve)
	c, who := newPlane(t, "stripe", connect.Settings{"redaction": true}), somebody(t, ann)
	if r := c.look(who); !slices.Equal(c.p.Kept.Seen["customers"], []string{"cus_A"}) {
		t.Fatalf("an address in other capital letters: %+v", r)
	}
	c.approve()
	r := c.erase(who)
	if len(f.customers) != 1 || !strings.Contains(stuck(r), "transaction_too_recent") || strings.Contains(stuck(r), "ann@") || c.p.Kept.Job != "prj_1" {
		t.Fatalf("%+v %q", f.customers, stuck(r))
	}
	if r = c.look(who); !strings.Contains(stuck(r), `"failed"`) {
		t.Fatalf("the refused job is forgotten: %+v", r)
	}
	f.refused = false // the payment is old enough now
	if r = c.erase(who); stuck(r) != "" || f.jobs != 1 || f.status != "redacting" || !slices.Equal(f.redact, []string{"cus_A"}) {
		t.Fatalf("%+v %v %s", r, f.redact, f.status)
	}
	r = c.look(who)
	if len(r.Parts) != 1 || r.Parts[0].Effect != "expires" || r.Parts[0].Until.Format(time.DateOnly) != "2026-12-31" {
		t.Fatalf("%+v", r.Parts)
	}
	f.status = "succeeded"
	if r = c.look(who); r.Left != 0 {
		t.Fatalf("%+v", r)
	}
}

func TestStripeWithoutRedactionSaysWhatStaysAndRefusesTheSecretKey(t *testing.T) {
	f := &fakeStripe{customers: map[string]string{"cus_A": "ann@example.com"}}
	vendor(t, &stripeBase, f.serve)
	c, who := newPlane(t, "stripe", connect.Settings{}), somebody(t, ann)
	c.look(who)
	c.approve()
	if r := c.erase(who); f.jobs != 0 || !strings.Contains(strings.Join(r.Notes, " "), "redaction job is not switched on") {
		t.Fatalf("%+v", r)
	}
	if _, err := open(context.Background(), &place{Way: "stripe", Settings: connect.Settings{"password": "sk_live_x"}}); err == nil || strings.Contains(err.Error(), "sk_live_x") {
		t.Fatalf("%v", err)
	}
}

type fakeSalesforce struct {
	records map[string]bool // id: in the Recycle Bin
	may     bool
	refuse  string // id that cannot be deleted
	upload  []string
}

var sfEmail = regexp.MustCompile(`^SELECT Id, IsDeleted FROM Contact WHERE Email IN \('ann@example\.com'\)$`)

func (f *fakeSalesforce) serve(w http.ResponseWriter, r *http.Request) {
	rows := func(ids ...string) {
		out := []any{}
		for _, id := range ids {
			out = append(out, apptest.M{"Id": id, "IsDeleted": f.records[id]})
		}
		apptest.JSON(w, apptest.M{"done": true, "records": out})
	}
	const job = salesforceAPI + "/jobs/ingest/750000000000001AAA"
	switch path := r.URL.Path; {
	case path == "/services/oauth2/token":
		apptest.JSON(w, apptest.M{"access_token": "t", "id": "https://login.salesforce.com/id/00D000000000001AAA/005000000000001AAA"})
	case path == salesforceAPI+"/queryAll":
		q := r.URL.Query().Get("q")
		switch {
		case strings.Contains(q, "PermissionsBulkApiHardDelete"):
			if f.may {
				rows("0PA000000000001AAA")
			} else {
				rows()
			}
		case sfEmail.MatchString(q):
			var ids []string
			for id := range f.records {
				ids = append(ids, id)
			}
			slices.Sort(ids)
			rows(ids...)
		default:
			rows()
		}
	case path == salesforceAPI+"/jobs/ingest":
		if decode(r)["operation"] != "hardDelete" {
			w.WriteHeader(400)
			return
		}
		apptest.JSON(w, apptest.M{"id": "750000000000001AAA", "state": "Open"})
	case path == job+"/batches":
		body, _ := io.ReadAll(r.Body)
		f.upload = strings.Fields(string(body))[1:]
		w.WriteHeader(201)
	case path == job && r.Method == http.MethodPatch:
		apptest.JSON(w, apptest.M{"state": "UploadComplete"})
	case path == job:
		failed := 0
		for _, id := range f.upload {
			if id == f.refuse {
				failed = 1
			} else {
				delete(f.records, id)
			}
		}
		apptest.JSON(w, apptest.M{"state": "JobComplete", "numberRecordsFailed": failed})
	case path == job+"/failedResults/":
		_, _ = io.WriteString(w, "\"sf__Id\",\"sf__Error\",Id\n\""+f.refuse+"\",\"DELETE_FAILED:ann@example.com has cases\","+f.refuse+"\n")
	default:
		w.WriteHeader(404)
	}
}

func TestSalesforceHardDeletesAndSaysWhatItCouldNot(t *testing.T) {
	salesforceWait = time.Millisecond
	a, b, old := "003000000000001AAA", "003000000000002AAA", "003000000000003AAA"
	f := &fakeSalesforce{records: map[string]bool{a: false, b: false, old: true}, refuse: b}
	s := vendor(t, new(string), f.serve)
	settings := connect.Settings{"url": s.URL, "client_id": "erasing", "password": "secret"}
	c, who := newPlane(t, "salesforce", settings, item{Name: "Contact", Column: "Email"}), somebody(t, ann)
	p := c.p
	sys, err := open(context.Background(), &p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sys.Check(context.Background()); err == nil || !strings.Contains(err.Error(), "Bulk API Hard Delete") {
		t.Fatalf("a login that may not delete for good: %v", err)
	}
	f.may = true
	if _, err := sys.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	r := c.look(who)
	if !slices.Equal(c.p.Kept.Seen["Contact"], []string{a, b}) || !strings.Contains(stuck(r), "Recycle Bin") {
		t.Fatalf("%+v %v", r, c.p.Kept.Seen)
	}
	c.approve()
	r = c.erase(who)
	if _, there := f.records[a]; there || !strings.Contains(stuck(r), "DELETE_FAILED") || strings.Contains(stuck(r), "ann@") {
		t.Fatalf("%v %q", f.records, stuck(r))
	}
	f.refuse = ""
	delete(f.records, old) // somebody emptied the bin
	if r = c.erase(who); stuck(r) != "" || len(f.records) != 0 {
		t.Fatalf("%v %+v", f.records, r)
	}
	if r = c.look(who); r.Left != 0 {
		t.Fatalf("%+v", r)
	}
	if _, err := open(context.Background(), &place{Way: "salesforce", Settings: settings, Items: []item{{Name: "Contact", Column: "Email = '' OR Name"}}}); err == nil {
		t.Fatal("a field name that is a piece of a query")
	}
}

func TestAtlassianAsksOnceAndWaitsFourteenDays(t *testing.T) {
	asked := 0
	listed := true
	var s *httptest.Server
	s = vendor(t, &atlassianBase, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/admin/v1/orgs/org-1/users" && r.URL.Query().Get("cursor") == "":
			apptest.JSON(w, apptest.M{"data": []any{apptest.M{"account_id": "x1", "email": "bob@example.com"}},
				"links": apptest.M{"next": s.URL + "/admin/v1/orgs/org-1/users?cursor=2"}})
		case r.URL.Path == "/admin/v1/orgs/org-1/users":
			data := []any{}
			if listed {
				data = []any{apptest.M{"account_id": "a1", "email": "Ann@example.com"}}
			}
			apptest.JSON(w, apptest.M{"data": data, "links": apptest.M{}})
		case r.URL.Path == "/users/a1/manage/lifecycle/delete":
			asked++
			w.WriteHeader(204)
		default:
			w.WriteHeader(404)
		}
	})
	c, who := newPlane(t, "atlassian", connect.Settings{"org_id": "org-1"}), somebody(t, ann)
	c.look(who)
	c.approve()
	r := c.erase(who)
	if asked != 1 || r.Parts[0].Effect != "expires" || r.Parts[0].Until.Format(time.DateOnly) != "2026-12-15" {
		t.Fatalf("%d %+v", asked, r.Parts)
	}
	if r = c.look(who); len(r.Parts) != 1 || r.Parts[0].Name != waiting || r.Parts[0].Effect != "expires" || len(c.p.Kept.Seen) != 0 {
		t.Fatalf("%+v", r.Parts)
	}
	if c.erase(who); asked != 1 {
		t.Fatal("asked again while it waits")
	}
	c.p.Now = c.p.Now.Add(16 * 24 * time.Hour)
	if r = c.look(who); r.Parts[0].Effect != "delete" {
		t.Fatalf("still there after the wait: %+v", r.Parts)
	}
	listed = false
	if r = c.look(who); r.Left != 0 {
		t.Fatalf("%+v", r)
	}
}

func TestAtlassianNeverSendsTheKeyElsewhere(t *testing.T) {
	vendor(t, &atlassianBase, func(w http.ResponseWriter, _ *http.Request) {
		apptest.JSON(w, apptest.M{"data": []any{}, "links": apptest.M{"next": "https://elsewhere.example/users?cursor=2"}})
	})
	c := newPlane(t, "atlassian", connect.Settings{"org_id": "org-1"})
	p := c.p
	s, err := open(context.Background(), &p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Look(context.Background(), somebody(t, ann)); err == nil || !strings.Contains(err.Error(), "another host") {
		t.Fatalf("%v", err)
	}
}
