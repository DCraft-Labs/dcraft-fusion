package servicenow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/doctext"
)

var (
	// What the rights of an article depend on. A column that is missing hides the article.
	neededOfArticle = []string{"sys_updated_on", "sys_class_name", "workflow_state", "valid_to", "kb_knowledge_base",
		"can_read_user_criteria", "cannot_read_user_criteria", "roles"}
	rightsOfArticle = append(slices.Clone(neededOfArticle), "sys_mod_count", "sys_domain", "active", "display_attachments")
	partsOfArticle  = []string{"number", "short_description", "kb_category", "language", "version", "author", "published", "sys_created_on",
		"article_type", "text", "wiki"}
	attachments = ask{table: attached, fields: []string{"table_sys_id", "table_name", "file_name", "content_type", "size_bytes", "sys_created_on", "sys_updated_on"},
		need: []string{"table_sys_id", "file_name", "content_type", "sys_updated_on"}}
)

func fileLayout() connect.Table {
	return connect.Table{Schema: schema, Name: filesTable, Keys: []string{"sys_id"}, Columns: []connect.Column{{Name: "sys_id", Type: connect.String},
		col("article_id", connect.String), col("name", connect.String), col("mime_type", connect.String), col("size_bytes", connect.Long),
		col("created_at", connect.Timestamptz), col("changed_at", connect.Timestamptz), col("text", connect.String),
		{Name: "text_state", Type: connect.String}, col("text_note", connect.String)}}
}

// articleAccess is who may read an article: people who may read its knowledge base and who meet
// the conditions of the article itself.
// https://www.servicenow.com/docs/r/servicenow-platform/knowledge-management/user-access-knowledge.html
func (r *reader) articleAccess(a record) appkit.Access {
	for _, name := range neededOfArticle {
		if _, ok := a[name]; !ok {
			return appkit.Hidden("a column that says who may read this article could not be read")
		}
	}
	nobody := func(note string) appkit.Access { return appkit.Access{State: appkit.Known, Note: note} }
	switch {
	case foreign(a):
		return appkit.Hidden(otherDomain)
	case a.get("workflow_state") != "published":
		return nobody("only published articles are shown")
	case a.get("active") == "false":
		return nobody("the article is switched off")
	case a.get("valid_to") < r.g.c.Time().UTC().Add(14*time.Hour).Format(time.DateOnly):
		// "Articles stop appearing in search results after that date, or if the field is blank." The
		// day ends first where it is 14 hours ahead.
		return nobody("the article is no longer valid")
	case a.get("kb_knowledge_base") == "":
		return appkit.Hidden("the knowledge base of this article is not known")
	}
	out := appkit.Access{State: appkit.Known, Readers: []string{r.g.name("kb", a.get("kb_knowledge_base")+"/read")}}
	l := limit{Can: a.list("can_read_user_criteria"), Cannot: a.list("cannot_read_user_criteria"), Roles: a.list("roles")}
	if len(l.Can)+len(l.Cannot)+len(l.Roles) == 0 {
		return out
	}
	for _, list := range [][]string{l.Can, l.Cannot, l.Roles} {
		slices.Sort(list)
	}
	raw, _ := json.Marshal(l)
	h := fnv.New128a()
	_, _ = h.Write(raw)
	id := fmt.Sprintf("%x", h.Sum(nil))
	if _, ok := r.st.Limits[id]; !ok {
		r.st.Limits[id], r.stale = l, true
		r.world.want(l.Roles)
	}
	r.used[id] = true
	out.LimitedTo = []string{r.g.name("limit", id)}
	return out
}

// fileAccess is the same as for the article.
func fileAccess(a record, of appkit.Access) appkit.Access {
	if a.get("display_attachments") != "true" && of.State != appkit.Unknown {
		return appkit.Access{State: appkit.Known, Note: "the article does not show its attachments"}
	}
	return of
}

// articles sends articles and their attachments, rights first.
func (r *reader) articles(ctx context.Context, t *table, list []record, content bool) error {
	files := map[string][]record{}
	if r.out.Copied(filesTable) {
		ids := make([]string, len(list))
		for i, a := range list {
			ids[i] = a.id()
		}
		a := attachments
		a.query = in("table_sys_id", ids)
		if err := r.g.rows(ctx, a, "", func(page []record) error {
			for _, f := range page {
				if slices.Contains(t.family, f.get("table_name")) { // pictures of the form are kept under other names
					files[f.get("table_sys_id")] = append(files[f.get("table_sys_id")], f)
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if err := r.expect(ctx, t, list, files, content); err != nil {
		return err
	}
	var fresh []record
	for _, a := range list {
		may := r.articleAccess(a)
		if err := r.grant(ctx, articlesTable, a.id(), may); err != nil {
			return err
		}
		here := map[string]bool{}
		for _, f := range files[a.id()] {
			here[f.id()] = true
			if err := r.grant(ctx, filesTable, f.id(), fileAccess(a, may)); err != nil {
				return err
			}
			if r.out.Wants(filesTable) && (r.loading() || r.known(filesTable).Get(f.id()) != fileNote(f)) {
				fresh = append(fresh, f)
				if err := r.attach(f); err != nil {
					return err
				}
			}
		}
		for id := range r.under(a.id()) {
			if !here[id] && r.out.Copied(filesTable) {
				if err := r.drop(ctx, filesTable, id); err != nil {
					return err
				}
			}
		}
	}
	if err := r.out.Flush(ctx); err != nil { // reading files takes long, and rights must not wait for it
		return err
	}
	if content && r.out.Wants(articlesTable) {
		bodies, err := r.bodies(ctx, t, list)
		if err != nil {
			return err
		}
		for _, a := range list {
			if err := r.out.Put(ctx, articlesTable, r.articleRow(ctx, t, a, bodies[a.id()])); err != nil {
				return err
			}
			if err := r.note(t, a.id(), sent); err != nil {
				return err
			}
		}
	}
	if !r.loading() { // rights of other articles must not wait for downloads
		r.due = append(r.due, fresh...)
		return nil
	}
	return r.texts(ctx, fresh)
}

// expect stores which articles and attachments will be sent, see announce.
func (r *reader) expect(ctx context.Context, t *table, list []record, files map[string][]record, content bool) error {
	later := r.busy() && !r.loading()
	for _, a := range list {
		if content && !r.known(t.name).Has(a.id()) {
			if err := r.note(t, a.id(), coming); err != nil {
				return err
			}
		}
		var now []record
		for _, f := range files[a.id()] {
			if !r.known(filesTable).Has(f.id()) {
				if later { // it is found again as a change of its own
					continue
				}
				if err := r.attach(f); err != nil {
					return err
				}
			}
			now = append(now, f)
		}
		files[a.id()] = now
	}
	return r.store(ctx)
}

// downloads reads the attachments that are due. Changes and rights are looked at in between, which
// can make more of them due.
func (r *reader) downloads(ctx context.Context) error {
	for len(r.due) > 0 {
		part := r.due[:min(atOnce, len(r.due))]
		r.due = r.due[len(part):]
		part = slices.DeleteFunc(slices.Clone(part), func(f record) bool { // deleted or read meanwhile
			k := r.known(filesTable)
			return !k.Has(f.id()) || k.Get(f.id()) == fileNote(f)
		})
		if err := r.texts(ctx, part); err != nil {
			return err
		}
	}
	return nil
}

// fileNote is what is remembered about an attachment whose text was sent.
func fileNote(f record) string { return f.get("table_sys_id") + " " + f.get("sys_updated_on") }

// services notices that a person named a service, or another one, for pictures and recordings. Then
// every attachment is read once more. Without a service everything stays as it is.
func (r *reader) services(ctx context.Context) error {
	mark := doctext.MarkOf(ctx)
	if mark == "" || mark == r.st.Services {
		return nil
	}
	r.st.Services = mark
	k := r.known(filesTable)
	for _, id := range k.All() {
		of, _, _ := strings.Cut(k.Get(id), " ")
		if err := k.Set(id, of+" "); err != nil {
			return err
		}
	}
	return nil
}

// under lists the attachments of an article that were sent.
func (r *reader) under(article string) map[string]bool {
	if r.files == nil {
		r.files = map[string]map[string]bool{}
		k := r.known(filesTable)
		for _, id := range k.All() {
			of, _, _ := strings.Cut(k.Get(id), " ")
			if r.files[of] == nil {
				r.files[of] = map[string]bool{}
			}
			r.files[of][id] = true
		}
	}
	if r.files[article] == nil {
		r.files[article] = map[string]bool{}
	}
	return r.files[article]
}

// bodies reads the text of articles that were made from a template: it is in columns of their own.
func (r *reader) bodies(ctx context.Context, t *table, list []record) (map[string]record, error) {
	byKind, out := map[string][]string{}, map[string]record{}
	for _, a := range list {
		if kind := a.get("sys_class_name"); len(t.bodies[kind]) > 0 {
			byKind[kind] = append(byKind[kind], a.id())
		}
	}
	for kind, ids := range byKind {
		a := ask{table: kind}
		for _, c := range t.bodies[kind] {
			a.fields = append(a.fields, c.name)
		}
		if err := r.g.byID(ctx, a, ids, func(page []record) error {
			for _, one := range page {
				out[one.id()] = one
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (r *reader) articleRow(ctx context.Context, t *table, a, body record) map[string]any {
	html := a["text"].Value
	if a.get("article_type") == "wiki" {
		html = ""
	}
	for _, c := range t.bodies[a.get("sys_class_name")] {
		if v := body[c.name].Value; strings.TrimSpace(v) != "" {
			html += "<p>" + c.label + "</p>\n<div>" + v + "</div>\n"
		}
	}
	text := doctext.Extract(ctx, "html", []byte(html), r.g.maxText)
	if wiki := a["wiki"].Value; html == "" && wiki != "" {
		text = doctext.Extract(ctx, "text", []byte(wiki), r.g.maxText)
	}
	value := func(name string) any { return appkit.Text(a.get(name)) }
	shown := func(name string) any { return appkit.Text(a[name].Display) }
	return map[string]any{"sys_id": a.id(), "number": value("number"), "title": value("short_description"),
		"url": r.g.base + "/kb_view.do?sys_kb_id=" + url.QueryEscape(a.id()), "knowledge_base_id": value("kb_knowledge_base"),
		"knowledge_base": shown("kb_knowledge_base"), "category": shown("kb_category"), "state": value("workflow_state"), "language": value("language"),
		"version": shown("version"), "kind": value("sys_class_name"), "author_id": value("author"), "author": shown("author"),
		"published": value("published"), "valid_to": value("valid_to"), "created_at": value("sys_created_on"), "changed_at": value("sys_updated_on"),
		"text": appkit.Text(text.Text), "text_state": text.State, "text_note": appkit.Text(text.Note)}
}

const atOnce = 4 // files that are read at the same time

// texts reads and sends attachments.
func (r *reader) texts(ctx context.Context, files []record) error {
	for part := range slices.Chunk(files, atOnce) {
		found := make([]doctext.Result, len(part))
		again := make([]bool, len(part))
		g, inner := errgroup.WithContext(ctx)
		for i, f := range part {
			g.Go(appkit.Calm(func() (err error) {
				found[i], again[i], err = r.text(inner, f)
				return err
			}))
		}
		if err := g.Wait(); err != nil {
			return err
		}
		for i, f := range part {
			if found[i].Again {
				if err := r.st.Waits.Add(f.id()); err != nil {
					return err
				}
			} else {
				r.st.Waits.Remove(f.id())
			}
			r.st.Texts = map[string]int{doctext.ServiceFailed: r.st.Waits.Len()}
			if r.faults++; found[i].Again { // no fault of ServiceNow
				r.faults = 0
			} else if !again[i] {
				r.faults = 0
				if err := r.known(filesTable).Set(f.id(), fileNote(f)); err != nil {
					return err
				}
			} else if r.faults > 20 { // not one odd file
				return errors.New("ServiceNow fails for every attachment. They are read again later")
			}
			size, _ := strconv.ParseInt(f.get("size_bytes"), 10, 64)
			if err := r.out.Put(ctx, filesTable, map[string]any{"sys_id": f.id(), "article_id": f.get("table_sys_id"), "name": appkit.Text(f.get("file_name")),
				"mime_type": appkit.Text(f.get("content_type")), "size_bytes": size, "created_at": appkit.Text(f.get("sys_created_on")),
				"changed_at": appkit.Text(f.get("sys_updated_on")), "text": appkit.Text(found[i].Text), "text_state": found[i].State,
				"text_note": appkit.Text(found[i].Note)}); err != nil {
				return err
			}
		}
		if err := r.between(ctx); err != nil {
			return err
		}
	}
	return nil
}

// text downloads one attachment. again means that ServiceNow failed and the file is due once more.
// https://www.servicenow.com/docs/r/api-reference/rest-apis/c_AttachmentAPI.html
func (r *reader) text(ctx context.Context, f record) (out doctext.Result, again bool, err error) {
	kind := doctext.KindFor(ctx, f.get("file_name"), f.get("content_type"))
	if kind == "" {
		return doctext.Unread(f.get("file_name"), f.get("content_type")), false, nil
	}
	tooLarge := doctext.Result{State: doctext.TooLarge, Note: "the file is larger than the limit of this source"}
	if size, err := strconv.ParseInt(f.get("size_bytes"), 10, 64); err == nil && size > r.g.maxFile {
		return tooLarge, false, nil
	}
	_, body, err := r.g.c.Do(ctx, appkit.Req{Method: http.MethodGet, URL: r.g.base + "/api/now/attachment/" + url.PathEscape(f.id()) + "/file",
		Header: http.Header{"Accept": {"*/*"}}, Limit: r.g.maxFile, Tries: 3})
	switch {
	case err == nil:
		return doctext.Extract(ctx, kind, body, r.g.maxText), false, nil
	case errors.Is(err, appkit.ErrTooLarge):
		return tooLarge, false, nil
	case appkit.Status(err) == http.StatusUnauthorized:
		return out, false, err
	case appkit.Lasting(err):
		return doctext.Result{State: doctext.Failed, Note: "ServiceNow did not let us download this file"}, false, nil
	case appkit.Status(err) >= 500:
		return doctext.Result{State: doctext.Failed, Note: "ServiceNow failed to give the content. It is tried again"}, true, nil
	}
	return out, false, err
}
