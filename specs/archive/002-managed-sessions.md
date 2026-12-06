# Managed sandbox sessions

A Go service can create a bounded, ephemeral sandbox with its own empty private workspace. A session accepts input files, runs several configured programs against the same files, and returns selected regular files. The optional HTTP service exposes the same session implementation and keeps its existing jobs API. Sessions keep filesystem state across commands; each command has its own process, scratch, deadline and resource policy.

A Manager wraps a shared Runner. A bounded number of sessions can be open, with an absolute lifetime. Close, expiry and manager shutdown cancel active commands, wait for in-flight operations, then remove the private workspace. Calls that overlap within one session return ErrBusy. Each transfer has a byte limit, and uploads replace their destination only after successful complete transfer. Paths are relative to the workspace; both endpoints enforce file type and path confinement. Files created by commands count against the host's volume quota. Each session's lifetime fits within its owning process. A retained base directory must be private to the service, and crash cleanup semantics must be documented.

Verify the full create, upload, execute twice, read, destroy sequence through an external module and the HTTP entry point, refusal cases and concurrency with the race detector, and platform builds/execution where available. Preserve the existing Runner and job APIs.

## Outcome

The public Manager and Session API and the bearer-authenticated HTTP adapter support create, bounded regular file transfers, repeated execution, lookup, expiry and destruction. The external example uses its own Go module and imports the shared implementation. Manager shutdown leaves the borrowed Runner available to its owner.

With a configured private base directory, a subsequent manager recovers marked, unlocked workspaces after a crash; live managers retain their workspaces. The default temporary-directory mode relies on host cleanup after forced process termination. Normal cleanup handles read-only build directories. File transfer limits apply per file, and deployment storage quotas bound aggregate workspace bytes.

Verified native library and HTTP tests and the external example on macOS arm64 with Seatbelt and Ubuntu Linux arm64 with nsjail. Linux verification used a namespace-capable test process inside a VM. The native macOS race run covered 90.6% of library statements and 91.1% of HTTP statements. Cross-built linux/amd64; vet passed for macOS and linux/amd64. The target application's production container policy remains deployment-specific.
