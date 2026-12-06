# Embedded command execution

A service creates one Runner and calls Run with an authorized existing workspace, an operator-defined command profile, a context, and output writers. Concurrent calls share a bounded FIFO queue. Defaults allow one active job, four waiting, two minutes and one mebibyte combined output. Cancelling or closing must wake waiting callers. A task timeout starts on admission. The caller context also covers queue time. Close rejects fresh work and cancels and waits for active work.

Processes have an explicit environment and use private scratch plus the caller's workspace. A profile fixes an absolute program, its arguments and allowed read paths. Sandboxes have no outbound network. Platform isolation is mandatory, failure is reported. The Linux implementation uses nsjail with namespaces and optional cgroup v2 quotas; macOS uses Seatbelt. Strict resource limits unsupported by a platform fail at construction. Output excess is drained and marked truncated. Command exit codes are returned as results and infrastructure errors as errors.

An optional HTTP adapter runs the same Runner, authorizes requests and resolves workspace IDs from server configuration. The local module must also be usable by a separate Go service with no server or database. Verify shared runner behavior and native command execution, record which platforms were exercised.

## Outcome

Implemented the shared Go library, both native backends, an independent importing service example and the asynchronous HTTP adapter. Direct callers can append literal arguments to an explicitly opted-in profile. Workspaces are passed through by the caller and retained. Scratch directories are private and removed after each run.

The importing service and HTTP job lifecycle ran on macOS and Linux arm64. macOS tests covered permission refusals, network isolation and process-group cancellation. The Linux suite ran with nsjail 3.4 on an Ubuntu arm64 VM, with permission to create user namespaces and a transient delegated cgroup. It checked filesystem isolation, socket denials, cancellation and actual CPU, memory and PID controller settings. Linux amd64 was cross-compiled. The target production container's namespace and cgroup configuration remains deployment-specific.

The macOS race-enabled run covered 92.0% of root package statements and 91.9% of HTTP adapter statements. A separate offline Go test compiled and passed inside Seatbelt with one Go worker. Package vet checks passed for macOS and linux/amd64.
