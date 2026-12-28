// Package scan looks at a system from the computer of the person who asks, without an installation.
// It only reads, it sends nothing anywhere, and the report names tables, columns and counts, never
// values of rows. The person types the addresses, so the address check of the services is not used
// here: do not call this package from a service.
package scan

import (
	_ "embed"
	"fmt"
	"html/template"
	"io"
	"time"
)

// Levels of a finding.
const (
	Problem = "problem" // costs money or space, or can stop something
	Look    = "look"    // a person should look at it
	Fine    = "fine"
	Unknown = "not checked"
)

// Report is one page.
type Report struct {
	Title    string
	Of       string // what was looked at, without logins
	Taken    time.Time
	Facts    []Fact
	Findings []Finding
	Tables   []Table
	Limits   []string // what this scan does not say
}

type Fact struct{ Name, Value string }

type Finding struct {
	Level string
	What  string
	Why   string // why it matters
	Do    string // what to do
}

type Table struct {
	Title string
	Head  []string
	Rows  [][]string
}

func (r *Report) fact(name, format string, args ...any) {
	r.Facts = append(r.Facts, Fact{name, fmt.Sprintf(format, args...)})
}

func (r *Report) find(level, what, why, do string) {
	r.Findings = append(r.Findings, Finding{level, what, why, do})
}

// Problems counts the findings of the highest level.
func (r *Report) Problems() (n int) {
	for _, f := range r.Findings {
		if f.Level == Problem {
			n++
		}
	}
	return n
}

//go:embed report.html
var page string

var layout = template.Must(template.New("report").Funcs(template.FuncMap{
	"at": func(t time.Time) string { return t.UTC().Format("2 January 2006, 15:04 UTC") },
}).Parse(page))

// HTML writes the page. It loads nothing from anywhere and holds no script.
func (r *Report) HTML(w io.Writer) error { return layout.Execute(w, r) }

func size(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	v, names := float64(n)/unit, []string{"KB", "MB", "GB", "TB", "PB"}
	i := 0
	for v >= unit && i < len(names)-1 {
		v, i = v/unit, i+1
	}
	return fmt.Sprintf("%.1f %s", v, names[i])
}

func share(part, whole int64) string {
	if whole <= 0 {
		return "0%"
	}
	return fmt.Sprintf("%.0f%%", 100*float64(part)/float64(whole))
}

func some(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

func ago(d time.Duration) string {
	switch {
	case d < 2*time.Minute:
		return "a moment"
	case d < 2*time.Hour:
		return fmt.Sprintf("%.0f minutes", d.Minutes())
	case d < 48*time.Hour:
		return fmt.Sprintf("%.0f hours", d.Hours())
	}
	return fmt.Sprintf("%.0f days", d.Hours()/24)
}
