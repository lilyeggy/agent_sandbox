package fsclient_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"agent-sandbox/internal/fsclient"
)

func TestClientListBranchesMetadataOnly(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		if r.URL.Path != "/v1/workspaces/w1/branches" {
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"error":"workspace not found","code":"workspace_not_found"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"branches":[{"name":"main"},{"name":"feature/login"}]}`))
	}))
	defer srv.Close()

	c := fsclient.New(srv.URL)
	branches, err := c.ListBranches(context.Background(), "w1")
	if err != nil {
		t.Fatal(err)
	}
	if len(branches) != 2 || branches[0].Name != "main" || branches[1].Name != "feature/login" {
		t.Fatalf("branches = %+v", branches)
	}
	if len(paths) != 1 || paths[0] != "GET /v1/workspaces/w1/branches" {
		t.Fatalf("unexpected requests: %v", paths)
	}

	_, err = c.ListBranches(context.Background(), "missing")
	if ae := asAPIErr(t, err); ae.Status != 404 || ae.Code != "workspace_not_found" {
		t.Fatalf("missing workspace err = %+v", ae)
	}
}
