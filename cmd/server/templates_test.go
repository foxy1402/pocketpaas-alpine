package main

import (
	"html/template"
	"testing"
)

// TestTemplatesParse exercises the same ParseFS pairs NewServer uses, so a
// template syntax error fails `go test` instead of crashing at startup.
func TestTemplatesParse(t *testing.T) {
	funcs := template.FuncMap{
		"statusClass": func(s string) string { return "" },
		"maskValue":   func(s string) string { return "" },
		"formatTime":  func(t any) string { return "" },
	}
	pages := []string{"apps.html", "app_detail.html", "app_form.html", "portability.html", "deploy_progress.html"}
	for _, p := range pages {
		if _, err := template.New(p).Funcs(funcs).ParseFS(webFS, "web/templates/layout.html", "web/templates/"+p); err != nil {
			t.Errorf("parse %s: %v", p, err)
		}
	}
	if _, err := template.New("login.html").Funcs(funcs).ParseFS(webFS, "web/templates/login.html"); err != nil {
		t.Errorf("parse login.html: %v", err)
	}
}
