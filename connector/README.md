# DevAtlas agent status connector

This separate Go program lets an authenticated MCP client read the agent
runner's recorded state and, with a different operator-granted control scope,
run approved local jobs. The DevAtlas inventory server stays on loopback.
The connector itself does not call models or accept arbitrary commands.

- `list_agent_runs`: up to 20 runs, newest update first (default 10).
- `get_agent_run`: one run by its ID. Returns the stage, recorded update time,
  base and head SHAs, confirmed Go checks, and review verdict, when available.

The connector reads only `state.json`. Task prompts, code, local paths, raw
errors, logs, and the text of review findings are not returned. A nonterminal
stage describes the last recorded update; it does not prove a job is still
running. Runs created by older manual pilot scripts have no `state.json` and
are not included.

## Registered jobs

The fixed S0 tools remain compatible during migration. The registered-job
tools share S0's single-run lock, so a legacy S0 run and a registered run
cannot execute concurrently:

- `list_registered_jobs`: IDs, definition revisions, runtime limits and
  approved numeric metric names; no script paths or code.
- `start_registered_job`: accepts only a job ID and request ID. Reuse the
  request ID for the same intended run; never retry automatically. A new
  intentional execution needs a new request ID.
- `get_registered_job_status`, `stop_registered_job`,
  `get_registered_job_result`: accept job ID plus stable run ID. Stop only
  affects a live child owned by this connector, never a PID supplied by a
  client. Result retrieval exposes only the exact approved integer metrics
  of a successful run. Invalid output fails closed.

Grant `jobs:control` in addition to `runs:read` **only** to the configured
additional OAuth subject. The legacy `lab:s0:control` grant does not authorize
these tools. The primary account stays read-only. Tools share one catalog;
the connector enforces the scope on each call.

### Register a new job on the host (operator only)

No new MCP tool, rebuild or restart is required to add an approved job.
Create a private `~/.config/devatlas/jobs.d` directory (0700). Each definition
is a regular, single-link, owner-only JSON file named `<job_id>.json`.
For example, after creating and reviewing a self-contained Python script
owned by the service account, obtain its SHA-256 using `sha256sum` and create:

```json
{
  "job_id": "synthetic-summary",
  "script": "/absolute/approved/path/synthetic-summary.py",
  "sha256": "<64 lowercase hex characters from sha256sum>",
  "timeout_seconds": 30,
  "result_keys": ["items", "errors"]
}
```

This example script produces only the exact permitted summary object:

```python
import json
print(json.dumps({"items": 3, "errors": 0}))
```

The Python entrypoint must be regular, owned by the service account, not
group/other-writable, under trusted non-symlink ancestors, and match the
approved SHA before launch. New definitions are read at invocation; the
reported definition revision includes the code pin, limit and output contract.
Python is fixed to `/usr/bin/python3` with a minimal environment, no client
arguments, a 1–600 second job limit and no automatic restart. Scripts must
wait for their own subprocesses and must not daemonize or detach, and must
write private artifacts only to separately approved directories. Untrusted
code, raw documents, prompts, arbitrary text, paths and secrets must not be
included in stdout. Stdout must be a single object with the exact approved
integer keys (at most 16), nonnegative integer values, and at most 4 KiB.
Stderr is discarded.

State is stored privately under the existing S0 state directory's
`registered-runs` subdirectory (no new broadly writable paths). Each request
maps to its own stable run ID and state; terminal records and numeric results
survive restart. Interrupted recorded runs fail closed, never retry. Generic
runs are launched in an owned process group; cancellation and timeout
terminate that group. The Linux service must retain systemd
`KillMode=control-group` for descendant cleanup on connector failure/restart;
verify this setting and restart behavior on the host. The registered job
manager does not administer OS accounts, distribute credentials, or publish
artifacts.

### Live acceptance (after authorized deployment)

1. Verify the running connector build and existing OAuth read/S0 behavior;
   grant `jobs:control` only to the intended additional subject.
2. Refresh the MCP catalog once after the generic tools are deployed. With
   the intended iPhone conversation and laptop closed, list and start the
   synthetic job; retrieve its typed result and verify a repeated request ID
   returns the same run rather than running again.
3. Register a second synthetic slow job while that connector remains running.
   Without a tool refresh, new chat, restart or recompile, list it, start it,
   inspect status, stop it, and verify terminal state. Confirm owner and
   old-S0-only credentials cannot use any of the new controls.
4. An authenticated private document-review page is a separate feature.
   Do not send images or values through MCP as a shortcut. Its phone
   open/save/reopen and privacy checks are not proven by these lifecycle tests.

## Build and check

Use a supported Go version, at least 1.25 for this module. Go 1.27.3 from the
runner host works for both modules. From the repository root:

```sh
cd connector
go build -o ../bin/devatlas-mcp .
go vet ./...
go test -race ./...
```

The tests simulate an HTTPS OAuth introspection endpoint and make real MCP
requests in process; they do not call ChatGPT or use a real account.

## Deploy on the runner host

1. Use a dedicated HTTPS hostname and an OAuth provider that supports MCP's
   authorization-code flow with PKCE and access-token introspection. Configure
   a client for ChatGPT as described in the provider and [OpenAI auth guide][auth],
   and a confidential client for introspection. Grant only `runs:read` for
   this resource. Restrict authorization to the intended account.
2. Set the variables below in the service's private environment file. The
   introspection endpoint must return `active`, `iss`, `sub`, `aud`, `scope`,
   `exp`, and `token_type: Bearer` for valid access tokens. The exact issuer,
   resource audience, and owner subject must match. The connector rejects
   missing or invalid credentials and other users on every MCP request.

   ```text
   DEVATLAS_MCP_RESOURCE_URL=https://devatlas.example.org/mcp
   DEVATLAS_MCP_OAUTH_ISSUER=https://identity.example.org/realms/devatlas
   DEVATLAS_MCP_INTROSPECTION_URL=https://identity.example.org/realms/devatlas/protocol/openid-connect/token/introspect
   DEVATLAS_MCP_INTROSPECTION_CLIENT_ID=devatlas-resource
   DEVATLAS_MCP_INTROSPECTION_CLIENT_SECRET=<store privately>
   DEVATLAS_MCP_OWNER_SUBJECT=<exact stable subject from this issuer>
   DEVATLAS_MCP_ADDITIONAL_SUBJECT=<optional: one more exact subject to allow>
   ```

   `DEVATLAS_MCP_ADDITIONAL_SUBJECT` is optional. When unset, only the owner
   subject is accepted, as before. When set, exactly the owner and this one
   additional subject are accepted; every other subject is rejected.

   Run `bin/devatlas-mcp` on the agent runner host, under the account that
   can read its private state directory. Use the same `XDG_STATE_HOME` as the
   runner if configured. The process listens only on `127.0.0.1:18643`.
3. Configure the HTTPS reverse proxy to forward only `/mcp` and
   `/.well-known/oauth-protected-resource/mcp` to that loopback listener.
   Forward `Authorization` unchanged and set the upstream `Host` to
   `127.0.0.1:18643` so the SDK can keep its loopback host protection on.
   Do not log authorization headers or publish the inventory server. Check
   that an unauthenticated MCP request returns `401` with a resource-metadata
   challenge and that the metadata URL resolves over HTTPS.
4. On [ChatGPT Plugins](https://chatgpt.com/plugins) in the browser, choose
   **Add custom MCP server**, enter the public `/mcp` URL, and configure OAuth
   for the chosen provider. After sign-in, test "Use DevAtlas to show the latest
   agent runs." Check that the plugin is available in the same account and
   workspace on iPhone before treating mobile access as verified.

The work computer and phone do not need an SSH connection to use a configured
connector. The runner host, HTTPS route, and identity provider must be online.
This code does not provision any of those services or register a plugin.

[auth]: https://developers.openai.com/plugins/build/auth
