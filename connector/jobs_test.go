package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func jobsFixture(t *testing.T) (*registeredJobs, *labRunner) {
	t.Helper()
	legacy := labFixture(t, labSlowFixture, time.Minute)
	reg := t.TempDir()
	if err := os.Chmod(reg, 0o700); err != nil {
		t.Fatal(err)
	}
	j := &registeredJobs{legacy: legacy, registry: reg}
	t.Cleanup(func() {
		if j.current != nil {
			j.current.stop(j.current.registeredID)
			labSettle(j.current)
		}
	})
	return j, legacy
}
func registerFixture(t *testing.T, j *registeredJobs, id, body string, seconds int) jobDefinition {
	t.Helper()
	script := filepath.Join(j.registry, id+".py")
	if err := os.WriteFile(script, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256([]byte(body))
	d := jobDefinition{id, script, hex.EncodeToString(h[:]), seconds, []string{"items", "errors"}}
	content, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(j.registry, id+".json"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	return d
}
func waitJob(t *testing.T, j *registeredJobs, in jobRunInput) jobStatus {
	t.Helper()
	end := time.Now().Add(5 * time.Second)
	for {
		s := j.status(in)
		if s.Stage != "running" {
			return s
		}
		if time.Now().After(end) {
			t.Fatalf("job still running: %+v", s)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRegisteredJobCatalogLifecycle(t *testing.T) {
	j, legacy := jobsFixture(t)
	const resource = "https://connector.example/mcp"
	const issuer = "https://identity.example"
	tokenScopes := map[string][2]string{
		"controller": {"second", readScope + " " + jobsControlScope},
		"legacy":     {"second", readScope + " " + controlScope},
		"owner":      {"owner", readScope + " " + jobsControlScope},
		"reader":     {"second", readScope},
	}
	idp := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g, ok := tokenScopes[r.FormValue("token")]
		_ = json.NewEncoder(w).Encode(map[string]any{"active": ok, "iss": issuer, "sub": g[0], "aud": []string{resource}, "scope": g[1], "token_type": "Bearer", "exp": time.Now().Add(time.Minute).Unix()})
	}))
	defer idp.Close()
	h := connectorWithJobs(runStore{t.TempDir()}, accessConfig{resource, issuer, idp.URL, "connector", "secret", "owner", "second"}, idp.Client(), legacy, j)
	call := func(token, body string) string {
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18643/mcp", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		r.Header.Set("MCP-Protocol-Version", "2025-11-25")
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("HTTP %d: %s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	catalog := func() string { return call("controller", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`) }
	tool := func(token, name, args string) string {
		return call(token, fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, args))
	}
	decode := func(body string, target any) {
		t.Helper()
		var result struct {
			Result struct {
				Structured json.RawMessage `json:"structuredContent"`
				IsError    bool            `json:"isError"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(body), &result); err != nil || result.Result.IsError || json.Unmarshal(result.Result.Structured, target) != nil {
			t.Fatalf("tool reply: %s", body)
		}
		if strings.Contains(body, j.registry) || strings.Contains(body, "PRIVATE_MARKER") {
			t.Fatalf("private content in reply: %s", body)
		}
	}
	firstCatalog := catalog()
	marker := filepath.Join(t.TempDir(), "executions")
	registerFixture(t, j, "synthetic-a", fmt.Sprintf("from pathlib import Path\nimport time\nwith Path(%q).open('a') as f: f.write('run\\n')\ntime.sleep(.15)\nprint('{\"items\":3,\"errors\":0}')\n", marker), 5)
	for _, token := range []string{"owner", "legacy", "reader"} {
		for _, x := range [][2]string{{"list_registered_jobs", `{}`}, {"start_registered_job", `{"job_id":"synthetic-a","request_id":"test-denied"}`}, {"get_registered_job_status", `{"job_id":"synthetic-a","run_id":"job-00000000000000000000000000000000"}`}, {"get_registered_job_result", `{"job_id":"synthetic-a","run_id":"job-00000000000000000000000000000000"}`}, {"stop_registered_job", `{"job_id":"synthetic-a","run_id":"job-00000000000000000000000000000000"}`}} {
			if body := tool(token, x[0], x[1]); !strings.Contains(body, `"isError":true`) && !strings.Contains(body, `"error":`) {
				t.Fatalf("%s not denied %s: %s", token, x[0], body)
			}
		}
	}
	if body := tool("controller", "start_lab_s0", `{}`); !strings.Contains(body, `"isError":true`) && !strings.Contains(body, `"error":`) {
		t.Fatalf("jobs token unexpectedly authorized legacy S0: %s", body)
	}
	if body := tool("controller", "start_registered_job", `{"job_id":"synthetic-a","request_id":"test-denied","command":"wrong"}`); !strings.Contains(body, `"isError":true`) && !strings.Contains(body, `"error":`) {
		t.Fatalf("unknown input was not denied: %s", body)
	}
	var list jobList
	decode(tool("controller", "list_registered_jobs", `{}`), &list)
	if len(list.Jobs) != 1 {
		t.Fatalf("list: %+v", list)
	}
	var first jobStatus
	args := `{"job_id":"synthetic-a","request_id":"test-0001"}`
	decode(tool("controller", "start_registered_job", args), &first)
	if first.Stage != "running" || !registeredRunID.MatchString(first.RunID) || first.Revision != list.Jobs[0].Revision {
		t.Fatalf("start: %+v", first)
	}
	var repeated jobStatus
	decode(tool("controller", "start_registered_job", args), &repeated)
	if repeated.RunID != first.RunID {
		t.Fatalf("idempotency: %+v", repeated)
	}
	ref := jobRunInput{first.JobID, first.RunID}
	if got := waitJob(t, j, ref); got.Stage != "succeeded" {
		t.Fatalf("done: %+v", got)
	}
	identity := fmt.Sprintf(`{"job_id":%q,"run_id":%q}`, ref.ID, ref.RunID)
	var result jobResult
	decode(tool("controller", "get_registered_job_result", identity), &result)
	if result.Stage != "succeeded" || result.RunID != first.RunID || result.Metrics["items"] != 3 || result.Metrics["errors"] != 0 {
		t.Fatalf("result: %+v", result)
	}
	if s := tool("controller", "get_registered_job_status", identity); strings.Contains(s, `"metrics"`) {
		t.Fatalf("metrics appeared in status: %s", s)
	}

	// Add a second approved job while the same connector is running. No
	// connector rebuild, schema refresh or restart.
	registerFixture(t, j, "synthetic-b", "import time\ntime.sleep(30)\nprint('{\"items\":0,\"errors\":0}')\n", 40)
	decode(tool("controller", "list_registered_jobs", `{}`), &list)
	if len(list.Jobs) != 2 {
		t.Fatalf("dynamic registration: %+v", list)
	}
	if catalog() != firstCatalog {
		t.Fatal("tool schema changed after job registration")
	}
	var second jobStatus
	decode(tool("controller", "start_registered_job", `{"job_id":"synthetic-b","request_id":"test-0002"}`), &second)
	if second.Stage != "running" || second.RunID == first.RunID {
		t.Fatalf("second start: %+v", second)
	}
	if got := legacy.start(); got.Stage != "blocked" || got.Reason != "already_running" {
		t.Fatalf("legacy exclusion: %+v", got)
	}
	other := &registeredJobs{legacy: legacy, registry: j.registry}
	if got := other.start(jobStartInput{"synthetic-a", "test-0003"}); got.Stage != "blocked" || got.Reason != "already_running" {
		t.Fatalf("cross-manager exclusion: %+v", got)
	}
	if got := other.start(jobStartInput{"synthetic-b", "test-0002"}); got.RunID != second.RunID || got.Stage != "running" {
		t.Fatalf("cross-manager idempotency: %+v", got)
	}
	if got := other.stop(jobRunInput{second.JobID, second.RunID}); got.Stage != "blocked" {
		t.Fatalf("non-owner stop: %+v", got)
	}
	var stopped jobStatus
	secondRef := jobRunInput{second.JobID, second.RunID}
	decode(tool("controller", "stop_registered_job", fmt.Sprintf(`{"job_id":%q,"run_id":%q}`, secondRef.ID, secondRef.RunID)), &stopped)
	if stopped.Stage != "stopping" {
		t.Fatalf("stop: %+v", stopped)
	}
	if got := waitJob(t, j, secondRef); got.Stage != "stopped" {
		t.Fatalf("stop not completed: %+v", got)
	}
	// Historical result remains available after another run and a restart,
	// even after its registry entry is removed.
	if err := os.Remove(filepath.Join(j.registry, "synthetic-a.json")); err != nil {
		t.Fatal(err)
	}
	if got := other.start(jobStartInput{"synthetic-a", "test-0001"}); got.RunID != first.RunID || got.Stage != "succeeded" {
		t.Fatalf("persisted idempotency: %+v", got)
	}
	if got := other.result(ref); got.Metrics["items"] != 3 {
		t.Fatalf("persisted result: %+v", got)
	}
	if b, err := os.ReadFile(marker); err != nil || string(b) != "run\n" {
		t.Fatalf("request was not executed exactly once: %q %v", b, err)
	}

	if got := legacy.start(); got.Stage != "running" {
		t.Fatalf("global lock not released: %+v", got)
	}
}

func TestRegisteredJobFailClosed(t *testing.T) {
	j, _ := jobsFixture(t)
	d := registerFixture(t, j, "synthetic", "print('{\"items\":1,\"errors\":0}')\n", 3)
	for _, in := range []jobStartInput{{"../synthetic", "abcdefgh"}, {"synthetic", "../../secret"}, {"unknown", "abcdefgh"}} {
		if got := j.start(in); got.Stage != "blocked" {
			t.Fatalf("unsafe input: %+v", got)
		}
	}
	if err := os.WriteFile(d.Script, []byte("raise RuntimeError('PRIVATE_MARKER')\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := j.start(jobStartInput{"synthetic", "revision1"}); got.Stage != "blocked" || got.Reason != "entrypoint_revision_mismatch" {
		t.Fatalf("changed code: %+v", got)
	}
	registerFixture(t, j, "bad-result", "print('PRIVATE_MARKER')\n", 3)
	started := j.start(jobStartInput{"bad-result", "badresult"})
	if started.Stage != "running" {
		t.Fatalf("start: %+v", started)
	}
	ref := jobRunInput{started.JobID, started.RunID}
	if got := waitJob(t, j, ref); got.Stage != "failed" || got.Reason != "invalid_result" {
		t.Fatalf("bad result: %+v", got)
	}
	if got := j.result(ref); got.Metrics != nil {
		t.Fatalf("invalid result leaked: %+v", got)
	}
	read := filepath.Join(j.current.dir, labStateFile)
	b, err := os.ReadFile(read)
	if err != nil || strings.Contains(string(b), "PRIVATE_MARKER") {
		t.Fatalf("raw content persisted: %v %s", err, b)
	}

	registerFixture(t, j, "timeout", "import time\ntime.sleep(30)\nprint('{\"items\":0,\"errors\":0}')\n", 1)
	started = j.start(jobStartInput{"timeout", "timeout-1"})
	if started.Stage != "running" {
		t.Fatalf("start: %+v", started)
	}
	if got := waitJob(t, j, jobRunInput{started.JobID, started.RunID}); got.Stage != "timed_out" {
		t.Fatalf("timeout: %+v", got)
	}
}
func TestMetricCaptureRejectsUnsafeOutput(t *testing.T) {
	for _, s := range []string{`{"items":null,"errors":0}`, `{"items":"1","errors":0}`, `{"items":1,"items":2,"errors":0}`, `{"items":1,"errors":0,"secret":2}`, `{"items":1,"errors":0} PRIVATE_MARKER`, `{"items":-1,"errors":0}`, strings.Repeat("x", maxJobResult+1)} {
		c := &metricCapture{}
		_, _ = c.Write([]byte(s))
		if _, ok := c.metrics([]string{"items", "errors"}); ok {
			t.Fatalf("accepted unsafe metrics: %.50s", s)
		}
	}
}

func TestRegisteredJobStopsOwnedProcessGroup(t *testing.T) {
	j, _ := jobsFixture(t)
	marker := filepath.Join(t.TempDir(), "child.pid")
	body := fmt.Sprintf("import subprocess,sys\nfrom pathlib import Path\np=subprocess.Popen([sys.executable,'-c','import time;time.sleep(30)'])\nPath(%q).write_text(str(p.pid))\np.wait()\nprint('{\"items\":0,\"errors\":0}')\n", marker)
	registerFixture(t, j, "group", body, 40)
	s := j.start(jobStartInput{"group", "group-run"})
	if s.Stage != "running" {
		t.Fatalf("start: %+v", s)
	}
	var pid int
	end := time.Now().Add(3 * time.Second)
	for time.Now().Before(end) {
		b, err := os.ReadFile(marker)
		if err == nil {
			pid, _ = strconv.Atoi(string(b))
			if pid > 1 {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if pid <= 1 {
		t.Fatal("owned subprocess did not start")
	}
	if alive, err := fixtureChildAlive(pid); err != nil || !alive {
		t.Fatalf("test subprocess not alive: %v %v", alive, err)
	}
	ref := jobRunInput{s.JobID, s.RunID}
	if got := j.stop(ref); got.Stage != "stopping" {
		t.Fatalf("stop: %+v", got)
	}
	if got := waitJob(t, j, ref); got.Stage != "stopped" {
		t.Fatalf("settled: %+v", got)
	}
	end = time.Now().Add(3 * time.Second)
	for time.Now().Before(end) {
		alive, err := fixtureChildAlive(pid)
		if err != nil {
			t.Fatal(err)
		}
		if !alive {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("owned subprocess survived group cancellation")
}

func TestRegisteredJobStaleRunNeverRelaunches(t *testing.T) {
	j, _ := jobsFixture(t)
	d := registerFixture(t, j, "stale", "print('{\"items\":1,\"errors\":0}')\n", 2)
	in := jobStartInput{"stale", "stale-run"}
	run := registeredID(in.ID, in.RequestID)
	r, err := j.prepare(in.ID, run, true)
	if err != nil {
		t.Fatal(err)
	}
	s := labStatus{ID: run, Stage: "running", StartedAt: labNow(), UpdatedAt: labNow(), Revision: d.definitionRevision()}
	data, _ := json.Marshal(s)
	if err = os.WriteFile(filepath.Join(r.dir, labStateFile), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := j.start(in); got.Stage != "failed" || got.Reason != "interrupted_by_restart" || got.RunID != run {
		t.Fatalf("stale run: %+v", got)
	}
	if j.current != nil {
		t.Fatal("stale run relaunched")
	}
	if got := j.result(jobRunInput{in.ID, run}); got.Metrics != nil {
		t.Fatalf("stale run has result: %+v", got)
	}
}

func TestRegisteredJobDefinitionsPrivateAndStrict(t *testing.T) {
	j, _ := jobsFixture(t)
	registerFixture(t, j, "bad", "print('{\"items\":1,\"errors\":0}')\n", 2)
	path := filepath.Join(j.registry, "bad.json")
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := j.start(jobStartInput{"bad", "badperm1"}); got.Stage != "blocked" {
		t.Fatalf("public registry entry executed: %+v", got)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	b = append(b[:len(b)-1], []byte(`,"command":"no"}`)...)
	if err = os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := j.start(jobStartInput{"bad", "badparam"}); got.Stage != "blocked" {
		t.Fatalf("unknown registry input executed: %+v", got)
	}
	if list, err := j.list(); err != nil || len(list.Jobs) != 0 || list.Invalid != 1 {
		t.Fatalf("invalid registry listed: %+v %v", list, err)
	}
}
