package controllers

import (
	"testing"

	"redock/docker-manager/stacks"
)

// Non-admins see which variables a service has, never their values.
func TestRedactSpecsForViewer(t *testing.T) {
	in := []stacks.ServiceSpec{{
		Name:    "mysql",
		Env:     map[string]string{"MYSQL_ROOT_PASSWORD": "s3cret"},
		Command: []string{"mysqld", "--password=s3cret"},
	}}
	out := redactSpecsForViewer(in)
	if out[0].Env["MYSQL_ROOT_PASSWORD"] != "***" || out[0].Command != nil {
		t.Fatalf("not redacted: %+v", out[0])
	}
	if in[0].Env["MYSQL_ROOT_PASSWORD"] != "s3cret" {
		t.Fatal("redaction changed the manager's own spec")
	}
}
