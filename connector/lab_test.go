package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
)

const labSlowFixture = "echo PRIVATE_MARKER\necho PRIVATE_MARKER >&2\nexec sleep 30\n"

// labFixture builds a runner around a local shell fixture. Its fields are
// test-only injection points that no MCP input can reach.
func labFixture(t *testing.T, body string, timeout time.Duration) *labRunner {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "fixture.sh")
	if err := os.WriteFile(script, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &labRunner{python: "/bin/sh", script: script, dir: filepath.Join(dir, "state"),
		uid: os.Geteuid(), timeout: timeout}
	t.Cleanup(func() {
		r.stop(r.status().ID)
		labSettle(r)
	})
	return r
}

func labSettle(r *labRunner) labStatus {
	deadline := time.Now().Add(10 * time.Second)
	for {
		s := r.status()
		if s.Stage != "running" || time.Now().After(deadline) {
			return s
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestLabControlAllowed(t *testing.T) {
	cfg := accessConfig{owner: "owner", additional: "second"}
	both := []string{readScope, controlScope}
	cases := []struct {
		name string
		cfg  accessConfig
		info *auth.TokenInfo
		want bool
	}{
		{"additional subject with both scopes", cfg, &auth.TokenInfo{UserID: "second", Scopes: both}, true},
		{"missing token", cfg, nil, false},
		{"owner with both scopes", cfg, &auth.TokenInfo{UserID: "owner", Scopes: both}, false},
		{"additional subject without control scope", cfg, &auth.TokenInfo{UserID: "second", Scopes: []string{readScope}}, false},
		{"additional subject without read scope", cfg, &auth.TokenInfo{UserID: "second", Scopes: []string{controlScope}}, false},
		{"no additional subject configured", accessConfig{owner: "owner"}, &auth.TokenInfo{Scopes: both}, false},
		{"additional subject equals owner", accessConfig{owner: "owner", additional: "owner"}, &auth.TokenInfo{UserID: "owner", Scopes: both}, false},
	}
	for _, tc := range cases {
		if got := tc.cfg.controlAllowed(tc.info); got != tc.want {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}

func TestLabEntrypointBlocked(t *testing.T) {
	cases := []struct {
		name, want string
		breakIt    func(r *labRunner) error
	}{
		{"missing", "entrypoint_missing", func(r *labRunner) error { return os.Remove(r.script) }},
		{"symlink", "entrypoint_not_regular", func(r *labRunner) error {
			target := r.script + ".real"
			if err := os.Rename(r.script, target); err != nil {
				return err
			}
			return os.Symlink(target, r.script)
		}},
		{"directory", "entrypoint_not_regular", func(r *labRunner) error {
			if err := os.Remove(r.script); err != nil {
				return err
			}
			return os.Mkdir(r.script, 0o700)
		}},
		{"group writable", "entrypoint_writable", func(r *labRunner) error { return os.Chmod(r.script, 0o620) }},
		{"other writable", "entrypoint_writable", func(r *labRunner) error { return os.Chmod(r.script, 0o602) }},
		{"wrong owner", "entrypoint_wrong_owner", func(r *labRunner) error {
			r.loaded = true
			r.state = labStatus{Stage: "idle"}
			r.uid++
			return nil
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "ran")
			r := labFixture(t, "echo ran > "+marker+"\n", time.Minute)
			if err := tc.breakIt(r); err != nil {
				t.Fatal(err)
			}
			if got := r.start(); got.Stage != "blocked" || got.Reason != tc.want || got.ID != "" {
				t.Fatalf("start: %+v", got)
			}
			if got := r.status(); got.Stage != "idle" {
				t.Fatalf("status after blocked start: %+v", got)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("fixture ran despite blocked entrypoint: %v", err)
			}
		})
	}
}

func TestLabOutcomesAndPrivateState(t *testing.T) {
	r := labFixture(t, "echo PRIVATE_MARKER\necho PRIVATE_MARKER >&2\n", time.Minute)
	started := r.start()
	if started.Stage != "running" || !labRunID.MatchString(started.ID) || started.StartedAt == "" {
		t.Fatalf("start: %+v", started)
	}
	done := labSettle(r)
	if done.Stage != "succeeded" || done.Reason != "" || done.ID != started.ID {
		t.Fatalf("settled: %+v", done)
	}
	returned, err := json.Marshal(done)
	if err != nil {
		t.Fatal(err)
	}
	persisted, err := os.ReadFile(filepath.Join(r.dir, labStateFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, data := range []string{string(returned), string(persisted)} {
		if strings.Contains(data, "PRIVATE_MARKER") || strings.Contains(data, "/") || strings.Contains(data, "pid") {
			t.Fatalf("unsafe lab state: %s", data)
		}
	}
	dirInfo, dirErr := os.Stat(r.dir)
	fileInfo, fileErr := os.Stat(filepath.Join(r.dir, labStateFile))
	if dirErr != nil || fileErr != nil || dirInfo.Mode().Perm() != 0o700 || fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("state directory or file is not private: %v %v", dirErr, fileErr)
	}
	failing := labFixture(t, "echo PRIVATE_MARKER >&2\nexit 3\n", time.Minute)
	failing.start()
	if got := labSettle(failing); got.Stage != "failed" || got.Reason != "nonzero_exit" {
		t.Fatalf("failing fixture: %+v", got)
	}
}

func TestLabSingleRunAndStop(t *testing.T) {
	r := labFixture(t, labSlowFixture, time.Minute)
	results := make(chan labStatus, 8)
	for range cap(results) {
		go func() { results <- r.start() }()
	}
	var first labStatus
	running := 0
	for range cap(results) {
		switch got := <-results; {
		case got.Stage == "running":
			first, running = got, running+1
		case got.Stage != "blocked" || got.Reason != "already_running":
			t.Errorf("concurrent start: %+v", got)
		}
	}
	if running != 1 {
		t.Fatalf("got %d running starts, want 1", running)
	}
	if got := r.stop("s0-0000000000000000"); got.Stage != "blocked" || got.Reason != "run_id_mismatch" {
		t.Fatalf("stop with wrong ID: %+v", got)
	}
	if got := r.status(); got.Stage != "running" || got.ID != first.ID {
		t.Fatalf("status while running: %+v", got)
	}
	if got := r.stop(first.ID); got.Stage != "stopping" || got.ID != first.ID {
		t.Fatalf("stop: %+v", got)
	}
	if got := labSettle(r); got.Stage != "stopped" || got.Reason != "stopped_by_request" || got.ID != first.ID {
		t.Fatalf("settled: %+v", got)
	}
	if got := r.stop(first.ID); got.Stage != "blocked" || got.Reason != "not_running" {
		t.Fatalf("stop after exit: %+v", got)
	}
}

func TestLabTimeout(t *testing.T) {
	r := labFixture(t, labSlowFixture, 200*time.Millisecond)
	started := r.start()
	if got := labSettle(r); got.Stage != "timed_out" || got.Reason != "timeout" || got.ID != started.ID {
		t.Fatalf("settled: %+v", got)
	}
}

func TestLabStaleRunFailsClosed(t *testing.T) {
	const id = "s0-0123456789abcdef"
	r := labFixture(t, labSlowFixture, time.Minute)
	stale := `{"run_id":"` + id + `","stage":"running","started_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z","pid":1}`
	if err := os.Mkdir(r.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.dir, labStateFile), []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := r.status(); got.Stage != "failed" || got.Reason != "interrupted_by_restart" || got.ID != id {
		t.Fatalf("status: %+v", got)
	}
	if got := r.start(); got.Stage != "blocked" || got.Reason != "state_requires_operator" {
		t.Fatalf("start after restart: %+v", got)
	}
	if got := r.stop(id); got.Stage != "blocked" || got.Reason != "not_running" {
		t.Fatalf("stop: %+v", got)
	}
	persisted, err := os.ReadFile(filepath.Join(r.dir, labStateFile))
	if err != nil || strings.Contains(string(persisted), "pid") || !strings.Contains(string(persisted), `"stage":"failed"`) {
		t.Fatalf("persisted: %v %s", err, persisted)
	}
}

func TestLabControlCatalog(t *testing.T) {
	const resource = "https://connector.example/mcp"
	const issuer = "https://identity.example"
	const sha = "cca346b3d110e29c477acac5e185799963bd8245"
	const id = "run-abcdefgh"
	const toolsList = `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`
	runs := t.TempDir()
	if err := os.Mkdir(filepath.Join(runs, id), 0o700); err != nil {
		t.Fatal(err)
	}
	state := `{"run_id":"` + id + `","base":"` + sha + `","head":"` + sha +
		`","stage":"changes_requested","updated_at":"2026-11-10T20:00:00+00:00","error":"PRIVATE_MARKER"}`
	if err := os.WriteFile(filepath.Join(runs, id, "state.json"), []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	tokens := map[string][2]string{
		"reader":        {"owner", readScope},
		"owner_control": {"owner", readScope + " " + controlScope},
		"second_read":   {"second", readScope},
		"control_only":  {"second", controlScope},
		"controller":    {"second", readScope + " " + controlScope},
	}
	idp := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		grant, ok := tokens[r.FormValue("token")]
		_ = json.NewEncoder(w).Encode(map[string]any{"active": ok, "iss": issuer, "sub": grant[0],
			"aud": []string{resource}, "scope": grant[1], "token_type": "Bearer",
			"exp": time.Now().Add(time.Minute).Unix()})
	}))
	defer idp.Close()
	lab := labFixture(t, labSlowFixture, time.Minute)
	h := connectorWithLab(runStore{runs}, accessConfig{resource, issuer, idp.URL, "connector", "test-secret", "owner", "second"},
		idp.Client(), lab)
	call := func(token, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18643/mcp", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		r.Header.Set("MCP-Protocol-Version", "2025-11-25")
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	tool := func(token, name, args string) *httptest.ResponseRecorder {
		return call(token, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`)
	}
	names := func(token string) []string {
		var catalog struct {
			Result struct {
				Tools []struct{ Name string } `json:"tools"`
			} `json:"result"`
		}
		w := call(token, toolsList)
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &catalog) != nil {
			t.Fatalf("%s tools/list: %d %s", token, w.Code, w.Body.String())
		}
		var out []string
		for _, item := range catalog.Result.Tools {
			out = append(out, item.Name)
		}
		slices.Sort(out)
		return out
	}
	controlCalls := [][2]string{{"start_lab_s0", `{}`}, {"get_lab_s0_status", `{}`},
		{"stop_lab_s0", `{"run_id":"s0-0000000000000000"}`}}
	for _, token := range []string{"reader", "owner_control", "second_read"} {
		if got := names(token); !slices.Equal(got, []string{"get_agent_run", "list_agent_runs"}) {
			t.Errorf("%s catalog: %v", token, got)
		}
		for _, request := range controlCalls {
			body := tool(token, request[0], request[1]).Body.String()
			if strings.Contains(body, `"structuredContent"`) || strings.Contains(body, `"stage"`) {
				t.Errorf("%s %s was not denied: %s", token, request[0], body)
			}
		}
	}
	if got := lab.status(); got.Stage != "idle" {
		t.Fatalf("read-only clients changed lab state: %+v", got)
	}
	if w := call("control_only", toolsList); w.Code != 403 {
		t.Fatalf("control scope without read scope: %d %s", w.Code, w.Body.String())
	}
	want := []string{"get_agent_run", "get_lab_s0_status", "list_agent_runs", "start_lab_s0", "stop_lab_s0"}
	if got := names("controller"); !slices.Equal(got, want) {
		t.Fatalf("control catalog: %v", got)
	}
	var listed struct {
		Result struct {
			Structured runList `json:"structuredContent"`
		} `json:"result"`
	}
	w := tool("controller", "list_agent_runs", `{"limit":1}`)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &listed) != nil || strings.Contains(w.Body.String(), "PRIVATE_MARKER") ||
		len(listed.Result.Structured.Runs) != 1 || listed.Result.Structured.Runs[0].ID != id {
		t.Fatalf("list_agent_runs: %d %s", w.Code, w.Body.String())
	}
	if w = tool("controller", "get_agent_run", `{"run_id":"../secret"}`); !strings.Contains(w.Body.String(), `"isError":true`) {
		t.Fatalf("get_agent_run: %d %s", w.Code, w.Body.String())
	}
	status := func(name, args string) labStatus {
		var out struct {
			Result struct {
				Structured labStatus `json:"structuredContent"`
			} `json:"result"`
		}
		w := tool("controller", name, args)
		body := w.Body.String()
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil || strings.Contains(body, "PRIVATE_MARKER") ||
			strings.Contains(body, lab.script) || strings.Contains(body, lab.dir) {
			t.Fatalf("%s: %d %s", name, w.Code, body)
		}
		return out.Result.Structured
	}
	w = tool("controller", "start_lab_s0", `{"command":"wrong"}`)
	if !strings.Contains(w.Body.String(), `"isError":true`) && !strings.Contains(w.Body.String(), `"error":`) {
		t.Fatalf("unknown input was not rejected: %s", w.Body.String())
	}
	if got := lab.status(); got.Stage != "idle" {
		t.Fatalf("unknown input started a job: %+v", got)
	}
	started := status("start_lab_s0", `{}`)
	if started.Stage != "running" || !labRunID.MatchString(started.ID) {
		t.Fatalf("start_lab_s0: %+v", started)
	}
	if got := status("start_lab_s0", `{}`); got.Stage != "blocked" || got.Reason != "already_running" {
		t.Fatalf("second start_lab_s0: %+v", got)
	}
	if got := status("get_lab_s0_status", `{}`); got.Stage != "running" || got.ID != started.ID {
		t.Fatalf("get_lab_s0_status: %+v", got)
	}
	if got := status("stop_lab_s0", `{"run_id":"`+started.ID+`"}`); got.Stage != "stopping" {
		t.Fatalf("stop_lab_s0: %+v", got)
	}
	if got := labSettle(lab); got.Stage != "stopped" || got.ID != started.ID {
		t.Fatalf("settled: %+v", got)
	}
	if got := status("get_lab_s0_status", `{}`); got.Stage != "stopped" || got.Reason != "stopped_by_request" {
		t.Fatalf("final get_lab_s0_status: %+v", got)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, metadataPath, nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), readScope) || !strings.Contains(w.Body.String(), controlScope) {
		t.Fatalf("discovery: %d %s", w.Code, w.Body.String())
	}
}

func TestLabSymlinkedParentBlocked(t *testing.T) {
	r := labFixture(t, "exit 0\n", time.Minute)
	link := filepath.Join(t.TempDir(), "linked")
	if err := os.Symlink(filepath.Dir(r.script), link); err != nil {
		t.Fatal(err)
	}
	r.script = filepath.Join(link, filepath.Base(r.script))
	if got := r.start(); got.Stage != "blocked" || got.Reason != "entrypoint_path_untrusted" {
		t.Fatalf("start: %+v", got)
	}
}

func TestLabUntrustedStateBlocksStart(t *testing.T) {
	for _, kind := range []string{"symlink", "oversized"} {
		t.Run(kind, func(t *testing.T) {
			r := labFixture(t, "exit 0\n", time.Minute)
			if err := os.Mkdir(r.dir, 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(r.dir, labStateFile)
			if kind == "symlink" {
				if err := os.Symlink(r.script, path); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(path, []byte(strings.Repeat("x", 16385)), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := r.start(); got.Stage != "blocked" || got.Reason != "state_requires_operator" {
				t.Fatalf("start: %+v", got)
			}
		})
	}
}

func TestLabStateWrongOwnerBlocksStart(t *testing.T) {
	r := labFixture(t, "exit 0\n", time.Minute)
	r.uid++
	if got := r.start(); got.Stage != "blocked" || got.Reason != "state_requires_operator" {
		t.Fatalf("start: %+v", got)
	}
	if got := r.status(); got.Reason != "state_invalid" {
		t.Fatalf("status: %+v", got)
	}
}
