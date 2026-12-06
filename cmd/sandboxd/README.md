# sandboxd

Use this HTTP adapter when another process needs to submit, inspect or cancel jobs. A Go service can import the root package directly. The daemon runs one shared Runner. Every holder of the service token has access to every configured profile, workspace and job.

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
