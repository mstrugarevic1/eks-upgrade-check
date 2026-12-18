package report

import (
	"html/template"
	"io"
	"time"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/engine"
)

var htmlTmpl = template.Must(template.New("report").Funcs(template.FuncMap{
	"date": func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") },
}).Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>eks-upgrade-check Report</title>
<style>
body { font-family: system-ui, sans-serif; margin: 2rem auto; max-width: 960px; color: #1f2328; padding: 0 1rem; }
h1 { font-size: 1.5rem; }
h2 { font-size: 1.2rem; margin-top: 2.5rem; border-bottom: 1px solid #d0d7de; padding-bottom: .3rem; }
table { border-collapse: collapse; width: 100%; margin: .5rem 0 1rem; }
th, td { text-align: left; padding: .35rem .6rem; border-bottom: 1px solid #eaeef2; vertical-align: top; }
.tag { font-weight: 600; font-size: .8rem; padding: .1rem .4rem; border-radius: 4px; }
.BLOCK, .ERROR { background: #ffebe9; color: #a40e26; }
.WARN, .HIGH { background: #fff8c5; color: #7d4e00; }
.MEDIUM { background: #ddf4ff; color: #0550ae; }
.LOW, .INFO, .SKIP { background: #f6f8fa; color: #57606a; }
.PASS { background: #dafbe1; color: #116329; }
.verdict { font-size: 1.1rem; font-weight: 700; }
.muted { color: #57606a; }
</style>
</head>
<body>
<h1>eks-upgrade-check — Upgrade Readiness Report</h1>
{{range .}}
<h2>{{.Context}}</h2>
<p class="muted">Cluster: {{.Cluster}}{{if .Provider}} ({{.Provider}}){{end}}
{{if .CurrentVersion}} · Current: {{.CurrentVersion}} → Target: {{.TargetVersion}}{{end}}
· Scanned: {{date .ScannedAt}}</p>
{{if .Error}}<p><span class="tag ERROR">ERROR</span> {{.Error}}</p>{{else}}
<p class="verdict">Score: {{.Score}}/100 — {{if .Ready}}<span class="tag PASS">READY</span>{{else}}<span class="tag BLOCK">NOT READY</span>{{end}}</p>
<table>
<tr><th>Status</th><th>Check</th><th>Findings</th><th>Note</th></tr>
{{range .Results}}<tr><td><span class="tag {{.Status}}">{{.Status}}</span></td><td>{{.Title}}</td><td>{{len .Findings}}</td><td class="muted">{{.Message}}</td></tr>
{{end}}</table>
{{range .Results}}{{if .Findings}}
<h3>{{.Title}} <span class="tag {{.Status}}">{{.Status}}</span></h3>
<table>
<tr><th>Severity</th><th>Resource</th><th>Message</th><th>Remediation</th></tr>
{{range .Findings}}<tr><td><span class="tag {{.Severity}}">{{.Severity}}</span></td><td>{{.Resource}}{{if .Namespace}}<br><span class="muted">ns: {{.Namespace}}</span>{{end}}</td><td>{{.Message}}</td><td>{{.Remediation}}</td></tr>
{{end}}</table>
{{end}}{{end}}{{end}}
{{end}}
</body>
</html>
`))

// HTML writes a standalone HTML report.
func HTML(w io.Writer, reports []*engine.Report) error {
	return htmlTmpl.Execute(w, reports)
}
