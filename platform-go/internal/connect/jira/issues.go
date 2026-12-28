package jira

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"

	"dcraft/platform/internal/connect/appkit"
)

type named struct{ ID, Name string }

type issue struct {
	ID, Key string
	Fields  map[string]json.RawMessage
}

type comment struct {
	ID               string
	Author           user
	Body             json.RawMessage
	JSDPublic        *bool
	Created, Updated string
	Visibility       *struct{ Type, Identifier, Value string }
}

// into decodes one field. A field that is missing or has another form gives the zero value.
func into[T any](i issue, name string) (out T) {
	if json.Unmarshal(i.Fields[name], &out) != nil {
		var none T
		return none
	}
	return out
}

func when(text string) any {
	for _, form := range []string{"2006-01-02T15:04:05.999-0700", time.RFC3339Nano} {
		if t, err := time.Parse(form, text); err == nil {
			return appkit.Stamp(t)
		}
	}
	return nil
}

// Fields that have a column, or that say nothing about the work.
var placed = map[string]bool{"project": true, "issuetype": true, "status": true, "priority": true, "resolution": true, "summary": true,
	"description": true, "labels": true, "parent": true, "reporter": true, "assignee": true, "created": true, "updated": true,
	"resolutiondate": true, "duedate": true, "security": true, "comment": true, "worklog": true, "votes": true, "watches": true,
	"issuerestriction": true, "lastViewed": true, "statuscategorychangedate": true, "thumbnail": true, "statusCategory": true}

func (g *source) row(i issue) map[string]any {
	project := into[struct{ ID, Key string }](i, "project")
	status := into[struct {
		Name           string
		StatusCategory struct{ Key string }
	}](i, "status")
	reporter, assignee := into[user](i, "reporter"), into[user](i, "assignee")
	other := map[string]json.RawMessage{}
	for k, v := range i.Fields {
		if s := string(v); !placed[k] && s != "null" && s != "[]" && s != "{}" && s != `""` {
			other[k] = v
		}
	}
	labels := into[[]string](i, "labels")
	if labels == nil {
		labels = []string{}
	}
	text := func(name string) any { return appkit.Text(into[string](i, name)) }
	name := func(field string) any { return appkit.Text(into[named](i, field).Name) }
	out := map[string]any{"id": i.ID, "key": i.Key, "project_id": appkit.Text(project.ID), "project_key": appkit.Text(project.Key),
		"url": "https://" + g.site + "/browse/" + i.Key, "type": name("issuetype"), "status": appkit.Text(status.Name),
		"status_category": appkit.Text(status.StatusCategory.Key), "priority": name("priority"), "resolution": name("resolution"),
		"summary": text("summary"), "description": appkit.Text(plainText(i.Fields["description"])), "labels": labels,
		"parent_id": appkit.Text(into[named](i, "parent").ID), "reporter_id": appkit.Text(reporter.AccountID), "reporter": appkit.Text(reporter.DisplayName),
		"assignee_id": appkit.Text(assignee.AccountID), "assignee": appkit.Text(assignee.DisplayName), "created": when(into[string](i, "created")),
		"updated": when(into[string](i, "updated")), "resolved": when(into[string](i, "resolutiondate")), "due": text("duedate"),
		"security_level": name("security"), "other_fields": nil}
	if len(other) > 0 {
		out["other_fields"] = appkit.JSONText(other)
	}
	return out
}

func (c comment) row(i issue) map[string]any {
	return map[string]any{"id": c.ID, "issue_id": i.ID, "issue_key": i.Key, "project_id": appkit.Text(into[named](i, "project").ID),
		"author_id": appkit.Text(c.Author.AccountID), "author": appkit.Text(c.Author.DisplayName), "body": appkit.Text(plainText(c.Body)),
		"internal": c.JSDPublic != nil && !*c.JSDPublic, "created": when(c.Created), "updated": when(c.Updated)}
}

// plainText takes the text out of the Atlassian Document Format.
func plainText(raw json.RawMessage) string {
	var node adf
	if json.Unmarshal(raw, &node) != nil {
		return ""
	}
	var b strings.Builder
	node.write(&b, 0)
	return strings.TrimSpace(b.String())
}

type adf struct {
	Type, Text string
	Attrs      map[string]any
	Content    []adf
}

func (n adf) write(b *strings.Builder, depth int) {
	if depth > 200 {
		return
	}
	attr := func(names ...string) {
		for _, name := range names {
			if s, ok := n.Attrs[name].(string); ok && s != "" {
				b.WriteString(s)
				return
			}
		}
	}
	switch n.Type {
	case "text":
		b.WriteString(n.Text)
	case "hardBreak":
		b.WriteByte('\n')
	case "mention", "status":
		attr("text")
	case "emoji":
		attr("text", "shortName")
	case "inlineCard", "blockCard", "embedCard":
		attr("url")
	case "expand", "nestedExpand":
		attr("title")
		b.WriteByte('\n')
	case "date":
		if s, ok := n.Attrs["timestamp"].(string); ok {
			if ms, err := strconv.ParseInt(s, 10, 64); err == nil {
				b.WriteString(time.UnixMilli(ms).UTC().Format(time.DateOnly))
			}
		}
	}
	for _, c := range n.Content {
		c.write(b, depth+1)
	}
	switch n.Type {
	case "paragraph", "heading", "codeBlock", "tableRow", "rule":
		b.WriteByte('\n')
	case "tableCell", "tableHeader":
		b.WriteByte('\t')
	}
}

// find returns one page of a JQL query and where the next one begins, "" after the last.
func (g *source) find(ctx context.Context, jql string, fields []string, size int, token string) ([]issue, string, error) {
	in := map[string]any{"jql": jql, "fields": fields, "maxResults": size, "includeArchivedProjects": true}
	if token != "" {
		in["nextPageToken"] = token
	}
	var out struct {
		Issues        []issue
		NextPageToken string
		IsLast        *bool
	}
	if err := g.post(ctx, "search/jql", in, &out); err != nil {
		return nil, "", err
	}
	if out.NextPageToken == "" && out.IsLast != nil && !*out.IsLast || out.NextPageToken != "" && out.NextPageToken == token {
		return nil, "", errors.New("Jira did not say where its answer goes on")
	}
	cost(ctx, len(out.Issues))
	return out.Issues, out.NextPageToken, nil
}

// search hands over all pages of a JQL query.
func (g *source) search(ctx context.Context, jql string, fields []string, size int, take func([]issue) error) error {
	for token := ""; ; {
		page, next, err := g.find(ctx, jql, fields, size, token)
		if err != nil {
			return err
		}
		if err := take(page); err != nil {
			return err
		}
		if token = next; token == "" {
			return nil
		}
	}
}

// comments returns all comments of an issue. The issue itself brings only some of them.
func (g *source) comments(ctx context.Context, i issue) ([]comment, error) {
	in := into[struct {
		Comments []comment
		Total    int
	}](i, "comment")
	if i.Fields["comment"] != nil && len(in.Comments) >= in.Total {
		return in.Comments, nil
	}
	var out []comment
	for {
		var page struct {
			Comments []comment
			Total    int
		}
		err := g.get(ctx, "issue/"+url.PathEscape(i.ID)+"/comment?maxResults=100&startAt="+strconv.Itoa(len(out)), &page)
		if err != nil {
			return nil, err
		}
		out = append(out, page.Comments...)
		if len(page.Comments) == 0 || len(out) >= page.Total {
			return out, nil
		}
	}
}
