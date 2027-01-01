package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"testing"

	"agent-sandbox/internal/app"
	"agent-sandbox/internal/runtime"
)

type branchHTTPFS struct {
	mu       sync.Mutex
	branches []string
}

func (f *branchHTTPFS) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/workspaces/w1":
			_, _ = w.Write([]byte(`{"id":"w1","generation":1,"created_at":1}`))
		case "/v1/workspaces/w1/branches":
			f.mu.Lock()
			list := append([]string(nil), f.branches...)
			f.mu.Unlock()
			items := make([]map[string]string, 0, len(list))
			for _, name := range list {
				items = append(items, map[string]string{"name": name})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"branches": items})
		default:
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"error":"not found","code":"workspace_not_found"}`))
		}
	})
}

func newBranchHTTPTest(t *testing.T, fsURL, branchRoot string) *httptest.Server {
	t.Helper()
	mainRoot := t.TempDir()
	a, err := app.New(app.Options{
		DataDir:         t.TempDir(),
		Runtime:         runtime.NewLocalRuntime(),
		FSBaseURL:       fsURL,
		MountRoot:       mainRoot,
		BranchMountRoot: branchRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewHandler(a))
	t.Cleanup(func() {
		srv.Close()
		a.Close()
	})
	return srv
}

func postJSON(t *testing.T, srv *httptest.Server, route, body string) *http.Response {
	t.Helper()
	resp, err := http.Post(srv.URL+route, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestHTTPBranchPassthrough(t *testing.T) {
	fake := &branchHTTPFS{branches: []string{"main", "feature/login"}}
	fsSrv := httptest.NewServer(fake.handler())
	t.Cleanup(fsSrv.Close)
	branchRoot := t.TempDir()
	srv := newBranchHTTPTest(t, fsSrv.URL, branchRoot)
	if err := os.MkdirAll(path.Join(branchRoot, "w1", url.PathEscape("feature/login")), 0o755); err != nil {
		t.Fatal(err)
	}

	resp := postJSON(t, srv, "/computes", `{"workspace":"w1","spec":"cpu.small","branch":"feature/login"}`)
	body := decodeJSONBody(t, resp)
	if resp.StatusCode != 201 {
		t.Fatalf("status=%d body=%+v", resp.StatusCode, body)
	}
	compute, ok := body["compute"].(map[string]any)
	if !ok || compute["branch"] != "feature/login" {
		t.Fatalf("compute.branch missing or wrong: %+v", body)
	}
	computeID, _ := compute["id"].(string)

	want := path.Join(branchRoot, "w1", url.PathEscape("feature/login"))
	resp = postJSON(t, srv, "/computes/"+computeID+"/exec", `{"argv":["/bin/pwd"]}`)
	execBody := decodeJSONBody(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("exec status=%d body=%+v", resp.StatusCode, execBody)
	}
	if execBody["stdout"] != want+"\n" {
		t.Fatalf("exec cwd = %q, want %q body=%+v", execBody["stdout"], want, execBody)
	}

	resp = postJSON(t, srv, "/exec", `{"workspace":"w1","argv":["/bin/pwd"],"branch":"feature/login"}`)
	execBody = decodeJSONBody(t, resp)
	if resp.StatusCode != 200 || execBody["branch"] != "feature/login" || execBody["stdout"] != want+"\n" {
		t.Fatalf("POST /exec status=%d body=%+v", resp.StatusCode, execBody)
	}
}

func TestHTTPBranchNotConfiguredReturns400(t *testing.T) {
	fake := &branchHTTPFS{branches: []string{"main", "feature/login"}}
	fsSrv := httptest.NewServer(fake.handler())
	t.Cleanup(fsSrv.Close)
	srv := newBranchHTTPTest(t, fsSrv.URL, "")

	resp := postJSON(t, srv, "/computes", `{"workspace":"w1","spec":"cpu.small","branch":"feature/login"}`)
	body := decodeJSONBody(t, resp)
	if resp.StatusCode != 400 || body["code"] != "branch_mount_not_configured" {
		t.Fatalf("POST /computes status=%d body=%+v", resp.StatusCode, body)
	}

	resp = postJSON(t, srv, "/exec", `{"workspace":"w1","cmd":"pwd","branch":"feature/login"}`)
	body = decodeJSONBody(t, resp)
	if resp.StatusCode != 400 || body["code"] != "branch_mount_not_configured" {
		t.Fatalf("POST /exec status=%d body=%+v", resp.StatusCode, body)
	}
}

func TestHTTPBranchNotFoundReturns404(t *testing.T) {
	fake := &branchHTTPFS{branches: []string{"main"}}
	fsSrv := httptest.NewServer(fake.handler())
	t.Cleanup(fsSrv.Close)
	srv := newBranchHTTPTest(t, fsSrv.URL, t.TempDir())

	resp := postJSON(t, srv, "/computes", `{"workspace":"w1","spec":"cpu.small","branch":"feature/login"}`)
	body := decodeJSONBody(t, resp)
	if resp.StatusCode != 404 || body["code"] != "branch_not_found" {
		t.Fatalf("status=%d body=%+v", resp.StatusCode, body)
	}
}
