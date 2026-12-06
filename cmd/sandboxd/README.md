# sandboxd

Use this HTTP adapter when another process needs to run jobs or exchange files with an isolated session. A Go service can import the root package directly. The daemon runs one shared Runner. Every holder of the service token has access to every configured profile, workspace, job and session.

Create a configuration file on the host. Each workspace must already exist. Keep the configuration, the optional state file and their parent directories under operator control, outside all granted workspaces. Set the example path to your own workspace.

```json
{
  "listen": "127.0.0.1:8090",
  "workspaces": {"demo": "/absolute/path/to/workspace"},
  "profiles": {"list": {"Program": "/bin/ls", "Args": ["-1"]}},
  "max_concurrent": 1,
  "max_queued": 4,
  "max_duration": "2m",
  "max_output_bytes": 65536,
  "retain": 16
}
```

From the repository root, start the service in a shell with a secret random token in `SANDBOXD_TOKEN`.

```sh
go run ./cmd/sandboxd -config ./sandboxd.json
```

The service defaults to loopback HTTP. For remote clients, terminate TLS at a reverse proxy and forward to the loopback listener.

```sh
curl -i -H "Authorization: Bearer ${SANDBOXD_TOKEN}" \
  -H 'Content-Type: application/json' \
  -d '{"workspace":"demo","profile":"list"}' \
  http://127.0.0.1:8090/v1/jobs
```

- `POST /v1/jobs` accepts a configured workspace alias and profile name. A profile with `"AllowArgs": true` also accepts `"args": ["literal", "values"]`, appended after its fixed arguments. A `202` response contains an ID and a `Location` header. A full queue returns `429`. Supply an optional `Idempotency-Key` header (up to 256 bytes) to retry safely. While the record is retained, an identical retry returns `200` and the existing job, and a conflicting request returns `409`. A submission without a key starts its own job.
- `GET /v1/jobs/{id}` returns `accepted` while the job waits or runs. Terminal states are `exited`, `timed_out`, `canceled`, `interrupted` and `failed`. Exited jobs include the integer exit code, including nonzero codes. Output becomes available on completion. `stdout` and `stderr` are Base64-encoded byte strings and share the configured byte budget. A truncated result sets `truncated` to true.
- `DELETE /v1/jobs/{id}` requests cancellation and returns `204`. Poll the job to see its final result. A job already ended keeps its result. Evicted and unknown IDs return `404`.

The daemon retains up to `retain` completed jobs in addition to active and queued work. By default, records live in memory. Set `state_file` to a path in a private, existing directory to keep results across restarts. The daemon atomically replaces the snapshot and locks it against concurrent writers. Accepted jobs found during startup become `interrupted` and are never replayed. The duration limit starts when the runner admits work for execution. Set `max_queued` to zero to reject work whenever all execution slots are occupied.

## Sessions

A session starts with a new, empty workspace. Files survive between commands in that session. Sessions are enabled by default and can run with a configuration containing only `profiles`. Jobs still use the operator's named workspaces. All endpoints require the same bearer token.

| Method | Path | Result |
| --- | --- | --- |
| POST | `/v1/sessions` | Send an empty body or `{}`. Receive `201`, an opaque ID, its `expires_at` timestamp, and a `Location` header. |
| GET | `/v1/sessions/{id}` | Read the ID and expiration time. |
| PUT | `/v1/sessions/{id}/files?path=inputs/data.txt` | Upload raw bytes. Success returns `204` after the complete file replaces its destination. |
| POST | `/v1/sessions/{id}/exec` | Send `{"profile":"list"}`, optionally with the profile's allowed `args`. Receive the exit code, Base64 output and truncation flag synchronously. |
| GET | `/v1/sessions/{id}/files?path=inputs/data.txt` | Stream a regular file as raw bytes. Check for a successful body read before accepting the result. |
| DELETE | `/v1/sessions/{id}` | Cancel any active operation, delete the workspace and return `204`. |

URL-encode the relative file name in the `path` query parameter. File transfers and executions share one slot within a session. An overlapping operation or an exhausted capacity limit returns `429`. The same Runner enforces execution concurrency, deadlines and combined output limits across jobs and sessions. Disconnecting a synchronous client cancels its execution. Uploads and downloads are bounded by 15 and 30 seconds respectively, and end sooner on session expiry or deletion.

To override the defaults, add this object to the daemon configuration. An optional `base_dir` selects an existing operator-controlled parent directory for private workspaces. By default the manager creates its private directory beneath the operating system's temporary directory.

```json
{
  "sessions": {
    "max_sessions": 8,
    "max_lifetime": "15m",
    "max_file_bytes": 8388608
  }
}
```

`max_file_bytes` applies per transfer. A host filesystem quota bounds total disk use by commands and uploads. Session IDs last for one daemon process. Graceful shutdown removes its session directory. When `sessions.base_dir` is set, the next manager reclaims marked workspaces of stopped instances and preserves those locked by live managers. Use a local filesystem with flock, a parent owned by the service account and no group or world write access. If omitted, host temporary-directory cleanup handles leftovers after a forced exit. Keep the session parent outside all job workspace grants and configured extra read paths.

## Network profiles

The operator sets the exact host and port in a profile's `Network.Allow`. An empty allowlist runs the command offline. The same profile works with jobs and sessions. The example below downloads a public page using the system curl and a read-only PEM bundle. Replace the two occurrences of `/etc/ssl/cert.pem` with the canonical bundle path on your host (for example `/etc/ssl/certs/ca-certificates.crt` on Debian).

```json
{
  "workspaces": {"demo": "/absolute/path/to/workspace"},
  "profiles": {
    "download": {
      "Program": "/usr/bin/curl",
      "Args": [
        "-q", "--fail", "--silent", "--show-error", "--noproxy", "",
        "--connect-timeout", "5", "--max-time", "12", "--max-filesize", "65536",
        "--cacert", "/etc/ssl/cert.pem", "--output", "page.html", "https://example.com/"
      ],
      "ReadOnly": ["/etc/ssl/cert.pem"],
      "Network": {"Allow": ["example.com:443"]}
    }
  },
  "max_duration": "15s",
  "max_output_bytes": 65536,
  "sessions": {"max_file_bytes": 65536}
}
```

Start sandboxd with this configuration. These client examples require curl and jq.

```sh
base=http://127.0.0.1:8090
auth="Authorization: Bearer ${SANDBOXD_TOKEN}"
session=$(curl -fsS -H "$auth" -X POST "$base/v1/sessions" | jq -er .id)
curl -fsS -H "$auth" -H 'Content-Type: application/json' \
  -d '{"profile":"download"}' "$base/v1/sessions/$session/exec" \
  | jq -e '.exit_code == 0 and (.truncated | not)' &&
  curl -fsS -H "$auth" "$base/v1/sessions/$session/files?path=page.html"
curl -fsS -H "$auth" -X DELETE "$base/v1/sessions/$session"
```

Submit an asynchronous job to save the page in the operator's `demo` workspace. A `202` response confirms submission. Poll the returned job ID until `state` is terminal and check that `exit_code` is zero.

```sh
job=$(curl -fsS -H "$auth" -H 'Content-Type: application/json' \
  -d '{"workspace":"demo","profile":"download"}' "$base/v1/jobs" | jq -er .id)
curl -fsS -H "$auth" "$base/v1/jobs/$job" | jq
```

The API accepts the profile name. The daemon rejects a request containing a network policy. For a repeatable local origin, including POST and a denied destination, run the [embedded Go examples](../../examples/service/network/README.md).
