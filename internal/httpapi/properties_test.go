package httpapi

import (
	"bytes"
	"encoding/json"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"agent-sandbox/internal/app"
	"agent-sandbox/internal/proptest"
)

func newTestHandler(t *testing.T) (*app.App, http.Handler) {
	t.Helper()
	a, err := app.New(app.Options{
		DataDir:     t.TempDir(),
		RuntimeName: "local",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	return a, NewHandler(a)
}

type pauseResumeCase struct {
	id     string
	action string
}

func TestPropertyPauseResumeActionMapping(t *testing.T) {
	_, handler := newTestHandler(t)
	srv := httptest.NewServer(handler)
	defer srv.Close()
	client := srv.Client()
	proptest.Check(t, "pause-resume", 80, func(r *rand.Rand) pauseResumeCase {
		id := strings.Repeat("x", 1+r.Intn(8))
		action := "pause"
		if r.Intn(2) == 0 {
			action = "resume"
		}
		return pauseResumeCase{id: id, action: action}
	}, func(in pauseResumeCase) error {
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/computes/"+in.id+"/"+in.action, bytes.NewReader(nil))
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusNotImplemented {
			return proptest.Errorf("status=%d body=%s", resp.StatusCode, body)
		}
		var out struct {
			Error string `json:"error"`
			Code  string `json:"code"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			return proptest.Errorf("bad json %q: %v", body, err)
		}
		if out.Code != "not_implemented" {
			return proptest.Errorf("code=%q want not_implemented", out.Code)
		}
		if !strings.Contains(out.Error, "'"+in.action+"'") {
			return proptest.Errorf("error %q does not name action %q", out.Error, in.action)
		}
		return nil
	})
}

func TestPropertyWorkspaceFileAPIRoundTrip(t *testing.T) {
	_, handler := newTestHandler(t)
	srv := httptest.NewServer(handler)
	defer srv.Close()
	client := srv.Client()
	if resp, err := client.Post(srv.URL+"/workspaces", "application/json", strings.NewReader(`{"id":"w"}`)); err != nil || resp.StatusCode != 201 {
		t.Fatalf("create workspace: resp=%v err=%v", resp, err)
	}
	type fileCase struct {
		path string
		data []byte
	}
	proptest.Check(t, "workspace-http-roundtrip", 80, func(r *rand.Rand) fileCase {
		dirs := []string{"a", "b", "c", "dir"}
		files := []string{"f.txt", "x", "notes.json"}
		parts := make([]string, 0, 4)
		for i := 0; i < r.Intn(3); i++ {
			parts = append(parts, dirs[r.Intn(len(dirs))])
		}
		parts = append(parts, files[r.Intn(len(files))])
		data := make([]byte, r.Intn(256))
		r.Read(data)
		return fileCase{path: strings.Join(parts, "/"), data: data}
	}, func(in fileCase) error {
		req, err := http.NewRequest(http.MethodPut, srv.URL+"/workspaces/w/files?path="+in.path, bytes.NewReader(in.data))
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			return proptest.Errorf("PUT %q status=%d body=%s", in.path, resp.StatusCode, body)
		}
		resp, err = client.Get(srv.URL + "/workspaces/w/files?path=" + in.path)
		if err != nil {
			return err
		}
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			return proptest.Errorf("GET %q status=%d", in.path, resp.StatusCode)
		}
		if !bytes.Equal(got, in.data) {
			return proptest.Errorf("roundtrip mismatch len got=%d want=%d", len(got), len(in.data))
		}
		return nil
	})
}
